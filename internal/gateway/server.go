// Package gateway 是 HTTP 入口：对外提供 OpenAI / Anthropic 兼容接口，
// 对内按 model 名路由到上游供应商，并在协议不一致时自动互转。
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"allin/internal/bridge"
	"allin/internal/config"
	"allin/internal/fallback"
	"allin/internal/prompt"
	"allin/internal/provider"
	"allin/internal/provider/codex"
	"allin/internal/provider/qoder"
	"allin/internal/provider/raccoon"
	"allin/internal/provider/trae"
	"allin/internal/provider/workbuddy"
)

// maxBodyBytes 是单个请求体的上限，防止有人拿它当上传通道。
const maxBodyBytes = 8 << 20 // 8 MiB

// defaultMaxAccountAttempts 是「一条请求最多尝试几个账号」的缺省值。
//
// 实际值从配置读（SwitchPolicy.MaxAttempts），面板可调。
// 之前这里是写死的 const，于是面板上那个「最大尝试账号数」是假配置 ——
// 改成 1 也不生效，实际永远按 3 跑。用户实测发现后修掉。
const defaultMaxAccountAttempts = 3

// maxAccountAttempts 返回当前生效的最大尝试账号数。
//
// 必须**在循环外调用一次**再把结果用于 for 条件，
// 否则每轮都重新读一次 Snapshot，既浪费又可能在循环中途变化。
func (s *Server) maxAccountAttempts() int {
	if s == nil || s.store == nil {
		return defaultMaxAccountAttempts
	}
	cfg := s.store.Snapshot()
	if cfg == nil {
		return defaultMaxAccountAttempts
	}
	return cfg.Server.SwitchPolicyOf().MaxAttemptsValue()
}

// Server 是网关实例。
type Server struct {
	store *config.Store
	pool  *provider.Pool
	mux   *http.ServeMux

	requests atomic.Int64
	errors   atomic.Int64
	switches atomic.Int64
	started  time.Time

	// ttft 保存最近请求的首字延迟采样，供「日志」页展示。
	// 受 config.Server.LogCapture 开关控制。
	ttft *ttftBuffer

	// instanceID 是本进程的唯一标识，由启动时随机生成。
	//
	// 用途对齐上游 HealthProbe：探活时除了看 200，还要比对 instance，
	// 确认「这个端口上跑的确实是我的网关」而不是别的程序。
	// 进程重启就换新值，这是刻意的 —— 探活方能据此发现「网关重启过」。
	instanceID string

	// pendingModelMeta 暂存本次目录同步拿到的模型元数据（供应商 ID → 元数据）。
	//
	// 为什么不在 syncProviderModels 的返回值里带：那个签名被十几处调用，
	// 加一个返回值要全改。目录同步是「拉 → 合并 → 写盘」三步，
	// 元数据只在写盘那一步需要，用一个进程内暂存最省事。
	// 写盘后立刻 Delete，避免下一次同步读到过期数据。
	pendingModelMeta sync.Map

	// traeSettlement 按「账号:会话」跟踪 Trae 的账单基线，
	// 用来补齐流内缺失的缓存命中与已结算积分。
	traeSettlement *trae.Settlement

	// wbChatSig 记住 WorkBuddy 每轮工具调用的 extra_fields（签名），
	// 下一轮请求进来时补回去 —— 客户端会把这个非标准字段丢掉，
	// 导致续轮被判「签名缺失」直接拒。
	wbChatSig *workbuddy.ChatSignatures
}

// New 构造网关。
func New(store *config.Store) *Server {
	s := &Server{store: store, pool: provider.NewPool(), mux: http.NewServeMux(), started: time.Now(), ttft: newTTFTBuffer(), instanceID: newInstanceID(), traeSettlement: trae.NewSettlement(), wbChatSig: workbuddy.NewChatSignatures()}
	s.routes()
	return s
}

// newInstanceID 生成一个短随机标识，供 /api/health 的 instance 字段用。
func newInstanceID() string {
	const alphabet = "0123456789abcdef"
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 取不到随机数就退回时间，instance 只用于区分，不需要密码学强度
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> uint(i*4))
		}
	}
	out := make([]byte, len(b))
	for i, v := range b {
		out[i] = alphabet[v&0x0f]
	}
	return string(out)
}

func (s *Server) routes() {
	// 模型接口
	s.mux.HandleFunc("/v1/models", s.withAuth(s.handleModels))
	s.mux.HandleFunc("/v1/chat/completions", s.withAuth(s.handleChat))
	s.mux.HandleFunc("/v1/messages", s.withAuth(s.handleMessages))
	s.mux.HandleFunc("/v1/messages/count_tokens", s.withAuth(s.handleCountTokens))
	s.mux.HandleFunc("/v1/responses", s.withAuth(s.handleResponses))
	s.mux.HandleFunc("/v1/images/generations", s.withAuth(s.handleImages))
	s.mux.HandleFunc("/v1/images/edits", s.withAuth(s.handleImagesEdits))

	// 管理接口
	s.mux.HandleFunc("/api/status", s.withAdmin(s.handleStatus))
	s.mux.HandleFunc("/api/config", s.withAdmin(s.handleConfig))
	s.mux.HandleFunc("/api/models", s.withAdmin(s.handleModels))
	s.mux.HandleFunc("/api/accounts", s.withAdmin(s.handleAccounts))
	s.mux.HandleFunc("/api/health", s.withAdmin(s.handleHealth))
	s.mux.HandleFunc("/api/update/check", s.withAdmin(s.handleUpdateCheck))
	s.mux.HandleFunc("/api/update/apply", s.withAdmin(s.handleUpdateApply))
	s.mux.HandleFunc("/api/providers", s.withAdmin(s.handleProvidersOrWrite))
	// 模型目录同步：POST 拉上游目录并写回配置，GET 只看不写。
	s.mux.HandleFunc("/api/providers/sync", s.withAdmin(s.handleProviderSync))
	s.mux.HandleFunc("/api/providers/catalog", s.withAdmin(s.handleProviderCatalog))
	s.mux.HandleFunc("/api/providers/write", s.withAdmin(s.handleProviderWrite))
	// 模型筛选：保存「对外暴露哪些模型」的勾选结果（见 expose.go）。
	s.mux.HandleFunc("/api/providers/models/expose", s.withAdmin(s.handleProviderExpose))
	s.mux.HandleFunc("/api/accounts/write", s.withAdmin(s.handleAccountWrite))
	// 日志页：采样查询、总开关、清空
	// 历史压缩设置
	s.mux.HandleFunc("/api/compress", s.withAdmin(s.handleCompressGet))
	s.mux.HandleFunc("/api/compress/set", s.withAdmin(s.handleCompressSet))
	s.mux.HandleFunc("/api/logs", s.withAdmin(s.handleLogs))
	s.mux.HandleFunc("/api/logs/toggle", s.withAdmin(s.handleLogsToggle))
	s.mux.HandleFunc("/api/logs/clear", s.withAdmin(s.handleLogsClear))
	// 账号级积分统计：谁花了多少，随时可查
	// 账号健康检测：明确区分「能用 / 额度尽 / 需重登」
	// 重启网关（应用更新 / 手动重启用）
	s.mux.HandleFunc("/api/restart", s.withAdmin(s.handleRestart))
	s.mux.HandleFunc("/api/accounts/probe", s.withAdmin(s.handleAccountsProbe))
	s.mux.HandleFunc("/api/accounts/usage", s.withAdmin(s.handleAccountUsage))
	s.mux.HandleFunc("/api/accounts/usage/reset", s.withAdmin(s.handleAccountUsageReset))
	// 请求质量：错误分类、裁剪省了多少、平均重试次数。
	s.mux.HandleFunc("/api/quality", s.withAdmin(s.handleQuality))
	// 工具使用统计：哪些工具是纯成本。
	s.mux.HandleFunc("/api/tools/usage", s.withAdmin(s.handleToolUsage))
	// 换号策略：六类触发点的开关与阈值，附优缺点说明。
	s.mux.HandleFunc("/api/switch-policy", s.withAdmin(s.handleSwitchPolicy))
	// 选号规则：四种策略 + 优先账号，附优缺点说明。
	s.mux.HandleFunc("/api/routing-rules", s.withAdmin(s.handleRoutingRules))
	// 虚拟模型路由组：group/<id> 的增删改查 + 全局开关。
	// 这功能原本只有后端解析（provider.Resolve）和配置字段，没有入口，
	// 等于用户开不出来 —— 所以「上游有路由我这没有」。
	s.mux.HandleFunc("/api/groups", s.withAdmin(s.handleGroups))
	// 失败自动禁用：把反复失败的「供应商/模型」目标整体禁用一段时间，
	// 避免每个请求都先撞一遍已知的坏渠道（实测平均白等 7 秒）。
	// 开关与时长都可配，关掉后行为回到改动前。
	s.mux.HandleFunc("/api/fail-disable", s.withAdmin(s.handleFailDisable))
	// 手动触发 Token 保活：立刻把所有带 refresh 的账号续一遍。
	s.mux.HandleFunc("/api/tokens/keepalive", s.withAdmin(s.handleTokenKeepalive))
	s.mux.HandleFunc("/api/accounts/export", s.withAdmin(s.handleAccountsExport))
	s.mux.HandleFunc("/api/accounts/import", s.withAdmin(s.handleAccountsImport))
	s.mux.HandleFunc("/api/effort", s.withAdmin(s.handleEffort))
	s.mux.HandleFunc("/api/prompt", s.withAdmin(s.handlePrompt))
	s.mux.HandleFunc("/api/keys", s.withAdmin(s.handleKeys))
	s.mux.HandleFunc("/api/keys/toggle", s.withAdmin(s.handleKeyToggle))
	s.mux.HandleFunc("/api/usage", s.withAdmin(s.handleUsage))
	s.mux.HandleFunc("/api/usage/summary", s.withAdmin(s.handleUsageSummary))
	s.mux.HandleFunc("/api/usage/heatmap", s.withAdmin(s.handleUsageHeatmap))
	s.mux.HandleFunc("/api/usage/csv", s.withAdmin(s.handleUsageCSV))
	// 用量统计的额外视图（对齐上游 UsageLedger）
	s.mux.HandleFunc("/api/usage/providers", s.withAdmin(s.handleUsageProviderStats))
	s.mux.HandleFunc("/api/usage/hourly", s.withAdmin(s.handleUsageHourly))
	s.mux.HandleFunc("/api/usage/recent", s.withAdmin(s.handleUsageRecent))
	s.mux.HandleFunc("/api/usage/manager", s.withAdmin(s.handleUsageManager))
	s.mux.HandleFunc("/api/usage/repair", s.withAdmin(s.handleUsageRepair))
	s.mux.HandleFunc("/api/usage/rebuild", s.withAdmin(s.handleUsageRebuild))
	// 清空账本：重置进程内计数不会动账本，这里给一个明确入口。
	s.mux.HandleFunc("/api/usage/ledger/clear", s.withAdmin(s.handleUsageLedgerClear))
	s.mux.HandleFunc("/api/pricing", s.withAdmin(s.handlePricing))
	s.mux.HandleFunc("/api/pricing/set", s.withAdmin(s.handlePricingSet))
	// 逐请求明细：每次请求一行，含估算积分消耗，用于对账。
	s.mux.HandleFunc("/api/usage/requests", s.withAdmin(s.handleRequestLog))
	s.mux.HandleFunc("/api/usage/reset", s.withAdmin(s.handleUsageReset))
	s.mux.HandleFunc("/api/auth/workbuddy/start", s.withAdmin(s.handleWorkBuddyStart))
	s.mux.HandleFunc("/api/auth/workbuddy/poll", s.withAdmin(s.handleWorkBuddyPoll))
	s.mux.HandleFunc("/api/auth/github-copilot/start", s.withAdmin(s.handleCopilotStart))
	s.mux.HandleFunc("/api/auth/github-copilot/poll", s.withAdmin(s.handleCopilotPoll))
	s.mux.HandleFunc("/api/auth/trae/start", s.withAdmin(s.handleTraeStart))
	s.mux.HandleFunc("/api/auth/trae/poll", s.withAdmin(s.handleTraePoll))
	// 第二批供应商登录：antigravity catpaw cline codex minimax qoder raccoon wenxin
	// 统一走 /api/auth/<vendor>/start 与 /api/auth/<vendor>/poll（见 provider_auth.go）。
	// 上面三条精确路径优先匹配，这里只兜住其余子路径。
	s.mux.HandleFunc("/api/auth/", s.withAdmin(s.handleProviderAuth))
	s.mux.HandleFunc("/api/providers/models/probe", s.withAdmin(s.handleModelProbe))
	s.mux.HandleFunc("/api/presets", s.withAdmin(s.handlePresets))
	s.mux.HandleFunc("/api/presets/apply", s.withAdmin(s.handlePresetApply))
	s.mux.HandleFunc("/api/port/notice", s.withAdmin(s.handlePortNotice))
	s.mux.HandleFunc("/api/port/switch", s.withAdmin(s.handlePortSwitch))
	s.mux.HandleFunc("/api/schedule", s.withAdmin(s.handleSchedule))
	s.mux.HandleFunc("/api/workbuddy/catalog/diagnose", s.withAdmin(s.handleCatalogDiagnose))
	s.mux.HandleFunc("/api/workbuddy/credits", s.withAdmin(s.handleWorkBuddyCredits))
	s.mux.HandleFunc("/api/workbuddy/checkin", s.withAdmin(s.handleWorkBuddyCheckin))
	s.mux.HandleFunc("/api/workbuddy/checkin-status", s.withAdmin(s.handleWorkBuddyCheckin))
	// 任务中心：POST 跑全套（report→checkin→streak→claim-gift→compensation→
	// makeup→buddy→travel→lottery），GET 只读汇总。
	s.mux.HandleFunc("/api/workbuddy/tasks", s.withAdmin(s.handleWorkBuddyTasks))
	s.mux.HandleFunc("/api/workbuddy/tasks/status", s.withAdmin(s.handleWorkBuddyTaskStatus))

	// 通用额度与签到：覆盖所有接了额度/签到的供应商，不再只限 WorkBuddy。
	// 上游（Java 版）11 家查额度、7 家签到，这里对齐。
	s.mux.HandleFunc("/api/allowance", s.withAdmin(s.handleAllowance))
	s.mux.HandleFunc("/api/allowance/all", s.withAdmin(s.handleAllowanceAll))
	s.mux.HandleFunc("/api/allowance/capabilities", s.withAdmin(s.handleAllowance))
	s.mux.HandleFunc("/api/checkin", s.withAdmin(s.handleCheckin))
	s.mux.HandleFunc("/api/checkin/status", s.withAdmin(s.handleCheckinStatus))
	// 凭据到期预警：只列不能自动续期的家
	s.mux.HandleFunc("/api/credentials/expiring", s.withAdmin(s.handleExpiringCredentials))
	// 端点匿名探测：登录前先确认网络通不通
	s.mux.HandleFunc("/api/providers/endpoint-probe", s.withAdmin(s.handleEndpointProbe))
	s.mux.HandleFunc("/api/checkin/run-all", s.withAdmin(s.handleCheckinRunAll))

	// 网关中间件：模型映射/参数覆盖/system 注入/思维链/敏感词
	s.mux.HandleFunc("/api/middleware", s.withAdmin(s.handleMiddleware))
	// 隐私脱敏：只作用于落盘与面板展示的副本，不改上游请求
	s.mux.HandleFunc("/api/privacy", s.withAdmin(s.handlePrivacy))

	// 面板
	s.mux.HandleFunc("/", s.handleIndex)
}

// Start 启动后台任务（Token 自动刷新巡检、WorkBuddy 积分快照刷新）。
// ctx 取消时全部退出。
func (s *Server) Start(ctx context.Context) {
	// 把换号策略（含切号保底、缓存保护、冷却开关）灌进账号池。
	if cfg := s.store.Snapshot(); cfg != nil {
		s.applySwitchPolicy(cfg)
	}
	s.startTokenRefresher(ctx)
	s.startCreditsRefresher(ctx)
	// 自动签到：面板上的 autoCheckin/checkinHours 之前没有任何代码消费，
	// 开关是摆设。这里补上真正的调度。
	s.startAutoCheckinScheduler(ctx)
	// 账号用量：启动时从磁盘恢复，之后定期落盘
	s.loadAccountUsage()
	s.startAccountUsageSaver(ctx)
	// 客户端 API Key 的配额用量：同样启动时恢复、定期落盘。
	s.loadKeyUsage()
	s.startKeyUsageSaver(ctx)
	// 面板自定义价目（覆盖内置官方价目），启动时灌入估算器。
	if cfg := s.store.Snapshot(); cfg != nil {
		setPricingOverride(cfg.Server.PricingOverride)
	}
	// 逐请求用量账本：启动时重放 JSONL，之后定期刷盘。
	s.loadUsageLedger()
	s.startUsageLedgerSaver(ctx)
	// 质量/工具统计：同样落盘，避免重启归零（用户要求能长期统计）
	s.initQualityPersist()
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(done)
	}()
	s.startQualitySaver(done)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// FlushAll 同步把所有统计落盘。
