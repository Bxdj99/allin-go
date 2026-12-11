// 本文件是「网页版私有协议」三家的转发层（妙手 CatPaw / 百度文心 / Antigravity）。
//
// 为什么不能复用 forward 的那套代码：forward 的核心假设是「一个上游请求 = 一次 HTTP，
// 请求体透传或按协议桥接」。这三家不成立：
//
//	CatPaw       是 round → event → turn 三步会话机，只有第三步出 SSE，还要求同一份
//	             message 在两次请求里 id 完全一致；
//	Antigravity  要把 chat 请求包进 v1internal 信封（project / sessionId / requestId），
//	             并且传输层必须是 HTTP/1.1；
//	文心         聊天协议未取证，只到认证层（Run 明确回 ErrNotImplemented）。
//
// 所以这里只保留 forward 里那部分「选号 → 调上游 → 失败换号」的骨架，请求拼装与响应
// 翻译全部交给各包的 Run。另一个关键差别：上游吐出第一帧之前**不写响应头**，这样首帧
// 之前失败仍可以换号，或者把真实状态码（401/429/501…）回给客户端。
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"allin/internal/bridge"
	"allin/internal/config"
	"allin/internal/provider"
	"allin/internal/provider/antigravity"
	"allin/internal/provider/catpaw"
	"allin/internal/provider/doubaowork"
	"allin/internal/provider/wenxin"
)

