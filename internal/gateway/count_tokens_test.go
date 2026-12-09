package gateway

import "testing"

func TestEstimateTokensCJK(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"abcd", 1},
		{"abcdefgh", 2},
		{"你好", 2},
		{"你好世界", 4},
		{"你好ab", 3}, // 2 CJK + 2/4 -> 2 + 1
	}
	for _, c := range cases {
		if got := estimateTokens(c.in); got != c.want {
			t.Errorf("estimateTokens(%q)=%d，期望 %d", c.in, got, c.want)
		}
	}
}

// 图片块里的 base64 不能被当成文本计入，否则一张图会把上下文估算成几十万。
func TestTextOfSkipsNonTextBlocks(t *testing.T) {
	v := []any{
		map[string]any{"type": "text", "text": "看看这张图"},
		map[string]any{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": "image/png", "data": "AAAA",
		}},
	}
	if got := textOf(v); got != "看看这张图\n" {
		t.Fatalf("textOf=%q", got)
	}
	if got := textOf("直接字符串"); got != "直接字符串" {
		t.Fatalf("字符串内容应原样返回: %q", got)
	}
}
