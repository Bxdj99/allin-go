package provider

import (
	"testing"
	"time"
)

// CreditsAge 必须能区分「刚刷过」和「压根没刷过」。
//
// 把没刷过的账号当成新鲜，会让无快照的号永远进不了定向刷新，
// 这类号恰恰是最该刷的（国内版 13 个账号里 10 个都是这种）。
func TestCreditsAgeDistinguishesNeverRefreshed(t *testing.T) {
	p := NewPool()

	if _, ok := p.CreditsAge("workbuddy", "never"); ok {
		t.Fatal("从未刷过的账号必须返回 ok=false")
	}

	p.SetCreditsFull("workbuddy", "fresh", 100, 500, time.Time{})
	age, ok := p.CreditsAge("workbuddy", "fresh")
	if !ok {
		t.Fatal("刚写入快照的账号必须返回 ok=true")
	}
	if age > 5*time.Second {
		t.Fatalf("刚写入的年龄应该接近 0，实际 %v", age)
	}
}

// SetCreditsFull 必须清零 spentSinceSnap，否则按需刷新会「重复扣减」：
// 真实余额 70 再减掉已花掉的 30 算成 40，账号被过早判为余额不足、无谓换号丢缓存。
func TestSetCreditsResetsSpentSinceSnap(t *testing.T) {
	p := NewPool()
	p.SetCreditsFull("workbuddy", "a1", 100, 500, time.Time{})
	p.AddSpent("workbuddy", "a1", 30)

	if eff, ok := p.EffectiveRemaining("workbuddy", "a1"); !ok || eff != 70 {
		t.Fatalf("扣减后应为 70，实际 %.0f ok=%v", eff, ok)
	}

	// 新快照到了，估算值必须清零
	p.SetCreditsFull("workbuddy", "a1", 70, 500, time.Time{})
	if eff, _ := p.EffectiveRemaining("workbuddy", "a1"); eff != 70 {
		t.Fatalf("新快照后应为 70（不能重复扣减），实际 %.0f", eff)
	}
}

// 没有基准快照的账号，AddSpent 之后余额依旧是未知 —— 这是现有设计的已知缺口，
// 靠「余额未知 → 严格模式排除」兜底，而不是靠扣减。锁住行为，避免误改。
func TestAddSpentIgnoredWithoutSnapshot(t *testing.T) {
	p := NewPool()
	p.AddSpent("workbuddy", "nosnap", 100)

	if _, ok := p.EffectiveRemaining("workbuddy", "nosnap"); ok {
		t.Fatal("没有快照时余额必须仍为未知")
	}
}
