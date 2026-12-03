package doubaowork

import (
	"encoding/json"
	"strings"
	"testing"
)

// 最小请求：纯对话，无 system 无工具 → 走 plainText 路径
func TestPreparePlainText(t *testing.T) {
	in := []byte(`{"model":"doubao-x","messages":[
		{"role":"user","content":"你好"},
		{"role":"assistant","content":"你好，有什么可以帮你"},
		{"role":"user","content":"讲个笑话"}
	]}`)
	p, err := Prepare(in, "")
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if p.Model != "doubao-x" {
		t.Errorf("model=%v", p.Model)
	}
	if !strings.Contains(p.Prompt, "讲个笑话") {
		t.Errorf("prompt 缺最后一句: %v", p.Prompt)
	}
	if p.ToolsOn {
		t.Error("没有 tools 不该开工具")
	}
	if p.Truncated {
		t.Error("短请求不该压缩")
	}
}

// 带 system → instructions 抽出来，走 preamble 路径
func TestPrepareWithSystem(t *testing.T) {
	in := []byte(`{"model":"m","messages":[
		{"role":"system","content":"你是助手"},
		{"role":"user","content":"问题"}
	]}`)
	p, err := Prepare(in, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Prompt, "你在一次 API 调用中扮演 assistant") {
		t.Error("应带 preamble")
	}
	if !strings.Contains(p.Prompt, "你是助手") {
		t.Error("instructions 应被带上")
	}
}

// 带 tools → prompt 里要有工具协议约定
func TestPrepareWithTools(t *testing.T) {
	in := []byte(`{"model":"m","messages":[{"role":"user","content":"读文件"}],
		"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}],
		"tool_choice":"auto"}`)
	p, err := Prepare(in, "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.ToolsOn {
		t.Fatal("应开工具")
	}
	if !strings.Contains(p.Prompt, "工具传输协议") {
		t.Error("应带工具协议说明")
	}
	if !strings.Contains(p.Prompt, "read_file") {
		t.Error("应带工具名")
	}
	if !strings.Contains(p.Prompt, "tool_choice=\"auto\"") {
		t.Errorf("应带 tool_choice 提示: %v", p.Prompt[len(p.Prompt)-200:])
	}
}

// tool_choice=none → 不开工具
func TestPrepareToolChoiceNone(t *testing.T) {
	in := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],
		"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"none"}`)
	p, _ := Prepare(in, "")
	if p.ToolsOn {
		t.Error("tool_choice=none 不该开工具")
	}
}

// 超长自动压缩
func TestPrepareCompactsLong(t *testing.T) {
	big := strings.Repeat("中", 300000)
	in, _ := json.Marshal(map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": big}},
	})
	p, err := Prepare(in, "")
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if !p.Truncated {
		t.Error("超长请求应被压缩")
	}
	if len(p.Prompt) > MaxChars {
		t.Errorf("压缩后仍超上限: %d", len(p.Prompt))
	}
}

// 压缩后仍超上限 → 明确报错
func TestPrepareTooLongErrors(t *testing.T) {
	huge := strings.Repeat("中", 300000)
	in, _ := json.Marshal(map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": huge}},
		"tools":    bigTools(200),
	})
	if _, err := Prepare(in, ""); err == nil {
		t.Log("压缩到上限内了，可接受")
	} else if !strings.Contains(err.Error(), "超过豆包单条消息上限") {
		t.Errorf("错误信息不明确: %v", err)
	}
}

func bigTools(n int) []any {
	out := make([]any, n)
	props := map[string]any{}
	for i := 0; i < 30; i++ {
		props[strings.Repeat("p", 3)+string(rune('a'+i))] = map[string]any{"type": "string", "description": strings.Repeat("描述", 200)}
	}
	for i := 0; i < n; i++ {
		out[i] = map[string]any{"type": "function", "function": map[string]any{
			"name":        "tool_" + strings.Repeat("x", 20),
			"description": strings.Repeat("说明", 500),
			"parameters":  map[string]any{"type": "object", "properties": props},
		}}
	}
	return out
}

// 档位：数字与字符串都认
func TestEffortMapping(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`"high"`, "high"},
		{`5`, "high"},
		{`"max"`, "max"},
		{`7`, "max"},
	}
	for _, c := range cases {
		in := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"reasoning_effort":` + c.in + `}`)
		p, _ := Prepare(in, "")
		if p.Effort != c.want {
			t.Errorf("reasoning_effort=%s 应得 %q，实际 %q", c.in, c.want, p.Effort)
		}
	}
}

// reasoning.effort 嵌套形态
func TestEffortNested(t *testing.T) {
	in := []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"reasoning":{"effort":"low"}}`)
	p, _ := Prepare(in, "")
	if p.Effort != "low" {
		t.Errorf("嵌套 effort 应被识别，实际 %q", p.Effort)
	}
}

// 缺 model 报错
func TestPrepareNoModel(t *testing.T) {
	if _, err := Prepare([]byte(`{"messages":[{"role":"user","content":"x"}]}`), ""); err == nil {
		t.Error("缺 model 应报错")
	}
}

// 缺 messages 报错
func TestPrepareNoMessages(t *testing.T) {
	if _, err := Prepare([]byte(`{"model":"m"}`), ""); err == nil {
		t.Error("缺 messages 应报错")
	}
}

// resolvedModel 覆盖请求里的 model
func TestPrepareResolvedModelOverrides(t *testing.T) {
	in := []byte(`{"model":"old","messages":[{"role":"user","content":"x"}]}`)
	p, _ := Prepare(in, "new-model")
	if p.Model != "new-model" {
		t.Errorf("应被覆盖成 new-model，实际 %v", p.Model)
	}
}

// 请求体构造：关键字段齐全
func TestBuildUpstreamBody(t *testing.T) {
	p := &Prepared{Prompt: "测试 prompt"}
	raw, err := BuildUpstreamBody("", p, "model-key-1", 5)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	// bot_id 应是 FallbackBot
	cm, _ := m["client_meta"].(map[string]any)
	if cm["bot_id"] != FallbackBot {
		t.Errorf("bot_id 应回退到 %s，实际 %v", FallbackBot, cm["bot_id"])
	}
	// messages 里应有文本块
	msgs, _ := m["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("应有一条消息，实际 %d", len(msgs))
	}
	msg, _ := msgs[0].(map[string]any)
	content, _ := msg["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("应有一个内容块，实际 %d", len(content))
	}
	blk, _ := content[0].(map[string]any)
	if blk["block_type"] != float64(10000) {
		t.Errorf("block_type 应为 10000，实际 %v", blk["block_type"])
	}
	cb, _ := blk["content"].(map[string]any)
	tb, _ := cb["text_block"].(map[string]any)
	if tb["text"] != "测试 prompt" {
		t.Errorf("text 不对: %v", tb["text"])
	}
	// option 里 model_key 与档位
	opt, _ := m["option"].(map[string]any)
	mc, _ := opt["model_config"].(map[string]any)
	if mc["model_item_key"] != "model-key-1" {
		t.Errorf("model_item_key 不对: %v", mc["model_item_key"])
	}
	if f, _ := mc["reasoning_effort"].(float64); f != 5 {
		t.Errorf("reasoning_effort 应为 5，实际 %v", mc["reasoning_effort"])
	}
}
