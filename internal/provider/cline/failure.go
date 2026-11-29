package cline

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Cline 聊天失败的分类。
//
// 移植自上游 ClineFailurePolicy.java，逐条对齐 opencode-cline-auth 的 failure()。
//
// 三件事必须同上游一致，否则用户看到的是错的诊断：
//
//  1. **顺序**：路由拒绝 → 订阅门槛 → 余额 → 登录失效 → 限流。
//     登录失效排在限流之前，所以带 SPEND_LIMIT_EXCEEDED 的 401
//     仍然是 401，不是 429。
//
//  2. **403 不等于登录失效**：只把「整句就是登录失效措辞」的 403
//     归一成 401。普通权限/配额/参数 403 一律保持自己的类别 ——
//     把 403 误判成登录失效会让用户白白重新登录。
//
//  3. **短语要整句、代码要原词**：`rate limit` / `too many requests` /
//     `quota exceeded` / `spend limit` 只在整词边界内算限流；
//     `credit` 出现在 "credit card declined" 里不算余额不足。
//
// 与上游唯一的差别是输出：上游会把网关原文（含余额数字、充值链接）
// 回给调用方，这里只给**安全的自有文案**，从不回显上游文本 ——
// 上游文本可能含账号信息。

// 订阅相关的固定措辞（上游 index.mjs 原文）。
const (
	notSubscribed          = "the user is not subscribed to required model plan"
	notSubscribedFormatted = "no access to clinepass subscription models yet. subscribe to clinepass"
)

// signedOutRe 匹配「整句就是登录失效」。
var signedOutRe = regexp.MustCompile(
	`(?i)^(?:unauthorized|invalid[ _]token|sign[ -]?in|not signed in|` +
		`token (?:expired|invalid|revoked)|(?:access |refresh )?token expired)$`)

// limitRe 匹配限流或支出上限（按整词）。
var limitRe = regexp.MustCompile(
	`(?i)\b(?:rate limit|too many requests|quota exceeded|spend limit)\b`)

// routingRejectionRe 匹配「Cline 拒收客户端自带 providerOptions 路由」。
//
// 2026-11-06 起 Cline 不再支持客户端指定模型路由。
var routingRejectionRe = regexp.MustCompile(
	`(?is)^(?:error\s+403:\s*)?client-supplied ["“]provideroptions["”] model routing is not supported\.?$`)

// Failure 是一次分类结果。
type Failure struct {
	// Status 是归一后的 HTTP 状态码。
	Status int          `json:"status"`
	Error  FailureError `json:"error"`
}

// FailureError 是错误详情。
type FailureError struct {
	Type    string `json:"type"`
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ClassifyFailure 把 Cline 的错误响应归类。
//
// 返回的 Message 永远是自有文案，不含上游原文。
func ClassifyFailure(httpStatus int, body string) *Failure {
	status := httpStatus
	if status < 400 || status > 599 {
		status = 502
	}

	// 提取 code 与 message（只用于判断，不回显）
	var code, message string
	if body != "" {
		var outer map[string]any
		if json.Unmarshal([]byte(body), &outer) == nil {
			var inner map[string]any
			if e, ok := outer["error"].(map[string]any); ok {
				inner = e
				code, _ = e["code"].(string)
			}
			if code == "" {
				code, _ = outer["code"].(string)
			}
			if code == "" && inner != nil {
				code, _ = inner["error"].(string)
			}
			if inner != nil {
				message, _ = inner["message"].(string)
			}
			if message == "" {
				message, _ = outer["message"].(string)
			}
		}
	}
	code = strings.ToLower(code)
	low := strings.ToLower(message)
	whole := strings.TrimSpace(low)

	var safe string
	switch {
	case status == 403 && routingRejectionRe.MatchString(whole):
		safe = "Cline 已禁用客户端自带 providerOptions 路由；请移除 providerOptions 后重试"

	case code == "entitlement_error" ||
		strings.Contains(whole, notSubscribed) ||
		strings.Contains(whole, notSubscribedFormatted):
		// 账号本身没问题，缺的是那份订阅：
		// 绝不能报成余额不足或登录失效。
		status = 403
		safe = "该模型需要 ClinePass 订阅"

	case status == 402 || code == "insufficient_credits" ||
		strings.Contains(low, "insufficient_credits") ||
		(strings.Contains(low, "insufficient balance") && strings.Contains(low, "cline credits balance")):
		status = 429
		safe = "Cline 账号余额不足，请到 app.cline.bot/credits 充值"

	case status == 401 || (status == 403 && signedOutRe.MatchString(whole)):
		// 只把「整句就是登录失效措辞」的 403 归一成 401，
		// 普通 403（权限/配额/参数）保持自己的类别。
		status = 401
		safe = "Cline 登录已失效，请重新登录"

	case status == 429 || code == "spend_limit_exceeded" || limitRe.MatchString(low):
		status = 429
		safe = "Cline 用量或支出限额已达到"

	default:
		safe = "Cline 请求失败 (HTTP " + itoa(status) + ")"
	}

	return &Failure{
		Status: status,
		Error: FailureError{
			Type:    "cline_error",
			Code:    status,
			Message: safe,
		},
	}
}

// itoa 把整数转字符串。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
