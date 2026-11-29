package provider

import (
	"errors"
	"testing"
	"time"
)

// Retry-After 纯数字：夹到 6 小时上限。
func TestSafeRetryAfterSeconds(t *testing.T) {
	now := time.Now()
	got, ok := SafeRetryAfter("120", now)
	if !ok || got != "120" {
		t.Errorf("应为 120，实际 %q ok=%v", got, ok)
	}
	// 超过上限要夹住
	got, ok = SafeRetryAfter("86400", now)
	if !ok || got != "21600" {
		t.Errorf("应夹到 21600，实际 %q", got)
	}
}

// Retry-After HTTP 日期。
func TestSafeRetryAfterHTTPDate(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	got, ok := SafeRetryAfter("Sun, 29 Nov 2026 12:01:00 GMT", now)
	if !ok || got != "60" {
		t.Errorf("应为 60 秒，实际 %q ok=%v", got, ok)
	}
}

// 过去的日期夹到 0。
func TestSafeRetryAfterPastDate(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	got, ok := SafeRetryAfter("Sun, 29 Nov 2026 10:00:00 GMT", now)
	if !ok || got != "0" {
		t.Errorf("过去的日期应为 0，实际 %q", got)
	}
}

// 无法解析返回 false。
func TestSafeRetryAfterInvalid(t *testing.T) {
	now := time.Now()
	for _, h := range []string{"", "abc", "not a date"} {
		if _, ok := SafeRetryAfter(h, now); ok {
			t.Errorf("%q 不该解析成功", h)
		}
	}
	// 超长头也不解析
	long := make([]byte, 200)
	for i := range long {
		long[i] = '1'
	}
	if _, ok := SafeRetryAfter(string(long), now); ok {
		t.Error("超长头不该解析")
	}
}

// 429 + rate_limit code 是可重试的显式拒绝。
func TestIsExplicitRejection429(t *testing.T) {
	ok := []string{
		`{"error":{"code":"rate_limit","type":"rate_limit_error"}}`,
		`{"error":{"code":"rate_limit_exceeded"}}`,
		`{"error":{"type":"rate_limit_error"}}`,
	}
	for _, body := range ok {
		if !IsExplicitRejection(429, body) {
			t.Errorf("%s 应判可重试", body)
		}
	}
}

// 503 + overloaded_error 可重试。
func TestIsExplicitRejection503(t *testing.T) {
	ok := []string{
		`{"error":{"code":"overloaded_error","type":"overloaded_error"}}`,
		`{"error":{"type":"overloaded_error"}}`,
	}
	for _, body := range ok {
		if !IsExplicitRejection(503, body) {
			t.Errorf("%s 应判可重试", body)
		}
	}
}

// 关键：两个字段都空时不重试（上游没给依据）。
func TestIsExplicitRejectionEmptyBoth(t *testing.T) {
	if IsExplicitRejection(429, `{"error":{}}`) {
		t.Error("code 与 type 都空时不该重试")
	}
}

// 矛盾字段不重试。
func TestIsExplicitRejectionContradictory(t *testing.T) {
	// 429 但 type 是 overloaded_error
	if IsExplicitRejection(429, `{"error":{"code":"rate_limit","type":"overloaded_error"}}`) {
		t.Error("矛盾字段不该重试")
	}
	// 503 但 code 是 rate_limit
	if IsExplicitRejection(503, `{"error":{"code":"rate_limit"}}`) {
		t.Error("503 配 rate_limit 不该重试")
	}
}

// 非 429/503 不重试。
func TestIsExplicitRejectionOtherStatus(t *testing.T) {
	body := `{"error":{"code":"rate_limit"}}`
	for _, status := range []int{400, 401, 500, 502} {
		if IsExplicitRejection(status, body) {
			t.Errorf("状态 %d 不该重试", status)
		}
	}
}

