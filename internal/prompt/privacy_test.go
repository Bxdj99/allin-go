package prompt

import (
	"strings"
	"testing"
)

func privCfg() *PrivacyConfig {
	c := DefaultPrivacyConfig()
	c.MaskPhones = true
	c.MaskEmails = true
	c.MaskAPIKeys = true
	return c
}

// 手机号要能脱敏并还原。
func TestPrivacyMaskPhone(t *testing.T) {
	s := NewPrivacySession()
	in := "我的手机号是13812345678"
	out, err := s.MaskPrivacy(in, privCfg())
	if err != nil {
		t.Fatalf("脱敏失败: %v", err)
	}
	if strings.Contains(out, "13812345678") {
		t.Errorf("手机号应被替换，实际 %q", out)
	}
	if !strings.Contains(out, "{{MASK_PHONE_") {
		t.Errorf("应生成 PHONE 占位符，实际 %q", out)
	}
	// 还原
	back := s.Restore(out)
	if back != in {
		t.Errorf("还原后应等于原文\n原文: %q\n还原: %q", in, back)
	}
}

// 关键回归：中文紧邻敏感信息时也要能匹配。
//
// 这是上游点名的坑 —— 用 \b 会因汉字被当 word 字符而整条规则失效。
func TestPrivacyChineseAdjacent(t *testing.T) {
	s := NewPrivacySession()
	cases := []string{
		"我的手机号是13812345678",   // 汉字紧邻
		"电话13812345678请打",     // 两侧都是汉字
		"邮箱test@example.com收", // 汉字紧邻邮箱
	}
	for _, in := range cases {
		out, err := s.MaskPrivacy(in, privCfg())
		if err != nil {
			t.Fatalf("%q 脱敏失败: %v", in, err)
		}
		if out == in {
			t.Errorf("中文紧邻时也应脱敏，输入 %q 未变", in)
		}
	}
}

// 邮箱脱敏。
func TestPrivacyMaskEmail(t *testing.T) {
	s := NewPrivacySession()
	in := "联系 test@example.com 谢谢"
	out, err := s.MaskPrivacy(in, privCfg())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "test@example.com") {
		t.Errorf("邮箱应被替换，实际 %q", out)
	}
	if !strings.Contains(out, "{{MASK_EMAIL_") {
		t.Errorf("应生成 EMAIL 占位符，实际 %q", out)
	}
	if back := s.Restore(out); back != in {
		t.Errorf("还原不对: %q", back)
	}
}

// API Key 脱敏。
func TestPrivacyMaskAPIKey(t *testing.T) {
	s := NewPrivacySession()
	in := "key is sk-abcdefghijklmnopqrstuvwx"
	out, err := s.MaskPrivacy(in, privCfg())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "sk-abcdefghijklmnopqrstuvwx") {
		t.Errorf("API Key 应被替换，实际 %q", out)
	}
}

// 同一个原值多次出现，占位符必须一致。
func TestPrivacySameValueSamePlaceholder(t *testing.T) {
	s := NewPrivacySession()
	in := "13812345678 和 13812345678 是同一个号"
	out, err := s.MaskPrivacy(in, privCfg())
	if err != nil {
		t.Fatal(err)
	}
	// 提取所有占位符，应只有一个唯一值
	tokens := tokenRe.FindAllString(out, -1)
	if len(tokens) != 2 {
		t.Fatalf("应有 2 个占位符，实际 %d: %v", len(tokens), tokens)
	}
	if tokens[0] != tokens[1] {
		t.Errorf("同一原值应得同一占位符，实际 %q vs %q", tokens[0], tokens[1])
	}
	if back := s.Restore(out); back != in {
		t.Errorf("还原不对: %q", back)
	}
}

// 用户文本里本来就有的占位符形态，不该被脱敏规则改掉。
func TestPrivacySkipsUserLiteralTokens(t *testing.T) {
	s := NewPrivacySession()
	// 这个占位符是用户自己写的，会话里没有对应映射
	lit := "{{MASK_PHONE_deadbeef}}"
	in := "之前是" + lit + "现在"
	out, err := s.MaskPrivacy(in, privCfg())
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if !strings.Contains(out, lit) {
		t.Errorf("用户自带的占位符应原样保留，实际 %q", out)
	}
}

