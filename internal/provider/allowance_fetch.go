package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"allin/internal/provider/catpaw"
	"allin/internal/provider/cline"
	"allin/internal/provider/codex"
	"allin/internal/provider/copilot"
	"allin/internal/provider/doubaowork"
	"allin/internal/provider/loomy"
	"allin/internal/provider/minimax"
	"allin/internal/provider/qoder"
	"allin/internal/provider/raccoon"
	"allin/internal/provider/trae"
	"allin/internal/provider/workbuddy"
	"allin/internal/provider/zcode"
)

// 各供应商额度查询的拉取层。
//
// 对齐上游 GatewayServer.fetchBillingAllowance 的分发方式：
// 一个统一入口按 provider kind 分发到各家实现，返回统一的 *Allowance。
//
// 设计原则（照抄上游）：
//   - 读不到返回 (nil, nil)，不算错误 —— 面板显示「未知」，选号放行；
//   - 凭据失效返回 ErrAllowanceAuth，调用方据此打 needRelogin；
//   - 网络错误原样返回，调用方做退避，不要打 needRelogin。

// ErrAllowanceAuth 表示上游明确拒绝了这份凭据（401/403）。
var ErrAllowanceAuth = errors.New("额度查询：凭据已失效")

// ErrAllowanceUnsupported 表示这家没有可用的额度接口。
var ErrAllowanceUnsupported = errors.New("额度查询：该供应商不支持")

// AllowanceAccount 是查询额度所需的最小账号信息。
//
// 不复用 config.Account：本包不认识 config 包（同 workbuddy.Customer 的理由）。
type AllowanceAccount struct {
	ID       string
	Name     string
	Type     string
	Access   string
	Token    string
	Refresh  string
	UID      string
	Domain   string
	Group    string
	Device   string
	Realm    string
	Expires  int64
	Machine  string
	PublicK  string
	PrivateK string
}

// allowanceHTTP 是额度查询用的客户端。
//
// 超时给 20 秒：MiniMax 上游要串两次探测（3s+5s），
// 加上 TLS 握手，给 10 秒会误判成失败。
//
// Transport 必须用 sharedTransport（带内置 CA 的那份）：静态二进制在
// Android 上找不到系统根证书（证书在 /system/etc/security/cacerts，
// 而 Go 只认 /etc/ssl/certs），用默认 Transport 会全员 x509 失败。
var allowanceHTTP = &http.Client{Timeout: 20 * time.Second}

// allowanceClientFor 返回该供应商包自己的客户端。
//
// 各包的 HTTPClient 在 provider.init 里统一挂上了带内置 CA 的 sharedTransport，
// 直接复用它们最稳：既拿到正确的根证书，又共享连接池。
func allowanceClientFor(kind string) *http.Client {
	switch NormalizeKind(kind) {
	case KindWorkBuddy:
		return workbuddy.HTTPClient
	case KindCodex:
		return codex.HTTPClient
	case KindCline:
		return cline.HTTPClient
	case KindCopilot:
		return copilot.HTTPClient
	case KindCatPaw:
		return catpaw.HTTPClient
	case KindQoder:
		return qoder.HTTPClient
	case KindRaccoon:
		return raccoon.HTTPClient
	case KindMiniMax:
		return minimax.HTTPClient
	case KindLoomy:
		return loomy.HTTPClient
	case KindTrae, "trae-cn":
		return trae.HTTPClient
	case KindZCode:
		return zcode.HTTPClient
	case KindDoubaoWork:
		return allowanceHTTP
	}
	ensureAllowanceTransport()
	return allowanceHTTP
}

// initAllowanceTransport 在 provider.init 之后把共享 Transport 挂上去。
// 用 init 保证顺序：本文件与 provider.go 同包，init 按文件名序执行，
// allowance_* 排在 provider.go 之前，所以这里延后到第一次使用前设置。
func init() {
	// 延迟到 provider.init 跑完：用一个小函数在首次调用时兜底，
	// 见 ensureAllowanceTransport。
}

var allowanceTransportReady bool

// ensureAllowanceTransport 保证 allowanceHTTP 用的是带内置 CA 的 Transport。
func ensureAllowanceTransport() {
	if allowanceTransportReady {
		return
	}
	if tr, ok := HTTPClient.Transport.(*http.Transport); ok && tr != nil {
		allowanceHTTP.Transport = tr
	}
	allowanceTransportReady = true
}

