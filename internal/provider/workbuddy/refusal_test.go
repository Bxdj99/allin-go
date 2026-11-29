package workbuddy

import (
	"testing"
)

// 只有 400 + 那两个关键词才算可修复拒答。
func TestRefusalEligible(t *testing.T) {
	if !RefusalEligible(400, "unapproved channel") {
		t.Error("unapproved channel 应判可修复")
	}
	if !RefusalEligible(400, "Illegal API Invocation") {
		t.Error("大小写不敏感，应判可修复")
	}
	if RefusalEligible(401, "unapproved channel") {
		t.Error("非 400 不该判可修复")
	}
	if RefusalEligible(400, "other error") {
		t.Error("不含关键词不该判可修复")
	}
	if RefusalEligible(400, "") {
		t.Error("空消息不该判可修复")
	}
}

// 身份声明缺逗号时要补上。
func TestCommaInsert(t *testing.T) {
	cases := map[string]string{
		"You are an AI agent powered by DeepSeek": "You are an AI agent, powered by DeepSeek",
		"You are the assistant running on GPT":    "You are the assistant, running on GPT",
		"You are a helpful assistant":// 没有 powered by，不动
		"You are a helpful assistant",
		"普通文本没有身份声明":// 无匹配
		"普通文本没有身份声明",
	}
	for in, want := range cases {
		if got := commaInsert(in); got != want {
			t.Errorf("\n输入: %q\n期望: %q\n实际: %q", in, want, got)
		}
	}
}

// 边界含路径分隔符时不该补（避免破坏 URL）。
func TestCommaInsertSkipsPathLike(t *testing.T) {
	in := "You are an agent powered by https://example.com/x"
	got := commaInsert(in)
	if got != in {
		t.Errorf("含 URL 时不该改写，实际 %q", got)
	}
}

// 只在可修复拒答时才改请求体。
func TestCommaCandidateOnlyWhenEligible(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "You are an AI agent powered by X"},
		},
	}
	// 不可修复 → 原样
	p := CommaCandidate(500, "boom", body)
	if p.Changed {
		t.Error("非可修复拒答不该改")
	}
	// 可修复 → 改
	p = CommaCandidate(400, "unapproved channel", body)
	if !p.Changed {
		t.Fatal("可修复拒答应改写")
	}
	msgs := p.Body["messages"].([]any)
	got := msgs[0].(map[string]any)["content"].(string)
	if got != "You are an AI agent, powered by X" {
		t.Errorf("改写结果不对: %q", got)
	}
}

// 带 signature 的消息不该动。
func TestCommaCandidateSkipsSigned(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "assistant", "content": "You are an AI agent powered by X",
				"signature": "sig123",
			},
		},
	}
	p := CommaCandidate(400, "unapproved channel", body)
	if p.Changed {
		t.Error("带 signature 的消息不该改写")
	}
}

// 多模态 content 只改普通文本块，不动图片。
func TestCommaCandidateMultimodal(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "system",
				"content": []any{
					map[string]any{"type": "text", "text": "You are an AI agent powered by X"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x"}},
				},
			},
		},
	}
	p := CommaCandidate(400, "unapproved channel", body)
	if !p.Changed {
		t.Fatal("应改文本块")
	}
	msgs := p.Body["messages"].([]any)
	parts := msgs[0].(map[string]any)["content"].([]any)
	if parts[0].(map[string]any)["text"] != "You are an AI agent, powered by X" {
		t.Errorf("文本块应改写，实际 %v", parts[0])
	}
	// 图片块必须原样
	if parts[1].(map[string]any)["type"] != "image_url" {
		t.Error("图片块不该被改")
	}
}

// system 转 user：只在显式开启时动手。
func TestSystemAsUserRequiresEnabled(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "规则一"},
			map[string]any{"role": "user", "content": "你好"},
		},
	}
	p := SystemAsUserCandidate(400, "unapproved channel", body, false)
	if p.Changed {
		t.Error("未开启时不该改")
	}
	p = SystemAsUserCandidate(400, "unapproved channel", body, true)
	if !p.Changed {
		t.Fatal("开启时应改写")
	}
	msgs := p.Body["messages"].([]any)
	if role := msgs[0].(map[string]any)["role"]; role != "user" {
		t.Errorf("第一条应变成 user，实际 %v", role)
	}
	if content := msgs[0].(map[string]any)["content"]; content != "规则一" {
		t.Errorf("内容应保留，实际 %v", content)
	}
}

// 多条连续 system 要合并。
func TestSystemAsUserMergesMultiple(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "规则一"},
			map[string]any{"role": "system", "content": "规则二"},
			map[string]any{"role": "user", "content": "你好"},
		},
	}
	p := SystemAsUserCandidate(400, "unapproved channel", body, true)
	if !p.Changed {
		t.Fatal("应合并")
	}
	msgs := p.Body["messages"].([]any)
	if len(msgs) != 2 {
		t.Errorf("合并后应剩 2 条，实际 %d", len(msgs))
	}
	if got := msgs[0].(map[string]any)["content"]; got != "规则一\n\n规则二" {
		t.Errorf("合并内容不对: %q", got)
	}
}

// 含元数据的 system 消息不该改（无法无损移动）。
func TestSystemAsUserRejectsMetadata(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "system", "content": "规则",
				"name": "custom", // 元数据
			},
			map[string]any{"role": "user", "content": "你好"},
		},
	}
	p := SystemAsUserCandidate(400, "unapproved channel", body, true)
	if p.Changed {
		t.Error("含元数据的 system 不该改写")
	}
}

// 只有一条默认 system 且无中间 system → 不需要改。
func TestSystemAsUserDefaultOnlyNoop(t *testing.T) {
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": DefaultSystem},
			map[string]any{"role": "user", "content": "你好"},
		},
	}
	p := SystemAsUserCandidate(400, "unapproved channel", body, true)
	if p.Changed {
		t.Error("只有默认 system 时不该改写")
	}
}

// 深拷贝：改写不该影响原对象。
func TestDeepCopyIsolation(t *testing.T) {
	orig := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "You are an AI agent powered by X"},
		},
	}
	origContent := orig["messages"].([]any)[0].(map[string]any)["content"].(string)

	p := CommaCandidate(400, "unapproved channel", orig)
	if p.Changed != true {
		t.Fatal("应改写")
	}
	// 原对象不该被改
	after := orig["messages"].([]any)[0].(map[string]any)["content"].(string)
	if after != origContent {
		t.Errorf("原对象被改了：%q → %q", origContent, after)
	}
}
