package gateway

import (
	"context"
	"net/http"
	"sort"
	"sync"
	"time"

	"allin/internal/provider"
)

// 供应商端点匿名探测。
//
// 移植自上游 ProviderEndpointProbe.java。
//
// 用途：登录前先确认「这台机器能不能连上这家」。不发认证头、不带凭据，
// 只发 GET / OPTIONS 看有没有 HTTP 响应。
//
// 为什么有用：aTrust / 企业代理 / DNS 污染 / 地域限制这些问题，
// 表现都是「登录失败」，但根因完全不同。先探测能快速定位是网络问题
// 还是账号问题，省得用户反复重登。
//
// 安全边界（照抄上游）：
//   - **只探测官方固定入口**，不代表自定义地址/地区/动态项目可用；
//   - 匿名请求，绝不带 token；
//   - 全局只允许一个探测在跑（避免自己打自己）；
//   - 总预算 10 秒，超时判 timeout。

const (
	// probeBudget 是一次探测的总预算。
	probeBudget = 10 * time.Second
	// probeWorkers 是并发数。
	probeWorkers = 6
)

// ProbeEndpoint 是一个探测端点。
type ProbeEndpoint struct {
	// Role 是角色：website / auth / api。
	Role string `json:"role"`
	// Label 是中文说明。
	Label string `json:"label"`
	// URL 是端点地址。
	URL string `json:"url"`
	// Method 是探测用的方法（GET 或 OPTIONS）。
	Method string `json:"method"`
}

