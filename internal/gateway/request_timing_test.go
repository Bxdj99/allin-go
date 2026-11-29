package gateway

import "testing"

// 默认值。
func TestRequestBudgetDefaults(t *testing.T) {
	if got := RequestBudgetMillis(nil); got != defaultRequestBudgetMS {
		t.Errorf("默认总预算应为 %d，实际 %d", defaultRequestBudgetMS, got)
	}
	if got := AttemptBudgetMillis(nil); got != defaultAttemptBudgetMS {
		t.Errorf("默认单次预算应为 %d，实际 %d", defaultAttemptBudgetMS, got)
	}
}

// 显式值。
func TestRequestBudgetExplicit(t *testing.T) {
	cfg := map[string]any{
		"requestBudgetMs": float64(300000),
		"attemptBudgetMs": float64(30000),
	}
	if got := RequestBudgetMillis(cfg); got != 300000 {
		t.Errorf("应为 300000，实际 %d", got)
	}
	if got := AttemptBudgetMillis(cfg); got != 30000 {
		t.Errorf("应为 30000，实际 %d", got)
	}
}

// 上限夹取。
func TestRequestBudgetClamp(t *testing.T) {
	// 超上限
	cfg := map[string]any{"requestBudgetMs": float64(99999999)}
	if got := RequestBudgetMillis(cfg); got != maxRequestBudgetMS {
		t.Errorf("应夹到 %d，实际 %d", maxRequestBudgetMS, got)
	}
	cfg = map[string]any{"attemptBudgetMs": float64(99999999)}
	if got := AttemptBudgetMillis(cfg); got != maxAttemptBudgetMS {
		t.Errorf("应夹到 %d，实际 %d", maxAttemptBudgetMS, got)
	}
	// 低于下限
	cfg = map[string]any{"requestBudgetMs": float64(100)}
	if got := RequestBudgetMillis(cfg); got != 1000 {
		t.Errorf("应抬到 1000，实际 %d", got)
	}
}

// 关键：老配置只有 attemptBudgetMs 时，总期限沿用它。
func TestRequestBudgetLegacyCompat(t *testing.T) {
	cfg := map[string]any{"attemptBudgetMs": float64(120000)}
	// 总预算应沿用 120000（受 maxRequestBudgetMS 夹取）
	if got := RequestBudgetMillis(cfg); got != 120000 {
		t.Errorf("老配置应沿用 120000，实际 %d", got)
	}
	// 单次预算也是 120000（受 maxAttemptBudgetMS 夹取）
	if got := AttemptBudgetMillis(cfg); got != 120000 {
		t.Errorf("单次应为 120000，实际 %d", got)
	}
}

// 老配置的值超过 maxAttemptBudgetMS 时，总预算用 maxAttemptBudgetMS 夹。
func TestRequestBudgetLegacyOverLimit(t *testing.T) {
	cfg := map[string]any{"attemptBudgetMs": float64(99999999)}
	// 总预算：沿用 attemptBudgetMs 但夹到 maxRequestBudgetMS 还是 maxAttemptBudgetMS？
	// 上游逻辑：clamp(attemptBudgetMs, MAX_ATTEMPT_MS)
	if got := RequestBudgetMillis(cfg); got != maxAttemptBudgetMS {
		t.Errorf("应夹到 %d，实际 %d", maxAttemptBudgetMS, got)
	}
}

// 字符串形式的值也要接受。
func TestRequestBudgetStringValue(t *testing.T) {
	cfg := map[string]any{"requestBudgetMs": "300000"}
	if got := RequestBudgetMillis(cfg); got != 300000 {
		t.Errorf("应接受字符串 300000，实际 %d", got)
	}
	// 非纯数字字符串拒绝
	cfg = map[string]any{"requestBudgetMs": "300000.5"}
	if got := RequestBudgetMillis(cfg); got != defaultRequestBudgetMS {
		t.Errorf("小数应被拒绝用默认，实际 %d", got)
	}
	cfg = map[string]any{"requestBudgetMs": "abc"}
	if got := RequestBudgetMillis(cfg); got != defaultRequestBudgetMS {
		t.Errorf("非数字应被拒绝用默认，实际 %d", got)
	}
}

// 负值与 0 被拒绝。
func TestRequestBudgetRejectsNonPositive(t *testing.T) {
	for _, v := range []any{float64(0), float64(-1), 0, -1} {
		cfg := map[string]any{"requestBudgetMs": v}
		if got := RequestBudgetMillis(cfg); got != defaultRequestBudgetMS {
			t.Errorf("%v 应被拒绝用默认，实际 %d", v, got)
		}
	}
}

// Duration 转换。
func TestRequestBudgetDuration(t *testing.T) {
	cfg := map[string]any{"requestBudgetMs": float64(60000)}
	if got := RequestBudgetMillis(cfg); got != 60000 {
		t.Errorf("应为 60000ms，实际 %d", got)
	}
}
