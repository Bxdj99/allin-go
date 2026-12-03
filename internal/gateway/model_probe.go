package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"allin/internal/config"
	"allin/internal/provider/workbuddy"
)

// 模型可用性探测。
//
// 背景：拉到的模型列表不等于「能用」。上游会按账号类型/额度限制：
//
//	11158  model not allowed for user type
//	11102  service info not found
//	6004   使用量已超出频率限制
//
// 这里提供一个主动探测接口：真的发一次请求，把结果标成可用/受限。
//
// 支持范围：WorkBuddy 走专用探测（能识别业务错误码），其它供应商走
// 通用网关自调用探测（走完整的 forward 路径，能反映真实可用性）。

// ModelProbe 是单个模型的探测结果。
type ModelProbe struct {
	Model  string `json:"model"`
	OK     bool   `json:"ok"`
	Status string `json:"status"` // ok / not_allowed / not_found / rate_limited / empty / error
	Code   int    `json:"code,omitempty"`
	Msg    string `json:"msg,omitempty"`
	MS     int64  `json:"ms"`
}

// handleModelProbe 探测一批模型是否可用。
//
//	POST /api/providers/models/probe
//	{"providerId":"workbuddy","accountId":"可选","models":["a","b"]}
func (s *Server) handleModelProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 POST"})
		return
	}
	var in struct {
		ProviderID string   `json:"providerId"`
		AccountID  string   `json:"accountId"`
		Models     []string `json:"models"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败"})
		return
	}
	cfg := s.store.Snapshot()
	p := cfg.FindProvider(strings.TrimSpace(in.ProviderID))
	if p == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "供应商不存在"})
		return
	}

	models := in.Models
	if len(models) == 0 {
		models = p.Exposed()
	}
	if len(models) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": []any{}, "note": "没有要探测的模型"})
		return
	}
	if len(models) > 80 {
		models = models[:80]
	}

	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
	defer cancel()

	// WorkBuddy 走专用探测（能拿业务码）；其它家走通用探测
	wbKind := workbuddyProviderKind(p) != ""
	var probeFn func(model string) ModelProbe

	if wbKind {
		// 为什么收集【一批】候选账号而不是挑一个：
		// 实测 14 个账号里有 4 个 access token 已失效（HTTP 401）。
		// 旧实现只取第一个就 break，正好挑中失效账号时，
		// 整页 17 个模型会全部标成「错误」——但换任何好账号都是 ok。
		// 用户看到的就是「我这模型都失败咋回事」，实际只是探测选错了号。
		var cands []*config.Account
		for _, a := range p.Accounts {
			if a == nil || !a.IsEnabled() || a.Key() == "" || a.UID == "" {
				continue
			}
			if in.AccountID != "" && a.ID != in.AccountID {
				continue
			}
			cands = append(cands, a)
		}
		if len(cands) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "没有可用账号"})
			return
		}
		// 按「余额从高到低」排序候选账号。
		//
		// 2026-11-30 补：原来是按配置里的顺序取前 5 个。实测这台机器
		// 14 个号里前几个正好都是额度用尽（上游回 error.data.code=14018），
		// 于是 65 个模型全被标成失败，而实际上后面有额度充足的号。
		// 排序后「有额度的号」优先，探测结论才和真实转发一致。
		sort.SliceStable(cands, func(i, j int) bool {
			ci, iok := s.pool.CreditsOf(p.ID, cands[i].ID)
			cj, jok := s.pool.CreditsOf(p.ID, cands[j].ID)
			if iok != jok {
				return iok // 有余额快照的排前面
			}
			return ci > cj
		})
		// 用「先挑一个健康的当基准」的方式构造探测函数
		probeFn = func(model string) ModelProbe {
			return probeWorkBuddyWithFallback(ctx, p.ID, cands, model)
		}
	} else {
		probeFn = func(model string) ModelProbe { return s.probeViaGateway(ctx, p.ID, model) }
	}

	type res struct {
		idx   int
		probe ModelProbe
	}
	ch := make(chan res, len(models))
	sem := make(chan struct{}, 4) // 并发 4，兼顾速度与不触发风控
	var wg sync.WaitGroup
	for i, m := range models {
		wg.Add(1)
		go func(idx int, model string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ch <- res{idx: idx, probe: probeFn(model)}
		}(i, m)
	}
	go func() { wg.Wait(); close(ch) }()

	out := make([]ModelProbe, len(models))
	for r := range ch {
		out[r.idx] = r.probe
	}

	okCount, badCount := 0, 0
	for _, mp := range out {
		if mp.OK {
			okCount++
		} else {
			badCount++
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].OK != out[j].OK {
			return out[i].OK
		}
		return out[i].Model < out[j].Model
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"provider":  p.ID,
		"total":     len(out),
		"usable":    okCount,
		"unusable":  badCount,
		"results":   out,
		"supported": wbKind,
		"hint": "可用 = 上游真的产出了内容；受限 = 账号类型不允许；" +
			"不存在 = 该站没有这个模型；额度尽 = 被限流；空响应 = 上游接受但没产出",
	})
}

// probeWorkBuddyModel 用最小请求判断 WorkBuddy 模型能不能用。
//
// 注意 max_tokens 不能给太小：推理类模型 1 个 token 连首帧都不产生，
// 上游也不做完整校验，会误判成「可用」。
func probeWorkBuddyModel(ctx context.Context, c workbuddy.Customer, model string) ModelProbe {
	start := time.Now()
	mp := ModelProbe{Model: model}
	body := map[string]any{
		"model":      model,
		"messages":   []map[string]any{{"role": "user", "content": "1+1=?"}},
		"max_tokens": 64,
		"stream":     true,
	}
	raw, err := c.Chat(ctx, body)
	mp.MS = time.Since(start).Milliseconds()
	if err != nil {
		mp.Status = "error"
		mp.Msg = truncateStr(err.Error(), 120)
		return mp
	}
	// 先看整体 JSON（上游拒绝时是纯 JSON 信封），
	// 再逐帧扫 SSE（流式里夹带的错误帧）—— 两者都查才不会漏掉 14018 这类码。
	code, msg := probeBusinessCode(raw)
	if code == 0 {
		code, msg = probeSSEBusinessCode(raw)
	}
	if code != 0 {
		mp.Code = code
		mp.Msg = truncateStr(msg, 160)
		switch code {
		case 11158:
			mp.Status = "not_allowed"
		case 11102:
			mp.Status = "not_found"
		case 14018:
			// 账号额度用尽：不是模型不可用，换有额度的号再测才有意义。
			mp.Status = "quota"
		case 6004, 4011:
			mp.Status = "rate_limited"
		default:
			mp.Status = "error"
		}
		return mp
	}
	if !streamHasContent(raw) {
		mp.Status = "empty"
		mp.Msg = "上游接受了请求但没有产出内容（可能额度不足或模型不可用）"
		return mp
	}
	mp.OK = true
	mp.Status = "ok"
	return mp
}

// probeViaGateway 用通用路径探测：直接打自己的 /v1/chat/completions。
//
// 好处是走完整链路（含认证、协议转换、各家 relay），坏处是拿不到业务码，
// 只能根据 HTTP 状态与错误文本归类。
func (s *Server) probeViaGateway(ctx context.Context, providerID, model string) ModelProbe {
	start := time.Now()
	mp := ModelProbe{Model: model}

	port := s.listenPort()
	if port <= 0 {
		mp.Status = "error"
		mp.Msg = "网关端口未知"
		return mp
	}
	// Go 版没有独立管理凭据，用配置里的 authKey
	key := s.store.Snapshot().Server.AuthKey
	if key == "" {
		mp.Status = "error"
		mp.Msg = "网关没有设置口令"
		return mp
	}

	payload, _ := json.Marshal(map[string]any{
		"model":      providerID + "/" + model,
		"messages":   []map[string]any{{"role": "user", "content": "1+1=?"}},
		"max_tokens": 64,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://127.0.0.1:"+itoaPort(port)+"/v1/chat/completions", strings.NewReader(string(payload)))
	if err != nil {
		mp.Status = "error"
		mp.Msg = err.Error()
		return mp
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := probeHTTPClient.Do(req)
	mp.MS = time.Since(start).Milliseconds()
	if err != nil {
		mp.Status = "error"
		mp.Msg = truncateStr(err.Error(), 120)
		return mp
	}
	defer resp.Body.Close()
	raw, _ := readLimited(resp.Body, 8192)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// HTTP 200 也可能是「假成功」：上游把业务错误包在信封里返回。
		// 必须先查业务码，否则额度耗尽/不允许的模型会被当可用。
		if code, msg := probeBusinessCode(raw); code != 0 {
			mp.Code = code
			mp.Msg = truncateStr(msg, 150)
			switch code {
			case 11158:
				mp.Status = "not_allowed"
			case 11102:
				mp.Status = "not_found"
			case 14018:
				mp.Status = "quota"
			case 6004, 4011:
				mp.Status = "rate_limited"
			default:
				mp.Status = "error"
			}
			return mp
		}
		// 成功也可能是空内容
		var env struct {
			Choices []struct {
				Message struct {
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
					ToolCalls []any  `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(raw, &env) == nil && len(env.Choices) > 0 {
			m := env.Choices[0].Message
			if m.Content != "" || m.Reasoning != "" || len(m.ToolCalls) > 0 {
				mp.OK = true
				mp.Status = "ok"
				return mp
			}
		}
		// 网关可能把上游的 SSE 原样透传，这里也认一次正文增量，
		// 免得「流式有内容但非 SSE 结构」被误判成空响应。
		if streamHasContent(raw) {
			mp.OK = true
			mp.Status = "ok"
			return mp
		}
		mp.Status = "empty"
		mp.Msg = "上游接受了请求但没有产出内容"
		return mp
	}

	text := string(raw)
	mp.Msg = truncateStr(text, 150)
	switch {
	case resp.StatusCode == 429 || strings.Contains(text, "429") ||
		strings.Contains(text, "频率") || strings.Contains(text, "额度"):
		mp.Status = "rate_limited"
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		mp.Status = "auth_failed"
	case strings.Contains(text, "not allowed") || strings.Contains(text, "not_allowed"):
		mp.Status = "not_allowed"
	case strings.Contains(text, "not found") || strings.Contains(text, "not_found"):
		mp.Status = "not_found"
	default:
		mp.Status = "error"
	}
	return mp
}

