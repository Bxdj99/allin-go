package provider

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// 限流的客户端可见反馈。
//
// 移植自上游 CooldownFeedback.java。
//
// 解决的问题：网关内部把账号冷却了，但如果只回一个裸 429，
// 客户端不知道要等多久、也不知道这个等待是上游说的还是网关自己定的。
//
// 所以这里把「收到限流」这件事做成结构化证据回给客户端：
//   - retry_after     建议等待秒数
//   - cooldown_until  冷却截止时间戳
//   - cooldown_source upstream_hint（上游明确说了） / gateway（网关保护性冷却）
//
// 关键区分（照抄上游）：**只有真的收到限流响应才算，不能从断掉的 socket 猜**。
// 把网络错误当限流会让客户端白等。

const (
	// cooldownDefaultMS 是默认冷却时长（60 秒）。
	cooldownDefaultMS = 60000
	// cooldownMaxMS 是冷却上限（6 小时）。
	cooldownMaxMS = 21600000
)

// 这些错误码不是限流，是别的问题。
var notRateLimitCodes = map[string]bool{
	"insufficient_quota":   true,
	"quota_exceeded":       true,
	"credits_exhausted":    true,
	"authentication_error": true,
	"permission_error":     true,
}

// 这些错误码明确表示限流。
var rateLimitCodes = map[string]bool{
	"user_model_rate_limited": true,
	"rate_limit":              true,
	"rate_limit_error":        true,
	"rate_limit_exceeded":     true,
	"requests_rate_limited":   true,
}

// traeCodeRe 从正文里提取 Trae 的数字业务码。
var traeCodeRe = regexp.MustCompile(`code ([0-9]{1,9})`)

// IsRateLimited 判断这个响应是否是限流。
//
// 只有 429 或明确的限流码才算。额度不足、鉴权失败这些**不是**限流 ——
// 它们等到时间也不会恢复。
func IsRateLimited(status int, body string) bool {
	var root map[string]any
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		// 非 JSON：只看状态码
		return status == 429
	}
	e, ok := root["error"].(map[string]any)
	if !ok {
		return status == 429
	}
	code, _ := e["code"].(string)
	if code == "" {
		code, _ = e["type"].(string)
	}
	if notRateLimitCodes[code] {
		return false
	}
	return status == 429 || rateLimitCodes[code]
}

// CooldownWait 计算冷却时长。
//
// 取「上游 Retry-After」与「网关剩余冷却」中较大的一个，
// 再夹到 6 小时上限。
func CooldownWait(header string, remainingMS int64, now time.Time) int64 {
	safe, ok := SafeRetryAfter(header, now)
	var upstream int64
	if ok {
		// 上游给了明确秒数
		var secs int64
		for i := 0; i < len(safe); i++ {
			secs = secs*10 + int64(safe[i]-'0')
		}
		upstream = secs * 1000
	} else if remainingMS > 0 {
		upstream = remainingMS
	} else {
		upstream = cooldownDefaultMS
	}

	wait := remainingMS
	if wait < 0 {
		wait = 0
	}
	if upstream > wait {
		wait = upstream
	}
	if wait > cooldownMaxMS {
		wait = cooldownMaxMS
	}
	return wait
}

// CooldownBody 构造客户端可见的限流响应体。
//
// provider 只保留安全字符，避免把任意字符串塞进响应。
func CooldownBody(providerID, originalBody, retryHeader string, remainingMS int64, now time.Time) map[string]any {
	name := providerID
	if !isSafeProviderName(name) {
		name = "upstream"
	}

	wait := CooldownWait(retryHeader, remainingMS, now)
	seconds := (wait + 999) / 1000 // 向上取整

	// 保留上游的业务码（数字码或 user_model_rate_limited），方便排查
	code := "rate_limit_error"
	var root map[string]any
	if err := json.Unmarshal([]byte(originalBody), &root); err == nil {
		if e, ok := root["error"].(map[string]any); ok {
			if c, ok := e["code"].(string); ok && c != "" {
				if c == "user_model_rate_limited" || isNumericCode(c) {
					code = c
				}
			}
		}
	} else if name == "trae-cn" && originalBody != "" {
		// Trae 的码在正文文本里
		if m := traeCodeRe.FindStringSubmatch(originalBody); m != nil {
			code = m[1]
		}
	}

	said := false
	if _, ok := SafeRetryAfter(retryHeader, now); ok {
		said = true
	}

	var msg string
	if seconds > 0 {
		msg = name + " 已触发限流，请在 " + itoa64(seconds) + " 秒后重试"
	} else {
		msg = name + " 已触发限流，可稍后重试"
	}
	if said {
		msg += "（参考上游等待提示，恢复时间以供应商为准）"
	} else {
		msg += "（网关保护性冷却时间，非上游恢复保证）"
	}

	until := now.UnixMilli() + wait
	source := "gateway"
	if said {
		source = "upstream_hint"
	}

	return map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":            "rate_limit_error",
			"code":            code,
			"message":         msg,
			"provider":        name,
			"retry_after":     seconds,
			"retry_after_ms":  wait,
			"cooldown_until":  until,
			"cooldown_source": source,
		},
	}
}

// isSafeProviderName 判断供应商名是否只含安全字符。
func isSafeProviderName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// isNumericCode 判断是否是纯数字码。
func isNumericCode(s string) bool {
	if s == "" || len(s) > 9 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

var _ = strings.TrimSpace