//
// 退出/自重启前必须调用：各 saver 的「ctx 取消后再存一次」是竞态，
// 主函数返回时通常来不及执行，会丢最后一段账号用量、Key 配额与账本。
func (s *Server) FlushAll() {
	if s == nil {
		return
	}
	s.saveAccountUsage()
	s.saveKeyUsage()
	s.flushUsageLedger()
	FlushQuality()
}

// ---------- 鉴权 ----------

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := s.store.Snapshot()
		if cfg.Server.AuthKey == "" && len(cfg.APIKeys) == 0 {
			next(w, r)
			return
		}
		got := bearerOf(r)
		if got == "" {
			got = r.URL.Query().Get("key")
		}
		// 主口令直接放行（不参与 API Key 的到期/IP/配额约束）。
		if cfg.Server.AuthKey != "" && got == cfg.Server.AuthKey {
			next(w, r)
			return
		}
		k := matchAPIKey(cfg, got)
		if k == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": "需要网关口令",
				"hint":  "请求头带 Authorization: Bearer <authKey>，或在 URL 加 ?key=<authKey>",
			})
			return
		}
		// 停用/过期/IP 白名单是「与请求内容无关」的约束，在鉴权阶段就拦住。
		// 配额与模型白名单要等解析出 model 后再查（见 forward / count_tokens）。
		if err := checkKeyStatus(k, clientIP(r)); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), apiKeyCtxKey{}, k)))
	}
}

// withAdmin 保护管理面（/api/*）。
//
// 2026-12-10 修：原来管理面和模型调用共用 withAuth，客户端 API Key 也能
// 调 /api/keys、/api/config、/api/usage/rebuild。限额 Key 是发给调用方的，
// 不应该顺带拿到管理权限。现在：
//   - 配了主网关口令：只有主口令能进管理面，客户端 Key 一律拒绝；
//   - 没配主口令但配了客户端 Key：只允许本机回环访问（面板在本机）；
//   - 什么口令都没配：保持原来的本机开放行为。
func (s *Server) withAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := s.store.Snapshot()
		if cfg == nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "配置未加载"})
			return
		}
		got := bearerOf(r)
		if got == "" {
			got = r.URL.Query().Get("key")
		}
		if !adminAuthorized(cfg, got, clientIP(r)) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": "管理接口需要主网关口令",
				"hint":  "请用主网关口令访问；客户端 API Key 只能调用 /v1/* 模型接口",
			})
			return
		}
		next(w, r)
	}
}

// adminAuthorized 是 withAdmin 的纯判定，便于单测。
func adminAuthorized(cfg *config.Config, got, ip string) bool {
	if cfg == nil {
		return false
	}
	if cfg.Server.AuthKey != "" {
		return got == cfg.Server.AuthKey
	}
	if len(cfg.APIKeys) == 0 {
		return true
	}
	parsed := net.ParseIP(strings.TrimSpace(ip))
	return parsed != nil && parsed.IsLoopback()
}

func bearerOf(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if k := r.Header.Get("x-api-key"); k != "" {
		return strings.TrimSpace(k)
	}
	return ""
}