// FetchAllowance 按供应商类型查询账号额度。
//
// kind 传 provider.Kind* 常量（workbuddy / codex / cline / ...）。
func FetchAllowance(ctx context.Context, kind string, acc *AllowanceAccount) (*Allowance, error) {
	if acc == nil {
		return nil, errors.New("额度查询：账号为空")
	}
	now := time.Now().UnixMilli()
	switch NormalizeKind(kind) {
	case KindWorkBuddy:
		return fetchAllowanceWorkBuddy(ctx, acc, now)
	case KindCodex:
		return fetchAllowanceCodex(ctx, acc, now)
	case KindCline:
		return fetchAllowanceCline(ctx, acc, now)
	case KindCopilot:
		return fetchAllowanceCopilot(ctx, acc, now)
	case KindCatPaw:
		return fetchAllowanceCatPaw(ctx, acc, now)
	case KindQoder:
		return fetchAllowanceQoder(ctx, acc, now)
	case KindRaccoon:
		return fetchAllowanceRaccoon(ctx, acc, now)
	case KindMiniMax:
		return fetchAllowanceMiniMax(ctx, acc, now)
	case KindLoomy:
		return fetchAllowanceLoomy(ctx, acc, now)
	case KindTrae, "trae-cn":
		return fetchAllowanceTrae(ctx, acc, now)
	case KindZCode:
		return fetchAllowanceZCode(ctx, acc, now)
	case KindDoubaoWork:
		return fetchAllowanceDoubaoWork(ctx, acc, now)
	}
	return nil, ErrAllowanceUnsupported
}

// SupportsAllowance 判断这家是否接了额度查询。
func SupportsAllowance(kind string) bool {
	switch NormalizeKind(kind) {
	case KindWorkBuddy, KindCodex, KindCline, KindCopilot, KindCatPaw,
		KindQoder, KindRaccoon, KindMiniMax, KindLoomy, KindTrae, "trae-cn", KindZCode,
		KindDoubaoWork:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// 通用 HTTP 辅助
// ---------------------------------------------------------------------------

// doJSON 发一个 GET/POST，把响应解析成 map。
//
// 401/403 统一翻译成 ErrAllowanceAuth，让上层能区分「凭据失效」和「网络抖动」。
func doJSON(ctx context.Context, method, url string, headers map[string]string, body io.Reader, maxBytes int64) (map[string]any, int, error) {
	return doJSONWith(ctx, allowanceHTTP, method, url, headers, body, maxBytes)
}

// doJSONWith 用指定的 client 发请求。
func doJSONWith(ctx context.Context, client *http.Client, method, url string, headers map[string]string, body io.Reader, maxBytes int64) (map[string]any, int, error) {
	ensureAllowanceTransport()
	if client == nil {
		client = allowanceHTTP
	}
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, resp.StatusCode, ErrAllowanceAuth
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("额度查询 HTTP %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("额度响应解析失败: %w", err)
	}
	return out, resp.StatusCode, nil
}

func bearer(tok string) map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + tok,
		"Accept":        "application/json",
	}
}

// ---------------------------------------------------------------------------
// 各家实现
// ---------------------------------------------------------------------------

// fetchAllowanceCodex 查 Codex 的 rate_limit。
func fetchAllowanceCodex(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	cli := allowanceClientFor(KindCodex)
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return nil, nil
	}
	h := map[string]string{
		"Authorization": "Bearer " + tok,
		"Accept":        "application/json",
		"User-Agent":    "codex-cli/0.159.0",
	}
	raw, _, err := doJSONWith(ctx, cli, http.MethodGet, "https://chatgpt.com/backend-api/wham/usage", h, nil, 1<<20)
	if err != nil {
		return nil, err
	}
	return allowanceFromCodex(raw, now), nil
}