// forwardWebChat 处理三家网页版协议的聊天请求。
func (s *Server) forwardWebChat(w http.ResponseWriter, r *http.Request, p *config.Provider, kind, realModel string, body []byte, stream bool, proto protocol, thinking bool, uc *usageCtx) {
	if uc != nil {
		uc.stream = stream
	}
	// 客户端说 Anthropic 形态时先转成 OpenAI 请求内部使用。
	// 流式时用 bridge.AnthropicStream 逐帧翻译（与通用 OpenAI 上游同一条路）。
	needBridge := proto == protocolAnthropic
	upstreamBody := body
	if needBridge {
		converted, err := bridge.AnthropicToOpenAI(body, realModel)
		if err != nil {
			uc.fail(p.ID, realModel)
			s.fail(w, http.StatusBadRequest, "协议转换失败: "+err.Error())
			return
		}
		upstreamBody = converted
	}

	// 历史压缩 + 上下文裁剪：网页版私有协议也走同一套（trim_apply.go）。
	// 这几家原来完全不裁，长会话必然撞上游体积上限。
	// 注意放在协议转换之后：转换会重排消息，先裁再转会白裁一遍。
	wcfg := s.store.Snapshot()
	if wcfg != nil {
		upstreamBody, _, _ = applyContextTrim(&wcfg.Server, upstreamBody, kind)
	}

	tried := map[string]bool{}
	var lastErr error
	// 三家各有一条「调一次上游」的入口。与 forward 里 relayQoder / relayTrae 的位置对应，
	// 区别是这三家连「上游请求怎么拼、响应怎么解」都在各自包里（它们都不是单次透传），
	// 网关只负责选号、写响应、换号。
	var run func(context.Context, *config.Account, string, []byte, io.Writer, bool) error
	switch kind {
	case provider.KindCatPaw:
		run = runCatPaw
	case provider.KindWenxin:
		run = runWenxin
	case provider.KindAntigravity:
		run = runAntigravity
	case provider.KindDoubaoWork:
		run = runDoubaoWork
	default:
		uc.fail(p.ID, realModel)
		s.fail(w, http.StatusNotImplemented, "未知的网页版协议: "+kind)
		return
	}

	sessKey := provider.SessionKey(p.ID, sessionFingerprint(body))
	maxAttempts := s.maxAccountAttempts()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		acct := s.pool.PickForSession(p, tried, sessKey)
		// 必须先判空再取 ID —— 顺序反了会在「账号池为空」时空指针崩溃，
		// 整个进程 panic 掉（实测：豆包没可用账号时网关直接崩，
		// 客户端只看到 RemoteDisconnected）。
		if acct == nil {
			uc.fail(p.ID, realModel)
			if attempt == 0 {
				s.fail(w, http.StatusBadRequest, fmt.Sprintf("供应商 %s 没有可用账号", p.ID))
			} else {
				s.fail(w, webChatStatus(lastErr), fmt.Sprintf("供应商 %s 的账号都试过了，全部失败: %v", p.ID, lastErr))
			}
			return
		}
		uc.accountID = acct.ID
		if attempt > 0 {
			s.switches.Add(1)
			log.Printf("换号重试: %s/%s（第 %d 次）", p.ID, acct.ID, attempt+1)
		}
		tried[acct.ID] = true

		// 流式：先挂一个「首帧才写响应头」的闸门；非流式：整份结果先在内存里攒好。
		var (
			dst     io.Writer
			gate    *streamGate
			buf     *bytes.Buffer
			bridgeW *sseBridgeWriter
		)
		if stream {
			gate = newStreamGate(w)
			if needBridge {
				tr := bridge.NewAnthropicStream(gate, realModel, thinking)
				insp := &sseInspector{}
				insp.enableLoopGuard()
				insp.onFrame = tr.Feed
				bridgeW = &sseBridgeWriter{insp: insp, tr: tr}
				dst = bridgeW
			} else {
				dst = gate
			}
		} else {
			buf = &bytes.Buffer{}
			dst = buf
		}

		err := run(r.Context(), acct, realModel, upstreamBody, dst, stream)
		if err == nil {
			s.pool.Success(p.ID, acct.ID)
			if stream {
				// 内容已经边转边写给客户端了；用量从写出去的 SSE 里扫。
				// 跨协议时上游是 OpenAI SSE、客户端是 Anthropic SSE，
				// 必须用入站 inspector 的用量，不能扫已翻译的输出。
				if bridgeW != nil {
					// 先结算最后一帧再收尾，避免丢掉没有换行结尾的 usage 帧。
					u := bridgeW.insp.result()
					bridgeW.tr.Finish()
					uc.record(p.ID, realModel, true, u)
				} else {
					uc.record(p.ID, realModel, true, gate.usage())
				}
				return
			}
			out := buf.Bytes()
			u := usageFromJSON(out) // 聚合结果里带不带 usage 取决于供应商包
			if needBridge {
				converted, cerr := bridge.OpenAIToAnthropic(out, realModel)
				if cerr != nil {
					log.Printf("响应协议转换失败: %v", cerr)
					uc.record(p.ID, realModel, false, u)
					s.fail(w, http.StatusBadGateway, "响应协议转换失败: "+cerr.Error())
					return
				}
				out = converted
			}
			uc.record(p.ID, realModel, true, u)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(out)
			return
		}

		lastErr = err
		status := webChatStatus(err)
		if uc != nil {
			uc.status = status
		}
		// 客户端主动断开不是上游故障：不冷却账号、不换号，也不记上游失败。
		if errors.Is(r.Context().Err(), context.Canceled) {
			uc.clientGone = true
			if gate != nil && gate.opened {
				uc.record(p.ID, realModel, false, gate.usage())
			} else {
				uc.record(p.ID, realModel, false, usageTokens{})
			}
			quality.RecordError(errClientGone)
			log.Printf("[CLIENT-GONE] %s/%s 客户端断开，停止转发", p.ID, acct.ID)
			return
		}
		// 已经往客户端写过帧：状态码改不了了，只能记日志收尾。
		if gate != nil && gate.opened {
			if bridgeW != nil {
				msg := err.Error()
				if errors.Is(err, errLoopGuard) {
					msg = "上游输出陷入重复循环，已自动中断以节省额度"
					quality.RecordError("loop_guard")
				}
				u := bridgeW.insp.result()
				bridgeW.tr.Fail(msg)
				bridgeW.tr.Finish()
				uc.record(p.ID, realModel, false, u)
			} else {
				uc.record(p.ID, realModel, false, gate.usage())
			}
			log.Printf("%s/%s 流式转发中断: %v", p.ID, acct.ID, err)
			return
		}
		// 只记尝试失败，不封账：后面换号成功时仍要正常记用量。
		// 旧实现在这里调用 uc.fail，把整条请求标记为已结束，
		// 于是「前试失败、后试成功」的请求成功却漏记。
		uc.noteAttemptFailure(p.ID, realModel, status)
		// 网页版协议的失败也进质量统计，否则面板看不到这些渠道的问题。
		quality.RecordError(classifyUpstreamError(status, truncate(err.Error(), 200),
			status == http.StatusUnauthorized || status == http.StatusForbidden,
			status == http.StatusTooManyRequests, false))
		s.pool.Fail(p.ID, acct.ID, status, truncate(err.Error(), 160))
		log.Printf("%s/%s 上游失败（http=%d）: %v", p.ID, acct.ID, status, err)
		// 滑块验证：换号也没用（同一账号、同一 IP），而且重试会放大风控。
		// 直接把指引原样返回给用户，别包成「所有账号均失败」。
		var captcha *doubaowork.CaptchaError
		if errors.As(err, &captcha) {
			log.Printf("[CAPTCHA] %s 触发滑块验证（subtype=%s），返回指引", p.ID, captcha.Subtype)
			uc.fail(p.ID, realModel)
			s.fail(w, http.StatusTooManyRequests, captcha.Error())
			return
		}
		// 请求内容不被协议支持 / 能力未实现：换号也没用，直接回，别拿账号池空转。
		if status == http.StatusBadRequest || status == http.StatusNotImplemented {
			uc.fail(p.ID, realModel)
			s.fail(w, status, err.Error())
			return
		}
	}
	uc.fail(p.ID, realModel)
	s.fail(w, webChatStatus(lastErr), fmt.Sprintf("供应商 %s 的所有账号尝试均失败: %v", p.ID, lastErr))
}

