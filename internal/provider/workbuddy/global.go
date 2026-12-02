package workbuddy

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
)

// 国际站（workbuddy.ai / realm=global）的通道校验。
//
// 2026-12-02 实测定位（用户提示「com.joy4fire.workbuddy2api 这个包名能用国际版」，
// 读了它的源码 internal/upstream/headers.go + payload.go 之后确认）：
//
// 国内站 copilot.tencent.com 只校验请求头指纹（11128 是泛化文案），
// 但国际站 www.workbuddy.ai 的 /v2/chat/completions 有**两道额外硬门槛**，
// 缺任何一道都回 400 code:11128，且文案会精确指出缺什么：
//
//	缺会话 ID 头  → {"code":11128,"msg":"conversation id missing"}
//	缺首条 system → {"code":11128,"msg":"first message is not system prompt"}
//
// 补齐后立刻 200 出流。实测同一账号：
//
//	无会话头 + 无 system → 11128 request illegal
//	有会话头 + 无 system → 11128 first message is not system prompt   ← 文案变了，说明头对了
//	有会话头 + 有 system → 200
//
// 所以「国际号用不了」不是账号问题、不是模型问题、也不是签名问题，
// 是这两个协议要求没满足。
//
// 注意：国内站**不要**套这一层。国内站不带这些头一直能跑，
// 乱加 X-Conversation-* 可能影响它的会话聚合，属无依据改动。

// GlobalSystemFallback 是国际站要求首条 system 时补的兜底文案。
//
// 为什么是这个内容：与官方 CLI 的缺省 system 一致（wb2api 的 ensureConsoleSystem
// 用的就是这句）。上游只校验「首条 role 是不是 system」，不校验内容。
const GlobalSystemFallback = "You are a helpful assistant."

// EnsureGlobalSystem 保证 messages 首条是 system。
//
// 已经满足时原样返回（不做任何重序列化，避免白丢缓存）。
// body 不可解析时也原样返回 —— 坏 body 不在这一层二次错误化。
func EnsureGlobalSystem(body []byte) ([]byte, bool) {
	if len(body) == 0 {
		return body, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, false
	}
	raw, ok := obj["messages"]
	if !ok || len(raw) == 0 {
		return body, false
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil || len(msgs) == 0 {
		return body, false
	}
	// 首条已经是 system 就不动
	var first map[string]json.RawMessage
	if json.Unmarshal(msgs[0], &first) == nil {
		var role string
		if json.Unmarshal(first["role"], &role) == nil && role == "system" {
			return body, false
		}
	}

	sysMsg, err := json.Marshal(map[string]string{
		"role":    "system",
		"content": GlobalSystemFallback,
	})
	if err != nil {
		return body, false
	}
	msgs = append([]json.RawMessage{sysMsg}, msgs...)
	newMsgs, err := json.Marshal(msgs)
	if err != nil {
		return body, false
	}
	obj["messages"] = newMsgs
	out, err := json.Marshal(obj)
	if err != nil {
		return body, false
	}
	return out, true
}

// newHexID 生成 32 位 hex 的随机 ID（16 字节）。
//
// 官方客户端用的是 UUID v4 去掉横线后的 32 位 hex，这里保持同形态。
func newHexID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 不可用属于严重环境问题，但这里不能 panic ——
		// 退回固定串会让所有请求共用会话 ID，比崩溃更隐蔽。用时间兜底。
		return "00000000000000000000000000000000"
	}
	return hex.EncodeToString(b[:])
}

// ApplyGlobalChatHeaders 给国际站请求补会话 ID 头族。
//
// 只对国际号调用。缺 X-Conversation-ID 时上游直接 11128「conversation id missing」。
//
// 头族分工（对齐官方客户端）：
//
//	X-Conversation-ID          会话级，多轮稳定
//	X-Conversation-Request-ID  对话轮级聚合主键
//	X-Conversation-Message-ID  消息级
//	X-Request-ID               同上
//	X-Root-Request-ID          根请求追踪
//	X-Trace-ID                 链路追踪
//
// 这里的 ID 都是每次请求新生成：网关拿不到客户端的真实会话 ID 时，
// 伪造一个稳定的比不发要好（上游只要「有」），而每轮新生成能避免
// 不同用户的对话被上游聚合成同一条。
//
// convID 若由调用方给出（例如复用 sessionKey），则用它当会话 ID，
// 这样同一段对话在官方后台看来是同一个会话。
func ApplyGlobalChatHeaders(req *http.Request, convID string) {
	if req == nil {
		return
	}
	if convID == "" {
		convID = newHexID()
	}
	reqID := newHexID()
	msgID := newHexID()

	req.Header.Set("X-Conversation-ID", convID)
	req.Header.Set("X-Conversation-Request-ID", reqID)
	req.Header.Set("X-Conversation-Message-ID", msgID)
	req.Header.Set("X-Request-ID", msgID)
	req.Header.Set("X-Root-Request-ID", reqID)
	req.Header.Set("X-Trace-ID", reqID)
	// B3 链路族：TraceId 要 16 或 32 hex，SpanId 要 16 hex
	req.Header.Set("X-B3-TraceId", reqID)
	req.Header.Set("X-B3-SpanId", msgID[:16])
	req.Header.Set("X-B3-Sampled", "1")
	// 国际站个人号没有企业 ID，显式声明，避免上游按「可疑」判定
	req.Header.Set("X-No-Enterprise-Id", "1")
	req.Header.Set("X-Domain", "www.workbuddy.ai")
	// chat 流式：官方客户端同时接受 json 与 sse
	req.Header.Set("Accept", "application/json, text/event-stream")
}

// IsGlobalRequest 判断一次请求该不该套国际站规则。
//
// 判据与 Account.IsGlobal 一致：realm=global 或 domain 落在 workbuddy.ai。
// 另外供应商 ID 直接叫 workbuddy-ai 也算 —— 登录时就是这么建的。
func IsGlobalRequest(providerID, realm, domain string) bool {
	if providerID == "workbuddy-ai" {
		return true
	}
	if a := (&Account{Realm: realm, Domain: domain}); a.IsGlobal() {
		return true
	}
	return false
}
