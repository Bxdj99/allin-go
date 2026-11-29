package provider

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"time"
)

// 会话亲和性（可选，进程内）。
//
// 移植自上游 SessionAffinity.java。
//
// 与 session.go 的区别：
//   - session.go 是「简单的 key → accountID 映射」，够用但不处理并发首请求；
//   - 这里解决的是**并发首请求**问题：同一会话的第一个请求还在跑时，
//     第二个请求到达，应该**等第一个选完号再跟随**，而不是自己另选一个。
//     否则两个请求被分到不同账号，上游缓存全废。
//
// 状态机（照抄上游）：
//
//	BYPASS  没有会话标识或功能关闭 → 自己选号
//	OWNER   我是第一个 → 我去选号，选完 Bind
//	WAIT    别人正在选 → 等它选完，然后用它的结果
//	BOUND   已有绑定 → 直接用
//
// 安全约束：键用 HMAC-SHA256，密钥进程内随机。
// **绝不把凭据当输入** —— 只用 provider/origin/model/credentialID 这类标识。

// AffinityState 是亲和性状态。
type AffinityState string

const (
	AffinityBypass AffinityState = "bypass"
	AffinityOwner  AffinityState = "owner"
	AffinityWait   AffinityState = "wait"
	AffinityBound  AffinityState = "bound"
)

// 亲和性的默认参数。
const (
	// affinityCapacity 是条目上限。
	affinityCapacity = 2048
	// affinityTTL 是绑定有效期。
	affinityTTL = 30 * time.Minute
	// affinityReservation 是首请求的预占时长。
	affinityReservation = 2 * time.Minute
)

// AffinityTarget 是一个绑定的目标。
//
// 只放身份标识，**绝不放凭据**。
type AffinityTarget struct {
	Provider     string
	Origin       string
	Model        string
	CredentialID string
}

// Equal 判断两个目标是否相同。
func (t AffinityTarget) Equal(o AffinityTarget) bool {
	return t.Provider == o.Provider && t.Origin == o.Origin &&
		t.Model == o.Model && t.CredentialID == o.CredentialID
}

// affinityEntry 是一条记录。
type affinityEntry struct {
	started    time.Time
	pendingEnd time.Time
	boundAt    time.Time
	target     *AffinityTarget
	// done 在绑定完成或条目被清理时关闭，用于唤醒等待者
	done chan struct{}
	once sync.Once
}

func (e *affinityEntry) finish() {
	e.once.Do(func() { close(e.done) })
}

// affinityExpired 判断条目是否过期。
func affinityExpired(e *affinityEntry, now time.Time) bool {
	if e.target == nil {
		// 还在选号中：超过预占窗口就作废
		return now.Before(e.started) || !now.Before(e.pendingEnd)
	}
	age := now.Sub(e.boundAt)
	return age < 0 || age >= affinityTTL
}

// SessionAffinity 是亲和性表。
type SessionAffinity struct {
	mu      sync.Mutex
	secret  []byte
	entries map[string]*affinityEntry
	// order 用于容量淘汰（FIFO）
	order []string
}

// NewSessionAffinity 创建亲和性表。
func NewSessionAffinity() *SessionAffinity {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		seed := uint64(time.Now().UnixNano())
		for i := range secret {
			seed = seed*6364136223846793005 + 1442695040888963407
			secret[i] = byte(seed >> 56)
		}
	}
	return &SessionAffinity{secret: secret, entries: map[string]*affinityEntry{}}
}

