package workbuddy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// 造一个含 N 组工具调用的请求
func buildToolConv(n int, toolChars int) []byte {
	var msgs []map[string]any
	msgs = append(msgs, map[string]any{"role": "user", "content": "开始任务"})
	big := strings.Repeat("x", toolChars)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": "", "tool_calls": []map[string]any{
				{"id": id, "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{}"}},
			}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": big},
		)
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "最后问题"})
	b, _ := json.Marshal(map[string]any{"model": "m", "messages": msgs})
	return b
}

func checkPairsOK(t *testing.T, body []byte) {
	t.Helper()
	var m map[string]json.RawMessage
	json.Unmarshal(body, &m)
	var msgs []json.RawMessage
	json.Unmarshal(m["messages"], &msgs)

	declared := map[string]bool{}
	for _, raw := range msgs {
		var x struct {
			ToolCalls []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		}
		json.Unmarshal(raw, &x)
		for _, c := range x.ToolCalls {
			declared[c.ID] = true
		}
	}
	for _, raw := range msgs {
		var x struct {
			Role   string `json:"role"`
			ToolID string `json:"tool_call_id"`
		}
		json.Unmarshal(raw, &x)
		if x.Role == "tool" && !declared[x.ToolID] {
			t.Fatalf("压缩后出现孤立 tool 结果: %s", x.ToolID)
		}
	}
}

func TestCompressReducesSize(t *testing.T) {
	body := buildToolConv(20, 3000)
	out, n := CompressHistory(body)
	t.Logf("原始 %d 字节 → 压缩后 %d 字节，压缩 %d 组", len(body), len(out), n)
	if n == 0 {
		t.Fatal("应压缩掉一些工具组")
	}
	if len(out) >= len(body) {
		t.Fatal("压缩后体积应减小")
	}
	checkPairsOK(t, out)
}

// 关键：压缩后配对必须完好，否则上游 11148
func TestCompressKeepsPairing(t *testing.T) {
	for _, groups := range []int{10, 20, 50} {
		body := buildToolConv(groups, 2500)
		out, n := CompressHistory(body)
		checkPairsOK(t, out)
		t.Logf("%d 组 → 压缩 %d 组，配对完好", groups, n)
	}
}

// 组数很少时不该动
func TestCompressSkipsShortConversation(t *testing.T) {
	body := buildToolConv(3, 3000)
	out, n := CompressHistory(body)
	if n != 0 {
		t.Fatalf("组数少时不该压缩，实际压了 %d 组", n)
	}
	if string(out) != string(body) {
		t.Fatal("未压缩时应原样返回")
	}
}

// 最近几组必须保留原文（当前任务上下文）
func TestCompressKeepsRecentGroups(t *testing.T) {
	const groups = 20
	body := buildToolConv(groups, 3000)
	out, _ := CompressHistory(body)

	var m map[string]json.RawMessage
	json.Unmarshal(out, &m)
	var msgs []json.RawMessage
	json.Unmarshal(m["messages"], &msgs)

	// 按顺序收集 tool 结果内容：前 14 组应是摘要，最近 6 组应保留 3000 字原文。
	var contents []string
	for _, raw := range msgs {
		var x struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		json.Unmarshal(raw, &x)
		if x.Role != "tool" {
			continue
		}
		var s string
		json.Unmarshal(x.Content, &s)
		contents = append(contents, s)
	}
	if len(contents) != groups {
		t.Fatalf("tool 结果应保留 %d 条，实际 %d", groups, len(contents))
	}
	for i, s := range contents {
		if i >= groups-6 {
			if len(s) != 3000 {
				t.Fatalf("最近 6 组应保留原文，第 %d 条只剩 %d 字", i, len(s))
			}
			continue
		}
		if !strings.Contains(s, "原始内容已省略") {
			t.Fatalf("较早的组应被摘要，第 %d 条仍是 %d 字原文", i, len(s))
		}
	}
}

// 压缩结果应能通过 Prepare 与裁剪而不报错
func TestCompressThenPipeline(t *testing.T) {
	body := buildToolConv(20, 3000)
	compressed, _ := CompressHistory(body)
	prepared, err := Prepare(compressed, "")
	if err != nil {
		t.Fatalf("压缩后 Prepare 失败: %v", err)
	}
	trimmed, err := TrimContext(prepared)
	if err != nil {
		t.Fatalf("压缩后裁剪失败: %v", err)
	}
	checkPairsOK(t, trimmed.Body)
	t.Logf("压缩 %d → Prepare %d → 裁剪 %d 字节", len(compressed), len(prepared), len(trimmed.Body))
}

// 回归（2026-12-11）：摘要必须写在 tool 结果里，不能变成 assistant 文本。
// 模型会把 assistant 摘要当成自己的上一句话复读并 end_turn，整轮空转。
func TestCompressSummaryLivesInToolResult(t *testing.T) {
	body := buildToolConv(20, 3000)
	out, n := CompressHistory(body)
	if n == 0 {
		t.Fatal("应压缩掉一些工具组")
	}
	var m map[string]json.RawMessage
	json.Unmarshal(out, &m)
	var msgs []json.RawMessage
	json.Unmarshal(m["messages"], &msgs)

	inTool := 0
	for _, raw := range msgs {
		var x struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		json.Unmarshal(raw, &x)
		var s string
		if json.Unmarshal(x.Content, &s) != nil {
			continue
		}
		if !strings.Contains(s, "原始内容已省略") {
			continue
		}
		if x.Role == "assistant" {
			t.Fatalf("摘要不应是 assistant 文本：%s", s)
		}
		if x.Role == "tool" {
			inTool++
		}
	}
	if inTool == 0 {
		t.Fatal("摘要应写在 tool 结果里")
	}
	checkPairsOK(t, out)
}

// 压缩组的 tool_calls 声明必须原样保留，否则 WorkBuddy 签名会对不上。
func TestCompressKeepsToolCallDeclarations(t *testing.T) {
	const groups = 20
	body := buildToolConv(groups, 3000)
	out, _ := CompressHistory(body)
	var m map[string]json.RawMessage
	json.Unmarshal(out, &m)
	var msgs []json.RawMessage
	json.Unmarshal(m["messages"], &msgs)

	ids := map[string]bool{}
	for _, raw := range msgs {
		var x struct {
			ToolCalls []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		}
		json.Unmarshal(raw, &x)
		for _, c := range x.ToolCalls {
			ids[c.ID] = true
		}
	}
	if len(ids) != groups {
		t.Fatalf("tool_calls 声明应保留 %d 个，实际 %d", groups, len(ids))
	}
}
