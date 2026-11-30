package gateway

import (
	"encoding/json"
	"fmt"

	"allin/internal/provider"
)

// validateLastAssistantToolCalls 校验请求体里最后一条 assistant 的 tool_calls。
//
// 为什么只校验最后一条：历史里更早的调用上游不会重新校验，
// 我们拦下来只会误伤（客户端可能保留了上游当时接受过的旧结构）。
// 最后一个 assistant 的调用是「马上要发出去让上游接续」的那个，
// 结构不对上游必然拒，且给出的错误极难定位。
//
// 只校验不改写（对齐上游 ToolContract 的核心原则）：
// 改写 tool id 会让上游 tool_call_id 对不上、整条工具链断掉；
// 「补齐」参数等于替模型编造输入，可能触发真实副作用。
func validateLastAssistantToolCalls(body []byte) error {
	var root struct {
		Messages []struct {
			Role      string          `json:"role"`
			ToolCalls json.RawMessage `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		// 结构不是 Chat 格式（比如 Anthropic 的 content blocks）就跳过，
		// 不能因为「这不是我认识的形状」拒掉合法请求。
		return nil
	}
	for i := len(root.Messages) - 1; i >= 0; i-- {
		m := root.Messages[i]
		if m.Role != "assistant" {
			continue
		}
		if len(m.ToolCalls) == 0 || string(m.ToolCalls) == "null" {
			return nil
		}
		var calls []any
		if err := json.Unmarshal(m.ToolCalls, &calls); err != nil {
			return fmt.Errorf("tool_calls 不是数组: %w", err)
		}
		if err := provider.ValidateToolCalls(calls); err != nil {
			return err
		}
		return nil
	}
	return nil
}
