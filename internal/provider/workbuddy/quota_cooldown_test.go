package workbuddy

import (
	"testing"
	"time"
)

// 只有 workbuddy 系的特定模型受窗口限流管理。
func TestQuotaWindow(t *testing.T) {
	if QuotaWindow("workbuddy", "deepseek-v4.1-flash") == "" {
		t.Error("workbuddy 该模型应受管理")
	}
	if QuotaWindow("workbuddy-ai", "deepseek-v4.1-flash-sg") == "" {
		t.Error("workbuddy-ai 的 -sg 变体应受管理")
	}
	if QuotaWindow("workbuddy", "gpt-4") != "" {
		t.Error("其它模型不该受管理")
	}
	if QuotaWindow("other", "deepseek-v4.1-flash") != "" {
		t.Error("其它供应商不该受管理")
	}
}

// 中文措辞的恢复时间要能解析。
func TestQuotaResetAtChinese(t *testing.T) {
	// 现在是 2026-11-29 10:00 UTC（早于恢复时间）
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	body := `{"error":{"message":"您的使用量已超出频率限制，将在 2026-11-29 20:00:00 UTC+08:00 恢复"}}`
	reset := QuotaResetAt(429, body, now)
	if reset.IsZero() {
		t.Fatal("应解析出恢复时间")
	}
	// 2026-11-29 20:00 UTC+08:00 = 12:00 UTC
	want := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	if !reset.Equal(want) {
		t.Errorf("应为 %v，实际 %v", want, reset)
	}
}

// 英文措辞也要能解析。
func TestQuotaResetAtEnglish(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) // 早于 15:30
	body := `{"error":{"message":"usage exceeds frequency limit, but don't worry, your usage will reset at 2026-11-29 15:30:00 UTC+00:00"}}`
	reset := QuotaResetAt(429, body, now)
	if reset.IsZero() {
		t.Fatal("应解析出恢复时间")
	}
	want := time.Date(2026, 11, 29, 15, 30, 0, 0, time.UTC)
	if !reset.Equal(want) {
		t.Errorf("应为 %v，实际 %v", want, reset)
	}
}

// 负时区偏移。
func TestQuotaResetAtNegativeOffset(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) // 早于 13:00
	// 2026-11-29 08:00 UTC-05:00 = 13:00 UTC
	body := `{"error":{"message":"usage exceeds frequency limit, but don't worry, your usage will reset at 2026-11-29 08:00:00 UTC-05:00"}}`
	reset := QuotaResetAt(429, body, now)
	if reset.IsZero() {
		t.Fatal("应解析出恢复时间")
	}
	want := time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC)
	if !reset.Equal(want) {
		t.Errorf("应为 %v，实际 %v", want, reset)
	}
}

// 额度耗尽不算窗口限流（等到时间也不会恢复）。
func TestQuotaResetAtCreditExhausted(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, code := range []string{"14018", "credits_exhausted"} {
		body := `{"code":"` + code + `","error":{"message":"将在 2026-11-29 20:00:00 UTC+08:00 恢复"}}`
		if reset := QuotaResetAt(429, body, now); !reset.IsZero() {
			t.Errorf("code %s 是额度耗尽，不该冷却，实际 %v", code, reset)
		}
	}
	// 11140 也不冷却
	body := `{"code":"11140","msg":"将在 2026-11-29 20:00:00 UTC+08:00 恢复"}`
	if reset := QuotaResetAt(429, body, now); !reset.IsZero() {
		t.Errorf("11140 不该冷却，实际 %v", reset)
	}
}

// 非 429 不处理。
func TestQuotaResetAtWrongStatus(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	body := `{"error":{"message":"将在 2026-11-29 20:00:00 UTC+08:00 恢复"}}`
	if reset := QuotaResetAt(500, body, now); !reset.IsZero() {
		t.Errorf("非 429 不该冷却，实际 %v", reset)
	}
}

// 时间已过去时不冷却。
func TestQuotaResetAtPast(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	body := `{"error":{"message":"将在 2026-11-29 10:00:00 UTC+08:00 恢复"}}`
	if reset := QuotaResetAt(429, body, now); !reset.IsZero() {
		t.Errorf("已过去的时间不该冷却，实际 %v", reset)
	}
}

