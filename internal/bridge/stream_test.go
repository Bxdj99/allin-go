package bridge

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// events 把翻译器的输出按 SSE 事件切开，方便断言顺序。
func events(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, block := range strings.Split(raw, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var name, data string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event: ") {
				name = strings.TrimPrefix(line, "event: ")
			}
			if strings.HasPrefix(line, "data: ") {
				data = strings.TrimPrefix(line, "data: ")
			}
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(data), &obj); err != nil {
			t.Fatalf("事件 %s 的 data 不是 JSON: %v\n%s", name, err, data)
		}
		obj["_event"] = name
		out = append(out, obj)
	}
	return out
}

func eventNames(evs []map[string]any) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e["_event"].(string))
	}
	return out
}

func TestAnthropicStreamThinkingTextAndFinalUsage(t *testing.T) {
	var buf bytes.Buffer
	tr := NewAnthropicStream(&buf, "glm-5.4", true)
	tr.Feed(`{"choices":[{"delta":{"reasoning_content":"先想"}}]}`)
	tr.Feed(`{"choices":[{"delta":{"content":"你好"}}]}`)
	tr.Feed(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
	// 关键：finish 帧之后才到的 usage 帧仍要吸收，否则 input_tokens 丢失。
	tr.Feed(`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_cache_hit_tokens":20,"prompt_cache_write_tokens":5}}`)
	tr.Finish()

	evs := events(t, buf.String())
	names := eventNames(evs)
	wantPrefix := []string{"message_start", "content_block_start", "content_block_delta", "content_block_delta", "content_block_stop", "content_block_start", "content_block_delta"}
	if len(names) < len(wantPrefix) {
		t.Fatalf("事件太少: %v", names)
	}
	for i, want := range wantPrefix {
		if names[i] != want {
			t.Fatalf("第 %d 个事件 = %s，期望 %s\n全部: %v", i, names[i], want, names)
		}
	}
	// 签名必须在思考块 stop 之前。
	if names[3] != "content_block_delta" {
		t.Fatalf("签名事件顺序不对: %v", names)
	}
	delta := evs[len(evs)-2]
	if delta["_event"] != "message_delta" {
		t.Fatalf("倒数第二个事件 = %v", delta["_event"])
	}
	usage := delta["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 75 || usage["output_tokens"].(float64) != 7 ||
		usage["cache_read_input_tokens"].(float64) != 20 || usage["cache_creation_input_tokens"].(float64) != 5 {
		t.Fatalf("usage 口径错误: %#v", usage)
	}
	if evs[len(evs)-1]["_event"] != "message_stop" {
		t.Fatalf("最后一个事件 = %v", evs[len(evs)-1]["_event"])
	}
}

func TestAnthropicStreamToolCalls(t *testing.T) {
	var buf bytes.Buffer
	tr := NewAnthropicStream(&buf, "m", false)
	tr.Feed(`{"choices":[{"delta":{"tool_calls":[{"id":"call_1","function":{"name":"calc","arguments":"{\"a\":"}}]}}]}`)
	tr.Feed(`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"1}"}}]}}]}`)
	tr.Feed(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	tr.Finish()

	evs := events(t, buf.String())
	var sawStart, sawArg1, sawArg2 bool
	var stopReason string
	for _, e := range evs {
		switch e["_event"] {
		case "content_block_start":
			cb := e["content_block"].(map[string]any)
			if cb["type"] == "tool_use" && cb["name"] == "calc" {
				sawStart = true
			}
		case "content_block_delta":
			d := e["delta"].(map[string]any)
			if d["type"] == "input_json_delta" {
				switch d["partial_json"] {
				case `{"a":`:
					sawArg1 = true
				case "1}":
					sawArg2 = true
				}
			}
		case "message_delta":
			stopReason = e["delta"].(map[string]any)["stop_reason"].(string)
		}
	}
	if !sawStart || !sawArg1 || !sawArg2 {
		t.Fatalf("工具块/参数分片缺失: start=%v arg1=%v arg2=%v\n%s", sawStart, sawArg1, sawArg2, buf.String())
	}
	if stopReason != "tool_use" {
		t.Fatalf("stop_reason = %q", stopReason)
	}
}

func TestAnthropicStreamErrorBeforeStop(t *testing.T) {
	var buf bytes.Buffer
	tr := NewAnthropicStream(&buf, "m", false)
	tr.Feed(`{"error":{"message":"boom"}}`)
	tr.Finish()
	names := eventNames(events(t, buf.String()))
	if len(names) < 4 {
		t.Fatalf("事件太少: %v", names)
	}
	last := names[len(names)-1]
	if last != "message_stop" {
		t.Fatalf("最后应是 message_stop: %v", names)
	}
	foundErr := false
	for i, n := range names {
		if n == "error" {
			foundErr = true
			if i > len(names)-2 {
				t.Fatalf("error 必须在 message_stop 之前: %v", names)
			}
		}
	}
	if !foundErr {
		t.Fatalf("缺少 error 事件: %v", names)
	}
}