// fetchAllowanceCline 查 Cline 的余额与套餐限额。
//
// 上游（ClineAuth.fetchUsage）是三步，缺一步都读不到余额：
//  1. GET /users/me            拿 clineUserId（依次取 clineUserId / subject / id）
//  2. GET /users/{id}/balance  拿 balance（微单位，除以 1e6 得美元）
//  3. GET /users/me/plan/usage-limits  拿 limits[]
//
// 注意第 2 步的路径里带 userId，不是 /users/me/balance —— 之前写错成后者，
// 结果 Cline 的余额永远读不到。
//
// oauth 类型的 token 要加 WorkOS 前缀。
func fetchAllowanceCline(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	cli := allowanceClientFor(KindCline)
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return nil, nil
	}
	bearer := tok
	// 上游 WORKOS_PREFIX；oauth 类型的 token 需要前缀
	if acc.Type == "oauth" && !strings.HasPrefix(strings.ToLower(bearer), "workos:") {
		bearer = "workos:" + bearer
	}
	h := map[string]string{
		"Authorization": "Bearer " + bearer,
		"Accept":        "application/json",
	}
	authErr := 0
	merged := map[string]any{}

	// 1. identity → userId
	userId := ""
	if raw, _, err := doJSONWith(ctx, cli, http.MethodGet, "https://api.cline.bot/api/v1/users/me", h, nil, 1<<20); err == nil {
		data := raw
		if d, ok := raw["data"].(map[string]any); ok {
			data = d
		}
		for _, k := range []string{"clineUserId", "subject", "id"} {
			if v, ok := data[k].(string); ok && strings.TrimSpace(v) != "" {
				userId = strings.TrimSpace(v)
				break
			}
		}
	} else if errors.Is(err, ErrAllowanceAuth) {
		authErr++
	}

	// 2. balance（必须带 userId）
	if userId != "" {
		url := "https://api.cline.bot/api/v1/users/" + url.PathEscape(userId) + "/balance"
		if raw, _, err := doJSONWith(ctx, cli, http.MethodGet, url, h, nil, 1<<20); err == nil {
			data := raw
			if d, ok := raw["data"].(map[string]any); ok {
				data = d
			}
			// balance 是微单位
			if units := nonneg(data["balance"]); units != nil {
				merged["balanceUSD"] = *units / 1e6
			}
		} else if errors.Is(err, ErrAllowanceAuth) {
			authErr++
		}
	}

	// 3. limits
	if raw, _, err := doJSONWith(ctx, cli, http.MethodGet, "https://api.cline.bot/api/v1/users/me/plan/usage-limits", h, nil, 1<<20); err == nil {
		data := raw
		if d, ok := raw["data"].(map[string]any); ok {
			data = d
		}
		if limits, ok := data["limits"]; ok {
			merged["limits"] = limits
		}
	} else if errors.Is(err, ErrAllowanceAuth) {
		authErr++
	}

	if authErr >= 3 {
		return nil, ErrAllowanceAuth
	}
	if len(merged) == 0 {
		return nil, nil
	}
	return allowanceFromCline(merged, now), nil
}

// fetchAllowanceCopilot 查 GitHub Copilot 配额。
//
// 注意：用的是 GitHub OAuth token（refresh 字段），不是推理 token。
func fetchAllowanceCopilot(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	cli := allowanceClientFor(KindCopilot)
	tok := acc.Refresh
	if tok == "" {
		tok = acc.Access
	}
	if tok == "" {
		return nil, nil
	}
	h := map[string]string{
		"Authorization":          "token " + tok,
		"Accept":                 "application/json",
		"User-Agent":             "GitHubCopilotChat/0.68.0",
		"Editor-Version":         "vscode/1.140.0",
		"Editor-Plugin-Version":  "copilot-chat/0.68.0",
		"Copilot-Integration-Id": "vscode-chat",
	}
	raw, _, err := doJSONWith(ctx, cli, http.MethodGet, "https://api.github.com/copilot_internal/user", h, nil, 1<<20)
	if err != nil {
		return nil, err
	}
	return allowanceFromCopilot(raw, now), nil
}

// fetchAllowanceCatPaw 查妙手余额。
func fetchAllowanceCatPaw(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	cli := allowanceClientFor(KindCatPaw)
	tok := acc.Token
	if tok == "" {
		tok = acc.Access
	}
	if tok == "" {
		return nil, nil
	}
	h := map[string]string{
		"Accept":       "application/json",
		"X-Auth-Token": tok,
	}
	raw, _, err := doJSONWith(ctx, cli, http.MethodGet, "https://catx.nocode.cn/api/gateway/credit/balance", h, nil, 1<<20)
	if err != nil {
		return nil, err
	}
	return allowanceFromCatPaw(raw, now), nil
}

// fetchAllowanceQoder 查 Qoder 三个顺序池。
func fetchAllowanceQoder(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	cli := allowanceClientFor(KindQoder)
	tok := acc.Device
	if tok == "" {
		tok = acc.Access
	}
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return nil, nil
	}
	h := bearer(tok)
	raw, _, err := doJSONWith(ctx, cli, http.MethodGet, "https://gateway.qoder.com.cn/sash/api/v2/me/usage", h, nil, 1<<20)
	if err != nil {
		return nil, err
	}
	return allowanceFromQoder(raw, now), nil
}

