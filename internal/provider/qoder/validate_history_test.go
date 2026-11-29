package qoder

import (
	"errors"
	"testing"
)

func chatMsg(role string, extra map[string]any) map[string]any {
	m := map[string]any{"role": role, "content": "x"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// 无工具调用的历史要通过。
func TestValidateHistoryNoTools(t *testing.T) {
	for _, proto := range []string{"chat", "messages", "responses"} {
		var raw map[string]any
		switch proto {
		case "chat", "messages":
			raw = map[string]any{"messages": []any{chatMsg("user", nil)}}
		case "responses":
			raw = map[string]any{"input": "hello"}
		}
		if err := ValidateClientHistory(raw, proto); err != nil {
			t.Errorf("%s 无工具历史应通过，实际 %v", proto, err)
		}
	}
}

// chat：配对的工具调用与结果要通过。
func TestValidateHistoryChatPaired(t *testing.T) {
	raw := map[string]any{
		"messages": []any{
			chatMsg("user", nil),
			chatMsg("assistant", map[string]any{
				"tool_calls": []any{
					map[string]any{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "search",
							"arguments": `{"q":"x"}`,
						},
					},
				},
			}),
			chatMsg("tool", map[string]any{"tool_call_id": "call_1"}),
		},
	}
	if err := ValidateClientHistory(raw, "chat"); err != nil {
		t.Errorf("配对历史应通过，实际 %v", err)
	}
}

// chat：缺结果的调用要报错。
func TestValidateHistoryChatMissingResult(t *testing.T) {
	raw := map[string]any{
		"messages": []any{
			chatMsg("assistant", map[string]any{
				"tool_calls": []any{
					map[string]any{
						"id": "call_1", "type": "function",
						"function": map[string]any{"name": "f", "arguments": `{}`},
					},
				},
			}),
			chatMsg("user", nil),
		},
	}
	if err := ValidateClientHistory(raw, "chat"); !errors.Is(err, ErrInvalidClientHistory) {
		t.Errorf("缺结果应报错，实际 %v", err)
	}
}

// chat：多余的结果要报错。
func TestValidateHistoryChatUnexpectedResult(t *testing.T) {
	raw := map[string]any{
		"messages": []any{
			chatMsg("tool", map[string]any{"tool_call_id": "call_unknown"}),
		},
	}
	if err := ValidateClientHistory(raw, "chat"); !errors.Is(err, ErrInvalidClientHistory) {
		t.Errorf("多余结果应报错，实际 %v", err)
	}
}

// chat：重复调用 id 要报错。
func TestValidateHistoryChatDuplicateCallID(t *testing.T) {
	raw := map[string]any{
		"messages": []any{
			chatMsg("assistant", map[string]any{
				"tool_calls": []any{
					map[string]any{"id": "call_1", "type": "function",
						"function": map[string]any{"name": "f", "arguments": `{}`}},
					map[string]any{"id": "call_1", "type": "function",
						"function": map[string]any{"name": "g", "arguments": `{}`}},
				},
			}),
		},
	}
	if err := ValidateClientHistory(raw, "chat"); !errors.Is(err, ErrInvalidClientHistory) {
		t.Errorf("重复 id 应报错，实际 %v", err)
	}
}

// chat：工具参数不是严格 JSON 要报错。
func TestValidateHistoryChatBadArgs(t *testing.T) {
	for _, args := range []string{`not json`, `{a:1}`, `{"a":1,"a":2}`, ``} {
		raw := map[string]any{
			"messages": []any{
				chatMsg("assistant", map[string]any{
					"tool_calls": []any{
						map[string]any{"id": "c1", "type": "function",
							"function": map[string]any{"name": "f", "arguments": args}},
					},
				}),
			},
		}
		if err := ValidateClientHistory(raw, "chat"); !errors.Is(err, ErrInvalidClientHistory) {
			t.Errorf("参数 %q 应报错，实际 %v", args, err)
		}
	}
}

// chat：非 assistant 带 tool_calls 要报错。
func TestValidateHistoryChatWrongRole(t *testing.T) {
	raw := map[string]any{
		"messages": []any{
			chatMsg("user", map[string]any{
				"tool_calls": []any{
					map[string]any{"id": "c1", "type": "function",
						"function": map[string]any{"name": "f", "arguments": `{}`}},
				},
			}),
		},
	}
	if err := ValidateClientHistory(raw, "chat"); !errors.Is(err, ErrInvalidClientHistory) {
		t.Errorf("user 带 tool_calls 应报错，实际 %v", err)
	}
}

// messages：配对的 tool_use / tool_result 要通过。
func TestValidateHistoryMessagesPaired(t *testing.T) {
	raw := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "hi"},
			}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "f", "input": map[string]any{"a": 1}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": "ok"},
			}},
		},
	}
	if err := ValidateClientHistory(raw, "messages"); err != nil {
		t.Errorf("配对历史应通过，实际 %v", err)
	}
}

