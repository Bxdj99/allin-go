package prompt

import (
	"encoding/json"
	"testing"
)

func mwOf(t *testing.T, s string) *Middleware {
	t.Helper()
	m := ParseMiddleware(json.RawMessage(s))
	if m == nil {
		t.Fatalf("配置解析失败: %s", s)
	}
	return m
}

// 模型映射：按供应商覆盖优先于全局。
func TestMapModel(t *testing.T) {
	m := mwOf(t, `{"modelMap":{"gpt-4":"deepseek-v4.1-flash"},"modelMapByProvider":{"workbuddy":{"gpt-4":"kimi-k3"}}}`)
	if got := m.MapModel("workbuddy", "gpt-4"); got != "kimi-k3" {
		t.Errorf("供应商级映射应优先，期望 kimi-k3，实际 %s", got)
	}
	if got := m.MapModel("other", "gpt-4"); got != "deepseek-v4.1-flash" {
		t.Errorf("全局映射，期望 deepseek-v4.1-flash，实际 %s", got)
	}
	if got := m.MapModel("other", "未映射的模型"); got != "未映射的模型" {
		t.Errorf("未映射应原样返回，实际 %s", got)
	}
}

// 参数覆盖：set 覆盖、delete 删除。
func TestParamOverride(t *testing.T) {
	m := mwOf(t, `{"paramOverride":{"set":{"temperature":0.3},"delete":["logprobs"]}}`)
	body := map[string]any{"temperature": 0.9, "logprobs": true, "max_tokens": 100}
	if !m.ApplyParamOverride("x", body) {
		t.Fatal("应报告改动过")
	}
	if body["temperature"] != 0.3 {
		t.Errorf("temperature 应被覆盖为 0.3，实际 %v", body["temperature"])
	}
	if _, has := body["logprobs"]; has {
		t.Error("logprobs 应被删除")
	}
	if body["max_tokens"] != 100 {
		t.Error("未列出的参数不该动")
	}
}

// system 注入：prepend 保留原 system，replace 替换。
func TestApplySystemPrompt(t *testing.T) {
	m := mwOf(t, `{"systemPrompt":"你是助手"}`)
	body := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "客户端原 system"},
		map[string]any{"role": "user", "content": "hi"},
	}}
	if !m.ApplySystemPrompt("x", body) {
		t.Fatal("应注入")
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("prepend 应变成 3 条，实际 %d", len(msgs))
	}
	if msgs[0].(map[string]any)["content"] != "你是助手" {
		t.Error("第一条应是注入的 system")
	}
	if msgs[1].(map[string]any)["content"] != "客户端原 system" {
		t.Error("原 system 应保留在后面")
	}
}

func TestApplySystemPromptReplace(t *testing.T) {
	m := mwOf(t, `{"systemPrompt":"新的","systemPromptMode":"replace"}`)
	body := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": "旧的"},
		map[string]any{"role": "user", "content": "hi"},
	}}
	m.ApplySystemPrompt("x", body)
	msgs := body["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("replace 应保持 2 条，实际 %d", len(msgs))
	}
	if msgs[0].(map[string]any)["content"] != "新的" {
		t.Error("system 应被替换")
	}
}

// 跳过列表里的供应商不注入。
func TestApplySystemPromptSkip(t *testing.T) {
	m := mwOf(t, `{"systemPrompt":"x","systemPromptSkipProviders":["trae-cn"]}`)
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	if m.ApplySystemPrompt("trae-cn", body) {
		t.Error("跳过列表里的供应商不该注入")
	}
	if !m.ApplySystemPrompt("workbuddy", body) {
		t.Error("其它供应商应注入")
	}
}

// think-tags strip：把正文里的 <think> 挪进 reasoning。
func TestThinkTagsStrip(t *testing.T) {
	m := mwOf(t, `{"thinkTags":{"enabled":true,"mode":"strip"}}`)
	text, reasoning := m.ApplyThinkTags("<think>\n思考内容\n</think>\n\n正文", "")
	if text != "正文" {
		t.Errorf("正文应只剩「正文」，实际 %q", text)
	}
	if reasoning != "思考内容" {
		t.Errorf("思考内容应挪进 reasoning，实际 %q", reasoning)
	}
}

// think-tags toContent：把 reasoning 包成 <think> 放正文前。
func TestThinkTagsToContent(t *testing.T) {
	m := mwOf(t, `{"thinkTags":{"enabled":true,"mode":"toContent"}}`)
	text, reasoning := m.ApplyThinkTags("正文", "思考内容")
	if reasoning != "" {
		t.Errorf("reasoning 应清空，实际 %q", reasoning)
	}
	want := "<think>\n思考内容\n</think>\n正文"
	if text != want {
		t.Errorf("期望 %q，实际 %q", want, text)
	}
}

// 未启用时原样返回。
func TestThinkTagsDisabled(t *testing.T) {
	m := mwOf(t, `{}`)
	text, reasoning := m.ApplyThinkTags("<think>a</think>b", "c")
	if text != "<think>a</think>b" || reasoning != "c" {
		t.Error("未启用时不该改动")
	}
}

// 敏感词打码。
func TestWordGuardMask(t *testing.T) {
	m := mwOf(t, `{"wordGuard":{"enabled":true,"words":["坏词"],"maskWith":"*"}}`)
	r := m.ApplyWordGuard("这是坏词啊")
	if r.Rejected {
		t.Error("mask 模式不该拒绝")
	}
	if r.Text != "这是**啊" {
		t.Errorf("应打码成「这是**啊」，实际 %q", r.Text)
	}
}

// 敏感词拒绝。
func TestWordGuardReject(t *testing.T) {
	m := mwOf(t, `{"wordGuard":{"enabled":true,"mode":"reject","words":["坏词"]}}`)
	r := m.ApplyWordGuard("这是坏词")
	if !r.Rejected {
		t.Error("reject 模式应拒绝")
	}
}

// 敏感词作用到 messages。
func TestWordGuardMessages(t *testing.T) {
	m := mwOf(t, `{"wordGuard":{"enabled":true,"words":["坏"]}}`)
	body := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "很坏的话"},
	}}
	rejected, _ := m.ApplyWordGuardToMessages(body)
	if rejected {
		t.Error("mask 模式不该拒绝")
	}
	msgs := body["messages"].([]any)
	if msgs[0].(map[string]any)["content"] != "很*的话" {
		t.Errorf("应打码，实际 %v", msgs[0].(map[string]any)["content"])
	}
}

// enabled=false 时整层不生效。
func TestMiddlewareDisabled(t *testing.T) {
	m := mwOf(t, `{"enabled":false,"modelMap":{"a":"b"},"systemPrompt":"x"}`)
	if m.IsEnabled() {
		t.Error("enabled=false 应判为关闭")
	}
	if m.MapModel("p", "a") != "a" {
		t.Error("关闭时不该映射")
	}
}
