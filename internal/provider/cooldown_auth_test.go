package provider

import (
	"testing"
	"time"
)

// 401 的两种成因必须分开，否则会出现「账号很容易进冷却」。
//
// 背景：小浣熊是 cookie 换 JWT 的账号，没有 refresh。
// 以前任何 401 都按「凭据失效」冷却：第一次 30 分钟、第二次 60 分钟、
// 第三次直接 7 天。可实际上一部分 401 根本不是凭据问题 ——
// trae 就把「客户端指纹不对」说成 rate limit，状态码还给 200/401。
// 这类假 401 把账号冻半小时，用户感知就是「莫名其妙进冷却」。

func TestAuthFailureIsActuallyRateLimit(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"trae 假限流", `{"code":4011,"message":"We're sorry, your requests have exceeded the rate limit."}`, true},
		{"英文限流", `{"error":"too many requests"}`, true},
		{"中文频率", `{"msg":"请求过于频繁，请稍后重试"}`, true},
		{"中文频率2", `{"msg":"频率限制"}`, true},
		{"真凭据失效", `{"message":"invalid token"}`, false},
		{"明确鉴权失败", `{"message":"not able to authenticate you"}`, false},
		{"限流但含鉴权", `{"code":4011,"message":"rate limit; not able to authenticate you"}`, false},
		{"未授权", `{"message":"unauthorized"}`, false},
		{"空", "", false},
	}
	for _, c := range cases {
		if got := authFailureIsActuallyRateLimit(c.body); got != c.want {
			t.Errorf("%s: 期望 %v，实际 %v（body=%s）", c.name, c.want, got, c.body)
		}
	}
}

func newPool1() *Pool {
	p := NewPool()
	p.Success("raccoon", "x") // 建状态
	return p
}

func remainOf(t *testing.T, p *Pool) (int64, bool) {
	t.Helper()
	for _, r := range p.Snapshot() {
		if r["key"] == "raccoon/x" {
			rem, _ := r["coolRemainSec"].(int64)
			relogin, _ := r["needRelogin"].(bool)
			return rem, relogin
		}
	}
	t.Fatal("找不到账号状态")
	return 0, false
}

// 假限流不能被判死。
func TestFakeRateLimitDoesNotFreezeAccount(t *testing.T) {
	p := newPool1()
	body := `{"code":4011,"message":"your requests have exceeded the rate limit"}`
	for i := 0; i < 3; i++ {
		p.FailWithBody("raccoon", "x", 401, "rate limit", body)
	}
	rem, relogin := remainOf(t, p)
	if relogin {
		t.Error("假限流不该标记需要重登")
	}
	if rem > int64(time.Hour/time.Second) {
		t.Errorf("假限流不该冷却到小时级，实际 %d 秒", rem)
	}
}

// 真凭据失效仍然要判死，别为了修假限流把真问题放过去。
func TestRealAuthFailureStillFreezes(t *testing.T) {
	p := newPool1()
	for i := 0; i < 3; i++ {
		p.FailWithBody("raccoon", "x", 401, "invalid token", `{"message":"invalid token"}`)
	}
	rem, relogin := remainOf(t, p)
	if !relogin {
		t.Error("真凭据失效应标记需要重登")
	}
	if rem < int64(24*time.Hour/time.Second) {
		t.Errorf("真凭据失效应冷却一天以上，实际 %d 秒", rem)
	}
}

// 首次 401 的冷却不能太长：一次抖动就冻结半小时，体验很差。
func TestFirstAuthCooldownIsShort(t *testing.T) {
	p := newPool1()
	p.FailWithBody("raccoon", "x", 401, "unauthorized", `{"message":"unauthorized"}`)
	rem, _ := remainOf(t, p)
	if rem > int64(5*time.Minute/time.Second) {
		t.Errorf("首次 401 冷却 %d 秒太长，应 ≤5 分钟", rem)
	}
}