// fetchAllowanceRaccoon 查小浣熊积分。
func fetchAllowanceRaccoon(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	cli := allowanceClientFor(KindRaccoon)
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return nil, nil
	}
	h := bearer(tok)
	raw, _, err := doJSONWith(ctx, cli, http.MethodGet, "https://xiaohuanxiong.com/api/web/points/v1/balance", h, nil, 1<<20)
	if err != nil {
		return nil, err
	}
	// 实测响应（2026-11-29）：
	//   {"code":0,"data":{"available_points":2944,"daily_points":261,
	//                      "reward_points":2683,"topup_points":0,...}}
	// 字段名是 available_points，不是上游 Java 版注释里的 available。
	// 两种都认，优先取实测到的那个。
	data, _ := raw["data"].(map[string]any)
	if data == nil {
		data = raw
	}
	var available *float64
	for _, k := range []string{"available_points", "available", "points", "balance", "credit"} {
		if v := nonneg(data[k]); v != nil {
			available = v
			break
		}
	}
	if available == nil {
		return nil, nil
	}
	var daily *float64
	for _, k := range []string{"daily_points", "daily"} {
		if v := nonneg(data[k]); v != nil {
			daily = v
			break
		}
	}
	out := newAllowance("credits", now)
	out.Remaining = available
	if daily != nil {
		out.DailyGrantRemaining = daily
	}
	return out, nil
}

// fetchAllowanceMiniMax 查 MiniMax CN M Plan 额度。
//
// 上游串两个端点，第一个 3 秒超时、第二个 5 秒，任一个成功即可。
func fetchAllowanceMiniMax(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	cli := allowanceClientFor(KindMiniMax)
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return nil, nil
	}
	h := bearer(tok)
	if acc.Group != "" {
		h["X-Group-Id"] = acc.Group
	}
	paths := []string{
		"/backend/account/token_plan/remains_percent",
		"/v1/api/openplatform/coding_plan/remains",
	}
	authErr := 0
	for _, p := range paths {
		raw, _, err := doJSONWith(ctx, cli, http.MethodGet, "https://www.minimaxi.com"+p, h, nil, 1<<20)
		if err != nil {
			if errors.Is(err, ErrAllowanceAuth) {
				authErr++
			}
			continue
		}
		if rows, ok := raw["model_remains"].([]any); ok && len(rows) > 0 {
			return allowanceFromMiniMax(raw, now), nil
		}
	}
	if authErr >= len(paths) {
		return nil, ErrAllowanceAuth
	}
	return nil, nil
}

// fetchAllowanceLoomy 查讯飞 Loomy 钱包。
func fetchAllowanceLoomy(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	// Loomy 的 usage 走签名请求，已有 loomy.Usage 实现，这里做薄包装。
	la := &loomyAccountShim{ID: acc.ID, Name: acc.Name, Token: acc.Token, ExpiresAt: acc.Expires}
	w, err := loomyUsage(ctx, la)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, nil
	}
	return allowanceFromLoomy(w.Permanent, w.DailyLimit, w.DailyRemaining, w.Daily, now), nil
}

// fetchAllowanceTrae 查 Trae 的套餐额度。
//
// 上游 fetchTraeAllowance 打的是：
//
//	POST /trae/api/v2/pay/ide_user_ent_usage  {"require_usage":true,"req_source":0}
//
// 响应里 user_entitlement_pack_list 每个包有：
//
//	entitlement_base_info.quota.credits_limit   （-1 表示无限）
//	usage.credits_amount                         （已用）
//	entitlement_base_info.end_time / expire_time （到期）
//
// 上游的取舍：
//   - 任一包 credits_limit == -1 → unlimited，直接返回
//   - limit > 0 → 出一个 Credits 窗口
//   - limit == 0 但有明确额度声明 → remaining=0
//   - 包列表为空或全是功能包 → 未知（nil）
func fetchAllowanceTrae(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	if acc.Token == "" {
		return nil, nil
	}
	// uid 缺失时从 token 里解（同签到路径的理由）
	uid := acc.UID
	if uid == "" {
		uid = trae.UIDFromToken(acc.Token)
	}
	ta := &trae.Account{
		UID:        uid,
		Token:      acc.Token,
		DeviceID:   acc.Device,
		MachineID:  acc.Machine,
		PublicKey:  acc.PublicK,
		PrivateKey: acc.PrivateK,
		Expires:    acc.Expires,
		Name:       acc.Name,
	}
	body := []byte(`{"require_usage":true,"req_source":0}`)
	// 上游 TraeAuth.AUTH_HOST = https://api.trae.cn（不是 mchost.guru，那是模型域）
	url := "https://api.trae.cn/trae/api/v2/pay/ide_user_ent_usage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	for k, v := range trae.Headers(ta) {
		req.Header.Set(k, v)
	}
	resp, err := trae.DoFingerprinted(req, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, ErrAllowanceAuth
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Trae 额度查询 HTTP %d", resp.StatusCode)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("Trae 额度响应解析失败: %w", err)
	}
	// 上游把业务数据包在 data 里，兼容顶层
	if d, ok := doc["data"].(map[string]any); ok {
		doc = d
	}
	return allowanceFromTrae(doc, now), nil
}

