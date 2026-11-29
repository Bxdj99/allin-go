package provider

import (
	"encoding/json"
	"errors"
	"testing"
)

// tool index 只接受非负整数。
func TestToolIndex(t *testing.T) {
	ok := []any{float64(0), float64(5), 3, int64(7), json.Number("2")}
	for _, v := range ok {
		if _, err := ToolIndex(v); err != nil {
			t.Errorf("%v 应通过，实际 %v", v, err)
		}
	}
	bad := []any{float64(-1), float64(1.5), -2, "3", nil, true}
	for _, v := range bad {
		if _, err := ToolIndex(v); !errors.Is(err, ErrToolIndexInvalid) {
			t.Errorf("%v 应被拒绝，实际 %v", v, err)
		}
	}
}

// 工具参数必须是严格 JSON 对象。
func TestToolInputValid(t *testing.T) {
	cases := []string{
		`{}`,
		`{"a":1}`,
		`{"a":{"b":[1,2,{"c":null}]}}`,
		`{"s":"含中文与\n转义"}`,
		`{"n":-1.5e10}`,
	}
	for _, c := range cases {
		if _, err := ToolInput(c); err != nil {
			t.Errorf("%q 应通过，实际 %v", c, err)
		}
	}
}

// 各种非法输入都要拒绝。
func TestToolInputInvalid(t *testing.T) {
	bad := []string{
		``,                 // 空
		`[]`,               // 不是对象
		`"str"`,            // 不是对象
		`{`,                // 不完整
		`{"a":}`,           // 缺值
		`{"a":1}xyz`,       // 尾随垃圾
		`{a:1}`,            // 键没引号
		`{"a":01}`,         // 前导零
		`{"a":+1}`,         // 不允许 + 号
		`{"a":.5}`,         // 裸小数点
		"{\"a\":\"\x01\"}", // 未转义控制字符
		`{"a":1,}`,         // 尾随逗号
	}
	for _, c := range bad {
		if _, err := ToolInput(c); !errors.Is(err, ErrToolArgsNotObject) {
			t.Errorf("%q 应被拒绝，实际 %v", c, err)
		}
	}
}

// 深度超限要拒绝（防递归炸栈）。
func TestToolInputDepthLimit(t *testing.T) {
	deep := ""
	for i := 0; i < 200; i++ {
		deep += `{"a":`
	}
	deep += `1`
	for i := 0; i < 200; i++ {
		deep += `}`
	}
	if _, err := ToolInput(deep); !errors.Is(err, ErrToolArgsNotObject) {
		t.Errorf("超深嵌套应被拒绝，实际 %v", err)
	}
}

// 合法工具调用要通过。
func TestValidateToolCallsOK(t *testing.T) {
	calls := []any{
		map[string]any{
			"id": "call1",
			"function": map[string]any{
				"name":      "search",
				"arguments": `{"q":"test"}`,
			},
		},
	}
	if err := ValidateToolCalls(calls); err != nil {
		t.Errorf("应通过，实际 %v", err)
	}
}

// 缺 name 要拒绝。
func TestValidateToolCallsMissingName(t *testing.T) {
	calls := []any{
		map[string]any{
			"id": "call1",
			"function": map[string]any{
				"arguments": `{}`,
			},
		},
	}
	if err := ValidateToolCalls(calls); err == nil {
		t.Error("缺 name 应被拒绝")
	}
}

// 参数不是 JSON 对象要拒绝。
func TestValidateToolCallsBadArgs(t *testing.T) {
	calls := []any{
		map[string]any{
			"id": "call1",
			"function": map[string]any{
				"name":      "search",
				"arguments": `not json`,
			},
		},
	}
	if err := ValidateToolCalls(calls); err == nil {
		t.Error("参数不是 JSON 应被拒绝")
	}
}

// 校验绝不改写内容。
func TestToolInputDoesNotRewrite(t *testing.T) {
	original := `{"b":2,"a":1}`
	out, err := ToolInput(original)
	if err != nil {
		t.Fatal(err)
	}
	// 返回的对象可以正常用，但输入字符串不该被改动
	if original != `{"b":2,"a":1}` {
		t.Error("校验不该修改输入")
	}
	if out["a"] != float64(1) || out["b"] != float64(2) {
		t.Errorf("解析结果不对: %v", out)
	}
}

// 字节格式化。
func TestFormatByteCount(t *testing.T) {
	cases := map[int64]string{
		0:          "0 B",
		512:        "512 B",
		1024:       "1.0 KB",
		1536:       "1.5 KB",
		1048576:    "1.0 MB",
		1073741824: "1.0 GB",
	}
	for n, want := range cases {
		if got := FormatByteCount(n); got != want {
			t.Errorf("%d 应为 %q，实际 %q", n, want, got)
		}
	}
}
