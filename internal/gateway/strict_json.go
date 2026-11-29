package gateway

import (
	"errors"
	"strings"
)

// 严格 JSON 语法校验。
//
// 移植自上游 BoundedStrictJson.java。
//
// 为什么不能直接用 encoding/json：
//
//  1. **Go 的 json.Unmarshal 会静默接受重复键**，只保留最后一个值。
//     这对配置来说是危险的 —— 攻击者可以构造
//     {"authKey":"safe","authKey":"attacker"}，
//     不同解析器可能读到不同的值（JSON 走私）。
//     上游明确拒绝重复键，Go 版必须一样。
//
//  2. **深度与节点数必须有上限**，否则一个恶意深嵌套 JSON 就能把栈打爆。
//
//  3. Go 的 json 对某些畸形数字（前导零、裸小数点）比标准宽松，
//     严格模式下应当拒绝。

const (
	// strictMaxDepth 是嵌套深度上限。
	strictMaxDepth = 48
	// strictMaxNodes 是节点总数上限。
	strictMaxNodes = 100000
)

// ErrStrictJSON 表示 JSON 不符合严格语法。
var ErrStrictJSON = errors.New("invalid strict JSON")

// ValidateStrictJSON 用严格语法校验一段 JSON 文本。
//
// 与 encoding/json 的差别：
//   - 拒绝重复键
//   - 拒绝前导零、裸小数点、+ 号
//   - 拒绝未转义控制字符
//   - 拒绝尾随垃圾
//   - 深度 > 48 或节点 > 100000 拒绝
func ValidateStrictJSON(text string) error {
	p := &strictParser{s: text}
	if err := p.value(0); err != nil {
		return err
	}
	p.ws()
	if p.i != len(p.s) {
		return ErrStrictJSON
	}
	return nil
}

// strictParser 是严格 JSON 解析器。
type strictParser struct {
	s     string
	i     int
	nodes int
}

func (p *strictParser) ws() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\r', '\n':
			p.i++
		default:
			return
		}
	}
}

func (p *strictParser) take(c byte) bool {
	p.ws()
	if p.i < len(p.s) && p.s[p.i] == c {
		p.i++
		return true
	}
	return false
}

func (p *strictParser) value(depth int) error {
	if depth > strictMaxDepth {
		return ErrStrictJSON
	}
	p.nodes++
	if p.nodes > strictMaxNodes {
		return ErrStrictJSON
	}
	p.ws()
	if p.i >= len(p.s) {
		return ErrStrictJSON
	}
	switch p.s[p.i] {
	case '"':
		_, err := p.str()
		return err
	case '{':
		p.i++
		// 重复键检测
		keys := map[string]bool{}
		if p.take('}') {
			return nil
		}
		for {
			p.ws()
			key, err := p.str()
			if err != nil {
				return err
			}
			if keys[key] {
				// 关键：重复键一律拒绝
				return ErrStrictJSON
			}
			keys[key] = true
			if !p.take(':') {
				return ErrStrictJSON
			}
			if err := p.value(depth + 1); err != nil {
				return err
			}
			if p.take('}') {
				return nil
			}
			if !p.take(',') {
				return ErrStrictJSON
			}
		}
	case '[':
		p.i++
		if p.take(']') {
			return nil
		}
		for {
			if err := p.value(depth + 1); err != nil {
				return err
			}
			if p.take(']') {
				return nil
			}
			if !p.take(',') {
				return ErrStrictJSON
			}
		}
	}
	// 字面量或数字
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
		return nil
	}
	if !strictJSONNumber(token) {
		return ErrStrictJSON
	}
	return nil
}

// str 解析一个 JSON 字符串，返回解码后的值。
func (p *strictParser) str() (string, error) {
	if p.i >= len(p.s) || p.s[p.i] != '"' {
		return "", ErrStrictJSON
	}
	p.i++
	var sb strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		p.i++
		if c == '"' {
			return sb.String(), nil
		}
		if c < 32 {
			// 未转义的控制字符
			return "", ErrStrictJSON
		}
		if c != '\\' {
			sb.WriteByte(c)
			continue
		}
		if p.i >= len(p.s) {
			return "", ErrStrictJSON
		}
		esc := p.s[p.i]
		p.i++
		switch esc {
		case '"':
			sb.WriteByte('"')
		case '\\':
			sb.WriteByte('\\')
		case '/':
			sb.WriteByte('/')
		case 'b':
			sb.WriteByte('\b')
		case 'f':
			sb.WriteByte('\f')
		case 'n':
			sb.WriteByte('\n')
		case 'r':
			sb.WriteByte('\r')
		case 't':
			sb.WriteByte('\t')
		case 'u':
			if p.i+4 > len(p.s) {
				return "", ErrStrictJSON
			}
			var v rune
			for k := 0; k < 4; k++ {
				d := hexVal(p.s[p.i+k])
				if d < 0 {
					return "", ErrStrictJSON
				}
				v = v<<4 | rune(d)
			}
			p.i += 4
			sb.WriteRune(v)
		default:
			return "", ErrStrictJSON
		}
	}
	return "", ErrStrictJSON
}

// hexVal 返回十六进制字符的值。
func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// strictJSONNumber 严格校验数字格式。
func strictJSONNumber(token string) bool {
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
