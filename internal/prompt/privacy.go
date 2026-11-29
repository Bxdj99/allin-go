package prompt

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"sync"
)

// 文本隐私脱敏。
//
// 移植自上游 PrivacyMasker.java。
//
// 用途：把请求/响应里的敏感信息（API Key、邮箱、手机号等）替换成
// {{MASK_TYPE_xxxx}} 形式的占位符，响应回来时再还原。
// 这样日志、面板、诊断接口都能安全展示。
//
// 一个必须照抄的坑（上游注释原话）：
//
//	这里刻意不用 \b。Java 的 \b 按 Unicode 的 isLetterOrDigit 判边界，
//	汉字也算 word 字符，导致「我的手机号是13812345678」这类中文紧邻
//	敏感信息时 \b 判定失败、整条规则静默失效。
//	改用只针对 ASCII 的前后否定断言。
//
// Go 的 regexp 默认不支持 lookbehind，所以用「前后捕获 + 手动判边界」
// 的等价做法，效果一致。

// ErrPrivacy 表示脱敏过程中的不可恢复错误。
var ErrPrivacy = errors.New("隐私脱敏失败")

// PrivacyConfig 是脱敏开关。
type PrivacyConfig struct {
	Enabled bool `json:"enabled"`
	// MaskAPIKeys 默认开启。
	MaskAPIKeys bool `json:"maskApiKeys"`
	// MaskEmails 默认开启。
	MaskEmails bool `json:"maskEmails"`
	// MaskPhones 默认开启。
	MaskPhones bool `json:"maskPhones"`
	// MaskIDs 默认关闭：格式固定、误伤率低，但很多人不需要。
	MaskIDs bool `json:"maskIds"`
	// MaskBankCards 默认关闭：容易误伤时间戳、订单号。
	MaskBankCards bool `json:"maskBankCards"`
	// MaskLandlines 默认关闭。
	MaskLandlines bool `json:"maskLandlines"`
	// CustomPatterns 是用户自定义正则，一行一条。
	CustomPatterns []string `json:"customPatterns"`
}

// DefaultPrivacyConfig 返回上游的默认开关。
func DefaultPrivacyConfig() *PrivacyConfig {
	return &PrivacyConfig{
		Enabled:     true,
		MaskAPIKeys: true,
		MaskEmails:  true,
		MaskPhones:  true,
	}
}