// probeCatalog 是各家的固定入口清单。
//
// 全部照抄上游，不做增删 —— 这是「官方默认入口」的定义。
var probeCatalog = map[string][]ProbeEndpoint{
	"workbuddy": {
		{"website", "网页入口", "https://copilot.tencent.com/login?platform=CLI", "GET"},
		{"auth", "认证服务", "https://copilot.tencent.com/v2/plugin/auth/state?platform=CLI", "OPTIONS"},
		{"api", "模型 API", "https://copilot.tencent.com/v2/chat/completions", "OPTIONS"},
	},
	"workbuddy-ai": {
		{"website", "网页入口", "https://www.workbuddy.ai/profile/keys", "GET"},
		{"api", "模型 API", "https://www.workbuddy.ai/v2/chat/completions", "OPTIONS"},
	},
	"raccoon": {
		{"website", "网页入口", "https://xiaohuanxiong.com/", "GET"},
		{"auth", "登录后服务（模型目录，非独立认证验证）", "https://xiaohuanxiong.com/api/web/llm/v2/model_catalog", "GET"},
		{"api", "模型 API", "https://xiaohuanxiong.com/api/web/llm/v2/chat/completions", "OPTIONS"},
	},
	"trae-cn": {
		{"website", "网页入口", "https://www.trae.cn/", "GET"},
		{"auth", "认证服务", "https://api.trae.cn/trae/api/v3/oauth/ExchangeToken", "OPTIONS"},
		{"api", "模型参数服务", "https://trae-api-cn.mchost.guru/api/ide/v1/get_detail_param", "OPTIONS"},
	},
	"catpaw": {
		{"website", "网页入口", "https://catx.nocode.cn/", "GET"},
		{"auth", "登录配置", "https://catx.nocode.cn/api/gateway/passport/login-config", "OPTIONS"},
		{"api", "对话服务", "https://ai.catpaw.meituan.com/api/agent/conversation/turn", "OPTIONS"},
	},
	"deepseek_web": {
		{"website", "网页入口", "https://chat.deepseek.com/sign_in", "GET"},
		{"auth", "账号服务", "https://chat.deepseek.com/api/v0/users/current", "OPTIONS"},
		{"api", "对话服务", "https://chat.deepseek.com/api/v0/chat/completion", "OPTIONS"},
	},
	"zcode": {
		{"website", "网页入口", "https://zcode.z.ai/", "GET"},
		{"auth", "认证服务", "https://zcode.z.ai/api/v1/oauth/cli/init", "OPTIONS"},
		{"api", "Gift 消息服务", "https://zcode.z.ai/api/v1/zcode-plan/anthropic/v1/messages", "OPTIONS"},
		{"api", "国内 Coding 目录", "https://open.bigmodel.cn/api/coding/paas/v4/models", "OPTIONS"},
		{"api", "国际 Coding 目录", "https://api.z.ai/api/coding/paas/v4/models", "OPTIONS"},
	},
	"qoder_cn": {
		{"website", "网页入口", "https://qoder.cn/device/selectAccounts", "GET"},
		{"auth", "认证服务", "https://openapi.qoder.com.cn/api/v1/deviceToken/poll", "OPTIONS"},
		{"api", "模型目录", "https://gateway.qoder.com.cn/algo/api/v2/model/list?Encode=1", "OPTIONS"},
	},
	"cline": {
		{"website", "网页入口", "https://app.cline.bot/", "GET"},
		{"auth", "设备授权", "https://api.workos.com/user_management/authorize/device", "OPTIONS"},
		{"api", "模型目录", "https://api.cline.bot/api/v1/ai/cline/models", "OPTIONS"},
	},
	"codex": {
		{"website", "网页入口", "https://chatgpt.com/codex", "GET"},
		{"auth", "认证服务", "https://auth.openai.com/oauth/authorize", "OPTIONS"},
		{"api", "模型目录", "https://chatgpt.com/backend-api/codex/models", "OPTIONS"},
	},
	"github-copilot": {
		{"website", "网页入口", "https://github.com/login/device", "GET"},
		{"auth", "设备授权", "https://github.com/login/device/code", "OPTIONS"},
		{"auth", "令牌服务", "https://api.github.com/copilot_internal/v2/token", "OPTIONS"},
		{"api", "模型 API", "https://api.githubcopilot.com/chat/completions", "OPTIONS"},
	},
	"minimax-code": {
		{"website", "网页入口", "https://agent.minimax.cn/", "GET"},
		{"auth", "设备授权", "https://account.minimax.cn/oauth2/device/code", "OPTIONS"},
		{"api", "消息服务", "https://agent.minimax.cn/mavis/api/v1/llm/v1/messages", "OPTIONS"},
	},
	"antigravity": {
		{"website", "网页入口", "https://antigravity.google/", "GET"},
		{"auth", "授权服务", "https://accounts.google.com/o/oauth2/v2/auth", "OPTIONS"},
		{"auth", "令牌服务", "https://oauth2.googleapis.com/token", "OPTIONS"},
		{"api", "项目服务", "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist", "OPTIONS"},
		{"api", "模型服务", "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", "OPTIONS"},
	},
	"deepseek": {
		{"api", "模型目录", "https://api.deepseek.com/v1/models", "OPTIONS"},
		{"api", "推理服务", "https://api.deepseek.com/v1/chat/completions", "OPTIONS"},
	},
	"siliconflow": {
		{"api", "模型目录", "https://api.siliconflow.cn/v1/models", "OPTIONS"},
		{"api", "推理服务", "https://api.siliconflow.cn/v1/chat/completions", "OPTIONS"},
	},
	"openai": {
		{"api", "模型目录", "https://api.openai.com/v1/models", "OPTIONS"},
		{"api", "推理服务", "https://api.openai.com/v1/chat/completions", "OPTIONS"},
	},
	"anthropic": {
		{"api", "模型目录", "https://api.anthropic.com/v1/models", "OPTIONS"},
		{"api", "推理服务", "https://api.anthropic.com/v1/messages", "OPTIONS"},
	},
	"openrouter": {
		{"api", "模型目录", "https://openrouter.ai/api/v1/models", "OPTIONS"},
		{"api", "推理服务", "https://openrouter.ai/api/v1/chat/completions", "OPTIONS"},
	},
	"tencent": {
		{"api", "模型目录", "https://api.hunyuan.cloud.tencent.com/v1/models", "OPTIONS"},
		{"api", "推理服务", "https://api.hunyuan.cloud.tencent.com/v1/chat/completions", "OPTIONS"},
	},
	"loomy": {
		{"website", "网页入口", "https://loomyad.xunfei.cn/", "GET"},
		{"api", "模型 API", "https://loomyad.xunfei.cn/api/v1/chat/completions", "OPTIONS"},
	},
}

// 全局探测锁：同一时刻只允许一个探测在跑。
var (
	probeMu   sync.Mutex
	probeBusy bool
)

// ProbeRow 是单个端点的探测结果。
type ProbeRow struct {
	Role      string `json:"role"`
	Label     string `json:"label"`
	URL       string `json:"url"`
	Method    string `json:"method"`
	Reachable bool   `json:"reachable"`
	Status    int    `json:"status"`
	ElapsedMS int64  `json:"elapsedMs"`
	ErrorKind string `json:"errorKind,omitempty"`
	Message   string `json:"message,omitempty"`
}

