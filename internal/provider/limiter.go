package provider

import (
	"context"
	"errors"
	"sync"
	"time"
)

// 出站准入限流。
//
// 移植自上游 OutboundLimiter.java。
//
// 解决的问题：并发一高就把上游打到 429，然后所有账号一起进冷却，
// 用户看到的是「突然全挂」。限流把并发压在上游能接受的水平，
// 429 会显著减少。
//
// 上游给各家配的参数（实测有效）：
//
//	trae-cn     minInterval=0 rpm=0 inFlight=8 queue=32 maxWait=20s
//	zcode-gift  minInterval=0 rpm=0 inFlight=8 queue=16 maxWait=30s
//	默认         minInterval=0 rpm=0 inFlight=0 queue=32 maxWait=10s（0 = 不限）
//
// 语义（照抄上游）：
//   - 所有字段都可选，0 表示不限；
//   - 拿不到许可时返回明确状态（WOULD_BLOCK / QUEUE_FULL / WAIT_TIMEOUT），
//     不阻塞到天荒地老；
//   - 同一个域可以被多把 key 共享（Ticket 持有期间占用额度，Close 释放）。

// LimitPolicy 是一组限流参数。
type LimitPolicy struct {
	// MinInterval 两次发送之间的最小间隔。
	MinInterval time.Duration
	// RPM 每分钟最多发送次数，0 表示不限。
	RPM int
	// MaxInFlight 最大并发数，0 表示不限。
	MaxInFlight int
	// MaxQueue 最大排队数。
	MaxQueue int
	// MaxWait 排队最长等待。
	MaxWait time.Duration
}

// DefaultLimitPolicy 是默认策略（对齐上游 new Policy(0,0,0,32,10000)）。
var DefaultLimitPolicy = LimitPolicy{MaxQueue: 32, MaxWait: 10 * time.Second}

// KnownLimitPolicies 是上游实测有效的各家参数。
var KnownLimitPolicies = map[string]LimitPolicy{
	"trae-cn":    {MaxInFlight: 8, MaxQueue: 32, MaxWait: 20 * time.Second},
	"zcode-gift": {MaxInFlight: 8, MaxQueue: 16, MaxWait: 30 * time.Second},
}

// LimitStatus 是准入结果。
type LimitStatus string

const (
	LimitAcquired    LimitStatus = "acquired"
	LimitWouldBlock  LimitStatus = "would_block"
	LimitQueueFull   LimitStatus = "queue_full"
	LimitWaitTimeout LimitStatus = "wait_timeout"
	LimitCancelled   LimitStatus = "cancelled"
	LimitStopped     LimitStatus = "stopped"
	LimitCapacity    LimitStatus = "capacity"
)

// ErrLimitQueueFull 表示排队已满。
var ErrLimitQueueFull = errors.New("出站队列已满")

// ErrLimitTimeout 表示排队等待超时。
var ErrLimitTimeout = errors.New("出站等待超时")

// limiterState 是某个域的运行时状态。
type limiterState struct {
	policy LimitPolicy

	active   int     // 已发放且未归还的许可数
	queued   int     // 正在排队的数量
	lastSent int64   // 上次发送时刻（UnixNano）
	sends    []int64 // 最近一分钟内的发送时刻
}

// OutboundLimiter 是进程内出站准入器。
type OutboundLimiter struct {
	mu     sync.Mutex
	states map[string]*limiterState
	// waiters 用 channel 实现排队唤醒：每个域一个通知通道。
	notify map[string]chan struct{}
}

// NewOutboundLimiter 创建一个限流器。
func NewOutboundLimiter() *OutboundLimiter {
	return &OutboundLimiter{
		states: map[string]*limiterState{},
		notify: map[string]chan struct{}{},
	}
}

// Configure 设置某个域的策略。
func (l *OutboundLimiter) Configure(domain string, p LimitPolicy) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.states[domain]
	if st == nil {
		st = &limiterState{}
		l.states[domain] = st
	}
	st.policy = p
}

// PolicyOf 读某个域的策略（未配置时返回默认）。
func (l *OutboundLimiter) PolicyOf(domain string) LimitPolicy {
	l.mu.Lock()
	defer l.mu.Unlock()
	if st := l.states[domain]; st != nil && (st.policy != LimitPolicy{}) {
		return st.policy
	}
	return DefaultLimitPolicy
}