// 敏感信息的正则。
//
// 注意：全部不用 \b，改用「匹配串前后不能是字母数字」的手工判定。
// 原因见文件头注释。
var (
	// apiKeyRe 匹配常见的 API Key 形态。
	apiKeyRe = regexp.MustCompile(`(?:sk-[a-zA-Z0-9][a-zA-Z0-9_-]{19,}|ghp_[a-zA-Z0-9]{36}|github_pat_[a-zA-Z0-9_]{30,}|xox[baprs]-[a-zA-Z0-9]{10,}|AIza[0-9A-Za-z-_]{35}|Bearer\s+[a-zA-Z0-9\-_.]{24,})`)
	// emailRe 匹配邮箱。
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,7}`)
	// phoneRe 匹配中国大陆手机号（可带国家码）。
	phoneRe = regexp.MustCompile(`(?:\+?\d{1,3}[- ]?)?1[3-9]\d{9}`)
	// idRe 匹配 18 位身份证（含出生日期粗校验）。
	idRe = regexp.MustCompile(`[1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]`)
	// bankRe 匹配 16-19 位连续数字。
	bankRe = regexp.MustCompile(`\d{16,19}`)
	// landlineRe 匹配座机。
	landlineRe = regexp.MustCompile(`0\d{2,3}[- ]?\d{7,8}`)
	// tokenRe 匹配已生成的占位符。
	tokenRe = regexp.MustCompile(`\{\{MASK_[A-Za-z0-9_]+\}\}`)
)

// privacySession 是一次对话的占位符映射。
type privacySession struct {
	mu sync.Mutex
	// placeholderToReal 占位符 → 原值。
	placeholderToReal map[string]string
	// realToPlaceholder 类型+原值 → 占位符。
	realToPlaceholder map[string]string
	// reserved 是被「原样保留」的占位符（用户文本里本来就有的）。
	reserved map[string]string
	// key 是本会话的 HMAC 密钥。
	key []byte
	// intercepted 是本次拦截的敏感信息条数。
	intercepted int
}

// NewPrivacySession 创建一个脱敏会话。
func NewPrivacySession() *PrivacySession {
	key := make([]byte, 32)
	if _, err := randomRead(key); err != nil {
		// 取不到真随机就退回时间派生：占位符只需稳定，不需要密码学保密
		seed := uint64(len(key)) + 0x9E3779B97F4A7C15
		for i := range key {
			seed ^= seed << 13
			seed ^= seed >> 7
			seed ^= seed << 17
			key[i] = byte(seed >> 56)
		}
	}
	return &PrivacySession{s: &privacySession{
		placeholderToReal: map[string]string{},
		realToPlaceholder: map[string]string{},
		reserved:          map[string]string{},
		key:               key,
	}}
}

// PrivacySession 是脱敏会话的公开句柄。
type PrivacySession struct {
	s *privacySession
}

// InterceptedCount 返回本次拦截的敏感信息条数。
func (p *PrivacySession) InterceptedCount() int {
	if p == nil || p.s == nil {
		return 0
	}
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return p.s.intercepted
}

// Restore 把文本里的占位符还原成原值。
func (p *PrivacySession) Restore(text string) string {
	if p == nil || p.s == nil || text == "" {
		return text
	}
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	return tokenRe.ReplaceAllStringFunc(text, func(tok string) string {
		if real, ok := p.s.placeholderToReal[tok]; ok {
			return real
		}
		return tok
	})
}

// CheckPrivacyMatch 只检测不脱敏，用于「这条内容要不要拦」。
func CheckPrivacyMatch(input string, cfg *PrivacyConfig) bool {
	if input == "" {
		return false
	}
	if cfg == nil {
		cfg = DefaultPrivacyConfig()
	}
	if !cfg.Enabled {
		return false
	}
	tokens := tokenRanges(input)
	for _, p := range privacyPatterns(cfg) {
		for _, m := range p.re.FindAllStringIndex(input, -1) {
			if m[0] == m[1] {
				continue
			}
			// 前后边界检查（替代 \b）
			if !asciiBoundaryOK(input, m[0], m[1]) {
				continue
			}
			// 不与已有占位符重叠
			if !overlapsToken(m[0], m[1], tokens) {
				return true
			}
		}
	}
	return false
}

// MaskPrivacy 脱敏文本。
//
// 返回脱敏后的文本。占位符形如 {{MASK_PHONE_ab12cd34}}。
func (p *PrivacySession) MaskPrivacy(input string, cfg *PrivacyConfig) (string, error) {
	if p == nil || p.s == nil {
		return input, ErrPrivacy
	}
	if input == "" {
		return input, nil
	}
	if cfg == nil {
		cfg = DefaultPrivacyConfig()
	}
	if !cfg.Enabled {
		return input, nil
	}

	p.s.mu.Lock()
	defer p.s.mu.Unlock()

	// 先登记用户文本里本来就有的占位符形态，之后跳过它们
	for _, tok := range tokenRe.FindAllString(input, -1) {
		// 如果一个「看起来像占位符」的串恰好和已存在的映射同名，无法安全还原
		if _, exists := p.s.placeholderToReal[tok]; exists {
			return input, ErrPrivacy
		}
		if len(p.s.reserved) >= privacyMaxEntries {
			return input, ErrPrivacy
		}
		p.s.reserved[tok] = tok
	}

	result := input
	for _, pat := range privacyPatterns(cfg) {
		var err error
		result, err = p.maskByPattern(result, pat, pat.typ)
		if err != nil {
			return input, err
		}
	}
	return result, nil
}

// privacyPattern 是一种敏感信息的匹配器。
type privacyPattern struct {
	re  *regexp.Regexp
	typ string
}

// privacyPatterns 按配置返回要应用的规则。
func privacyPatterns(cfg *PrivacyConfig) []privacyPattern {
	var out []privacyPattern
	if cfg.MaskAPIKeys {
		out = append(out, privacyPattern{apiKeyRe, "API_KEY"})
	}
	if cfg.MaskEmails {
		out = append(out, privacyPattern{emailRe, "EMAIL"})
	}
	if cfg.MaskPhones {
		out = append(out, privacyPattern{phoneRe, "PHONE"})
	}
	if cfg.MaskIDs {
		out = append(out, privacyPattern{idRe, "ID"})
	}
	if cfg.MaskBankCards {
		out = append(out, privacyPattern{bankRe, "BANKCARD"})
	}
	if cfg.MaskLandlines {
		out = append(out, privacyPattern{landlineRe, "TEL"})
	}
	for _, raw := range cfg.CustomPatterns {
		if raw == "" {
			continue
		}
		re, err := compileCustomPattern(raw)
		if err != nil {
			continue // 用户写错的正则跳过，不让它拖垮整条链路
		}
		out = append(out, privacyPattern{re, "CUSTOM"})
	}
	return out
}

// customPatternCache 缓存已编译的自定义正则。
var (
	customMu    sync.Mutex
	customCache = map[string]*regexp.Regexp{}
)

// compileCustomPattern 编译并缓存自定义正则。
func compileCustomPattern(raw string) (*regexp.Regexp, error) {
	customMu.Lock()
	defer customMu.Unlock()
	if re, ok := customCache[raw]; ok {
		return re, nil
	}
	re, err := regexp.Compile(raw)
	if err != nil {
		return nil, err
	}
	if len(customCache) >= 128 {
		customCache = map[string]*regexp.Regexp{}
	}
	customCache[raw] = re
	return re, nil
}

const (
	// privacyMaxEntries 是单次会话的占位符上限。
	privacyMaxEntries = 16384
	// privacyMaxValueChars 是单条原值的字符上限。
	privacyMaxValueChars = 1048576
)

// maskByPattern 用一条规则脱敏。
func (p *PrivacySession) maskByPattern(input string, pat privacyPattern, typ string) (string, error) {
	matches := pat.re.FindAllStringIndex(input, -1)
	if len(matches) == 0 {
		return input, nil
	}
	var sb strings.Builder
	last := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		if start == end {
			continue
		}
		// 前后边界检查
		if !asciiBoundaryOK(input, start, end) {
			continue
		}
		// 与已有占位符重叠时跳过
		if overlapsToken(start, end, tokenRanges(input)) {
			continue
		}
		realValue := input[start:end]
		placeholder, err := p.getOrCreatePlaceholder(realValue, typ)
		if err != nil {
			return input, err
		}
		sb.WriteString(input[last:start])
		sb.WriteString(placeholder)
		last = end
	}
	if last == 0 {
		return input, nil
	}
	sb.WriteString(input[last:])
	return sb.String(), nil
}

// getOrCreatePlaceholder 为原值分配一个稳定的占位符。
//
// 同一会话内同一个原值永远得到同一个占位符，
// 这样多次出现的手机号在还原时不会错位。
func (p *PrivacySession) getOrCreatePlaceholder(realValue, typ string) (string, error) {
	composite := typ + "\x00" + realValue
	if existing, ok := p.s.realToPlaceholder[composite]; ok {
		return existing, nil
	}
	if len(p.s.placeholderToReal) >= privacyMaxEntries {
		return "", ErrPrivacy
	}
	if len(realValue) > privacyMaxValueChars {
		return "", ErrPrivacy
	}

	// HMAC(type + 原值) 得到稳定摘要
	mac := hmac.New(sha256.New, p.s.key)
	mac.Write([]byte(typ))
	mac.Write([]byte{0})
	mac.Write([]byte(realValue))
	digest := hex.EncodeToString(mac.Sum(nil))

	// 从短到长尝试，避免占位符过长
	for length := 24; length <= 64; length += 2 {
		if length > len(digest) {
			break
		}
		placeholder := "{{MASK_" + typ + "_" + digest[:length] + "}}"
		if _, exists := p.s.placeholderToReal[placeholder]; exists {
			continue
		}
		if _, exists := p.s.reserved[placeholder]; exists {
			continue
		}
		p.s.placeholderToReal[placeholder] = realValue
		p.s.realToPlaceholder[composite] = placeholder
		p.s.intercepted++
		return placeholder, nil
	}
	return "", ErrPrivacy
}

// asciiBoundaryOK 检查匹配串前后是否不是 ASCII 字母数字。
//
// 这是 \b 的替代：只看 ASCII，不看 Unicode。
// 所以「我的手机号是13812345678」里的手机号能正常匹配 ——
// 「是」是汉字，不算 ASCII 字母数字，边界成立。
func asciiBoundaryOK(s string, start, end int) bool {
	if start > 0 {
		c := s[start-1]
		if isASCIIAlnum(c) {
			return false
		}
	}
	if end < len(s) {
		c := s[end]
		if isASCIIAlnum(c) {
			return false
		}
	}
	return true
}

// isASCIIAlnum 判断是否是 ASCII 字母或数字。
func isASCIIAlnum(c byte) bool {
	return (c >= '0' && c <= '9') ||
		(c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z')
}

// tokenRanges 找出文本里已有占位符的位置区间。
func tokenRanges(input string) [][2]int {
	idx := tokenRe.FindAllStringIndex(input, -1)
	out := make([][2]int, 0, len(idx))
	for _, m := range idx {
		out = append(out, [2]int{m[0], m[1]})
	}
	return out
}

// overlapsToken 判断区间是否与已有占位符重叠。
func overlapsToken(start, end int, tokens [][2]int) bool {
	for _, r := range tokens {
		if r[0] >= end {
			break
		}
		if r[1] > start {
			return true
		}
	}
	return false
}
