package gateway

import (
	"testing"
	"time"
)

// 按需定向刷新的去重逻辑：60 秒内同一账号只允许一次飞行中的刷新。
//
// 连着 10 个请求打同一个号时，不去重就会发 10 次并发额度查询，
// 直接把上游接口打成限流。
func TestOnDemandGuardDedupes(t *testing.T) {
	g := &onDemandGuard{last: make(map[string]time.Time)}
	now := time.Now()

	if !g.tryClaim("workbuddy/a1", now) {
		t.Fatal("首次应该允许")
	}
	if g.tryClaim("workbuddy/a1", now.Add(30*time.Second)) {
		t.Fatal("30 秒内不该再次允许")
	}
	if !g.tryClaim("workbuddy/a1", now.Add(onDemandMinInterval+time.Second)) {
		t.Fatal("超过最小间隔后应该允许")
	}
	// 不同账号互不影响
	if !g.tryClaim("workbuddy/a2", now) {
		t.Fatal("不同账号应该各自独立计数")
	}
}

// 时效判定的常量必须自洽：去重间隔不能短于新鲜期，
// 否则会出现「刚判定需要刷、又因为去重被挡回去」的空转。
func TestOnDemandConstantsSane(t *testing.T) {
	if onDemandMinInterval < onDemandFreshTTL {
		t.Fatalf("去重间隔 %v 不该短于新鲜期 %v", onDemandMinInterval, onDemandFreshTTL)
	}
	if onDemandTimeout >= creditsRefreshTimeout {
		t.Fatalf("按需刷新上限 %v 应当远小于全量刷新 %v", onDemandTimeout, creditsRefreshTimeout)
	}
}
