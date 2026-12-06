package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustJSONEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("结果不是合法 JSON: %v (%s)", err, got)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatalf("期望不是合法 JSON: %v", err)
	}
	ga, _ := json.Marshal(a)
	gb, _ := json.Marshal(b)
	if string(ga) != string(gb) {
		t.Errorf("结果不符\n got: %s\nwant: %s", ga, gb)
	}
}

func TestExtractErrorText(t *testing.T) {
	cases := []struct{ raw, want string }{
		{`{"error":{"message":"assistant prefill not supported"}}`, "assistant prefill not supported"},
		{`{"error":"plain error"}`, "plain error"},
		{`{"message":"msg field"}`, "msg field"},
		{`{"msg":"msg shortcut"}`, "msg shortcut"},
		{`{"bad": }`, ""},           // 畸形 envelope：证据不足
		{`<html>401</html>`, ""},     // HTML：证据不足
		{`["array start"]`, ""},      // 数组：证据不足
		{`requests ending with a model turn are not supported`, "requests ending with a model turn are not supported"},
	}
	for _, c := range cases {
		if got := extractErrorText(c.raw); got != c.want {
			t.Errorf("extractErrorText(%q)=%q, want %q", c.raw, got, c.want)
		}
	}
}

func TestPrefillAppend(t *testing.T) {
	body := []byte(`{"model":"gpt-x","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"draft"}]}`)
	errBody := `{"error":{"message":"This endpoint does not support assistant message prefill."}}`

	got, why := TryCompatRewrite(body, 400, errBody, false)
	if got == nil || !strings.Contains(why, "prefill") {
		t.Fatalf("应补全 prefill, why=%q", why)
	}
	mustJSONEqual(t, got, `{"model":"gpt-x","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"draft"},{"role":"user","content":"Continue."}]}`)

	// 原生 Anthropic 客户端：跳过，不代猜
	if out, _ := TryCompatRewrite(body, 400, errBody, true); out != nil {
		t.Error("原生 anthropic 客户端不应补全")
	}
	// 非 400/422：不动
	if out, _ := TryCompatRewrite(body, 429, errBody, false); out != nil {
		t.Error("429 不应改写")
	}
	// 末尾 assistant 带 tool_calls：不算纯文本 prefill
	toolBody := []byte(`{"messages":[{"role":"assistant","content":"","tool_calls":[{"id":"1"}]}]}`)
	if out, _ := TryCompatRewrite(toolBody, 400, errBody, false); out != nil {
		t.Error("带 tool_calls 的末尾 assistant 不应补全")
	}
	// compact 场景：写摘要
	compactBody := []byte(`{"system":"Please compact the conversation","messages":[{"role":"assistant","content":"draft"}]}`)
	out, _ := TryCompatRewrite(compactBody, 422, errBody, false)
	if out == nil || !strings.Contains(string(out), prefillCompactText) {
		t.Errorf("compact 场景应补摘要文本, got=%s", out)
	}
}

func TestPrefillAppendResponses(t *testing.T) {
	body := []byte(`{"model":"gpt-x","input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"draft"}]}]}`)
	errBody := `{"error":{"message":"requests ending with a model turn are not supported"}}`
	got, why := TryCompatRewrite(body, 422, errBody, false)
	if got == nil || !strings.Contains(why, "prefill") {
		t.Fatalf("responses prefill 应补全, why=%q", why)
	}
	if !strings.Contains(string(got), `"input_text"`) || !strings.Contains(string(got), prefillContinueText) {
		t.Errorf("responses 补全格式不对: %s", got)
	}
}

func TestCollapseSystemOnRefusal(t *testing.T) {
	body := []byte(`{"model":"claude","system":"You are helpful","messages":[{"role":"system","content":"Be brief"},{"role":"user","content":"hi"}]}`)
	errBody := `{"error":{"message":"Invalid Request: messages.0.role is invalid"}}`
	got, why := TryCompatRewrite(body, 400, errBody, true) // native 也允许折叠 system
	if got == nil || !strings.Contains(why, "system") {
		t.Fatalf("应折叠 system, why=%q", why)
	}
	mustJSONEqual(t, got, `{"model":"claude","system":"You are helpful\n\nBe brief","messages":[{"role":"user","content":"hi"}]}`)

	// 下标不对（指向 user）：不动
	badIdx := `{"error":{"message":"messages.1.role is invalid"}}`
	if out, _ := TryCompatRewrite(body, 400, badIdx, true); out != nil {
		t.Error("指向非 system 消息不应折叠")
	}
	// 畸形错误体：不动
	if out, _ := TryCompatRewrite(body, 400, `{"error":{"message":"x"}}x`, true); out != nil {
		t.Error("畸形 envelope 不应折叠")
	}
	// 数组形式 system 块
	arrBody := []byte(`{"system":[{"type":"text","text":"base"}],"messages":[{"role":"system","content":"extra"},{"role":"user","content":"hi"}]}`)
	out, _ := TryCompatRewrite(arrBody, 422, errBody, true)
	if out == nil || !strings.Contains(string(out), "extra") {
		t.Errorf("数组 system 折叠失败: %s", out)
	}
}

func TestPrefillAndCollapsePriority(t *testing.T) {
	// prefill 拒绝优先于 system 折叠（两个特征都在时不重复改写）
	body := []byte(`{"messages":[{"role":"system","content":"x"},{"role":"assistant","content":"draft"}]}`)
	errBody := `{"error":{"message":"does not support prefill"}}`
	got, why := TryCompatRewrite(body, 400, errBody, false)
	if got == nil || !strings.Contains(why, "prefill") {
		t.Errorf("应走 prefill, why=%q got=%s", why, got)
	}
}
