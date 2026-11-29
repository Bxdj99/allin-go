package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// 从常见的会话头取值。
func TestSessionFromHeadersBasic(t *testing.T) {
	h := http.Header{}
	h.Set("x-session-id", "sess-123")
	if got := SessionFromHeaders(h); got != "sess-123" {
		t.Errorf("应取到 sess-123，实际 %q", got)
	}
}

// 头名大小写不敏感。
func TestSessionFromHeadersCaseInsensitive(t *testing.T) {
	h := http.Header{}
	h.Set("X-Session-Id", "sess-abc")
	if got := SessionFromHeaders(h); got != "sess-abc" {
		t.Errorf("应大小写不敏感，实际 %q", got)
	}
}

// 优先级：前面的头优先。
func TestSessionFromHeadersPriority(t *testing.T) {
	h := http.Header{}
	h.Set("x-magpie-session", "magpie-1")
	h.Set("x-session-id", "generic-1")
	if got := SessionFromHeaders(h); got != "magpie-1" {
		t.Errorf("应优先 x-magpie-session，实际 %q", got)
	}
}

// 没有会话头时返回空串（不推断）。
func TestSessionFromHeadersEmpty(t *testing.T) {
	h := http.Header{}
	h.Set("user-agent", "curl")
	if got := SessionFromHeaders(h); got != "" {
		t.Errorf("没有会话头应返回空串，实际 %q", got)
	}
}

// 只有 thread 时用 thread 当 session。
func TestSessionFromHeadersThreadOnly(t *testing.T) {
	h := http.Header{}
	h.Set("thread-id", "thread-1")
	if got := SessionFromHeaders(h); got != "thread-1" {
		t.Errorf("应退回 thread，实际 %q", got)
	}
}

// session + thread 要组合成 JSON 数组。
func TestSessionFromHeadersWithThread(t *testing.T) {
	h := http.Header{}
	h.Set("x-session-id", "s1")
	h.Set("thread-id", "t1")
	got := SessionFromHeaders(h)
	var arr []string
	if err := json.Unmarshal([]byte(got), &arr); err != nil {
		t.Fatalf("应是 JSON 数组，实际 %q: %v", got, err)
	}
	if len(arr) != 3 || arr[0] != "s1" || arr[1] != "t1" {
		t.Errorf("数组内容不对: %v", arr)
	}
}

// 含控制字符的值要丢弃。
func TestSessionFromHeadersRejectsControlChars(t *testing.T) {
	h := http.Header{}
	h.Set("x-session-id", "bad\x01value")
	if got := SessionFromHeaders(h); got != "" {
		t.Errorf("含控制字符应丢弃，实际 %q", got)
	}
}

// 超长值要丢弃。
func TestSessionFromHeadersRejectsTooLong(t *testing.T) {
	h := http.Header{}
	h.Set("x-session-id", strings.Repeat("x", 600))
	if got := SessionFromHeaders(h); got != "" {
		t.Errorf("超长应丢弃，实际 %q", got)
	}
}

// 从请求体取会话标识。
func TestSessionFromBody(t *testing.T) {
	cases := []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"conversation_id": "conv-1"}, "conv-1"},
		{map[string]any{"session_id": "sess-1"}, "sess-1"},
		{map[string]any{"metadata": map[string]any{"session_id": "meta-1"}}, "meta-1"},
		{map[string]any{"thread_id": "t-1"}, "t-1"},
	}
	for _, c := range cases {
		if got := SessionFromBody(c.body); got != c.want {
			t.Errorf("body=%v 应为 %q，实际 %q", c.body, c.want, got)
		}
	}
}

// Claude Code 的 user_id 里嵌 session uuid。
func TestSessionFromBodyClaudeUserID(t *testing.T) {
	body := map[string]any{
		"metadata": map[string]any{
			"user_id": "user_abc123_session_550e8400-e29b-41d4-a716-446655440000",
		},
	}
	got := SessionFromBody(body)
	if got != "550e8400-e29b-41d4-a716-446655440000" {
		t.Errorf("应提取 uuid，实际 %q", got)
	}
}

// user_id 是 JSON 字符串时也要解。
func TestSessionFromBodyNestedJSONUserID(t *testing.T) {
	body := map[string]any{
		"metadata": map[string]any{
			"user_id": `{"session_id":"inner-1"}`,
		},
	}
	got := SessionFromBody(body)
	if got != "inner-1" {
		t.Errorf("应解出 inner-1，实际 %q", got)
	}
}

// 没有会话标识时返回空串。
func TestSessionFromBodyEmpty(t *testing.T) {
	if got := SessionFromBody(map[string]any{"model": "x"}); got != "" {
		t.Errorf("应返回空串，实际 %q", got)
	}
	if got := SessionFromBody(nil); got != "" {
		t.Errorf("nil 应返回空串，实际 %q", got)
	}
}

// session + thread 组合。
func TestSessionFromBodyWithThread(t *testing.T) {
	body := map[string]any{
		"conversation_id": "c1",
		"thread_id":       "t1",
	}
	got := SessionFromBody(body)
	var arr []string
	if err := json.Unmarshal([]byte(got), &arr); err != nil {
		t.Fatalf("应是 JSON 数组，实际 %q", got)
	}
	if arr[0] != "c1" || arr[1] != "t1" {
		t.Errorf("内容不对: %v", arr)
	}
}
