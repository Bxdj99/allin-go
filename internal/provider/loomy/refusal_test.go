package loomy

import (
	"strings"
	"testing"
)

// JSON 判断：含 json 且不含 event-stream。
func TestIsJSONResponse(t *testing.T) {
	ok := []string{"application/json", "application/json; charset=utf-8", "text/json"}
	for _, ct := range ok {
		if !IsJSONResponse(ct) {
			t.Errorf("%q 应判 JSON", ct)
		}
	}
	bad := []string{"", "text/event-stream", "text/plain", "text/event-stream; charset=utf-8"}
	for _, ct := range bad {
		if IsJSONResponse(ct) {
			t.Errorf("%q 不该判 JSON", ct)
		}
	}
}

// 正常聊天回复（含 choices）不该判拒答。
func TestBusinessCodeNormalReply(t *testing.T) {
	body := []byte(`{"choices":[{"message":{"content":"hi"}}]}`)
	if code := BusinessCode(body, -1); code != "" {
		t.Errorf("含 choices 不该判拒答，实际 %q", code)
	}
}

// 过期业务码要能提取。
func TestBusinessCodeExpired(t *testing.T) {
	for _, c := range []string{"020002", "100002"} {
		body := []byte(`{"code":"` + c + `","msg":"session expired"}`)
		code := BusinessCode(body, -1)
		if code != c {
			t.Errorf("应提取 %q，实际 %q", c, code)
		}
		if !RefusalExpired(code) {
			t.Errorf("%q 应判过期", code)
		}
	}
}

// 其它业务码能提取但不算过期。
func TestBusinessCodeOther(t *testing.T) {
	body := []byte(`{"code":"123456"}`)
	code := BusinessCode(body, -1)
	if code != "123456" {
		t.Errorf("应提取 123456，实际 %q", code)
	}
	if RefusalExpired(code) {
		t.Error("123456 不该判过期")
	}
}

// 数字形式的业务码也要能提取。
func TestBusinessCodeNumeric(t *testing.T) {
	body := []byte(`{"code":20002}`)
	if code := BusinessCode(body, -1); code != "20002" {
		t.Errorf("应提取 20002，实际 %q", code)
	}
	// 100002 以数字形式给出
	body = []byte(`{"code":100002}`)
	code := BusinessCode(body, -1)
	if code != "100002" {
		t.Errorf("应提取 100002，实际 %q", code)
	}
	if !RefusalExpired(code) {
		t.Error("100002 应判过期")
	}
}

// 超限响应体不判。
func TestBusinessCodeTooLarge(t *testing.T) {
	body := []byte(strings.Repeat("x", RefusalBodyLimit+1))
	if code := BusinessCode(body, -1); code != "" {
		t.Errorf("超限不该判，实际 %q", code)
	}
}

// 长度不符不判（可能被截断）。
func TestBusinessCodeLengthMismatch(t *testing.T) {
	body := []byte(`{"code":"100002"}`)
	if code := BusinessCode(body, 999); code != "" {
		t.Errorf("长度不符不该判，实际 %q", code)
	}
}

// 非 JSON 不判。
func TestBusinessCodeNotJSON(t *testing.T) {
	if code := BusinessCode([]byte("not json"), -1); code != "" {
		t.Errorf("非 JSON 不该判，实际 %q", code)
	}
	if code := BusinessCode([]byte(`<html></html>`), -1); code != "" {
		t.Errorf("HTML 不该判，实际 %q", code)
	}
}

// 没有 code 字段不判。
func TestBusinessCodeMissing(t *testing.T) {
	if code := BusinessCode([]byte(`{"msg":"ok"}`), -1); code != "" {
		t.Errorf("没有 code 不该判，实际 %q", code)
	}
}