// runCatPaw 调美团妙手：access 就是 Cookie 里的 X-Passport-Token。
func runCatPaw(ctx context.Context, acct *config.Account, model string, body []byte, dst io.Writer, stream bool) error {
	ca := &catpaw.Account{
		ID: acct.ID, Name: acct.Name, UID: acct.UID,
		Token: acct.Key(), AddedAt: acct.AddedAt, Enabled: true,
	}
	return catpaw.Run(ctx, ca, model, body, dst, stream)
}

// runWenxin 调百度文心网页版：access 是整条浏览器 Cookie 串。
//
// 当前只到认证层：包里的 Run 会明确回 ErrNotImplemented（网关映射成 501）。
func runWenxin(ctx context.Context, acct *config.Account, model string, body []byte, dst io.Writer, stream bool) error {
	wa := wenxin.FromCookie(acct.Key())
	wa.ID, wa.Name, wa.UID = acct.ID, acct.Name, acct.UID
	return wenxin.Run(ctx, wa, model, body, dst, stream)
}

// runAntigravity 调 Code Assist 聊天端点。
//
// 字段映射：access → Access，refresh → Refresh，expires 原样，domain → Project（Cloud 项目 id）。
// 注意 token 刷新只改内存里这份临时账号，没有写回配置 —— 配置里的 expires 仍是旧值，
// 所以过期后每个请求都会多走一次 OAuth 刷新（+200ms 左右）。要彻底消除得把刷新结果落盘，
// 那属于配置层的改动，本轮不动。
func runAntigravity(ctx context.Context, acct *config.Account, model string, body []byte, dst io.Writer, stream bool) error {
	key := acct.Key()
	ga := &antigravity.Account{
		ID: acct.ID, Name: acct.Name, Email: acct.Email,
		Access: key, Token: key, Refresh: acct.Refresh, Expires: acct.Expires,
		Project: acct.Domain, Enabled: true,
	}
	return antigravity.Run(ctx, ga, model, body, dst, stream)
}

// webChatStatus 把上游错误映射成回给客户端的 HTTP 状态码。
func webChatStatus(err error) int {
	if err == nil {
		return http.StatusOK
	}
	// 三家包各自的 UpstreamError 都实现了 StatusCode()，能取到就直接用上游的状态。
	var se interface{ StatusCode() int }
	if errors.As(err, &se) && se.StatusCode() > 0 {
		return se.StatusCode()
	}
	switch {
	case errors.Is(err, catpaw.ErrUnsupported):
		return http.StatusBadRequest
	case errors.Is(err, antigravity.ErrInsecureURL):
		return http.StatusBadRequest
	case errors.Is(err, wenxin.ErrNotImplemented):
		return http.StatusNotImplemented
	case errors.Is(err, catpaw.ErrSignInRequired),
		errors.Is(err, antigravity.ErrSignInRequired),
		errors.Is(err, wenxin.ErrNoCredential):
		return http.StatusUnauthorized
	}
	return http.StatusBadGateway
}

// streamGate 延迟写响应头：首帧到达才提交 200 + SSE 头。
//
// 这么做的直接收益是「上游首帧前报错仍然可以换号或回真实状态码」；
// 一旦 opened 了，后面就只能按流收尾（HTTP 协议上没法再改状态码）。
type streamGate struct {
	w        http.ResponseWriter
	flusher  http.Flusher
	canFlush bool
	opened   bool
	insp     sseInspector // 顺带扫写出去的 SSE，拿 token 用量
}

// newStreamGate 包装客户端的 ResponseWriter。
func newStreamGate(w http.ResponseWriter) *streamGate {
	f, ok := w.(http.Flusher)
	return &streamGate{w: w, flusher: f, canFlush: ok}
}

// usage 返回这条流里扫到的 token 用量（没扫到就是 0）。
func (g *streamGate) usage() usageTokens { return g.insp.result() }

