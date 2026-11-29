package qoder

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// 客户端工具历史的严格校验。
//
// 移植自上游 QoderProtocol.validateClientHistory。
//
// 用途：在**任何通用规范化之前**校验客户端发来的原始历史。
// 通用规范化（AnthropicBridge.pairToolMessages）会「修」历史 ——
// 给没人回应的调用补一条「结果不可用」的凭据、丢掉重复的结果。
// 但那是替客户端说话。Qoder 要的是「客户端到底说了什么」。
//
// 所以这里先严格校验：工具调用与结果必须严格配对。
// 不配对就明确报错，而不是悄悄补一条假结果。
//
// 三种协议各有自己的配对语义：
//
//	chat       assistant.tool_calls[] ↔ tool.tool_call_id
//	messages   assistant.content[type=tool_use] ↔ user.content[type=tool_result]
//	responses  function_call ↔ function_call_output

// ErrInvalidClientHistory 表示客户端历史不合法。
var ErrInvalidClientHistory = errors.New("客户端工具历史不合法")

func historyError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidClientHistory, fmt.Sprintf(format, args...))
}

// validateRequired 校验一个必需的非空字符串。
func validateRequired(v any, label string) (string, error) {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", historyError("%s 是必需的", label)
	}
	return s, nil
}

// validateStrictArgs 校验工具参数是严格 JSON 对象。
func validateStrictArgs(v any) error {
	s, ok := v.(string)
	if !ok {
		return historyError("工具参数必须是严格的 JSON 对象")
	}
	if err := ValidateStrictJSONText(s); err != nil {
		return historyError("工具参数必须是严格的 JSON 对象")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(s), &obj); err != nil {
		return historyError("工具参数必须是严格的 JSON 对象")
	}
	return nil
}