// 如果一个「看起来像占位符」的串恰好与已有映射同名，必须报错。
//
// 理由：无法判断它是真占位符还是用户原样输入的文本，
// 强行还原会把用户文本改坏，所以 fail-closed。
func TestPrivacyRejectsCollidingToken(t *testing.T) {
	s := NewPrivacySession()
	// 先造一个真实映射
	if _, err := s.MaskPrivacy("13812345678", privCfg()); err != nil {
		t.Fatal(err)
	}
	var tok string
	for k := range s.s.placeholderToReal {
		tok = k
	}
	// 再次处理含同一占位符的文本 → 必须报错
	if _, err := s.MaskPrivacy("之前是"+tok+"现在", privCfg()); err == nil {
		t.Error("占位符与已有映射同名时应报错，而不是猜测")
	}
}

// 开关关闭时不脱敏。
func TestPrivacyDisabled(t *testing.T) {
	s := NewPrivacySession()
	cfg := privCfg()
	cfg.Enabled = false
	in := "手机号 13812345678"
	out, err := s.MaskPrivacy(in, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Errorf("关闭时不该脱敏，实际 %q", out)
	}
}

// 单项开关生效。
func TestPrivacyPerTypeSwitch(t *testing.T) {
	s := NewPrivacySession()
	cfg := privCfg()
	cfg.MaskPhones = false
	in := "手机号 13812345678"
	out, err := s.MaskPrivacy(in, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Errorf("关闭手机号脱敏后不该替换，实际 %q", out)
	}
}

// CheckPrivacyMatch 只检测。
func TestCheckPrivacyMatch(t *testing.T) {
	cfg := privCfg()
	if !CheckPrivacyMatch("13812345678", cfg) {
		t.Error("应检测到手机号")
	}
	if !CheckPrivacyMatch("我的手机号是13812345678", cfg) {
		t.Error("中文紧邻也应检测到")
	}
	if CheckPrivacyMatch("普通文本没有敏感信息", cfg) {
		t.Error("不该误报")
	}
	// 关闭时
	off := privCfg()
	off.Enabled = false
	if CheckPrivacyMatch("13812345678", off) {
		t.Error("关闭时不该检测")
	}
}

// 拦截计数。
func TestPrivacyInterceptedCount(t *testing.T) {
	s := NewPrivacySession()
	if s.InterceptedCount() != 0 {
		t.Error("初始应为 0")
	}
	_, err := s.MaskPrivacy("13812345678 和 test@example.com", privCfg())
	if err != nil {
		t.Fatal(err)
	}
	if s.InterceptedCount() < 2 {
		t.Errorf("应至少拦截 2 条，实际 %d", s.InterceptedCount())
	}
}

// 自定义正则。
func TestPrivacyCustomPattern(t *testing.T) {
	s := NewPrivacySession()
	cfg := privCfg()
	cfg.CustomPatterns = []string{`ORDER-\d{6}`}
	in := "订单号 ORDER-123456 已发货"
	out, err := s.MaskPrivacy(in, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "ORDER-123456") {
		t.Errorf("自定义规则应生效，实际 %q", out)
	}
	if !strings.Contains(out, "{{MASK_CUSTOM_") {
		t.Errorf("应生成 CUSTOM 占位符，实际 %q", out)
	}
}

// 身份证默认关闭。
func TestPrivacyIDDefaultOff(t *testing.T) {
	s := NewPrivacySession()
	in := "身份证 110101199001011234"
	out, err := s.MaskPrivacy(in, privCfg())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "110101199001011234") {
		t.Errorf("身份证默认不该脱敏，实际 %q", out)
	}
	// 打开后应脱敏
	cfg := privCfg()
	cfg.MaskIDs = true
	out2, err := s.MaskPrivacy(in, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out2, "110101199001011234") {
		t.Errorf("打开后应脱敏，实际 %q", out2)
	}
}

// 还原不该把普通文本改坏。
func TestPrivacyRestoreNoop(t *testing.T) {
	s := NewPrivacySession()
	in := "普通文本没有任何占位符"
	if got := s.Restore(in); got != in {
		t.Errorf("不该改动，实际 %q", got)
	}
}
