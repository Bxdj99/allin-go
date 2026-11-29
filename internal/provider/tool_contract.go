package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// 工具调用的严格结构校验。
//
// 移植自上游 ToolContract.java。
//
// 核心原则（上游注释）：**只做严格的结构校验，绝不改写 tool id 或参数片段**。
//
// 为什么不能「顺手修一下」：
//   - 改写 tool id 会让上游的 tool_call_id 对不上，整个工具链断掉；
//   - 「补齐」残缺的参数等于替模型编造输入，可能触发真实副作用。
//
// 所以这里只回答「这个参数能不能用」，不能用就明确报错，
// 由调用方决定是重试、换模型还是告知用户。

// 工具参数校验错误。
var (
	// ErrToolIndexInvalid 表示 tool index 不是非负整数。
	ErrToolIndexInvalid = errors.New("tool index 必须是非负整数")
	// ErrToolArgsNotObject 表示工具参数不是严格的 JSON 对象。
	ErrToolArgsNotObject = errors.New("tool arguments 必须是严格的 JSON 对象")
)

// ToolIndex 校验并返回一个 tool index。
//
// 只接受非负整数。浮点、字符串、负数一律拒绝 ——
// 因为下游按 index 定位工具，类型不对会静默错位。
func ToolIndex(value any) (int, error) {
	switch x := value.(type) {
	case float64:
		if x != float64(int64(x)) || x < 0 {
			return 0, ErrToolIndexInvalid
		}
		return int(x), nil
	case int:
		if x < 0 {
			return 0, ErrToolIndexInvalid
		}
		return x, nil
	case int64:
		if x < 0 {
			return 0, ErrToolIndexInvalid
		}
		return int(x), nil
	case json.Number:
		n, err := x.Int64()
		if err != nil || n < 0 {
			return 0, ErrToolIndexInvalid
		}
		return int(n), nil
	}
	return 0, ErrToolIndexInvalid
}

// ToolInput 校验工具参数是严格的 JSON 对象。
//
// 要求：
//   - 必须是非空、首字符为 '{' 的严格 JSON；
//   - 嵌套深度不超过 128 层（防递归炸栈）；
//   - 不接受尾随垃圾（`{"a":1}xyz` 这类）。
//
// 返回解析后的对象，失败返回 ErrToolArgsNotObject。
func ToolInput(text string) (map[string]any, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || trimmed[0] != '{' {
		return nil, ErrToolArgsNotObject
	}
	if !strictJSON(trimmed) {
		return nil, ErrToolArgsNotObject
	}
	var out map[string]any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	// 不用 UseNumber：这里只做校验，返回标准类型即可
	if err := dec.Decode(&out); err != nil {
		return nil, ErrToolArgsNotObject
	}
	// 确认没有尾随内容
	if dec.More() {
		return nil, ErrToolArgsNotObject
	}
	return out, nil
}

// strictJSON 用一个递归下降解析器做严格语法校验。
//
// 为什么不用 encoding/json 直接判断：
// Go 的 json.Unmarshal 会接受一些上游不接受的东西（比如重复键虽然接受，
// 但更关键的是它对某些畸形数字/控制字符的宽容度与上游不同）。
// 上游写了一个手写解析器，这里照抄同样的严格度。
func strictJSON(s string) bool {
	p := &jsonSyntaxParser{s: s}
	if !p.value(0) {
		return false
	}
	p.ws()
	return p.i == len(p.s)
}

// jsonSyntaxParser 是一个最小的严格 JSON 语法检查器。
type jsonSyntaxParser struct {
	s string
	i int
}

func (p *jsonSyntaxParser) ws() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\r', '\n':
			p.i++
		default:
			return
		}
	}
}

func (p *jsonSyntaxParser) take(c byte) bool {
	p.ws()
	if p.i < len(p.s) && p.s[p.i] == c {
		p.i++
		return true
	}
	return false
}

