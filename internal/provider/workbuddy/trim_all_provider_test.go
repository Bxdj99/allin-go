package workbuddy

import (
	"encoding/json"
	"strings"
	"testing"
)

// 构造一个 OpenAI 形态的大请求：N 组工具调用，每组带大块 tool 结果。
func buildOpenAIBigBody(groups int, payload int) []byte {
	var msgs []map[string]any
	msgs = append(msgs, map[string]any{"role": "system", "content": "你是助手"})
	msgs = append(msgs, map[string]any{"role": "user", "content": "开始长任务"})
	big := strings.Repeat("中", payload)
	for i := 0; i < groups; i++ {
		id := "call_" + strings.Repeat("x", 3) + string(rune('a'+i%26)) + string(rune('a'+i/26))
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": "", "tool_calls": []map[string]any{
				{"id": id, "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{}"}},
			}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": big},
		)
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "总结一下"})
	b, _ := json.Marshal(map[string]any{"model": "trae-cn/deepseek-v4.1-flash", "messages": msgs, "stream": true})
	return b
}

// 构造 Anthropic 形态：system 在顶层，工具用 tool_use / tool_result block。
func buildAnthropicBigBody(groups int, payload int) []byte {
	var msgs []map[string]any
	msgs = append(msgs, map[string]any{"role": "user", "content": "开始长任务"})
	big := strings.Repeat("中", payload)
	for i := 0; i < groups; i++ {
		id := "toolu_" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": []map[string]any{
				{"type": "tool_use", "id": id, "name": "read_file", "input": map[string]any{}},
			}},
			map[string]any{"role": "user", "content": []map[string]any{
				{"type": "tool_result", "tool_use_id": id, "content": big},
			}},
		)
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "总结一下"})
	b, _ := json.Marshal(map[string]any{
		"model":    "loomy/claude-x",
		"system":   strings.Repeat("指令", 2000),
		"messages": msgs,
		"stream":   true,
	})
	return b
}

