package provider

import (
	"strings"
	"testing"
	"time"
)

// 功能关闭或没有会话头 → BYPASS。
func TestAffinityBypass(t *testing.T) {
	a := NewSessionAffinity()
	if l := a.Acquire(a.Key(false, "sess", "p", "openai", "m"), 0); l.State != AffinityBypass {
		t.Errorf("关闭时应为 BYPASS，实际 %s", l.State)
	}
	if l := a.Acquire(a.Key(true, "", "p", "openai", "m"), 0); l.State != AffinityBypass {
		t.Errorf("无会话头应为 BYPASS，实际 %s", l.State)
	}
	if l := a.Acquire(a.Key(true, "   ", "p", "openai", "m"), 0); l.State != AffinityBypass {
		t.Errorf("空白会话头应为 BYPASS，实际 %s", l.State)
	}
}

// 首个请求是 OWNER，第二个是 WAIT。
func TestAffinityOwnerThenWait(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "workbuddy", "openai", "model-x")

	l1 := a.Acquire(key, 0)
	if l1.State != AffinityOwner {
		t.Fatalf("首个应为 OWNER，实际 %s", l1.State)
	}
	l2 := a.Acquire(key, 0)
	if l2.State != AffinityWait {
		t.Fatalf("第二个应为 WAIT，实际 %s", l2.State)
	}
	l1.Release()
}

// 绑定后变成 BOUND 并返回目标。
func TestAffinityBound(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "p", "openai", "m")

	l1 := a.Acquire(key, 0)
	target := AffinityTarget{Provider: "p", Origin: "o", Model: "m", CredentialID: "c1"}
	l1.Bind(target)

	l2 := a.Acquire(key, 0)
	if l2.State != AffinityBound {
		t.Fatalf("应为 BOUND，实际 %s", l2.State)
	}
	if l2.Preferred == nil || l2.Preferred.CredentialID != "c1" {
		t.Errorf("目标不对: %+v", l2.Preferred)
	}
}

// 关键：等待者能被绑定唤醒。
func TestAffinityWaiterWakes(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "p", "openai", "m")

	owner := a.Acquire(key, 0)
	waiter := a.Acquire(key, 0)
	if waiter.State != AffinityWait {
		t.Fatalf("应为 WAIT，实际 %s", waiter.State)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		owner.Bind(AffinityTarget{Provider: "p", CredentialID: "c1"})
	}()

	got := waiter.Wait(2 * time.Second)
	if got == nil {
		t.Fatal("应等到目标")
	}
	if got.CredentialID != "c1" {
		t.Errorf("目标不对: %+v", got)
	}
}

// 等待超时要返回 nil。
func TestAffinityWaitTimeout(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "p", "openai", "m")
	owner := a.Acquire(key, 0)
	_ = owner
	waiter := a.Acquire(key, 0)
	if got := waiter.Wait(60 * time.Millisecond); got != nil {
		t.Errorf("超时应返回 nil，实际 %+v", got)
	}
	a.Clear()
}

// OWNER 未绑定就 Release，后来者应能成为新 OWNER。
func TestAffinityReleaseUnbound(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "p", "openai", "m")

	l1 := a.Acquire(key, 0)
	if l1.State != AffinityOwner {
		t.Fatal("应 OWNER")
	}
	l1.Release()

	l2 := a.Acquire(key, 0)
	if l2.State != AffinityOwner {
		t.Errorf("Release 后应能重新 OWNER，实际 %s", l2.State)
	}
	l2.Release()
}

// Invalidate 让绑定失效。
func TestAffinityInvalidate(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "p", "openai", "m")
	target := AffinityTarget{Provider: "p", CredentialID: "c1"}

	l1 := a.Acquire(key, 0)
	l1.Bind(target)

	// 失效
	a.Invalidate(key, target)
	// 之后应能重新 OWNER
	l2 := a.Acquire(key, 0)
	if l2.State != AffinityOwner {
		t.Errorf("失效后应能重新 OWNER，实际 %s", l2.State)
	}
	l2.Release()
}

