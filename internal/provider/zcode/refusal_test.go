package zcode

import (
	"testing"
	"time"
)

// 只认白名单里的 URL。
func TestTrustedOrigin(t *testing.T) {
	ok := []string{
		"https://zcode.z.ai/api/v1/zcode-plan/anthropic/v1/messages",
		"https://api.z.ai/api/anthropic/v1/messages",
		"https://api.z.ai/api/coding/paas/v4/chat/completions",
		"https://open.bigmodel.cn/api/coding/paas/v4/messages",
	}
	for _, u := range ok {
		if trustedOrigin(u) == "" {
			t.Errorf("%s 应可信", u)
		}
	}
	bad := []string{
		"http://zcode.z.ai/api/v1/zcode-plan/anthropic/v1/messages",            // 非 https
		"https://evil.com/api/v1/zcode-plan/anthropic/v1/messages",             // 非白名单 host
		"https://zcode.z.ai/other/path",                                        // 非白名单 path
		"https://zcode.z.ai/api/v1/zcode-plan/anthropic/v1/messages?x=1",       // 带 query
		"https://user:pass@zcode.z.ai/api/v1/zcode-plan/anthropic/v1/messages", // 带 userinfo
		"https://zcode.z.ai:8443/api/v1/zcode-plan/anthropic/v1/messages",      // 非 443
	}
	for _, u := range bad {
		if trustedOrigin(u) != "" {
			t.Errorf("%s 不该可信", u)
		}
	}
}

// 拒答分类。
func TestClassifyRefusal(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   RefusalKind
	}{
		{200, "", RefusalNone},
		{201, "ok", RefusalNone},
		{400, `{"code":3012}`, RefusalAccount},
		{400, `{"code":"3012"}`, RefusalAccount},
		{400, `{"error":{"code":3012}}`, RefusalAccount},
		// 边缘拦截
		{403, `<html><body>errors.aliyun.com</body></html>`, RefusalEdge},
		{429, `<!DOCTYPE html><html>cloudflare error 1020</html>`, RefusalEdge},
		// 405 但不像拦截 → UNKNOWN
		{405, "method not allowed", RefusalUnknown},
		// 普通 500 不判拒答
		{500, "internal error", RefusalNone},
	}
	for _, c := range cases {
		if got := ClassifyRefusal(c.status, c.body); got != c.want {
			t.Errorf("status=%d body=%.40s 应为 %s，实际 %s",
				c.status, c.body, c.want, got)
		}
	}
}

// 观察到账号拒答后，Before 应返回冷却。
func TestRefusalObserveThenBlock(t *testing.T) {
	p := NewRefusalPolicy()
	u := "https://api.z.ai/api/anthropic/v1/messages"

	// 一开始不冷却
	if hold := p.Before(u, "acct1", "net1"); hold != nil {
		t.Fatalf("初始不该冷却，实际 %+v", hold)
	}
	// 观察到 3012
	kind := p.Observe(u, "acct1", "net1", 400, `{"code":3012}`)
	if kind != RefusalAccount {
		t.Fatalf("应判账号拒答，实际 %s", kind)
	}
	// 之后应被拦
	hold := p.Before(u, "acct1", "net1")
	if hold == nil {
		t.Fatal("应处于冷却中")
	}
	if hold.Kind != RefusalAccount {
		t.Errorf("冷却类型应为 account，实际 %s", hold.Kind)
	}
	if hold.RetryAfter <= 0 || hold.RetryAfter > refusalHold {
		t.Errorf("剩余时间不合理: %v", hold.RetryAfter)
	}
}

// 账号冷却不影响其它账号。
func TestRefusalAccountIsolation(t *testing.T) {
	p := NewRefusalPolicy()
	u := "https://api.z.ai/api/anthropic/v1/messages"
	p.Observe(u, "acct1", "net1", 400, `{"code":3012}`)

	if hold := p.Before(u, "acct2", "net1"); hold != nil {
		t.Errorf("其它账号不该受影响，实际 %+v", hold)
	}
}

// 边缘拦截影响整个网络出口（所有账号）。
func TestRefusalEdgeAffectsAllAccounts(t *testing.T) {
	p := NewRefusalPolicy()
	u := "https://api.z.ai/api/anthropic/v1/messages"
	p.Observe(u, "acct1", "net1", 403, `<html>errors.aliyun.com</html>`)

	for _, acct := range []string{"acct1", "acct2", "acct3"} {
		if hold := p.Before(u, acct, "net1"); hold == nil {
			t.Errorf("账号 %s 应被边缘冷却拦住", acct)
		}
	}
	// 其它网络不受影响
	if hold := p.Before(u, "acct1", "net2"); hold != nil {
		t.Errorf("其它网络不该受影响，实际 %+v", hold)
	}
}

// 非白名单 URL 不建立冷却。
func TestRefusalIgnoresUntrustedURL(t *testing.T) {
	p := NewRefusalPolicy()
	p.Observe("https://evil.com/x", "acct1", "net1", 400, `{"code":3012}`)
	if p.Size() != 0 {
		t.Errorf("非白名单 URL 不该建冷却，实际 %d 条", p.Size())
	}
}

// 标识不完整时给保守冷却。
func TestRefusalMissingScope(t *testing.T) {
	p := NewRefusalPolicy()
	u := "https://api.z.ai/api/anthropic/v1/messages"
	hold := p.Before(u, "", "net1")
	if hold == nil {
		t.Fatal("标识不完整时应给保守冷却")
	}
	if hold.Kind != RefusalUnknown {
		t.Errorf("类型应为 unknown，实际 %s", hold.Kind)
	}
}

// 时间倒退时冷却不缩短。
func TestRefusalClockMonotonic(t *testing.T) {
	p := NewRefusalPolicy()
	base := time.Now()
	p.nowFunc = func() time.Time { return base }
	u := "https://api.z.ai/api/anthropic/v1/messages"
	p.Observe(u, "acct1", "net1", 400, `{"code":3012}`)

	// 时间倒退 1 小时
	p.nowFunc = func() time.Time { return base.Add(-time.Hour) }
	hold := p.Before(u, "acct1", "net1")
	if hold == nil {
		t.Error("时间倒退不该绕过冷却")
	}
}

// Clear 清空。
func TestRefusalClear(t *testing.T) {
	p := NewRefusalPolicy()
	u := "https://api.z.ai/api/anthropic/v1/messages"
	p.Observe(u, "acct1", "net1", 400, `{"code":3012}`)
	if p.Size() == 0 {
		t.Fatal("清空前应有条目")
	}
	p.Clear()
	if p.Size() != 0 {
		t.Errorf("清空后应为 0，实际 %d", p.Size())
	}
}

// 容量满时进共享冷却，不无限增长。
func TestRefusalCapacity(t *testing.T) {
	p := NewRefusalPolicy()
	u := "https://api.z.ai/api/anthropic/v1/messages"
	for i := 0; i < refusalMaxEntries+20; i++ {
		acct := "acct" + string(rune('a'+i%26)) + string(rune('0'+i%10)) + string(rune('A'+i%26))
		p.Observe(u, acct, "net1", 400, `{"code":3012}`)
	}
	if p.Size() > refusalMaxEntries {
		t.Errorf("不该超过容量 %d，实际 %d", refusalMaxEntries, p.Size())
	}
}
