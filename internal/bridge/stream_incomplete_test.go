package bridge

import (
	"bytes"
	"testing"
)

// 超时切断的真实形态：只收到 reasoning_content，没有任何 content，
// 也没有 finish_reason。翻译器必须能识别出来（调用方据此发 error），
// 不能当成一次正常结束。
func TestAnthropicStreamIncompleteOnThinkingOnly(t *testing.T) {
	var buf bytes.Buffer
	tr := NewAnthropicStream(&buf, "deepseek-v4.1-flash", true)
	tr.Feed(`{"choices":[{"delta":{"reasoning_content":"先想一步"}}]}`)
	if !tr.Incomplete() {
		t.Fatal("只有思考、没有 finish_reason 时应判为不完整")
	}

	// 出现正文不等于完整：上游还可能在中途断掉。
	tr.Feed(`{"choices":[{"delta":{"content":"正文"}}]}`)
	if tr.Completed() || !tr.Incomplete() {
		t.Fatal("只有正文、没有 finish_reason 时仍应判为未完成")
	}

	tr.Feed(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
	if tr.Incomplete() || !tr.Completed() {
		t.Fatal("收到 finish_reason 后应判为完整")
	}
}

// 上游明确给 finish_reason=length、且思考吃光额度时，应补一句可见提示，
// 否则客户端拿到的是一条完全空白的回复。
func TestAnthropicStreamLengthWithOnlyThinkingInjectsNotice(t *testing.T) {
	var buf bytes.Buffer
	tr := NewAnthropicStream(&buf, "deepseek-v4.1-flash", true)
	tr.Feed(`{"choices":[{"delta":{"reasoning_content":"想很久"}}]}`)
	tr.Feed(`{"choices":[{"delta":{},"finish_reason":"length"}]}`)
	tr.Finish()

	evs := events(t, buf.String())
	var gotText string
	for _, e := range evs {
		if e["_event"] != "content_block_delta" {
			continue
		}
		d, _ := e["delta"].(map[string]any)
		if d["type"] == "text_delta" {
			gotText += d["text"].(string)
		}
	}
	if gotText != ThinkingTruncationNotice {
		t.Fatalf("应注入截断提示，实际 text_delta = %q", gotText)
	}
}

// 两个工具并行时，参数分片必须各自归位，不能串到另一个工具块。
func TestAnthropicStreamParallelToolCallsKeepOwnArgs(t *testing.T) {
	var buf bytes.Buffer
	tr := NewAnthropicStream(&buf, "m", false)
	tr.Feed(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"one","arguments":"{\"x\":"}},{"index":1,"id":"b","function":{"name":"two","arguments":"{\"y\":"}}]}}]}`)
	tr.Feed(`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}},{"index":0,"function":{"arguments":"1}"}}]}}]}`)
	tr.Feed(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	tr.Finish()

	evs := events(t, buf.String())
	names := map[int]string{}
	args := map[int]string{}
	for _, e := range evs {
		switch e["_event"] {
		case "content_block_start":
			idx := int(e["index"].(float64))
			cb := e["content_block"].(map[string]any)
			if cb["type"] == "tool_use" {
				names[idx] = cb["name"].(string)
			}
		case "content_block_delta":
			d := e["delta"].(map[string]any)
			if d["type"] == "input_json_delta" {
				idx := int(e["index"].(float64))
				args[idx] += d["partial_json"].(string)
			}
		}
	}
	if len(names) != 2 {
		t.Fatalf("应有两个工具块，实际 %#v", names)
	}
	got := map[string]string{}
	for idx, name := range names {
		got[name] = args[idx]
	}
	if got["one"] != `{"x":1}` || got["two"] != `{"y":2}` {
		t.Fatalf("工具参数串块: %#v", got)
	}
}
