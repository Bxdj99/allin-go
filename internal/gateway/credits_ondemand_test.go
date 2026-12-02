package gateway

import (
	"testing"
	"time"
)

// 前置查询的防抖：3 秒内同一账号只真查一次，避免同一瞬间的并发请求
// 各发一次额度查询把上游打爆。
func TestPreUseGuardDedupes(t *testing.T) {
	g := &preUseGuard{last: make(map[string]time.Time)}
	now := time.Now()

	if !g.tryClaim("workbuddy/a1", now) {
		t.Fatal("首次应该允许")
	}
	if g.tryClaim("workbuddy/a1", now.Add(1*time.Second)) {
		t.Fatal("3 秒内不该再次真查")
	}
	if !g.tryClaim("workbuddy/a1", now.Add(creditsPreUseMinGap+time.Second)) {
		t.Fatal("超过最小间隔后应该允许")
	}
	if !g.tryClaim("workbuddy/a2", now) {
		t.Fatal("不同账号应该各自独立计数")
	}
}

// 关键约束：防抖窗口必须远小于「用户两次点击的间隔」，
// 否则用户连发两次却只查了一次，保底又变成拿旧账判断。
//
// 用户原话：「怕 60 秒，到时候我连着发两次就没了，到时候还是没有保底。」
// 3 秒足够小 —— 正常连点也要 5 秒以上。
func TestPreUseGapIsSmallEnoughForRepeatedSends(t *testing.T) {
	if creditsPreUseMinGap > 5*time.Second {
		t.Fatalf("防抖窗口 %v 太大，用户连发两次会被合并，保底失效", creditsPreUseMinGap)
	}
}

// 同步查询的超时必须短：它直接算进用户的首字延迟。
func TestPreUseTimeoutIsShort(t *testing.T) {
	if creditsPreUseTimeout > 5*time.Second {
		t.Fatalf("前置查询超时 %v 太长，会明显拖慢首字延迟", creditsPreUseTimeout)
	}
	if creditsPreUseTimeout >= creditsRefreshTimeout {
		t.Fatalf("前置查询超时 %v 应当远小于全量刷新 %v", creditsPreUseTimeout, creditsRefreshTimeout)
	}
}