// streamHasContent 判断 SSE 流里是否有真实的正文/推理增量。
// streamHasContent 判断一段 SSE 是不是「模型真的产出了内容」。
//
// 演进史（两次都是同一个教训：判据太松 → 一片假绿）：
//
//  2026-11-30：原来只认「delta 里有非空 content」。流式响应前几帧是
//  {"delta":{"role":"assistant","content":""}} 和心跳，真正正文在后面，
//  64KB 读满时常常一行业务内容都没有，于是 glm-5.3-flash 明明能用却被标「错误」。
//  当时放宽成「有 role 帧也算可用」。
//
//  2026-12-04：放宽过头了。实测 WorkBuddy 对不可用的模型（额度耗尽 14018、
//  账号类型不允许 11158）同样会先回一帧 role 空帧，然后才回错误帧或直接断开。
//  于是「有 role 帧」被当成通过，面板上一堆用不了的模型显示「可用」——
//  用户的原话就是「怎么那么多用不了的也能通过」。
//
// 现在的口径（严格）：只有真的产出内容才算通过。
//  1. 有非空 content / reasoning / tool_calls → 可用
//  2. 有 finish_reason（上游正常收尾）→ 可用
//  3. 只有 role 帧、没有正文 → **不算可用**（这正是被误判的那类）
//  4. 出现业务错误码 → 不可用（由调用方按 code 分类）
//
// 代价说明：推理类模型 max_tokens 给小了可能只吐 role 帧就收尾，
// 会被判成不可用。所以探测请求统一用 max_tokens=64 并要求至少一帧正文，
// 这个额度足够任何模型产出第一个 token。
func streamHasContent(raw []byte) bool {
	sawFrame := false
	sawContent := false
	sawFinish := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Role      string `json:"role"`
					Content   string `json:"content"`
					Reasoning string `json:"reasoning_content"`
					ToolCalls []any  `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Code int `json:"code"`
		}
		if json.Unmarshal([]byte(payload), &ch) != nil {
			continue
		}
		sawFrame = true
		if ch.Code != 0 {
			return false
		}
		for _, c := range ch.Choices {
			if c.Delta.Content != "" || c.Delta.Reasoning != "" || len(c.Delta.ToolCalls) > 0 {
				sawContent = true
			}
			if c.FinishReason != "" {
				sawFinish = true
			}
		}
	}
	// 有正文就是可用；正常收尾也算（某些模型只给 finish 不给增量文本）。
	// 只有 role 帧 = 上游接了但没产出，判不可用。
	if sawContent || sawFinish {
		return true
	}
	_ = sawFrame
	return false
}

func truncateStr(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// workbuddyProviderKind 判断是否 WorkBuddy 系列。
func workbuddyProviderKind(p *config.Provider) string {
	if p == nil {
		return ""
	}
	k := strings.ToLower(strings.TrimSpace(p.Kind))
	if k == "workbuddy" {
		return k
	}
	if k == "" && (p.ID == "workbuddy" || p.ID == "workbuddy-ai") {
		return "workbuddy"
	}
	return ""
}

// probeHTTPClient 是探测用的 HTTP 客户端（本地回环，不设总超时靠 ctx 控制）。
var probeHTTPClient = &http.Client{Timeout: 90 * time.Second}

// listenPort 返回当前实际监听端口。
func (s *Server) listenPort() int {
	cfg := s.store.Snapshot()
	return cfg.Server.Port
}

// readLimited 读最多 n 字节。
func readLimited(r io.Reader, n int) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, int64(n)))
}

// isCredError 判断探测结果是不是「这个账号本身的凭据坏了」。
//
// 只有这类错误才值得换账号重试。模型不允许（11158）、本站没有（11102）、
// 额度耗尽（6004/4011）都是账号/模型维度的真实结论，换号也是同一个答案，
// 重试只会白白多打几次上游。
func isCredError(mp ModelProbe) bool {
	if mp.OK {
		return false
	}
	// 模型层面的结论（不存在 / 不允许 / 限流 / 空响应）直接采信，不换号。
	// 但「额度用尽 14018」是账号状态，换一个有额度的号可能就正常。
	if mp.Code == 11158 || mp.Code == 11102 || mp.Code == 6004 || mp.Code == 4011 {
		return false
	}
	if mp.Status == "quota" {
		return true
	}
	m := strings.ToLower(mp.Msg)
	return strings.Contains(m, "401") ||
		strings.Contains(m, "403") ||
		strings.Contains(m, "凭据失效") ||
		strings.Contains(m, "unauthorized") ||
		strings.Contains(m, "invalid token") ||
		strings.Contains(m, "token expired")
}

// probeWorkBuddyWithFallback 在多个账号之间挑一个「能用」的来探测模型。
//
// 对同一个模型，依次用候选账号试：
//   - 拿到明确业务码（不允许 / 本站无 / 限流）→ 立刻返回，这是真实结论
//   - 凭据失效（401/403）→ 换下一个账号再试
//   - ok → 立刻返回
//
// 全部账号都凭据失效时，如实返回最后一个错误（并注明试了几个号），
// 而不是谎报成「模型不可用」。
func probeWorkBuddyWithFallback(ctx context.Context, providerID string, cands []*config.Account, model string) ModelProbe {
	if len(cands) == 0 {
		return ModelProbe{Model: model, Status: "error", Msg: "没有可用账号"}
	}
	// 最多试 8 个号：够覆盖坏 token 与额度用尽的号，
	// 又不至于把 65 个模型的探测拖成十几分钟。
	tryN := len(cands)
	if tryN > 8 {
		tryN = 8
	}

	var last ModelProbe
	for i := 0; i < tryN; i++ {
		a := cands[i]
		cust := workbuddy.NewCustomer(a.UID, a.Key(), a.Domain, "", "", providerID == "workbuddy-ai")
		mp := probeWorkBuddyModel(ctx, cust, model)
		mp.Model = model

		if mp.OK || !isCredError(mp) {
			// 真实结论（可用 / 不允许 / 本站无 / 限流 / 空响应），直接采信
			return mp
		}
		last = mp
		// 这个号凭据坏了，换下一个
	}
	// 结论要分清是「凭据坏了」还是「号都没额度」——
	// 前者要重新登录，后者只要换有额度的号再测，处理方式完全不同。
	switch last.Status {
	case "quota":
		last.Msg = truncateStr("试了 "+itoaSmall(tryN)+" 个账号都是额度用尽，换有额度的账号再测："+last.Msg, 160)
	default:
		last.Msg = truncateStr("试了 "+itoaSmall(tryN)+" 个账号都是凭据失效，请重新登录："+last.Msg, 160)
	}
	return last
}

// probeBusinessCode 从上游响应里取业务错误码。
//
// 上游的包裹层次不止一种，实测见过：
//
//	{"code":11158,"msg":"..."}
//	{"error":{"code":11102}}
//	{"error":{"data":{"code":14018,"msg":"额度已用尽..."}}}   ← 最常踩
//	{"data":{"code":6004}}
//
// 之前只解最外层 {code,msg}，14018 这类嵌在 error.data 里的完全读不到，
// 于是所有模型都被兜底成「空响应 → 错误」，面板上就是一片红。
func probeBusinessCode(raw []byte) (int, string) {
	var root map[string]json.RawMessage
	if json.Unmarshal(raw, &root) != nil {
		return 0, ""
	}
	// 依次下钻到候选节点
	nodes := []map[string]json.RawMessage{root}
	for _, k := range []string{"error", "data"} {
		next := make([]map[string]json.RawMessage, 0, len(nodes))
		for _, n := range nodes {
			if sub, ok := n[k]; ok {
				var m map[string]json.RawMessage
				if json.Unmarshal(sub, &m) == nil && m != nil {
					next = append(next, m)
				}
			}
		}
		nodes = append(nodes, next...)
	}
	for _, n := range nodes {
		var code int
		if rawCode, ok := n["code"]; ok {
			if json.Unmarshal(rawCode, &code) == nil && code != 0 {
				return code, nodeMsg(n)
			}
		}
	}
	return 0, ""
}

// nodeMsg 从已解出的 JSON 节点里取人读文案。
func nodeMsg(n map[string]json.RawMessage) string {
	for _, mk := range []string{"msg", "message", "details"} {
		if mv, ok := n[mk]; ok {
			var s string
			if json.Unmarshal(mv, &s) == nil && s != "" {
				return s
			}
		}
	}
	return ""
}

// probeSSEBusinessCode 从 SSE 流里逐帧找业务错误码。
//
// 为什么必须单独做这件事（2026-12-04 实测踩到）：
// WorkBuddy 只吃流式，探测请求拿到的是 SSE。不可用的模型常常这样回：
//
//	data: {"choices":[{"delta":{"role":"assistant","content":""}}]}
//
//	data: {"error":{"data":{"code":14018,"msg":"额度已用尽..."}}}
//
// 原来的 probeBusinessCode 对整个响应体做一次 json.Unmarshal，
// 遇到 SSE 直接报 "invalid character 'd'"，返回 code=0 —— 等于没看见错误码。
// 于是探测落到 streamHasContent，而那里把 role 空帧当成「模型已接受」，
// 最终把额度耗尽 / 不允许的模型统统标成「可用」。
//
// 这里逐行拆 data: 帧，对每帧复用同一套下钻逻辑，命中第一个非 0 码即返回。
func probeSSEBusinessCode(raw []byte) (int, string) {
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		if code, msg := probeBusinessCode([]byte(payload)); code != 0 {
			return code, msg
		}
	}
	return 0, ""
}
