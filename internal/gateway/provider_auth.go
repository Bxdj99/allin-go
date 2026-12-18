package gateway

// 第二批供应商登录入口，统一成「两段式」：
//
//	POST /api/auth/<vendor>/start         → {ok, flowId, url?, userCode?, verificationUri?, intervalMs?, deadline?, needsCode?, needsCookie?, hint?}
//	GET  /api/auth/<vendor>/poll?flowId=  → {ok, status: pending|done|failed|need_code|need_cookie, account?, error?, hint?}
//
// vendor 取值：antigravity catpaw cline codex minimax qoder raccoon wenxin
//
// 三家已有实现（workbuddy / trae / github-copilot）走的是各自的精确路径，
// ServeMux 会优先匹配它们，本文件只兜住 /api/auth/ 下的其余子路径。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"allin/internal/config"
	"allin/internal/provider"
	"allin/internal/provider/antigravity"
	"allin/internal/provider/catpaw"
	"allin/internal/provider/cline"
	"allin/internal/provider/codex"
	"allin/internal/provider/doubaowork"
	"allin/internal/provider/loomy"
	"allin/internal/provider/minimax"
	"allin/internal/provider/qoder"
	"allin/internal/provider/raccoon"
	"allin/internal/provider/wenxin"
	"allin/internal/provider/zcode"
)

// raccoonCallbackPort 是小浣熊回环回调的**首选**端口。
//
// 不是硬性要求：redirect 是随授权请求一起传上去的，服务端不校验端口，
// 所以占不到时换一个随机端口完全没问题。
// 优先用固定值是为了面板能提前把完整回调链接展示出来；
// 若该端口被官方客户端等程序占用，会自动退到随机端口。
const raccoonCallbackPort = 18765

// startCallbackWaiter 先试首选端口，占不到就换系统随机分配。
//
// 为什么要退化：固定端口容易被别的程序（尤其小浣熊官方客户端）占用，
// 占不到时旧代码会提示「端口没占住」并要求用户手动贴回调链接，
// 体验很差。随机端口能直接绕过这个冲突。
func startCallbackWaiter(preferred int, path string) (*codeWaiter, error) {
	if preferred > 0 {
		if cw, err := startCodeWaiter(preferred, path); err == nil {
			return cw, nil
		}
	}
	// 让内核分配空闲端口
	cw, err := startCodeWaiter(0, path)
	if err != nil {
		return nil, err
	}
	return cw, nil
}

