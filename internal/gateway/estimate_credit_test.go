package gateway

import "testing"

// estimateCreditSpent 是「上游没报真实 credit」时的兜底估算。
//
// 系数 creditPerKToken = 0.02 来自 2026-12-02 的真实 credit 反推
// （每千 token 约 0.0203 分），比 account-usage.json 的离散统计更可信。
// 这个测试锁住口径，改系数时必须同步改这里。
func TestEstimateCreditSpent(t *testing.T) {
	cases := []struct {
		in, out int
		want    float64
	}{
		{0, 0, 0},
		{1000, 0, 0.02},
		{0, 1000, 0.02},
		{945, 3, 0.01896},
		{200000, 500, 4.01},
	}
	for _, c := range cases {
		got := estimateCreditSpent(usageTokens{In: c.in, Out: c.out})
		if diff := got - c.want; diff > 1e-4 || diff < -1e-4 {
			t.Errorf("in=%d out=%d 期望 %.4f 得到 %.4f", c.in, c.out, c.want, got)
		}
	}
}

// 缓存命中的部分几乎不计费，但 estimateCreditSpent 拿不到缓存量，
// 只能按全量估。这个测试明确记录这个已知偏差方向：估算偏高，不会偏低。
// 偏高是安全方向 —— 保底判定宁可早点换号，也不要让账号烧穿。
func TestEstimateCreditSpentIsConservative(t *testing.T) {
	// 一次典型请求：10 万输入，其中 9 万命中缓存
	full := estimateCreditSpent(usageTokens{In: 100000, Out: 500})
	// 命中部分按 10% 计价的实际成本估算
	realistic := (10000*1.0 + 90000*0.1 + 500) / 1000.0 * creditPerKToken

	if full <= realistic {
		t.Fatalf("估算应当偏高（保守），full=%.4f realistic=%.4f", full, realistic)
	}
}
