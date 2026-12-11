package provider

import (
	"testing"
	"time"
)

// 风控暂停期间，账号不参与选号。
func TestRiskPauseExcludesAccount(t *testing.T) {
	p := NewPool()
	pr := prov(pid, acct("a"), acct("b"))
	p.MarkRiskPause(pid, "a", "上游风控", time.Hour)
	for i := 0; i < 4; i++ {
		got := p.Pick(pr, nil)
		if got == nil {
			t.Fatal("Pick 返回 nil")
		}
		if got.ID != "b" {
			t.Fatalf("风控中的 a 不应被选中，实际 %s", got.ID)
		}
		p.Success(pid, got.ID)
	}
}

// sticky 首次选号在负载平局时也要看速度；慢号排在配置前面时尤其明显。
func TestStickyFirstPickTieUsesSpeed(t *testing.T) {
	p := NewPool()
	pr := prov(pid, acct("slow"), acct("fast"))
	for i := 0; i < 2; i++ {
		p.RecordSpeed(pid, "slow", 100, 5*time.Second) // 20 tok/s
		p.RecordSpeed(pid, "fast", 100, time.Second)   // 100 tok/s
	}
	got := p.PickForSession(pr, nil, "new-session")
	if got == nil {
		t.Fatal("PickForSession 返回 nil")
	}
	if got.ID != "fast" {
		t.Fatalf("同负载平局应选快号 fast，实际 %s", got.ID)
	}
}

// 有速度样本后，快号应优先。
func TestPickPrefersFasterAccount(t *testing.T) {
	p := NewPool()
	pr := prov(pid, acct("fast"), acct("slow"))
	// 两个样本才参与排序；fast 100 tok/s，slow 40 tok/s。
	for i := 0; i < 2; i++ {
		p.RecordSpeed(pid, "fast", 100, time.Second)
		p.RecordSpeed(pid, "slow", 40, time.Second)
	}
	got := p.Pick(pr, nil)
	if got == nil {
		t.Fatal("Pick 返回 nil")
	}
	if got.ID != "fast" {
		t.Fatalf("应优先快号 fast，实际 %s", got.ID)
	}
}
