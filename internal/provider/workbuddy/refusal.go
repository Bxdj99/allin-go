package workbuddy

import (
	"encoding/json"
	"regexp"
	"strings"
)

// WorkBuddy 的拒答兼容处理。
//
// 移植自上游 WorkBuddyRefusalPolicy.java。
//
// 背景：WorkBuddy 上游有一个很脆的校验 —— 遇到下面两种请求会直接
// 回 400「unapproved channel / illegal api invocation」：
//
//  1. system 里出现 "You are an AI agent powered by XXX" 这类身份声明，
//     且 "powered by" 前面缺逗号（上游按模式匹配，匹配不上就判非法）；
//  2. 某些场景下不接受 system role，只接受 user。
//
// 处理方式是**有界、无 I/O 的改写**：
//   - 只改 system / assistant 消息里的纯文本块；
//   - 遇到不认识的字段（signature、cache_control 以外的元数据）就放弃改写，
//     宁可让请求失败也不破坏结构；
//   - 只在上游明确回 400 + 那两个关键词时才尝试。
//
// 这个类**不做任何网络请求**，纯函数。

// refusalPattern 匹配上游的拒答文案。
var refusalPattern = regexp.MustCompile(`(?i)unapproved channel|illegal api invocation`)

// openerPattern 匹配「You are an/the XXX agent/assistant powered by ...」这类身份声明。
var openerPattern = regexp.MustCompile(`(?i)\b(You are (?:an?|the)\s[^\n.,]{0,60}?\b(?:agent|assistant))\s+(powered by|running on|running in|built on|based on)\b`)

// DefaultSystem 是上游用的默认 system 文案。
const DefaultSystem = "You are a helpful assistant."

// RefusalEligible 判断这个响应是否属于「可尝试修复」的拒答。
//
// 只认 400 + 那两个关键词 —— 其它状态码一律不碰，
// 因为改请求体的代价是可能破坏用户原意。
func RefusalEligible(status int, message string) bool {
	return status == 400 && message != "" && refusalPattern.MatchString(message)
}

// Proposal 是一次改写提议。
type Proposal struct {
	Body    map[string]any
	Changed bool
}

// commaInsert 在身份声明里补上缺失的逗号。
//
// 例：
//
//	"You are an AI agent powered by DeepSeek" → "You are an AI agent, powered by DeepSeek"
//
// 只在 "powered by" 紧邻的边界没有路径分隔符时才补，
// 避免破坏 URL 之类的文本。
func commaInsert(s string) string {
	matches := openerPattern.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var sb strings.Builder
	last := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		// 检查匹配点两侧的「整词」是否含路径分隔符。
		//
		// 关键：不能只看匹配点紧邻的字符 ——
		// "You are an agent powered by https://example.com/x" 里
		// "powered by" 后面紧跟空格，再后面才是 URL，
		// 只看紧邻字符会误判为安全，补了逗号就把 URL 切开了。
		// 所以要往两侧扩到空白边界，取整个词再判。
		left, right := start, end
		for left > 0 && !isSpaceByte(s[left-1]) {
			left--
		}
		for right < len(s) && !isSpaceByte(s[right]) {
			right++
		}
		// 再往外扩一个词：把 "powered by" 之后的下一个词也纳入检查
		rightEnd := right
		for rightEnd < len(s) && isSpaceByte(s[rightEnd]) {
			rightEnd++
		}
		for rightEnd < len(s) && !isSpaceByte(s[rightEnd]) {
			rightEnd++
		}
		edge := s[left:start] + s[end:rightEnd]
		if strings.ContainsAny(edge, `/\:`) {
			continue
		}
		sb.WriteString(s[last:start])
		// m[2],m[3] 是第一组（You are ... agent/assistant）
		// m[4],m[5] 是第二组（powered by 等）
		sb.WriteString(s[m[2]:m[3]])
		sb.WriteString(", ")
		sb.WriteString(s[m[4]:m[5]])
		last = end
	}
	if last == 0 {
		return s
	}
	sb.WriteString(s[last:])
	return sb.String()
}

