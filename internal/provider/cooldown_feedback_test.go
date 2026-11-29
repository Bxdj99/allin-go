package provider

import (
	"strings"
	"testing"
	"time"
)

// 429 判限流。
func TestIsRateLimited429(t *testing.T) {
	if !IsRateLimited(429, "") {
		t.Error("429 应判限流")
	}
	if !IsRateLimited(429, `{"error":{"code":"rate_limit"}}`) {
		t.Error("429 + rate_limit 应判限流")
	}
}

// 限流码即使状态不是 429 也判。
func TestIsRateLimitedByCode(t *testing.T) {
	for _, code := range []string{
		"user_model_rate_limited", "rate_limit", "rate_limit_error",
		"rate_limit_exceeded", "requests_rate_limited",
	} {
		body := `{"error":{"code":"` + code + `"}}`
		if !IsRateLimited(400, body) {
			t.Errorf("code %s 应判限流", code)
		}
	}
}

// 关键：额度不足/鉴权失败不是限流。
func TestIsRateLimitedExcludesOtherCodes(t *testing.T) {
	for _, code := range []string{
		"insufficient_quota", "quota_exceeded", "credits_exhausted",
		"authentication_error", "permission_error",
	} {
		body := `{"error":{"code":"` + code + `"}}`
		if IsRateLimited(429, body) {
			t.Errorf("code %s 不该判限流（等到时间也不会恢复）", code)
		}
	}
}

// 非限流状态码不判。
func TestIsRateLimitedOtherStatus(t *testing.T) {
	for _, status := range []int{400, 401, 500, 502} {
		if IsRateLimited(status, `{"error":{"code":"other"}}`) {
			t.Errorf("状态 %d 不该判限流", status)
		}
	}
}

// 冷却时长：上游 Retry-After 优先。
func TestCooldownWaitUpstreamHint(t *testing.T) {
	now := time.Now()
	got := CooldownWait("120", 0, now)
	if got != 120000 {
		t.Errorf("应为 120000ms，实际 %d", got)
	}
}

// 没有 Retry-After 时用剩余冷却。
func TestCooldownWaitRemaining(t *testing.T) {
	now := time.Now()
	got := CooldownWait("", 30000, now)
	if got != 30000 {
		t.Errorf("应为 30000ms，实际 %d", got)
	}
}

// 都没有时用默认 60 秒。
func TestCooldownWaitDefault(t *testing.T) {
	now := time.Now()
	got := CooldownWait("", 0, now)
	if got != cooldownDefaultMS {
		t.Errorf("应为默认 %d，实际 %d", cooldownDefaultMS, got)
	}
}

// 夹到 6 小时上限。
func TestCooldownWaitClamped(t *testing.T) {
	now := time.Now()
	got := CooldownWait("999999", 0, now)
	if got != cooldownMaxMS {
		t.Errorf("应夹到 %d，实际 %d", cooldownMaxMS, got)
	}
}

// 取两者较大值。
func TestCooldownWaitTakesMax(t *testing.T) {
	now := time.Now()
	// 上游说 10 秒，网关剩 60 秒 → 取 60 秒
	got := CooldownWait("10", 60000, now)
	if got != 60000 {
		t.Errorf("应取较大值 60000，实际 %d", got)
	}
}

// 响应体结构完整。
func TestCooldownBodyShape(t *testing.T) {
	now := time.Now()
	body := CooldownBody("workbuddy", `{"error":{"code":"rate_limit"}}`, "120", 0, now)

	if body["type"] != "error" {
		t.Errorf("type 应为 error，实际 %v", body["type"])
	}
	e, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatal("缺 error 对象")
	}
	for _, k := range []string{
		"type", "code", "message", "provider", "retry_after",
		"retry_after_ms", "cooldown_until", "cooldown_source",
	} {
		if _, has := e[k]; !has {
			t.Errorf("缺字段 %s", k)
		}
	}
	if e["provider"] != "workbuddy" {
		t.Errorf("provider 应为 workbuddy，实际 %v", e["provider"])
	}
	if e["cooldown_source"] != "upstream_hint" {
		t.Errorf("有 Retry-After 时 source 应为 upstream_hint，实际 %v", e["cooldown_source"])
	}
}

// 没有上游提示时 source 为 gateway。
func TestCooldownBodyGatewaySource(t *testing.T) {
	now := time.Now()
	body := CooldownBody("x", "", "", 30000, now)
	e := body["error"].(map[string]any)
	if e["cooldown_source"] != "gateway" {
		t.Errorf("source 应为 gateway，实际 %v", e["cooldown_source"])
	}
	if !strings.Contains(e["message"].(string), "网关保护性冷却") {
		t.Errorf("文案应说明是网关冷却，实际 %q", e["message"])
	}
}

// 保留上游的数字业务码。
func TestCooldownBodyKeepsNumericCode(t *testing.T) {
	now := time.Now()
	body := CooldownBody("qoder_cn", `{"error":{"code":"110"}}`, "", 0, now)
	e := body["error"].(map[string]any)
	if e["code"] != "110" {
		t.Errorf("应保留 110，实际 %v", e["code"])
	}
}

// Trae 的码在正文文本里也要提取。
func TestCooldownBodyTraeCode(t *testing.T) {
	now := time.Now()
	body := CooldownBody("trae-cn", "error: code 4011 rate limit", "", 0, now)
	e := body["error"].(map[string]any)
	if e["code"] != "4011" {
		t.Errorf("应提取 4011，实际 %v", e["code"])
	}
}

// 不安全的供应商名要替换。
func TestCooldownBodyUnsafeProviderName(t *testing.T) {
	now := time.Now()
	body := CooldownBody("evil/<script>", "", "", 0, now)
	e := body["error"].(map[string]any)
	if e["provider"] != "upstream" {
		t.Errorf("不安全名字应替换为 upstream，实际 %v", e["provider"])
	}
}

// cooldown_until 要在未来。
func TestCooldownUntilFuture(t *testing.T) {
	now := time.Now()
	body := CooldownBody("x", "", "60", 0, now)
	e := body["error"].(map[string]any)
	until, ok := e["cooldown_until"].(int64)
	if !ok {
		t.Fatal("cooldown_until 类型不对")
	}
	if until <= now.UnixMilli() {
		t.Errorf("cooldown_until 应在未来，实际 %d vs %d", until, now.UnixMilli())
	}
}

// 安全名字判断。
func TestIsSafeProviderName(t *testing.T) {
	for _, ok := range []string{"workbuddy", "trae-cn", "qoder_cn", "a1"} {
		if !isSafeProviderName(ok) {
			t.Errorf("%q 应安全", ok)
		}
	}
	for _, bad := range []string{"", "has space", "a/b", "<script>", strings.Repeat("x", 65)} {
		if isSafeProviderName(bad) {
			t.Errorf("%q 不该判安全", bad)
		}
	}
}