// ValidateClientHistory 校验客户端发来的工具历史。
//
// protocol 取 "chat" / "messages" / "responses"。
func ValidateClientHistory(raw map[string]any, protocol string) error {
	if raw == nil || protocol == "" {
		return historyError("请求与协议都是必需的")
	}

	// max_tokens / max_completion_tokens 必须是正整数
	for _, key := range []string{"max_tokens", "max_completion_tokens"} {
		v, has := raw[key]
		if !has || v == nil {
			continue
		}
		n, ok := v.(float64)
		if !ok || n != float64(int64(n)) || int64(n) <= 0 {
			return historyError("%s 非法", key)
		}
	}

	pending := map[string]bool{} // 已发起、还没结果的调用 id
	seen := map[string]bool{}    // 出现过的调用 id

	addCall := func(v any) error {
		id, err := validateRequired(v, "工具调用 id")
		if err != nil {
			return err
		}
		if seen[id] {
			return historyError("工具调用 id 重复: %s", id)
		}
		seen[id] = true
		pending[id] = true
		return nil
	}
	answer := func(v any) error {
		id, err := validateRequired(v, "工具结果 id")
		if err != nil {
			return err
		}
		if !pending[id] {
			return historyError("工具结果没有对应的调用（或重复）: %s", id)
		}
		delete(pending, id)
		return nil
	}
	complete := func() error {
		if len(pending) > 0 {
			ids := make([]string, 0, len(pending))
			for id := range pending {
				ids = append(ids, id)
			}
			return historyError("工具调用缺少结果: %s", strings.Join(ids, ", "))
		}
		return nil
	}

	switch protocol {
	case "chat":
		msgs, ok := raw["messages"].([]any)
		if !ok {
			return historyError("messages 是必需的")
		}
		for i, mit := range msgs {
			m, ok := mit.(map[string]any)
			if !ok {
				return historyError("第 %d 条消息不是对象", i)
			}
			role, err := validateRequired(m["role"], "消息 role")
			if err != nil {
				return err
			}
			if role == "tool" {
				if name, has := m["name"]; has && name != nil {
					if _, ok := name.(string); !ok {
						return historyError("工具结果 name 非法")
					}
				}
				if err := answer(m["tool_call_id"]); err != nil {
					return err
				}
				continue
			}
			if err := complete(); err != nil {
				return err
			}
			calls, has := m["tool_calls"]
			if !has || calls == nil {
				continue
			}
			if role != "assistant" {
				return historyError("只有 assistant 消息可以带 tool_calls")
			}
			list, ok := calls.([]any)
			if !ok {
				return historyError("tool_calls 必须是数组")
			}
			for j, cit := range list {
				c, ok := cit.(map[string]any)
				if !ok {
					return historyError("第 %d 条消息的第 %d 个工具调用不是对象", i, j)
				}
				if t, _ := c["type"].(string); t != "function" {
					return historyError("工具调用 type 必须是 function")
				}
				fn, ok := c["function"].(map[string]any)
				if !ok {
					return historyError("工具调用缺少 function")
				}
				if _, err := validateRequired(fn["name"], "工具函数名"); err != nil {
					return err
				}
				if err := validateStrictArgs(fn["arguments"]); err != nil {
					return err
				}
				if err := addCall(c["id"]); err != nil {
					return err
				}
			}
		}

	case "messages":
		msgs, ok := raw["messages"].([]any)
		if !ok {
			return historyError("messages 是必需的")
		}
		for i, mit := range msgs {
			m, ok := mit.(map[string]any)
			if !ok {
				return historyError("第 %d 条消息不是对象", i)
			}
			role, err := validateRequired(m["role"], "消息 role")
			if err != nil {
				return err
			}
			content, _ := m["content"].([]any)
			hadPending := len(pending) > 0
			if hadPending && role != "user" {
				return historyError("工具调用后必须跟 user 消息")
			}
			for _, bit := range content {
				b, ok := bit.(map[string]any)
				if !ok {
					continue
				}
				switch t, _ := b["type"].(string); t {
				case "tool_use":
					if role != "assistant" || hadPending {
						return historyError("tool_use 只能在 assistant 消息里且不能嵌套")
					}
					if _, err := validateRequired(b["name"], "工具函数名"); err != nil {
						return err
					}
					input, ok := b["input"].(map[string]any)
					if !ok {
						return historyError("工具 input 必须是对象")
					}
					// input 也要能通过严格 JSON 校验（序列化后再验一次）
					if raw, err := json.Marshal(input); err == nil {
						if err := ValidateStrictJSONText(string(raw)); err != nil {
							return historyError("工具 input 不合法")
						}
					}
					if err := addCall(b["id"]); err != nil {
						return err
					}
				case "tool_result":
					if role != "user" {
						return historyError("tool_result 只能在 user 消息里")
					}
					if err := answer(b["tool_use_id"]); err != nil {
						return err
					}
				}
			}
			if hadPending {
				if err := complete(); err != nil {
					return err
				}
			}
		}

	case "responses":
		input, has := raw["input"]
		if !has {
			return historyError("input 是必需的")
		}
		if _, isStr := input.(string); isStr {
			return nil // 字符串形式的 input 没有工具历史
		}
		items, ok := input.([]any)
		if !ok {
			return historyError("input 非法")
		}
		answering := false
		for i, iit := range items {
			item, ok := iit.(map[string]any)
			if !ok {
				return historyError("第 %d 个 input 项不是对象", i)
			}
			switch t, _ := item["type"].(string); t {
			case "function_call":
				if answering {
					if err := complete(); err != nil {
						return err
					}
					answering = false
				}
				if _, err := validateRequired(item["name"], "工具函数名"); err != nil {
					return err
				}
				if err := validateStrictArgs(item["arguments"]); err != nil {
					return err
				}
				if err := addCall(item["call_id"]); err != nil {
					return err
				}
			case "function_call_output":
				answering = true
				if err := answer(item["call_id"]); err != nil {
					return err
				}
			default:
				if err := complete(); err != nil {
					return err
				}
				answering = false
			}
		}

	default:
		return historyError("不支持的协议: %s", protocol)
	}

	return complete()
}

// HasImages 判断请求里有没有图片。
func HasImages(request map[string]any) bool {
	if request == nil {
		return false
	}
	if msgs, ok := request["messages"].([]any); ok {
		for _, m := range msgs {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if content, ok := mm["content"].([]any); ok {
				for _, c := range content {
					if cm, ok := c.(map[string]any); ok {
						if t, _ := cm["type"].(string); t == "image_url" || t == "image" {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// SupportsImages 判断模型是否支持视觉。
func SupportsImages(modelMeta map[string]any) bool {
	if modelMeta == nil {
		return false
	}
	v, ok := modelMeta["is_vl"].(bool)
	return ok && v
}