// Fingerprint 计算一个值的 HMAC 指纹。
//
// 空值、纯空白、超 1024 字符返回空串（视为没有）。
func (a *SessionAffinity) Fingerprint(value string) string {
	if value == "" || len(value) > 1024 {
		return ""
	}
	trimmed := true
	for i := 0; i < len(value); i++ {
		if value[i] != ' ' && value[i] != '\t' && value[i] != '\n' && value[i] != '\r' {
			trimmed = false
			break
		}
	}
	if trimmed {
		return ""
	}
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

// Key 计算会话键。
//
// 返回空串表示 BYPASS（功能关闭或没有显式会话头）。
//
// 算法：HMAC(长度前缀 + 各部分)，长度前缀防止拼接歧义
// （"ab"+"c" 与 "a"+"bc" 不该得到同一个键）。
func (a *SessionAffinity) Key(enabled bool, sessionHeader, scope, protocol, model string) string {
	if !enabled || sessionHeader == "" {
		return ""
	}
	trimmed := true
	for i := 0; i < len(sessionHeader); i++ {
		if sessionHeader[i] != ' ' && sessionHeader[i] != '\t' && sessionHeader[i] != '\n' && sessionHeader[i] != '\r' {
			trimmed = false
			break
		}
	}
	if trimmed {
		return ""
	}
	parts := []string{sessionHeader, scope, protocol, model}
	mac := hmac.New(sha256.New, a.secret)
	var lenBuf [4]byte
	for _, p := range parts {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(p)))
		mac.Write(lenBuf[:])
		mac.Write([]byte(p))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// AffinityLease 是一次亲和性租约。
type AffinityLease struct {
	State     AffinityState
	Preferred *AffinityTarget
	key       string
	entry     *affinityEntry
	table     *SessionAffinity
}

// Bind 把本次选定的目标绑定到这个会话（仅 OWNER 有效）。
func (l *AffinityLease) Bind(target AffinityTarget) {
	if l == nil || l.table == nil || l.key == "" || l.entry == nil {
		return
	}
	l.table.mu.Lock()
	defer l.table.mu.Unlock()
	now := time.Now()
	if affinityExpired(l.entry, now) {
		// 已经过期，不再绑定
		l.table.removeLocked(l.key, l.entry)
		return
	}
	t := target
	l.entry.target = &t
	l.entry.boundAt = now
	l.entry.finish()
}

// Release 放弃本次租约（OWNER 未绑定就放弃时删掉条目，让后来者重新选）。
func (l *AffinityLease) Release() {
	if l == nil || l.table == nil || l.key == "" || l.entry == nil {
		return
	}
	l.table.mu.Lock()
	defer l.table.mu.Unlock()
	// 只有仍是「未绑定」状态才删除
	if l.entry.target == nil {
		l.table.removeLocked(l.key, l.entry)
	}
}

// Wait 等待绑定完成或超时。
//
// 返回绑定到的目标；超时返回 nil（调用方应自行选号）。
func (l *AffinityLease) Wait(timeout time.Duration) *AffinityTarget {
	if l == nil || l.entry == nil {
		return nil
	}
	if l.State == AffinityBound {
		return l.Preferred
	}
	if l.State != AffinityWait {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-l.entry.done:
		l.table.mu.Lock()
		t := l.entry.target
		l.table.mu.Unlock()
		return t
	case <-timer.C:
		return nil
	}
}

// Acquire 申请一个亲和性租约。
//
// pending 是首请求的预占时长（会被夹到合理范围）。
func (a *SessionAffinity) Acquire(key string, pending time.Duration) *AffinityLease {
	if key == "" {
		return &AffinityLease{State: AffinityBypass}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.purgeLocked(now)

	if e, ok := a.entries[key]; ok {
		if e.target == nil {
			return &AffinityLease{State: AffinityWait, key: key, entry: e, table: a}
		}
		return &AffinityLease{State: AffinityBound, Preferred: e.target, key: key, entry: e, table: a}
	}

	// 容量满时淘汰一个已绑定的
	if len(a.entries) >= affinityCapacity {
		if !a.evictOneBoundLocked() {
			return &AffinityLease{State: AffinityBypass}
		}
	}

	// 预占时长：至少 reservation，最多 pending（但不超过 reservation 的合理上限）
	if pending <= 0 {
		pending = affinityReservation
	}
	if pending < affinityReservation {
		pending = affinityReservation
	}
	e := &affinityEntry{
		started:    now,
		pendingEnd: now.Add(pending),
		done:       make(chan struct{}),
	}
	a.entries[key] = e
	a.order = append(a.order, key)
	return &AffinityLease{State: AffinityOwner, key: key, entry: e, table: a}
}

// Invalidate 让一个绑定失效（仅当仍匹配时）。
//
// 用途：发现绑定的账号不可用时，让下一个请求重新选号。
func (a *SessionAffinity) Invalidate(key string, target AffinityTarget) {
	if key == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.entries[key]; ok && e.target != nil && e.target.Equal(target) {
		a.removeLocked(key, e)
	}
}

// Clear 清空所有绑定并唤醒等待者。
func (a *SessionAffinity) Clear() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range a.entries {
		e.finish()
	}
	a.entries = map[string]*affinityEntry{}
	a.order = nil
}

// Size 返回条目数。
func (a *SessionAffinity) Size() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.entries)
}

// removeLocked 删除条目并唤醒等待者。调用方必须持锁。
func (a *SessionAffinity) removeLocked(key string, e *affinityEntry) {
	delete(a.entries, key)
	for i, k := range a.order {
		if k == key {
			a.order = append(a.order[:i], a.order[i+1:]...)
			break
		}
	}
	e.finish()
}

// purgeLocked 清理过期条目。调用方必须持锁。
func (a *SessionAffinity) purgeLocked(now time.Time) {
	for k, e := range a.entries {
		if affinityExpired(e, now) {
			a.removeLocked(k, e)
		}
	}
}

// evictOneBoundLocked 淘汰一个已绑定的条目。调用方必须持锁。
//
// 只淘汰已绑定的 —— 正在选号的条目不能踢，否则它的等待者会永远等下去。
func (a *SessionAffinity) evictOneBoundLocked() bool {
	for _, k := range a.order {
		if e, ok := a.entries[k]; ok && e.target != nil {
			a.removeLocked(k, e)
			return true
		}
	}
	return false
}