// messages：tool_result 必须在 user 消息里。
func TestValidateHistoryMessagesWrongRole(t *testing.T) {
	raw := map[string]any{
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "x"},
			}},
		},
	}
	if err := ValidateClientHistory(raw, "messages"); !errors.Is(err, ErrInvalidClientHistory) {
		t.Errorf("assistant 带 tool_result 应报错，实际 %v", err)
	}
}

// responses：配对的 function_call / output 要通过。
func TestValidateHistoryResponsesPaired(t *testing.T) {
	raw := map[string]any{
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "hi"},
			map[string]any{"type": "function_call", "call_id": "c1", "name": "f", "arguments": `{}`},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "ok"},
		},
	}
	if err := ValidateClientHistory(raw, "responses"); err != nil {
		t.Errorf("配对历史应通过，实际 %v", err)
	}
}

// responses：字符串 input 直接通过。
func TestValidateHistoryResponsesStringInput(t *testing.T) {
	if err := ValidateClientHistory(map[string]any{"input": "hello"}, "responses"); err != nil {
		t.Errorf("字符串 input 应通过，实际 %v", err)
	}
}

// max_tokens 必须是正整数。
func TestValidateHistoryMaxTokens(t *testing.T) {
	bad := []any{float64(0), float64(-1), 1.5, "100"}
	for _, v := range bad {
		raw := map[string]any{
			"messages":   []any{chatMsg("user", nil)},
			"max_tokens": v,
		}
		if err := ValidateClientHistory(raw, "chat"); !errors.Is(err, ErrInvalidClientHistory) {
			t.Errorf("max_tokens=%v 应报错，实际 %v", v, err)
		}
	}
	// 正整数通过
	raw := map[string]any{
		"messages":   []any{chatMsg("user", nil)},
		"max_tokens": float64(1000),
	}
	if err := ValidateClientHistory(raw, "chat"); err != nil {
		t.Errorf("正整数应通过，实际 %v", err)
	}
}

// 不支持的协议要报错。
func TestValidateHistoryUnknownProtocol(t *testing.T) {
	if err := ValidateClientHistory(map[string]any{}, "unknown"); !errors.Is(err, ErrInvalidClientHistory) {
		t.Error("未知协议应报错")
	}
}

// HasImages 判断。
func TestHasImages(t *testing.T) {
	withImage := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x"}},
			}},
		},
	}
	if !HasImages(withImage) {
		t.Error("应检测到图片")
	}
	noImage := map[string]any{
		"messages": []any{chatMsg("user", nil)},
	}
	if HasImages(noImage) {
		t.Error("不该检测到图片")
	}
	if HasImages(nil) {
		t.Error("nil 不该检测到图片")
	}
}

// SupportsImages 判断。
func TestSupportsImages(t *testing.T) {
	if !SupportsImages(map[string]any{"is_vl": true}) {
		t.Error("is_vl=true 应支持")
	}
	if SupportsImages(map[string]any{"is_vl": false}) {
		t.Error("is_vl=false 不该支持")
	}
	if SupportsImages(nil) {
		t.Error("nil 不该支持")
	}
}
