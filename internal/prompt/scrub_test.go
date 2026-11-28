package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

// scrub 模式的核心：把身份行剥掉，业务内容一个字不动。

func TestScrubRemovesIdentityLines(t *testing.T) {
	in := `You are an AI agent powered by DeepSeek Harness.
You have access to the following tools.

When asked 你是谁, answer as defined.

# Working Directory
/root/project

You are DeepSeek Harness, a coding assistant.`
	out, n := Scrub(in)
	if n < 2 {
		t.Errorf("应剥掉至少 2 处身份行，实际 %d", n)
	}
	for _, bad := range []string{"powered by DeepSeek Harness", "You are DeepSeek Harness"} {
		if strings.Contains(out, bad) {
			t.Errorf("身份行没剥干净: %q 仍在结果里\n%s", bad, out)
		}
	}
	// 业务内容必须保留
	for _, keep := range []string{"tools", "Working Directory", "/root/project"} {
		if !strings.Contains(out, keep) {
			t.Errorf("业务内容被误删: %q 不见了\n%s", keep, out)
		}
	}
}

func TestScrubRemovesProductTagSections(t *testing.T) {
	in := `正常开头。

<dsh-file-reference>
Use @path/to/file to reference files in DeepSeek Harness.
</dsh-file-reference>

<dsh-harness-dev-context>
DeepSeek Harness Web GUI is available at localhost:3120.
</dsh-harness-dev-context>

正常结尾。`
	out, n := Scrub(in)
	if n < 2 {
		t.Errorf("应剥掉 2 段产品标记，实际 %d", n)
	}
	for _, bad := range []string{"dsh-file-reference", "dsh-harness-dev-context", "DeepSeek Harness"} {
		if strings.Contains(out, bad) {
			t.Errorf("没剥干净: %q 仍在\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "正常开头") || !strings.Contains(out, "正常结尾") {
		t.Errorf("正常内容被误删\n%s", out)
	}
}

// 不能误伤普通业务描述。
func TestScrubKeepsInnocuousContent(t *testing.T) {
	cases := []string{
		"# Project\nThis repo is a todo app.",
		"You are a helpful assistant. Answer concisely.",
		"The harness holds the test fixtures.", // 有 harness 但不是身份声明
		"Run npm test before committing.",
	}
	for _, c := range cases {
		out, n := Scrub(c)
		if n != 0 {
			t.Errorf("不该剥: %q -> %q（剥了 %d 处）", c, out, n)
		}
	}
}

// 用户消息一个字都不能改 —— 用户可能正在讨论这些产品名。
func TestApplyScrubOpenAIOnlyTouchesSystem(t *testing.T) {
	body := []byte(`{
		"model":"x",
		"messages":[
			{"role":"system","content":"You are an AI agent powered by DeepSeek Harness.\nBe helpful."},
			{"role":"user","content":"DeepSeek Harness 是什么？为什么 powered by DeepSeek Harness 会被拒？"}
		]
	}`)
	out, n, err := ApplyScrubOpenAI(body)
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if n == 0 {
		t.Fatal("system 里的身份行应该被剥")
	}
	var m struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("结果不是合法 JSON: %v", err)
	}
	if strings.Contains(m.Messages[0].Content, "powered by DeepSeek Harness") {
		t.Errorf("system 没剥干净: %q", m.Messages[0].Content)
	}
	if !strings.Contains(m.Messages[0].Content, "Be helpful") {
		t.Errorf("system 业务内容被误删: %q", m.Messages[0].Content)
	}
	// 用户消息必须原封不动
	if !strings.Contains(m.Messages[1].Content, "powered by DeepSeek Harness") {
		t.Errorf("用户消息不该被改: %q", m.Messages[1].Content)
	}
}

// parts 数组形态的 system content 也要能处理。
func TestApplyScrubOpenAIPartsContent(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":[{"type":"text","text":"You are DeepSeek Harness.\nKeep this line."}]}]}`)
	out, n, err := ApplyScrubOpenAI(body)
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if n == 0 {
		t.Fatal("应剥掉身份行")
	}
	if strings.Contains(string(out), "You are DeepSeek Harness") {
		t.Errorf("没剥干净: %s", out)
	}
	if !strings.Contains(string(out), "Keep this line") {
		t.Errorf("业务内容被误删: %s", out)
	}
}

func TestApplyScrubAnthropic(t *testing.T) {
	body := []byte(`{"system":"You are an AI agent powered by DeepSeek Harness.\nBe concise.","messages":[]}`)
	out, n, err := ApplyScrubAnthropic(body)
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if n == 0 {
		t.Fatal("应剥掉身份行")
	}
	if strings.Contains(string(out), "powered by DeepSeek Harness") {
		t.Errorf("没剥干净: %s", out)
	}
	if !strings.Contains(string(out), "Be concise") {
		t.Errorf("业务内容被误删: %s", out)
	}
}

// 没有身份痕迹时不能改动请求体。
func TestApplyScrubNoop(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"Be helpful."}]}`)
	out, n, err := ApplyScrubOpenAI(body)
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if n != 0 {
		t.Errorf("不该有改动，实际剥了 %d 处", n)
	}
	if string(out) != string(body) {
		t.Errorf("无改动时应原样返回")
	}
}
