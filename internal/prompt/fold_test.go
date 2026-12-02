package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

// system 角色折叠的单测。
//
// 锁住四条最容易回归的边界：
//  1. 只折 system / developer，user / assistant / tool 一个都不许动（动了会断工具配对）
//  2. 内容一字不改（除非显式开 tag）
//  3. 顺序保持（system 折叠后仍在原位，语义尽量不丢）
//  4. 关闭时原样返回，连 JSON 都不解析

func decodeMsgs(t *testing.T, body []byte) []map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("解析请求体: %v", err)
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(m["messages"], &msgs); err != nil {
		t.Fatalf("解析 messages: %v", err)
	}
	return msgs
}

func roleOf(t *testing.T, msg map[string]json.RawMessage) string {
	t.Helper()
	var r string
	if err := json.Unmarshal(msg["role"], &r); err != nil {
		t.Fatalf("解析 role: %v", err)
	}
	return r
}

func contentOf(t *testing.T, msg map[string]json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(msg["content"], &s); err != nil {
		t.Fatalf("解析 content: %v", err)
	}
	return s
}

// 报告第 2 节的最小复现：system → user。
func TestFoldSystemBecomesUser(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"system","content":"You are an AI agent powered by DeepSeek Harness."}],"max_tokens":2}`)
	out, n, err := FoldOpenAI(body, true, false)
	if err != nil {
		t.Fatalf("FoldOpenAI: %v", err)
	}
	if n != 1 {
		t.Fatalf("应折叠 1 条，实际 %d", n)
	}
	msgs := decodeMsgs(t, out)
	if got := roleOf(t, msgs[0]); got != "user" {
		t.Fatalf("role = %q，应为 user", got)
	}
	// 内容必须一字不改
	if got := contentOf(t, msgs[0]); got != "You are an AI agent powered by DeepSeek Harness." {
		t.Fatalf("内容被改了: %q", got)
	}
}

// 报告第 3 节真实请求的首条是 role=developer —— 这条必须也折。
// 现有 refusal.go 的 SystemAsUserCandidate 只认 system，正好漏掉它。
func TestFoldDeveloperBecomesUser(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"developer","content":"长提示词"}],"max_tokens":2}`)
	out, n, err := FoldOpenAI(body, true, false)
	if err != nil {
		t.Fatalf("FoldOpenAI: %v", err)
	}
	if n != 1 {
		t.Fatalf("developer 应被折叠，实际折了 %d 条", n)
	}
	if got := roleOf(t, decodeMsgs(t, out)[0]); got != "user" {
		t.Fatalf("role = %q，应为 user", got)
	}
}

// user / assistant / tool 一个都不许动：动了就断工具配对（11148）。
func TestFoldLeavesOtherRolesAlone(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"system","content":"sys"},
		{"role":"user","content":"u"},
		{"role":"assistant","content":"a"},
		{"role":"tool","content":"t","tool_call_id":"c1"}
	]}`)
	out, n, err := FoldOpenAI(body, true, false)
	if err != nil {
		t.Fatalf("FoldOpenAI: %v", err)
	}
	if n != 1 {
		t.Fatalf("只该折 1 条，实际 %d", n)
	}
	msgs := decodeMsgs(t, out)
	want := []string{"user", "user", "assistant", "tool"}
	for i, w := range want {
		if got := roleOf(t, msgs[i]); got != w {
			t.Fatalf("第 %d 条 role = %q，应为 %q", i, got, w)
		}
	}
	// tool_call_id 这类字段不能被顺手删掉
	if _, ok := msgs[3]["tool_call_id"]; !ok {
		t.Fatal("tool 消息的 tool_call_id 丢了")
	}
}

// 顺序必须保持：system 折完仍在数组首部，语义基本不丢。
func TestFoldKeepsOrder(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"system","content":"第一段"},
		{"role":"system","content":"第二段"},
		{"role":"user","content":"问题"}
	]}`)
	out, n, _ := FoldOpenAI(body, true, false)
	if n != 2 {
		t.Fatalf("应折 2 条，实际 %d", n)
	}
	msgs := decodeMsgs(t, out)
	if contentOf(t, msgs[0]) != "第一段" || contentOf(t, msgs[1]) != "第二段" {
		t.Fatalf("顺序被打乱了: %q / %q", contentOf(t, msgs[0]), contentOf(t, msgs[1]))
	}
}