func (p *jsonSyntaxParser) value(depth int) bool {
	if depth > 128 {
		return false
	}
	p.ws()
	if p.i >= len(p.s) {
		return false
	}
	switch p.s[p.i] {
	case '"':
		return p.str()
	case '{':
		p.i++
		if p.take('}') {
			return true
		}
		for {
			p.ws()
			if !p.str() {
				return false
			}
			if !p.take(':') {
				return false
			}
			if !p.value(depth + 1) {
				return false
			}
			if p.take('}') {
				return true
			}
			if !p.take(',') {
				return false
			}
		}
	case '[':
		p.i++
		if p.take(']') {
			return true
		}
		for {
			if !p.value(depth + 1) {
				return false
			}
			if p.take(']') {
				return true
			}
			if !p.take(',') {
				return false
			}
		}
	}
	// 数字 / true / false / null
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == ',' || c == ']' || c == '}' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			break
		}
		p.i++
	}
	token := p.s[start:p.i]
	if token == "true" || token == "false" || token == "null" {
		return true
	}
	return validJSONNumber(token)
}

// str 解析一个 JSON 字符串。
func (p *jsonSyntaxParser) str() bool {
	if p.i >= len(p.s) || p.s[p.i] != '"' {
		return false
	}
	p.i++
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		if c == '"' {
			return true
		}
		// 控制字符必须转义
		if c < 32 {
			return false
		}
		if c == '\\' {
			if p.i >= len(p.s) {
				return false
			}
			esc := p.s[p.i]
			p.i++
			switch esc {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				// ok
			case 'u':
				// 必须有 4 位十六进制
				if p.i+4 > len(p.s) {
					return false
				}
				for k := 0; k < 4; k++ {
					h := p.s[p.i+k]
					if !isHexDigit(h) {
						return false
					}
				}
				p.i += 4
			default:
				return false
			}
		}
	}
	return false
}

// validJSONNumber 校验一个数字 token。
//
// 严格按 JSON 规范：不允许前导零、不允许 + 号、不允许裸小数点。
func validJSONNumber(token string) bool {
	if token == "" {
		return false
	}
	s := token
	if s[0] == '-' {
		s = s[1:]
		if s == "" {
			return false
		}
	}
	// 整数部分：0 或 [1-9][0-9]*
	if s[0] == '0' {
		s = s[1:]
	} else if s[0] >= '1' && s[0] <= '9' {
		for len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
			s = s[1:]
		}
	} else {
		return false
	}
	// 小数部分
	if len(s) > 0 && s[0] == '.' {
		s = s[1:]
		if s == "" || s[0] < '0' || s[0] > '9' {
			return false
		}
		for len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
			s = s[1:]
		}
	}
	// 指数部分
	if len(s) > 0 && (s[0] == 'e' || s[0] == 'E') {
		s = s[1:]
		if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
			s = s[1:]
		}
		if s == "" || s[0] < '0' || s[0] > '9' {
			return false
		}
		for len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
			s = s[1:]
		}
	}
	return s == ""
}

// isHexDigit 判断是否是十六进制数字。
func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// ValidateToolCalls 校验一组工具调用，返回第一个错误。
//
// 只校验，不修改任何内容。
func ValidateToolCalls(calls []any) error {
	for i, c := range calls {
		call, ok := c.(map[string]any)
		if !ok {
			return fmt.Errorf("第 %d 个工具调用不是对象", i)
		}
		fn, ok := call["function"].(map[string]any)
		if !ok {
			return fmt.Errorf("第 %d 个工具调用缺少 function", i)
		}
		if name, _ := fn["name"].(string); strings.TrimSpace(name) == "" {
			return fmt.Errorf("第 %d 个工具调用缺少 name", i)
		}
		if args, ok := fn["arguments"].(string); ok && strings.TrimSpace(args) != "" {
			if _, err := ToolInput(args); err != nil {
				return fmt.Errorf("第 %d 个工具调用的参数不合法: %w", i, err)
			}
		}
	}
	return nil
}

// FormatByteCount 把字节数格式化成人类可读形式。
//
// 对齐上游 ContextGuard.formatBytes。
func FormatByteCount(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	suffix := []string{"KB", "MB", "GB", "TB"}
	if exp >= len(suffix) {
		exp = len(suffix) - 1
	}
	return fmt.Sprintf("%.1f %s", float64(n)/float64(div), suffix[exp])
}
