package qoder

import "testing"

// statedOff 判断：布尔与数字两种写法。
func TestStatedOff(t *testing.T) {
	cases := map[string]bool{
		"false":  true,  // enable:false
		"0":      true,  // enable:0
		"true":   false, // enable:true
		"1":      false, // enable:1
		"absent": false, // 没有 enable 字段
	}
	for kind, want := range cases {
		var entry map[string]any
		switch kind {
		case "false":
			entry = map[string]any{"enable": false}
		case "0":
			entry = map[string]any{"enable": float64(0)}
		case "true":
			entry = map[string]any{"enable": true}
		case "1":
			entry = map[string]any{"enable": float64(1)}
		case "absent":
			entry = map[string]any{}
		}
		if got := statedOff(entry); got != want {
			t.Errorf("%s 应为 %v，实际 %v", kind, want, got)
		}
	}
	if statedOff(nil) {
		t.Error("nil 不该判下线")
	}
}

// statedOffKeys：对象与裸字符串两种形态。
func TestStatedOffKeys(t *testing.T) {
	off := []any{
		map[string]any{"key": "model-a", "name": "A"},
		"model-b",
		map[string]any{"key": "  model-c  "}, // 带空白
		map[string]any{},                     // 无 key，跳过
	}
	keys := statedOffKeys(off)
	for _, want := range []string{"model-a", "model-b", "model-c"} {
		if !keys[want] {
			t.Errorf("应包含 %q，实际 %v", want, keys)
		}
	}
	if len(keys) != 3 {
		t.Errorf("应有 3 个 key，实际 %d: %v", len(keys), keys)
	}
}

// 容量上限。
func TestStatedOffKeysLimit(t *testing.T) {
	off := make([]any, catalogMaxOff+50)
	for i := range off {
		off[i] = map[string]any{"key": "m" + itoaTest(i)}
	}
	keys := statedOffKeys(off)
	if len(keys) > catalogMaxOff {
		t.Errorf("不该超过上限 %d，实际 %d", catalogMaxOff, len(keys))
	}
}

// RememberOff 写入记录。
func TestRememberOff(t *testing.T) {
	acc := map[string]any{}
	disabled := []any{
		map[string]any{"key": "model-a", "name": "A"},
		"model-b",
	}
	RememberOff(acc, disabled)

	stored := StoredOffKeys(acc)
	if !stored["model-a"] || !stored["model-b"] {
		t.Errorf("应记录两个模型，实际 %v", stored)
	}
	if OffObservedAt(acc) <= 0 {
		t.Error("应记录观测时间")
	}
}

// 关键：Qoder 自己路由的 key（auto/default）不该进下线列表。
func TestRememberOffSkipsAppRouted(t *testing.T) {
	acc := map[string]any{}
	RememberOff(acc, []any{
		map[string]any{"key": "auto"},
		map[string]any{"key": "default"},
		map[string]any{"key": "real-model"},
	})
	stored := StoredOffKeys(acc)
	if stored["auto"] || stored["default"] {
		t.Errorf("auto/default 不该进列表，实际 %v", stored)
	}
	if !stored["real-model"] {
		t.Error("真实模型应记录")
	}
}

// 空列表要清空字段（不留旧值）。
func TestRememberOffClearsOnEmpty(t *testing.T) {
	acc := map[string]any{
		offField:         []any{map[string]any{"key": "old"}},
		offObservedField: float64(123456),
	}
	RememberOff(acc, nil)
	if _, has := acc[offField]; has {
		t.Error("应清空旧列表")
	}
	if _, has := acc[offObservedField]; has {
		t.Error("应清空观测时间")
	}
}

// 覆盖旧值。
func TestRememberOffOverwrites(t *testing.T) {
	acc := map[string]any{}
	RememberOff(acc, []any{"model-a"})
	RememberOff(acc, []any{"model-b"})
	stored := StoredOffKeys(acc)
	if stored["model-a"] {
		t.Error("旧值应被覆盖")
	}
	if !stored["model-b"] {
		t.Error("新值应记录")
	}
}

// StoredOff 单个判断。
func TestStoredOff(t *testing.T) {
	acc := map[string]any{}
	RememberOff(acc, []any{"model-a"})
	if !StoredOff(acc, "model-a") {
		t.Error("应判下线")
	}
	if StoredOff(acc, "model-b") {
		t.Error("不在列表不该判下线")
	}
	if StoredOff(acc, "") {
		t.Error("空模型名不该判下线")
	}
	if StoredOff(nil, "model-a") {
		t.Error("nil 账号不该判下线")
	}
}

// DisabledEntries 从目录列表里提取。
func TestDisabledEntries(t *testing.T) {
	listing := map[string]any{
		"models": []any{
			map[string]any{"key": "on-model", "enable": true},
			map[string]any{"key": "off-model", "enable": false},
			map[string]any{"key": "zero-model", "enable": float64(0)},
			map[string]any{"key": "no-enable"},
		},
	}
	got := DisabledEntries(listing)
	if len(got) != 2 {
		t.Fatalf("应有 2 个下线条目，实际 %d", len(got))
	}
	keys := statedOffKeys(got)
	if !keys["off-model"] || !keys["zero-model"] {
		t.Errorf("下线条目不对: %v", keys)
	}
	if keys["on-model"] || keys["no-enable"] {
		t.Errorf("在线条目不该出现: %v", keys)
	}
}

// DisabledEntries 对 nil / 缺 models 返回 nil。
func TestDisabledEntriesEmpty(t *testing.T) {
	if got := DisabledEntries(nil); got != nil {
		t.Error("nil 应返回 nil")
	}
	if got := DisabledEntries(map[string]any{}); got != nil {
		t.Error("缺 models 应返回 nil")
	}
}

// OffObservedAt 边界。
func TestOffObservedAt(t *testing.T) {
	if OffObservedAt(nil) != 0 {
		t.Error("nil 应返回 0")
	}
	if OffObservedAt(map[string]any{}) != 0 {
		t.Error("缺失应返回 0")
	}
	if OffObservedAt(map[string]any{offObservedField: float64(0)}) != 0 {
		t.Error("0 应返回 0")
	}
	if OffObservedAt(map[string]any{offObservedField: float64(-1)}) != 0 {
		t.Error("负数应返回 0")
	}
	if got := OffObservedAt(map[string]any{offObservedField: float64(999)}); got != 999 {
		t.Errorf("应为 999，实际 %d", got)
	}
}

// itoaTest 测试用整数转字符串。
func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