// ProbeResult 是一次探测的汇总。
type ProbeResult struct {
	OK        bool       `json:"ok"`
	Provider  string     `json:"provider"`
	Scope     string     `json:"scope"`
	ScopeNote string     `json:"scopeNote"`
	Verdict   string     `json:"verdict"`
	Summary   string     `json:"summary"`
	CheckedAt int64      `json:"checkedAt"`
	Results   []ProbeRow `json:"results"`
}

// SupportsEndpointProbe 判断这家是否有探测清单。
func SupportsEndpointProbe(providerID string) bool {
	_, ok := probeCatalog[providerID]
	return ok
}

// SupportedProbeProviders 返回支持探测的供应商列表。
func SupportedProbeProviders() []string {
	out := make([]string, 0, len(probeCatalog))
	for k := range probeCatalog {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ProbeProvider 匿名探测某家的所有固定入口。
func ProbeProvider(ctx context.Context, providerID string) *ProbeResult {
	endpoints, ok := probeCatalog[providerID]
	if !ok {
		return &ProbeResult{OK: false, Provider: providerID, Verdict: "unsupported",
			Summary: "不支持的供应商"}
	}

	// 全局只允许一个探测
	probeMu.Lock()
	if probeBusy {
		probeMu.Unlock()
		return &ProbeResult{OK: false, Provider: providerID, Verdict: "busy",
			Summary: "诊断资源繁忙，请稍后重试"}
	}
	probeBusy = true
	probeMu.Unlock()
	defer func() {
		probeMu.Lock()
		probeBusy = false
		probeMu.Unlock()
	}()

	start := time.Now()
	deadline := start.Add(probeBudget)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	rows := make([]ProbeRow, len(endpoints))
	sem := make(chan struct{}, probeWorkers)
	var wg sync.WaitGroup

	for i, ep := range endpoints {
		wg.Add(1)
		go func(i int, ep ProbeEndpoint) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				rows[i] = ProbeRow{
					Role: ep.Role, Label: ep.Label, URL: ep.URL, Method: ep.Method,
					ErrorKind: "timeout", Message: "诊断超时",
				}
				return
			}
			rows[i] = probeOne(ctx, ep)
		}(i, ep)
	}
	wg.Wait()

	reached := 0
	for _, r := range rows {
		if r.Reachable {
			reached++
		}
	}
	verdict := "partial"
	switch {
	case reached == len(rows):
		verdict = "reachable"
	case reached == 0:
		verdict = "unreachable"
	}

	return &ProbeResult{
		OK:        true,
		Provider:  providerID,
		Scope:     "official-defaults",
		ScopeNote: "探测官方固定入口，不代表自定义地址、地区或动态项目的可用性",
		Verdict:   verdict,
		Summary:   itoa(len(rows)) + " 个端点中 " + itoa(reached) + " 个收到 HTTP 响应",
		CheckedAt: start.UnixMilli(),
		Results:   rows,
	}
}

// probeOne 探测单个端点。
//
// 关键：**不带任何认证头**。只要有 HTTP 响应（任何状态码）就算可达 ——
// 401 也说明网络通，只是没认证。
func probeOne(ctx context.Context, ep ProbeEndpoint) ProbeRow {
	row := ProbeRow{
		Role: ep.Role, Label: ep.Label, URL: ep.URL, Method: ep.Method,
	}
	t0 := time.Now()

	req, err := http.NewRequestWithContext(ctx, ep.Method, ep.URL, nil)
	if err != nil {
		row.ErrorKind = "request"
		row.Message = "请求构造失败"
		return row
	}
	// 只带最小头，不带任何凭据
	req.Header.Set("User-Agent", "allin-go/"+BuildVersion)

	resp, err := provider.HTTPClient.Do(req)
	row.ElapsedMS = time.Since(t0).Milliseconds()
	if err != nil {
		row.ErrorKind = string(TransportFailureKind(err))
		row.Message = FailureKindLabel(TransportFailureKind(err))
		return row
	}
	defer resp.Body.Close()
	// 有 HTTP 响应就算可达，不看状态码
	row.Reachable = true
	row.Status = resp.StatusCode
	return row
}

// handleEndpointProbe 处理端点探测请求。
//
//	GET /api/providers/endpoint-probe?provider=workbuddy
//	GET /api/providers/endpoint-probe            列出支持的供应商
func (s *Server) handleEndpointProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	pid := r.URL.Query().Get("provider")
	if pid == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"supported": SupportedProbeProviders(),
			"note":      "传 ?provider=<id> 开始探测。只探测官方固定入口，不发认证头。",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), probeBudget+2*time.Second)
	defer cancel()
	res := ProbeProvider(ctx, pid)
	writeJSON(w, http.StatusOK, res)
}