// Invalidate 目标不匹配时不该失效。
func TestAffinityInvalidateMismatch(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "p", "openai", "m")

	l1 := a.Acquire(key, 0)
	l1.Bind(AffinityTarget{Provider: "p", CredentialID: "c1"})

	a.Invalidate(key, AffinityTarget{Provider: "p", CredentialID: "c2"})
	l2 := a.Acquire(key, 0)
	if l2.State != AffinityBound {
		t.Errorf("不匹配不该失效，实际 %s", l2.State)
	}
}

// Clear 清空并唤醒等待者。
func TestAffinityClear(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "p", "openai", "m")
	a.Acquire(key, 0)
	waiter := a.Acquire(key, 0)

	go func() {
		time.Sleep(30 * time.Millisecond)
		a.Clear()
	}()
	// Clear 后等待者应被唤醒（返回 nil，因为没绑定）
	got := waiter.Wait(2 * time.Second)
	if got != nil {
		t.Errorf("Clear 后等待者应得 nil，实际 %+v", got)
	}
	if a.Size() != 0 {
		t.Errorf("Clear 后应为 0，实际 %d", a.Size())
	}
}

// Fingerprint：空值/空白/超长返回空串。
func TestAffinityFingerprint(t *testing.T) {
	a := NewSessionAffinity()
	for _, v := range []string{"", "   ", strings.Repeat("x", 1025)} {
		if got := a.Fingerprint(v); got != "" {
			t.Errorf("%q 应返回空串，实际 %q", v[:min(20, len(v))], got)
		}
	}
	// 正常值返回 64 位十六进制
	fp := a.Fingerprint("session-abc")
	if len(fp) != 64 {
		t.Errorf("应为 64 字符，实际 %d", len(fp))
	}
	// 同样输入得同样指纹
	if fp != a.Fingerprint("session-abc") {
		t.Error("同样输入应得同样指纹")
	}
	// 不同输入得不同指纹
	if fp == a.Fingerprint("session-abd") {
		t.Error("不同输入应得不同指纹")
	}
}

// Key：不同部分得不同键；长度前缀防拼接歧义。
func TestAffinityKey(t *testing.T) {
	a := NewSessionAffinity()
	k1 := a.Key(true, "ab", "c", "openai", "m")
	k2 := a.Key(true, "a", "bc", "openai", "m")
	if k1 == k2 {
		t.Error("长度前缀应防止拼接歧义")
	}
	// 同样输入得同样键
	if k1 != a.Key(true, "ab", "c", "openai", "m") {
		t.Error("同样输入应得同样键")
	}
	// 不同 model 得不同键
	if k1 == a.Key(true, "ab", "c", "openai", "m2") {
		t.Error("不同 model 应得不同键")
	}
}

// 容量上限要触发淘汰。
func TestAffinityCapacity(t *testing.T) {
	a := NewSessionAffinity()
	for i := 0; i < affinityCapacity+10; i++ {
		key := a.Key(true, "sess-"+itoaTest(i), "p", "openai", "m")
		l := a.Acquire(key, 0)
		if l.State == AffinityOwner {
			l.Bind(AffinityTarget{Provider: "p", CredentialID: "c" + itoaTest(i)})
		}
	}
	if a.Size() > affinityCapacity {
		t.Errorf("不该超过容量 %d，实际 %d", affinityCapacity, a.Size())
	}
}

// 过期的预占应被清理。
func TestAffinityPendingExpiry(t *testing.T) {
	a := NewSessionAffinity()
	key := a.Key(true, "sess-1", "p", "openai", "m")
	l1 := a.Acquire(key, 10*time.Millisecond)
	if l1.State != AffinityOwner {
		t.Fatal("应 OWNER")
	}
	// 注意：Acquire 会把 pending 夹到至少 affinityReservation，
	// 所以这里手动改 started/pendingEnd 模拟过期
	a.mu.Lock()
	if e, ok := a.entries[key]; ok {
		e.pendingEnd = time.Now().Add(-time.Second)
	}
	a.mu.Unlock()

	l2 := a.Acquire(key, 0)
	if l2.State != AffinityOwner {
		t.Errorf("过期后应能重新 OWNER，实际 %s", l2.State)
	}
	l2.Release()
}

// itoaTest 是测试用的整数转字符串。
func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
