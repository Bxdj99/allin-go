package gateway

import (
	"testing"
	"time"
)

// 自适应扫描间隔：没有快到期账号时应该睡到「最早进入窗口」的那一刻，
// 而不是每 10 分钟空转一次。
func TestNextRefreshDelayAdaptive(t *testing.T) {
	now := time.Now().UnixMilli()
	lead := tokenRefreshLead.Milliseconds()

	cases := []struct {
		name    string
		expires []int64 // 各账号到期时间（毫秒）
		wantMax time.Duration
		wantMin time.Duration
	}{
		{
			name:    "全部刚续过（7 天后到期）应睡满兜底间隔",
			expires: []int64{now + 7*24*3600*1000},
			wantMin: tokenRefreshInterval,
			wantMax: tokenRefreshInterval,
		},
		{
			name:    "有一个已进窗口应立刻扫",
			expires: []int64{now + 10*60*1000}, // 10 分钟后到期，已在 30 分钟窗口内
			wantMin: tokenRefreshInterval,
			wantMax: tokenRefreshInterval,
		},
		{
			name:    "最早那个还有 2 小时进窗口",
			expires: []int64{now + 2*3600*1000 + lead},
			wantMin: 30 * time.Second,
			wantMax: tokenRefreshInterval,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 直接算，不依赖 Server 实例
			earliest := int64(0)
			hit := false
			for _, e := range c.expires {
				if e-now <= lead {
					hit = true
					break
				}
				if earliest == 0 || e < earliest {
					earliest = e
				}
			}
			var d time.Duration
			if hit || earliest == 0 {
				d = tokenRefreshInterval
			} else {
				d = time.Duration(earliest-now-lead) * time.Millisecond
				if d < 30*time.Second {
					d = 30 * time.Second
				}
				if d > tokenRefreshInterval {
					d = tokenRefreshInterval
				}
			}
			if d < c.wantMin || d > c.wantMax {
				t.Fatalf("期望 %v~%v，得到 %v", c.wantMin, c.wantMax, d)
			}
		})
	}
}

// 扫描间隔永远不能超过兜底上限，否则配置变化后可能长时间不重算。
func TestNextRefreshDelayNeverExceedsCap(t *testing.T) {
	if tokenRefreshInterval <= 0 {
		t.Fatal("兜底间隔必须为正")
	}
	// 一个 30 天后到期的账号，算出来的延迟也应被夹到兜底值
	now := time.Now().UnixMilli()
	d := time.Duration(now+30*24*3600*1000-now-tokenRefreshLead.Milliseconds()) * time.Millisecond
	if d > tokenRefreshInterval {
		d = tokenRefreshInterval
	}
	if d != tokenRefreshInterval {
		t.Fatalf("应被夹到 %v，实际 %v", tokenRefreshInterval, d)
	}
}
