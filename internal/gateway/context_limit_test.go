package gateway

import "testing"

func TestContextLimitFromError(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		req  int
		lim  int
	}{
		{"workbuddy", `{"code":11115,"msg":"prompt is too long: 1554318 tokens > 1048576 maximum"}`, 1554318, 1048576},
		{"raccoon", `ContextWindowExceededError: max context length is 1048576 tokens. However, you requested 1391525 tokens (1391525 in the messages, 0 in the completion).`, 1391525, 1048576},
		{"openai", `This model's maximum context length is 8192 tokens. However, your messages resulted in 12000 tokens`, 12000, 8192},
		{"empty", `some other error`, 0, 0},
	}
	for _, c := range cases {
		req, lim := contextLimitFromError(c.msg)
		if req != c.req || lim != c.lim {
			t.Errorf("%s: got (%d,%d) want (%d,%d)", c.name, req, lim, c.req, c.lim)
		}
	}
}
