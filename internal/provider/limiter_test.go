package provider

import (
	"context"
	"testing"
	"time"
)

// 并发上限生效：满了要排队或拒绝，不能无限放行。
func TestLimiterMaxInFlight(t *testing.T) {
	l := NewOutboundLimiter()
	l.Configure("d", LimitPolicy{MaxInFlight: 2, MaxQueue: 1, MaxWait: 100 * time.Millisecond})

	t1, s1 := l.Acquire(context.Background(), "d")
	if s1 != LimitAcquired {
		t.Fatalf("第一个应放行，实际 %s", s1)
	}
	t2, s2 := l.Acquire(context.Background(), "d")
	if s2 != LimitAcquired {
		t.Fatalf("第二个应放行，实际 %s", s2)
	}
	// 第三个：并发满，队列有 1 个位置，会等待然后超时
	_, s3 := l.Acquire(context.Background(), "d")
	if s3 != LimitWaitTimeout {
		t.Errorf("第三个应等待超时，实际 %s", s3)
	}
	t1.Close()
	t2.Close()
}

// 队列满时立即拒绝，不等待。
func TestLimiterQueueFull(t *testing.T) {
	l := NewOutboundLimiter()
	l.Configure("d", LimitPolicy{MaxInFlight: 1, MaxQueue: 0, MaxWait: time.Second})
	t1, _ := l.Acquire(context.Background(), "d")
	defer t1.Close()

	start := time.Now()
	_, s := l.Acquire(context.Background(), "d")
	if s != LimitQueueFull {
		t.Errorf("队列为 0 时应立即 queue_full，实际 %s", s)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("应快速返回，实际耗时 %v", elapsed)
	}
}

// Close 归还后，排队者能被唤醒。
func TestLimiterReleaseWakesWaiter(t *testing.T) {
	l := NewOutboundLimiter()
	l.Configure("d", LimitPolicy{MaxInFlight: 1, MaxQueue: 1, MaxWait: 2 * time.Second})

	t1, _ := l.Acquire(context.Background(), "d")
	go func() {
		time.Sleep(80 * time.Millisecond)
		t1.Close()
	}()

	t2, s := l.Acquire(context.Background(), "d")
	if s != LimitAcquired {
		t.Errorf("归还后应放行，实际 %s", s)
	}
	if t2 != nil {
		t2.Close()
	}
}

// 最小间隔生效。
func TestLimiterMinInterval(t *testing.T) {
	l := NewOutboundLimiter()
	l.Configure("d", LimitPolicy{MinInterval: 100 * time.Millisecond, MaxWait: 2 * time.Second})

	t1, _ := l.Acquire(context.Background(), "d")
	t1.Close()
	start := time.Now()
	t2, s := l.Acquire(context.Background(), "d")
	if s != LimitAcquired {
		t.Fatalf("间隔后应放行，实际 %s", s)
	}
	t2.Close()
	if elapsed := time.Since(start); elapsed < 90*time.Millisecond {
		t.Errorf("应等够最小间隔，实际只等了 %v", elapsed)
	}
}

// RPM 上限生效。
func TestLimiterRPM(t *testing.T) {
	l := NewOutboundLimiter()
	l.Configure("d", LimitPolicy{RPM: 2, MaxWait: time.Second})

	for i := 0; i < 2; i++ {
		tk, s := l.Acquire(context.Background(), "d")
		if s != LimitAcquired {
			t.Fatalf("第 %d 次应放行，实际 %s", i+1, s)
		}
		tk.Close()
	}
	if _, s := l.Acquire(context.Background(), "d"); s != LimitWouldBlock {
		t.Errorf("超过 RPM 应 would_block，实际 %s", s)
	}
}

// ctx 取消要能中断等待。
func TestLimiterCancel(t *testing.T) {
	l := NewOutboundLimiter()
	l.Configure("d", LimitPolicy{MaxInFlight: 1, MaxQueue: 2, MaxWait: 5 * time.Second})
	t1, _ := l.Acquire(context.Background(), "d")
	defer t1.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, s := l.Acquire(ctx, "d"); s != LimitCancelled {
		t.Errorf("ctx 取消应返回 cancelled，实际 %s", s)
	}
}

// 未配置的域用默认策略（不限并发，队列 32）。
func TestLimiterDefaultPolicy(t *testing.T) {
	l := NewOutboundLimiter()
	p := l.PolicyOf("unknown")
	if p.MaxQueue != 32 || p.MaxWait != 10*time.Second {
		t.Errorf("默认策略不对: %+v", p)
	}
	// 默认不限并发，连续拿 5 个都应成功
	var tickets []*LimitTicket
	for i := 0; i < 5; i++ {
		tk, s := l.Acquire(context.Background(), "unknown")
		if s != LimitAcquired {
			t.Fatalf("第 %d 个应放行，实际 %s", i+1, s)
		}
		tickets = append(tickets, tk)
	}
	for _, tk := range tickets {
		tk.Close()
	}
}

// 上游实测参数要能读到。
func TestKnownLimitPolicies(t *testing.T) {
	if p := DefaultLimiter().PolicyOf("trae-cn"); p.MaxInFlight != 8 || p.MaxWait != 20*time.Second {
		t.Errorf("trae-cn 策略不对: %+v", p)
	}
	if p := DefaultLimiter().PolicyOf("zcode-gift"); p.MaxInFlight != 8 || p.MaxWait != 30*time.Second {
		t.Errorf("zcode-gift 策略不对: %+v", p)
	}
}
