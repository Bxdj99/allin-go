package workbuddy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// 专家市场与「真实使用」。
//
// 为什么成长任务必须走这条路：上游校验的是「真的调过一次带 X-Expert-Id 的
// chat completions，并且从 SSE 里拿到了服务端签发的 requestId」。
// 光发一个 expert_actual_use 事件是假的，上游不认。
//
// 这也是我们之前 expert_5 / Expert_team_use_3 / skill_1 / Expert_lighthouse
// 四个任务拿不到分的根因 —— 代码里硬编码了 lighthouseExpertID，
// 不管哪个任务都报同一个 id，而且没真调过对话。

// MarketExpert 是专家市场里的一个专家。
type MarketExpert struct {
	ExpertID      string
	ExpertType    string
	DisplayNameZh string
	ProfessionZh  string
	Version       string
	FirstCategory string
}

// LighthouseExpertID 是轻量云专家的固定 id（上游硬编码）。
const LighthouseExpertID = "ex_2cvvUZQhDyeJ"

// marketExpertListPath 是专家市场列表接口。
const marketExpertListPath = "/portal/operation-platform/market/expert/list"

// expertIDRe 从 SSE 里抠服务端 requestId（cmb-32hex 或裸 32hex）。
var expertIDRe = regexp.MustCompile(`(cmb-)?[0-9a-f]{32}`)

// MarketExperts 拉专家市场列表。
func MarketExperts(ctx context.Context, c Customer, expertType string) ([]MarketExpert, error) {
	body := map[string]any{
		"page": 1, "page_size": 20,
		"sort_by": "reco_rank", "sort_order": "desc",
	}
	if expertType != "" {
		body["expert_type"] = expertType
	}
	raw, err := c.call(ctx, c.chatBase(), http.MethodPost, marketExpertListPath, body, false)
	if err != nil {
		return nil, err
	}

	// 返回可能是 {data:{experts:[...]}} 或 {experts:[...]}
	var env map[string]any
	if json.Unmarshal(raw, &env) != nil {
		return nil, fmt.Errorf("专家列表格式无效")
	}
	list, _ := env["experts"].([]any)
	if list == nil {
		if d, ok := env["data"].(map[string]any); ok {
			list, _ = d["experts"].([]any)
		}
	}

	out := make([]MarketExpert, 0, len(list))
	for _, rawRow := range list {
		row, ok := rawRow.(map[string]any)
		if !ok {
			continue
		}
		id, _ := row["expert_id"].(string)
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		cat := "expert-all"
		if cats, ok := row["categories"].([]any); ok && len(cats) > 0 {
			if s, ok := cats[0].(string); ok && s != "" {
				cat = s
			}
		}
		e := MarketExpert{
			ExpertID:      id,
			ExpertType:    strOr(row["expert_type"], "agent"),
			DisplayNameZh: strOr(row["display_name_zh"], ""),
			ProfessionZh:  strOr(row["profession_zh"], ""),
			Version:       strOr(row["version"], "1.0.0"),
			FirstCategory: cat,
		}
		out = append(out, e)
	}
	return out, nil
}

func strOr(v any, def string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return def
}

