package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

// 核心：SSE 分片要聚合成一个完整 chat.completion
func TestAggregateSSE(t *testing.T) {
	sse := `: heartbeat
data: {"id":"cmb-1","created":100,"model":"glm-5.3","choices":[{"index":0,"delta":{"role":"assistant","content":"方"},"finish_reason":""}]}

data: {"id":"cmb-1","created":100,"model":"glm-5.3","choices":[{"index":0,"delta":{"content":"案"},"finish_reason":""}]}

data: {"id":"cmb-1","created":100,"model":"glm-5.3","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}

data: [DONE]

`
	out := aggregateSSEToCompletion([]byte(sse), "glm-5.3")
	if out == nil {
		t.Fatal("聚合失败")
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("产物不是合法 JSON: %v", err)
	}
	if m["object"] != "chat.completion" {
		t.Errorf("object=%v", m["object"])
	}
	ch := m["choices"].([]any)[0].(map[string]any)
	msg := ch["message"].(map[string]any)
	if msg["content"] != "方案" {
		t.Errorf("content 应为「方案」，实际 %v", msg["content"])
	}
	if ch["finish_reason"] != "stop" {
		t.Errorf("finish_reason=%v", ch["finish_reason"])
	}
	if _, has := m["usage"]; !has {
		t.Error("应保留 usage")
	}
}

// 工具调用按 index 归并，arguments 分片要拼接
func TestAggregateSSEToolCalls(t *testing.T) {
	sse := `data: {"id":"x","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}

data: {"id":"x","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"/a\"}"}}]},"finish_reason":"tool_calls"}]}

`
	out := aggregateSSEToCompletion([]byte(sse), "m")
	var m map[string]any
	json.Unmarshal(out, &m)
	ch := m["choices"].([]any)[0].(map[string]any)
	msg := ch["message"].(map[string]any)
	tcs, ok := msg["tool_calls"].([]any)
	if !ok || len(tcs) != 1 {
		t.Fatalf("应有 1 个工具调用，实际 %v", msg["tool_calls"])
	}
	fn := tcs[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "read_file" {
		t.Errorf("name=%v", fn["name"])
	}
	if fn["arguments"] != `{"path":"/a"}` {
		t.Errorf("arguments 应拼接成完整 JSON，实际 %q", fn["arguments"])
	}
	if ch["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason 应为 tool_calls，实际 %v", ch["finish_reason"])
	}
}

// reasoning_content 也要保留
func TestAggregateSSEReasoning(t *testing.T) {
	sse := `data: {"id":"x","choices":[{"index":0,"delta":{"reasoning_content":"思考中","content":"答"}}]}

`
	out := aggregateSSEToCompletion([]byte(sse), "m")
	var m map[string]any
	json.Unmarshal(out, &m)
	msg := m["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["reasoning_content"] != "思考中" {
		t.Errorf("reasoning_content=%v", msg["reasoning_content"])
	}
}

// 空输入要能安全返回
func TestAggregateSSEEmpty(t *testing.T) {
	out := aggregateSSEToCompletion(nil, "m")
	if out == nil {
		t.Fatal("空输入也应返回合法结构")
	}
	var m map[string]any
	if json.Unmarshal(out, &m) != nil {
		t.Fatal("空输入的产物也必须是合法 JSON")
	}
	if !strings.Contains(string(out), "chat.completion") {
		t.Error("应带 object 字段")
	}
}
