package qoder

import (
	"strings"
	"testing"
)

// 同一个种子每次得到同一个 ID。
func TestSessionIDForStable(t *testing.T) {
	id1 := SessionIDFor("conversation-1")
	id2 := SessionIDFor("conversation-1")
	if id1 != id2 {
		t.Errorf("同种子应得同 ID: %q vs %q", id1, id2)
	}
}

// 不同种子得到不同 ID。
func TestSessionIDForDistinct(t *testing.T) {
	a := SessionIDFor("a")
	b := SessionIDFor("b")
	if a == b {
		t.Errorf("不同种子不该得同 ID: %q", a)
	}
}

// 空种子用 "chat" 兜底，且仍稳定。
func TestSessionIDForEmpty(t *testing.T) {
	id1 := SessionIDFor("")
	id2 := SessionIDFor("")
	if id1 != id2 {
		t.Error("空种子也应稳定")
	}
	// 与显式 "chat" 一致
	if id1 != SessionIDFor("chat") {
		t.Errorf("空种子应等同 chat，实际 %q vs %q", id1, SessionIDFor("chat"))
	}
}

// ID 格式必须是 8-4-4-4-12。
func TestSessionIDForFormat(t *testing.T) {
	id := SessionIDFor("test")
	parts := strings.Split(id, "-")
	if len(parts) != 5 {
		t.Fatalf("应为 5 段，实际 %d: %q", len(parts), id)
	}
	want := []int{8, 4, 4, 4, 12}
	for i, w := range want {
		if len(parts[i]) != w {
			t.Errorf("第 %d 段应为 %d 字符，实际 %d: %q", i, w, len(parts[i]), id)
		}
	}
}

// TextOf：字符串直接返回。
func TestTextOfString(t *testing.T) {
	if got := TextOf("hello"); got != "hello" {
		t.Errorf("应返回 hello，实际 %q", got)
	}
}

// TextOf：多模态块拼接 text。
func TestTextOfBlocks(t *testing.T) {
	content := []any{
		map[string]any{"type": "text", "text": "第一段"},
		map[string]any{"type": "text", "text": "第二段"},
	}
	if got := TextOf(content); got != "第一段第二段" {
		t.Errorf("应拼接，实际 %q", got)
	}
}

// TextOf：跳过不含 text 的块（如图片）。
func TestTextOfSkipsNonText(t *testing.T) {
	content := []any{
		map[string]any{"type": "text", "text": "文字"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x"}},
	}
	if got := TextOf(content); got != "文字" {
		t.Errorf("应只取文字，实际 %q", got)
	}
}

// TextOf：nil 返回空串。
func TestTextOfNil(t *testing.T) {
	if got := TextOf(nil); got != "" {
		t.Errorf("nil 应返回空串，实际 %q", got)
	}
}

// TextOf：其它类型转字符串。
func TestTextOfOther(t *testing.T) {
	if got := TextOf(float64(42)); got != "42" {
		t.Errorf("数字应转 42，实际 %q", got)
	}
}

// TextOf：空数组返回空串。
func TestTextOfEmptyArray(t *testing.T) {
	if got := TextOf([]any{}); got != "" {
		t.Errorf("空数组应返回空串，实际 %q", got)
	}
}

// TextOf：数组里的非对象元素也要转。
func TestTextOfMixedArray(t *testing.T) {
	content := []any{
		"直接字符串",
		map[string]any{"text": "块内文字"},
	}
	got := TextOf(content)
	if !strings.Contains(got, "直接字符串") || !strings.Contains(got, "块内文字") {
		t.Errorf("应包含两者，实际 %q", got)
	}
}

// SanitizeReason：控制字符替换成 '?'。
func TestSanitizeReasonControlChars(t *testing.T) {
	got := SanitizeReason("a\nb\tc\x00d\x7fe")
	want := "a?b?c?d?e"
	if got != want {
		t.Errorf("应为 %q，实际 %q", want, got)
	}
}

// SanitizeReason：超长截断到 96。
func TestSanitizeReasonTruncate(t *testing.T) {
	long := strings.Repeat("x", 200)
	got := SanitizeReason(long)
	if len(got) != MaxReasonChars {
		t.Errorf("应截断到 %d，实际 %d", MaxReasonChars, len(got))
	}
}

// SanitizeReason：空串返回空串。
func TestSanitizeReasonEmpty(t *testing.T) {
	if got := SanitizeReason(""); got != "" {
		t.Errorf("空串应返回空串，实际 %q", got)
	}
}

// SanitizeReason：正常文本原样返回。
func TestSanitizeReasonNormal(t *testing.T) {
	s := "token expired: Unauthorized"
	if got := SanitizeReason(s); got != s {
		t.Errorf("应原样返回，实际 %q", got)
	}
}
