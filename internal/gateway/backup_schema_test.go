package gateway

import (
	"errors"
	"testing"
)

func validBackup() string {
	return `{
		"server": {"authKey":"k","host":"127.0.0.1","port":6868},
		"providers": [
			{"id":"workbuddy","models":["a"],"accounts":[{"id":"a1"}],"keys":["k1"]}
		]
	}`
}

// 合法配置要能通过。
func TestValidateBackupOK(t *testing.T) {
	if err := ValidateBackupConfig([]byte(validBackup())); err != nil {
		t.Errorf("应通过，实际 %v", err)
	}
}

// 非法 JSON 要拒绝。
func TestValidateBackupBadJSON(t *testing.T) {
	if err := ValidateBackupConfig([]byte("not json")); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("应报 ErrInvalidBackupConfig，实际 %v", err)
	}
}

// 缺 server 要拒绝。
func TestValidateBackupMissingServer(t *testing.T) {
	raw := `{"providers":[]}`
	if err := ValidateBackupConfig([]byte(raw)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("缺 server 应拒绝，实际 %v", err)
	}
}

// 缺 providers 要拒绝。
func TestValidateBackupMissingProviders(t *testing.T) {
	raw := `{"server":{}}`
	if err := ValidateBackupConfig([]byte(raw)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("缺 providers 应拒绝，实际 %v", err)
	}
}

// 端口越界要拒绝。
func TestValidateBackupPortRange(t *testing.T) {
	for _, port := range []string{"0", "65536", "6868.5"} {
		raw := `{"server":{"port":` + port + `},"providers":[]}`
		if err := ValidateBackupConfig([]byte(raw)); !errors.Is(err, ErrInvalidBackupConfig) {
			t.Errorf("端口 %s 应拒绝，实际 %v", port, err)
		}
	}
}

// 重复 provider id 要拒绝。
func TestValidateBackupDuplicateProviderID(t *testing.T) {
	raw := `{"server":{},"providers":[{"id":"a"},{"id":"a"}]}`
	if err := ValidateBackupConfig([]byte(raw)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("重复 id 应拒绝，实际 %v", err)
	}
}

// 未知协议要拒绝。
func TestValidateBackupUnknownProtocol(t *testing.T) {
	raw := `{"server":{},"providers":[{"id":"a","protocol":"unknown-proto"}]}`
	if err := ValidateBackupConfig([]byte(raw)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("未知协议应拒绝，实际 %v", err)
	}
	// 已知协议要通过
	raw = `{"server":{},"providers":[{"id":"a","protocol":"openai"}]}`
	if err := ValidateBackupConfig([]byte(raw)); err != nil {
		t.Errorf("openai 应通过，实际 %v", err)
	}
}

// models 里含非字符串要拒绝。
func TestValidateBackupModelsType(t *testing.T) {
	raw := `{"server":{},"providers":[{"id":"a","models":["ok",123]}]}`
	if err := ValidateBackupConfig([]byte(raw)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("models 含数字应拒绝，实际 %v", err)
	}
}

// keys 超长要拒绝。
func TestValidateBackupKeyTooLong(t *testing.T) {
	long := make([]byte, 16385)
	for i := range long {
		long[i] = 'k'
	}
	raw := `{"server":{},"providers":[{"id":"a","keys":["` + string(long) + `"]}]}`
	if err := ValidateBackupConfig([]byte(raw)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("key 超长应拒绝，实际 %v", err)
	}
}

// affinity 只允许 enabled 字段。
func TestValidateBackupAffinityOnly(t *testing.T) {
	raw := `{"server":{},"providers":[],"affinity":{"enabled":true}}`
	if err := ValidateBackupConfig([]byte(raw)); err != nil {
		t.Errorf("只含 enabled 应通过，实际 %v", err)
	}
	raw = `{"server":{},"providers":[],"affinity":{"enabled":true,"other":1}}`
	if err := ValidateBackupConfig([]byte(raw)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("含多余字段应拒绝，实际 %v", err)
	}
}

// outbound 的限流策略字段要校验。
func TestValidateBackupOutbound(t *testing.T) {
	ok := `{"server":{},"providers":[],"outbound":{"trae-cn":{"credential":{"maxInFlight":8}}}}`
	if err := ValidateBackupConfig([]byte(ok)); err != nil {
		t.Errorf("合法 outbound 应通过，实际 %v", err)
	}
	// 未知字段
	bad := `{"server":{},"providers":[],"outbound":{"x":{"credential":{"unknown":1}}}}`
	if err := ValidateBackupConfig([]byte(bad)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("未知字段应拒绝，实际 %v", err)
	}
	// 负数
	bad = `{"server":{},"providers":[],"outbound":{"x":{"credential":{"rpm":-1}}}}`
	if err := ValidateBackupConfig([]byte(bad)); !errors.Is(err, ErrInvalidBackupConfig) {
		t.Errorf("负数应拒绝，实际 %v", err)
	}
}

// 遗留未知字段要保留（不能因为不认识就拒绝）。
func TestValidateBackupAllowsLegacyFields(t *testing.T) {
	raw := `{
		"server":{"authKey":"k"},
		"providers":[{"id":"a","legacyField":"whatever"}],
		"someFutureSection":{"x":1}
	}`
	if err := ValidateBackupConfig([]byte(raw)); err != nil {
		t.Errorf("遗留字段不该导致拒绝，实际 %v", err)
	}
}
