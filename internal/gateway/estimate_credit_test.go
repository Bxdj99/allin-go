package gateway

import "testing"

func TestEstimateCreditSpent(t *testing.T) {
	cases := []struct{ in, out int; want float64 }{
		{0, 0, 0},
		{1000, 0, 0.03},
		{0, 1000, 0.03},
		{945, 3, 0.0284},
		{200000, 500, 6.015},
	}
	for _, c := range cases {
		got := estimateCreditSpent(usageTokens{In: c.in, Out: c.out})
		if diff := got - c.want; diff > 1e-4 || diff < -1e-4 {
			t.Errorf("in=%d out=%d 期望 %.4f 得到 %.4f", c.in, c.out, c.want, got)
		}
	}
}