// allowanceFromTrae 解析 Trae 的 entitlement pack 列表。
func allowanceFromTrae(raw map[string]any, now int64) *Allowance {
	if raw == nil {
		return nil
	}
	packs, ok := raw["user_entitlement_pack_list"].([]any)
	if !ok {
		return nil
	}
	var limit, used float64
	unlimited := false
	knownLimit := false
	var soonest int64

	for _, it := range packs {
		pack, ok := it.(map[string]any)
		if !ok {
			continue
		}
		base, _ := pack["entitlement_base_info"].(map[string]any)
		var quota map[string]any
		if base != nil {
			quota, _ = base["quota"].(map[string]any)
		}
		var packLimit *float64
		if quota != nil {
			packLimit = traeNum(quota["credits_limit"])
		}
		if packLimit == nil {
			continue
		}
		if *packLimit == -1 {
			unlimited = true
		} else if *packLimit >= 0 {
			knownLimit = true
			limit += *packLimit
		}
		if usage, ok := pack["usage"].(map[string]any); ok {
			if u := traeNum(usage["credits_amount"]); u != nil && *u > 0 {
				used += *u
			}
		}
		var end any
		if base != nil {
			end = base["end_time"]
			if end == nil {
				end = base["expire_time"]
			}
		}
		if end == nil {
			end = pack["end_time"]
		}
		if ms := traeExpiry(end); ms > 0 && (soonest == 0 || ms < soonest) {
			soonest = ms
		}
	}

	out := newAllowance("credits", now)
	if unlimited {
		out.Remaining = nil
		out.Windows = append(out.Windows, AllowanceWindow{Name: "Credits", Unit: "credits"})
		return out
	}
	if limit > 0 {
		remaining := limit - used
		if remaining < 0 {
			remaining = 0
		}
		w := AllowanceWindow{
			Name:      "Credits",
			Unit:      "credits",
			Remaining: f64(remaining),
			Total:     f64(limit),
		}
		if soonest > 0 {
			w.ResetAt = soonest
		}
		out.Windows = append(out.Windows, w)
		out.Remaining = f64(remaining)
		return out
	}
	if knownLimit {
		// 明确声明了 0 额度
		out.Remaining = f64(0)
		return out
	}
	// 全是功能包，没有额度概念 → 未知
	return nil
}

// traeNum 取数值（可能给的是字符串）。
func traeNum(v any) *float64 {
	switch x := v.(type) {
	case float64:
		if x == x && x > -1e300 && x < 1e300 {
			return &x
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return &f
		}
	}
	return nil
}

// traeExpiry 把到期时间统一成毫秒。
func traeExpiry(v any) int64 {
	switch x := v.(type) {
	case float64:
		n := int64(x)
		if n > 1e12 {
			return n
		}
		if n > 1e9 {
			return n * 1000
		}
	case string:
		for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, x); err == nil {
				return t.UnixMilli()
			}
		}
	}
	return 0
}