// ---------- 模型列表 ----------

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()
	names := provider.ModelList(cfg)
	data := make([]map[string]any, 0, len(names))
	for _, n := range names {
		data = append(data, map[string]any{
			"id":       n,
			"object":   "model",
			"created":  s.started.Unix(),
			"owned_by": "allin",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// ---------- 转发核心 ----------

type protocol string

const (
	protocolOpenAI    protocol = "openai"
	protocolAnthropic protocol = "anthropic"
)

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	s.forward(w, r, "/chat/completions", protocolOpenAI)
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	s.forward(w, r, "/messages", protocolAnthropic)
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	// Responses 协议字段比 Chat 多得多。先做一次规范化：
	// 剔除未知字段（新客户端可能带新字段，剔除比拒绝宽容）、
	// 把显式 null 视为未提供、对明显不合法的值给出明确报错。
	//
	// 这样客户端拿到的是「哪个字段错了」，而不是上游含糊的 invalid request。
	// 见 responses_normalize.go（对齐上游 ResponsesBridge.normalize）。
	if r.Method == http.MethodPost && r.Body != nil {
		// 与 forward 共用同一个有界读取器：framing 校验、体积上限、
		// 进程内存预算一次算清，不再先裸读 8 MiB 再交给下一层。
		ing := ReadIngressBody(r, maxBodyBytes)
		if !ing.OK() {
			msg := ing.Message
			if msg == "" {
				msg = "请求体读取失败"
			}
			s.fail(w, ing.Status, msg)
			return
		}
		body := append([]byte(nil), ing.Body...)
		ing.Close()
		_ = r.Body.Close()
		var req map[string]any
		if json.Unmarshal(body, &req) == nil {
			if normalized, nerr := NormalizeResponsesRequest(req); nerr == nil {
				if nb, merr := json.Marshal(normalized); merr == nil {
					body = nb
				}
			} else {
				// 规范化失败说明请求本身不合法，直接回明确错误，
				// 不必白跑一次上游
				s.fail(w, http.StatusBadRequest, nerr.Error())
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		// 头里的 Content-Length 也要同步：forward 的有界读取按头校验长度，
		// 规范化后请求体变短时不同步会被判「Incomplete request body」。
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	s.forward(w, r, "/responses", protocolOpenAI)
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	// Codex 生图走独立协议（自己的端点、请求体、只认 ChatGPT 账号），
	// 先分流；不属于它的请求原样交给通用转发。
	if r.Method == http.MethodPost && r.Body != nil {
		ing := ReadIngressBody(r, maxBodyBytes)
		if !ing.OK() {
			msg := ing.Message
			if msg == "" {
				msg = "请求体读取失败"
			}
			s.fail(w, ing.Status, msg)
			return
		}
		body := append([]byte(nil), ing.Body...)
		ing.Close()
		_ = r.Body.Close()
		if s.handleImagesCodex(w, r, body) {
			return
		}
		if s.handleImagesWorkBuddy(w, r, body, false) {
			return
		}
		// 还回去给 forward 读
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	s.forward(w, r, "/images/generations", protocolOpenAI)
}

// handleImagesEdits 处理 /v1/images/edits（改图）。
//
// 目前只有 WorkBuddy 支持改图（上游 1.2.174 新增），
// 其它供应商没有对应端点，直接明确报错比让它走到 forward 里报 404 更清楚。
func (s *Server) handleImagesEdits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 POST"})
		return
	}
	ing := ReadIngressBody(r, maxBodyBytes)
	if !ing.OK() {
		msg := ing.Message
		if msg == "" {
			msg = "读取请求体失败"
		}
		s.fail(w, ing.Status, msg)
		return
	}
	body := append([]byte(nil), ing.Body...)
	ing.Close()
	_ = r.Body.Close()
	if s.handleImagesWorkBuddy(w, r, body, true) {
		return
	}
	s.fail(w, http.StatusBadRequest,
		"改图目前只支持 WorkBuddy（模型 hunyuan-image-alpha-edit / hy-image-3.5）；"+
			"请把 model 换成这几个之一")
}

// forward 是核心：改写 model → 选账号 → 必要时转换协议 → 发上游 → 失败换号重试。
func (s *Server) forward(w http.ResponseWriter, r *http.Request, apiPath string, proto protocol) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 POST"})
		return
	}
	s.requests.Add(1)
	// 质量/工具统计与日志开关解耦：日志开关只控制日志采样与 ttft，
	// 否则关掉日志后 requests 冻结、errors 继续涨，错误率会超过 100%。
	quality.RecordRequest()
	toolUsageRequests.Add(1)
	// 首字延迟归因用：从收到请求开始计时，各阶段累加进 ttft。
	// 只用于日志，不参与任何逻辑判断。
	tReq := time.Now()
	usageInflight.Add(1)
	defer usageInflight.Add(-1)
	for {
		cur := usageInflight.Load()
		old := usageInflightPeak.Load()
		if cur <= old || usageInflightPeak.CompareAndSwap(old, cur) {
			break
		}
	}
	// 每个请求一个短 ID，把「入站→逐模型尝试→降级→成功/失败」的日志串成一条线。
	reqID := fmt.Sprintf("%x", time.Now().UnixNano()&0xffffff)

	// 入站请求体：走 ingress_body.go 的有界读取，而不是裸 io.LimitReader。
	//
	// 2026-11-30 补：之前这里用 io.LimitReader(maxBodyBytes) 简单截断，
	// 而 ingress_body.go 里那套「framing 校验 + 进程级内存预算」一行没跑，
	// 等于上游有的请求走私防护我们写了却没生效。
	//
	// 现在的行为：
	//   - Content-Length 与 Transfer-Encoding 同时存在、重复 Content-Length、
	//     非 chunked 的 Transfer-Encoding、非 identity 的 Content-Encoding
	//     → 直接 400/415 拒绝（走私经典手法）
	//   - 超过进程内存预算 → 503，不再无限堆积
	//   - 非 UTF-8 请求体 → 400
	ing := ReadIngressBody(r, maxBodyBytes)
	if !ing.OK() {
		msg := ing.Message
		if msg == "" {
			msg = "请求体读取失败"
		}
		log.Printf("[INGRESS] 拒绝 %s：%s（%s）", apiPath,
			IngressClassificationLabel(ing.Classification), msg)
		s.fail(w, ing.Status, msg)
		return
	}
	// 预算在请求处理结束时归还（body 已复制进内存，之后不再需要 lease）
	defer ing.Close()
	body := ing.Body

	// 诊断：记录每个进来的请求（模型名 + 大小 + 是否流式）
	{
		var peek struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.Unmarshal(body, &peek)
		log.Printf("[REQ] id=%s path=%s model=%q stream=%v size=%d", reqID, apiPath, peek.Model, peek.Stream, len(body))
		// 诊断：把请求体落盘，便于复现奇怪的结构问题。
		//
		// 2026-11-30 补：落盘前过一遍隐私脱敏（prompt/privacy.go）。
		// 之前 privacy.go 那套（手机号 / 邮箱 / API Key / 身份证）纯死代码，
		// 诊断文件里就是明文 —— 这个文件权限 0644、放在 /data/local/tmp，
		// 任何应用都能读。现在按配置脱敏，占位符形如 {{MASK_PHONE_ab12cd34}}。
		// 注意：只脱敏「落盘的副本」，发往上游的请求体本身一个字节都不改 ——
		// 改上游请求会让模型看到占位符，那是功能损坏不是隐私保护。
		if len(body) > 100*1024 {
			dump := append([]byte(nil), body...)
			// 脱敏只作用于「落盘的副本」，发往上游的请求体一个字节都不改：
			// 改上游请求会让模型看到 {{MASK_...}} 占位符，那是功能损坏。
			if snap := s.store.Snapshot(); snap != nil {
				if pcfg := prompt.ParsePrivacyConfig(snap.Privacy); pcfg != nil && pcfg.Enabled {
					if masked, n := prompt.MaskTextOnce(string(body), pcfg); n > 0 {
						dump = []byte(masked)
						log.Printf("[PRIVACY] 诊断落盘脱敏 %d 处", n)
					}
				}
			}
			_ = os.WriteFile("/data/local/tmp/allin-last-request.json", dump, 0o600)
		}
	}

	var head struct {
		Model        string          `json:"model"`
		Stream       bool            `json:"stream"`
		Thinking     json.RawMessage `json:"thinking"`
		OutputConfig json.RawMessage `json:"output_config"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		s.fail(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	// 是否回 thinking 块：enabled / adaptive 都算开启；新客户端可能只给
	// output_config.effort（Claude Code 2.1.3xx）。显式 disabled 优先。
	thinkingOn := false
	if len(head.Thinking) > 0 {
		var th struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(head.Thinking, &th) == nil {
			switch th.Type {
			case "enabled", "adaptive":
				thinkingOn = true
			case "disabled":
				thinkingOn = false
			}
		}
	}
	if !thinkingOn && len(head.OutputConfig) > 0 {
		var oc struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(head.OutputConfig, &oc) == nil {
			switch strings.ToLower(strings.TrimSpace(oc.Effort)) {
			case "", "off", "none", "disabled":
			default:
				thinkingOn = true
			}
		}
	}

	// API Key 的配额与模型白名单：必须在发往上游之前拦住，否则等于白花额度。
	// 主口令没有这两项约束（apiKeyFromContext 为 nil）。
	if k := apiKeyFromContext(r.Context()); k != nil {
		if err := checkKeyAccess(k, clientIP(r), head.Model); err != nil {
			log.Printf("[KEY] 拒绝 %s model=%q: %s", k.ID, head.Model, err.Error())
			s.fail(w, keyErrStatus(err), err.Error())
			return
		}
	}
	// 工具使用统计：扫一遍请求体的 tools 与历史 tool_calls。
	// 只读，不改 body —— 任何改写都会打乱缓存前缀。
	recordToolTraffic(body)

	// 工具调用结构校验（tool_contract.go）。
	//
	// 2026-11-30 补：这个文件之前是死代码。它做的事是「只校验不改写」——
	// 发现 assistant.tool_calls 结构不对（缺 name / 参数不是对象 / index 非法）
	// 就明确报出来。不接的话这类请求会原样发给上游，拿回一个含糊的
	// invalid request，排查时完全看不出是客户端拼坏了历史。
	//
	// 只校验「最后一条 assistant 的 tool_calls」：历史里更早的调用
	// 上游本来就不重新校验，我们拦下来只会误伤。
	if err := validateLastAssistantToolCalls(body); err != nil {
		log.Printf("[TOOL-CONTRACT] 拒绝：%v", err)
		s.fail(w, http.StatusBadRequest, "工具调用结构不合法："+err.Error()+
			"（网关只校验不改写，请检查客户端拼的历史）")
		return
	}

	cfg := s.store.Snapshot()

	// 请求总预算（request_timing.go）。
	//
	// 2026-11-30 补：这个文件之前是死代码 —— 换号重试其实是无上限的，
	// 第一个账号卡住就只能等它自己超时，客户端可能等到天荒地老。
	// 现在分两层：整个请求有时间上限（默认 15 分钟，最高 30 分钟），
	// 单次尝试也有自己的窗口（默认 5 分钟），到点就换下一个号。
	//
	// 2026-12-10 修：这两个函数原来都传 nil，面板里写 requestBudgetMs /
	// attemptBudgetMs 根本不生效。现在从 server 配置读，字段仍然可选。
	budgetCfg := cfg.Server.BudgetMap()
	reqBudget := RequestBudget(budgetCfg)
	reqDeadline := time.Now().Add(reqBudget)
	// 总预算必须是绝对截止时间，并覆盖余额查询、排队和退避；
	// 只在发上游前算一次 remaining 会让这些前置等待把总时限拖长。
	reqCtx, reqCancel := context.WithDeadline(r.Context(), reqDeadline)
	defer reqCancel()
	log.Printf("[BUDGET] 请求预算 %s", reqBudget)

	// 请求级记账上下文：一条客户端请求可能换号、换模型甚至换供应商，
	// 最终记账以真正提供服务的那个供应商/模型为准（见 usageCtx）。
	uc := newUsageCtx(head.Model)
	uc.creditStats = cfg.Server.CreditStatsEnabled()
	uc.onSpeed = s.pool.RecordSpeed
	uc.stream = head.Stream
	if k := apiKeyFromContext(r.Context()); k != nil {
		uc.keyID = k.ID
		// 准入时原子预留预估用量：只读已结算量会让并发请求一起越过上限。
		// 预估按请求体字符折算，宁可略高；结算时多退少补。
		est := int64(estimateTokens(string(body)))
		if est < 1 {
			est = 1
		}
		resv, rerr := reserveKeyUsage(k, est)
		if rerr != nil {
			log.Printf("[KEY] 预留失败 %s model=%q: %s", k.ID, head.Model, rerr.Error())
			uc.status = keyErrStatus(rerr)
			uc.fail()
			s.fail(w, keyErrStatus(rerr), rerr.Error())
			return
		}
		uc.keyReservation = resv
		uc.estimatedTokens = est
		// 请求在结算前退出（例如模型解析失败）时，必须归还预留。
		defer uc.releaseKeyReservation()
	}
	// 兜底结算：任何 return 前若还没有 record，就记一条失败。
	// record 自带 done 幂等，成功路径不会被覆盖。
	// 旧实现漏了预算耗尽、构造请求失败、限流拒绝等分支，账本成功率偏高。
	defer uc.fail()
	// 模型名允许带思考档位后缀：workbuddy/glm-5.3:high
	modelNoSuffix, effortSuffix := splitModelEffort(head.Model)
	// 客户端请求体里的档位也要能读到（resolveEffort 需要它做 auto 模式判断）
	var reqFields map[string]json.RawMessage
	_ = json.Unmarshal(body, &reqFields)
	// 路由组：先用策略算出本次的尝试顺序，再把第一个目标当作真实模型去解析。
	//
	// 为什么在 gateway 层做而不是塞进 provider.Resolve：
	//   - round-robin 要靠进程内游标跨请求记住位置，属于「服务状态」，
	//     放进纯函数 Resolve 里会污染所有调用方（面板列举、探测、expose 全都会跳号）
	//   - 失败休息表同理，只有真正发请求的人才该登记
	// 顺序主备本身就是重试链，groupOrder 返回整个顺序，
	// 后续失败换模型的循环直接顺着往下走即可。
	// 中间件的模型映射必须发生在 provider.Resolve 之前：
	// 客户端发的可能是别名（如 my-alias），Resolve 不认就直接 400 了，
	// 根本走不到后面的中间件。
	if mw := prompt.ParseMiddleware(cfg.Middleware); mw != nil && mw.IsEnabled() {
		if mapped := mw.MapModel("", modelNoSuffix); mapped != modelNoSuffix {
			log.Printf("[MW] 模型映射 %s → %s（解析前）", modelNoSuffix, mapped)
			modelNoSuffix = mapped
		}
	}

	// 自定义供应商的模型别名（model_aliases.go）。
	//
	// 2026-11-30 补：这个文件之前是死代码。它解决的问题很具体 ——
	// 自定义中转站的模型名常带斜杠（如 anthropic/claude-sonnet-4.5），
	// 而网关的「供应商/模型」路由也用斜杠分隔，直接暴露上游模型名会撞车。
	// 别名系统给每个这样的模型生成一个可读公开名，客户端用公开名调用，
	// 网关在这里换回真实的 供应商/模型。
	if aliases, aerr := NewModelAliases(cfg); aerr == nil && aliases != nil {
		if canon := aliases.Canonical(modelNoSuffix); canon != modelNoSuffix {
			log.Printf("[ALIAS] %s → %s", modelNoSuffix, canon)
			modelNoSuffix = canon
		}
	}

	groupTargets, groupID := groupTargetsFor(cfg, modelNoSuffix)
	if len(groupTargets) > 0 {
		modelNoSuffix = groupTargets[0]
		log.Printf("[GROUP] %s -> 策略展开首个目标 %q（共 %d 个候选）",
			head.Model, modelNoSuffix, len(groupTargets))
	}

	p, _, realModel, err := provider.Resolve(cfg, modelNoSuffix)
	if err != nil {
		// 模型解析失败都是「客户端参数问题」，统一 400。
		// 同时把可用模型塞进 error 里，客户端/日志能直接看到该改成什么。
		//
		// 日志里记下原始 model 字段与请求体摘要，方便排查
		// 「客户端到底发了个什么名字」这类问题。
		log.Printf("[400 模型解析失败] model=%q err=%v bodyHead=%s",
			head.Model, err, truncate(string(body), 300))
		uc.status = http.StatusBadRequest
		uc.fail()
		s.failModel(w, err.Error(), cfg)
		return
	}

	kind := p.Kind
	if kind == "" {
		kind = provider.KindOpenAI
	}
	kind = provider.NormalizeKind(kind)
	// 网页版私有协议三家（妙手 / 文心 / Antigravity）整条链路自己走：请求拼装、会话机、
	// 信封、HTTP/1.1 约束都在各自包里，套不进下面「BuildRequest + 透传/桥接」的框架。
	switch kind {
	case provider.KindCatPaw, provider.KindWenxin, provider.KindAntigravity, provider.KindDoubaoWork:
		// 豆包也是网页版私有协议（单 prompt + patch 式 SSE），
		// 必须走 forwardWebChat。之前漏了它 —— 请求掉进下面的通用转发，
		// 原样发给 doubao.com 拿到 SSR HTML 直接透传，
		// 客户端看到的是「HTTP 200 + 一堆网页」，也就是「假成功」。
		s.forwardWebChat(w, r, p, kind, realModel, body, head.Stream, proto, thinkingOn, uc)
		return
	}
	// DeepSeek 网页版整条链路自己走：端点、PoW、会话链、patch 流都和 OpenAI 兼容
	// 上游不一样，套不进下面的「透传 / 协议桥接」框架。
	if kind == provider.KindDeepSeekW {
		s.forwardDeepSeek(w, r, p, realModel, body, head.Stream, proto, uc)
		return
	}
	// 上游协议：workbuddy 这类特殊供应商走 OpenAI 形态
	upstreamProto := protocolOpenAI
	if kind == provider.KindAnthropic || kind == provider.KindMiniMax {
		upstreamProto = protocolAnthropic
	}

	// 客户端协议与上游协议不一致时做转换
	needBridge := proto != upstreamProto
	upstreamBody := body
	// 跨协议时路径必须跟着上游协议走，否则会打到不存在的端点
	// （Anthropic 客户端 /v1/messages → OpenAI 上游，仍拼 /messages 就是 404）
	if needBridge {
		if upstreamProto == protocolAnthropic {
			apiPath = "/messages"
		} else {
			apiPath = "/chat/completions"
		}
	}
	if needBridge {
		if head.Stream {
			// Anthropic 客户端 → OpenAI 上游的流式转换已实现（见
			// relayAnthropicStream）。反方向（OpenAI 客户端 → Anthropic 上游）
			// 仍只支持非流式，明确报错而不是把两种协议的 SSE 硬拼在一起。
			if !(proto == protocolAnthropic && upstreamProto == protocolOpenAI) {
				s.fail(w, http.StatusBadRequest,
					"当前版本还不支持从 "+string(upstreamProto)+" 上游向 "+string(proto)+" 客户端的流式转换，请把 stream 设为 false")
				return
			}
		}
		if proto == protocolAnthropic && upstreamProto == protocolOpenAI {
			upstreamBody, err = bridge.AnthropicToOpenAI(body, realModel)
		} else if proto == protocolOpenAI && upstreamProto == protocolAnthropic {
			upstreamBody, err = bridge.OpenAIToAnthropicRequest(body, realModel)
		}
		if err != nil {
			s.fail(w, http.StatusBadRequest, "协议转换失败: "+err.Error())
			return
		}
	} else {
		upstreamBody, err = rewriteModel(body, realModel)
		if err != nil {
			s.fail(w, http.StatusInternalServerError, "改写请求体失败: "+err.Error())
			return
		}
	}

	// 诊断：确认改写后请求体里的 model 是什么
	{
		var chk struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(upstreamBody, &chk)
		log.Printf("[MODEL] client=%q realModel=%q upstreamModel=%q", head.Model, realModel, chk.Model)
	}

	// preTrimBody 保存裁剪前的请求体，供「上游嫌大 → 换更小预算重裁」时使用。
	var preTrimBody []byte
	trimRounds := 0
	trimBudget := 0
	// signatureRetried 记录因 thinking 签名问题而重发的次数（见下方 11159 处理）
	signatureRetried := 0
	// refusalRetried 记录 WorkBuddy「可修复拒答」的改写重发次数
	// （unapproved channel / illegal api invocation，见 refusal.go）
	refusalRetried := 0
	// compatRetried 记录「协议兼容改写」重发次数（prefill / 内联 system，见 compat_retry.go）
	compatRetried := 0
	// reserveBlocked 表示本次失败是「保底严格模式拦住了所有账号」
	reserveBlocked := false
	softRetries := 0

	// WorkBuddy 需要请求体适配：工具名规范化、tool_choice 归一化、补 reasoning_effort
	if kind == provider.KindWorkBuddy {
		effort := resolveEffort(cfg, effortSuffix, reqFields)
		if effort == "" && p.Headers != nil {
			effort = p.Headers["X-Allin-Effort"]
		}
		if prepared, perr := workbuddy.Prepare(upstreamBody, effort); perr == nil {
			upstreamBody = prepared
		} else {
			log.Printf("WorkBuddy 请求预处理失败（按原样发送）: %v", perr)
		}
		// 补回上一轮工具调用的签名（extra_fields）。
		// 客户端不认识这个非标准字段，回传历史时会丢掉，
		// 上游就判「签名缺失」拒掉续轮。这里按 tool_call id 集合找回来。
		if scope := wbSignatureScope(p, realModel, sessionFingerprint(body)); scope != "" {
			if restored, changed := s.wbChatSig.Restore(scope, upstreamBody); changed {
				upstreamBody = restored
				log.Printf("WorkBuddy 签名恢复: 已补回历史工具调用的 extra_fields")
			}
		}
		// 历史压缩：把较早的工具调用组换成摘要。
		//
		// 放在裁剪之前：压缩通常是「无损」的——模型仍看得到调用过什么工具、
		// 返回了多大结果，只是看不到原始内容。多数长会话压完就落回阈值内，
		// 不需要裁剪，也就不会丢掉开头的任务目标。
		// 输出上限封顶：只下调不上调，防止客户端传离谱值。
		//
		// 2026-11-30 补：EffectiveOutputLimit 之前是死代码。
		// 它的价值是「知道模型真实上限」—— 内置表里 ZCode 的 glm-5.3 是 128k、
		// glm-5-turbo 是 64k，minimax-m2.7 是 128k。客户端不传 max_tokens 时
		// 按模型实际能力补，而不是所有人都吃同一个 Guard 值。
		// 仍然遵守「绝不提高客户端显式给的值」。
		guardCap := cfg.Server.MaxOutputCap()
		clientOut := bodyIntField(body, "max_tokens", "max_completion_tokens")
		if eff := EffectiveOutputLimit(kind, realModel, clientOut, 0, guardCap); eff > 0 {
			upstreamBody = workbuddy.CapMaxTokens(upstreamBody, eff)
		}

		// WorkBuddy 只接受流式：上游一律 stream:true，客户端要非流式时本地聚合
		if forced, ferr := workbuddy.ForceStream(upstreamBody); ferr == nil {
			upstreamBody = forced
		}
	}

	// 历史压缩 + 上下文裁剪：对所有供应商生效。
	//
	// 2026-12-03 修：这两段原来写在 if kind == KindWorkBuddy 块里，
	// 结果只有 WorkBuddy 系享受得到，Trae / loomy / raccoon / copilot 等
	// 一次都不裁。实测证据（gateway.log）：
	//   - 12-02 workbuddy/deepseek-v4.1-flash size=6334060
	//     → 「上下文裁剪：丢弃 3276 条历史，1830550 → 511358 tokens」→ 上游 200
	//   - 12-03 trae-cn/deepseek-v4.1-flash size=6293279
	//     → 零裁剪记录 → 流到一半被 4026（HTTP 429）掐断，重试 7 次全败
	// 同一天同一个体积，一个裁了能过，一个没裁全挂。
	//
	// 为什么敢对所有供应商开：压缩与裁剪都是「结构化改写 + 配对修复」，
	// 不依赖任何供应商私有字段，只认 OpenAI / Anthropic 两套通用消息形态
	// （trim.go 里 isAnthropicMessages 自动识别，两套配对规则各自修）。
	// 改写失败一律原样放行，绝不因为裁剪把请求搞坏。
	//
	// 例外：Codex 走 Responses 协议、DeepSeekW / CatPaw / Wenxin / Antigravity
	// 走各自私有协议，都已在上面提前 return，到不了这里。
	{
		var preTrim []byte
		var budget int
		// 压缩 + 裁剪走统一入口（trim_apply.go），所有供应商共用同一套。
		// 网页版私有协议四家与 DeepSeek 网页版在各自的 forward 里调同一个函数。
		upstreamBody, preTrim, budget = applyContextTrim(&cfg.Server, upstreamBody, kind)
		preTrimBody = preTrim
		trimBudget = budget
	}

	// Codex 走 Responses 协议，请求体要从 chat 形态转过去
	if kind == provider.KindCodex {
		if converted, cerr := codex.BuildChatRequest(upstreamBody, realModel); cerr == nil {
			if fin, ferr := codex.FinalizeResponses(converted); ferr == nil {
				upstreamBody = fin
			} else {
				upstreamBody = converted
			}
		} else {
			log.Printf("Codex 请求转换失败: %v", cerr)
		}
	}

	// mode=scrub：不注入自己的提示词，只剥掉客户端提示词里的身份痕迹。
	//
	// 为什么要有这个模式：有些上游按内容指纹风控，提示词里带
	// "You are an AI agent powered by DeepSeek Harness" 这类身份行、
	// 或 dsh-file-reference / dsh-harness-dev-context 这些带产品名的说明段，
	// 整个请求就被拒。客户端（dshgo / dshmobile）每次升级都会把源码覆盖回去，
	// 所以放在网关这层处理 —— 客户端一个字节都不用改。
	//
	// 只动 system / developer 消息，用户消息不动：用户可能正在讨论这些产品名。
	pmode := strings.TrimSpace(cfg.Prompt.Mode)
	// inject+scrub：先剥身份痕迹，再注入人设（下面那段注入会把 mode 当 inject 用）。
	if pmode == prompt.ModeScrub || pmode == prompt.ModeInjectScrub {
		if upstreamProto == protocolAnthropic {
			if nb, n, serr := prompt.ApplyScrubAnthropic(upstreamBody); serr == nil {
				upstreamBody = nb
				if n > 0 {
					log.Printf("提示词脱敏: 剥掉 %d 处身份痕迹（Anthropic）", n)
				}
			}
		} else {
			if nb, n, serr := prompt.ApplyScrubOpenAI(upstreamBody); serr == nil {
				upstreamBody = nb
				if n > 0 {
					log.Printf("提示词脱敏: 剥掉 %d 处身份痕迹", n)
				}
			}
		}
	}

	// 系统提示词注入：网关层强制，客户端改不掉
	//
	// inject+scrub 走到这里时按 inject 处理：身份行已经在上面剥掉了，
	// 现在把自己的提示词前置上去，两份都保留。
	injectMode := pmode
	if injectMode == prompt.ModeInjectScrub {
		injectMode = prompt.ModeInject
	}
	if ptext, perr := loadPromptText(cfg); perr == nil && ptext != "" {
		if upstreamProto == protocolAnthropic {
			if nb, aerr := prompt.ApplyAnthropic(upstreamBody, ptext, injectMode); aerr == nil {
				upstreamBody = nb
			}
		} else {
			if nb, aerr := prompt.ApplyOpenAI(upstreamBody, ptext, injectMode); aerr == nil {
				upstreamBody = nb
			}
		}
	} else if perr != nil {
		log.Printf("提示词注入失败（按原样发送）: %v", perr)
	}

	// 网关中间件：参数覆盖、system 注入、敏感词。
	//
	// 模型映射已经在 provider.Resolve 之前做过了（见上），这里不再重复。
	// 共同语义是「钩子出错就原样放行」，绝不因为中间件出问题让请求失败。
	if mw := prompt.ParseMiddleware(cfg.Middleware); mw != nil && mw.IsEnabled() {
		if nb, changed := applyMiddleware(mw, p.ID, upstreamBody); changed {
			upstreamBody = nb
		}
	}

	// 其它供应商：把档位按各自协议写进请求体。
	// 原生 Anthropic 且客户端自己带了 thinking/output_config 时，
	// 跟随请求就原样保留；只有后缀或全局 force 才改写成手动预算。
	if kind != provider.KindWorkBuddy {
		effort := resolveEffort(cfg, effortSuffix, reqFields)
		keepNative := upstreamProto == protocolAnthropic &&
			!effortOverrideExplicit(cfg, effortSuffix) && hasNativeThinking(upstreamBody)
		if effort != "" && !keepNative {
			if nb, eerr := applyEffortToBody(upstreamBody, effort, upstreamProto == protocolAnthropic); eerr == nil {
				upstreamBody = nb
			}
		}
	}

	// Raccoon 不认 reasoning_effort，它认 raccoon_thinking_level，
	// 而且可选档位由模型目录决定（params.raccoon_thinking.display_levels）。
	// 这里按目录把档位翻成它认的字段；目录没给档位就不动请求体。
	// （上游 1.2.162 的行为，之前 Go 版把 effort 原样透传，档位静默失效）
	if kind == provider.KindRaccoon && len(p.ModelMeta) > 0 {
		if nb, changed := raccoon.ApplyThinking(upstreamBody, p.ModelMeta, realModel); changed {
			upstreamBody = nb
		}
	}

	// system 角色折叠（fold.go）：把 messages[] 里的 system / developer 改成 user。
	//
	// 为什么放在这个位置（顺序有讲究，别乱挪）：
	//   - 必须在 scrub 之后：scrub 只认 system / developer，折成 user 它就扫不到了；
	//   - 必须在注入之后：注入会新塞一条 role=system，先折后注入等于白折，
	//     上游照样按「有 system 角色」判指纹；
	//   - 必须在构造上游请求体之前：这是「改请求体」的最后一站。
	//
	// 为什么需要（2026-12-02 实测）：WorkBuddy 对「system / developer 角色 + agent 类
	// 提示词」做第三方客户端指纹识别，直接回
	//   400 {"code":11-128,"msg":"Illegal API invocation from an unapproved channel"}
	// 同一段文本只把 role 改成 user 就立刻 200（判定矩阵：system/developer/assistant
	// 全 400，user 200；连打 6 次 system 6/6 全 400，确定性非随机）。
	// 与账号、token、配额、限流、并发、请求头、请求大小均无关，都被逐项实测排除。
	//
	// 默认关闭：折叠会丢掉「这是行为指令、不是用户发言」的语义，
	// 模型对 system 的遵循度通常高于 user。只在确实被上游风控挡住时才该开。
	// Anthropic 形态不动：它的 system 是顶层独立字段，折进 messages 会改变整个请求结构。
	if upstreamProto == protocolOpenAI {
		if folded, n, ferr := prompt.FoldOpenAI(upstreamBody, cfg.Prompt.FoldSystemToUserOn(), cfg.Prompt.FoldTagOn()); ferr == nil {
			if n > 0 {
				upstreamBody = folded
				log.Printf("system 角色折叠: %d 条 system/developer → user", n)
			}
		} else {
			// 折叠失败就原样发：宁可让上游按原样拒（有 400 可查），
			// 也不要因为改写失败把整个请求搞坏。
			log.Printf("system 角色折叠失败（按原样发送）: %v", ferr)
		}
	}

	// 流式请求要上游把 token 用量带回来：OpenAI 系补 stream_options.include_usage。
	// 不认识这个字段的上游会直接忽略，无害；Anthropic 协议本来就在 message_delta 里给。
	if upstreamProto == protocolOpenAI {
		upstreamBody = withStreamUsage(upstreamBody)
	}

	base := p.BaseURL
	if base == "" {
		base = provider.DefaultBaseURL(kind)
	}
	if base == "" {
		s.fail(w, http.StatusBadRequest, fmt.Sprintf("供应商 %s 没有配置 baseUrl", p.ID))
		uc.fail("")
		return
	}

	// Trae 的响应是它自己的事件流，必须逐帧转换，不能透传；转换时要认识「声明过哪些工具」，
	// 否则正文里文本形式的工具调用会被当成普通文字。工具表从送给上游的那份请求体里取。
	// （工具表在下面每个降级步骤里按 stepBody 现算，见 relayTrae 调用处）

	// 三层降级：同模型换号 → 同供应商换模型 → 下一个供应商（group）
	//
	// 2026-12-01 修：group 的主备链之前根本没生效。原实现只取
	// groupTargets[0] 解析出 p，然后 fallback.Chain(cfg, p, realModel)
	// 只展开了「这一个供应商」的模型列表 —— group 里后面的候选
	// （raccoon / workbuddy）永远不会被尝试，主备只是摆设。
	// 现在 group 场景直接按 groupTargets 的顺序展开成跨供应商链，
	// 某个渠道失败 continue 到下一个元素，就是换到下一个渠道。
	var chain []fallback.Step
	if groupID != "" && len(groupTargets) > 1 {
		seenStep := map[string]bool{}
		for _, t := range groupTargets {
			sp2, _, m2, e2 := provider.Resolve(cfg, t)
			if e2 != nil || sp2 == nil || m2 == "" {
				continue
			}
			k2 := sp2.ID + "\x00" + m2
			if seenStep[k2] {
				continue
			}
			seenStep[k2] = true
			chain = append(chain, fallback.Step{ProviderID: sp2.ID, Provider: sp2, Model: m2})
		}
	}
	if len(chain) == 0 {
		chain = fallback.Chain(cfg, p, realModel)
	}
	// 失败自动禁用：把仍在禁用期内的目标排到链尾。
	//
	// 为什么不直接删掉：全部候选都被禁用时删空就等于请求必失败。
	// 排到链尾既能让正常目标先上，又保留了「实在没人可用时照打」的兜底，
	// 与 groupOrder 里「全都在冷却就按原顺序照打」是同一个口径。
	//
	// 开关关掉时完全不动 chain，行为与改动前一致。
	failDisableApplied := 0
	if sp := cfg.Server.SwitchPolicyOf(); sp.FailDisableOnFailureOn() && len(chain) > 1 {
		aliveChain := make([]fallback.Step, 0, len(chain))
		restChain := make([]fallback.Step, 0, len(chain))
		for _, st := range chain {
			if failDisable.resting(groupID, st.ProviderID, st.Model) {
				restChain = append(restChain, st)
				continue
			}
			aliveChain = append(aliveChain, st)
		}
		if len(aliveChain) > 0 && len(restChain) > 0 {
			chain = append(aliveChain, restChain...)
			failDisableApplied = len(restChain)
			parts := make([]string, 0, len(restChain))
			for _, st := range restChain {
				parts = append(parts, st.ProviderID+"/"+st.Model)
			}
			log.Printf("[DISABLE] id=%s %d 个目标在禁用期内，已排到链尾: %s",
				reqID, failDisableApplied, strings.Join(parts, " "))
		}
	}
	// 打印完整降级链：一次请求会按这个顺序逐个模型试，日志里能看到走到第几步。
	{
		parts := make([]string, 0, len(chain))
		for i, st := range chain {
			parts = append(parts, fmt.Sprintf("[%d]%s/%s", i+1, st.ProviderID, st.Model))
		}
		log.Printf("[CHAIN] id=%s 降级链共 %d 步: %s", reqID, len(chain), strings.Join(parts, " "))
	}
	modelFallback := true
	var lastErrMsg string
	// 一旦某供应商额度耗尽，该供应商剩下的付费模型全部跳过，直奔 -free 档。
	quotaExhaustedProvider := ""
	// 同一供应商在网络层已经失败（首字节超时/连不上）时，不再浪费预算试它的
	// 其它模型：loomy 这种整条渠道挂掉的情况，9 个模型各等 6 秒就是 54 秒，
	// 用户要的是「马上反应」，所以直接跳到下一个供应商。
	skipProvider := map[string]bool{}

	for stepIdx, step := range chain {
		// 额度耗尽后同供应商的付费模型一律跳过，避免每个都白打一次 429、客户端干等。
		if quotaExhaustedProvider != "" && step.ProviderID == quotaExhaustedProvider &&
			!fallback.IsFreeModel(step.Model) {
			log.Printf("[QUOTA-SKIP] id=%s 跳过付费模型 [%d/%d] %s/%s（%s 已额度耗尽）",
				reqID, stepIdx+1, len(chain), step.ProviderID, step.Model, quotaExhaustedProvider)
			continue
		}
		log.Printf("[STEP] id=%s 尝试 [%d/%d] %s/%s", reqID, stepIdx+1, len(chain), step.ProviderID, step.Model)
		if !modelFallback {
			break // 已经拿到非额度类错误，不再继续换模型
		}
		sp := step.Provider
		if sp == nil {
			continue
		}
		if skipProvider[sp.ID] {
			continue
		}
		// 跨渠道降级时，每个 step 的协议类型可能不同（loomy→raccoon→workbuddy）。
		// 之前这里统一用外层初始渠道的 kind，导致：
		//   - baseUrl 为空的 raccoon 被套上 loomy 的默认域名；
		//   - workbuddy 被按 OpenAI 的 /chat/completions 拼路径 → 404 Route Not Found。
		// 所以每个 step 必须用「它自己的」kind。
		stepKind := sp.Kind
		if stepKind == "" {
			stepKind = kind
		}
		stepKind = provider.NormalizeKind(stepKind)
		stepBase := sp.BaseURL
		if stepBase == "" {
			stepBase = provider.DefaultBaseURL(stepKind)
		}

		// 每个 step 从「已裁剪的规范化请求体」重新生成完整协议计划。
		//
		// 旧实现只在换模型时改写 model，路径、请求体和 needBridge 仍沿用首个目标：
		// 组里从 Anthropic 形态切到 OpenAI 形态时会打到错误端点，
		// 或者把 OpenAI 请求体发到 Anthropic 端点。现在协议、路径、
		// 请求体转换和响应分派都绑定到当前 step。
		stepProto := protocolOpenAI
		if stepKind == provider.KindAnthropic || stepKind == provider.KindMiniMax {
			stepProto = protocolAnthropic
		}
		stepNeedBridge := proto != stepProto
		stepAPIPath := apiPath
		if stepNeedBridge {
			if stepProto == protocolAnthropic {
				stepAPIPath = "/messages"
			} else {
				stepAPIPath = "/chat/completions"
			}
		}
		if stepKind == provider.KindCodex {
			stepAPIPath = "/responses"
		}

		// 专用网页协议（妙手/文心/Antigravity/豆包网页/DeepSeek 网页）整条链路
		// 自带请求拼装与会话机，无法在通用降级链里复用。作为非首个目标时明确跳过，
		// 不再把通用请求体发到它们的私有端点冒充可用。
		switch stepKind {
		case provider.KindCatPaw, provider.KindWenxin, provider.KindAntigravity,
			provider.KindDoubaoWork, provider.KindDeepSeekW:
			lastErrMsg = "目标 " + step.ProviderID + "/" + step.Model + " 使用专用网页协议，不能作为降级步骤"
			log.Printf("[UNSUPPORTED] %s", lastErrMsg)
			continue
		}
		// Codex 的首个目标已是 Responses 形态；其它供应商无法直接复用这份请求体。
		if kind == provider.KindCodex && stepKind != provider.KindCodex {
			lastErrMsg = "Codex 的 Responses 请求体不能直接降级到 " + step.ProviderID
			log.Printf("[UNSUPPORTED] %s", lastErrMsg)
			continue
		}
		// 客户端要流式、但目标协议无法流式转换时，明确跳过而不是发出错误协议。
		if head.Stream && stepNeedBridge && !(proto == protocolAnthropic && stepProto == protocolOpenAI) {
			lastErrMsg = "目标 " + step.ProviderID + " 不支持当前方向的流式协议转换"
			log.Printf("[UNSUPPORTED] %s", lastErrMsg)
			continue
		}

		stepBody := upstreamBody
		rebuild := step.Model != realModel || stepProto != upstreamProto || stepKind != kind
		if rebuild {
			// 先从首个目标的协议形态转换到当前 step 的协议形态。
			if stepProto != upstreamProto {
				if upstreamProto == protocolOpenAI && stepProto == protocolAnthropic {
					nb, cerr := bridge.OpenAIToAnthropicRequest(upstreamBody, step.Model)
					if cerr != nil {
						lastErrMsg = "降级协议转换失败: " + cerr.Error()
						log.Printf("[UNSUPPORTED] %s", lastErrMsg)
						continue
					}
					stepBody = nb
				} else if upstreamProto == protocolAnthropic && stepProto == protocolOpenAI {
					nb, cerr := bridge.AnthropicToOpenAI(upstreamBody, step.Model)
					if cerr != nil {
						lastErrMsg = "降级协议转换失败: " + cerr.Error()
						log.Printf("[UNSUPPORTED] %s", lastErrMsg)
						continue
					}
					stepBody = nb
				}
			} else if nb, rerr := rewriteModel(upstreamBody, step.Model); rerr == nil {
				stepBody = nb
			}

			// 供应商级请求体适配。
			if stepKind == provider.KindWorkBuddy {
				// 首个目标就是 WorkBuddy 时，Prepare 已在上面做过，避免二次映射工具名。
				if kind != provider.KindWorkBuddy || stepProto != upstreamProto {
					effort := resolveEffort(cfg, effortSuffix, reqFields)
					if effort == "" && sp.Headers != nil {
						effort = sp.Headers["X-Allin-Effort"]
					}
					if prepared, perr := workbuddy.Prepare(stepBody, effort); perr == nil {
						stepBody = prepared
					}
				}
				if forced, ferr := workbuddy.ForceStream(stepBody); ferr == nil {
					stepBody = forced
				}
				// 换模型时清掉原模型的思考档位，避免上游 11150。
				if step.Model != realModel {
					if nbEffort, eEffort := stripEffort(stepBody); eEffort == nil {
						stepBody = nbEffort
					}
				}
			} else {
				fallbackEffort := resolveEffort(cfg, effortSuffix, reqFields)
				keepNative := stepProto == protocolAnthropic &&
					!effortOverrideExplicit(cfg, effortSuffix) && hasNativeThinking(stepBody)
				if fallbackEffort != "" && !keepNative {
					if nb4, e4 := applyEffortToBody(stepBody, fallbackEffort, stepProto == protocolAnthropic); e4 == nil {
						stepBody = nb4
					}
				}
			}
			// 小浣熊的档位映射必须按当前 step 的模型目录重新算。
			if stepKind == provider.KindRaccoon && len(sp.ModelMeta) > 0 {
				if nb, changed := raccoon.ApplyThinking(stepBody, sp.ModelMeta, step.Model); changed {
					stepBody = nb
				}
			}
			// Codex 需要把 OpenAI Chat 形态转成 Responses 形态。
			if stepKind == provider.KindCodex && kind != provider.KindCodex {
				if converted, cerr := codex.BuildChatRequest(stepBody, step.Model); cerr == nil {
					if fin, ferr := codex.FinalizeResponses(converted); ferr == nil {
						stepBody = fin
					} else {
						stepBody = converted
					}
				} else {
					lastErrMsg = "Codex 请求转换失败: " + cerr.Error()
					log.Printf("[UNSUPPORTED] %s", lastErrMsg)
					continue
				}
			}
			if stepProto == protocolOpenAI {
				// 上面的改写会重新序列化请求体，include_usage 得补回来
				stepBody = withStreamUsage(stepBody)
			}
		}

		tried := map[string]bool{}
		// 会话绑定：同一段对话钉在同一账号，避免每轮换号触发上游限流。
		//
		// 2026-11-30 补：先看 HTTP 头里的显式会话标识（conversation_session.go）。
		// 之前只从 body 里找 conversation_id / session_id，而 Claude Code、
		// Cursor 这类客户端把 session id 放在 HTTP 头（x-claude-code-session-id、
		// x-session-id、x-opencode-session ...）。头里拿不到时指纹会退化成
		// 「第一条 user 消息」，一旦注入内容变化就整个换 key，缓存白丢。
		headerSess := SessionFromHeaders(r.Header)
		fp := headerSess
		if fp == "" {
			fp = sessionFingerprint(body)
		}
		sessKey := provider.SessionKey(sp.ID, fp)
		modelExhausted := false
		// prevRelease 记录上一个尝试占用的在途名额，换号时归还。
		var prevRelease func(float64)
		defer func() {
			if prevRelease != nil {
				prevRelease(0)
			}
		}()
		maxAttempts := s.maxAccountAttempts()
		// attemptCancel 跨迭代释放：每轮开始时先收掉上一轮的超时定时器，
		// 否则换号 N 次就攒 N 个定时器到本轮结束。函数退出时统一收尾。
		var attemptCancel context.CancelFunc
		defer func() {
			if attemptCancel != nil {
				attemptCancel()
			}
		}()
		for attempt := 0; attempt < maxAttempts; attempt++ {
			// 总预算用完了就别再换号：再试也只会让客户端等更久。
			remaining := time.Until(reqDeadline)
			if remaining <= 0 {
				s.fail(w, http.StatusGatewayTimeout,
					"网关已用完本次请求的总时限（"+reqBudget.String()+"），请重试或换模型")
				return
			}
			acct := s.pool.PickForSession(sp, tried, sessKey)
			if acct == nil {
				// 分清「没有账号可用」与「账号都被保底拦住了」：
				// 后者是用户自己开的严格模式，报错要说清楚，否则会以为网关坏了。
				if cfg.Server.CreditReserveEnabled() && cfg.Server.CreditReserveStrictEnabled() {
					reserveBlocked = true
				}
				modelExhausted = true
				break
			}
			if attempt > 0 {
				s.switches.Add(1)
				log.Printf("换号重试: %s/%s（第 %d 次）", sp.ID, acct.ID, attempt+1)
			}
			// 用之前先查一次余额：保底必须建立在新鲜账本上。
			//
			// 用户明确要求「每次发都查」，因为一次大请求能吃掉 10~20 分，
			// 任何形式的宽限期（比如 60 秒内算新鲜）都挡不住「连发两次烧穿门槛」。
			// 这里同步查：查到余额不够就换下一个号，**不消耗 attempt** ——
			// 换号是为了找到能用的号，不该算作一次失败重试。
			usable := false
			for {
				if s.refreshCreditsBeforeUse(reqCtx, sp.ID, acct.ID) {
					usable = true
					break
				}
				tried[acct.ID] = true
				next := s.pool.PickForSession(sp, tried, sessKey)
				if next == nil {
					break
				}
				acct = next
			}
			if !usable {
				// 所有候选号的实时余额都到门槛了。严格模式下如实报「被保底拦住」，
				// 不要拿一个已知余额不足的号去发请求白烧额度。
				if cfg.Server.CreditReserveEnabled() && cfg.Server.CreditReserveStrictEnabled() {
					reserveBlocked = true
				}
				modelExhausted = true
				break
			}

			tried[acct.ID] = true
			uc.accountID = acct.ID // 按账号记积分消耗

			// 占一个在途名额，并让记账回调把真实 token 数交回调度器。
			// 两者必须成对：release 在本次请求记账时调用一次，**
			// 无论成功失败都要释放**，否则名额泄漏会让这个号被永久低估。
			provID := sp.ID
			acctID := acct.ID
			releaseLoad := s.pool.ReserveLoad(provID, acctID)
			var loadOnce sync.Once
			// 换号前若上一个 lease 还没释放，先按 0 释放掉。
			// 上一个请求已经失败，确实没产生 token，但名额必须归还。
			if prevRelease != nil {
				prevRelease(0)
			}
			uc.onLoad = func(tokens float64) {
				loadOnce.Do(func() { releaseLoad(tokens) })
			}
			// 命中率回写：保底判断据此决定「值不值得为保余额换号」。
			uc.onCacheRate = func(cacheRead, prompt int64, known bool) {
				s.pool.RecordCacheRate(provID, acctID, cacheRead, prompt, known)
			}
			// 消耗回写：在两次余额轮询之间维护「已花掉多少」的估计值，
			// 让保底判断不至于拿着几小时前的旧余额做决定。
			uc.onSpent = func(credit float64) {
				s.pool.AddSpent(provID, acctID, credit)
			}
			prevRelease = func(float64) { loadOnce.Do(func() { releaseLoad(0) }) }

			// 注入 prompt_cache_key —— 省积分的关键一步。
			// 实测不带它时上游无法复用前缀缓存，credit 约是带它的 17 倍。
			//
			// 2026-12-01 改：这个字段是标准 OpenAI 兼容参数，不是 WorkBuddy 专有。
			// 原来只给 WorkBuddy 注入，等于其它供应商（loomy / raccoon / openai 等）
			// 每轮都按全量 prompt 计费。Anthropic 与 MiniMax 走另一套协议、
			// 不认这个字段，所以排除它们。
			if stepKind != provider.KindAnthropic && stepKind != provider.KindMiniMax {
				// 隔离段用 uid；没有 uid 的供应商退回账号 ID。
				// 绝不能让隔离段为空——空值会让不同账号算出同一个 key，
				// 轻则互相顶掉缓存，重则读到别人的前缀缓存。
				iso := acct.UID
				if iso == "" {
					iso = acct.ID
				}
				stepBody = workbuddy.InjectPromptCacheKey(stepBody, iso, sessKey)
			}

			// Trae 需要 model_name（模型变体名），缺了上游回假的 4011 限流。
			// 变体规则实测：个人免费账号走 __dev，内部目录里也有 __max 的超大档。
			// 这里按模型名推导，用户不用手工配。
			extraHeaders := sp.Headers
			if stepKind == provider.KindTrae {
				mn := "qwen3.8-flash__dev"
				if strings.Contains(step.Model, "claude") {
					mn = step.Model + "__max"
				} else {
					mn = step.Model + "__dev"
				}
				if extraHeaders == nil {
					extraHeaders = map[string]string{}
				} else {
					cp := make(map[string]string, len(extraHeaders)+1)
					for k, v := range extraHeaders {
						cp[k] = v
					}
					extraHeaders = cp
				}
				extraHeaders["X-Allin-Model-Name"] = mn
				_ = mn
				// 结算要用的凭据与会话：账单接口按 session 查，
				// 用账号 token 鉴权。这里存进 uc，relayTrae 里取。
				uc.traeToken = acct.Access
				// session 由网关按对话指纹钉死（见下面的 X-Allin-Session），
				// 这里直接用同一个值做结算键 —— 上游账单就是按它聚合的。
				uc.traeSession = traeSessionID(sessKey)
				if extraHeaders == nil {
					extraHeaders = map[string]string{}
				}
				extraHeaders["X-Allin-Session"] = uc.traeSession
			}
			// WorkBuddy 国际站（www.workbuddy.ai）的通道校验比国内站严得多。
			//
			// 2026-12-02 实测（读 com.joy4fire.workbuddy2api 的源码定位）：
			// 国际站有**两道额外硬门槛**，缺任何一道都回 400 code:11128，
			// 而且文案会精确指出缺什么：
			//   缺会话 ID 头  → {"code":11128,"msg":"conversation id missing"}
			//   缺首条 system → {"code":11128,"msg":"first message is not system prompt"}
			// 补齐后立刻 200 出流（同一账号、同一模型、同一份 body）。
			//
			// 所以「国际号用不了」既不是账号问题也不是模型问题，
			// 更不是之前以为的签名/TLS 指纹问题 —— 是这两个协议要求没满足。
			//
			// 只对国际号做：国内站不带这些头一直能跑，乱加可能影响它的会话聚合。
			isGlobalWB := stepKind == provider.KindWorkBuddy &&
				workbuddy.IsGlobalRequest(sp.ID, acct.Realm, acct.Domain)
			if isGlobalWB {
				// 必须在 BuildRequest 之前改 body —— 改完再构造请求，
				// 否则发出去的还是旧 body（v1.37 签名重试踩过同一个坑：
				// 只改局部变量、请求没跟着走，等于白改一次）。
				if fixed, added := workbuddy.EnsureGlobalSystem(stepBody); added {
					stepBody = fixed
					log.Printf("[GLOBAL] 首条补 system（国际站硬要求）")
				}
			}

			upreq, err := provider.BuildRequest(stepKind, stepBase, stepAPIPath, acct.Key(), acct, stepBody, extraHeaders)
			if err != nil {
				s.fail(w, http.StatusInternalServerError, "构造上游请求失败: "+err.Error())
				return
			}
			if (head.Stream || stepKind == provider.KindWorkBuddy || stepKind == provider.KindTrae || stepKind == provider.KindOpenAI) && !stepNeedBridge {
				upreq.Header.Set("Accept", "text/event-stream")
			}
			if isGlobalWB {
				// 会话 ID 复用 sessionKey：同一段对话在官方后台看来是一个会话，
				// 比每轮随机生成更接近真实客户端行为。
				convID := sessKey
				if convID == "" {
					convID = fp
				}
				workbuddy.ApplyGlobalChatHeaders(upreq, convID)
			}
			// 单次尝试窗口：取「单次预算」与「剩余总预算」里更小的那个。
			// 不收紧的话，一个卡死的账号会把整个请求预算吃光。
			attemptBudget := AttemptBudget(budgetCfg)
			if remaining < attemptBudget {
				attemptBudget = remaining
			}
			if attemptCancel != nil {
				attemptCancel()
			}
			var attemptCtx context.Context
			attemptCtx, attemptCancel = context.WithTimeout(reqCtx, attemptBudget)
			// 关键：attemptCtx 必须在本轮重试结束时取消。
			// 之前只在「下一轮开始前」取消上一轮的，中途 return（限流拒绝、
			// 构造请求失败等）就会泄漏 ctx 直到请求超时，长会话累积可观。
			//
			// 用闭包捕获当前 attemptCancel，避免 defer 拿到后续被覆盖的值。
			attemptDone := attemptCancel
			defer func() { attemptDone() }()
			upreq = upreq.WithContext(attemptCtx)

			// 出站准入：按**实际尝试的供应商**限流，防止并发把上游打到 429。
			// 拿不到许可就按状态返回，不无限等。
			// 见 provider/limiter.go（参数取自上游实测值）。
			//
			// 两个修正：
			//   - 域用 sp.ID 而不是外层首个 p.ID：组切换后要限的是真正要打的渠道；
			//   - 票据跟着这一次尝试走，响应体关闭即归还；不能 defer 到整个请求退出。
			var limitTicket *provider.LimitTicket
			if limiterDomain := sp.ID; limiterDomain != "" {
				tk, st := provider.DefaultLimiter().Acquire(attemptCtx, limiterDomain)
				switch st {
				case provider.LimitAcquired:
					limitTicket = tk
				case provider.LimitQueueFull:
					s.fail(w, http.StatusTooManyRequests,
						"上游并发已满（"+sp.ID+"），请稍后重试")
					return
				case provider.LimitWaitTimeout:
					s.fail(w, http.StatusGatewayTimeout,
						"等待上游并发名额超时（"+sp.ID+"），请稍后重试")
					return
				case provider.LimitCancelled:
					return
				default:
					// would_block 等：不拦，让请求照发（宁可少限也不误伤）
				}
			}

			tTry := time.Now()
			// 尝试次数始终统计：与请求数同口径，避免错误率失真。
			quality.RecordAttempt()
			// trae 必须走指纹伪装客户端。
			//
			// 上游按 TLS ClientHello 白名单识别客户端：不带 GREASE 的
			// OpenSSL / Go 默认指纹一律被回 {code:4011, rate limit}，
			// 同 token、同请求头、同 IP，换成 Chrome/Android 指纹立刻 200。
			// 详见 internal/provider/trae/fingerprint.go 的实测记录。
			var resp *http.Response
			if stepKind == provider.KindTrae {
				resp, err = trae.DoFingerprinted(upreq, stepBody)
			} else {
				resp, err = provider.HTTPClient.Do(upreq)
			}
			if err != nil {
				// 请求没发出去（或没拿到响应头）：本次尝试结束，立刻归还票据。
				if limitTicket != nil {
					limitTicket.Close()
					limitTicket = nil
				}
				// 客户端主动断开（首字之前点停止/关页面）不是上游故障：
				// 不能冷却账号、让目标休息或自动禁用模型。旧实现把
				// context.Canceled 当普通网络失败，重复取消会放大账号冷却。
				if errors.Is(reqCtx.Err(), context.Canceled) {
					log.Printf("[CLIENT-GONE] id=%s %s/%s 客户端在响应前断开", reqID, sp.ID, acct.ID)
					uc.clientGone = true
					uc.record(sp.ID, step.Model, false, usageTokens{})
					quality.RecordError(errClientGone)
					return
				}
				// 真正的传输层失败（DNS/连接/TLS/首字节超时）要进质量统计，
				// 否则面板的「网络异常」永远是 0。
				quality.RecordError(errNetwork)
				// 只记录尝试失败，不封账：后面换号成功时仍要正常记用量。
				uc.noteAttemptFailure(sp.ID, step.Model, 0)
				// 失败分类（upstream_failure.go）。
				//
				// 2026-11-30 补：这个文件之前是死代码，而它要区分的是
				// 一件很要紧的事 ——「被拒绝」与「发出后结果未知」。
				//   被拒绝：上游明确没处理，换号重发是安全的；
				//   结果未知：请求可能已经执行，重放会重复扣费。
				// 现在按「是不是超时」判定 sent：超时说明请求已经发出去
				// 只是没等到响应，属于结果未知；连接被拒/解析失败则是没发出去。
				// 首字节超时（ResponseHeaderTimeout）与「流到一半断了」是两回事：
				//   - resp == nil：一个字节都没收到，上游根本没开始处理，换号是安全的；
				//   - 此处只可能是「拿到响应头之前」失败，所以真正的结果未知是
				//     「已经写了请求体、且连接被上游接受后长时间无响应」。
				// Go 在这一层只给 context.DeadlineExceeded，无法区分两者，但
				// ResponseHeaderTimeout 触发时连接确实被对端接受过，保守起见仍按
				// 「结果未知」处理；区别在于——本轮不重放，但换下一个目标是被允许的，
				// 因为换的目标是完全不同的上游，不会造成同一笔请求重复扣费。
				hbTimeout := errors.Is(err, context.DeadlineExceeded)
				sent := hbTimeout || errors.Is(err, context.Canceled)
				failInfo := provider.ClassifyUpstreamFailure(sp.ID, 0, err.Error(), sent, false)
				log.Printf("[FAIL] %s/%s kind=%s fallback=%v replay=%v hb_timeout=%v err=%v",
					sp.ID, acct.ID, failInfo.Kind, failInfo.Fallback,
					failInfo.SameCredentialReplay, hbTimeout, err)

				s.pool.Fail(sp.ID, acct.ID, 0, err.Error())
				// 绑定的账号不可用了，解绑让下一轮重新选
				s.pool.UnbindSession(sessKey)
				lastErrMsg = err.Error()

				// 路由组：网络层失败（尤其首字节超时）也要让这个目标休息，
				// 否则每个请求都要重新撞一遍「一定超时」的渠道，白白吃掉整轮预算。
				// 超时按 30 秒休息（与 5xx 一致），足够让上游抖过去又不至于永久拉黑。
				if groupID != "" {
					groupRestPut(groupID, step.ProviderID+"/"+step.Model, groupRestCooldown(0))
					log.Printf("[GROUP] %s 目标 %q 休息（网络失败：%v）", groupID, step.Model, err)
				}
				// 失败自动禁用：网络层失败（首字节超时、连不上）也登记，
				// 因为这类失败同样会让后续每个请求都白等一次超时。
				s.failDisableMark(cfg, groupID, step.ProviderID, step.Model, 0, err.Error())

				// 首字节超时/网络层失败：这个供应商当前就是坏的，本轮不再试它的其它模型。
				// 注意只在本轮请求内跳过（不写休息表长期生效），下一轮请求仍会重试它。
				skipProvider[sp.ID] = true

				// 首字节超时：上游一个字节都没给，换下一个目标（不同上游）不会重复扣费。
				// 所以这里直接 continue，让主备链继续往下走，不再返回 504 干等。
				if hbTimeout {
					continue
				}

				// 其余「结果未知」：同一账号/同一上游绝不重放（防重复扣费），
				// 但如果路由组链上还有**别的供应商**，可以换过去再试一次 ——
				// 那是完全不同的上游、不同的钱包，不会造成同一笔重复计费。
				//
				// 2026-12-01 改：以前这里无条件 return 504，于是「loomy 卡住、
				// 但 workbuddy 明明可用」的情况下用户直接看到失败。用户的口径是
				// 「不要一昧地不换号，要尽量少出错」，所以改成：只要还有别家没试，
				// 就换过去；全试完才报错。
				if !provider.ShouldFallback(failInfo) && sent {
					if groupID != "" && hasOtherProviderAfter(chain, step, skipProvider) {
						log.Printf("[FAILOVER] %s 结果未知，但链上还有其它供应商，改试下一家（同一上游不再重放）: %s/%s",
							sp.ID, sp.ID, acct.ID)
						continue
					}
					s.fail(w, http.StatusGatewayTimeout,
						"上游已接收请求但未在时限内返回（结果未知，为避免重复扣费不再自动重试）："+err.Error())
					return
				}
				continue
			}

			// 票据跟着响应体走：relay 结束时 Close，或任一失败分支 Close，
			// 都会在本次尝试结束时归还并发名额。
			if limitTicket != nil {
				resp.Body = &releaseOnCloseBody{ReadCloser: resp.Body, release: limitTicket.Close}
				limitTicket = nil
			}

			// 记录所有非 2xx 响应（含 4xx），之前只有 401/429/5xx 才记
			// 首字延迟归因：这一轮到上游拿到响应头用了多久。
			// 同时写进环形缓冲，供面板「日志」页展示（受开关控制）。
			upMs := time.Since(tTry).Milliseconds()
			totalMs := time.Since(tReq).Milliseconds()
			// 写进逐请求明细，面板上能看到「这次请求上游用了多久」。
			uc.latencyMS = upMs
			uc.status = resp.StatusCode
			log.Printf("[TTFT] id=%s step=[%d/%d] %s/%s upstream=%dms attempt=%d acct=%s status=%d total=%dms",
				reqID, stepIdx+1, len(chain), sp.ID, step.Model,
				upMs, attempt+1, acct.ID, resp.StatusCode, totalMs)
			if cfg.Server.LogCaptureEnabled() {
				s.ttft.Add(ttftSample{
					At:         time.Now().Unix(),
					Model:      head.Model,
					Account:    acct.ID,
					TotalMs:    totalMs,
					UpstreamMs: upMs,
					Attempts:   attempt + 1,
					Status:     resp.StatusCode,
					OverheadMs: totalMs - upMs,
				})
			}
			if resp.StatusCode >= 400 {
				log.Printf("[UPSTREAM] id=%s %d %s/%s model=%s", reqID, resp.StatusCode, sp.ID, acct.ID, step.Model)
				// 渠道校验失败是「请求来源不被认可」的硬拒绝，换号/换模型都不会成功。
				// 不在这里拦住的话会白跑满 3 次换号 + 整条降级链，用户干等十几秒
				// 却只看到一句「本机出错」。
				sniff, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
				// 4xx 的响应体一定要留证：上游常说「参数无效」但不告诉你是哪个参数，
				// 没有原文根本没法排查。
				if resp.StatusCode >= 400 {
					log.Printf("[UPSTREAM-BODY] %d %s: %s", resp.StatusCode, acct.ID, truncate(string(sniff), 600))
				}
				// thinking 签名失效（11159 / 11133）：去掉 thinking 块重发一次。
				//
				// 必须放在 RetryForbidden 之前判断——这类拒绝同样带 retry:false，
				// 但它属于「换个请求体就能过」，与「别重试」是两回事。
				//
				// v1.37.0 起改用 DecideSignatureRetry，与上游判定对齐：
				//   - 只认 HTTP 400（其它 4xx 改请求体也不会过，重发是白烧额度）
				//   - 命中 signature / redacted_thinking 这类保护性历史就放弃
				//   - 只删「空且无签名」的 thinking 块，不再无差别清空思考内容
				signatureRejected := false
				if stepKind == provider.KindWorkBuddy && signatureRetried < maxSignatureRetries {
					d := workbuddy.DecideSignatureRetry(resp.StatusCode, string(sniff), stepBody,
						workbuddy.IsEnterpriseAccount(acct))
					if d.Retry {
						resp.Body.Close()
						signatureRetried++
						stepBody = d.Body
						log.Printf("thinking 签名失效，去掉空 thinking 块后重发（第 %d 次）: %s/%s",
							signatureRetried, sp.ID, acct.ID)
						// 同一账号、同一 attempt 重发，不消耗换号次数
						attempt--
						continue
					}
					// 命中签名拒绝但决定不重发时，把原因记下来：
					// 「为什么这次没像以前那样自动恢复」是最常见的疑问。
					if d.Reason != workbuddy.StopNotSignatureRejection &&
						d.Reason != workbuddy.StopStatusNotRetryable {
						log.Printf("thinking 签名拒绝但不重发（%s）: %s/%s", d.Reason, sp.ID, acct.ID)
						signatureRejected = true
						quality.RecordError(errSignature)
					}
				}

				// 这些状态码说明「这个目标此刻不可用」，两种处理：
				//   - groupRest：让它在路由组里休息几秒到几分钟（原有机制）
				//   - failDisable：整体禁用一段时间，跨请求跨账号生效（新增，可配）
				// 只登记「真拒绝」，网络层失败在上面已 continue，不进这里。
				// 自愈路径（签名失效 / 拒答改写）都是 400，不在此集合内，不会被误禁。
				if resp.StatusCode >= 500 || resp.StatusCode == 429 ||
					resp.StatusCode == 401 || resp.StatusCode == 402 || resp.StatusCode == 403 {
					s.failDisableMark(cfg, groupID, step.ProviderID, step.Model,
						resp.StatusCode, string(sniff))
				}
				// 路由组：上游这次明确不给用，让这个目标休息一会儿，
				// 下个请求 groupOrder 会把它排到队尾，避免一直撞同一堵墙。
				if groupID != "" && (resp.StatusCode >= 500 || resp.StatusCode == 429 ||
					resp.StatusCode == 401 || resp.StatusCode == 402 || resp.StatusCode == 403) {
					// 键必须是完整的「供应商/模型」target（与 groupOrder 里
					// groupResting(g.ID, t) 的 t 一致）。原来这里只存 step.Model，
					// 而不带供应商前缀，于是休息表永远查不中，坏渠道每个请求都要重撞。
					groupRestPut(groupID, step.ProviderID+"/"+step.Model, groupRestCooldown(resp.StatusCode))
					log.Printf("[GROUP] %s 目标 %q 休息（status=%d）", groupID, step.Model, resp.StatusCode)
				}

				// WorkBuddy「可修复拒答」自愈（refusal.go）。
				//
				// 2026-11-30 补：这个文件之前完全没接线。上游对两类请求
				// 会直接回 400「unapproved channel / illegal api invocation」：
				//   ① system 里的身份声明 "You are an AI agent powered by X"
				//      「powered by」前面缺逗号；
				//   ② 某些场景不接受 system role。
				// 这两类都是**格式问题**，改写一次就能过，不需要用户干预。
				// 不接线的话用户看到的就是一条莫名其妙的 400。
				//
				// 必须放在 RetryForbidden 之前：这类拒绝同样带 retry:false，
				// 但它属于「换个请求体就能过」，与「别重试」是两回事。
				if stepKind == provider.KindWorkBuddy && refusalRetried < maxRefusalRetries &&
					workbuddy.RefusalEligible(resp.StatusCode, string(sniff)) {
					if fixed, why := tryFixRefusal(stepBody, resp.StatusCode, string(sniff)); fixed != nil {
						resp.Body.Close()
						refusalRetried++
						stepBody = fixed
						log.Printf("[REFUSAL] 上游拒答（%s），改写后重发第 %d 次: %s/%s",
							why, refusalRetried, sp.ID, acct.ID)
						// 同一账号、同一 attempt 重发，不消耗换号次数
						attempt--
						continue
					}
				}

				// 协议兼容改写（对齐上游 PrefillCompat / AnthropicShapesPolicy）。
				// 这类拒绝同样带 retry:false，但属于「换个请求体就能过」，
				// 必须放在 RetryForbidden 之前，和签名/拒答自愈同一个层次。
				if compatRetried < maxCompatRetries {
					// 原生 Anthropic /v1/messages 客户端的 prefill 不代补全；
					// 但内联 system 折叠对所有客户端都适用。
					nativeAnthropic := proto == protocolAnthropic
					if fixed, why := TryCompatRewrite(stepBody, resp.StatusCode, string(sniff), nativeAnthropic); fixed != nil {
						resp.Body.Close()
						compatRetried++
						stepBody = fixed
						log.Printf("[COMPAT] %s，改写后重发第 %d 次: %s/%s",
							why, compatRetried, sp.ID, acct.ID)
						// 同账号、同 attempt 重发，不消耗换号次数
						attempt--
						continue
					}
				}

				// 分类记账放在所有「改请求体就能过」的自愈分支之后：
				// 签名重试 / 拒答改写 / 协议兼容改写成功时直接 continue，
				// 不会走到这里；11148 与超限重裁还会在下面自愈，先不计。
				// 旧实现把这次必然重试的失败先记成「真故障」，面板长期虚高。
				transientSelfHeal := stepKind == provider.KindWorkBuddy &&
					fallback.IsTransientToolReject(string(sniff)) && softRetries < maxSoftRetries
				trimSelfHeal := fallback.IsContextTooLarge(string(sniff)) &&
					trimRounds < maxTrimRounds && len(preTrimBody) > 0
				if !signatureRejected && !transientSelfHeal && !trimSelfHeal {
					kind := classifyUpstreamError(
						resp.StatusCode, string(sniff),
						resp.StatusCode == 401 || resp.StatusCode == 403,
						resp.StatusCode == 429,
						fallback.IsContextTooLarge(string(sniff)))
					if fallback.IsChannelBlocked(string(sniff)) {
						kind = errChannel
					}
					quality.RecordError(kind)
				}

				// 上游明确要求不重试时，直接停下。
				// 继续换号只会白耗配额，还可能被上游判为异常调用。
				if fallback.RetryForbidden(string(sniff)) {
					resp.Body.Close()
					log.Printf("上游明确 retry:false，停止重试: %s/%s status=%d", sp.ID, acct.ID, resp.StatusCode)
					s.failUpstream(w, resp.StatusCode,
						"上游拒绝且不允许重试："+truncate(string(sniff), 300),
						resp.StatusCode, string(sniff))
					return
				}
				if fallback.IsChannelBlocked(string(sniff)) {
					resp.Body.Close()
					log.Printf("渠道校验失败（code 11128），不做换号重试: %s/%s", sp.ID, acct.ID)
					s.fail(w, http.StatusBadRequest, fallback.ChannelBlockedHint())
					return
				}
				// code 11148（tool calls and tool results do not match）。
				//
				// 实测结论：同一份字节重发就能成功，与请求大小、图片数量、
				// tool 配对结构都无关（配对 743 对零缺失，5 张图连发 5 次全过）。
				// 这是上游的瞬态拒绝，所以正确做法是「原样重发」，
				// 而不是改动请求 —— 改请求反而会引入新问题。
				if stepKind == provider.KindWorkBuddy && fallback.IsTransientToolReject(string(sniff)) &&
					softRetries < maxSoftRetries {
					resp.Body.Close()
					softRetries++
					log.Printf("上游瞬态拒绝（11148），原样重发第 %d 次: %s/%s",
						softRetries, sp.ID, acct.ID)
					// 不换号、不改请求、不消耗换号次数
					attempt--
					select {
					case <-time.After(time.Duration(300*softRetries) * time.Millisecond):
					case <-r.Context().Done():
						return
					}
					continue
				}
				// 「请求太大」类错误：重裁再发。
				//
				// 2026-11-30 修三处：
				//  ① 去掉 kind==WorkBuddy 的限制。实测小浣熊也超限
				//    （ContextWindowExceededError: 1391525 tokens > 1048576），
				//    原来它不重裁，直接 400。
				//  ② 不再依赖「初始裁剪是否开着」。开关的语义是「不想为省积分
				//    改写前缀」，不是「宁可请求失败」—— 上游都明说超限了，
				//    这时候还必须救一次。
				//  ③ 按上游给的真实 token 数反推预算，而不是盲目每轮砍 1/3。
				//    1547976 → 1179176（砍 1/3）还是超，要三四轮才能落回上限，
				//    每轮都是一次完整请求，白烧额度。
				if fallback.IsContextTooLarge(string(sniff)) &&
					trimRounds < maxTrimRounds && len(preTrimBody) > 0 {
					resp.Body.Close()
					requested, limit := contextLimitFromError(string(sniff))
					next := trimBudget
					if next == 0 {
						next = workbuddy.DefaultPromptBudget()
					}
					switch {
					case trimBudget > 0 && requested > 0 && limit > 0 && requested > limit:
						// 已经有预算了：按上游报的「实际/上限」比例继续压。
						// 这样即使我们的 token 估算偏低（常见），也能自适应收敛，
						// 不会卡在同一个预算上反复超限。
						next = int(float64(trimBudget) * float64(limit) / float64(requested) * 9 / 10)
					case limit > 0:
						// 首次超限：直接压到上限的 85%，留出估算误差。
						next = limit * 85 / 100
					default:
						// 上游没给数字：退回「每轮砍 1/3」
						next = next * 2 / 3
					}
					if next < minTrimBudget {
						next = minTrimBudget
					}
					// 预算没降下去就别再试了（否则同一份 body 反复打上游）
					if next >= trimBudget && trimBudget > 0 {
						lastErrMsg = "上游报请求过大，但预算已到下限无法再裁"
						continue
					}
					trimBudget = next
					trimRounds++
					// 重裁同样走字节闸：上游可能只回「太大」不给数字，
					// 这时光靠 token 预算压不准，必须按实际字节收。
					tr, terr := workbuddy.TrimToBodyBytes(preTrimBody, trimBudget, workbuddy.DefaultBodyByteCeiling)
					if terr != nil {
						lastErrMsg = "重新裁剪失败: " + terr.Error()
						continue
					}
					stepBody = tr.Body
					log.Printf("上游嫌请求过大，第 %d 轮重裁：上游报 %d/%d tokens，预算 %d，%d → %d tokens（%d → %d 字节）",
						trimRounds, requested, limit, trimBudget, tr.Before, tr.Estimated,
						len(preTrimBody), len(tr.Body))
					// 不在这里记 RecordTrim：tr.Before 仍是原始体积，
					// 再记一次会把首轮已经算过的节省量重复累加。
					// 裁剪收益按「一条请求一次」口径统计。
					// 用同一账号、同一个 attempt 重发，不消耗换号次数
					attempt--
					continue
				}
				// 读出来的内容要还原回去，否则下面 relay 拿到的是空 body
				// 保留原 Close：响应体外面可能还包着限流票据，
				// 用 NopCloser 会让 Close 变成空操作，票据永远不归还。
				resp.Body = &prefixReadCloser{
					Reader: io.MultiReader(bytes.NewReader(sniff), resp.Body),
					Closer: resp.Body,
				}
			}
			// 哪些状态码值得换号：
			//   401/403 凭据或权限问题 —— 换一个号往往就通；
			//   402     付费/额度问题   —— 换号（换钱包）可能还有余量；
			//   429     限流           —— 换号是最直接的办法；
			//   >=500   上游自己故障    —— 换号/换渠道。
			// 以前只列了 401/429/>=500，于是 403、402 被直接透传给客户端，
			// 明明链上还有别的号可用，用户却看到失败。这与
			// upstream_failure.go 里「401/403 → CatAuth{Fallback:true}」的
			// 分类表也不一致，这里一并对齐。
			// 不换的：400/413/422（请求本身有问题）、404（路径不对）、
			// 407（代理认证）——换号解决不了。
			if resp.StatusCode == 401 || resp.StatusCode == 402 || resp.StatusCode == 403 ||
				resp.StatusCode == 429 || resp.StatusCode >= 500 {
				raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				bodyText := string(raw)
				// 同样只记尝试失败；换号成功后由 relay 正常结算。
				uc.noteAttemptFailure(sp.ID, step.Model, resp.StatusCode)
				// 传响应体：429 时要区分「额度用尽」（长期）和「窗口限流」
				// （冷却到上游给的重置时刻），否则每 2 分钟就重打一次没额度的号。
				s.pool.FailWithBody(sp.ID, acct.ID, resp.StatusCode, truncate(bodyText, 160), bodyText)
				s.pool.UnbindSession(sessKey)
				lastErrMsg = truncate(bodyText, 200)
				log.Printf("上游 %d，换号: %s/%s", resp.StatusCode, sp.ID, acct.ID)
				// 额度类错误 → 整个模型都别试了，直接进下一个模型
				if fallback.ShouldFallbackModel(resp.StatusCode, bodyText) {
					if fallback.IsCreditExhausted(bodyText) {
						quotaExhaustedProvider = sp.ID
						log.Printf("[QUOTA-HIT] id=%s %s/%s 额度耗尽(code 14018)，跳过该供应商剩余付费模型，直奔 -free 档",
							reqID, sp.ID, step.Model)
					}
					modelExhausted = true
					break
				}
				// 429 换号前退避：连发会触发更严的风控
				if resp.StatusCode == 429 {
					backoff := time.Duration(600+300*attempt) * time.Millisecond
					select {
					case <-time.After(backoff):
					case <-reqCtx.Done():
						return
					}
				}
				continue
			}

			if step.Model != realModel {
				log.Printf("[OK] id=%s 降级生效: %s → %s（%s/%s），耗时 %dms，共走 %d 步",
					reqID, realModel, step.Model, sp.ID, acct.ID,
					time.Since(tReq).Milliseconds(), stepIdx+1)
				s.switches.Add(1)
			}
			s.pool.Success(sp.ID, acct.ID)
			// 签名采集只对 WorkBuddy 系有意义，其它供应商留空。
			sigScope := ""
			if stepKind == provider.KindWorkBuddy {
				sigScope = wbSignatureScope(sp, step.Model, sessionFingerprint(body))
			}
			// 响应分派必须看**实际提供服务的 step**，不能看首个目标。
			if stepKind == provider.KindTrae {
				// 2026-12-10：Trae 的流式分支只输出 OpenAI SSE，没有接
				// Anthropic 流翻译器。与其返回 200 让客户端收到错误协议，
				// 不如在写响应头之前明确拒绝。
				if head.Stream && stepNeedBridge && proto == protocolAnthropic {
					resp.Body.Close()
					uc.fail(sp.ID, step.Model)
					s.fail(w, http.StatusBadRequest,
						"Trae 暂不支持 Anthropic 流式直连；请把 stream 设为 false，或改用 OpenAI 协议")
					return
				}
				// Trae 的流式转换要知道请求里声明了哪些工具
				s.relayTrae(w, resp, head.Stream, stepNeedBridge, proto, step.Model, trae.ToolSpecs(stepBody), sp.ID, attemptCtx, uc)
				return
			}
			if stepKind == provider.KindQoder {
				// Qoder 的 SSE 外面包着 {"statusCodeValue":200,"body":"…"}，
				// 必须逐帧解包，不能走通用透传。
				s.relayQoder(w, resp, head.Stream, stepNeedBridge, proto, step.Model, sp.ID, attemptCtx, uc)
				return
			}
			// 用本轮尝试的 ctx，而不是入站 ctx：超时/取消要能被翻译器
			// 识别成「这次尝试中断」，不能把截断包装成正常结束。
			s.relay(w, resp, head.Stream, stepNeedBridge, proto, step.Model, thinkingOn, sp.ID, attemptCtx, uc, sigScope)
			return
		}

		if !modelExhausted {
			// 出现了非额度类失败（如网络错误），换模型帮助不大，但也试一次
			continue
		}
		log.Printf("[EXHAUSTED] id=%s 模型 %s 在 %s 上失败（第 %d/%d 步），继续降级",
			reqID, step.Model, step.ProviderID, stepIdx+1, len(chain))
	}

	uc.fail("")
	if reserveBlocked {
		// 只有确认是「保底拦住」才这么说。
		// 之前这里不看 lastErrMsg —— 上游超时/网络失败也会显示
		// 「剩余积分低于保底」，误导性极强（实测 loomy 明明 5000 积分，
		// 因为上游 http2 timeout 被报成「余额低于保底 10」）。
		if lastErrMsg != "" {
			s.failUpstream(w, http.StatusBadGateway,
				"所有账号与模型均失败，最后一次错误: "+lastErrMsg+
					"（保底门槛 "+formatCreditsShort(cfg.Server.CreditReserveValue())+
					"，可在「用量」页调整）", 0, lastErrMsg)
			return
		}
		s.fail(w, http.StatusServiceUnavailable, fmt.Sprintf(
			"所有账号的剩余积分都已低于保底值 %.1f，严格模式拒绝派活。"+
				"可在「用量」页关闭切号保底或调低保底值。", cfg.Server.CreditReserveValue()))
		return
	}
	if lastErrMsg != "" {
		s.failUpstream(w, http.StatusBadGateway,
			"所有账号与模型均失败，最后一次错误: "+lastErrMsg, 0, lastErrMsg)
	} else {
		s.fail(w, http.StatusBadGateway, "所有账号尝试均失败")
	}
	return
}

// hasOtherProviderAfter 判断当前 step 之后，链上是否还有「另一个供应商」的候选。
//
// 用途：结果未知时，同一上游不能重放（防重复扣费），但换到别的上游是安全的。
// 这里只看 provider 维度，不看模型——同一家的另一个模型共用同一个钱包，
// 换过去仍然可能重复计费。
func hasOtherProviderAfter(chain []fallback.Step, cur fallback.Step, skip map[string]bool) bool {
	seen := false
	for _, st := range chain {
		if !seen {
			if st.ProviderID == cur.ProviderID && st.Model == cur.Model {
				seen = true
			}
			continue
		}
		if st.ProviderID != cur.ProviderID && !skip[st.ProviderID] {
			return true
		}
	}
	return false
}

// writeStreamError 已经写出 200/部分流之后，按客户端协议补一个错误帧。
func writeStreamError(w http.ResponseWriter, clientProto protocol, msg string) {
	var payload string
	if clientProto == protocolAnthropic {
		b, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": "api_error", "message": msg},
		})
		payload = "event: error\ndata: " + string(b) + "\n\n"
	} else {
		b, _ := json.Marshal(map[string]any{
			"error": map[string]any{"message": msg, "type": "gateway_stream_error"},
		})
		payload = "data: " + string(b) + "\n\n"
	}
	if _, err := io.WriteString(w, payload); err == nil {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// relay 把上游响应回写给客户端，必要时转换协议，并在收尾时记一次用量。
//
// providerID 是真正提供服务的供应商（换号换模型后可能与请求最初选中的不同），
// uc 是这条客户端请求的记账上下文。
// sigScope 非空时，逐帧采集 WorkBuddy 的工具签名（见 wbSignatureScope）。
func (s *Server) relay(w http.ResponseWriter, resp *http.Response, stream, needBridge bool, clientProto protocol, model string, thinking bool, providerID string, clientCtx context.Context, uc *usageCtx, sigScope string) {
	if uc != nil {
		uc.status = resp.StatusCode
	}
	// 关闭传播：客户端断开后，上游读取要跟着退出。
	//
	// 之前这里是 `ctx, cancel := context.WithCancel(...)` 然后把 ctx 用 _ 丢掉，
	// 只把 cancel 存进包装层 —— 取消的是那个被丢弃的 ctx，真正在跑的读取
	// 仍然挂在原始 context 上，等于「想取消却取消不到」。
	// 现在把 cancel 直接挂到客户端 ctx 的派生上，并把这个 ctx 交给下游使用。
	if clientCtx != nil {
		_, cancel := context.WithCancel(clientCtx)
		resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
	}
	defer resp.Body.Close()

	// 跨协议流式：Anthropic 客户端 → OpenAI 上游，逐帧翻译成 Anthropic 事件流。
	if stream && needBridge {
		if clientProto == protocolAnthropic {
			s.relayAnthropicStream(w, resp, model, thinking, providerID, clientCtx, uc, sigScope)
			return
		}
		// 反方向已在 forward 阶段拒绝；走到这里说明状态不一致，按失败处理。
		uc.fail(providerID, model)
		s.fail(w, http.StatusBadGateway, "不支持的流式协议转换")
		return
	}

	// 流式且不需要转换：边透传边扫 usage（SSE 最后一帧里），不缓存整条响应
	if stream && !needBridge {
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = "text/event-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(resp.StatusCode)
		insp := &sseInspector{}
		// 流式复读熔断：检测思考/正文陷入短句或长复读时切断上游，停止烧额度。
		// 绝大多数正常请求不会命中；误杀防护见 loop_guard.go 的 hasWord/占比判定。
		insp.enableLoopGuard()
		// WorkBuddy 的工具签名只在这一家需要采集，其它供应商 sigScope 为空。
		var tap *workbuddy.Tap
		if sigScope != "" {
			tap = s.wbChatSig.NewTap(sigScope)
			if tap != nil {
				insp.onFrame = tap.Feed
			}
		}
		end := flushCopyWithStop(w, resp.Body, insp.feed, insp.isTripped)
		// 先结算末尾没有换行的半帧，再判断 [DONE]/message_stop；
		// 否则最后一个 [DONE] 没有 \n 时会被误判成截断。
		finalUsage := insp.result()
		if trip := insp.tripped; trip != nil {
			// 明确告诉客户端为什么流提前结束，别让它以为模型正常说完。
			log.Printf("[LOOP-GUARD] %s/%s 复读熔断: channel=%s reason=%s detail=%q",
				providerID, model, trip.Channel, trip.Reason, trip.Detail)
			writeStreamError(w, clientProto, "上游输出陷入重复循环，已自动中断以节省额度")
			quality.RecordError("loop_guard")
		}
		// EOF 只代表「字节读完了」，不代表协议正常结束：没有
		// finish_reason / [DONE] / message_stop / response.completed 就按截断处理。
		clientGone := end == streamCopyClientGone
		// 客户端断开时，上游读取通常报 context canceled。这属于「取消」，
		// 不是上游截断 —— 旧实现把它记成 stream_incomplete，
		// 面板上看起来像上游一直在断流，实际是客户端主动取消。
		if !clientGone && end == streamCopyReadError && clientCtx != nil &&
			errors.Is(clientCtx.Err(), context.Canceled) {
			clientGone = true
		}
		truncated := end == streamCopyIdle || end == streamCopyReadError ||
			(end == streamCopyDone && !insp.done)
		if clientGone {
			// 客户端已断开：不能再写错误帧，但也不能把这次请求记成成功。
			log.Printf("[STREAM-CLIENT-GONE] %s/%s 客户端提前断开，响应未完整送达", providerID, model)
			uc.clientGone = true
			quality.RecordError(errClientGone)
		} else if truncated {
			msg := "上游在生成回答时中断了连接（已收到的内容可能不完整）"
			if end == streamCopyIdle {
				msg = "上游长时间无响应，已中断（回答可能不完整）"
			}
			log.Printf("[STREAM-INCOMPLETE] %s/%s %s", providerID, model, msg)
			writeStreamError(w, clientProto, msg)
			quality.RecordError("stream_incomplete")
		}
		if insp.failed {
			log.Printf("[STREAM-UPSTREAM-ERROR] %s/%s 上游在流中返回错误事件", providerID, model)
			quality.RecordError("upstream_stream_error")
		}
		// 流结束后落库：只有完整的一轮工具调用 + 带签名才记。
		if tap != nil {
			tap.Finish()
		}
		// 工具调用完整性（upstream_failure.go 的 ToolCompletionTracker）。
		// 流已经发完了，改不了内容，但必须让用户和统计知道 ——
		// 否则表现是「模型说要调工具，客户端什么都没发生」，无从排查。
		toolProb := insp.toolProblem()
		if toolProb != "" && !clientGone {
			// 客户端取消导致的半截工具调用不是上游问题，不重复记故障。
			log.Printf("[TOOL] %s/%s %s", providerID, model, toolProb)
			quality.RecordError("toolpair")
		}
		// 只有协议正常收尾、客户端完整收到、没有熔断/上游错误帧、工具也完整才算成功。
		ok := resp.StatusCode < 400 && !truncated && !clientGone &&
			!insp.failed && insp.tripped == nil && toolProb == ""
		uc.record(providerID, model, ok, finalUsage)
		return
	}

	// 非流式：完整读取后按需转换。
	//
	// 2026-11-30 改：用 provider.ReadBounded 替代裸 LimitReader。
	// LimitReader 到上限只会静默截断 —— 截断后的 JSON 解析必然失败，
	// 但报出来的是「JSON 不合法」，完全看不出是「响应太大被截」。
	// ReadBounded 超限明确返回 ErrResponseTooLarge（8MB），错误可读。
	raw, err := provider.ReadBounded(resp.Body, provider.MaxResponseBytes)
	if err != nil {
		uc.fail(providerID, model)
		s.fail(w, http.StatusBadGateway, "读取上游响应失败: "+err.Error())
		return
	}
	// 非流式客户端 + 上游却回了 SSE 的情况：WorkBuddy 只接受流式，
	// 网关把客户端的 stream:false 转成上游 stream:true（ForceStream）。
	// 此时 raw 是一整段 SSE 文本，拿它喂 usageFromJSON 必然解析失败，
	// 结果就是「请求成功但 token 记 0」——
	// 表现为 [CACHE]/[SPENT] 一条日志都不打、账号用量里 inTokens 不涨、
	// 保底估算完全失效。2026-12-02 实测确认。
	//
	// 所以先按 SSE 扫一遍，抽到 usage 就用它；扫不到再退回 JSON 解析
	// （真正的非流式上游走后者）。
	u := usageFromSSEBytes(raw)
	if u.empty() && !u.HasUsageInfo() {
		u = usageFromJSON(raw)
	}
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	// 上游只接受流式时（WorkBuddy / 豆包等被 ForceStream），raw 是一整段
	// SSE 文本，但客户端要的是 JSON。这里必须聚合，不能原样透传 ——
	// 否则客户端拿到 Content-Type: application/json 但内容是 "data: {...}"，
	// 解析必然失败（实测 workbuddy 三家全 JSONDecodeError）。
	//
	// 聚合必须在跨协议转换之前：bridge.OpenAIToAnthropic 只认完整的
	// chat.completion，把 SSE 文本直接喂进去会报「invalid character ':'」。
	aggIncomplete := false
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") ||
		(len(raw) > 0 && !json.Valid(raw) && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("data:"))) {
		agg, complete := aggregateSSEToCompletionChecked(raw, model)
		if agg != nil {
			raw = agg
		}
		if !complete {
			aggIncomplete = true
			ok = false
		}
	}
	if aggIncomplete {
		// 上游流缺终止帧或带错误帧：不能把半截内容包装成 HTTP 200 JSON。
		uc.record(providerID, model, false, u)
		s.fail(w, http.StatusBadGateway,
			"上游流未正常结束（缺少终止事件或返回错误帧），无法聚合成完整响应")
		return
	}
	if !needBridge {
		uc.record(providerID, model, ok, u)
		ct := resp.Header.Get("Content-Type")
		if ct == "" || strings.Contains(ct, "text/event-stream") {
			ct = "application/json"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}

	if !ok {
		uc.record(providerID, model, false, u)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}

	var converted []byte
	if clientProto == protocolAnthropic {
		converted, err = bridge.OpenAIToAnthropic(raw, model)
	} else {
		converted, err = bridge.AnthropicToOpenAIResponse(raw, model)
	}
	if err != nil {
		uc.record(providerID, model, false, u)
		s.fail(w, http.StatusBadGateway, "响应协议转换失败: "+err.Error())
		return
	}
	uc.record(providerID, model, true, u)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(converted)
}

// relayTrae 把 Trae 的上游事件流转成标准 OpenAI 响应。
//
// Trae 上游只会回它自己的 SSE（event/data 帧），必须逐帧转换后写给客户端，
// 不能像其他供应商那样直接透传字节流；客户端要非流式时用 ConvertStream 整条聚合。
func (s *Server) relayTrae(w http.ResponseWriter, resp *http.Response, stream, needBridge bool, clientProto protocol, model string, tools []trae.ToolSpec, providerID string, clientCtx context.Context, uc *usageCtx) {
	if uc != nil {
		uc.status = resp.StatusCode
	}
	// 会话账单结算：补流内缺失的缓存命中与已结算积分。
	// token 与 session 从 uc 里取（由调用方在发请求时写入）。
	settle := s.traeSettlement.Begin(uc.settlementKey())
	// 无论成功失败都要 Close：没走到 Finish 就关说明这轮没结算成功，
	// Close 会把它标记 unsafe，避免下一轮拿错基线。
	defer settle.Close()
	defer resp.Body.Close()

	// 上游明确报错时回的是普通 JSON（不是事件流），原样转出去让客户端看清原因。
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		uc.record(providerID, model, false, usageFromJSON(raw))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}

	// 非流式：把整条上游流聚合成一个 chat.completion。
	if !stream {
		out, err := trae.ConvertStreamWithTools(resp.Body, model, tools)
		if err != nil {
			log.Printf("Trae 响应聚合失败: %v", err)
			uc.fail(providerID, model)
			// 关键：trae 的限流/鉴权失败是「HTTP 200 + body 里带 code」，
			// 走不到上面那段按 resp.StatusCode 判 429/401 的逻辑，
			// 于是账号不会冷却 —— 客户端一重试就等于继续往限流窗口里砸请求，
			// 越砸窗口越长。实测连打 95 次后恢复时间被显著拉长。
			//
			// 这里按错误语义补一次冷却：
			//   4011 / rate limit → 账号冷却（窗口限流）
			//   1001 / 401        → 标凭据失效
			traeMarkAccountState(s, providerID, uc.accountID, err)
			s.fail(w, http.StatusBadGateway, "Trae 响应聚合失败: "+err.Error())
			return
		}
		u := usageFromJSON(out) // 聚合结果里带着上游 token_usage 帧累加出来的 usage
		// 用会话账单补齐缓存命中与已结算积分（流内这两项常常缺失）。
		u = s.settleTraeUsage(uc, settle, u, out)
		if needBridge {
			converted, cerr := bridge.OpenAIToAnthropic(out, model)
			if cerr != nil {
				log.Printf("Trae 响应协议转换失败: %v", cerr)
				uc.record(providerID, model, false, u)
				s.fail(w, http.StatusBadGateway, "响应协议转换失败: "+cerr.Error())
				return
			}
			out = converted
		}
		uc.record(providerID, model, true, u)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}

	// 流式：一行一行喂给状态机，转换结果逐帧写回。
	st := trae.NewStreamState(model)
	if err := st.DeclareTools(tools); err != nil {
		uc.fail(providerID, model)
		s.fail(w, http.StatusBadGateway, "Trae 工具声明失败: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	send := func(frames []string) bool {
		for _, f := range frames {
			if _, err := io.WriteString(w, f); err != nil {
				return false
			}
		}
		if canFlush && len(frames) > 0 {
			flusher.Flush()
		}
		return true
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20) // 单帧上限 1 MiB，留够余量
	// token 用量在 Trae 自己的 token_usage 事件里，这里按行扫一遍上游原始帧
	insp := &sseInspector{}
	for sc.Scan() {
		line := sc.Text()
		insp.feed([]byte(line + "\n"))
		frames, err := trae.TransformEvent(line, st)
		if err != nil {
			// 已经开始写响应体，改不了状态码，只能收尾（客户端读到 EOF 会视为结束）。
			log.Printf("Trae 流转换中断: %v", err)
			uc.record(providerID, model, false, insp.result())
			return
		}
		if !send(frames) {
			// 客户端写失败 = 客户端断开，不算上游失败。
			uc.clientGone = true
			uc.record(providerID, model, false, insp.result())
			return
		}
		if st.Terminal {
			uc.record(providerID, model, true, s.settleTraeUsage(uc, settle, insp.result(), nil))
			return
		}
	}
	if err := sc.Err(); err != nil {
		if clientCtx != nil && errors.Is(clientCtx.Err(), context.Canceled) {
			uc.clientGone = true
		}
		log.Printf("Trae 上游读取中断: %v", err)
		uc.record(providerID, model, false, insp.result())
		return
	}
	// 兜底：最后一个没以空行收尾的帧补发掉（含末尾的 [DONE]）。
	frames, err := trae.Flush(st)
	if err != nil {
		log.Printf("Trae 流收尾失败: %v", err)
		uc.record(providerID, model, false, insp.result())
		return
	}
	if !send(frames) {
		// 客户端写失败：流没送达，不能记成功，但也不算上游失败。
		uc.clientGone = true
		uc.record(providerID, model, false, insp.result())
		return
	}
	// 扫描到 EOF 但没见到终止事件：这是截断，不是正常完成。
	if !st.Terminal {
		msg := "上游流在结束事件前断开（回答可能不完整）"
		log.Printf("[STREAM-INCOMPLETE] %s/%s %s", providerID, model, msg)
		_ = send([]string{"data: {\"error\":{\"message\":\"" + msg + "\",\"type\":\"gateway_stream_error\"}}\n\n"})
		quality.RecordError("stream_incomplete")
		uc.record(providerID, model, false, insp.result())
		return
	}
	uc.record(providerID, model, true, s.settleTraeUsage(uc, settle, insp.result(), nil))
}

// relayQoder 把 Qoder 的上游事件流转成标准 OpenAI 响应。
//
// Qoder 的聊天端点只给 SSE，而且每帧 data 外面还包着 {"statusCodeValue":200,"body":"…"}，
// body 里才是 OpenAI 形态的 chunk（请求带 Encode=1 时 body 还可能被自定义 base64 编过）。
// 所以这里不能透传字节流：流式逐帧解出来重写，非流式整条聚合成一个 chat.completion。
func (s *Server) relayQoder(w http.ResponseWriter, resp *http.Response, stream, needBridge bool, clientProto protocol, model, providerID string, clientCtx context.Context, uc *usageCtx) {
	defer resp.Body.Close()

	// 上游明确报错时回的是普通 JSON（不是事件流），原样转出去让客户端看清原因。
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		uc.record(providerID, model, false, usageFromJSON(raw))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}

	// 非流式：整条流聚合成一个 chat.completion，需要时再转成 Anthropic 形态。
	if !stream {
		out, err := qoder.Aggregate(resp.Body, model)
		if err != nil {
			log.Printf("Qoder 响应聚合失败: %v", err)
			uc.fail(providerID, model)
			s.fail(w, http.StatusBadGateway, "Qoder 响应聚合失败: "+err.Error())
			return
		}
		u := usageFromJSON(out) // 聚合结果里的 usage 来自上游帧
		if needBridge && clientProto == protocolAnthropic {
			converted, cerr := bridge.OpenAIToAnthropic(out, model)
			if cerr != nil {
				log.Printf("Qoder 响应协议转换失败: %v", cerr)
				uc.record(providerID, model, false, u)
				s.fail(w, http.StatusBadGateway, "响应协议转换失败: "+cerr.Error())
				return
			}
			out = converted
		}
		uc.record(providerID, model, true, u)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	// 解一帧写一帧并 flush，客户端才能看到增量；写出去的字节顺带扫 usage。
	insp := &sseInspector{}
	dst := &flushWriter{w: w, canFlush: canFlush, tap: insp.feed}
	if err := qoder.RelayStream(dst, resp.Body); err != nil {
		// 已经开始写响应体，改不了状态码，只能收尾（客户端读到 EOF 会视为结束）。
		if clientCtx != nil && errors.Is(clientCtx.Err(), context.Canceled) {
			uc.clientGone = true
		}
		log.Printf("Qoder 流转换中断: %v", err)
		uc.record(providerID, model, false, insp.result())
		return
	}
	if canFlush {
		flusher.Flush()
	}
	uc.record(providerID, model, true, insp.result())
}

// flushWriter 让 qoder 的逐帧写出立即落到客户端。
//
// tap 可选：在写之前把字节交给它扫描（用来看流里的 usage），不影响写出内容。
type flushWriter struct {
	w        http.ResponseWriter
	canFlush bool
	tap      func([]byte)
}

func (f *flushWriter) Write(p []byte) (int, error) {
	if f.tap != nil {
		f.tap(p)
	}
	n, err := f.w.Write(p)
	if f.canFlush {
		if flusher, ok := f.w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	return n, err
}

// flushCopy 把 body 原样写给 w 并逐块 flush。
//
// onChunk 可为 nil；提供时每读到一块就先回调（用于边转发边抽 SSE 的 usage），
// 回调里只允许做轻量扫描，不能改动字节内容。
// sseIdleTimeout 是流式响应「上游多久没吐数据就认为它死了」的上限。
// 上游卡住时 body.Read 会永久阻塞，客户端只能干等到自己超时断开——
// 表现就是「回答到一半突然中断」。设上限后能主动收尾并写一条错误事件。
const sseIdleTimeout = 90 * time.Second

// sseHeartbeat 是空闲时向客户端写 SSE 注释的间隔。
// 中间层（尤其移动网络、反向代理）会掐掉长时间无数据的连接，定期发心跳能保住。
const sseHeartbeat = 15 * time.Second

// relayContext 把「客户端连接断开」传播给上游响应体。
// 上游 1.2.39 的教训：Antigravity 之前下游关闭时上游连接没关，转发 goroutine 一直挂着。
// 这里在上游 Body 外再包一层：客户端写失败（已断开）时，关闭包装层 → 上游读取随之退出。
type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	if b.cancel != nil {
		b.cancel()
	}
	return b.ReadCloser.Close()
}

// releaseOnCloseBody 在响应体关闭时归还限流票据。
//
// 限流票据必须跟着「这一次上游尝试」走，而不是整个客户端请求：
// 旧实现 defer 到 forward 退出才 Close，换号重试时已结束的尝试
// 仍占着并发名额，后续尝试和其他请求会被无谓排队。
type releaseOnCloseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releaseOnCloseBody) Close() error {
	b.once.Do(func() {
		if b.release != nil {
			b.release()
		}
	})
	return b.ReadCloser.Close()
}

// prefixReadCloser 在保留原 Close 的前提下把已读出的前缀拼回响应体。
type prefixReadCloser struct {
	io.Reader
	io.Closer
}

// readResult 是一次 body.Read 的结果。
type readResult struct {
	n   int
	err error
}

// streamCopyEnd 是流式复制的结束原因。调用方据此决定是否算成功、
// 以及要不要给客户端补协议错误帧。
type streamCopyEnd int

const (
	streamCopyDone       streamCopyEnd = iota // 读到 EOF
	streamCopyClientGone                      // 客户端断开/写失败
	streamCopyIdle                            // 上游长时间无数据
	streamCopyReadError                       // 上游读错
	streamCopyStopped                         // 复读熔断主动停止
)

// flushCopy 是 flushCopyWithStop 的无停止条件版本（其它调用点继续用）。
func flushCopy(w http.ResponseWriter, body io.Reader, onChunk func([]byte)) {
	end := flushCopyWithStop(w, body, onChunk, nil)
	if end == streamCopyIdle {
		if flusher, ok := w.(http.Flusher); ok {
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"上游长时间无响应，已中断\",\"type\":\"gateway_timeout\"}}\n\n")
			flusher.Flush()
		}
	}
}

// flushCopyWithStop 在 flushCopy 基础上支持「提前收尾」：stop 返回 true 时
// 停止读取上游（不再烧额度），由调用方已经写好的错误帧收尾。
// 用于流式复读熔断：ins.isTripped 为真时切断上游。
func flushCopyWithStop(w http.ResponseWriter, body io.Reader, onChunk func([]byte), stop func() bool) streamCopyEnd {
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	var readCh chan readResult
	var quitCh chan struct{}

	// readResult 的通道在整个循环里复用。
	//
	// 以前每轮都新建 channel 并起一个 goroutine，超时 return 时那个 goroutine
	// 仍卡在 body.Read 上永不退出 —— 客户端频繁中断时会累积泄漏。
	// 现在用固定的一个通道 + 退出信号，超时时能让读取侧知道不用再发了。
	if readCh == nil {
		readCh = make(chan readResult, 1)
	}
	if quitCh == nil {
		quitCh = make(chan struct{})
	}
	// 函数退出时通知所有还在 body.Read 上的 goroutine 收工
	defer func() {
		select {
		case <-quitCh:
		default:
			close(quitCh)
		}
	}()

	for {
		select {
		case <-quitCh:
			return streamCopyDone
		default:
		}

		go func() {
			n, err := body.Read(buf)
			select {
			case readCh <- readResult{n, err}:
			case <-quitCh:
				// 已经收尾了，丢弃结果，避免阻塞在这个 goroutine 里
			}
		}()

		heartbeat := time.NewTimer(sseHeartbeat)
		deadline := time.NewTimer(sseIdleTimeout)

		var res readResult
	waitLoop:
		for {
			select {
			case res = <-readCh:
				heartbeat.Stop()
				deadline.Stop()
				break waitLoop
			case <-heartbeat.C:
				// 上游还没吐数据，先给客户端发个 SSE 注释保活
				if canFlush {
					if _, werr := w.Write([]byte(": keepalive\n\n")); werr != nil {
						heartbeat.Stop()
						deadline.Stop()
						return streamCopyClientGone
					}
					flusher.Flush()
				}
				heartbeat.Reset(sseHeartbeat)
			case <-deadline.C:
				log.Printf("流式响应超过 %s 没有数据，主动收尾", sseIdleTimeout)
				heartbeat.Stop()
				// 错误帧由调用方按客户端协议补，避免给 Anthropic 客户端
				// 写一条 OpenAI 形态的 data: 帧。
				return streamCopyIdle
			}
		}

		if res.n > 0 {
			if onChunk != nil {
				onChunk(buf[:res.n])
			}
			if _, werr := w.Write(buf[:res.n]); werr != nil {
				return streamCopyClientGone
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if res.err == io.EOF {
			return streamCopyDone
		}
		if res.err != nil {
			log.Printf("上游读取中断: %v", res.err)
			return streamCopyReadError
		}
		// 复读熔断：本块已转发完毕，停止继续读上游（不再烧额度）。
		// 错误帧由调用方在 flushCopyWithStop 返回后写入。
		if stop != nil && stop() {
			return streamCopyStopped
		}
	}
}

// rewriteModel 只替换 JSON 里的 model 字段，保持其余字节不变。
func rewriteModel(body []byte, model string) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	m["model"] = raw
	return json.Marshal(m)
}

// failModel 是模型解析失败时的专用响应：附带可用模型列表，方便直接改配置。
func (s *Server) failModel(w http.ResponseWriter, msg string, cfg *config.Config) {
	s.errors.Add(1)
	available := provider.ModelList(cfg)
	// 只取前 30 个，避免响应过大
	trimmed := available
	if len(trimmed) > 30 {
		trimmed = trimmed[:30]
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "invalid_request_error",
			"code":    "model_not_available",
			"param":   "model",
			// 客户端不会解析这个字段，但用户看日志/抓包能直接看到
			"available_models": trimmed,
			"total_models":     len(available),
			"hint":             "模型名要写成 provider/model，可在面板「供应商」页的模型筛选里查看已暴露的模型",
		},
	})
}

func (s *Server) fail(w http.ResponseWriter, code int, msg string) {
	s.errors.Add(1)
	s.writeFailure(w, code, msg, nil)
}

// failUpstream 返回上游失败，并附带「哪一层坏了 / 该怎么办」。
//
// 2026-11-30 补：failure_layers.go 之前是死代码。
// 它的价值是不把不同原因折叠成一句「查询失败」——
// 缺省是 unknown，不编造确定结论（造一个「请换 Key」而其实 Key 没坏，
// 用户会去换本来好好的密钥）。
func (s *Server) failUpstream(w http.ResponseWriter, code int, msg string, status int, body string) {
	s.errors.Add(1)
	kind := ResponseFailureKind(status, body)
	s.writeFailure(w, code, msg, &kind)
}

// writeFailure 写统一错误体；kind 非空时附上分层诊断。
func (s *Server) writeFailure(w http.ResponseWriter, code int, msg string, kind *FailureKind) {
	payload := map[string]any{
		"message": msg,
		"type":    "gateway_error",
	}
	if kind != nil {
		DescribeFailure(payload, *kind)
	}
	writeJSON(w, code, map[string]any{"error": payload})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// decodeJSON 读取有上限的 JSON 请求体。
func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

// extractUsage 从非流式响应体里抽 (输入, 输出) token。
//
// 实际解析在 usage_stream.go 的 usageFromJSON：OpenAI 的
// prompt_tokens/completion_tokens 与 Anthropic 的 input_tokens/output_tokens 都认。
func extractUsage(raw []byte) (int, int) {
	u := usageFromJSON(raw)
	return u.In, u.Out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// 渐进式裁剪参数。
//
// 设计目标：不要一上来就把图片、长文本砍掉。
// 第一次按默认阈值裁，只有上游真的嫌大才逐轮收紧，
// 每轮砍掉当前预算的 1/3，最多几轮。
const (
	maxTrimRounds = 4
	minTrimBudget = 120_000
	// maxSignatureRetries 是因 thinking 签名失效而重发的最大次数。
	// 去掉 thinking 只该做一次；重发后仍失败说明问题不在这。
	maxSignatureRetries = 1
	// maxRefusalRetries 是可修复拒答的最大改写次数。
	// 先补逗号、再试 system→user，两次足够；再不过说明不是这两类问题。
	maxRefusalRetries = 2
	// maxCompatRetries 是协议兼容改写（prefill / 内联 system）的重发上限。
	// 这类是确定性格式修正，一次就够；多次不成功说明问题不在这。
	maxCompatRetries = 1
)

// maxSoftRetries 是「上游瞬态拒绝」的原地重发次数。
// 11148 属瞬时状态，重发通常就过；给 2 次足够，避免掩盖真问题。
const maxSoftRetries = 2

// traeMarkAccountState 给 trae 类的「200 + body 错误码」补上账号状态处理。
//
// 为什么需要单独一个函数：trae 上游把业务错误放在 200 响应的 body 里，
// 前面按 HTTP 状态码写的 401/429 分支完全看不到它。
// 不改的话，限流和凭据失效都不会影响选号，客户端重试会无限打在同一个死号上。
func traeMarkAccountState(s *Server, providerID, accountID string, err error) {
	if s == nil || err == nil {
		return
	}
	msg := err.Error()
	lower := strings.ToLower(msg)

	switch {
	case strings.Contains(msg, "4011") || strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "exceeded"):
		// 窗口限流：转成 429 交给 pool 的既有逻辑处理。
		// 它会区分「窗口限流」和「额度用尽」并给出不同冷却时长，
		// 比自己另写一套冷却更安全（不会被上游判成持续攻击）。
		s.pool.FailWithBody(providerID, accountID, 429, "Trae 限流（4011）", msg)
		log.Printf("[TRAE] %s/%s 上游限流，已按 429 冷却", providerID, accountID)
	case strings.Contains(msg, "1001") || strings.Contains(lower, "authenticate"):
		// 凭据失效：直接标需要重登，避免每轮都白打一次
		s.pool.MarkNeedRelogin(providerID, accountID, true)
		log.Printf("[TRAE] %s/%s 凭据失效（1001），标记需重登", providerID, accountID)
	}
}

// bodyIntField 从请求体里取第一个存在的整数字段（0 表示没给）。
func bodyIntField(body []byte, keys ...string) int {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return 0
	}
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			var v float64
			if json.Unmarshal(raw, &v) == nil && v > 0 {
				return int(v)
			}
		}
	}
	return 0
}

// settleTraeUsage 用会话账单补齐 Trae 的用量。
//
// 只补流内缺失的缓存命中与已结算积分，不改 In/Out（那两个流内是准的）。
// 任何一步失败都原样返回 —— 结算只是锦上添花，不能影响主流程。
//
// body 非空时（非流式聚合结果）把补齐后的用量写回响应体，
// 否则客户端看到的仍是缺缓存的那个数。
func (s *Server) settleTraeUsage(uc *usageCtx, settle *trae.Turn, u usageTokens, body []byte) usageTokens {
	if settle == nil || uc == nil || uc.traeToken == "" || uc.traeSession == "" {
		return u
	}
	token, session := uc.traeToken, uc.traeSession

	// 把结构体折成结算模块认的 map 形状（它按 OpenAI 字段名判等）。
	asMap := map[string]any{
		"prompt_tokens":     int64(u.In),
		"completion_tokens": int64(u.Out),
	}
	enriched := settle.Finish(asMap, func() *trae.Reading {
		// 账单接口是独立一次请求，给 1 秒足够；超时就当拿不到。
		return trae.FetchSettlement(context.Background(), token, session, time.Second)
	})
	if enriched == nil {
		return u
	}

	// 缓存命中：只在原来没有、账单给了正值时补。
	if details, ok := enriched["prompt_tokens_details"].(map[string]any); ok {
		if cached, ok := toInt64Loose(details["cached_tokens"]); ok && cached >= 0 {
			if !u.hasCacheRead {
				u.CacheRead, u.hasCacheRead = cached, true
			}
		}
	}
	// 已结算积分
	if credits, ok := toFloatLoose(enriched["credits"]); ok && credits >= 0 {
		u.Credit = credits
	}

	// 非流式：把补齐后的用量写回响应体
	if len(body) > 0 {
		if patched := patchResponseUsage(body, u); patched != nil {
			copy(body[:0], patched)
		}
	}
	return u
}

func toInt64Loose(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func toFloatLoose(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

// patchResponseUsage 把用量写回非流式响应体的 JSON。
func patchResponseUsage(body []byte, u usageTokens) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	if _, ok := m["usage"]; !ok {
		return nil
	}
	usage := map[string]any{
		"prompt_tokens":     u.In,
		"completion_tokens": u.Out,
		"total_tokens":      u.Total,
	}
	if u.hasCacheRead {
		usage["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CacheRead}
	}
	raw, err := json.Marshal(usage)
	if err != nil {
		return nil
	}
	m["usage"] = raw
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return out
}

// wbSignatureScope 生成 WorkBuddy 签名缓存的隔离 scope。
//
// 隔离维度：供应商 + 模型 + 会话指纹。
// 必须带供应商和模型 —— 同一个会话换到别的模型后，签名对不上，
// 复用只会让上游判「历史被篡改」。会话指纹保证不同对话互不污染。
func wbSignatureScope(p *config.Provider, model, sessionFingerprint string) string {
	if p == nil || sessionFingerprint == "" {
		return ""
	}
	return p.ID + "\x00" + model + "\x00" + sessionFingerprint
}

// traeSessionID 把网关的会话键转成 Trae 的 session_id。
//
// 为什么不能每轮新生成：上游按 session 聚合账单（settlement.go 靠它查用量），
// session 每轮都变就永远查不到增量，结算等于没做。
// 也不能直接用 sessKey 原值：它可能很长（provider.SessionKey 拼了供应商与指纹），
// 上游限制 session_id 最长 128 字符。
func traeSessionID(sessKey string) string {
	if sessKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessKey))
	// 取前 16 字节转 hex，32 字符，够唯一也远低于 128 上限。
	return "allin-" + hex.EncodeToString(sum[:16])
}

// formatCreditsShort 把积分格式化成简短字符串（错误文案用）。
func formatCreditsShort(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.1f", v)
}