// 非 JSON 不重试。
func TestIsExplicitRejectionNotJSON(t *testing.T) {
	if IsExplicitRejection(429, "too many requests") {
		t.Error("非 JSON 不该重试")
	}
	if IsExplicitRejection(429, `<html>429</html>`) {
		t.Error("HTML 不该重试")
	}
}

// 重试延迟阶梯。
func TestRetryDelay(t *testing.T) {
	cases := []struct {
		rounds  int
		remain  int64
		jitter  int64
		wantMin time.Duration
	}{
		{0, 0, 0, 2000 * time.Millisecond},
		{1, 0, 0, 4000 * time.Millisecond},
		{2, 0, 0, 8000 * time.Millisecond},
		{5, 0, 0, 8000 * time.Millisecond},
	}
	for _, c := range cases {
		got := RetryDelay(c.rounds, c.remain, c.jitter)
		if got != c.wantMin {
			t.Errorf("rounds=%d 应为 %v，实际 %v", c.rounds, c.wantMin, got)
		}
	}
}

// 抖动被夹到 250ms。
func TestRetryDelayJitterClamped(t *testing.T) {
	got := RetryDelay(0, 0, 9999)
	if got != 2250*time.Millisecond {
		t.Errorf("抖动应夹到 250ms，实际 %v", got)
	}
}

// Retry-After 剩余时间优先。
func TestRetryDelayHonorsRetryAfter(t *testing.T) {
	got := RetryDelay(0, 30000, 0)
	if got != 30000*time.Millisecond {
		t.Errorf("应取 30s，实际 %v", got)
	}
}

// 耐心策略解析。
func TestParsePatiencePolicy(t *testing.T) {
	p, err := ParsePatiencePolicy([]byte(`{"patienceMillis":5000,"heartbeat":true}`))
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	if p.PatienceMillis != 5000 || !p.Heartbeat {
		t.Errorf("解析不对: %+v", p)
	}
	// 空配置用默认
	p, err = ParsePatiencePolicy(nil)
	if err != nil || p.PatienceMillis != 0 || p.Heartbeat {
		t.Errorf("空配置应得零值，实际 %+v err=%v", p, err)
	}
}

// 未知字段要报错。
func TestParsePatiencePolicyUnknownField(t *testing.T) {
	if _, err := ParsePatiencePolicy([]byte(`{"unknown":1}`)); err == nil {
		t.Error("未知字段应报错")
	}
}

// 越界值要报错。
func TestParsePatiencePolicyRange(t *testing.T) {
	for _, raw := range []string{
		`{"patienceMillis":-1}`,
		`{"patienceMillis":60001}`,
		`{"patienceMillis":1.5}`,
		`{"heartbeat":"yes"}`,
	} {
		if _, err := ParsePatiencePolicy([]byte(raw)); !errors.Is(err, ErrInvalidPatience) {
			t.Errorf("%s 应报 ErrInvalidPatience，实际 %v", raw, err)
		}
	}
}

// 等待窗口受请求截止时间约束。
func TestPatienceWindow(t *testing.T) {
	w := NewPatienceWindow(10000) // 10 秒
	start := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	deadline := start.Add(time.Hour)

	// 刚开始，剩 10 秒
	if got := w.Remaining(start, deadline); got != 10*time.Second {
		t.Errorf("应为 10s，实际 %v", got)
	}
	// 过了 3 秒，剩 7 秒
	if got := w.Remaining(start.Add(3*time.Second), deadline); got != 7*time.Second {
		t.Errorf("应为 7s，实际 %v", got)
	}
	// 请求截止时间更近时取更小的
	if got := w.Remaining(start.Add(3*time.Second), start.Add(5*time.Second)); got != 2*time.Second {
		t.Errorf("应受截止时间约束为 2s，实际 %v", got)
	}
	// 超出窗口返回 0
	if got := w.Remaining(start.Add(20*time.Second), deadline); got != 0 {
		t.Errorf("超出窗口应为 0，实际 %v", got)
	}
}
