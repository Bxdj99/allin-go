package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

// inject+scrub = 先剥身份行，再把自己的提示词前置。
// 顺序不能反：反过来先插自己的，scrub 会把自己的提示词也过一遍，
// 而且客户端那段身份行仍然留在后面。

func TestInjectScrubOrder(t *testing.T) {
	clientBody := []byte(`{"model":"x","messages":[
		{"role":"system","content":"You are an AI agent powered by DeepSeek Harness.\nUse tools carefully."},
		{"role":"user","content":"hi"}
	]}`)

	// 第一步：剥
	scrubbed, n, err := ApplyScrubOpenAI(clientBody)
	if err != nil {
		t.Fatalf("scrub 失败: %v", err)
	}
	if n == 0 {
		t.Fatal("应剥掉身份行")
	}

	// 第二步：注入（按 inject 语义前置）
	persona := "你是 M0SS，说话直接。"
	final, err := ApplyOpenAI(scrubbed, persona, ModeInject)
	if err != nil {
		t.Fatalf("inject 失败: %v", err)
	}

	var m struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(final, &m); err != nil {
		t.Fatalf("结果不是合法 JSON: %v", err)
	}
	if len(m.Messages) < 3 {
		t.Fatalf("应有 人格 + 客户端system + user 三条，实际 %d", len(m.Messages))
	}
	// 第一条是我们的人格
	if m.Messages[0].Role != "system" || !strings.Contains(m.Messages[0].Content, "M0SS") {
		t.Errorf("第一条应是自己的提示词，实际 %+v", m.Messages[0])
	}
	// 整条结果里不能再出现身份行
	if strings.Contains(string(final), "powered by DeepSeek Harness") {
		t.Errorf("身份行没剥干净:\n%s", final)
	}
	// 客户端的业务内容要保留
	if !strings.Contains(string(final), "Use tools carefully") {
		t.Errorf("客户端业务内容被误删:\n%s", final)
	}
}

// inject+scrub 需要提示词正文（它要注入），不能像纯 scrub 那样省。
func TestConfigLoadRequiresTextForInjectScrub(t *testing.T) {
	c := Config{Mode: ModeInjectScrub}
	if _, err := c.Load(); err == nil {
		t.Error("inject+scrub 没有正文时应报错")
	}
	c2 := Config{Mode: ModeInjectScrub, Inline: "你是助手。"}
	text, err := c2.Load()
	if err != nil {
		t.Fatalf("有正文时应成功: %v", err)
	}
	if text != "你是助手。" {
		t.Errorf("正文取错: %q", text)
	}
}

// 纯 scrub 不需要正文（它是剥离模式）。
func TestConfigLoadScrubNeedsNothing(t *testing.T) {
	c := Config{Mode: ModeScrub}
	text, err := c.Load()
	if err != nil {
		t.Fatalf("scrub 不该要求正文: %v", err)
	}
	if text != "" {
		t.Errorf("scrub 不该返回正文，实际 %q", text)
	}
}
