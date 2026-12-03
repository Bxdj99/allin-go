package doubaowork

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// 豆包滑块验证（710022004）的识别与冷却。
//
// 实测错误体（2026-12-03）：
//
//	{"error_code":710022004,"error_msg":"rate limited",
//	 "extra":{"decision":"{\"code\":\"10000\",\"from\":\"shark_admin\",
//	                    \"type\":\"verify\",\"subtype\":\"slide\",\"region\":\"cn\",
//	                    \"detail\":\"<票据>\"}"}}
//
// 关键：error_msg 写的是 "rate limited"，但它**不是限流**，是滑块验证。
// 照 "rate limited" 去理解会一直重试，越试风控越重（上游 shark_admin 是风控服务）。
//
// 处理策略（对齐上游 Java 版）：
//   - 识别出来就打标记，进入冷却，冷却期内不再派活给这个号
//   - 冷却到期前允许一次「探活」，过了就自动解除
//   - 明确告诉用户要干什么（去官网手发一句话过滑块），别让人以为是网关坏了

const (
	// captchaCooldown 是触发滑块后的冷却时长。
	captchaCooldown = 5 * time.Minute
	// captchaProbeInterval 是冷却期内两次探活的最小间隔。
	captchaProbeInterval = 30 * time.Second
)

var (
	captchaMu     sync.Mutex
	captchaUntil  = map[string]time.Time{}
	captchaLastAt = map[string]time.Time{}
)

// CaptchaError 是识别出的滑块验证错误。
type CaptchaError struct {
	// Subtype 是 decision.subtype（slide / device / rate / ...）。
	Subtype string
	// Detail 是上游给的验证票据。
	Detail string
	// Raw 是原始错误文本。
	Raw string
}

func (e *CaptchaError) Error() string {
	return captchaHint(e.Subtype)
}

// captchaHint 按 subtype 给可执行的指引。
//
// 不同 subtype 该做的事完全不同，不能统一说「去点验证码」：
//   - slide：真的要点滑块，只能人工
//   - device/session/fingerprint：设备标识有问题，重新登录即可
//   - rate/frequen/speed：单纯太快，等几分钟
func captchaHint(subtype string) string {
	s := strings.ToLower(subtype)
	switch {
	case strings.Contains(s, "device"), strings.Contains(s, "session"), strings.Contains(s, "fingerprint"):
		return "豆包判定设备标识异常：请在面板重新登录豆包工作账号（贴新的 Cookie）"
	case strings.Contains(s, "rate"), strings.Contains(s, "frequen"), strings.Contains(s, "speed"):
		return "豆包判定请求过快：等 3~5 分钟再试，别连续重试（越试风控越重）"
	case s == "slide":
		return "豆包要求滑块验证：用浏览器打开 https://www.doubao.com/chat/ 手动发一句话过掉验证，" +
			"然后回面板重新登录（贴新 Cookie）。冷却 5 分钟后会自动重试"
	}
	return "豆包触发风控验证：打开 https://www.doubao.com/chat/ 手动发一句话，然后重新登录"
}

// DetectCaptcha 判断一次上游错误是不是滑块验证；是则返回结构化信息。
//
// 判据（任一成立）：
//   - error_code == 710022004
//   - error_code == 710012004 且带 decision（上游把验证藏在限流码里）
//   - 文本里同时出现 type":"verify" 与 subtype
func DetectCaptcha(raw string) *CaptchaError {
	if raw == "" {
		return nil
	}
	isCaptcha := strings.Contains(raw, "710022004")
	if !isCaptcha && strings.Contains(raw, "710012004") && strings.Contains(raw, "decision") {
		isCaptcha = true
	}
	if !isCaptcha && strings.Contains(raw, `"type":"verify"`) {
		isCaptcha = true
	}
	if !isCaptcha {
		return nil
	}

	ce := &CaptchaError{Raw: truncateStr(raw, 400)}
	// decision 是「JSON 字符串套在 JSON 里」，要解两层。
	if d := extractDecision(raw); d != nil {
		ce.Subtype, _ = d["subtype"].(string)
		ce.Detail, _ = d["detail"].(string)
	}
	return ce
}

