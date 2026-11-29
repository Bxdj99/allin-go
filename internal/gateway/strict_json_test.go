package gateway

import (
	"errors"
	"strings"
	"testing"
)

// 合法 JSON 要通过。
func TestStrictJSONValid(t *testing.T) {
	cases := []string{
		`{}`,
		`[]`,
		`null`,
		`true`,
		`false`,
		`0`,
		`-1`,
		`1.5`,
		`1e10`,
		`-1.5e-10`,
		`"hello"`,
		`{"a":1}`,
		`{"a":{"b":[1,2,{"c":null}]}}`,
		`[1,"two",true,null,{"x":[]}]`,
		`{"中文":"值"}`,
		`{"esc":"a\nb\tc\"d\\e\/f"}`,
		`{"uni":"\u4e2d\u6587"}`,
	}
	for _, c := range cases {
		if err := ValidateStrictJSON(c); err != nil {
			t.Errorf("%q 应通过，实际 %v", c, err)
		}
	}
}

// 关键：重复键必须拒绝（Go 的 encoding/json 会静默接受）。
func TestStrictJSONRejectsDuplicateKeys(t *testing.T) {
	cases := []string{
		`{"a":1,"a":2}`,
		`{"authKey":"safe","authKey":"evil"}`,
		`{"x":{"a":1,"a":2}}`,
		`[{"k":1,"k":2}]`,
	}
	for _, c := range cases {
		if err := ValidateStrictJSON(c); !errors.Is(err, ErrStrictJSON) {
			t.Errorf("%q 有重复键，应拒绝，实际 %v", c, err)
		}
	}
}

// 各种畸形 JSON 要拒绝。
func TestStrictJSONInvalid(t *testing.T) {
	cases := []string{
		``,
		`{`,
		`}`,
		`{"a"}`,
		`{"a":}`,
		`{"a":1,}`,
		`[1,]`,
		`{a:1}`,
		`{'a':1}`,
		`{"a":01}`,       // 前导零
		`{"a":+1}`,       // + 号
		`{"a":.5}`,       // 裸小数点
		`{"a":1.}`,       // 小数点后没数字
		`{"a":1e}`,       // 指数没数字
		`{"a":NaN}`,      // NaN
		`{"a":Infinity}`, // Infinity
		`{"a":1}xyz`,     // 尾随垃圾
		`{"a":1} {"b":2}`,
		"{\"a\":\"\x01\"}", // 未转义控制字符
		`{"a":"\q"}`,       // 非法转义
		`{"a":"\u12"}`,     // 不完整 unicode
		`{"a":"\uZZZZ"}`,   // 非法 hex
	}
	for _, c := range cases {
		if err := ValidateStrictJSON(c); !errors.Is(err, ErrStrictJSON) {
			t.Errorf("%q 应被拒绝，实际 %v", c, err)
		}
	}
}

// 深度超限要拒绝。
func TestStrictJSONDepthLimit(t *testing.T) {
	deep := strings.Repeat(`{"a":`, strictMaxDepth+5) + "1" + strings.Repeat("}", strictMaxDepth+5)
	if err := ValidateStrictJSON(deep); !errors.Is(err, ErrStrictJSON) {
		t.Errorf("超深嵌套应拒绝，实际 %v", err)
	}
	// 刚好在限内应通过
	ok := strings.Repeat(`{"a":`, strictMaxDepth-1) + "1" + strings.Repeat("}", strictMaxDepth-1)
	if err := ValidateStrictJSON(ok); err != nil {
		t.Errorf("限内应通过，实际 %v", err)
	}
}

// 节点数超限要拒绝。
func TestStrictJSONNodeLimit(t *testing.T) {
	// 构造一个超多元素的数组
	var sb strings.Builder
	sb.WriteString("[")
	for i := 0; i < strictMaxNodes+10; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString("1")
	}
	sb.WriteString("]")
	if err := ValidateStrictJSON(sb.String()); !errors.Is(err, ErrStrictJSON) {
		t.Error("节点超限应拒绝")
	}
}

// 嵌套数组也要能处理。
func TestStrictJSONNestedArrays(t *testing.T) {
	if err := ValidateStrictJSON(`[[[[[1]]]]]`); err != nil {
		t.Errorf("嵌套数组应通过，实际 %v", err)
	}
}

// 空对象/数组在深层也要通过。
func TestStrictJSONEmptyNested(t *testing.T) {
	if err := ValidateStrictJSON(`{"a":{},"b":[],"c":{"d":{}}}`); err != nil {
		t.Errorf("应通过，实际 %v", err)
	}
}

// 不同键顺序的同一对象都合法。
func TestStrictJSONKeyOrder(t *testing.T) {
	for _, c := range []string{
		`{"a":1,"b":2}`,
		`{"b":2,"a":1}`,
	} {
		if err := ValidateStrictJSON(c); err != nil {
			t.Errorf("%q 应通过，实际 %v", c, err)
		}
	}
}
