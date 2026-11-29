package gateway

import (
	"errors"
	"strings"
	"testing"
)

const testSalt = "test-private-salt-abc123"

// 敏感字段要被脱敏。
func TestRedactSensitiveFields(t *testing.T) {
	cfg := map[string]any{
		"server": map[string]any{
			"authKey": "secret-key-123",
			"port":    float64(6868),
		},
	}
	out, err := RedactConfig(cfg, testSalt)
	if err != nil {
		t.Fatalf("脱敏失败: %v", err)
	}
	server := out["server"].(map[string]any)
	authKey := server["authKey"].(string)
	if !isSecretRef(authKey) {
		t.Errorf("authKey 应被替换成引用，实际 %q", authKey)
	}
	if strings.Contains(authKey, "secret-key-123") {
		t.Error("引用不该含原值")
	}
	// 非敏感字段保持原样
	if server["port"] != float64(6868) {
		t.Errorf("port 不该改，实际 %v", server["port"])
	}
}

// 恢复：引用要能换回原值。
func TestRestoreConfig(t *testing.T) {
	orig := map[string]any{
		"server": map[string]any{"authKey": "secret-key-123"},
	}
	redacted, err := RedactConfig(orig, testSalt)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreConfig(redacted, orig, testSalt)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	server := restored["server"].(map[string]any)
	if server["authKey"] != "secret-key-123" {
		t.Errorf("应恢复原值，实际 %v", server["authKey"])
	}
}

// 关键：伪造的引用要拒绝。
func TestRestoreRejectsForgedRef(t *testing.T) {
	orig := map[string]any{
		"server": map[string]any{"authKey": "real-secret"},
	}
	forged := map[string]any{
		"server": map[string]any{"authKey": SecretRefPrefix + strings.Repeat("0", 64)},
	}
	if _, err := RestoreConfig(forged, orig, testSalt); !errors.Is(err, ErrInvalidSecretRef) {
		t.Errorf("伪造引用应被拒绝，实际 %v", err)
	}
}

// 关键：路径绑定的引用不能跨字段挪用。
func TestRestoreRejectsCrossPathRef(t *testing.T) {
	orig := map[string]any{
		"providers": []any{
			map[string]any{
				"id": "a",
				"accounts": []any{
					map[string]any{"id": "acc1", "access": "token-1"},
				},
			},
			map[string]any{
				"id": "b",
				"accounts": []any{
					map[string]any{"id": "acc2", "access": "token-2"},
				},
			},
		},
	}
	redacted, err := RedactConfig(orig, testSalt)
	if err != nil {
		t.Fatal(err)
	}
	provs := redacted["providers"].([]any)
	// 取出 acc1 的 access 引用
	acc1Ref := provs[0].(map[string]any)["accounts"].([]any)[0].(map[string]any)["access"].(string)
	// 把它塞到 acc2 的 access 上
	provs[1].(map[string]any)["accounts"].([]any)[0].(map[string]any)["access"] = acc1Ref

	if _, err := RestoreConfig(redacted, orig, testSalt); !errors.Is(err, ErrInvalidSecretRef) {
		t.Errorf("跨路径挪用引用应被拒绝，实际 %v", err)
	}
}

// 不同 salt 产生的引用不同。
func TestRedactSaltSensitive(t *testing.T) {
	cfg := map[string]any{"token": "value"}
	out1, _ := RedactConfig(cfg, "salt-a")
	out2, _ := RedactConfig(cfg, "salt-b")
	if out1["token"] == out2["token"] {
		t.Error("不同 salt 应产生不同引用")
	}
}

// 同 salt 同路径同值 → 同引用（稳定）。
func TestRedactStable(t *testing.T) {
	cfg := map[string]any{"token": "value"}
	out1, _ := RedactConfig(cfg, testSalt)
	out2, _ := RedactConfig(cfg, testSalt)
	if out1["token"] != out2["token"] {
		t.Error("同输入应得同引用")
	}
}

// 空值不脱敏（没有秘密可言）。
func TestRedactEmptyValue(t *testing.T) {
	cfg := map[string]any{"token": ""}
	out, _ := RedactConfig(cfg, testSalt)
	if out["token"] != "" {
		t.Errorf("空值应保持空，实际 %v", out["token"])
	}
}