// 关闭时原样返回：默认路径不能有任何行为变化（A 请求仍应 400）。
func TestFoldDisabledReturnsBodyUnchanged(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"system","content":"sys"}]}`)
	out, n, err := FoldOpenAI(body, false, false)
	if err != nil {
		t.Fatalf("FoldOpenAI: %v", err)
	}
	if n != 0 {
		t.Fatalf("关闭时不该折，实际 %d", n)
	}
	if string(out) != string(body) {
		t.Fatalf("关闭时请求体被改了:\n前 %s\n后 %s", body, out)
	}
}

// tag=true 时内容前加 [system] 标记，且不会重复加。
func TestFoldTagPrefix(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"system","content":"正文"}]}`)
	out, _, _ := FoldOpenAI(body, true, true)
	if got := contentOf(t, decodeMsgs(t, out)[0]); got != "[system] 正文" {
		t.Fatalf("content = %q", got)
	}
	// 再折一次（幂等）：已经折成 user 了，不该再加一次
	out2, n2, _ := FoldOpenAI(out, true, true)
	if n2 != 0 {
		t.Fatalf("已折叠的请求不该再折，实际 %d", n2)
	}
	if got := contentOf(t, decodeMsgs(t, out2)[0]); got != "[system] 正文" {
		t.Fatalf("重复加了标记: %q", got)
	}
}

// content 是 parts 数组时，标记要加在第一个 text 块上，图片块不动。
func TestFoldTagMultipart(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"system","content":[
		{"type":"text","text":"说明"},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}
	]}]}`)
	out, n, err := FoldOpenAI(body, true, true)
	if err != nil {
		t.Fatalf("FoldOpenAI: %v", err)
	}
	if n != 1 {
		t.Fatalf("应折 1 条，实际 %d", n)
	}
	msgs := decodeMsgs(t, out)
	if got := roleOf(t, msgs[0]); got != "user" {
		t.Fatalf("role = %q", got)
	}
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(msgs[0]["content"], &parts); err != nil {
		t.Fatalf("content 不是数组: %v", err)
	}
	if len(parts) != 2 {
		t.Fatalf("parts 数量变了: %d", len(parts))
	}
	var txt string
	_ = json.Unmarshal(parts[0]["text"], &txt)
	if !strings.HasPrefix(txt, "[system] ") {
		t.Fatalf("第一个 text 块没加标记: %q", txt)
	}
	// 图片块必须原样保留
	if _, ok := parts[1]["image_url"]; !ok {
		t.Fatal("图片块被弄坏了")
	}
}

// 没有 system / developer 时不该改动请求体（否则每次请求都要重新序列化，白丢缓存）。
func TestFoldNoSystemReturnsOriginal(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	out, n, err := FoldOpenAI(body, true, true)
	if err != nil {
		t.Fatalf("FoldOpenAI: %v", err)
	}
	if n != 0 {
		t.Fatalf("没有 system 却折了 %d 条", n)
	}
	if string(out) != string(body) {
		t.Fatal("没有 system 时请求体被改写了")
	}
}

// 真实形态：64 个 tools + 长 system，折叠后 tools 必须原样保留。
// （tools 在报文最前面，任何改写都会让前缀缓存全失效，所以一个字都不许动。）
func TestFoldKeepsToolsIntact(t *testing.T) {
	body := []byte(`{"model":"m","stream":true,"tools":[
		{"type":"function","function":{"name":"terminal","parameters":{"type":"object"}}}
	],"messages":[{"role":"developer","content":"` + strings.Repeat("x", 500) + `"}]}`)
	out, n, err := FoldOpenAI(body, true, false)
	if err != nil {
		t.Fatalf("FoldOpenAI: %v", err)
	}
	if n != 1 {
		t.Fatalf("应折 1 条，实际 %d", n)
	}
	// 比语义不比字节：json.Marshal 会把 RawMessage 里的空白压掉（compaction），
	// 那是格式变化不是内容变化。这里要防的是「tools 被删/被改/被重排」。
	var before, after map[string]json.RawMessage
	_ = json.Unmarshal(body, &before)
	_ = json.Unmarshal(out, &after)
	var tb, ta any
	if err := json.Unmarshal(before["tools"], &tb); err != nil {
		t.Fatalf("解析前 tools: %v", err)
	}
	if err := json.Unmarshal(after["tools"], &ta); err != nil {
		t.Fatalf("解析后 tools: %v", err)
	}
	jb, _ := json.Marshal(tb)
	ja, _ := json.Marshal(ta)
	if string(jb) != string(ja) {
		t.Fatalf("tools 被改写了（会打乱前缀缓存，整段输入从约 10%% 计价变全价）\n前 %s\n后 %s", jb, ja)
	}
	if string(before["stream"]) != string(after["stream"]) {
		t.Fatal("stream 字段被改了")
	}
}
