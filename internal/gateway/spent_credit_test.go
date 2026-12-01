package gateway

import "testing"

// 上游给了 credit 就必须用真实值，不能用估算覆盖。
//
// 实测（2026-12-02，7 次请求）：in=945~949 / out=6~40，credit 恒为 0.02。
// 而按 token 估算会得到 0.0285~0.0297，高估约 47%。
// 早期代码注释误以为「上游不返回 credit」，如果退回估算，
// 保底判断会持续高估消耗、过早换号，白白丢缓存。
func TestSpentCreditPrefersUpstream(t *testing.T) {
	u := usageTokens{In: 945, Out: 6, Credit: 0.02}
	if got := spentCredit(u); got != 0.02 {
		t.Fatalf("应直接用上游 credit 0.02，实际 %.4f", got)
	}
	// 对照：按 token 估算得到 0.019，与真实 0.02 并不相等 ——
	// 说明 credit 是按次取整的（in 从 945 到 949 都收 0.02），
	// 用 token 推算必然有偏差，所以有真实值时必须优先用真实值。
	if est := estimateCreditSpent(u); est == 0.02 {
		t.Fatalf("前置条件：估算不该恰好等于真实值，实际 %.4f", est)
	}
}

// 上游没给 credit 时才退回估算。
func TestSpentCreditFallsBackToEstimate(t *testing.T) {
	u := usageTokens{In: 1000, Out: 0}
	got := spentCredit(u)
	want := 1000.0 / 1000.0 * creditPerKToken
	if got != want {
		t.Fatalf("无 credit 时应估算 %.4f，实际 %.4f", want, got)
	}
	if got <= 0 {
		t.Fatal("兜底估算不该返回 0")
	}
}

// 空用量返回 0，不能凭空算钱。
func TestSpentCreditEmpty(t *testing.T) {
	if got := spentCredit(usageTokens{}); got != 0 {
		t.Fatalf("空用量应返回 0，实际 %.4f", got)
	}
}

// 估算系数应落在实测区间内（每千 token 0.0114~0.0583，实测中位 0.0203）。
func TestCreditPerKTokenInMeasuredRange(t *testing.T) {
	if creditPerKToken < 0.0114 || creditPerKToken > 0.0583 {
		t.Fatalf("系数 %.4f 超出实测区间 [0.0114, 0.0583]", creditPerKToken)
	}
}
