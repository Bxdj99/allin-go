package gateway

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// 从请求里提取显式会话标识。
//
// 移植自上游 ConversationSession.java。
//
// 用途：会话绑定（sticky 路由）需要一个稳定的「对话标识」，
// 才能把同一段对话钉在同一个账号上，保住上游前缀缓存。
//
// 核心原则（上游注释原话）：
// **只认显式标识，绝不从用户/IP/提示词推断对话**。
// 推断出来的标识一旦出错，会把两个不同对话绑到同一账号，
// 或者把同一对话拆到多个账号 —— 两种都破坏缓存。
//
// 支持的头（按优先级）：
//
//	x-magpie-session, x-claude-code-session-id, x-session-id,
//	session_id, x-conversation-id, x-opencode-session-id,
//	x-opencode-session, x-session-affinity, session-id
//
// 以及 thread 类头（thread-id / thread_id / x-thread-id）
// 和 x-claude-code-agent-id。

// sessionHeaders 是会话标识头的优先级列表。
var sessionHeaders = []string{
	"x-magpie-session",
	"x-claude-code-session-id",
	"x-session-id",
	"session_id",
	"x-conversation-id",
	"x-opencode-session-id",
	"x-opencode-session",
	"x-session-affinity",
	"session-id",
}

// threadHeaders 是 thread 标识头。
var threadHeaders = []string{"thread-id", "thread_id", "x-thread-id"}

// agentHeader 是 agent 标识头。
const agentHeader = "x-claude-code-agent-id"

// claudeSessionRe 匹配 Claude Code 的 user_id 里嵌的 session uuid。
var claudeSessionRe = regexp.MustCompile(
	`^user_.+_session_([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)

// safeSessionValue 校验一个会话标识值。
//
// 为空、超长、含控制字符的一律丢弃 —— 这些值会被用作缓存键，
// 脏值会污染会话绑定表。
func safeSessionValue(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > 512 {
		return ""
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f {
			return ""
		}
	}
	return v
}

// pickHeader 按优先级从一个头名列表里取值。
func pickHeader(h http.Header, names []string) string {
	for _, name := range names {
		// http.Header 的 Get 是大小写不敏感的
		if v := safeSessionValue(h.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

// SessionFromHeaders 从请求头提取会话标识。
//
// 返回空串表示这个请求没有显式会话标识。
//
// 有 thread 或 agent 时，返回值是三者拼成的 JSON 数组，
// 保证「同 session 不同 thread」也能区分开。
func SessionFromHeaders(h http.Header) string {
	session := pickHeader(h, sessionHeaders)
	thread := pickHeader(h, threadHeaders)
	agent := safeSessionValue(h.Get(agentHeader))

	// session 为空时直接退回 thread —— 此时 thread 已经是 session 本身，
	// 不能再把它当「附加维度」拼进数组（否则会出现 [t,t,""] 这种重复）
	fellBackToThread := false
	if session == "" {
		session = thread
		fellBackToThread = true
	}
	if session == "" {
		return ""
	}
	if fellBackToThread || (thread == "" && agent == "") {
		return session
	}
	b, _ := json.Marshal([]string{session, thread, agent})
	return string(b)
}

// SessionFromBody 从请求体提取会话标识。
//
// 依次看 conversation_id / session_id / metadata.session_id /
// metadata.thread_id / metadata.user_id（可能嵌 session uuid）。
func SessionFromBody(body map[string]any) string {
	if body == nil {
		return ""
	}
	session := safeSessionValue(jsonString(body["conversation_id"]))
	if session == "" {
		session = safeSessionValue(jsonString(body["session_id"]))
	}
	thread := safeSessionValue(jsonString(body["thread_id"]))

	if meta, ok := body["metadata"].(map[string]any); ok {
		if session == "" {
			session = safeSessionValue(jsonString(meta["session_id"]))
		}
		if thread == "" {
			thread = safeSessionValue(jsonString(meta["thread_id"]))
		}
		user := safeSessionValue(jsonString(meta["user_id"]))
		// user_id 可能是 JSON 字符串，里面嵌 session_id
		if session == "" && strings.HasPrefix(user, "{") {
			var identity map[string]any
			if json.Unmarshal([]byte(user), &identity) == nil {
				session = safeSessionValue(jsonString(identity["session_id"]))
				if thread == "" {
					thread = safeSessionValue(jsonString(identity["thread_id"]))
				}
			}
		}
		// Claude Code 的 user_id 形如 user_xxx_session_<uuid>
		if session == "" {
			if m := claudeSessionRe.FindStringSubmatch(user); m != nil {
				session = m[1]
			}
		}
	}

	fellBackToThread := false
	if session == "" {
		session = thread
		fellBackToThread = true
	}
	if session == "" {
		return ""
	}
	if fellBackToThread || thread == "" {
		return session
	}
	b, _ := json.Marshal([]string{session, thread, ""})
	return string(b)
}

// jsonString 把 JSON 值取成字符串。
func jsonString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
