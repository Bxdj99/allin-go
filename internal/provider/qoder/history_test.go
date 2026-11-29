package qoder

import (
	"strings"
	"testing"
)

// CallID 必须稳定：同样输入每次得到同样 id。
func TestCallIDStable(t *testing.T) {
	call := map[string]any{
		"function": map[string]any{
			"name":      "search",
			"arguments": `{"q":"test"}`,
		},
	}
	id1 := CallID(0, 0, call)
	id2 := CallID(0, 0, call)
	if id1 != id2 {
		t.Errorf("同样输入应得同样 id: %q vs %q", id1, id2)
	}
	if !strings.HasPrefix(id1, "call_") {
		t.Errorf("应以 call_ 开头，实际 %q", id1)
	}
	if len(id1) != len("call_")+32 {
		t.Errorf("长度应为 5+32，实际 %d: %q", len(id1), id1)
	}
}

// 不同下标/名称/参数要得到不同 id。
func TestCallIDDistinct(t *testing.T) {
	call := map[string]any{
		"function": map[string]any{"name": "search", "arguments": `{"q":"a"}`},
	}
	base := CallID(0, 0, call)

	if CallID(1, 0, call) == base {
		t.Error("消息下标不同应得不同 id")
	}
	if CallID(0, 1, call) == base {
		t.Error("调用下标不同应得不同 id")
	}

	other := map[string]any{
		"function": map[string]any{"name": "other", "arguments": `{"q":"a"}`},
	}
	if CallID(0, 0, other) == base {
		t.Error("名称不同应得不同 id")
	}

	otherArgs := map[string]any{
		"function": map[string]any{"name": "search", "arguments": `{"q":"b"}`},
	}
	if CallID(0, 0, otherArgs) == base {
		t.Error("参数不同应得不同 id")
	}
}

// arguments 是对象时也要能处理。
func TestCallIDObjectArgs(t *testing.T) {
	call := map[string]any{
		"function": map[string]any{
			"name":      "search",
			"arguments": map[string]any{"q": "test"},
		},
	}
	id := CallID(0, 0, call)
	if !strings.HasPrefix(id, "call_") {
		t.Errorf("应生成 id，实际 %q", id)
	}
}

// 缺 function 时用空名 + {}。
func TestCallIDMissingFunction(t *testing.T) {
	call := map[string]any{}
	id := CallID(0, 0, call)
	if !strings.HasPrefix(id, "call_") {
		t.Errorf("应生成 id，实际 %q", id)
	}
}

