package provider

import (
	"testing"
	"time"
)

// 余额快照冻住时，保底判断必须扣掉「快照之后估算的消耗」。
//
// 线上现象（2026-12-02）：账号显示余额 105、门槛 50，用户以为还能跑，
// 实际十几次请求（实测单次 10~20 分）就把 105 烧穿。
// 根因是后台轮询串行 + 超时，实测出现过 3 小时没有新余额的空窗，
// 期间 remaining 是冻住的旧值，门槛形同虚设。
func TestSpentSinceSnapDrivesReserve(t *testing.T) {
	p := NewPool()
	strict := true
	p.SetCreditReserve(true, 50, true)

	pid := "workbuddy"
	aid := "wb-test"

	// 快照：余额 105，门槛 50 —— 一开始是「够用」的
	p.SetCredits(pid, aid, 105, time.Now().Add(24*time.Hour))
	p.Success(pid, aid)

	st := p.state[key(pid, aid)]
	if p.effRemainingLocked(st) != 105 {
		t.Fatalf("初始有效余额应为 105，实际 %.2f", p.effRemainingLocked(st))
	}
	if p.shouldSwitchAway(st, time.Now()) {
		t.Fatal("余额 105 高于门槛 50，不该换号")
	}

	// 花掉 60 分：快照没变，但真实余额只剩 45，已经低于门槛
	p.AddSpent(pid, aid, 60)

	if got := p.effRemainingLocked(st); got != 45 {
		t.Fatalf("扣减后有效余额应为 45，实际 %.2f", got)
	}
	if !p.shouldSwitchAway(st, time.Now()) {
		t.Fatal("扣减后余额 45 已低于门槛 50，应该换号 —— 这是「保底烧穿」的直接回归点")
	}

	// 严格模式也必须认这个扣减
	ok, why := p.strictAdmit(st, time.Now())
	if ok {
		t.Fatalf("严格模式下扣减后余额 45 低于门槛 50，应拒绝；实际放行（%s）", why)
	}
	if !strict {
		t.Fatal("前置条件错误")
	}
}

// 新快照到达时必须清零估算值，否则会重复扣减、把余额算得比实际更低。
func TestNewSnapshotResetsSpent(t *testing.T) {
	p := NewPool()
	pid, aid := "workbuddy", "wb-reset"

	p.SetCredits(pid, aid, 100, time.Now().Add(time.Hour))
	p.AddSpent(pid, aid, 30)

	st := p.state[key(pid, aid)]
	if got := p.effRemainingLocked(st); got != 70 {
		t.Fatalf("应为 100-30=70，实际 %.2f", got)
	}

	// 上游回报真实余额 70 —— 已经包含那 30 的消耗
	p.SetCredits(pid, aid, 70, time.Now().Add(time.Hour))
	if got := p.effRemainingLocked(st); got != 70 {
		t.Fatalf("新快照后应回到 70（不能重复扣成 40），实际 %.2f", got)
	}
	if st.spentSinceSnap != 0 {
		t.Fatalf("新快照后 spentSinceSnap 必须归零，实际 %.2f", st.spentSinceSnap)
	}
}

// 扣减不能让余额变成负数，也不能影响没有快照的账号。
func TestSpentGuards(t *testing.T) {
	p := NewPool()
	pid, aid := "workbuddy", "wb-guard"

	// 没有快照时 AddSpent 应被忽略，不 panic、不产生副作用
	p.AddSpent(pid, aid, 50)
	if st := p.state[key(pid, aid)]; st != nil && st.spentSinceSnap != 0 {
		t.Fatal("无快照时不该累计消耗")
	}

	// 超额扣减应夹到 0
	p.SetCredits(pid, aid, 20, time.Now().Add(time.Hour))
	p.AddSpent(pid, aid, 100)
	st := p.state[key(pid, aid)]
	if got := p.effRemainingLocked(st); got != 0 {
		t.Fatalf("超额扣减应夹到 0，实际 %.2f", got)
	}

	// 负数/零不该累加
	p.SetCredits(pid, aid, 20, time.Now().Add(time.Hour))
	p.AddSpent(pid, aid, -10)
	p.AddSpent(pid, aid, 0)
	if st.spentSinceSnap != 0 {
		t.Fatalf("负数与零不该累加，实际 %.2f", st.spentSinceSnap)
	}
}

// EffectiveRemaining 是给外部（面板/统计）读的公开版本，语义必须一致。
func TestEffectiveRemainingPublic(t *testing.T) {
	p := NewPool()
	pid, aid := "workbuddy", "wb-pub"

	if _, ok := p.EffectiveRemaining(pid, aid); ok {
		t.Fatal("没有快照时应返回 ok=false")
	}
	p.SetCredits(pid, aid, 80, time.Now().Add(time.Hour))
	p.AddSpent(pid, aid, 25)
	v, ok := p.EffectiveRemaining(pid, aid)
	if !ok || v != 55 {
		t.Fatalf("应为 55/true，实际 %.2f/%v", v, ok)
	}
}
