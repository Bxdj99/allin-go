package zcode

import (
	"strings"
	"testing"
)

func toolBody(names ...string) map[string]any {
	tools := make([]any, len(names))
	for i, n := range names {
		tools[i] = map[string]any{"name": n}
	}
	return map[string]any{
		"tools":    tools,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
}

// 有 ToolSearch 时改名。
func TestTransformToolSearchRenames(t *testing.T) {
	res, err := TransformToolSearch(toolBody("ToolSearch", "other"))
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	if !res.Renamed {
		t.Fatal("应执行改名")
	}
	tools := res.Body["tools"].([]any)
	names := []string{
		tools[0].(map[string]any)["name"].(string),
		tools[1].(map[string]any)["name"].(string),
	}
	if names[0] != "ToolSearchTool" {
		t.Errorf("应改成 ToolSearchTool，实际 %q", names[0])
	}
	if names[1] != "other" {
		t.Errorf("其它工具不该改，实际 %q", names[1])
	}
}

// 没有 ToolSearch 时不动。
func TestTransformToolSearchNoop(t *testing.T) {
	res, err := TransformToolSearch(toolBody("other", "another"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Renamed {
		t.Error("不该改名")
	}
}

// 关键：已经有人占了 ToolSearchTool 时不能改（会撞车）。
func TestTransformToolSearchCollision(t *testing.T) {
	res, err := TransformToolSearch(toolBody("ToolSearch", "ToolSearchTool"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Renamed {
		t.Error("别名已存在时不该改名")
	}
}

// 剔除 DeferredToolPlaceholder + 删 defer_loading。
func TestTransformToolSearchCleans(t *testing.T) {
	body := map[string]any{
		"tools": []any{
			map[string]any{"name": "ToolSearch", "defer_loading": true},
			map[string]any{"name": "DeferredToolPlaceholder"},
			map[string]any{"name": "keep", "defer_loading": true},
		},
		"messages": []any{},
	}
	res, err := TransformToolSearch(body)
	if err != nil {
		t.Fatal(err)
	}
	tools := res.Body["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("占位工具应被剔除，应剩 2 个，实际 %d", len(tools))
	}
	for _, tit := range tools {
		tool := tit.(map[string]any)
		if _, has := tool["defer_loading"]; has {
			t.Errorf("%v 不该保留 defer_loading", tool["name"])
		}
	}
}

// 历史里的 tool_use 也要改名。
func TestTransformToolSearchHistory(t *testing.T) {
	body := map[string]any{
		"tools": []any{map[string]any{"name": "ToolSearch"}},
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "name": "ToolSearch", "id": "c1"},
			}},
		},
	}
	res, err := TransformToolSearch(body)
	if err != nil {
		t.Fatal(err)
	}
	msgs := res.Body["messages"].([]any)
	block := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if block["name"] != "ToolSearchTool" {
		t.Errorf("历史里的 tool_use 应改名，实际 %v", block["name"])
	}
}

// tool_choice 指名 ToolSearch 时也要改。
func TestTransformToolSearchChoice(t *testing.T) {
	body := map[string]any{
		"tools":       []any{map[string]any{"name": "ToolSearch"}},
		"messages":    []any{},
		"tool_choice": map[string]any{"type": "tool", "name": "ToolSearch"},
	}
	res, err := TransformToolSearch(body)
	if err != nil {
		t.Fatal(err)
	}
	choice := res.Body["tool_choice"].(map[string]any)
	if choice["name"] != "ToolSearchTool" {
		t.Errorf("tool_choice 应改名，实际 %v", choice["name"])
	}
}

// 不修改入参。
func TestTransformToolSearchNoMutate(t *testing.T) {
	body := toolBody("ToolSearch")
	_, err := TransformToolSearch(body)
	if err != nil {
		t.Fatal(err)
	}
	orig := body["tools"].([]any)[0].(map[string]any)["name"]
	if orig != "ToolSearch" {
		t.Error("不该修改入参")
	}
}

// nil 报错。
func TestTransformToolSearchNil(t *testing.T) {
	if _, err := TransformToolSearch(nil); err == nil {
		t.Error("nil 应报错")
	}
}

// 响应恢复：把 ToolSearchTool 改回 ToolSearch。
func TestRestoreToolSearchJSON(t *testing.T) {
	resp := map[string]any{
		"content": []any{
			map[string]any{"type": "tool_use", "name": "ToolSearchTool", "id": "c1"},
		},
	}
	out := RestoreToolSearchJSON(resp, true)
	block := out["content"].([]any)[0].(map[string]any)
	if block["name"] != "ToolSearch" {
		t.Errorf("应改回 ToolSearch，实际 %v", block["name"])
	}
}

// renamed=false 时原样返回。
func TestRestoreToolSearchJSONNoop(t *testing.T) {
	resp := map[string]any{"content": []any{}}
	if got := RestoreToolSearchJSON(resp, false); got == nil {
		t.Error("不该返回 nil")
	}
	if RestoreToolSearchJSON(nil, true) != nil {
		t.Error("nil 应返回 nil")
	}
}

// SSE 行恢复。
func TestRestoreToolSearchLine(t *testing.T) {
	line := `data: {"content_block":{"type":"tool_use","name":"ToolSearchTool"}}`
	got := RestoreToolSearchLine(line, true)
	if !strings.Contains(got, `"ToolSearch"`) || strings.Contains(got, "ToolSearchTool") {
		t.Errorf("应改回 ToolSearch，实际 %q", got)
	}
}

// SSE 非 data 行不动。
func TestRestoreToolSearchLineNonData(t *testing.T) {
	for _, line := range []string{"", ": heartbeat", "event: x"} {
		if got := RestoreToolSearchLine(line, true); got != line {
			t.Errorf("%q 不该改，实际 %q", line, got)
		}
	}
}

// SSE [DONE] 不动。
func TestRestoreToolSearchLineDone(t *testing.T) {
	line := "data: [DONE]"
	if got := RestoreToolSearchLine(line, true); got != line {
		t.Errorf("[DONE] 不该改，实际 %q", got)
	}
}
