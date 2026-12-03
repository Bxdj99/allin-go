package catpaw

import (
	"encoding/json"
	"testing"
)

// 基础：从 contextInfo.usage 读用量，prompt_tokens 要含缓存。
func TestUsageFromFrameIncludesCache(t *testing.T) {
	data := `{"contextInfo":{"usage":{"prompt_tokens":36,"completion_tokens":63,"cache_read_tokens":19200,"total_tokens":19299}}}`
	u := usageFromFrameRaw(data)
	if u == nil {
		t.Fatal("应当解析出用量")
	}
	// prompt = 36 + 19200 = 19236；但 total-output = 19299-63 = 19236，两者一致
	if got := u["prompt_tokens"]; got != int64(19236) {
		t.Errorf("prompt_tokens 应含缓存=19236，实际 %v", got)
	}
	if got := u["completion_tokens"]; got != int64(63) {
		t.Errorf("completion_tokens=63，实际 %v", got)
	}
	if got := u["total_tokens"]; got != int64(19299) {
		t.Errorf("total_tokens=19299，实际 %v", got)
	}
	d, ok := u["prompt_tokens_details"].(map[string]any)
	if !ok {
		t.Fatal("应带 prompt_tokens_details")
	}
	if d["cached_tokens"] != int64(19200) {
		t.Errorf("cached_tokens=19200，实际 %v", d["cached_tokens"])
	}
}

// 驼峰字段名兼容
func TestUsageFromFrameCamelCase(t *testing.T) {
	data := `{"contextInfo":{"promptTokens":10,"completionTokens":5,"cacheReadTokens":100}}`
	u := usageFromFrameRaw(data)
	if u == nil {
		t.Fatal("驼峰字段应能解析")
	}
	if got := u["prompt_tokens"]; got != int64(110) {
		t.Errorf("prompt 应含缓存=110，实际 %v", got)
	}
}

// 没有 contextInfo 时返回 nil，不能编数字
func TestUsageFromFrameAbsent(t *testing.T) {
	if u := usageFromFrameRaw(`{"message":{"content":[{"type":"text","text":"hi"}]}}`); u != nil {
		t.Errorf("没有用量信息时不该返回数字，实际 %v", u)
	}
}

// 两轮用量合计
func TestMergeTurnsSums(t *testing.T) {
	first := map[string]any{
		"prompt_tokens":     int64(4),
		"completion_tokens": int64(3),
		"total_tokens":      int64(7),
		"prompt_tokens_details": map[string]any{
			"cached_tokens": int64(1),
		},
	}
	second := map[string]any{
		"prompt_tokens":     int64(36),
		"completion_tokens": int64(63),
		"total_tokens":      int64(99),
		"prompt_tokens_details": map[string]any{
			"cached_tokens": int64(19200),
		},
	}
	got := mergeTurns([]map[string]any{first, second})
	if got == nil {
		t.Fatal("两轮应能合计")
	}
	if got["prompt_tokens"] != int64(40) {
		t.Errorf("prompt 合计=40，实际 %v", got["prompt_tokens"])
	}
	if got["completion_tokens"] != int64(66) {
		t.Errorf("completion 合计=66，实际 %v", got["completion_tokens"])
	}
	d, _ := got["prompt_tokens_details"].(map[string]any)
	if d["cached_tokens"] != int64(19201) {
		t.Errorf("cached 合计=19201，实际 %v", d["cached_tokens"])
	}
}

// 只有一轮直接用
func TestMergeTurnsSingle(t *testing.T) {
	one := map[string]any{"prompt_tokens": int64(5)}
	got := mergeTurns([]map[string]any{one})
	if got["prompt_tokens"] != int64(5) {
		t.Errorf("单轮应原样返回，实际 %v", got)
	}
}

// 一轮缺该维度时不硬凑合计，退回最后一轮的真实值（宁可少报也不虚报）。
func TestMergeTurnsPartialDimension(t *testing.T) {
	first := map[string]any{"prompt_tokens": int64(5)}
	second := map[string]any{"completion_tokens": int64(7)}
	got := mergeTurns([]map[string]any{first, second})
	// 两轮各缺一个维度 → 凑不出完整合计 → 退回最后一轮
	if got == nil {
		t.Fatal("凑不出合计时应退回最后一轮，而不是什么都不给")
	}
	if _, has := got["prompt_tokens"]; has {
		t.Errorf("凑不出合计时不该给出 prompt_tokens，实际 %v", got)
	}
	if got["completion_tokens"] != int64(7) {
		t.Errorf("应退回最后一轮的 completion_tokens=7，实际 %v", got["completion_tokens"])
	}
}

// 收尾的用量帧要真的写进 SSE（含 usage 字段、choices 为空）
func TestUsageFrameShape(t *testing.T) {
	var buf testWriter
	sw := newTestStream(&buf, "m")
	u := map[string]any{"prompt_tokens": int64(9), "completion_tokens": int64(1), "total_tokens": int64(10)}
	if err := sw.Usage(u); err != nil {
		t.Fatalf("写用量帧失败: %v", err)
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(trimSSE(buf.String())), &frame); err != nil {
		t.Fatalf("用量帧不是合法 JSON: %v (%s)", err, buf.String())
	}
	if frame["object"] != "chat.completion.chunk" {
		t.Errorf("object=%v", frame["object"])
	}
	choices, _ := frame["choices"].([]any)
	if len(choices) != 0 {
		t.Errorf("用量帧的 choices 必须为空数组，实际 %v", choices)
	}
	usage, ok := frame["usage"].(map[string]any)
	if !ok {
		t.Fatalf("缺少 usage 字段，实际 %v", frame)
	}
	if usage["prompt_tokens"] != float64(9) {
		t.Errorf("prompt_tokens=%v", usage["prompt_tokens"])
	}
}
