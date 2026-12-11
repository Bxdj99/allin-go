package config

import (
	"encoding/json"
	"testing"
)

func TestServerBudgetAcceptsNumberAndDecimalString(t *testing.T) {
	cases := []string{
		`{"server":{"requestBudgetMs":300000,"attemptBudgetMs":120000}}`,
		`{"server":{"requestBudgetMs":"300000","attemptBudgetMs":"120000"}}`,
	}
	for _, raw := range cases {
		var cfg Config
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("%s 解码失败: %v", raw, err)
		}
		if cfg.Server.RequestBudgetMS != 300000 || cfg.Server.AttemptBudgetMS != 120000 {
			t.Fatalf("%s 解码结果不对: %#v", raw, cfg.Server)
		}
	}
}

func TestServerBudgetRejectsBadString(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"server":{"attemptBudgetMs":"12x"}}`), &cfg); err == nil {
		t.Fatal("非十进制字符串应该被拒绝")
	}
}