// 修复：丢 id 的调用要补上。
func TestRepairHistoryAddsID(t *testing.T) {
	msgs := []any{
		map[string]any{
			"role": "assistant",
			"tool_calls": []any{
				map[string]any{
					"function": map[string]any{"name": "search", "arguments": `{"q":"x"}`},
				},
			},
		},
	}
	out, err := RepairHistory(msgs)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	call := out[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if id, _ := call["id"].(string); id == "" {
		t.Error("应补上 id")
	}
}

// 已有 id 的不动。
func TestRepairHistoryKeepsExistingID(t *testing.T) {
	msgs := []any{
		map[string]any{
			"role": "assistant",
			"tool_calls": []any{
				map[string]any{
					"id":       "call_existing",
					"function": map[string]any{"name": "search", "arguments": `{}`},
				},
			},
		},
	}
	out, _ := RepairHistory(msgs)
	call := out[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if call["id"] != "call_existing" {
		t.Errorf("不该改动已有 id，实际 %v", call["id"])
	}
}

// 空白 id 等同于没有 id。
func TestRepairHistoryBlankID(t *testing.T) {
	msgs := []any{
		map[string]any{
			"role": "assistant",
			"tool_calls": []any{
				map[string]any{
					"id":       "   ",
					"function": map[string]any{"name": "search", "arguments": `{}`},
				},
			},
		},
	}
	out, err := RepairHistory(msgs)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	call := out[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	id, _ := call["id"].(string)
	if strings.TrimSpace(id) == "" {
		t.Error("空白 id 应被替换")
	}
}

// 关键：其它内容一个字节都不动。
func TestRepairHistoryPreservesEverythingElse(t *testing.T) {
	msgs := []any{
		map[string]any{
			"role":    "system",
			"content": "系统提示",
		},
		map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "text", "text": "看图"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x"}},
			},
		},
		map[string]any{
			"role":              "assistant",
			"content":           "回复",
			"reasoning_content": "思考",
			"tool_calls": []any{
				map[string]any{
					"function": map[string]any{"name": "f", "arguments": `{}`},
				},
			},
		},
		map[string]any{
			"role":         "tool",
			"tool_call_id": "call_x",
			"content":      "结果",
		},
	}
	out, err := RepairHistory(msgs)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if len(out) != 4 {
		t.Fatalf("消息数不该变，实际 %d", len(out))
	}
	// 顺序保持
	roles := []string{"system", "user", "assistant", "tool"}
	for i, want := range roles {
		if got := out[i].(map[string]any)["role"]; got != want {
			t.Errorf("第 %d 条 role 应为 %s，实际 %v", i, want, got)
		}
	}
	// reasoning_content 保持
	if out[2].(map[string]any)["reasoning_content"] != "思考" {
		t.Error("reasoning_content 应保持")
	}
	// 图片块保持
	parts := out[1].(map[string]any)["content"].([]any)
	if len(parts) != 2 {
		t.Errorf("图片块应保持 2 个，实际 %d", len(parts))
	}
}

// 关键：不修改入参（返回深拷贝）。
func TestRepairHistoryDoesNotMutate(t *testing.T) {
	original := []any{
		map[string]any{
			"role": "assistant",
			"tool_calls": []any{
				map[string]any{
					"function": map[string]any{"name": "f", "arguments": `{}`},
				},
			},
		},
	}
	_, err := RepairHistory(original)
	if err != nil {
		t.Fatal(err)
	}
	// 原对象不该被改
	call := original[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if _, has := call["id"]; has {
		t.Error("不该修改入参")
	}
}

// 形状不对要报错。
func TestRepairHistoryShapeErrors(t *testing.T) {
	cases := []struct {
		name string
		msgs []any
	}{
		{"nil", nil},
		{"非对象", []any{"string"}},
		{"缺 role", []any{map[string]any{"content": "x"}}},
		{"role 空", []any{map[string]any{"role": "  "}}},
		{"tool_calls 非数组", []any{map[string]any{"role": "assistant", "tool_calls": "x"}}},
		{"tool_calls 项非对象", []any{map[string]any{"role": "assistant", "tool_calls": []any{"x"}}}},
	}
	for _, c := range cases {
		if _, err := RepairHistory(c.msgs); err == nil {
			t.Errorf("%s 应报错", c.name)
		}
	}
}

// HistoryRepairable 判断。
func TestHistoryRepairable(t *testing.T) {
	ok := []any{
		map[string]any{
			"role": "assistant",
			"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "f", "arguments": `{}`}},
			},
		},
	}
	if !HistoryRepairable(ok) {
		t.Error("可修的历史应返回 true")
	}
	if HistoryRepairable(nil) {
		t.Error("nil 应返回 false")
	}
	if HistoryRepairable([]any{"bad"}) {
		t.Error("形状错误应返回 false")
	}
}

// 补 id 后同一条消息两次修复结果一致（幂等）。
func TestRepairHistoryIdempotent(t *testing.T) {
	msgs := []any{
		map[string]any{
			"role": "assistant",
			"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "f", "arguments": `{"a":1}`}},
			},
		},
	}
	out1, _ := RepairHistory(msgs)
	out2, _ := RepairHistory(out1)
	id1 := out1[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["id"]
	id2 := out2[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["id"]
	if id1 != id2 {
		t.Errorf("二次修复不该改 id: %v vs %v", id1, id2)
	}
}
