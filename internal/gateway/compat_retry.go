package gateway

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// 协议兼容重试：对齐上游 PrefillCompat / AnthropicShapesPolicy（1.3.0-test 新增）。
//
// 两类都是「明确错误文案 → 改写请求体 → 同账号原地上限一次重发」，
// 与已有的 thinking 签名失效 / 可修复拒答共享同一套范式。
//
//  1. assistant prefill 被拒：非 Anthropic 原生客户端以纯 assistant 消息结尾时，
//     补一条最小 user 轮（Continue. / compact 场景写摘要）再发。
//     原生 /v1/messages 客户端的 prefill 让它自己处理，不代猜。
//  2. messages[i].role == "system" 被拒：把内联 system 消息折叠到顶层 system 字段再发。
//
// 只认 400 / 422；其它状态码一律不动。错误体解析失败（畸形 envelope / HTML）视为证据不足，放弃。
const (
	prefillContinueText = "Continue."
	prefillCompactText  = "Write the summary of the conversation above that the system prompt asks for."
)

var (
	prefillRefusalRe = regexp.MustCompile(`(?i)does not support (assistant message )?prefill|requests ending with a model turn are not supported`)
	compactHintRe    = regexp.MustCompile(`(?i)\b(compact|compacting|summariz|summary of the conversation)\b`)
	// \bmessages.N.role / messages[N].role / messages.N: / messages[N]:
	indexedMessageRe = regexp.MustCompile(`\bmessages(\.(\d+)|\[(\d+)\])(\.role\b|:)`)
)

// extractErrorText 从上游错误体里提取可判读文本。
// JSON 只认 error(string) / error.message / message / msg；
// HTML 与数组开头视为证据不足返回空。
func extractErrorText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "<") || strings.HasPrefix(trimmed, "[") {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) != nil {
			return ""
		}
		if s, ok := obj["error"].(string); ok {
			return s
		}
		if errObj, ok := obj["error"].(map[string]any); ok {
			if s, ok := errObj["message"].(string); ok {
				return s
			}
		}
		if s, ok := obj["message"].(string); ok {
			return s
		}
		if s, ok := obj["msg"].(string); ok {
			return s
		}
		return ""
	}
	return trimmed
}

func isPrefillRefusal(status int, errBody string) bool {
	if status != 400 && status != 422 {
		return false
	}
	return prefillRefusalRe.MatchString(extractErrorText(errBody))
}

// TryCompatRewrite 统一入口。返回改写后的请求体和原因；nil 表示不适用。
// nativeAnthropic 为 true 时跳过 prefill 补全（原生客户端自己负责 prefill）。
func TryCompatRewrite(body []byte, status int, errBody string, nativeAnthropic bool) ([]byte, string) {
	if status != 400 && status != 422 {
		return nil, ""
	}
	text := extractErrorText(errBody)
	if out := appendContinueIfRefused(body, status, text, nativeAnthropic); out != nil {
		return out, "补 user 轮绕过 assistant prefill 拒绝"
	}
	if out := collapseSystemOnRefusal(body, text); out != nil {
		return out, "折叠内联 system 到顶层"
	}
	return nil, ""
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func stringify(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// ---------- assistant prefill ----------

func appendContinueIfRefused(body []byte, status int, errText string, nativeAnthropic bool) []byte {
	if nativeAnthropic || !isPrefillRefusal(status, errText) {
		return nil
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return nil
	}
	// Responses 协议：input 数组
	if input, ok := payload["input"].([]any); ok {
		return appendResponsesContinue(payload, input, errText)
	}
	// Chat / 转译 Anthropic：messages 数组
	if msgs, ok := payload["messages"].([]any); ok {
		return appendMessagesContinue(payload, msgs, errText)
	}
	return nil
}

func appendMessagesContinue(payload map[string]any, msgs []any, errText string) []byte {
	if len(msgs) == 0 {
		return nil
	}
	last := asMap(msgs[len(msgs)-1])
	if last == nil || last["role"] != "assistant" || !isTextPrefill(last) {
		return nil
	}
	text := prefillContinueText
	if isCompactingMessages(payload) {
		text = prefillCompactText
	}
	next := cloneMap(payload)
	newMsgs := make([]any, 0, len(msgs)+1)
	newMsgs = append(newMsgs, msgs...)
	newMsgs = append(newMsgs, map[string]any{"role": "user", "content": text})
	next["messages"] = newMsgs
	out, err := json.Marshal(next)
	if err != nil {
		return nil
	}
	return out
}

func appendResponsesContinue(payload map[string]any, input []any, errText string) []byte {
	if len(input) == 0 {
		return nil
	}
	last := asMap(input[len(input)-1])
	if last == nil {
		return nil
	}
	if t, ok := last["type"].(string); ok && t != "" && t != "message" {
		return nil
	}
	if last["role"] != "assistant" || !isTextPrefill(last) {
		return nil
	}
	text := prefillContinueText
	if isCompactingResponses(payload) {
		text = prefillCompactText
	}
	next := cloneMap(payload)
	newInput := make([]any, 0, len(input)+1)
	newInput = append(newInput, input...)
	newInput = append(newInput, map[string]any{
		"type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_text", "text": text}},
	})
	next["input"] = newInput
	out, err := json.Marshal(next)
	if err != nil {
		return nil
	}
	return out
}