// cbPortOf 取回调监听实际使用的端口。
func cbPortOf(cw *codeWaiter) int {
	if cw == nil || cw.ln == nil {
		return 0
	}
	if addr, ok := cw.ln.Addr().(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

// authVendor 描述一个 vendor 在配置里对应的供应商身份。
type authVendor struct {
	// ProviderID 是写进 config.providers[].id 的供应商 id（不一定等于 vendor 名）。
	ProviderID string
	// Name 是新建供应商时的显示名。
	Name string
	// Kind 是协议族（provider.KindXxx），缺了它聊天请求会走错分派。
	Kind string
	// BaseURL 留空则用 provider.DefaultBaseURL(Kind) 兜底。
	BaseURL string
	// Models 只是「新建供应商时」的兜底模型清单，已有供应商不会被覆盖。
	Models []string
}

// authVendors 是 vendor 名 → 供应商身份的对照表。
//
// 注意 minimax / qoder / wenxin 三家的 provider id 与 vendor 名不同
// （minimax-code / qoder_cn / wenxin_web），它们是包里定死的值，不能随手改。
var authVendors = map[string]authVendor{
	"doubao-work": {
		ProviderID: doubaowork.ProviderID,
		Name:       "豆包工作（浏览器登录后贴 Cookie）",
		Kind:       provider.KindDoubaoWork,
		BaseURL:    doubaowork.Base,
		Models:     []string{"doubao"},
	},
	"loomy": {
		ProviderID: loomy.ProviderID,
		Name:       "讯飞 Loomy（手机号+短信）",
		Kind:       loomy.ProviderID,
		BaseURL:    loomy.GatewayBase,
		Models:     []string{"loomy"},
	},
	"zcode": {
		ProviderID: zcode.ProviderID,
		Name:       "智谱 ZCode",
		Kind:       provider.KindZCode,
		BaseURL:    "https://api.z.ai/api/coding/paas/v4",
		Models:     []string{"glm-4.6", "glm-4.5", "glm-4.5-air"},
	},
	"antigravity": {
		ProviderID: antigravity.ProviderID,
		Name:       "Google Antigravity（登录态）",
		Kind:       provider.KindAntigravity,
		Models:     []string{"gemini-3-flash", "gemini-pro-agent", "claude-sonnet-4-6"},
	},
	"catpaw": {
		ProviderID: catpaw.ProviderID,
		Name:       "美团妙手 CatPaw（登录态）",
		Kind:       provider.KindCatPaw,
		Models:     catpawModelIDs(),
	},
	"cline": {
		ProviderID: cline.ProviderID,
		Name:       "Cline",
		Kind:       provider.KindCline,
		Models:     []string{"anthropic/claude-sonnet-4.5"},
	},
	"codex": {
		ProviderID: codex.ProviderID,
		Name:       "OpenAI Codex（登录态）",
		Kind:       provider.KindCodex,
		Models:     codex.DefaultModels,
	},
	"minimax": {
		ProviderID: minimax.ProviderID,
		Name:       "MiniMax Code（登录态）",
		Kind:       provider.KindMiniMax,
	},
	"qoder": {
		ProviderID: qoder.ProviderID,
		Name:       "Qoder 国内站（登录态）",
		Kind:       provider.KindQoder,
	},
	"raccoon": {
		ProviderID: raccoon.ProviderID,
		Name:       "商汤小浣熊（登录态）",
		Kind:       provider.KindRaccoon,
	},
	"wenxin": {
		ProviderID: wenxin.ProviderID,
		Name:       "百度文心一言网页版（登录态）",
		Kind:       provider.KindWenxin,
		Models:     append([]string(nil), wenxin.Models...),
	},
}

// catpawModelIDs 把包里的模型表转成 id 列表（妙手的 id 与展示名不同）。
func catpawModelIDs() []string {
	out := make([]string, 0, len(catpaw.Models))
	for _, m := range catpaw.Models {
		out = append(out, m.ID)
	}
	return out
}

// authVendorNames 给报错信息用。从 authVendors 动态生成，
// 之前写死 8 家，漏了 doubao-work / loomy / zcode，排查时误导（2026-12-06 修）。
func authVendorNames() []string {
	names := make([]string, 0, len(authVendors))
	for name := range authVendors {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// authFlow 是一条进行中的登录流。
//
// 各家中间状态类型都不一样，这里用「每个 vendor 一个字段」的写法存着，
// poll 时按 flow.vendor 分派 —— 比塞 any 少一次类型断言，也更好读。
type authFlow struct {
	id       string // 面板轮询用的 flowId，落盘后删流要用
	vendor   string
	provider string
	created  time.Time
	deadline time.Time
	interval time.Duration
	hint     string

	// replaceID 是「重新登录」时指定要覆盖的旧账号 ID。
	// 登录拿到的新账号 ID 可能和旧的拼法不同（比如按邮箱/UID 重新生成），
	// 只靠 ID/UID 匹配可能覆盖不到，导致账号池里留下一个死号。
	replaceID string

	// settled 是「回调钩子后台换票」与「面板 poll 换票」之间的协调点。
	// authorization code 只能用一次：回调钩子收到 code 就后台换票落盘，
	// 面板 poll 可能拿着同一个 code 再换一次 → invalid_grant → 账号其实
	// 已写入却报「登录失败」（2026-12-06 定位）。用 sync.Once 保证 code
	// 类的换票只跑一次，结果（成功/失败+账号）存这里供两条路共享。
	settled   sync.Once
	settleMu  sync.RWMutex
	settleRes *authDone
	settleErr error

	ag *antigravity.Flow
	cp *catpaw.Flow
	cl *cline.DeviceFlow
	cx *codex.AuthFlow
	mm *minimax.DeviceFlow
	qd *qoder.Flow
	wx *wenxin.Flow
	// zcf 是 ZCode 的登录流程（CLI OAuth 设备码）。
	zcf *zcode.Flow
	rc  *raccoonState
	// cb 是本地回环监听（Google / OpenAI / 小浣熊的回调都打到这里）。
	ca *codeWaiter
}

// raccoonState 是小浣熊授权时要回传比对的两项。
type raccoonState struct {
	state    string
	redirect string
}

var (
	authFlowsMu sync.Mutex
	authFlows   = map[string]*authFlow{}
)

// ---------- 本地回环回调监听 ----------

// codeWaiter 在 127.0.0.1 上等一次 OAuth 回调，把 code / state 记下来。
//
// 为什么要自己起监听：手机上的网关和浏览器是同一台机器，
// 授权页跳到 localhost 时正好能打到我们；做不到时面板还有「粘贴回调链接」兜底。
var listenCodeCallback = net.Listen

type codeWaiter struct {
	// onCode 是「回调收到 code 时」的钩子：由网关注入，
	// 负责立刻换票 + 写账号 —— 不再等面板下一次轮询。
	// 2026-12-02 教训：授权成功后用户停在回调页回不了面板，
	// 轮询已断，账号迟迟不落盘；等用户手动回来黄花菜都凉了。
	onCode func(code, state string)
	mu     sync.Mutex
	code   string
	state  string
	err    error
	done   bool
	ln     net.Listener
	ln6    net.Listener
	once   sync.Once
}

// startCodeWaiter 在指定端口上挂一个只认 path 的一次性回调接收器。
func startCodeWaiter(port int, path string) (*codeWaiter, error) {
	ln, err := listenCodeCallback("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, err
	}
	cw := &codeWaiter{ln: ln}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path != "" && r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if e := q.Get("error"); e != "" {
			cw.finish("", q.Get("state"), fmt.Errorf("授权页返回错误：%s", e))
			_, _ = io.WriteString(w, "<h3>授权被拒绝，可以关闭此页。</h3>")
			return
		}
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			_, _ = io.WriteString(w, "<h3>回调里没有 code，请回到面板重新发起。</h3>")
			return
		}
		cw.finish(code, q.Get("state"), nil)
		// 主动完成换票与落盘：不等面板轮询。
		if cw.onCode != nil {
			go cw.onCode(code, q.Get("state"))
		}
		// 不再自动 location.href 跳回面板 —— 那会把承载网关页的标签顶掉
		// （2026-12-06 用户实测）。改为：静止回调页 + postMessage 通知 opener
		// + 一个「切回面板」按钮由用户主动点。账号落盘靠后台钩子，面板感知
		// 靠已有轮询/浮条，两条都不依赖这个页面导航。
		_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>授权完成</title></head>
<body style="font-family:system-ui;background:#0d1117;color:#e6edf3;display:flex;align-items:center;justify-content:center;height:100vh;margin:0">
<div style="text-align:center;max-width:320px">
<div style="font-size:34px;margin-bottom:10px">✅</div>
<h3 style="margin:0 0 8px;font-size:16px">授权完成，账号已写入</h3>
<p style="color:#8b949e;font-size:12px;line-height:1.6;margin:0 0 18px">
本页不会自动跳转，以免挤掉你的网关面板。<br>账号由后台自动写入，切回面板即可看到。
</p>
<button onclick="goBack()" style="background:#238636;color:#fff;border:0;border-radius:8px;padding:10px 18px;font-size:14px;cursor:pointer">切回网关面板</button>
</div>
<script>
function goBack(){
  // 只通知 opener 刷新，不操作它的 location —— 让网关页留在原地。
  try{ if(window.opener){ window.opener.postMessage({type:'allin-auth-done'}, '*'); } }catch(e){}
  // 关掉当前回调标签回到面板；<a target=_blank> 开的标签浏览器可能不让 close，
  // 那就让当前标签自己变成面板页（用户主动点的，不算"被挤掉"）。
  try{ window.close(); }catch(e){}
  location.href='http://127.0.0.1:6868/';
}
// 打开本页的网关面板：立即通知刷新。消息里只有 type，无敏感数据。
try{ if(window.opener){ window.opener.postMessage({type:'allin-auth-done'}, '*'); } }catch(e){}
</script>
</body></html>`)
	})}
	go func() { _ = srv.Serve(ln) }()

	// 再挂一个 IPv6 回环监听，共用同一个 handler。
	// 浏览器访问 http://localhost:1456 时，部分 Android 会先解析到 ::1，
	// 只绑 127.0.0.1 就收不到回调 —— 表现为「授权完停在回调页、
	// 面板报授权码已失效、钩子从未触发」（2026-12-02 实测）。
	ln6, err := listenCodeCallback("tcp", fmt.Sprintf("[::1]:%d", port))
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("IPv6 回环回调监听失败（端口 %d）：%w", port, err)
	}
	cw.ln6 = ln6
	go func() { _ = srv.Serve(ln6) }()

	return cw, nil
}

// finish 记录一次结果（只认第一次），并立刻关掉监听。
func (c *codeWaiter) finish(code, state string, err error) {
	c.mu.Lock()
	if !c.done {
		c.code, c.state, c.err, c.done = code, state, err, true
	}
	c.mu.Unlock()
	c.close()
}

func (c *codeWaiter) close() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		if c.ln != nil {
			_ = c.ln.Close()
		}
		if c.ln6 != nil {
			_ = c.ln6.Close()
		}
	})
}

// result 取一次结果；done=false 表示还没收到回调。
func (c *codeWaiter) result() (code, state string, err error, done bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.code, c.state, c.err, c.done
}

func (f *authFlow) closeWaiter() {
	if f != nil && f.ca != nil {
		f.ca.close()
	}
}

// ---------- 路由 ----------

// handleProviderAuth 是 /api/auth/<vendor>/<start|poll> 的统一入口。
func (s *Server) handleProviderAuth(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/auth/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":        false,
			"error":     "路径应为 /api/auth/<vendor>/start 或 /api/auth/<vendor>/poll",
			"supported": authVendorNames(),
		})
		return
	}
	switch vendor, action := parts[0], parts[1]; action {
	case "start":
		s.handleAuthStart(w, r, vendor)
	case "poll":
		s.handleAuthPoll(w, r, vendor)
	case "token":
		s.handleAuthToken(w, r, vendor)
	case "sendcode":
		s.handleAuthSendCode(w, r, vendor)
	case "code":
		s.handleAuthSMSLogin(w, r, vendor)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "不支持的动作: " + action})
	}
}

// handleAuthStart 起一条登录流。
func (s *Server) handleAuthStart(w http.ResponseWriter, r *http.Request, vendor string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	if _, ok := authVendors[vendor]; !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok": false, "error": "不支持的供应商: " + vendor, "supported": authVendorNames(),
		})
		return
	}
	pruneAuthFlows()
	// 同一家重新发起视为「旧的作废」：先放掉它占着的本地回调端口，
	// 否则第二次 start 会 bind: address already in use。
	dropAuthFlowsOf(vendor)

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// 重新登录：请求可带 replaceAccountId，指定要覆盖的旧账号。
	var startIn struct {
		ReplaceAccountID string `json:"replaceAccountId"`
	}
	_ = decodeJSON(r, &startIn)

	flow, payload, err := startAuthFlow(ctx, vendor)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	flowID := newAuthFlowID()
	authFlowsMu.Lock()
	flow.id = flowID
	authFlows[flowID] = flow
	authFlowsMu.Unlock()

	// replaceID 必须在 armAuthWaiter 之前赋值：回调钩子是独立 goroutine，
	// 一旦 code 到达就会读 replaceID 去落盘。赋值放在后面会构成 data race，
	// 且回调早到时会读到空值 → 重登不摘旧号，账号池留 401 死号（2026-12-06 定位）。
	flow.replaceID = strings.TrimSpace(startIn.ReplaceAccountID)

	// 回调一收到 code 就后台换票+落盘，不等面板轮询：
	// 用户可能被困在回调页或面板已断开，轮询来不了，账号就一直不进池。
	s.armAuthWaiter(flow)

	payload["ok"] = true
	payload["flowId"] = flowID
	payload["vendor"] = vendor
	payload["provider"] = flow.provider
	payload["deadline"] = flow.deadline.Unix()
	if flow.interval > 0 {
		payload["intervalMs"] = flow.interval.Milliseconds()
	}
	// 各分支已经把自己的说明拼进 payload.hint 了，这里只在缺失时补 flow.hint，
	// 不要再合并一次（否则「端口没占住」这类提示会出现两遍）。
	if authString(payload["hint"]) == "" && flow.hint != "" {
		payload["hint"] = flow.hint
	}
	writeJSON(w, http.StatusOK, payload)
}

// handleAuthPoll 查一次登录状态；拿到账号就写进配置。
func (s *Server) handleAuthPoll(w http.ResponseWriter, r *http.Request, vendor string) {
	q := r.URL.Query()
	flowID := strings.TrimSpace(q.Get("flowId"))
	code := strings.TrimSpace(q.Get("code"))
	cookie := strings.TrimSpace(q.Get("cookie"))
	// 兼容 POST body（与 github-copilot 那条保持一致的使用习惯）
	if flowID == "" || (code == "" && cookie == "") {
		var body struct {
			FlowID string `json:"flowId"`
			Code   string `json:"code"`
			Cookie string `json:"cookie"`
		}
		if r.Body != nil && decodeJSON(r, &body) == nil {
			if flowID == "" {
				flowID = strings.TrimSpace(body.FlowID)
			}
			if code == "" {
				code = strings.TrimSpace(body.Code)
			}
			if cookie == "" {
				cookie = strings.TrimSpace(body.Cookie)
			}
		}
	}
	if flowID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 flowId"})
		return
	}

	authFlowsMu.Lock()
	flow := authFlows[flowID]
	authFlowsMu.Unlock()
	if flow == nil || flow.vendor != vendor {
		// 用 200 + status=failed 而不是 404：面板统一按 status 处理，
		// 404 会走「网络异常，稍后重试」分支，导致对着一个已失效的流无限重试。
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "status": "failed", "provider": authVendors[vendor].ProviderID,
			"error": "登录流不存在或已过期（服务重启后需要重新发起）",
		})
		return
	}
	if !flow.deadline.IsZero() && time.Now().After(flow.deadline.Add(30*time.Second)) {
		authFlowsMu.Lock()
		delete(authFlows, flowID)
		authFlowsMu.Unlock()
		flow.closeWaiter()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "status": "failed", "provider": flow.provider,
			"error": "登录流已超时，请重新发起",
		})
		return
	}

	// 换票不能绑在 r.Context() 上：客户端（面板轮询）随时可能断开重连，
	// 那一刻 ctx 就被取消，正在进行的 Google/OpenAI 换票会被拦腰砍断，
	// 表面报「context deadline exceeded」，实际网络是通的（2026-12-02 实测）。
	// 用独立后台 ctx，客户端断开也让换票跑完，结果写入 flow 后续 poll 能取到。
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	status, done, msg := pollAuthFlow(ctx, flow, code, cookie)
	if status == "done" && done != nil {
		authFlowsMu.Lock()
		delete(authFlows, flowID)
		authFlowsMu.Unlock()
		flow.closeWaiter()

		if err := s.saveAuthAccountReplacing(vendor, done.acc, done.models, flow.replaceID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"ok": false, "status": "failed", "provider": flow.provider,
				"error": "登录成功但保存配置失败: " + err.Error(),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"status":   "done",
			"account":  done.name,
			"provider": flow.provider,
			"hint":     "已写入配置，模型名可用 " + flow.provider + "/<模型>",
		})
		return
	}
	// failed 也是终态：不删 flow 的话面板会继续 poll，code 已被用过，
	// 每条路都重复失败，用户看到「登录失败」死循环（2026-12-06 定位）。
	if status == "failed" {
		authFlowsMu.Lock()
		delete(authFlows, flowID)
		authFlowsMu.Unlock()
		flow.closeWaiter()
	}

	out := map[string]any{"ok": status != "failed", "status": status, "provider": flow.provider}
	switch status {
	case "failed":
		out["error"] = msg
	case "need_code":
		out["needsCode"] = true
		out["hint"] = msg
	case "need_cookie":
		out["needsCookie"] = true
		out["hint"] = msg
	default:
		if msg != "" {
			out["hint"] = msg
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// armAuthWaiter 给 authFlow 的回调接收器装上「收到 code 立刻换票写盘」的钩子。
//
// 没有它时，授权成功后 code 躺在 codeWaiter 里等面板轮询来取；
// 用户被困在回调页/面板轮询已断时，账号迟迟不落盘。
// 装上后回调一到，后台 goroutine 立刻跑完整 pollAuthFlow（换票+保存），
// 用户回到面板时账号已经在池里了。
func (s *Server) armAuthWaiter(flow *authFlow) {
	if flow == nil || flow.ca == nil {
		return
	}
	log.Printf("[AUTH] %s 回调钩子已装载（收到 code 将直接换票落盘）", flow.vendor)
	flow.ca.onCode = func(code, state string) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			// 必须走 pasted 分支：finish() 已经把 waiter 里的 code 取走了，
			// 再从 f.ca.result() 拿只会拿到空 —— 那样 pollAuthFlow 永远返回
			// pending，钩子静默退出，账号就是不进池（2026-12-02 实测踩坑）。
			// 拼成完整回调链接传进去，splitCallbackCode 会解析出 code+state。
			pasted := code
			if state != "" {
				pasted = "http://localhost/?code=" + url.QueryEscape(code) +
					"&state=" + url.QueryEscape(state)
			}
			status, done, msg := pollAuthFlow(ctx, flow, pasted, "")
			if status != "done" || done == nil {
				log.Printf("[AUTH] 回调主动换票未完成（%s）status=%s msg=%s", flow.vendor, status, msg)
				return
			}
			// 不在这里删 flow：面板 poll 可能正拿着同一个 flowId 等待，
			// 直接删会让它拿到「登录流不存在」而报失败（2026-12-06 定位）。
			// 回调钩子只负责落盘；删流交给面板 poll 读到 settleRes 后统一做。
			if err := s.saveAuthAccountReplacing(flow.vendor, done.acc, done.models, flow.replaceID); err != nil {
				log.Printf("[AUTH] 回调主动落盘失败（%s）: %v", flow.vendor, err)
				return
			}
			log.Printf("[AUTH] %s 登录成功（回调直落盘）: %s", flow.vendor, done.name)
		}()
	}
}

// ---------- 起流程 ----------

// startAuthFlow 按 vendor 起一条登录流，并给出面板首屏要展示的内容。
func startAuthFlow(ctx context.Context, vendor string) (*authFlow, map[string]any, error) {
	now := time.Now()
	out := map[string]any{}
	switch vendor {
	case "antigravity":
		f, err := antigravity.StartLogin()
		if err != nil {
			return nil, nil, err
		}
		af := &authFlow{
			vendor: vendor, provider: antigravity.ProviderID,
			created: now, deadline: now.Add(10 * time.Minute), ag: f,
		}
		// Google 只接受 localhost:1456/oauth-callback；能占住端口就自动收码，
		// 占不住（上一轮没退干净等）就退回「把回调链接贴回来」。
		if cw, lerr := startCodeWaiter(antigravity.CallbackPort, antigravity.CallbackPath); lerr == nil {
			af.ca = cw
		} else {
			af.hint = fmt.Sprintf("本机回调端口 %d 没占住（%v），授权后请把浏览器地址栏的完整链接贴回来",
				antigravity.CallbackPort, lerr)
		}
		out["url"] = f.AuthURL
		out["needsCode"] = true
		out["hint"] = hintOf(af.hint, "用浏览器打开 url 完成 Google 授权；本机收到回调会自动换票写入账号。")
		return af, out, nil

	case "catpaw":
		f, err := catpaw.StartLogin(ctx)
		if err != nil {
			return nil, nil, err
		}
		af := &authFlow{
			vendor: vendor, provider: catpaw.ProviderID,
			created: now, deadline: f.Deadline, cp: f, interval: 3 * time.Second,
		}
		out["url"] = f.EntryURL
		out["hint"] = "用浏览器打开 url 登录妙手（CatPaw）；服务端会轮询 sid，登录完成自动写入账号。"
		return af, out, nil

	case "cline":
		f, err := cline.StartDeviceFlow(ctx)
		if err != nil {
			return nil, nil, err
		}
		af := &authFlow{
			vendor: vendor, provider: cline.ProviderID,
			created: now, deadline: f.Deadline, cl: f, interval: f.Interval,
		}
		out["userCode"] = f.UserCode
		out["verificationUri"] = f.VerificationURI
		out["verificationUriComplete"] = f.VerificationURIComplete
		out["hint"] = "打开 verificationUri 输入 userCode，完成 Cline（WorkOS）设备码授权。"
		return af, out, nil

	case "codex":
		f, err := codex.StartAuth()
		if err != nil {
			return nil, nil, err
		}
		af := &authFlow{
			vendor: vendor, provider: codex.ProviderID,
			created: now, deadline: now.Add(10 * time.Minute), cx: f,
		}
		// Codex 的回调固定打到 localhost:1455/auth/callback（OpenAI 侧注册的就是它），
		// 端口占不住时只能靠用户粘贴链接。
		if cw, lerr := startCodeWaiter(codex.CallbackPort, "/auth/callback"); lerr == nil {
			af.ca = cw
		} else {
			af.hint = fmt.Sprintf("本机回调端口 %d 没占住（%v），授权后请把浏览器地址栏的完整链接贴回来",
				codex.CallbackPort, lerr)
		}
		out["url"] = f.AuthURL
		out["needsCode"] = true
		out["hint"] = hintOf(af.hint, "用浏览器打开 url 登录 ChatGPT；本机收到回调会自动换票写入账号。")
		return af, out, nil

	case "minimax":
		f, err := minimax.StartDeviceFlow(ctx)
		if err != nil {
			return nil, nil, err
		}
		af := &authFlow{
			vendor: vendor, provider: minimax.ProviderID,
			created: now, deadline: f.Deadline, mm: f, interval: f.Interval,
		}
		out["userCode"] = f.UserCode
		out["verificationUri"] = f.VerificationURI
		out["verificationUriComplete"] = f.VerificationURIComplete
		out["hint"] = "打开 verificationUri 输入 userCode，完成 MiniMax 设备码授权。"
		return af, out, nil

	case "qoder":
		f, err := qoder.StartDeviceFlow()
		if err != nil {
			return nil, nil, err
		}
		af := &authFlow{
			vendor: vendor, provider: qoder.ProviderID,
			created: now, deadline: f.Deadline, qd: f, interval: f.Interval,
		}
		out["url"] = f.AuthorizeURL
		out["hint"] = "打开授权页选择要授权的账号，完成 Qoder 设备码授权（无需粘贴）。"
		return af, out, nil

	case "loomy":
		// Loomy 没有浏览器 OAuth，只能手机号+短信。
		// start 直接告诉调用方该走哪个接口，不去打上游。
		af := &authFlow{
			vendor: vendor, provider: loomy.ProviderID,
			created: now, deadline: now.Add(smsFlowTTL),
		}
		out["needsPhone"] = true
		out["hint"] = "Loomy 用手机号登录：先 POST /api/auth/loomy/sendcode {\"phone\":\"1xxxxxxxxxx\"} 收码，" +
			"再 POST /api/auth/loomy/code {\"phone\",\"code\",\"msgid\"} 换 session。"
		return af, out, nil

	case "zcode":
		f, err := zcode.Start(ctx, "zai")
		if err != nil {
			return nil, nil, err
		}
		af := &authFlow{
			vendor: vendor, provider: zcode.ProviderID,
			created: now, deadline: f.Deadline,
			zcf: f,
		}
		out["url"] = f.AuthorizeURL
		out["flowId"] = f.FlowID
		out["intervalSec"] = int(f.Interval.Seconds())
		// ZCode 的回调是自定义协议 zcode://oauth/callback，
		// 只有桌面客户端能接。手机上授权完会停在
		// 「无法打开 ZCode，登录回调地址无效」那一页，flow 永远 pending
		// （2026-12-03 实测：设备上没有任何 App 注册该协议）。
		// 明确告诉用户改走「电脑登录 + 粘 Token」，别让人反复白试。
		out["hint"] = "⚠️ ZCode 的回调是 zcode:// 自定义协议，手机上没有 App 能接，" +
			"授权完会卡在「登录回调地址无效」那一页，本流程在手机上无法完成。" +
			"请改在电脑上装 ZCode 客户端登录，再把 API Key 用下面的「粘贴 Token」建账号。"
		out["needsCode"] = false
		out["mobileBlocked"] = true
		return af, out, nil

	case "raccoon":
		state := newAuthFlowID()

		// 先起监听拿到真实端口，再拼 redirect ——
		// 端口可能不是首选值（被占用时退到随机），必须先绑定后取值。
		cw, lerr := startCallbackWaiter(raccoonCallbackPort, raccoon.CallbackPath)
		port := raccoonCallbackPort
		if lerr == nil {
			if actual := cbPortOf(cw); actual > 0 {
				port = actual
			}
		}
		redirect := fmt.Sprintf("http://127.0.0.1:%d%s", port, raccoon.CallbackPath)

		af := &authFlow{
			vendor: vendor, provider: raccoon.ProviderID,
			created: now, deadline: now.Add(10 * time.Minute),
			rc: &raccoonState{state: state, redirect: redirect},
		}
		if lerr == nil {
			af.ca = cw
		} else {
			af.hint = fmt.Sprintf("本机回调端口没占住（%v），授权后请把浏览器地址栏的完整链接贴回来", lerr)
		}
		out["url"] = raccoon.AuthorizeURLFor(state, redirect)
		out["needsCode"] = true
		out["hint"] = hintOf(af.hint, "用浏览器打开 url 授权小浣熊；本机收到回调会自动换票写入账号。")
		return af, out, nil

	case "doubao-work":
		// 豆包没有 OAuth/扫码，但同样不该让用户自己去找入口：
		// 返回登录页 URL，点按钮直接跳过去，登录完把 Cookie 贴回来。
		// 与文心同一套 needsCookie 流程，前端无需特殊处理。
		af := &authFlow{
			vendor: vendor, provider: doubaowork.ProviderID,
			created: now, deadline: now.Add(10 * time.Minute),
		}
		out["url"] = doubaowork.LoginURL
		out["needsCookie"] = true
		out["hint"] = "点上面的按钮打开豆包（会自动跳登录页）。登录后按 F12 → Console → 执行 " +
			"document.cookie，把整段复制回来贴进下面的框提交。必须包含 sessionid 或 sessionid_ss。"
		return af, out, nil
	case "wenxin":
		f, err := wenxin.StartLogin()
		if err != nil {
			return nil, nil, err
		}
		af := &authFlow{
			vendor: vendor, provider: wenxin.ProviderID,
			created: now, deadline: now.Add(10 * time.Minute), wx: f,
		}
		out["url"] = f.URL
		out["needsCookie"] = true
		out["hint"] = "文心没有服务端轮询通道（包里 PollLogin 恒返回未实现）：在这个浏览器登录百度后，" +
			"把 chat.baidu.com 的整条 Cookie 贴到下面的框里提交。"
		return af, out, nil
	}
	return nil, nil, fmt.Errorf("不支持的供应商: %s", vendor)
}

// ---------- 轮询 ----------

// authDone 是「已经拿到账号」的统一结果。
type authDone struct {
	acc    *config.Account
	name   string
	models []string
}

// exchangeOnce 保证一次性 authorization code 只被换票一次。
// 回调钩子（后台 goroutine）和面板 poll 可能拿同一个 code 从两条路进来，
// 谁先到谁换票，结果缓存给另一条路 —— 否则第二次必然 invalid_grant，
// 表现为「账号其实写进去了，面板却报登录失败」（2026-12-06 定位）。
func (f *authFlow) exchangeOnce(ctx context.Context, exchange func() (*authDone, error)) (*authDone, error) {
	f.settled.Do(func() {
		d, err := exchange()
		f.settleMu.Lock()
		f.settleRes, f.settleErr = d, err
		f.settleMu.Unlock()
	})
	f.settleMu.RLock()
	defer f.settleMu.RUnlock()
	return f.settleRes, f.settleErr
}

// pollAuthFlow 查一次状态。
//
// 返回值 status 取 pending / failed / need_code / need_cookie / done；
// 非 done 时 msg 是给面板看的说明（failed 里它就是错误原因）。
func pollAuthFlow(ctx context.Context, f *authFlow, code, cookie string) (status string, done *authDone, msg string) {
	switch f.vendor {
	case "antigravity":
		af := f.ag
		got, st0, cerr, ok := takeCallback(f, code)
		if !ok {
			return "pending", nil, hintOf(f.hint, "等待 Google 授权回调…")
		}
		if cerr != nil {
			return "failed", nil, cerr.Error()
		}
		// 包自带的 SubmitCallback 同时认「完整回调链接」和「裸 code」
		c, st, err := antigravity.SubmitCallback(got)
		if err != nil {
			return "failed", nil, err.Error()
		}
		if st == "" {
			st = st0
		}
		if st != "" && st != af.State {
			return "failed", nil, "回调里的 state 与本次登录不一致，请重新发起"
		}
		acc, err := f.exchangeOnce(ctx, func() (*authDone, error) {
			a := &antigravity.Account{}
			if e := antigravity.ExchangeCode(ctx, a, c, af.Verifier, af.Redirect); e != nil {
				return nil, e
			}
			return antigravityDone(ctx, a), nil
		})
		if err != nil {
			return "failed", nil, err.Error()
		}
		return "done", acc, ""

	case "catpaw":
		acc, err := catpaw.PollLogin(ctx, f.cp)
		if err != nil {
			return "failed", nil, err.Error()
		}
		if acc == nil {
			return "pending", nil, "等待你在浏览器完成妙手登录…"
		}
		return "done", catpawDone(acc), ""

	case "cline":
		acc, err := cline.PollDeviceFlow(ctx, f.cl)
		switch {
		case err == nil:
			return "done", clineDone(acc), ""
		case errors.Is(err, cline.ErrPending):
			return "pending", nil, "等待你在授权页确认…"
		case errors.Is(err, cline.ErrSlowDown):
			return "pending", nil, "上游要求放慢轮询，稍后再查…"
		default:
			return "failed", nil, err.Error()
		}

	case "codex":
		c, st, err, ok := takeCallback(f, code)
		if !ok {
			return "pending", nil, hintOf(f.hint, "等待 ChatGPT 授权回调…")
		}
		if err != nil {
			return "failed", nil, err.Error()
		}
		if st != "" && st != f.cx.State {
			return "failed", nil, "回调里的 state 与本次登录不一致，请重新发起"
		}
		acc, err := f.exchangeOnce(ctx, func() (*authDone, error) {
			a, e := codex.ExchangeCode(ctx, c, f.cx.Verifier)
			if e != nil {
				return nil, e
			}
			return codexDone(a), nil
		})
		if err != nil {
			return "failed", nil, err.Error()
		}
		return "done", acc, ""

	case "minimax":
		acc, err := minimax.PollDeviceFlow(ctx, f.mm)
		switch {
		case err == nil:
			return "done", minimaxDone(acc), ""
		case errors.Is(err, minimax.ErrPending):
			return "pending", nil, "等待你在授权页确认…"
		case errors.Is(err, minimax.ErrSlowDown):
			return "pending", nil, "上游要求放慢轮询，稍后再查…"
		default:
			return "failed", nil, err.Error()
		}

	case "qoder":
		res, err := qoder.PollDeviceFlow(ctx, f.qd)
		if err != nil {
			return "failed", nil, err.Error()
		}
		if res == nil {
			return "pending", nil, "等待你在 Qoder 授权页选择账号…"
		}
		if res.Status == "ready" && res.Account != nil {
			return "done", qoderDone(ctx, res.Account), ""
		}
		m := "等待你在 Qoder 授权页选择账号…"
		if res.Error != "" {
			m = "等待中（" + res.Error + "）"
		}
		return "pending", nil, m

	case "zcode":
		if f.zcf == nil {
			return "failed", nil, "登录流程已失效，请重新发起"
		}
		pr, err := zcode.Poll(ctx, f.zcf.FlowID)
		if err != nil {
			return "failed", nil, err.Error()
		}
		switch pr.Status {
		case "pending":
			return "pending", nil, hintOf(f.hint, "等待你在浏览器完成 ZCode 登录…")
		case "failed":
			return "failed", nil, pr.Error
		}
		if pr.SignIn == nil {
			return "failed", nil, "ZCode 登录没有返回账号"
		}
		return "done", zcodeDone(ctx, pr.SignIn, pr.Account), ""

	case "raccoon":
		c, st, err, ok := takeCallback(f, code)
		if !ok {
			return "pending", nil, hintOf(f.hint, "等待你在浏览器授权小浣熊…")
		}
		if err != nil {
			return "failed", nil, err.Error()
		}
		if st != "" && st != f.rc.state {
			return "failed", nil, "回调里的 state 与本次登录不一致，请重新发起"
		}
		acc, err := f.exchangeOnce(ctx, func() (*authDone, error) {
			a, e := raccoon.ExchangeCode(ctx, c)
			if e != nil {
				return nil, e
			}
			return raccoonDone(ctx, a), nil
		})
		if err != nil {
			return "failed", nil, err.Error()
		}
		return "done", acc, ""

	case "doubao-work":
		if cookie == "" {
			return "need_cookie", nil, "点「前往授权」打开豆包登录，登录后 F12 → Console → document.cookie，" +
				"把整段复制回来提交（必须含 sessionid 或 sessionid_ss）。"
		}
		// 真校验一遍再落盘 —— 贴错的 Cookie 不该存进配置
		info, err := doubaowork.LoginWithCookie(ctx, cookie, "")
		if err != nil {
			return "failed", nil, err.Error()
		}
		return "done", doubaoWorkDone(info), ""

	case "wenxin":
		if cookie == "" {
			return "need_cookie", nil, "文心没有服务端轮询：登录百度后把 chat.baidu.com 的整条 Cookie 贴进来提交。"
		}
		acc := wenxin.FromCookie(cookie)
		if strings.TrimSpace(acc.Cookie) == "" {
			return "failed", nil, "Cookie 为空"
		}
		return "done", wenxinDone(acc), ""
	}
	return "failed", nil, "不支持的供应商: " + f.vendor
}

// takeCallback 把「本地回环收到的」和「用户粘贴的」统一成一份回调结果。
//
// pasted 非空时以粘贴内容为准（用户手动兜底优先，避免本地监听没收到时卡死）；
// 否则读本地监听；两者都没有时 done=false，调用方按 pending 处理。
func takeCallback(f *authFlow, pasted string) (code, state string, err error, done bool) {
	if s := strings.TrimSpace(pasted); s != "" {
		c, st, perr := splitCallbackCode(s)
		return c, st, perr, true
	}
	if f == nil || f.ca == nil {
		return "", "", nil, false
	}
	return f.ca.result()
}

// splitCallbackCode 把「完整回调链接」或「裸 code / code=xxx&state=yyy」统一成 code + state。
func splitCallbackCode(input string) (code, state string, err error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", "", errors.New("回调链接/授权码为空")
	}
	if strings.HasPrefix(strings.ToLower(s), "http") {
		// 有的浏览器把 query 放在 # 之后，两种都认
		if i := strings.Index(s, "#"); i >= 0 && strings.Contains(s[i:], "code=") {
			s = s[:i] + "?" + s[i+1:]
		}
		u, perr := url.Parse(s)
		if perr != nil {
			return "", "", fmt.Errorf("回调链接解析失败: %w", perr)
		}
		q := u.Query()
		if e := q.Get("error"); e != "" {
			return "", "", fmt.Errorf("授权页返回错误：%s", e)
		}
		c := q.Get("code")
		if c == "" {
			return "", "", errors.New("回调链接里没有 code")
		}
		return c, q.Get("state"), nil
	}
	if strings.Contains(s, "=") {
		if v, perr := url.ParseQuery(strings.TrimPrefix(s, "?")); perr == nil {
			if c := v.Get("code"); c != "" {
				return c, v.Get("state"), nil
			}
		}
	}
	return s, "", nil
}

// ---------- 账号字段映射 ----------

// antigravityDone 把 Google 账号映射成配置账号。
//
// 关键映射（与 provider.BuildRequest / gateway.runAntigravity 对齐）：
// access→Access、refresh→Refresh、project→Domain（聊天时当 Cloud 项目 id 用）。
func antigravityDone(ctx context.Context, a *antigravity.Account) *authDone {
	enabled := true
	name := authFirst(a.Email, a.Name, "antigravity")
	acc := &config.Account{
		ID:      "antigravity-" + name,
		Name:    name,
		Type:    "google",
		Enabled: &enabled,
		Access:  a.Access,
		Refresh: a.Refresh,
		UID:     authFirst(a.Email, a.Name),
		Email:   a.Email,
		Domain:  a.Project,
		Expires: a.Expires,
	}
	label := name
	if a.Project != "" {
		label = name + " / 项目 " + a.Project
	}
	if a.Plan != "" {
		label += " / " + a.Plan
	}
	var models []string
	// 项目 id 拿到时才值得拉一次目录（失败就忽略，用兜底清单）
	if a.Project != "" {
		dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if list, err := antigravity.FetchModels(dctx, a, a.Access, a.Project); err == nil {
			for _, m := range list {
				if strings.TrimSpace(m.ID) != "" {
					models = append(models, m.ID)
				}
			}
		}
	}
	return &authDone{acc: acc, name: label, models: models}
}

// catpawDone 妙手：token 就是 Cookie 里的 X-Passport-Token。
func catpawDone(a *catpaw.Account) *authDone {
	enabled := true
	name := authFirst(a.Name, a.UID, "妙手账号")
	acc := &config.Account{
		ID:      "catpaw-" + authFirst(a.UID, name),
		Name:    name,
		Type:    "token",
		Enabled: &enabled,
		Access:  a.Token,
		UID:     a.UID,
	}
	return &authDone{acc: acc, name: name}
}

// clineDone Cline（WorkOS 设备流）：access 必须带 workos: 前缀，交给包里处理。
func clineDone(a *cline.Account) *authDone {
	enabled := true
	name := authFirst(a.Name, a.Email, a.UID, "Cline 账号")
	acc := &config.Account{
		ID:      "cline-" + authFirst(a.UID, a.Email, name),
		Name:    name,
		Type:    authFirst(a.Kind, "oauth"),
		Enabled: &enabled,
		Access:  a.Access,
		Refresh: a.Refresh,
		UID:     a.UID,
		Email:   a.Email,
		Expires: a.Expires,
	}
	return &authDone{acc: acc, name: name}
}

// codexDone Codex：config.UID 存 chatgpt_account_id（聊天时进 chatgpt-account-id 头）。
func codexDone(a *codex.Account) *authDone {
	enabled := true
	name := authFirst(a.Email, a.Name, a.AccountID, "Codex 账号")
	acc := &config.Account{
		ID:      "codex-" + name,
		Name:    name,
		Type:    authFirst(a.Type, "oauth"),
		Enabled: &enabled,
		Access:  a.AccessToken(),
		Refresh: a.Refresh,
		UID:     a.AccountID,
		Email:   a.Email,
		Expires: a.Expires,
	}
	return &authDone{acc: acc, name: name}
}

// minimaxDone MiniMax Code：UserID 是签名接口要的 realUserID。
func minimaxDone(a *minimax.Account) *authDone {
	enabled := true
	name := authFirst(a.Name, a.Email, a.UserID, "MiniMax 账号")
	acc := &config.Account{
		ID:      "minimax-" + authFirst(a.UserID, name),
		Name:    name,
		Type:    "oauth",
		Enabled: &enabled,
		Access:  a.Access,
		Refresh: a.Refresh,
		UID:     a.UserID,
		Email:   a.Email,
		Expires: a.Expires,
	}
	return &authDone{acc: acc, name: name}
}

// qoderDone Qoder：machineId 必须落盘（签 COSY 要用），expiresAt 是毫秒。
func qoderDone(ctx context.Context, a *qoder.Account) *authDone {
	enabled := true
	name := authFirst(a.Name, a.Email, a.UID, "Qoder 账号")
	acc := &config.Account{
		ID:        "qoder-" + authFirst(a.Email, a.UID, name),
		Name:      name,
		Type:      "oauth",
		Enabled:   &enabled,
		Access:    a.AccessToken(),
		Refresh:   a.RefreshTokenValue(),
		UID:       a.UID,
		Email:     a.Email,
		Expires:   a.ExpiresAt,
		MachineID: a.MachineID,
	}
	var models []string
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if list, err := qoder.Models(dctx, a); err == nil {
		models = list
	}
	return &authDone{acc: acc, name: name, models: models}
}

// raccoonDone 小浣熊：access 是 JWT，refresh 是一次性的。
// zcodeDone 把 ZCode 登录结果转成账号。
//
// 字段约定（与上游一致）：
//   - Access 存 API Key（<id>.<secret>），聊天用
//   - Refresh 存 session JWT，gift 额度用它
//   - DeviceID 存 X-Device-Mid，gift 请求必须与登录一致
//   - Realm 存站点（zai / bigmodel）
func zcodeDone(ctx context.Context, si *zcode.Account, displayName string) *authDone {
	enabled := true
	name := authFirst(displayName, si.Name, si.Plan, "ZCode 账号")
	acc := &config.Account{
		ID:       "zcode-" + authFirst(displayName, si.Site, "account"),
		Name:     name,
		Type:     "oauth",
		Enabled:  &enabled,
		Access:   si.Key,
		Refresh:  si.JWT,
		Realm:    si.Site,
		DeviceID: si.Device,
	}
	return &authDone{acc: acc, name: name}
}

func raccoonDone(ctx context.Context, a *raccoon.Account) *authDone {
	enabled := true
	name := authFirst(a.Name, a.UID, "小浣熊账号")
	acc := &config.Account{
		ID:      "raccoon-" + authFirst(a.UID, name),
		Name:    name,
		Type:    authFirst(a.Type, "oauth"),
		Enabled: &enabled,
		Access:  a.Access,
		Refresh: a.Refresh,
		UID:     a.UID,
		Expires: a.Expires,
	}
	var models []string
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if list, err := raccoon.Models(dctx, a); err == nil {
		models = list
	}
	return &authDone{acc: acc, name: name, models: models}
}

// wenxinDone 文心：登录态就是整条浏览器 Cookie（access 存 Cookie 串）。
func wenxinDone(a *wenxin.Account) *authDone {
	enabled := true
	name := authFirst(a.Name, a.UID, "文心网页版")
	// Cookie 串里没有可读身份，用它的短哈希当账号 id：同一条 Cookie 重复登录会互相覆盖，
	// 换号登录则是新账号。
	sum := sha256.Sum256([]byte(strings.TrimSpace(a.Cookie)))
	fingerprint := hex.EncodeToString(sum[:4])
	acc := &config.Account{
		ID:      "wenxin-" + fingerprint,
		Name:    name,
		Type:    "cookie",
		Enabled: &enabled,
		Access:  a.Cookie,
		UID:     a.UID,
	}
	return &authDone{acc: acc, name: name}
}

// ---------- 写配置 ----------

// saveAuthAccount 把登录得到的账号写进配置（不指定替换目标）。
func (s *Server) saveAuthAccount(vendor string, a *config.Account, models []string) error {
	return s.saveAuthAccountReplacing(vendor, a, models, "")
}

// saveAuthAccountReplacing 是带「指定替换旧账号」的版本。
//
// replaceID 非空时，先把该 ID 的旧账号从池里摘掉再写入新账号，
// 这样即便新旧账号 ID 拼法不同，也不会留下一个永远 401 的死号。
func (s *Server) saveAuthAccountReplacing(vendor string, a *config.Account, models []string, replaceID string) error {
	v, ok := authVendors[vendor]
	if !ok {
		return fmt.Errorf("未知供应商: %s", vendor)
	}
	if a == nil {
		return errors.New("账号为空")
	}
	cfg := s.store.Snapshot()
	p := cfg.FindProvider(v.ProviderID)
	if p == nil {
		base := v.BaseURL
		if base == "" {
			base = provider.DefaultBaseURL(v.Kind)
		}
		p = &config.Provider{
			ID:      v.ProviderID,
			Name:    v.Name,
			Kind:    v.Kind,
			BaseURL: base,
			// 复制一份，别把上表里的切片挂进配置
			Models: append([]string(nil), v.Models...),
		}
		cfg.Providers = append(cfg.Providers, p)
	}
	// 指定了替换目标：先按 ID 摘掉旧账号（新账号稍后写入）
	if replaceID != "" {
		kept := make([]*config.Account, 0, len(p.Accounts))
		for _, old := range p.Accounts {
			if old != nil && old.ID == replaceID {
				continue
			}
			kept = append(kept, old)
		}
		p.Accounts = kept
	}
	// 同一账号（ID 相同或 UID 相同）重复登录就覆盖，避免账号池里堆重复项
	replaced := false
	for i, old := range p.Accounts {
		if old == nil {
			continue
		}
		if old.ID == a.ID || (a.UID != "" && old.UID == a.UID) {
			p.Accounts[i] = a
			replaced = true
			break
		}
	}
	if !replaced {
		p.Accounts = append(p.Accounts, a)
	}
	// 模型清单：只在原来为空时补，绝不覆盖用户手动改过的列表
	if len(p.Models) == 0 && len(models) > 0 {
		p.Models = append([]string(nil), models...)
	}
	if err := s.store.Save(cfg); err != nil {
		return err
	}
	// 重新登录成功后，把账号池里的「需重新登录」标记和冷却一并清掉，
	// 否则新 token 已经能用，选号逻辑却还把它当死号排除。
	s.pool.MarkNeedRelogin(p.ID, a.ID, false)
	s.pool.Reset(p.ID, a.ID)
	return nil
}

// ---------- 杂项 ----------

// pruneAuthFlows 清掉过期登录流（顺手关掉它们的本地监听）。
func pruneAuthFlows() {
	now := time.Now()
	authFlowsMu.Lock()
	defer authFlowsMu.Unlock()
	for id, f := range authFlows {
		if !f.deadline.IsZero() && now.After(f.deadline.Add(time.Minute)) {
			f.closeWaiter()
			delete(authFlows, id)
		}
	}
}

// dropAuthFlowsOf 作废某一家所有进行中的登录流（重新发起时用）。
func dropAuthFlowsOf(vendor string) {
	authFlowsMu.Lock()
	defer authFlowsMu.Unlock()
	for id, f := range authFlows {
		if f.vendor == vendor {
			f.closeWaiter()
			delete(authFlows, id)
		}
	}
}

// newAuthFlowID 生成 8 字节随机 hex，作为 flowId / state。
func newAuthFlowID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// hintOf 把多段说明拼成一句话（丢掉空段）。
func hintOf(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "；")
}

// authFirst 取第一个非空字符串。
func authFirst(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// authString 把 payload 里的任意值当字符串取（拼 hint 用）。
func authString(v any) string {
	s, _ := v.(string)
	return s
}

// handleAuthToken 用现成 token 直接建账号（目前只支持小浣熊）。
//
//	POST /api/auth/raccoon/token  {"token":"eyJ..."}
//
// 用途：用户已在网页版登录时，浏览器里就有可用的 access token，
// 贴进来即可，不必再走一遍授权码流程。
// 建好后会立刻发一次真实请求验证可用性，避免存进一个死 token。
func (s *Server) handleAuthToken(w http.ResponseWriter, r *http.Request, vendor string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 POST"})
		return
	}
	// 支持「贴凭据」的供应商：raccoon（token）、doubao-work（cookie）。
	// 其余家都有 OAuth/扫码流程，走 /start。
	if vendor == "doubao-work" {
		s.handleDoubaoWorkCookie(w, r)
		return
	}
	if vendor != "raccoon" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "该供应商不支持直接粘贴 token，请走 " + vendor + "/start",
		})
		return
	}

	var in struct {
		Token  string `json:"token"`
		Name   string `json:"name"`
		Verify *bool  `json:"verify"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + err.Error()})
		return
	}

	acc, err := raccoon.AccountFromToken(in.Token)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if strings.TrimSpace(in.Name) != "" {
		acc.Name = strings.TrimSpace(in.Name)
		acc.ID = acc.Name
	}

	// 默认验证一次，确保这个 token 真能用
	doVerify := in.Verify == nil || *in.Verify
	verified := false
	verifyNote := ""
	if doVerify {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := raccoon.Ping(ctx, acc); err != nil {
			verifyNote = err.Error()
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok": false, "error": "token 验证失败：" + err.Error(),
				"hint": "确认是 access token 而不是 refresh token；也确认没复制漏字符。",
			})
			return
		}
		verified = true
	}

	if err := s.saveRaccoonAccount(acc); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败: " + err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"account":  acc.ID,
		"name":     acc.Name,
		"uid":      acc.UID,
		"expires":  acc.Expires,
		"verified": verified,
		"note":     verifyNote,
	})
}

