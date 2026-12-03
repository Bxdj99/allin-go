package fallback

import "testing"

func TestIsCreditExhausted(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"error":{"data":{"code":14018,"msg":"Credits exhausted"}}}`, true},
		{`{"error":{"data":{"code": 14018,"msg":"x"}}}`, true},
		{`{"msg":"insufficient_quota"}`, true},
		{`{"code":6004,"msg":"usage exceeds frequency limit"}`, false},
		{`{"code":11128,"msg":"unapproved channel"}`, false},
		{`{"code":429}`, false},
		{`ok`, false},
	}
	for _, c := range cases {
		if got := IsCreditExhausted(c.body); got != c.want {
			t.Errorf("IsCreditExhausted(%q) = %v, want %v", c.body, got, c.want)
		}
	}
}

func TestIsFreeModel(t *testing.T) {
	for _, m := range []string{"hy4flash-free", "HY4FLASH-FREE", "  deepseek-free "} {
		if !IsFreeModel(m) {
			t.Errorf("%q should be free", m)
		}
	}
	for _, m := range []string{"deepseek-v4.1-flash", "glm-5.3", "hy4flash", "hy4flash-free-pro", ""} {
		if IsFreeModel(m) {
			t.Errorf("%q should not be free", m)
		}
	}
}