// Write 第一次写入时补响应头，之后每写一次就 flush（客户端才能看到逐字输出）。
func (g *streamGate) Write(p []byte) (int, error) {
	if !g.opened {
		g.opened = true
		g.w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		g.w.Header().Set("Cache-Control", "no-cache")
		g.w.Header().Set("Connection", "keep-alive")
		g.w.Header().Set("X-Accel-Buffering", "no")
		g.w.WriteHeader(http.StatusOK)
	}
	g.insp.feed(p)
	n, err := g.w.Write(p)
	if g.canFlush {
		g.flusher.Flush()
	}
	return n, err
}

// runDoubaoWork 跑一次豆包工作请求。
//
// 豆包的工作方式与其它网页版供应商不同：它没有「多轮会话 API」，
// 每轮都要把整段对话压成一条 prompt 重新发。所以这里做的是：
//  1. Prepare 把 OpenAI 请求体转成单条 prompt
//  2. 发 /chat/completion，拿 patch 式 SSE
//  3. 按客户端要的形式转出（流式逐帧 / 非流式聚合）
func runDoubaoWork(ctx context.Context, acct *config.Account, model string, body []byte, dst io.Writer, stream bool) error {
	// 先剥「供应商/」前缀，再传给 Prepare。
	//
	// 踩过的坑：Prepare 用 resolvedModel 覆盖请求体里的 model，
	// 传 "doubao-work/Aoe" 进去，上游收到的就是带前缀的非法值，
	// 豆包把请求当页面访问返回整个 SSR HTML（HTTP 200 但内容是网页）。
	// 探针直连（传 "Aoe"）能出流、走网关不行，差异就在这里。
	modelKey := model
	if i := strings.LastIndex(modelKey, "/"); i >= 0 {
		modelKey = modelKey[i+1:]
	}

	prepared, err := doubaowork.Prepare(body, modelKey)
	if err != nil {
		return err
	}

	da := &doubaowork.Account{
		Cookie:        acct.Key(),
		UID:           acct.UID,
		BotID:         acct.Domain, // Domain 存的就是 botId（登录时写入）
		CampaignGroup: acct.Realm,
	}
	// 滑块冷却期内直接拒绝，别往上打 —— 越打风控越重。
	//
	// 返回 CaptchaError 而不是普通 error：外层用 errors.As 识别它，
	// 会直接回 429 + 指引，而不是包成「所有账号均失败: context canceled」
	// （后者对用户毫无信息量，看起来像网关坏了）。
	if left := doubaowork.CaptchaRemaining("uid:" + acct.UID); left > 0 {
		return &doubaowork.CaptchaError{
			Subtype: "slide",
			Raw:     doubaowork.CaptchaCooldownHint("uid:" + acct.UID),
		}
	}

	// 档位：prepared.Effort 是名字，要转成数字级别
	level := effortLevelOf(prepared.Effort)

	src, err := doubaowork.Chat(ctx, da, prepared, modelKey, level)
	if err != nil {
		return err
	}
	defer src.Close()

	ds := doubaowork.NewStream(src, prepared, model, dst)
	if err := ds.Run(); err != nil {
		// 流里推出滑块验证：打冷却，避免下一轮又白打一次上游。
		var ce *doubaowork.CaptchaError
		if errors.As(err, &ce) {
			doubaowork.MarkCaptcha("uid:" + acct.UID)
			log.Printf("[CAPTCHA] %s 流内触发滑块（subtype=%s），冷却 5 分钟", acct.UID, ce.Subtype)
		}
		return err
	}

	if stream {
		return ds.Finish()
	}

	// 非流式：聚合一个完整 chat.completion
	usage := ds.Usage()
	normalized := doubaowork.NormalizeUsagePublic(usage)
	return writeDoubaoCompletion(dst, model, ds.FullText(), normalized)
}

// effortLevelOf 把档位名转成豆包的数字级别（3=low … 8=auto）。
func effortLevelOf(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "minimal":
		return 3
	case "medium":
		return 4
	case "high":
		return 5
	case "xhigh":
		return 6
	case "max":
		return 7
	}
	return 8 // auto
}

// writeDoubaoCompletion 写一个非流式的 chat.completion 响应体。
func writeDoubaoCompletion(dst io.Writer, model, text string, usage map[string]any) error {
	resp := map[string]any{
		"id":      "chatcmpl-" + strings.ReplaceAll(uuidish(), "-", "")[:24],
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
	}
	if len(usage) > 0 {
		resp["usage"] = usage
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	_, err = dst.Write(b)
	return err
}

// uuidish 生成一个随机标识（用于响应 id）。
func uuidish() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
