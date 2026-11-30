package bridge

import (
	"encoding/json"
	"strings"
	"testing"
)

func mkChunk(reasoning, content, finish string, extra map[string]any) string {
	delta := map[string]any{}
	if reasoning != "" {
		delta["reasoning_content"] = reasoning
	}
	if content != "" {
		delta["content"] = content
	}
	for k, v := range extra {
		delta[k] = v
	}
	frame := map[string]any{
		"choices": []any{
			map[string]any{"index": 0, "delta": delta, "finish_reason": finish},
		},
	}
	b, _ := json.Marshal(frame)
	return string(b)
}

// 只有思考 + length 截断 → 应注入提示。
func TestTruncationInjects(t *testing.T) {
	s := &ThinkingTruncationState{}
	// 先来一段思考
	inj, _ := s.ObserveChunk(mkChunk("我在思考", "", "", nil))
	if inj != nil {
		t.Fatal("思考阶段不该注入")
	}
	// 最后一帧 length 结束
	inj, rewrite := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj == nil {
		t.Fatal("应注入提示帧")
	}
	if !rewrite {
		t.Error("应要求改写 finish_reason")
	}
	choices := inj["choices"].([]any)
	delta := choices[0].(map[string]any)["delta"].(map[string]any)
	if delta["content"] != ThinkingTruncationNotice {
		t.Errorf("提示内容不对: %v", delta["content"])
	}
	if choices[0].(map[string]any)["finish_reason"] != nil {
		t.Error("注入帧的 finish_reason 应为 null")
	}
}

// 有正文时不注入（正常回复被截断是另一回事）。
func TestTruncationNoInjectionWithContent(t *testing.T) {
	s := &ThinkingTruncationState{}
	s.ObserveChunk(mkChunk("思考", "", "", nil))
	s.ObserveChunk(mkChunk("", "正文", "", nil))
	inj, _ := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj != nil {
		t.Error("有正文不该注入")
	}
}

// 有工具调用时不注入。
func TestTruncationNoInjectionWithTools(t *testing.T) {
	s := &ThinkingTruncationState{}
	s.ObserveChunk(mkChunk("思考", "", "", nil))
	s.ObserveChunk(mkChunk("", "", "", map[string]any{
		"tool_calls": []any{map[string]any{"id": "c1"}},
	}))
	inj, _ := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj != nil {
		t.Error("有工具调用不该注入")
	}
}

// finish_reason 不是 length 时不注入。
func TestTruncationNoInjectionStop(t *testing.T) {
	s := &ThinkingTruncationState{}
	s.ObserveChunk(mkChunk("思考", "", "", nil))
	inj, _ := s.ObserveChunk(mkChunk("", "", "stop", nil))
	if inj != nil {
		t.Error("finish=stop 不该注入")
	}
}

// 从未出现思考时不注入。
func TestTruncationNoInjectionNoReasoning(t *testing.T) {
	s := &ThinkingTruncationState{}
	inj, _ := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj != nil {
		t.Error("没有思考不该注入")
	}
}

// 只注入一次。
func TestTruncationOnlyOnce(t *testing.T) {
	s := &ThinkingTruncationState{}
	s.ObserveChunk(mkChunk("思考", "", "", nil))
	inj1, _ := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj1 == nil {
		t.Fatal("首次应注入")
	}
	inj2, _ := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj2 != nil {
		t.Error("不该重复注入")
	}
}

// 有 error 时不注入。
func TestTruncationNoInjectionWithError(t *testing.T) {
	s := &ThinkingTruncationState{}
	s.ObserveChunk(mkChunk("思考", "", "", nil))
	frame := `{"error":{"message":"boom"},"choices":[{"delta":{},"finish_reason":"length"}]}`
	inj, _ := s.ObserveChunk(frame)
	if inj != nil {
		t.Error("有 error 不该注入")
	}
}

// refusal 也算「有实际内容」。
func TestTruncationNoInjectionWithRefusal(t *testing.T) {
	s := &ThinkingTruncationState{}
	s.ObserveChunk(mkChunk("思考", "", "", nil))
	s.ObserveChunk(mkChunk("", "", "", map[string]any{"refusal": "我不能回答"}))
	inj, _ := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj != nil {
		t.Error("有 refusal 不该注入")
	}
}

// [DONE] 与空串不处理。
func TestTruncationIgnoresDone(t *testing.T) {
	s := &ThinkingTruncationState{}
	if inj, _ := s.ObserveChunk("[DONE]"); inj != nil {
		t.Error("[DONE] 不该注入")
	}
	if inj, _ := s.ObserveChunk(""); inj != nil {
		t.Error("空串不该注入")
	}
}

// 解析不了的内容视为有异常，后续不干预。
func TestTruncationBadJSON(t *testing.T) {
	s := &ThinkingTruncationState{}
	s.ObserveChunk("{not valid json")
	inj, _ := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj != nil {
		t.Error("出现畸形内容后不该注入")
	}
}

// 多 choice 不干预。
func TestTruncationMultiChoice(t *testing.T) {
	s := &ThinkingTruncationState{}
	frame := `{"choices":[{"delta":{"reasoning_content":"x"},"finish_reason":""},{"delta":{},"finish_reason":"length"}]}`
	s.ObserveChunk(frame)
	inj, _ := s.ObserveChunk(mkChunk("", "", "length", nil))
	if inj != nil {
		t.Error("多 choice 不该注入")
	}
}

// 提示文本包含关键信息。
func TestTruncationNoticeText(t *testing.T) {
	if !strings.Contains(ThinkingTruncationNotice, "上限") {
		t.Errorf("提示应说明达到上限: %q", ThinkingTruncationNotice)
	}
}