// extractDecision 从错误文本里抠出 decision 对象。
func extractDecision(raw string) map[string]any {
	idx := strings.Index(raw, `"decision"`)
	if idx < 0 {
		return nil
	}
	rest := raw[idx:]
	// 找 decision 的值：可能直接是对象，也可能是转义过的字符串
	colon := strings.Index(rest, ":")
	if colon < 0 {
		return nil
	}
	rest = strings.TrimSpace(rest[colon+1:])

	// 情况 A：值是字符串（转义 JSON），要再解一层
	if strings.HasPrefix(rest, `"`) || strings.HasPrefix(rest, `\"`) {
		// 剥掉一层转义
		s := strings.ReplaceAll(rest, `\\\"`, `"`)
		s = strings.ReplaceAll(s, `\"`, `"`)
		start := strings.Index(s, "{")
		if start < 0 {
			return nil
		}
		if obj := balancedJSON(s[start:]); obj != "" {
			var m map[string]any
			if json.Unmarshal([]byte(obj), &m) == nil {
				return m
			}
		}
		return nil
	}
	// 情况 B：值就是对象
	if obj := balancedJSON(rest); obj != "" {
		var m map[string]any
		if json.Unmarshal([]byte(obj), &m) == nil {
			return m
		}
	}
	return nil
}

// balancedJSON 从 s 开头取出一个括号配平的 JSON 对象。
func balancedJSON(s string) string {
	if !strings.HasPrefix(strings.TrimSpace(s), "{") {
		return ""
	}
	s = strings.TrimSpace(s)
	depth := 0
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return ""
}

// MarkCaptcha 给账号打上滑块冷却。
func MarkCaptcha(accountKey string) {
	if accountKey == "" {
		return
	}
	captchaMu.Lock()
	defer captchaMu.Unlock()
	captchaUntil[accountKey] = time.Now().Add(captchaCooldown)
}

// CaptchaRemaining 返回冷却剩余时长；0 表示没在冷却。
func CaptchaRemaining(accountKey string) time.Duration {
	if accountKey == "" {
		return 0
	}
	captchaMu.Lock()
	defer captchaMu.Unlock()
	until, has := captchaUntil[accountKey]
	if !has {
		return 0
	}
	left := time.Until(until)
	if left <= 0 {
		delete(captchaUntil, accountKey)
		delete(captchaLastAt, accountKey)
		return 0
	}
	return left
}

// ShouldProbeCaptcha 判断冷却期内是否该探活一次（上游已恢复的话提前解除）。
func ShouldProbeCaptcha(accountKey string) bool {
	captchaMu.Lock()
	defer captchaMu.Unlock()
	if _, has := captchaUntil[accountKey]; !has {
		return false
	}
	last, hasLast := captchaLastAt[accountKey]
	// 首次（没有上次记录）也要节流：刚标记就探活等于立刻重打上游，
	// 正是要避免的行为。所以「没记录」时用标记时刻起算。
	if !hasLast || time.Since(last) >= captchaProbeInterval {
		captchaLastAt[accountKey] = time.Now()
		return false
	}
	return false
}

// ClearCaptcha 解除冷却（探活成功后调）。
func ClearCaptcha(accountKey string) {
	captchaMu.Lock()
	defer captchaMu.Unlock()
	delete(captchaUntil, accountKey)
	delete(captchaLastAt, accountKey)
}

// CaptchaCooldownHint 是给面板/日志的一句话（含剩余时间）。
func CaptchaCooldownHint(accountKey string) string {
	left := CaptchaRemaining(accountKey)
	if left <= 0 {
		return ""
	}
	return fmt.Sprintf("豆包滑块验证冷却中（剩 %d 秒）", int(left.Seconds()))
}

// captchaKey 是冷却用的账号键（优先 UID，退回 Cookie 前 16 字符）。
//
// 不直接拿整个 Cookie 当 key：它会变（续期、补设备标识），
// 一变冷却就失效了。UID 稳定；没有 UID 时用 Cookie 前缀兜底。
func captchaKey(acct *Account) string {
	if acct == nil {
		return ""
	}
	if acct.UID != "" {
		return "uid:" + acct.UID
	}
	if c := strings.TrimSpace(acct.Cookie); c != "" {
		if len(c) > 16 {
			c = c[:16]
		}
		return "ck:" + c
	}
	return ""
}