// 超过 24h+5min 不冷却（说明解析错或上游给了离谱值）。
func TestQuotaResetAtTooFar(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	body := `{"error":{"message":"将在 2026-12-05 20:00:00 UTC+08:00 恢复"}}`
	if reset := QuotaResetAt(429, body, now); !reset.IsZero() {
		t.Errorf("超过 24h 不该冷却，实际 %v", reset)
	}
}

// 非法日期不冷却。
func TestQuotaResetAtInvalidDate(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	body := `{"error":{"message":"将在 2026-02-30 20:00:00 UTC+08:00 恢复"}}`
	if reset := QuotaResetAt(429, body, now); !reset.IsZero() {
		t.Errorf("2月30日非法，不该冷却，实际 %v", reset)
	}
}

// 响应体超限不处理。
func TestQuotaResetAtTooLarge(t *testing.T) {
	now := time.Now()
	big := make([]byte, quotaMaxBody+1)
	for i := range big {
		big[i] = 'x'
	}
	if reset := QuotaResetAt(429, string(big), now); !reset.IsZero() {
		t.Error("超限响应体不该处理")
	}
}

// 冷却表的观察与查询。
func TestQuotaCooldownObserveActive(t *testing.T) {
	q := NewQuotaCooldown()
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	q.nowFunc = func() time.Time { return base }

	reset := base.Add(time.Hour)
	q.Observe("acc1|model", reset)

	got := q.Active("acc1|model")
	if !got.Equal(reset) {
		t.Errorf("应为 %v，实际 %v", reset, got)
	}
	// 不存在的键
	if !q.Active("other").IsZero() {
		t.Error("不存在的键应返回零值")
	}
}

// 冷却过期后查询返回零值并清理。
func TestQuotaCooldownExpiry(t *testing.T) {
	q := NewQuotaCooldown()
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	q.nowFunc = func() time.Time { return base }

	q.Observe("k", base.Add(time.Hour))
	// 时间前进 2 小时
	q.nowFunc = func() time.Time { return base.Add(2 * time.Hour) }
	if !q.Active("k").IsZero() {
		t.Error("过期后应返回零值")
	}
	if q.Size() != 0 {
		t.Errorf("过期条目应被清理，实际 %d 条", q.Size())
	}
}

// 已有更晚的截止时间时保留更晚的。
func TestQuotaCooldownKeepsLater(t *testing.T) {
	q := NewQuotaCooldown()
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	q.nowFunc = func() time.Time { return base }

	later := base.Add(2 * time.Hour)
	q.Observe("k", later)
	q.Observe("k", base.Add(time.Hour)) // 更早，不该覆盖
	if got := q.Active("k"); !got.Equal(later) {
		t.Errorf("应保留更晚的 %v，实际 %v", later, got)
	}
}

// 过去的截止时间不记录。
func TestQuotaCooldownIgnoresPast(t *testing.T) {
	q := NewQuotaCooldown()
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	q.nowFunc = func() time.Time { return base }

	q.Observe("k", base.Add(-time.Hour))
	if q.Size() != 0 {
		t.Error("过去的截止时间不该记录")
	}
}

// 容量上限要淘汰最早的。
func TestQuotaCooldownCapacity(t *testing.T) {
	q := NewQuotaCooldown()
	base := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	q.nowFunc = func() time.Time { return base }

	for i := 0; i < quotaMaxEntries+10; i++ {
		key := "k" + string(rune('a'+i%26)) + string(rune('0'+i%10)) + string(rune('A'+i%26))
		q.Observe(key, base.Add(time.Duration(i+1)*time.Minute))
	}
	if q.Size() > quotaMaxEntries {
		t.Errorf("不该超过容量 %d，实际 %d", quotaMaxEntries, q.Size())
	}
}

// Clear 清空。
func TestQuotaCooldownClear(t *testing.T) {
	q := NewQuotaCooldown()
	base := time.Now()
	q.nowFunc = func() time.Time { return base }
	q.Observe("k", base.Add(time.Hour))
	if q.Size() == 0 {
		t.Fatal("清空前应有条目")
	}
	q.Clear()
	if q.Size() != 0 {
		t.Error("清空后应为 0")
	}
}
