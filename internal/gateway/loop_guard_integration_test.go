package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

// 通过 sseInspector 喂入复读帧（模拟真实流式转发路径），验证熔断接线正确。
func TestSSEInspectorTripsOnLoop(t *testing.T) {
	insp := &sseInspector{}
	insp.enableLoopGuard()
	frame := map[string]any{
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{"content": "I will continue with the task as planned.\n"},
		}},
	}
	b, _ := json.Marshal(frame)
	for i := 0; i < 300; i++ {
		insp.feed(append(append([]byte("data: "), b...), []byte("\n\n")...))
		if insp.isTripped() {
			if insp.tripped.Channel != "content" || insp.tripped.Reason != "repeat" {
				t.Errorf("熔断判定不对: %+v", insp.tripped)
			}
			return
		}
	}
	t.Fatal("复读帧应触发熔断")
}

// 正常多样帧不能误触发。
func TestSSEInspectorNoTripOnVaried(t *testing.T) {
	insp := &sseInspector{}
	insp.enableLoopGuard()
	for i := 0; i < 300; i++ {
		frame := map[string]any{
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{"content": "step " + string(rune('a'+i%26)) + " result " + string(rune('0'+i%10)) + "\n"},
			}},
		}
		b, _ := json.Marshal(frame)
		insp.feed(append(append([]byte("data: "), b...), []byte("\n\n")...))
	}
	if insp.isTripped() {
		t.Fatalf("多样输出不应触发熔断: %+v", insp.tripped)
	}
}

func TestSSEDeltaText(t *testing.T) {
	cases := []struct {
		data         string
		wantThink    string
		wantText     string
	}{
		{`{"choices":[{"delta":{"reasoning_content":"thinking...","content":"answer"}}]}`, "thinking...", "answer"},
		{`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}`, "", "hello"},
		{`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hmm"}}`, "hmm", ""},
		{`{"type":"response.output_text.delta","delta":"out"}`, "", "out"},
		{`{"type":"response.reasoning_text.delta","delta":"reason"}`, "reason", ""},
		{`not json`, "", ""},
	}
	for _, c := range cases {
		th, tx := sseDeltaText([]byte(c.data))
		if th != c.wantThink || tx != c.wantText {
			t.Errorf("sseDeltaText(%q) = (%q,%q), want (%q,%q)", c.data, th, tx, c.wantThink, c.wantText)
		}
	}
}

// run-on 检测用于诊断的词表不应泄漏长文本（预览最多几个词）。
func TestRunOnWordsBounded(t *testing.T) {
	s := strings.Repeat("alpha beta gamma delta ", 200)
	got := runOnWords(s)
	if got == nil {
		t.Fatal("应检测出 run-on")
	}
	if len(got) > 3 {
		t.Errorf("诊断词表应≤3，实际 %d", len(got))
	}
}
