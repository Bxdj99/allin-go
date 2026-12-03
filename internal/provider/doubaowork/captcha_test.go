package doubaowork

import (
	"strings"
	"testing"
)

// 真实错误体（2026-12-03 实测）必须能识别出滑块
func TestDetectCaptchaReal(t *testing.T) {
	raw := `{"error_code":710022004,"error_msg":"rate limited","extra":{"decision":"{\"code\":\"10000\",\"from\":\"shark_admin\",\"version\":\"\",\"type\":\"verify\",\"region\":\"cn\",\"subtype\":\"slide\",\"detail\":\"wukHkbPtTSix42J\"}"}}`
	ce := DetectCaptcha(raw)
	if ce == nil {
		t.Fatal("应识别为滑块验证")
	}
	if ce.Subtype != "slide" {
		t.Errorf("subtype 应为 slide，实际 %q", ce.Subtype)
	}
	if ce.Detail == "" {
		t.Error("应取到 detail 票据")
	}
}

// 普通错误不能被误判成滑块
func TestDetectCaptchaNegative(t *testing.T) {
	cases := []string{
		`{"error_code":710010202,"error_msg":"common invalid param"}`,
		`{"error":"模型服务当前繁忙"}`,
		``,
		`{"code":500,"message":"internal error"}`,
	}
	for _, c := range cases {
		if ce := DetectCaptcha(c); ce != nil {
			t.Errorf("%q 不该判成滑块，实际 subtype=%q", c, ce.Subtype)
		}
	}
}

// 710012004 + decision 也算滑块（上游把验证藏在限流码里）
func TestDetectCaptchaInRateLimit(t *testing.T) {
	raw := `{"error_code":710012004,"extra":{"decision":"{\"type\":\"verify\",\"subtype\":\"device\"}"}}`
	ce := DetectCaptcha(raw)
	if ce == nil {
		t.Fatal("710012004 + decision 应判为滑块")
	}
	if ce.Subtype != "device" {
		t.Errorf("subtype=%q", ce.Subtype)
	}
}

// 不同 subtype 给不同指引 —— 不能统一说「去点验证码」
func TestCaptchaHintBySubtype(t *testing.T) {
	slide := captchaHint("slide")
	if !strings.Contains(slide, "滑块") {
		t.Errorf("slide 应提到滑块，实际 %q", slide)
	}
	device := captchaHint("device")
	if !strings.Contains(device, "重新登录") {
		t.Errorf("device 应提示重新登录，实际 %q", device)
	}
	rate := captchaHint("rate")
	if !strings.Contains(rate, "等") {
		t.Errorf("rate 应提示等待，实际 %q", rate)
	}
	// 三种指引必须互不相同
	if slide == device || device == rate || slide == rate {
		t.Error("不同 subtype 的指引不该相同")
	}
}

// 冷却：标记后应能查到剩余，清除后归零
func TestCaptchaCooldown(t *testing.T) {
	key := "uid:test-cool"
	MarkCaptcha(key)
	if left := CaptchaRemaining(key); left <= 0 {
		t.Fatal("标记后应有剩余冷却")
	}
	if hint := CaptchaCooldownHint(key); !strings.Contains(hint, "冷却") {
		t.Errorf("hint=%q", hint)
	}
	ClearCaptcha(key)
	if left := CaptchaRemaining(key); left != 0 {
		t.Errorf("清除后应为 0，实际 %v", left)
	}
}

// 探活节流：刚标记时不该立刻探活
func TestCaptchaProbeThrottle(t *testing.T) {
	key := "uid:test-probe"
	MarkCaptcha(key)
	if ShouldProbeCaptcha(key) {
		t.Error("刚标记就探活，太频繁")
	}
	ClearCaptcha(key)
	if ShouldProbeCaptcha(key) {
		t.Error("没冷却时不该探活")
	}
}

// balancedJSON 能正确取出配平的对象
func TestBalancedJSON(t *testing.T) {
	s := `{"a":"x{y}","b":{"c":1}} 后面的垃圾`
	got := balancedJSON(s)
	if got != `{"a":"x{y}","b":{"c":1}}` {
		t.Errorf("取错了: %q", got)
	}
	if balancedJSON("不是对象") != "" {
		t.Error("非对象应返回空")
	}
}
