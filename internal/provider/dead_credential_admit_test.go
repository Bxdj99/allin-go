package provider

import (
	"testing"
	"time"

	"allin/internal/config"
)

// 复现并锁定 2026-11-29 那次线上故障。
//
// 现场：14 个 WorkBuddy 账号里 4 个 refresh token 被上游吊销，10 个健康
// 但余额 71~430。用户把保底从 350 改成 100（后来 50），却仍然 100% 失败。
//
// 两个缺陷叠加：
//
//  1. 死号的积分刷新永远 401，于是永远没有余额快照，creditsSupported 一直
//     是 false。strictAdmit 里「供应商不支持查余额 → 放行」那条先命中，
//     死号被当成「这家没有积分概念」而放行。
//  2. 健康号余额低于会话门槛被排除干净后，pickRanked 退到冷却兜底，
//     而死号正躺在 fallback 里（它的冷却期长达 7 天，最容易被记上）。
//
// 合起来就是反向筛选：能用的全被挡，不能用的全被派出去，日志刷满 401。

// 死号即使「余额未知」也不许被严格模式放行。
//
// 这是缺陷 1 的直接回归：creditsSupported=false + 余额未知 在过去等于放行。
func TestStrictRejectsDeadCredentialDespiteUnknownCredits(t *testing.T) {
	p := strictPool(t, 50, 0)
	pr := prov(pid, acct("dead"))

	for i := 0; i < 3; i++ {
		p.Fail(pid, "dead", 401, "Unauthorized")
	}
	if !p.state[key(pid, "dead")].needRelogin {
		t.Fatal("前置：应已标记 needRelogin")
	}
	if p.state[key(pid, "dead")].creditsSupported {
		t.Fatal("前置：死号不该有 creditsSupported")
	}

	if got := p.Pick(pr, nil); got != nil {
		t.Errorf("凭据已失效的账号不该被派活，实际选中 %s", got.ID)
	}
}

// 死号不许进冷却兜底，否则健康号被门槛排除时它会顶上来。
func TestDeadCredentialNotUsedAsCooldownFallback(t *testing.T) {
	p := strictPool(t, 100, 500)
	pr := prov(pid, acct("dead"), acct("healthy"))

	for i := 0; i < 3; i++ {
		p.Fail(pid, "dead", 401, "Unauthorized")
	}
	withCredits(p, "healthy", 200)

	if got := p.Pick(pr, nil); got != nil {
		t.Errorf("健康号被门槛排除时应返回 nil，不该退回死号 %s", got.ID)
	}
}

// 非严格模式下，死号同样不该被派活 —— 它跟余额无关，必然 401。
func TestDeadCredentialRejectedWithoutStrictMode(t *testing.T) {
	p := NewPool()
	p.SetCreditReserve(true, 50, false)
	pr := prov(pid, acct("dead"))

	for i := 0; i < 3; i++ {
		p.Fail(pid, "dead", 401, "Unauthorized")
	}
	p.state[key(pid, "dead")].coolUntil = time.Now().Add(-time.Minute)

	if got := p.Pick(pr, nil); got != nil {
		t.Errorf("凭据已失效的账号即使冷却已过也不该被派活，实际选中 %s", got.ID)
	}
}

// 已绑定会话的死号要被解绑，不能继续吃流量。
func TestDeadCredentialUnboundFromSession(t *testing.T) {
	p := strictPool(t, 50, 0)
	pr := prov(pid, acct("dead"), acct("ok"))
	pr.RouteMode = config.RouteSticky

	withCredits(p, "ok", 500)
	p.sessions.Bind("sess-1", "dead")
	for i := 0; i < 3; i++ {
		p.Fail(pid, "dead", 401, "Unauthorized")
	}

	got := p.PickForSession(pr, nil, "sess-1")
	if got == nil {
		t.Fatal("应改派到健康账号，实际返回 nil")
	}
	if got.ID == "dead" {
		t.Error("死号仍被派活，会话未解绑")
	}
	if got.ID != "ok" {
		t.Errorf("应改派到 ok，实际 %s", got.ID)
	}
}

// 死号被排除后，健康号必须能正常接活 —— 别修过头把能用的也挡了。
func TestHealthyAccountStillPickedAfterDeadFiltered(t *testing.T) {
	p := strictPool(t, 50, 0)
	pr := prov(pid, acct("dead"), acct("healthy"))

	for i := 0; i < 3; i++ {
		p.Fail(pid, "dead", 401, "Unauthorized")
	}
	withCredits(p, "healthy", 200)

	got := p.Pick(pr, nil)
	if got == nil {
		t.Fatal("健康号应被选中，实际 nil")
	}
	if got.ID != "healthy" {
		t.Errorf("应选中 healthy，实际 %s", got.ID)
	}
}

// 重新登录后（MarkNeedRelogin(false)）账号要能重新被派活。
func TestReloginRestoresPickability(t *testing.T) {
	p := strictPool(t, 50, 0)
	pr := prov(pid, acct("a"))

	for i := 0; i < 3; i++ {
		p.Fail(pid, "a", 401, "Unauthorized")
	}
	if got := p.Pick(pr, nil); got != nil {
		t.Fatalf("前置：死号不该被选中，实际 %s", got.ID)
	}

	p.MarkNeedRelogin(pid, "a", false)
	withCredits(p, "a", 500)

	got := p.Pick(pr, nil)
	if got == nil {
		t.Fatal("重新登录后应恢复可用")
	}
	if got.ID != "a" {
		t.Errorf("应选中 a，实际 %s", got.ID)
	}
}

// 不支持查余额的供应商（trae 这类）不能被误伤。
func TestNonCreditProviderStillAdmitted(t *testing.T) {
	p := strictPool(t, 100, 500)
	pr := prov(pid, acct("trae-like"))

	if got := p.Pick(pr, nil); got == nil {
		t.Error("不支持查余额的供应商在严格模式下应放行，实际 nil")
	}
}