// ChatWithExpert 真调一次带 X-Expert-Id 的对话，返回 (conversationID, serverRequestID)。
//
// 这是成长任务的「真实性凭据」—— 没有上游签发的 requestId，
// 后面发的 expert_actual_use 事件不会被认。
func ChatWithExpert(ctx context.Context, c Customer, expertID string) (string, string, error) {
	convID := newConvID("allin-exp")
	body := map[string]any{
		"model": "fast-model",
		"messages": []any{
			map[string]any{"role": "system", "content": "You are a helpful assistant. 当前处于中文环境，使用简体中文回答。"},
			map[string]any{"role": "user", "content": "1+1等于几？直接回答。"},
		},
		"agent":          "cli",
		"temperature":    1,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", "", err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	url := c.chatBase() + "/v2/chat/completions"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return "", "", err
	}
	for k, v := range c.chatHeaders(convID) {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if expertID != "" {
		req.Header.Set("X-Expert-Id", expertID)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", "", fmt.Errorf("对话 HTTP %d: %s", resp.StatusCode, truncateStr(string(raw), 200))
	}

	reqID, err := extractRequestIDFromSSE(resp.Body)
	if err != nil {
		return "", "", err
	}
	if reqID == "" {
		return "", "", fmt.Errorf("SSE 中未找到服务端 requestId")
	}
	return convID, reqID, nil
}

// extractRequestIDFromSSE 从流里抠第一个服务端 requestId。
//
// 不读完整个流：拿到就返回，剩下的直接丢弃（上游会继续吐，但我们不需要）。
func extractRequestIDFromSSE(r io.Reader) (string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	deadline := time.Now().Add(25 * time.Second)
	for sc.Scan() {
		if time.Now().After(deadline) {
			return "", fmt.Errorf("等待 requestId 超时")
		}
		line := sc.Text()
		if m := expertIDRe.FindString(line); m != "" {
			return m, nil
		}
	}
	return "", sc.Err()
}

// chatHeaders 构造对话请求的鉴权头。
func (c Customer) chatHeaders(convID string) map[string]string {
	h := map[string]string{
		"Authorization":     "Bearer " + c.Token,
		"Accept":            "application/json",
		"Accept-Encoding":   "identity",
		"User-Agent":        c.userAgent(),
		"X-Product":         "SaaS",
		"X-Client-Version":  wbCliVersion,
		"X-Client-Platform": "windows",
		"X-Client-Product":  "WorkBuddy",
		"X-Request-ID":      newHex32(),
	}
	if c.Domain != "" {
		h["X-Domain"] = c.Domain
	}
	if c.UID != "" {
		h["X-User-Id"] = c.UID
	}
	if c.EnterpriseID != "" {
		h["X-Enterprise-Id"] = c.EnterpriseID
		h["X-Tenant-Id"] = c.EnterpriseID
	}
	if c.DeviceToken != "" {
		h["X-Device-Token"] = c.DeviceToken
	}
	if convID != "" {
		h["X-Session-ID"] = convID
	}
	return h
}

// ReportDesktopEvents 发桌面端事件（走 copilot.tencent.com）。
//
// 每条事件都要合并一份「设备指纹」—— 上游用它判断事件来自真实桌面客户端，
// 缺指纹的事件会被静默丢弃。
func ReportDesktopEvents(ctx context.Context, c Customer, events []map[string]any) error {
	if len(events) == 0 {
		return nil
	}
	fp := desktopFingerprint(c)
	merged := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		m := make(map[string]any, len(fp)+len(ev))
		for k, v := range fp {
			m[k] = v
		}
		for k, v := range ev {
			m[k] = v
		}
		merged = append(merged, m)
	}
	_, err := c.call(ctx, c.chatBase(), http.MethodPost, pathReport, merged, false)
	return err
}

// ReportMPEvents 发小程序事件（走 www.workbuddy.cn）。
//
// 与桌面事件是两个不同的域和指纹，混用会被判无效。
func ReportMPEvents(ctx context.Context, c Customer, events []map[string]any) error {
	if len(events) == 0 {
		return nil
	}
	base := map[string]any{
		"timestamp":    time.Now().UnixMilli(),
		"ideType":      "WorkBuddy_MP",
		"ideVersion":   "2.4.0",
		"extName":      "workbuddy-mp",
		"extVersion":   "2.4.0",
		"product":      "SaaS",
		"ideName":      "wx_app_cloud",
		"platform":     "mini_program",
		"os":           "windows",
		"osVersion":    "11",
		"arch":         "x64",
		"machineId":    deriveUUID(c.UID, "mp-machine"),
		"timezone":     "Asia/Shanghai",
		"userId":       c.UID,
		"userNickname": "",
	}
	merged := make([]map[string]any, 0, len(events))
	for _, ev := range events {
		m := make(map[string]any, len(base)+len(ev))
		for k, v := range base {
			m[k] = v
		}
		for k, v := range ev {
			m[k] = v
		}
		merged = append(merged, m)
	}
	_, err := c.call(ctx, c.webBase(), http.MethodPost, pathReport, merged, true)
	return err
}

// desktopFingerprint 构造桌面设备指纹。
func desktopFingerprint(c Customer) map[string]any {
	return map[string]any{
		"timestamp":    time.Now().UnixMilli(),
		"ideType":      "WorkBuddy",
		"ideVersion":   wbCliVersion,
		"extName":      "",
		"extVersion":   "",
		"product":      "SaaS",
		"ideName":      "workbuddy",
		"platform":     "windows",
		"os":           "windows",
		"osVersion":    "10.0.22631",
		"arch":         "x64",
		"machineId":    deriveUUID(c.UID, "desktop-machine"),
		"timezone":     "Asia/Shanghai",
		"userId":       c.UID,
		"userNickname": "",
	}
}

// deriveUUID 从 uid + salt 派生一个稳定的 UUID 形态字符串。
func deriveUUID(uid, salt string) string {
	h := newHex32()
	if uid != "" {
		sum := sha256HexLocal(salt + ":" + uid)
		h = sum[:32]
	}
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// webBase 返回 web 域 base（小程序事件走这里）。
//
// 注意：CN 的小程序事件在 www.workbuddy.cn，与 billing 的 codebuddy.cn、
// growth 的 copilot.tencent.com 都不是同一个域。混用会被判无效事件。
func (c Customer) webBase() string {
	if c.Global {
		return baseGlobal
	}
	return "https://www.workbuddy.cn"
}

// sha256HexLocal 是本地 sha256 十六进制。
func sha256HexLocal(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
