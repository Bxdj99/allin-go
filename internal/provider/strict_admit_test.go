package provider

import (
	"testing"
	"time"

	"allin/internal/config"
)

// 严格模式必须「控制所有、放最上面、不符合全排除、没有兜底」。
//
// 之前的实现把门槛判据散在 pickRanked / pickLeastLoaded / accountUsable 三处，
// 每处判的字段还不一样，fallback 兜底那条路径更是漏了 sessionMinCredits。
// 结果：开了严格模式，余额不足的账号照样被派出去烧到 0。

func strictPool(t *testing.T, floor, sessionMin float64) *Pool {
	t.Helper()
	p := NewPool()
	p.SetCreditReserve(true, floor, true) // 严格模式
	p.SetSessionCredits(sessionMin)
	return p
}

func withCredits(p *Pool, aid string, v float64) {
	// 必须用和 prov() 一致的 provider ID，否则状态写进去查不到。
	p.SetCreditsFull(pid, aid, v, v*2, time.Now().Add(time.Hour))
}

// 余额刚好等于保底 → 排除（到门槛就该换，留余量）。
func TestStrictRejectsAtFloor(t *testing.T) {
	p := strictPool(t, 290, 0)
	withCredits(p, "a", 290)
	pr := prov(pid, acct("a"))
	if got := p.Pick(pr, nil); got != nil {
		t.Errorf("余额=保底 290 应被排除，实际选中 %s", got.ID)
	}
}

// 余额低于会话门槛 → 排除（这条以前漏在 fallback 路径上）。
func TestStrictRejectsBelowSessionMin(t *testing.T) {
	p := strictPool(t, 100, 500)
	withCredits(p, "a", 300) // 高于保底 100，但低于会话门槛 500
	pr := prov(pid, acct("a"))
	if got := p.Pick(pr, nil); got != nil {
		t.Errorf("余额 300 低于会话门槛 500，应被排除，实际选中 %s", got.ID)
	}
}

// 全部不达标 → 返回 nil，不许有任何兜底。
func TestStrictNoFallbackAtAll(t *testing.T) {
	p := strictPool(t, 290, 0)
	withCredits(p, "a", 100)
	withCredits(p, "b", 50)
	withCredits(p, "c", 0)
	pr := prov(pid, acct("a"), acct("b"), acct("c"))
	if got := p.Pick(pr, nil); got != nil {
		t.Errorf("全部低于保底时应返回 nil（无兜底），实际选中 %s", got.ID)
	}
}

// 只有达标的那个能被选中，不达标的即使余额更高也不许。
func TestStrictOnlyAdmitsQualified(t *testing.T) {
	p := strictPool(t, 290, 0)
	withCredits(p, "low", 200)
	withCredits(p, "high", 400)
	pr := prov(pid, acct("low"), acct("high"))
	for i := 0; i < 5; i++ {
		got := p.Pick(pr, nil)
		if got == nil {
			t.Fatal("应能选出 high")
		}
		if got.ID != "high" {
			t.Fatalf("只能选 high，实际 %s", got.ID)
		}
		p.Success(pid, "high")
	}
}

// 已绑定的会话，余额跌破门槛也要解绑换号（会话校验路径同样不许绕过）。
func TestStrictUnbindsWhenBelowFloor(t *testing.T) {
	p := strictPool(t, 290, 0)
	withCredits(p, "bound", 100)
	withCredits(p, "ok", 400)
	pr := prov(pid, acct("bound"), acct("ok"))
	pr.RouteMode = config.RouteSticky

	p.sessions.Bind("sess", "bound")
	got := p.PickForSession(pr, nil, "sess")
	if got == nil {
		t.Fatal("应能换到 ok")
	}
	if got.ID != "bound" {
		return // 已换号，符合预期
	}
	t.Error("已绑定账号余额 100 低于保底 290，应解绑换号")
}

// 非严格模式下，全部不足时仍要挑一个（旧行为：别让用户看到全部不可用）。
func TestNonStrictStillHasFallback(t *testing.T) {
	p := NewPool()
	p.SetCreditReserve(true, 290, false) // 非严格
	withCredits(p, "a", 100)
	pr := prov(pid, acct("a"))
	if got := p.Pick(pr, nil); got == nil {
		t.Error("非严格模式应退回一个可用账号")
	}
}

// 余额未知在严格模式下要排除（不拿未知余额去赌），
// 但「供应商本身不支持查余额」的例外（trae 这类）要放行。
func TestStrictUnknownCredits(t *testing.T) {
	p := strictPool(t, 290, 0)
	pr := prov(pid, acct("a"))

	// 状态存在、供应商支持查余额、但快照缺失 → 未知 → 排除
	p.state[key(pid, "a")] = &acctState{creditsSupported: true}
	if got := p.Pick(pr, nil); got != nil {
		t.Errorf("余额未知应被严格模式排除，实际选中 %s", got.ID)
	}

	// 供应商不支持查余额 → 放行
	p.state[key(pid, "a")] = &acctState{creditsSupported: false}
	if got := p.Pick(pr, nil); got == nil {
		t.Error("不支持查余额的供应商应放行（trae 这类）")
	}
}
