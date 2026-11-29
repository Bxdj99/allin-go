package workbuddy

import "testing"

// 简单字符串内容。
func TestInputLengthString(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": "hello"},
	}
	if got := InputLength(msgs); got != 5 {
		t.Errorf("应为 5，实际 %d", got)
	}
}

// 多模态块只算 text。
func TestInputLengthBlocks(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "hello"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x"}},
			map[string]any{"type": "text", "text": "world"},
		}},
	}
	if got := InputLength(msgs); got != 10 {
		t.Errorf("应为 10，实际 %d", got)
	}
}

// 取最后一条真正的 user 消息。
func TestInputLengthTakesLast(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "reply"},
		map[string]any{"role": "user", "content": "second"},
	}
	if got := InputLength(msgs); got != 6 {
		t.Errorf("应取最后一条（6），实际 %d", got)
	}
}

// 关键：工具结果伪装的 user 消息要跳过。
func TestInputLengthSkipsToolResult(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": "real question"},
		map[string]any{"role": "assistant", "content": ""},
		map[string]any{"role": "tool", "content": "tool result"},
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "content": "ok"},
		}},
	}
	// 最后那条 user 是 tool_result，应该跳过并回到第一条
	if got := InputLength(msgs); got != 13 {
		t.Errorf("应回到真实问题（13），实际 %d", got)
	}
}

// 关键：前面是带 tool_calls 的 assistant 时跳过。
func TestInputLengthSkipsAfterToolCalls(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": "real input"},
		map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{"id": "c1"},
		}},
		map[string]any{"role": "user", "content": "这是工具链的一部分"},
	}
	// 最后那条 user 前面是带 tool_calls 的 assistant → 跳过
	if got := InputLength(msgs); got != 10 {
		t.Errorf("应回到真实输入（10），实际 %d", got)
	}
}

// 跳过连续的 system。
func TestInputLengthSkipsSystem(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "user", "content": "real"},
		map[string]any{"role": "system", "content": "sys1"},
		map[string]any{"role": "system", "content": "sys2"},
		map[string]any{"role": "user", "content": "question"},
	}
	// 最后那条 user 前面跳过 system 后是 user → 算它
	if got := InputLength(msgs); got != 8 {
		t.Errorf("应为 8，实际 %d", got)
	}
}

// 空消息返回 0。
func TestInputLengthEmpty(t *testing.T) {
	if got := InputLength(nil); got != 0 {
		t.Errorf("nil 应返回 0，实际 %d", got)
	}
	if got := InputLength([]any{}); got != 0 {
		t.Errorf("空数组应返回 0，实际 %d", got)
	}
	// 只有 assistant
	msgs := []any{map[string]any{"role": "assistant", "content": "x"}}
	if got := InputLength(msgs); got != 0 {
		t.Errorf("没有 user 应返回 0，实际 %d", got)
	}
}

// DisplayName 映射。
func TestDisplayName(t *testing.T) {
	cases := map[string]string{
		"gpt-5.5":       "GPT-5.5",
		"glm-5.3":       "GLM-5.3",
		"kimi-k3":       "Kimi-K3",
		"minimax-m3":    "MiniMax-M3",
		"unknown-model": "unknown-model",
		"":              "",
	}
	for in, want := range cases {
		if got := DisplayName(in); got != want {
			t.Errorf("%q 应为 %q，实际 %q", in, want, got)
		}
	}
}