// 非敏感字段不脱敏。
func TestRedactNonSensitive(t *testing.T) {
	cfg := map[string]any{
		"name":      "my-provider",
		"baseUrl":   "https://example.com",
		"publicKey": "PUBLIC-KEY-VALUE",
	}
	out, _ := RedactConfig(cfg, testSalt)
	for _, k := range []string{"name", "baseUrl", "publicKey"} {
		if isSecretRef(out[k].(string)) {
			t.Errorf("%s 不该被脱敏", k)
		}
	}
}

// keys 数组要脱敏。
func TestRedactKeysArray(t *testing.T) {
	cfg := map[string]any{
		"keys": []any{"key-1", "key-2"},
	}
	out, _ := RedactConfig(cfg, testSalt)
	keys := out["keys"].([]any)
	for i, k := range keys {
		if !isSecretRef(k.(string)) {
			t.Errorf("keys[%d] 应被脱敏，实际 %q", i, k)
		}
	}
}

// keys 数组的恢复：顺序变化也能对上。
func TestRestoreKeysOrderIndependent(t *testing.T) {
	orig := map[string]any{"keys": []any{"key-1", "key-2"}}
	redacted, _ := RedactConfig(orig, testSalt)
	// 交换顺序
	keys := redacted["keys"].([]any)
	redacted["keys"] = []any{keys[1], keys[0]}

	restored, err := RestoreConfig(redacted, orig, testSalt)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	got := restored["keys"].([]any)
	if got[0] != "key-2" || got[1] != "key-1" {
		t.Errorf("顺序应跟随引用，实际 %v", got)
	}
}

// headers 里的值要脱敏。
func TestRedactHeaders(t *testing.T) {
	cfg := map[string]any{
		"headers": map[string]any{
			"X-Custom": "secret-value",
		},
	}
	out, _ := RedactConfig(cfg, testSalt)
	h := out["headers"].(map[string]any)
	if !isSecretRef(h["X-Custom"].(string)) {
		t.Error("headers 里的值应被脱敏")
	}
}

// providers 数组按 id 对齐（顺序变化也能恢复）。
func TestRestoreProvidersByID(t *testing.T) {
	orig := map[string]any{
		"providers": []any{
			map[string]any{"id": "a", "token": "token-a"},
			map[string]any{"id": "b", "token": "token-b"},
		},
	}
	redacted, _ := RedactConfig(orig, testSalt)
	// 交换顺序
	provs := redacted["providers"].([]any)
	redacted["providers"] = []any{provs[1], provs[0]}

	restored, err := RestoreConfig(redacted, orig, testSalt)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	got := restored["providers"].([]any)
	if got[0].(map[string]any)["id"] != "b" || got[0].(map[string]any)["token"] != "token-b" {
		t.Errorf("应按 id 恢复，实际 %v", got[0])
	}
}

// 数组元素缺 id 要报错。
func TestRedactProvidersMissingID(t *testing.T) {
	cfg := map[string]any{
		"providers": []any{
			map[string]any{"token": "x"},
		},
	}
	if _, err := RedactConfig(cfg, testSalt); err == nil {
		t.Error("缺 id 应报错")
	}
}

// id 重复要报错。
func TestRedactProvidersDuplicateID(t *testing.T) {
	cfg := map[string]any{
		"providers": []any{
			map[string]any{"id": "a"},
			map[string]any{"id": "a"},
		},
	}
	if _, err := RedactConfig(cfg, testSalt); err == nil {
		t.Error("id 重复应报错")
	}
}

// salt 为空要报错。
func TestRedactRequiresSalt(t *testing.T) {
	if _, err := RedactConfig(map[string]any{}, ""); err == nil {
		t.Error("空 salt 应报错")
	}
	if _, err := RedactConfig(nil, testSalt); err == nil {
		t.Error("nil 配置应报错")
	}
}

// 嵌套结构要递归处理。
func TestRedactNested(t *testing.T) {
	cfg := map[string]any{
		"a": map[string]any{
			"b": map[string]any{
				"c": map[string]any{"token": "deep-secret"},
			},
		},
	}
	out, err := RedactConfig(cfg, testSalt)
	if err != nil {
		t.Fatal(err)
	}
	deep := out["a"].(map[string]any)["b"].(map[string]any)["c"].(map[string]any)
	if !isSecretRef(deep["token"].(string)) {
		t.Error("深层字段应被脱敏")
	}
	// 恢复
	restored, err := RestoreConfig(out, cfg, testSalt)
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	rv := restored["a"].(map[string]any)["b"].(map[string]any)["c"].(map[string]any)
	if rv["token"] != "deep-secret" {
		t.Errorf("应恢复，实际 %v", rv["token"])
	}
}
