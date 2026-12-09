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

	tr.Feed(`{"choices":[{"delta":{"content":"正文"}}]}`)
	if tr.Incomplete() {
		t.Fatal("已经出现正文后不应再判为不完整")
	}

	tr.Feed(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
	if tr.Incomplete() {
		t.Fatal("收到 finish_reason 后不应判为不完整")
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