// saveRaccoonAccount 把小浣熊账号写进配置（同 ID 覆盖）。
func (s *Server) saveRaccoonAccount(acc *raccoon.Account) error {
	cfg := s.store.Snapshot()
	p := cfg.FindProvider(raccoon.ProviderID)
	if p == nil {
		p = &config.Provider{ID: raccoon.ProviderID, Name: "商汤小浣熊", Kind: raccoon.ProviderID}
		cfg.Providers = append(cfg.Providers, p)
	}
	// 同 ID 或同 UID 视为同一个账号，覆盖
	var target *config.Account
	for _, a := range p.Accounts {
		if a == nil {
			continue
		}
		if a.ID == acc.ID || (acc.UID != "" && a.UID == acc.UID) {
			target = a
			break
		}
	}
	if target == nil {
		target = &config.Account{ID: acc.ID, AddedAt: time.Now().UnixMilli()}
		p.Accounts = append(p.Accounts, target)
	}
	target.Name = acc.Name
	target.Access = acc.Access
	target.Refresh = acc.Refresh
	target.UID = acc.UID
	target.Type = acc.Type
	target.Expires = acc.Expires
	target.AddedAt = acc.AddedAt
	return s.store.Save(cfg)
}

// handleDoubaoWorkCookie 处理豆包工作的「贴 Cookie 登录」。
//
// 豆包没有 OAuth/扫码，只能让用户浏览器登录后复制 Cookie。
// 这里做三件事：校验 Cookie 有效性 → 拉用户信息 → 写进配置。
// 校验不通过就不落盘，避免存一个用不了的账号。
func (s *Server) handleDoubaoWorkCookie(w http.ResponseWriter, r *http.Request) {
	var in struct {
		// Cookie 是整段 cookie 串（可带 "Cookie:" 前缀）。
		Cookie string `json:"cookie"`
		// Token 是兼容字段（前端可能叫 token）。
		Token string `json:"token"`
		Name  string `json:"name"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + err.Error()})
		return
	}
	rawCookie := strings.TrimSpace(in.Cookie)
	if rawCookie == "" {
		rawCookie = strings.TrimSpace(in.Token)
	}
	if rawCookie == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": "缺少 cookie",
			"hint": "浏览器打开 https://www.doubao.com/chat/ 登录后，" +
				"开发者工具 → Network → 任一请求 → 复制完整 Cookie（必须含 sessionid）",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()

	info, err := doubaowork.LoginWithCookie(ctx, rawCookie, in.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": err.Error(),
			"hint":  "确认已登录 www.doubao.com（不是游客），且 Cookie 复制完整（含 sessionid 或 sessionid_ss）",
		})
		return
	}

	if err := s.saveDoubaoWorkAccount(info); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败: " + err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"account":       "doubao_" + info.UID,
		"name":          info.Name,
		"uid":           info.UID,
		"botId":         info.BotID,
		"country":       info.Country,
		"campaignGroup": info.CampaignGroup,
		"verified":      true,
		"note":          "Cookie 校验通过，账号已保存",
	})
}

// saveDoubaoWorkAccount 把豆包账号写进配置（同 UID 覆盖）。
//
// 字段映射：
//
//	Access  ← Cookie（鉴权就靠它）
//	UID     ← user_id
//	Domain  ← "campaign:<group>"（复用 Domain 存 campaignGroup，
//	          因为签到要按 group 查，而 config.Account 没有专门的字段）
func (s *Server) saveDoubaoWorkAccount(info *doubaowork.LoginInfo) error {
	cfg := s.store.Snapshot()
	p := cfg.FindProvider(doubaowork.ProviderID)
	if p == nil {
		p = &config.Provider{
			ID:   doubaowork.ProviderID,
			Name: "豆包工作",
			Kind: doubaowork.ProviderID,
		}
		cfg.Providers = append(cfg.Providers, p)
	}

	accountID := "doubao_" + info.UID
	var target *config.Account
	for _, a := range p.Accounts {
		if a == nil {
			continue
		}
		if a.ID == accountID || (info.UID != "" && a.UID == info.UID) {
			target = a
			break
		}
	}
	if target == nil {
		target = &config.Account{ID: accountID, AddedAt: time.Now().UnixMilli()}
		p.Accounts = append(p.Accounts, target)
	}

	target.Name = info.Name
	target.Access = info.Cookie
	target.UID = info.UID
	target.Type = "cookie"
	target.Enabled = boolPtrAuth(true)
	// Domain 存 botId —— 这是聊天必须的（请求体里的 client_meta.bot_id）。
	// 之前误存成 "campaign:<group>"，导致聊天时 botId 变成 "campaign:" 这种
	// 非法值，豆包把请求当页面访问，返回 SSR HTML。
	// campaignGroup 另存 Realm，签到用。
	if info.BotID != "" {
		target.Domain = info.BotID
	}
	if info.CampaignGroup != "" {
		target.Realm = info.CampaignGroup
	}
	if info.Country != "" && target.Realm == "" {
		target.Realm = info.Country
	}
	target.AddedAt = time.Now().UnixMilli()
	return s.store.Save(cfg)
}

// boolPtrAuth 返回布尔指针（config.Account.Enabled 是 *bool）。
//
// 命名带 Auth 后缀避免与测试文件里的 boolPtr 撞名。
func boolPtrAuth(v bool) *bool { return &v }

// doubaoWorkDone 把校验通过的豆包账号转成统一的 authDone。
//
// 字段映射与 handleDoubaoWorkCookie 保持一致：
//
//	Access ← Cookie
//	UID    ← user_id
//	Domain ← "campaign:<group>"（签到要按 group 查）
func doubaoWorkDone(info *doubaowork.LoginInfo) *authDone {
	acc := &config.Account{
		ID:      "doubao_" + info.UID,
		Name:    info.Name,
		Access:  info.Cookie,
		UID:     info.UID,
		Type:    "cookie",
		Enabled: boolPtrAuth(true),
		AddedAt: time.Now().UnixMilli(),
	}
	if info.BotID != "" {
		acc.Domain = info.BotID
	}
	if info.CampaignGroup != "" {
		acc.Realm = info.CampaignGroup
	}
	return &authDone{acc: acc, name: info.Name}
}
