package gateway

import (
	"strings"
	"testing"
)

func TestLoopGuardRejectsShortSentenceLoop(t *testing.T) {
	g := NewLoopGuard()
	// 同一句话反复输出 300 次（窗口 256），应命中短句循环
	var tripped *loopTrip
	for i := 0; i < 300; i++ {
		if tr := g.Feed("", "I will continue with the task as planned.\n"); tr != nil {
			tripped = tr
			break
		}
	}
	if tripped == nil {
		t.Fatal("短句循环应命中")
	}
	if tripped.Reason != "repeat" {
		t.Errorf("应为 repeat, got %s", tripped.Reason)
	}
}

func TestLoopGuardRejectsRunOn(t *testing.T) {
	g := NewLoopGuard()
	// 无断句、极小词表高频重复，连续 2 个 4096 字符单元
	chunk := strings.Repeat("the quick brown fox jumps over the lazy dog ", 120) // > 4096
	for i := 0; i < 3; i++ {
		if tr := g.Feed("", chunk); tr != nil {
			if tr.Reason != "run-on" {
				t.Errorf("应为 run-on, got %s", tr.Reason)
			}
			return
		}
	}
	t.Fatal("run-on 长复读应命中")
}

func TestLoopGuardAllowsNormalCode(t *testing.T) {
	g := NewLoopGuard()
	// 正常代码输出：大量重复的关键字/符号，但有字母词且结构多样，不应误杀
	lines := []string{
		"func main() {",
		"\tfor i := 0; i < n; i++ {",
		"\t\tif err != nil { return err }",
		"\t\tfmt.Println(i)",
		"\t}",
		"}",
	}
	for i := 0; i < 100; i++ {
		for _, ln := range lines {
			if tr := g.Feed("", ln+"\n"); tr != nil {
				t.Fatalf("正常代码不应误杀: 第 %d 轮 %s (%s)", i, ln, tr.Reason)
			}
		}
	}
}

func TestLoopGuardAllowsVariedProse(t *testing.T) {
	g := NewLoopGuard()
	// 多样输出：不同句子，不应误杀
	words := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliet"}
	for i := 0; i < 300; i++ {
		line := words[i%len(words)] + " is step number " + string(rune('A'+i%26)) + "\n"
		if tr := g.Feed("", line); tr != nil {
			t.Fatalf("多样输出不应误杀: 第 %d 轮 (%s)", i, tr.Reason)
		}
	}
}

func TestLoopGuardAllowsHexAndNumbers(t *testing.T) {
	g := NewLoopGuard()
	// 十六进制/数字表格：hasWord 应判定为「无字母词」，不纳入循环
	for i := 0; i < 300; i++ {
		line := "0x1F4A 0x00FF 0xABCD 12345 67890\n"
		if tr := g.Feed("", line); tr != nil {
			t.Fatalf("纯数字/十六进制不应误杀 (%s)", tr.Reason)
		}
	}
}

func TestLoopGuardSeparatesChannels(t *testing.T) {
	g := NewLoopGuard()
	// thinking 与 content 独立计数：各 150 次不足以各自触发（窗口 256）
	for i := 0; i < 150; i++ {
		if tr := g.Feed("thinking text here\n", "content text here\n"); tr != nil {
			t.Fatalf("两个通道各 150 次不应误杀 (%s)", tr.Reason)
		}
	}
}

func TestHasWord(t *testing.T) {
	cases := []struct {
		s    string
		want bool
	}{
		{"hello world", true},
		{"12345 67890", false},
		{"0x1F4A", false}, // 字母+数字混在同一 token，hasWord 要求纯字母词
		{"========", false},
		{"················", false},
		{"用户 123", true}, // 中文是字母
		{"！！！", false},
	}
	for _, c := range cases {
		if got := hasWord(c.s); got != c.want {
			t.Errorf("hasWord(%q)=%v want %v", c.s, got, c.want)
		}
	}
}
