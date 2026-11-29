package workbuddy

import "strings"

// WorkBuddy 的成长任务输入长度计算。
//
// 移植自上游 WorkBuddyGrowth.java。
//
// 用途：WorkBuddy 的成长任务按「用户输入长度」计数。
// 但如果把工具结果也算进去，一次工具调用就能刷满额度 ——
// 所以要**跳过工具相关的消息**，只算用户真正打的字。
//
// 规则（照抄上游）：
//  1. 从后往前找最后一条「真正的」user 消息：
//     跳过 role=user 但内容是 tool_result 的（那是工具结果伪装成 user）
//  2. 看它前面一条（跳过连续的 system）：
//     如果前面是 tool 消息、或含 tool_result、或是带 tool_calls 的 assistant，
//     说明这条 user 消息是工具链的一部分，跳过
//  3. 找到真正的 user 消息后，算它的文本长度
//     （content 是字符串就取长度；是多模态块就只累加 type=text 的）

// hasBlockOfType 判断消息内容里有没有指定类型的块。
func hasBlockOfType(m map[string]any, typ string) bool {
	if m == nil {
		return false
	}
	content, ok := m["content"].([]any)
	if !ok {
		return false
	}
	for _, cit := range content {
		if part, ok := cit.(map[string]any); ok {
			if t, _ := part["type"].(string); t == typ {
				return true
			}
		}
	}
	return false
}

// msgRole 取消息的 role。
func msgRole(m map[string]any) string {
	if m == nil {
		return ""
	}
	r, _ := m["role"].(string)
	return r
}

// InputLength 计算真正的用户输入长度。
//
// 跳过工具链上的消息，只算用户实际打的字。
func InputLength(messages []any) int {
	for i := len(messages) - 1; i >= 0; i-- {
		m, ok := messages[i].(map[string]any)
		if !ok {
			continue
		}
		// 只看 user 消息，且不能是工具结果
		if msgRole(m) != "user" || hasBlockOfType(m, "tool_result") {
			continue
		}
		// 往前跳过连续的 system
		j := i - 1
		for j >= 0 {
			prev, ok := messages[j].(map[string]any)
			if !ok || msgRole(prev) != "system" {
				break
			}
			j--
		}
		var prev map[string]any
		if j >= 0 {
			prev, _ = messages[j].(map[string]any)
		}
		// 前面是工具链的一部分 → 这条 user 消息也不算真正的输入
		if prev != nil {
			role := msgRole(prev)
			if role == "tool" || hasBlockOfType(prev, "tool_result") {
				continue
			}
			if role == "assistant" {
				if calls, ok := prev["tool_calls"].([]any); ok && len(calls) > 0 {
					continue
				}
				if hasBlockOfType(prev, "tool_use") {
					continue
				}
			}
		}
		// 找到真正的 user 消息，算长度
		switch c := m["content"].(type) {
		case string:
			return len(c)
		case []any:
			n := 0
			for _, pit := range c {
				part, ok := pit.(map[string]any)
				if !ok {
					continue
				}
				t, _ := part["type"].(string)
				if t == "" {
					t = "text"
				}
				if t != "text" {
					continue
				}
				if s, ok := part["text"].(string); ok {
					n += len(s)
				}
			}
			return n
		}
		return 0
	}
	return 0
}

// modelDisplayNames 是模型 id 到显示名的映射。
var modelDisplayNames = map[string]string{
	"default-model":    "Default",
	"fast-model":       "Fast",
	"balanced-model":   "Balanced",
	"primary-model":    "Primary",
	"deep-model":       "Deep",
	"gpt-5.5":          "GPT-5.5",
	"gpt-5.4":          "GPT-5.4",
	"gpt-5.3-codex":    "GPT-5.3-Codex",
	"gemini-3.1-pro":   "Gemini-3.1-Pro",
	"gemini-3.5-flash": "Gemini-3.5-Flash",
	"glm-5.3":          "GLM-5.3",
	"glm-5.2":          "GLM-5.2",
	"hy3":              "Hy3",
	"kimi-k3":          "Kimi-K3",
	"kimi-k2.6":        "Kimi-K2.6",
	"minimax-m3":       "MiniMax-M3",
}

// DisplayName 返回模型的显示名。
//
// 未知模型原样返回。
func DisplayName(model string) string {
	if name, ok := modelDisplayNames[strings.TrimSpace(model)]; ok {
		return name
	}
	return model
}
