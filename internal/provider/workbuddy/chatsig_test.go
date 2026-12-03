package workbuddy

import (
	"encoding/json"
	"testing"
)

// 造一条 assistant 消息（带 tool_calls）
func asstMsg(ids ...string) map[string]any {
	var calls []any
	for _, id := range ids {
		calls = append(calls, map[string]any{
			"id": id, "type": "function",
			"function": map[string]any{"name": "read_file", "arguments": "{}"},
		})
	}
	return map[string]any{"role": "assistant", "content": "", "tool_calls": calls}
}

func bodyOf(msgs ...map[string]any) []byte {
	arr := make([]any, len(msgs))
	for i, m := range msgs {
		arr[i] = m
	}
	b, _ := json.Marshal(map[string]any{"model": "x", "messages": arr})
	return b
}

// 核心：记住一轮签名，下一轮请求把它补回来。
func TestChatSigRememberAndRestore(t *testing.T) {
	c := NewChatSignatures()
	scope := "wb\x00glm\x00sess1"

	// 第一轮：采集到签名
	tap := c.NewTap(scope)
	tap.Feed(`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a"},{"id":"call_b"}]}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{"extra_fields":{"reasoning_detail":{"content_signature":"SIG123","text":"思考"}}}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	tap.Feed(`[DONE]`)
	tap.Finish()

	// 第二轮：客户端回传历史但丢了 extra_fields
	body := bodyOf(asstMsg("call_a", "call_b"))
	out, changed := c.Restore(scope, body)
	if !changed {
		t.Fatal("应当补回签名")
	}
	var m map[string]json.RawMessage
	json.Unmarshal(out, &m)
	var msgs []map[string]json.RawMessage
	json.Unmarshal(m["messages"], &msgs)
	if _, has := msgs[0]["extra_fields"]; !has {
		t.Fatalf("extra_fields 没补回来: %v", msgs[0])
	}
	var ef map[string]any
	json.Unmarshal(msgs[0]["extra_fields"], &ef)
	detail, _ := ef["reasoning_detail"].(map[string]any)
	if detail["content_signature"] != "SIG123" {
		t.Errorf("签名内容不对: %v", detail)
	}
}

// tool_call id 不同就不复用（绝不能把签名张冠李戴）。
func TestChatSigDifferentIDsNoReuse(t *testing.T) {
	c := NewChatSignatures()
	scope := "s"
	tap := c.NewTap(scope)
	tap.Feed(`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a"}]}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{"extra_fields":{"reasoning_detail":{"content_signature":"SIG"}}}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	tap.Finish()

	// 不同 id
	body := bodyOf(asstMsg("call_z"))
	if _, changed := c.Restore(scope, body); changed {
		t.Error("id 不同不该复用签名")
	}
}

// 客户端自己带了 extra_fields 就不动
func TestChatSigRespectsClientFields(t *testing.T) {
	c := NewChatSignatures()
	scope := "s"
	tap := c.NewTap(scope)
	tap.Feed(`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a"}]}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{"extra_fields":{"reasoning_detail":{"content_signature":"OURS"}}}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	tap.Finish()

	msg := asstMsg("call_a")
	msg["extra_fields"] = map[string]any{"reasoning_detail": map[string]any{"content_signature": "CLIENT"}}
	out, changed := c.Restore(scope, bodyOf(msg))
	if changed {
		t.Error("客户端已有 extra_fields 时不该改动")
	}
	var m map[string]json.RawMessage
	json.Unmarshal(out, &m)
	var msgs []map[string]json.RawMessage
	json.Unmarshal(m["messages"], &msgs)
	var ef map[string]any
	json.Unmarshal(msgs[0]["extra_fields"], &ef)
	detail, _ := ef["reasoning_detail"].(map[string]any)
	if detail["content_signature"] != "CLIENT" {
		t.Errorf("不该覆盖客户端的签名，实际 %v", detail)
	}
}

// 没有 content_signature 的一轮不记
func TestChatSigNoSignatureNotStored(t *testing.T) {
	c := NewChatSignatures()
	scope := "s"
	tap := c.NewTap(scope)
	tap.Feed(`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a"}]}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{"extra_fields":{"reasoning_detail":{"text":"无签名"}}}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	tap.Finish()

	if _, changed := c.Restore(scope, bodyOf(asstMsg("call_a"))); changed {
		t.Error("没有 content_signature 时不该记")
	}
}

// 不是 tool_calls 结束的一轮不记
func TestChatSigNotToolCallsNotStored(t *testing.T) {
	c := NewChatSignatures()
	scope := "s"
	tap := c.NewTap(scope)
	tap.Feed(`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a"}]}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{"extra_fields":{"reasoning_detail":{"content_signature":"SIG"}}}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	tap.Finish()

	if _, changed := c.Restore(scope, bodyOf(asstMsg("call_a"))); changed {
		t.Error("finish_reason 不是 tool_calls 时不该记")
	}
}

// reasoning 不一致不复用（说明不是同一轮）
func TestChatSigReasoningMismatch(t *testing.T) {
	c := NewChatSignatures()
	scope := "s"
	tap := c.NewTap(scope)
	tap.Feed(`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a"}],"reasoning_content":"原始思考"}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{"extra_fields":{"reasoning_detail":{"content_signature":"SIG"}}}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	tap.Finish()

	msg := asstMsg("call_a")
	msg["reasoning"] = "完全不同的思考"
	if _, changed := c.Restore(scope, bodyOf(msg)); changed {
		t.Error("reasoning 不一致时不该复用")
	}
}

// 不同 scope 互不干扰
func TestChatSigScopeIsolation(t *testing.T) {
	c := NewChatSignatures()
	tap := c.NewTap("scopeA")
	tap.Feed(`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a"}]}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{"extra_fields":{"reasoning_detail":{"content_signature":"SIG"}}}}]}`)
	tap.Feed(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	tap.Finish()

	if _, changed := c.Restore("scopeB", bodyOf(asstMsg("call_a"))); changed {
		t.Error("不同 scope 不该复用")
	}
}
