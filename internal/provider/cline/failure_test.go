package cline

import (
	"strings"
	"testing"
)

// 登录失效：401 保持 401。
func TestClassifySignedOut401(t *testing.T) {
	f := ClassifyFailure(401, `{"error":{"message":"unauthorized"}}`)
	if f.Status != 401 {
		t.Errorf("应为 401，实际 %d", f.Status)
	}
	if !strings.Contains(f.Error.Message, "登录已失效") {
		t.Errorf("文案应提示重新登录，实际 %q", f.Error.Message)
	}
}

// 关键：403 但整句是登录失效措辞 → 归一成 401。
func TestClassifySignedOut403Normalized(t *testing.T) {
	for _, msg := range []string{
		"unauthorized", "invalid token", "invalid_token", "sign in",
		"signin", "not signed in", "token expired", "access token expired",
	} {
		f := ClassifyFailure(403, `{"error":{"message":"`+msg+`"}}`)
		if f.Status != 401 {
			t.Errorf("403 + %q 应归一成 401，实际 %d", msg, f.Status)
		}
	}
}

// 关键：普通 403（权限/配额/参数）保持 403，不能当登录失效。
func TestClassifyNormal403Stays403(t *testing.T) {
	cases := []string{
		"max_tokens exceeds the limit",
		"only available via Cline product surfaces",
		"quota exceeded",
		"permission denied",
	}
	for _, msg := range cases {
		f := ClassifyFailure(403, `{"error":{"message":"`+msg+`"}}`)
		if f.Status == 401 {
			t.Errorf("普通 403（%q）不该归一成 401", msg)
		}
	}
}

// 订阅门槛：403 + 特定措辞。
func TestClassifyNotSubscribed(t *testing.T) {
	cases := []string{
		`{"error":{"code":"entitlement_error"}}`,
		`{"error":{"message":"the user is not subscribed to required model plan"}}`,
		`{"error":{"message":"no access to clinepass subscription models yet. subscribe to clinepass"}}`,
	}
	for _, body := range cases {
		f := ClassifyFailure(403, body)
		if f.Status != 403 {
			t.Errorf("%s 应为 403，实际 %d", body, f.Status)
		}
		if !strings.Contains(f.Error.Message, "ClinePass") {
			t.Errorf("文案应提到 ClinePass，实际 %q", f.Error.Message)
		}
	}
}

// 余额不足：402 或 insufficient_credits → 429。
func TestClassifyInsufficientCredits(t *testing.T) {
	cases := []struct {
		status int
		body   string
	}{
		{402, `{}`},
		{400, `{"error":{"code":"insufficient_credits"}}`},
		{400, `{"error":{"message":"insufficient_credits"}}`},
		{400, `{"error":{"message":"insufficient balance in your cline credits balance"}}`},
	}
	for _, c := range cases {
		f := ClassifyFailure(c.status, c.body)
		if f.Status != 429 {
			t.Errorf("status=%d body=%s 应为 429，实际 %d", c.status, c.body, f.Status)
		}
		if !strings.Contains(f.Error.Message, "余额不足") {
			t.Errorf("文案应提余额不足，实际 %q", f.Error.Message)
		}
	}
}

// 关键：credit 出现在 "credit card declined" 里不算余额不足。
func TestClassifyCreditCardNotBalance(t *testing.T) {
	f := ClassifyFailure(400, `{"error":{"message":"your credit card was declined"}}`)
	if f.Status == 429 {
		t.Errorf("信用卡被拒不该判余额不足，实际 %d", f.Status)
	}
}

// 限流：429 或整词短语。
func TestClassifyRateLimit(t *testing.T) {
	cases := []struct {
		status int
		body   string
	}{
		{429, `{}`},
		{400, `{"error":{"code":"spend_limit_exceeded"}}`},
		{400, `{"error":{"message":"rate limit reached"}}`},
		{400, `{"error":{"message":"too many requests"}}`},
		{400, `{"error":{"message":"quota exceeded"}}`},
		{400, `{"error":{"message":"spend limit hit"}}`},
	}
	for _, c := range cases {
		f := ClassifyFailure(c.status, c.body)
		if f.Status != 429 {
			t.Errorf("status=%d body=%s 应为 429，实际 %d", c.status, c.body, f.Status)
		}
	}
}

// providerOptions 路由拒绝。
func TestClassifyRoutingRejection(t *testing.T) {
	body := `{"error":{"message":"client-supplied \"providerOptions\" model routing is not supported"}}`
	f := ClassifyFailure(403, body)
	if f.Status != 403 {
		t.Errorf("应为 403，实际 %d", f.Status)
	}
	if !strings.Contains(f.Error.Message, "providerOptions") {
		t.Errorf("文案应提 providerOptions，实际 %q", f.Error.Message)
	}
}

// 顺序：401 + SPEND_LIMIT_EXCEEDED 仍是 401，不是 429。
func TestClassifyOrder401BeforeRate(t *testing.T) {
	f := ClassifyFailure(401, `{"error":{"code":"SPEND_LIMIT_EXCEEDED","message":"unauthorized"}}`)
	if f.Status != 401 {
		t.Errorf("登录失效应排在限流之前，应为 401，实际 %d", f.Status)
	}
}

// 非 4xx/5xx 归一成 502。
func TestClassifyInvalidStatus(t *testing.T) {
	f := ClassifyFailure(200, `{}`)
	if f.Status != 502 {
		t.Errorf("应为 502，实际 %d", f.Status)
	}
	f = ClassifyFailure(0, `{}`)
	if f.Status != 502 {
		t.Errorf("应为 502，实际 %d", f.Status)
	}
}

// 输出必须固定：type 恒为 cline_error。
func TestClassifyOutputShape(t *testing.T) {
	f := ClassifyFailure(500, `{"error":{"message":"boom"}}`)
	if f.Error.Type != "cline_error" {
		t.Errorf("type 应为 cline_error，实际 %q", f.Error.Type)
	}
	if f.Error.Code != f.Status {
		t.Errorf("code 应等于 status，实际 %d vs %d", f.Error.Code, f.Status)
	}
}

// 关键：绝不回显上游原文（可能含账号信息）。
func TestClassifyNeverEchoesUpstream(t *testing.T) {
	secret := "user-13800138000@example.com balance 1234.56"
	f := ClassifyFailure(400, `{"error":{"message":"`+secret+`"}}`)
	if strings.Contains(f.Error.Message, "13800138000") ||
		strings.Contains(f.Error.Message, "1234.56") ||
		strings.Contains(f.Error.Message, "example.com") {
		t.Errorf("不该回显上游原文，实际 %q", f.Error.Message)
	}
}

// 非 JSON 正文也能分类（按状态码）。
func TestClassifyNonJSON(t *testing.T) {
	f := ClassifyFailure(401, "plain text unauthorized")
	if f.Status != 401 {
		t.Errorf("401 应保持，实际 %d", f.Status)
	}
	f = ClassifyFailure(500, "<html>error</html>")
	if f.Status != 500 {
		t.Errorf("500 应保持，实际 %d", f.Status)
	}
}