// isSpaceByte 判断是否是空白。
func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// onlyKeys 判断对象是否只含允许的键。
func onlyKeys(obj map[string]any, allowed ...string) bool {
	for k := range obj {
		ok := false
		for _, a := range allowed {
			if a == k {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// ordinaryTextBlock 判断一个 content 块是否是「普通文本块」。
//
// 只接受 type=text + 字符串 text，以及合法的 cache_control。
// 其它（图片、tool_use、thinking 等）一律判否 —— 不动它们。
func ordinaryTextBlock(part map[string]any) bool {
	if !onlyKeys(part, "type", "text", "cache_control") {
		return false
	}
	if t, _ := part["type"].(string); t != "text" {
		return false
	}
	if _, ok := part["text"].(string); !ok {
		return false
	}
	raw, has := part["cache_control"]
	if !has {
		return true
	}
	cache, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	if !onlyKeys(cache, "type", "ttl") {
		return false
	}
	if t, _ := cache["type"].(string); t != "ephemeral" {
		return false
	}
	if ttl, has := cache["ttl"]; has {
		s, _ := ttl.(string)
		if s != "5m" && s != "1h" {
			return false
		}
	}
	return true
}

// CommaCandidate 尝试给身份声明补逗号。
//
// 只在上游回「可修复拒答」时才改；否则原样返回。
func CommaCandidate(status int, message string, source map[string]any) *Proposal {
	body := deepCopy(source)
	if !RefusalEligible(status, message) {
		return &Proposal{Body: body}
	}
	msgs, _ := body["messages"].([]any)
	if msgs == nil {
		return &Proposal{Body: body}
	}
	changed := false
	for _, it := range msgs {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if role != "system" && role != "assistant" {
			continue
		}
		// 带 signature 的消息不动：签了名就说明是上游给的结构，改了会失效
		if _, has := m["signature"]; has {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			t := commaInsert(c)
			if t != c {
				m["content"] = t
				changed = true
			}
		case []any:
			for _, pit := range c {
				p, ok := pit.(map[string]any)
				if !ok || !ordinaryTextBlock(p) {
					continue
				}
				old, _ := p["text"].(string)
				t := commaInsert(old)
				if t != old {
					p["text"] = t
					changed = true
				}
			}
		}
	}
	return &Proposal{Body: body, Changed: changed}
}

// SystemAsUserCandidate 尝试把 system 消息合并成 user 消息。
//
// 用于上游不接受 system role 的场景。只在显式开启且确实可修复时动手。
//
// 安全边界（照抄上游）：
//   - 每条要改的 system 消息只能有 role + content 两个键；
//   - content 必须能无损转成纯文本（只含普通文本块）；
//   - 空的 system 块拒绝（无法无损移动）；
//   - 如果只有一条默认 system 且没有中间 system，什么都不用做。
func SystemAsUserCandidate(status int, message string, source map[string]any, enabled bool) *Proposal {
	body := deepCopy(source)
	if !enabled || !RefusalEligible(status, message) {
		return &Proposal{Body: body}
	}
	msgs, _ := body["messages"].([]any)
	if msgs == nil {
		return &Proposal{Body: body}
	}

	// 数一下开头连续的 system 条数
	lead := 0
	for lead < len(msgs) {
		m, ok := msgs[lead].(map[string]any)
		if !ok {
			break
		}
		if role, _ := m["role"].(string); role != "system" {
			break
		}
		lead++
	}
	// 后面还有没有 system
	middle := false
	for i := lead; i < len(msgs); i++ {
		if m, ok := msgs[i].(map[string]any); ok {
			if role, _ := m["role"].(string); role == "system" {
				middle = true
			}
		}
	}
	if lead == 0 && !middle {
		return &Proposal{Body: body}
	}

	// 校验每一条 system 消息都能无损转文本
	for _, it := range msgs {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role != "system" {
			continue
		}
		if !onlyKeys(m, "role", "content") {
			// 含元数据，不动
			return &Proposal{Body: body}
		}
		if _, has := m["content"]; !has {
			return &Proposal{Body: body}
		}
		if _, ok := systemText(m["content"]); !ok {
			return &Proposal{Body: body}
		}
	}

	// 只有一条默认 system、且没有中间 system → 不需要改
	defaultOnly := lead == 1
	if defaultOnly {
		if m, ok := msgs[0].(map[string]any); ok {
			if s, _ := m["content"].(string); s != DefaultSystem {
				defaultOnly = false
			}
		}
	}
	if defaultOnly && !middle {
		return &Proposal{Body: body}
	}

	// 合并开头连续的 system 成一条 user
	var text strings.Builder
	for i := 0; i < lead; i++ {
		m := msgs[i].(map[string]any)
		value, ok := systemText(m["content"])
		if !ok || value == "" {
			return &Proposal{Body: body}
		}
		if i > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(value)
	}
	if text.Len() == 0 {
		return &Proposal{Body: body}
	}

	merged := map[string]any{"role": "user", "content": text.String()}
	rest := msgs[lead:]
	newMsgs := append([]any{merged}, rest...)
	body["messages"] = newMsgs
	return &Proposal{Body: body, Changed: true}
}

// systemText 把 system 的 content 无损转成纯文本。
//
// 返回 ok=false 表示含不支持的块（图片、元数据等），不能安全移动。
func systemText(content any) (string, bool) {
	if s, ok := content.(string); ok {
		return s, true
	}
	parts, ok := content.([]any)
	if !ok {
		return "", false
	}
	if len(parts) == 0 {
		return "", false
	}
	var sb strings.Builder
	for i, pit := range parts {
		p, ok := pit.(map[string]any)
		if !ok || !ordinaryTextBlock(p) {
			return "", false
		}
		value, _ := p["text"].(string)
		if value == "" {
			return "", false
		}
		if i > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(value)
	}
	return sb.String(), true
}

// deepCopy 深拷贝一个 JSON 对象。
//
// 用序列化往返而不是手写递归：保证不会漏字段，也不会带出共享引用。
func deepCopy(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	b, err := json.Marshal(src)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return map[string]any{}
	}
	return out
}