// fetchAllowanceZCode 查 ZCode 的 gift / Start Plan 额度。
//
// 关键：gift 额度挂在 session JWT 上，不是 API Key 上。
// 所以这里的「凭据」是 acc.Refresh（存 JWT），不是 acc.Access（存 API Key）。
//
// 上游语义：gift 余额只算「活着的计划」下的包，plan 过期或未开始都不算。
func fetchAllowanceZCode(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	// JWT 存在 refresh 字段（API Key 是 access，花不到 gift）
	jwt := acc.Refresh
	if jwt == "" {
		// 也允许把 JWT 直接放在 access 里（用户手动导入时可能这么填）
		if strings.Count(acc.Access, ".") == 2 {
			jwt = acc.Access
		}
	}
	if jwt == "" {
		return nil, nil
	}
	za := &zcode.Account{
		ID:     acc.ID,
		Name:   acc.Name,
		Site:   acc.Realm,
		JWT:    jwt,
		Device: acc.Device,
		Key:    acc.Access,
	}
	bal, err := zcode.FetchBalance(ctx, za)
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), "HTTP 403") {
			return nil, ErrAllowanceAuth
		}
		return nil, err
	}
	if bal == nil {
		return nil, nil
	}
	out := newAllowance("credits", now)
	out.Remaining = f64(zcodeRound2(bal.Remaining))
	if bal.Total > 0 {
		w := AllowanceWindow{
			Name:      "gift",
			Unit:      "credits",
			Remaining: f64(zcodeRound2(bal.Remaining)),
			Total:     f64(zcodeRound2(bal.Total)),
		}
		if bal.Total > 0 {
			w.RemainingPercent = f64(zcodeRound2(100 * bal.Remaining / bal.Total))
		}
		out.Windows = append(out.Windows, w)
	}
	return out, nil
}

// zcodeRound2 保留两位小数，避免浮点噪声进面板。
func zcodeRound2(v float64) float64 {
	return math.Round(v*100) / 100
}

// fetchAllowanceWorkBuddy 查 WorkBuddy 积分，复用已有实现。
func fetchAllowanceWorkBuddy(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return nil, nil
	}
	sum, err := workbuddyCredits(ctx, acc.UID, tok, acc.Domain, acc.Realm)
	if err != nil {
		return nil, err
	}
	if sum == nil {
		return nil, nil
	}
	out := newAllowance("credits", now)
	rem := sum.Remaining
	out.Remaining = &rem
	if sum.ResetAt > 0 {
		if len(out.Windows) == 0 {
			out.Windows = append(out.Windows, AllowanceWindow{
				Name:      "credits",
				Unit:      "credits",
				Remaining: &rem,
				ResetAt:   sum.ResetAt * 1000,
			})
		}
	}
	return out, nil
}

// kind 常量别名，避免本文件直接依赖字符串拼写。
var _ = strings.TrimSpace

// fetchAllowanceDoubaoWork 查豆包工作的额度。
//
// 归一化逻辑全在 doubaowork.FetchAllowance 里（四类数据源合并），
// 这里只负责把 config.Account 转成该包的 Account 再翻译结果。
func fetchAllowanceDoubaoWork(ctx context.Context, acc *AllowanceAccount, now int64) (*Allowance, error) {
	if acc == nil {
		return nil, ErrAllowanceUnsupported
	}
	cookie := acc.Access
	if cookie == "" {
		cookie = acc.Token
	}
	da := &doubaowork.Account{
		Cookie: cookie, BotID: acc.Domain, CampaignGroup: acc.Realm,
	}
	res, err := doubaowork.FetchAllowance(ctx, da)
	if err != nil {
		return nil, err
	}
	out := &Allowance{
		Kind: res.Kind, Scope: res.Scope, Unit: res.Unit,
		ObservedAt: res.ObservedAt,
	}
	if res.Remaining > 0 || res.Total > 0 {
		rem := res.Remaining
		out.Remaining = &rem
	}
	for _, w := range res.Windows {
		item := AllowanceWindow{
			Name:  w.Name,
			Unit:  w.Unit,
			Aside: w.Aside,
		}
		// 只有真读到数字才填指针（区分「明确 0」与「上游没给」）
		if w.Remaining > 0 || w.Total > 0 {
			rem := w.Remaining
			item.Remaining = &rem
		}
		if w.Total > 0 {
			tot := w.Total
			item.Total = &tot
		}
		if w.RemainingPercent > 0 || w.Total > 0 {
			pct := w.RemainingPercent
			item.RemainingPercent = &pct
		}
		// 重置/到期时间：有就用毫秒时间戳
		if w.ResetAt > 0 {
			item.ResetAt = w.ResetAt
		} else if w.RunsOutAt > 0 {
			item.ResetAt = w.RunsOutAt
		}
		out.Windows = append(out.Windows, item)
	}
	return out, nil
}