// isTextPrefill 判断末尾 assistant 是否是「纯文本预填充」：
// 带 tool_calls / function_call 的不算；content 必须是非空字符串或全 text 类块。
func isTextPrefill(msg map[string]any) bool {
	if calls, ok := msg["tool_calls"].([]any); ok && len(calls) > 0 {
		return false
	}
	if v, ok := msg["function_call"]; ok && v != nil {
		return false
	}
	content := msg["content"]
	if s, ok := content.(string); ok {
		return strings.TrimSpace(s) != ""
	}
	blocks, ok := content.([]any)
	if !ok || len(blocks) == 0 {
		return false
	}
	for _, b := range blocks {
		bm := asMap(b)
		if bm == nil {
			return false
		}
		t, _ := bm["type"].(string)
		if t != "text" && t != "output_text" && t != "input_text" {
			return false
		}
		if _, ok := bm["text"].(string); !ok {
			return false
		}
	}
	return true
}

func isCompactingMessages(payload map[string]any) bool {
	if sys, ok := payload["system"]; ok && compactHintRe.MatchString(stringify(sys)) {
		return true
	}
	for _, m := range asSlice(payload["messages"]) {
		mm := asMap(m)
		if mm != nil && mm["role"] == "system" && compactHintRe.MatchString(stringify(mm["content"])) {
			return true
		}
	}
	return false
}

func isCompactingResponses(payload map[string]any) bool {
	if inst, ok := payload["instructions"]; ok && compactHintRe.MatchString(stringify(inst)) {
		return true
	}
	for _, it := range asSlice(payload["input"]) {
		im := asMap(it)
		if im == nil {
			continue
		}
		role, _ := im["role"].(string)
		if (role == "system" || role == "developer") && compactHintRe.MatchString(stringify(im["content"])) {
			return true
		}
	}
	return false
}

// ---------- messages[i].role == "system" 折叠 ----------

func collapseSystemOnRefusal(body []byte, errText string) []byte {
	var anth map[string]any
	if json.Unmarshal(body, &anth) != nil {
		return nil
	}
	msgs := asSlice(anth["messages"])
	if len(msgs) == 0 {
		return nil
	}
	idx := refusedMessageIndex(errText)
	if idx == nil || *idx < 0 || *idx >= len(msgs) {
		return nil
	}
	bad := asMap(msgs[*idx])
	if bad == nil || bad["role"] != "system" {
		return nil
	}
	// 顶层 system 只能是 string / 数组 / 缺失；其它类型放弃，避免覆盖用户结构。
	if sys, ok := anth["system"]; ok && sys != nil {
		switch sys.(type) {
		case string, []any:
		default:
			return nil
		}
	}

	folded := []map[string]any{}
	kept := make([]any, 0, len(msgs))
	for _, m := range msgs {
		mm := asMap(m)
		if mm == nil {
			return nil
		}
		if mm["role"] == "system" {
			blocks, ok := collectSystemContent(mm["content"])
			if !ok {
				return nil
			}
			folded = append(folded, blocks...)
			continue
		}
		kept = append(kept, m)
	}
	if len(kept) == 0 {
		return nil
	}

	next := cloneMap(anth)
	next["messages"] = kept
	mergeTopSystem(next, folded)
	out, err := json.Marshal(next)
	if err != nil {
		return nil
	}
	return out
}

func refusedMessageIndex(errText string) *int {
	m := indexedMessageRe.FindStringSubmatch(errText)
	if m == nil {
		return nil
	}
	num := m[2]
	if num == "" {
		num = m[3]
	}
	if num == "" {
		return nil
	}
	n, err := strconv.Atoi(num)
	if err != nil {
		return nil
	}
	return &n
}

func collectSystemContent(content any) ([]map[string]any, bool) {
	if s, ok := content.(string); ok {
		if strings.TrimSpace(s) == "" {
			return nil, true
		}
		return []map[string]any{{"type": "text", "text": s}}, true
	}
	arr, ok := content.([]any)
	if !ok {
		return nil, false
	}
	out := make([]map[string]any, 0, len(arr))
	for _, b := range arr {
		bm := asMap(b)
		if bm == nil || bm["type"] != "text" {
			return nil, false
		}
		if _, ok := bm["text"].(string); ok {
			out = append(out, bm)
		} else {
			return nil, false
		}
	}
	return out, true
}

func mergeTopSystem(body map[string]any, blocks []map[string]any) {
	if len(blocks) == 0 {
		return
	}
	existing := body["system"]
	plainOnly := true
	if _, ok := existing.([]any); ok {
		plainOnly = false
	}
	if plainOnly {
		for _, b := range blocks {
			if b["type"] != "text" || len(b) != 2 {
				plainOnly = false
				break
			}
		}
	}
	if plainOnly {
		var sb strings.Builder
		if s, ok := existing.(string); ok && s != "" {
			sb.WriteString(s)
		}
		for _, b := range blocks {
			t, _ := b["text"].(string)
			if t == "" {
				continue
			}
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(t)
		}
		if sb.Len() > 0 {
			body["system"] = sb.String()
		}
		return
	}
	sysArr := make([]any, 0, len(blocks)+2)
	if s, ok := existing.(string); ok && s != "" {
		sysArr = append(sysArr, map[string]any{"type": "text", "text": s})
	} else if arr, ok := existing.([]any); ok {
		sysArr = append(sysArr, arr...)
	}
	for _, b := range blocks {
		sysArr = append(sysArr, b)
	}
	if len(sysArr) > 0 {
		body["system"] = sysArr
	}
}

// 供接线处做相等判断用（bytes.Equal），避免误判空改写。
func compatBodyChanged(a, b []byte) bool { return !bytes.Equal(a, b) }
