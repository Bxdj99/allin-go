package provider

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// 重试与耐心策略。
//
// 移植自上游 ProviderRetryPolicy.java + PatiencePolicy.java。
//
// 两块内容：
//
//  1. **Retry-After 头解析**：上游给的可能是秒数，也可能是 HTTP 日期。
//     必须夹到上限（6 小时）—— 不夹的话上游一个 86400 就能把网关挂一天。
//
//  2. **显式拒绝才重试**：只在「上游明确表示限流/过载」时重试，
//     传输层错误和普通 5xx 一律不重放 —— 因为重放可能重复扣费，
//     也可能把上游打得更惨。

const (
	// retryAfterMaxSeconds 是 Retry-After 的秒数上限（6 小时）。
	retryAfterMaxSeconds = 6 * 60 * 60
	// retryAfterMaxLen 是 Retry-After 头的长度上限。
	retryAfterMaxLen = 128
)

// SafeRetryAfter 解析并夹取上游的 Retry-After 头。
//
// 返回夹到 [0, 6h] 的秒数；无法解析返回 ("", false)。
func SafeRetryAfter(header string, now time.Time) (string, bool) {
	if header == "" || len(header) > retryAfterMaxLen {
		return "", false
	}
	s := strings.TrimSpace(header)
	if s == "" {
		return "", false
	}

	// 纯数字：直接当秒数
	if isAllDigits(s) {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return strconv.FormatInt(retryAfterMaxSeconds, 10), true
		}
		if n > retryAfterMaxSeconds {
			n = retryAfterMaxSeconds
		}
		return strconv.FormatInt(n, 10), true
	}

	// HTTP 日期：三种常见格式
	for _, layout := range []string{
		"Mon, 02 Jan 2006 15:04:05 GMT",
		"Monday, 02-Jan-06 15:04:05 GMT",
		"Mon Jan 2 15:04:05 2006",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			delta := t.Sub(now)
			if delta < 0 {
				delta = 0
			}
			secs := int64(delta / time.Second)
			if delta%time.Second != 0 {
				secs++ // 向上取整
			}
			if secs > retryAfterMaxSeconds {
				secs = retryAfterMaxSeconds
			}
			return strconv.FormatInt(secs, 10), true
		}
	}
	return "", false
}

// isAllDigits 判断是否全是数字。
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// PatiencePolicy 是重试耐心策略。
//
// 语义（照抄上游）：**只对显式拒绝重试**。
type PatiencePolicy struct {
	// PatienceMillis 是允许等待的毫秒数（0~60000）。
	PatienceMillis int `json:"patienceMillis"`
	// Heartbeat 是否在等待期间发心跳。
	Heartbeat bool `json:"heartbeat"`
}

// ParsePatiencePolicy 从配置解析耐心策略。
//
// 未知字段一律报错 —— 配置写错了要立刻发现，不能静默忽略。
func ParsePatiencePolicy(raw []byte) (*PatiencePolicy, error) {
	p := &PatiencePolicy{}
	if len(raw) == 0 {
		return p, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	for k := range m {
		if k != "patienceMillis" && k != "heartbeat" {
			return nil, newUnknownPatienceField(k)
		}
	}
	if v, has := m["patienceMillis"]; has {
		n, ok := v.(float64)
		if !ok || n < 0 || n > 60000 || n != float64(int64(n)) {
			return nil, ErrInvalidPatience
		}
		p.PatienceMillis = int(n)
	}
	if v, has := m["heartbeat"]; has {
		b, ok := v.(bool)
		if !ok {
			return nil, ErrInvalidPatience
		}
		p.Heartbeat = b
	}
	return p, nil
}

// patienceError 是耐心策略的配置错误。
type patienceError struct{ msg string }

func (e *patienceError) Error() string { return e.msg }

// ErrInvalidPatience 表示耐心策略配置不合法。
var ErrInvalidPatience = &patienceError{"invalid patience policy"}

// newUnknownPatienceField 构造「未知字段」错误。
func newUnknownPatienceField(k string) error {
	return &patienceError{"unknown resilience field: " + k}
}

// IsExplicitRejection 判断这个响应是否是「可安全重试的显式拒绝」。
//
// 条件（全部必须满足，照抄上游）：
//  1. 状态码是 429 或 503；
//  2. 正文是 JSON 且含 error 对象；
//  3. error.code / error.type 与拒绝家族一致；
//  4. code 与 type 至少要有一个非空 —— 两个都空说明上游没给依据，
//     不能当成「可以重放」。
//
// 关键：矛盾的字段（比如 429 但 type 是 overloaded_error）一律不重试。
func IsExplicitRejection(status int, body string) bool {
	if status != 429 && status != 503 {
		return false
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		return false
	}
	e, ok := doc["error"].(map[string]any)
	if !ok {
		return false
	}
	code, _ := e["code"].(string)
	typ, _ := e["type"].(string)

	if status == 429 {
		codeOK := code == "" || isRateLimitCode(code)
		typeOK := typ == "" || typ == "rate_limit_error"
		return codeOK && typeOK && (code != "" || typ != "")
	}
	// 503
	codeOK := code == "" || code == "overloaded_error"
	typeOK := typ == "" || typ == "overloaded_error"
	return codeOK && typeOK && (code != "" || typ != "")
}

// isRateLimitCode 判断是否是限流错误码。
func isRateLimitCode(code string) bool {
	switch code {
	case "rate_limit", "rate_limit_error", "rate_limit_exceeded", "requests_rate_limited":
		return true
	}
	return false
}

// RetryDelay 计算重试延迟。
//
// 阶梯（照抄上游）：第 0 轮 2s，第 1 轮 4s，之后 8s；
// 再加上上游给的 Retry-After 剩余时间（取较大者）与 0~250ms 抖动。
//
// 抖动的作用：多账号同时重试时错开，避免形成新的尖峰。
func RetryDelay(completedRounds int, retryRemaining, jitterMillis int64) time.Duration {
	var base int64
	switch {
	case completedRounds <= 0:
		base = 2000
	case completedRounds == 1:
		base = 4000
	default:
		base = 8000
	}
	if jitterMillis < 0 {
		jitterMillis = 0
	}
	if jitterMillis > 250 {
		jitterMillis = 250
	}
	delay := base + jitterMillis
	if retryRemaining > delay {
		delay = retryRemaining
	}
	if delay < 0 {
		delay = 0
	}
	return time.Duration(delay) * time.Millisecond
}

// PatienceWindow 是等待窗口。
//
// 从「第一次判定已耗尽」开始计时，受请求原始绝对截止时间约束。
type PatienceWindow struct {
	duration time.Duration
	start    time.Time
	started  bool
}

// NewPatienceWindow 创建一个等待窗口。
func NewPatienceWindow(durationMillis int) *PatienceWindow {
	if durationMillis < 0 {
		durationMillis = 0
	}
	return &PatienceWindow{duration: time.Duration(durationMillis) * time.Millisecond}
}

// Remaining 返回还能等多久。
//
// now 是当前时刻，requestDeadline 是请求的绝对截止时间。
func (w *PatienceWindow) Remaining(now, requestDeadline time.Time) time.Duration {
	if w == nil {
		return 0
	}
	if !w.started {
		w.started = true
		w.start = now
	}
	elapsed := now.Sub(w.start)
	if elapsed < 0 {
		elapsed = 0
	}
	left := w.duration - elapsed
	if byDeadline := requestDeadline.Sub(now); byDeadline < left {
		left = byDeadline
	}
	if left < 0 {
		return 0
	}
	return left
}