// Acquire 申请一个许可。成功返回 Ticket，调用方必须 Close。
//
// 对齐上游：拿不到就按状态返回，不无限等待。
func (l *OutboundLimiter) Acquire(ctx context.Context, domain string) (*LimitTicket, LimitStatus) {
	l.mu.Lock()
	st := l.states[domain]
	if st == nil {
		st = &limiterState{policy: DefaultLimitPolicy}
		l.states[domain] = st
	}
	p := st.policy
	if p == (LimitPolicy{}) {
		p = DefaultLimitPolicy
	}

	now := time.Now()

	// 1. 最小间隔
	if p.MinInterval > 0 && st.lastSent > 0 {
		earliest := time.Unix(0, st.lastSent).Add(p.MinInterval)
		if now.Before(earliest) {
			wait := earliest.Sub(now)
			if p.MaxWait > 0 && wait > p.MaxWait {
				l.mu.Unlock()
				return nil, LimitWouldBlock
			}
			l.mu.Unlock()
			if !sleepCtx(ctx, wait) {
				return nil, LimitCancelled
			}
			return l.Acquire(ctx, domain)
		}
	}

	// 2. 并发上限
	if p.MaxInFlight > 0 && st.active >= p.MaxInFlight {
		// MaxQueue 语义：0 = 不允许排队（立即拒绝），>0 = 允许这么多个排队。
		// 不能把 0 当成「无上限」—— 上游 Policy 注释写的是「0 means unlimited」，
		// 但那是针对 rpm/maxInFlight 的；队列为 0 时确实一个都不许排。
		if st.queued >= p.MaxQueue {
			l.mu.Unlock()
			return nil, LimitQueueFull
		}
		st.queued++
		ch := l.notifyChLocked(domain)
		l.mu.Unlock()

		wait := p.MaxWait
		if wait <= 0 {
			wait = 30 * time.Second
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ch:
			l.mu.Lock()
			l.states[domain].queued--
			l.mu.Unlock()
			return l.Acquire(ctx, domain)
		case <-timer.C:
			l.mu.Lock()
			l.states[domain].queued--
			l.mu.Unlock()
			return nil, LimitWaitTimeout
		case <-ctx.Done():
			l.mu.Lock()
			l.states[domain].queued--
			l.mu.Unlock()
			return nil, LimitCancelled
		}
	}

	// 3. RPM
	if p.RPM > 0 {
		cutoff := now.Add(-time.Minute).UnixNano()
		kept := st.sends[:0]
		for _, t := range st.sends {
			if t > cutoff {
				kept = append(kept, t)
			}
		}
		st.sends = kept
		if len(st.sends) >= p.RPM {
			l.mu.Unlock()
			return nil, LimitWouldBlock
		}
	}

	// 放行
	st.active++
	st.lastSent = now.UnixNano()
	if p.RPM > 0 {
		st.sends = append(st.sends, now.UnixNano())
	}
	l.mu.Unlock()
	return &LimitTicket{limiter: l, domain: domain}, LimitAcquired
}

// notifyChLocked 取（必要时创建）某个域的唤醒通道。调用方必须持锁。
func (l *OutboundLimiter) notifyChLocked(domain string) chan struct{} {
	ch := l.notify[domain]
	if ch == nil {
		ch = make(chan struct{}, 1)
		l.notify[domain] = ch
	}
	return ch
}

// release 归还许可并唤醒排队者。
func (l *OutboundLimiter) release(domain string) {
	l.mu.Lock()
	st := l.states[domain]
	if st != nil && st.active > 0 {
		st.active--
	}
	ch := l.notifyChLocked(domain)
	l.mu.Unlock()
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Snapshot 返回所有域的当前状态，供诊断用。
func (l *OutboundLimiter) Snapshot() map[string]map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]map[string]any{}
	for d, st := range l.states {
		out[d] = map[string]any{
			"active":      st.active,
			"queued":      st.queued,
			"maxInFlight": st.policy.MaxInFlight,
			"maxQueue":    st.policy.MaxQueue,
		}
	}
	return out
}

// LimitTicket 是一个已发放的许可。Close 归还。
type LimitTicket struct {
	limiter *OutboundLimiter
	domain  string
	once    sync.Once
}

// Close 归还许可。幂等。
func (t *LimitTicket) Close() {
	if t == nil {
		return
	}
	t.once.Do(func() { t.limiter.release(t.domain) })
}

// sleepCtx 等待 d，ctx 取消时提前返回 false。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// 全局限流器实例。
var defaultLimiter = NewOutboundLimiter()

// DefaultLimiter 返回全局限流器。
func DefaultLimiter() *OutboundLimiter { return defaultLimiter }

func init() {
	for d, p := range KnownLimitPolicies {
		defaultLimiter.Configure(d, p)
	}
}
