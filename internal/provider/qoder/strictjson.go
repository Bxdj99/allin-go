package qoder

import (
	"errors"
	"strings"
)

// 严格 JSON 语法校验（Qoder 包内部用）。
//
// 与 gateway/strict_json.go 同源（都来自上游 BoundedStrictJson），
// 但放在这里是因为 provider 包不能反向依赖 gateway 包。
//
// 关键特性：**拒绝重复键**。Go 的 encoding/json 会静默接受
// {"a":1,"a":2} 并只保留最后一个，不同解析器可能读到不同结果。

// ErrQoderStrictJSON 表示 JSON 不符合严格语法。
var ErrQoderStrictJSON = errors.New("invalid strict JSON")

const (
	qoderStrictMaxDepth = 48
	qoderStrictMaxNodes = 100000
)

// ValidateStrictJSONText 用严格语法校验一段 JSON 文本。
func ValidateStrictJSONText(text string) error {
	p := &qoderJSONParser{s: text}
	if err := p.value(0); err != nil {
		return err
	}
	p.ws()
	if p.i != len(p.s) {
		return ErrQoderStrictJSON
	}
	return nil
}

type qoderJSONParser struct {
	s     string
	i     int
	nodes int
}

func (p *qoderJSONParser) ws() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\r', '\n':
			p.i++
		default:
			return
		}
	}
}

func (p *qoderJSONParser) take(c byte) bool {
	p.ws()
	if p.i < len(p.s) && p.s[p.i] == c {
		p.i++
		return true
	}
	return false
}

func (p *qoderJSONParser) value(depth int) error {
	if depth > qoderStrictMaxDepth {
		return ErrQoderStrictJSON
	}
	p.nodes++
	if p.nodes > qoderStrictMaxNodes {
		return ErrQoderStrictJSON
	}
	p.ws()
	if p.i >= len(p.s) {
		return ErrQoderStrictJSON
	}
	switch p.s[p.i] {
	case '"':
		_, err := p.str()
		return err
	case '{':
		p.i++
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
				return ErrQoderStrictJSON // 重复键
			}
			keys[key] = true
			if !p.take(':') {
				return ErrQoderStrictJSON
			}
			if err := p.value(depth + 1); err != nil {
				return err
			}
			if p.take('}') {
				return nil
			}
			if !p.take(',') {
				return ErrQoderStrictJSON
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
				return ErrQoderStrictJSON
			}
		}
	}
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
	if !qoderJSONNumber(token) {
		return ErrQoderStrictJSON
	}
	return nil
}

func (p *qoderJSONParser) str() (string, error) {
	if p.i >= len(p.s) || p.s[p.i] != '"' {
		return "", ErrQoderStrictJSON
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
			return "", ErrQoderStrictJSON
		}
		if c != '\\' {
			sb.WriteByte(c)
			continue
		}
		if p.i >= len(p.s) {
			return "", ErrQoderStrictJSON
		}
		esc := p.s[p.i]
		p.i++
		switch esc {
		case '"', '\\', '/':
			sb.WriteByte(esc)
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
				return "", ErrQoderStrictJSON
			}
			for k := 0; k < 4; k++ {
				c := p.s[p.i+k]
				if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
					return "", ErrQoderStrictJSON
				}
			}
			p.i += 4
		default:
			return "", ErrQoderStrictJSON
		}
	}
	return "", ErrQoderStrictJSON
}

func qoderJSONNumber(token string) bool {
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
	if s[0] == '0' {
		s = s[1:]
	} else if s[0] >= '1' && s[0] <= '9' {
		for len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
			s = s[1:]
		}
	} else {
		return false
	}
	if len(s) > 0 && s[0] == '.' {
		s = s[1:]
		if s == "" || s[0] < '0' || s[0] > '9' {
			return false
		}
		for len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
			s = s[1:]
		}
	}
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