// 核心回归：6.29MB 这个实测必挂的体积，必须被字节闸压到 4MiB 以内。
func TestTrimToBodyBytesKills6293(t *testing.T) {
	// 每片 30000 字 × 100 组 ≈ 3M 字符 → JSON 后约 9MB，超过实测的 6.29MB
	body := buildOpenAIBigBody(100, 30000)
	t.Logf("原始 %d 字节", len(body))
	if len(body) < 6_000_000 {
		t.Fatalf("构造的请求不够大：%d", len(body))
	}

	res, err := TrimToBodyBytes(body, 0, DefaultBodyByteCeiling)
	if err != nil {
		t.Fatalf("裁剪失败: %v", err)
	}
	t.Logf("裁剪后 %d 字节，%d → %d tokens，丢 %d 条",
		len(res.Body), res.Before, res.Estimated, res.Dropped)

	if len(res.Body) > DefaultBodyByteCeiling {
		t.Fatalf("字节闸没生效：%d > %d", len(res.Body), DefaultBodyByteCeiling)
	}
	if !res.Trimmed {
		t.Error("Trimmed 应为 true")
	}

	// 结构必须仍然合法
	var m map[string]json.RawMessage
	if err := json.Unmarshal(res.Body, &m); err != nil {
		t.Fatalf("裁剪产物不是合法 JSON: %v", err)
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(m["messages"], &msgs); err != nil {
		t.Fatalf("messages 解析失败: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatal("messages 被清空")
	}
	// 最后一条必须是本次问题
	var last struct {
		Role string `json:"role"`
	}
	json.Unmarshal(msgs[len(msgs)-1], &last)
	if last.Role != "user" {
		t.Errorf("最后一条应为 user，实际 %s", last.Role)
	}
}

// 字节闸关掉时行为不变（maxBytes<=0）。
func TestTrimToBodyBytesDisabled(t *testing.T) {
	body := buildOpenAIBigBody(5, 100)
	res, err := TrimToBodyBytes(body, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Body) != len(body) {
		t.Errorf("不该动请求体：%d → %d", len(body), len(res.Body))
	}
}

// Anthropic 形态：顶层 system 必须计入总量，否则永远不触发裁剪。
func TestAnthropicTopSystemCounted(t *testing.T) {
	// messages 很小，但顶层 system 极大
	msgs := []map[string]any{
		{"role": "user", "content": "问题"},
	}
	mb, _ := json.Marshal(msgs)
	sys := strings.Repeat("中", 1_200_000) // 约 120 万 token
	sysb, _ := json.Marshal(sys)
	body := []byte(`{"model":"x","system":` + string(sysb) + `,"messages":` + string(mb) + `}`)

	res, err := TrimContextTo(body, 0)
	if err != nil {
		t.Fatalf("裁剪失败: %v", err)
	}
	if !res.Trimmed {
		t.Fatal("顶层 system 超预算却没触发裁剪")
	}
	if res.Before < 1_000_000 {
		t.Errorf("Before 应包含顶层 system，实际 %d", res.Before)
	}
}

// Anthropic 形态：裁剪后 tool_use / tool_result 必须仍然配对。
func TestAnthropicTrimKeepsPairs(t *testing.T) {
	body := buildAnthropicBigBody(40, 20000)
	t.Logf("原始 %d 字节", len(body))
	res, err := TrimToBodyBytes(body, 300_000, DefaultBodyByteCeiling)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("裁剪后 %d 字节，丢 %d 条", len(res.Body), res.Dropped)

	var m map[string]json.RawMessage
	json.Unmarshal(res.Body, &m)
	var msgs []json.RawMessage
	json.Unmarshal(m["messages"], &msgs)

	declared := map[string]bool{}
	answered := map[string]bool{}
	for _, raw := range msgs {
		var x struct {
			Content json.RawMessage `json:"content"`
		}
		json.Unmarshal(raw, &x)
		var blocks []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			ToolUseID string `json:"tool_use_id"`
		}
		if json.Unmarshal(x.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			switch b.Type {
			case "tool_use":
				declared[b.ID] = true
			case "tool_result":
				answered[b.ToolUseID] = true
			}
		}
	}
	for id := range declared {
		if !answered[id] {
			t.Errorf("tool_use %s 没有对应 tool_result（配对断裂）", id)
		}
	}
	for id := range answered {
		if !declared[id] {
			t.Errorf("tool_result %s 找不到声明（孤立结果）", id)
		}
	}

	// 角色必须交替
	prev := ""
	for i, raw := range msgs {
		var x struct {
			Role string `json:"role"`
		}
		json.Unmarshal(raw, &x)
		if x.Role == "assistant" && prev == "assistant" {
			t.Errorf("第 %d 条连续 assistant（角色未交替）", i)
		}
		if x.Role == "user" && prev == "user" {
			t.Errorf("第 %d 条连续 user（角色未交替）", i)
		}
		prev = x.Role
	}
	if len(msgs) > 0 {
		var first struct {
			Role string `json:"role"`
		}
		json.Unmarshal(msgs[0], &first)
		if first.Role == "assistant" {
			t.Error("第一条不能是 assistant")
		}
	}
}

// 非文本 block 不许被 shrinkMessage 压成纯文本。
func TestShrinkSkipsNonTextBlocks(t *testing.T) {
	raw := json.RawMessage(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"` +
		strings.Repeat("x", 5000) + `"}]}`)
	out, ok := shrinkMessage(raw, 100)
	if ok {
		t.Fatalf("含 tool_result 的消息不该被截断，却返回了 %d 字节", len(out))
	}
}

// OpenAI 形态仍然只走旧逻辑（不能误判成 Anthropic）。
func TestIsAnthropicDetect(t *testing.T) {
	openai := buildOpenAIBigBody(2, 50)
	var m map[string]json.RawMessage
	json.Unmarshal(openai, &m)
	var msgs []json.RawMessage
	json.Unmarshal(m["messages"], &msgs)
	if isAnthropicMessages(msgs) {
		t.Error("OpenAI 形态被误判成 Anthropic")
	}

	anth := buildAnthropicBigBody(2, 50)
	json.Unmarshal(anth, &m)
	json.Unmarshal(m["messages"], &msgs)
	if !isAnthropicMessages(msgs) {
		t.Error("Anthropic 形态没被识别出来")
	}
}
