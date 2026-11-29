package provider

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
)

// 签到阶段的证据链。
//
// 移植自上游 CheckinEvidence.java。
//
// 要解决的问题：签到的失败有两种，处置完全不同 ——
//
//	查询失败   → 什么都没发出去，可以放心重试（safeToRetry=true）
//	领取后未确认 → 请求可能已经被上游处理，绝不能盲目重放（outcome=unknown）
//
// 如果把这两种混成一句「签到失败」，用户第二天可能重复领取，
// 或者反过来白白放过一次本可以成功的领取。
//
// 上游的做法是给每次签到挂一个阶段状态机：
//
//	credential → status → claim → confirmation
//
// 中途任何一步失败，都能从当前阶段反推「能不能重试」。
//
// 另一条硬规则（上游注释）：**读失败不等于丢领取**。
// 确认阶段读不到，结果就是 unknown，不是 failed。

// CheckinPhase 是签到所处的阶段。
type CheckinPhase string

const (
	// PhaseCredential 正在校验凭据。
	PhaseCredential CheckinPhase = "credential"
	// PhaseStatus 正在查签到状态。
	PhaseStatus CheckinPhase = "status"
	// PhaseClaim 正在领取。
	PhaseClaim CheckinPhase = "claim"
	// PhaseConfirmation 正在确认领取结果。
	PhaseConfirmation CheckinPhase = "confirmation"
	// PhaseUnknown 阶段未知。
	PhaseUnknown CheckinPhase = "unknown"
)

// CheckinEvidence 记录一次签到的阶段与上游回执。
//
// 零值可用：get 时会自动初始化。
type CheckinEvidence struct {
	Phase CheckinPhase
	// ClaimPossible 为 true 表示已经发出过领取请求。
	// 这是判断「能不能重试」的核心标记。
	ClaimPossible bool
	// HTTP 是最近一次上游回执的状态码。
	HTTP int
	// Code 是业务码（只保留纯数字，避免把 HTML 塞进日志）。
	Code string
}

// BeginCheckinEvidence 开始一轮签到，返回可写的证据对象。
func BeginCheckinEvidence() *CheckinEvidence {
	return &CheckinEvidence{Phase: PhaseUnknown, ClaimPossible: true}
}

// PrepareCredential 标记「开始校验凭据」。
//
// 此时还没发领取请求，所以 ClaimPossible 置 false —— 这一步失败可以安全重试。
func (e *CheckinEvidence) PrepareCredential() {
	if e == nil {
		return
	}
	e.Phase = PhaseCredential
	e.ClaimPossible = false
}

// QueryStatus 标记「正在查状态」。
func (e *CheckinEvidence) QueryStatus() {
	if e == nil {
		return
	}
	e.Phase = PhaseStatus
}

// Claim 标记「正在领取」。
//
// 一旦走到这里，ClaimPossible 置 true —— 之后任何失败都不能当「没发过」。
func (e *CheckinEvidence) Claim() {
	if e == nil {
		return
	}
	e.Phase = PhaseClaim
	e.ClaimPossible = true
}

// Confirm 标记「正在确认结果」。
func (e *CheckinEvidence) Confirm() {
	if e == nil {
		return
	}
	e.Phase = PhaseConfirmation
}

// Reply 记录一次上游回执。
//
// code 只保留 1~10 位纯数字，其它一律清空 ——
// 上游有时回整段 HTML，塞进结构化字段会污染面板。
func (e *CheckinEvidence) Reply(httpStatus int, code string) {
	if e == nil {
		return
	}
	e.HTTP = httpStatus
	c := strings.TrimSpace(code)
	if isDigits(c) && len(c) <= 10 {
		e.Code = c
	} else {
		e.Code = ""
	}
}

// CheckinFailure 由证据链推导失败结果。
//
// 返回的 Outcome 只有三种：
//   - auth_required：凭据问题，需要重新登录
//   - failed：查询阶段失败，什么都没发出去，可以重试
//   - unknown：领取已发出但结果没确认，今天不能重放
func (e *CheckinEvidence) CheckinFailure(err error) *CheckinResult {
	if e == nil {
		e = &CheckinEvidence{Phase: PhaseUnknown, ClaimPossible: true}
	}

	kind := "request_failed"
	typeName := "unclassified"
	auth := false
	loomyUnconfirmedAuth := false

	if err != nil {
		typeName = fmt.Sprintf("%T", err)
		// 逐层剥 cause，最多 8 层
		cur := err
		for depth := 0; cur != nil && depth < 8; depth++ {
			var dnsErr *net.DNSError
			var netErr net.Error
			switch {
			case errors.As(cur, &dnsErr):
				kind = "dns"
			case isTLSError(cur):
				kind = "tls"
			case errors.Is(cur, io.ErrUnexpectedEOF) || errors.Is(cur, io.EOF):
				kind = "incomplete_response"
			case errors.As(cur, &netErr) && netErr.Timeout():
				kind = "timeout"
			case isConnectError(cur):
				kind = "connect"
			}
			// 已知的「凭据失效」错误要单独识别
			if errors.Is(cur, ErrAllowanceAuth) {
				auth = true
			}
			next := errors.Unwrap(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}

	// HTTP 401/403 也判为凭据失效 —— 但 Loomy 那种「未确认的鉴权失败」除外，
	// 因为它的 401 可能只是 session 边界问题，重登一次就好。
	if !loomyUnconfirmedAuth && (e.HTTP == 401 || e.HTTP == 403) {
		auth = true
	}

	var why string
	switch {
	case auth:
		why = "登录状态已失效或没有该接口权限，请重新登录后查询"
	case kind == "tls":
		why = "TLS 证书或握手校验失败"
	case kind == "dns":
		why = "域名解析失败"
	case kind == "timeout":
		why = "请求超时"
	case kind == "connect":
		why = "连接未建立"
	case kind == "incomplete_response":
		why = "上游响应未完整接收"
	case e.HTTP > 0:
		why = fmt.Sprintf("上游 HTTP %d", e.HTTP)
		if e.Code != "" {
			why += "，业务码 " + e.Code
		}
	default:
		why = "请求或响应解析失败（" + typeName + "）"
	}

	queryOnly := !e.ClaimPossible

	res := &CheckinResult{
		SafeToRetry: queryOnly && !auth,
	}
	switch {
	case auth:
		res.Outcome = CheckinAuthRequired
	case queryOnly:
		res.Outcome = CheckinFailed
	default:
		// 领取已发出但没确认 —— 这是最容易出错的地方：
		// 报 failed 会诱导用户重试，可能重复领取。
		res.Outcome = CheckinUnknown
	}

	prefix := "领取后的结果未能确认："
	suffix := "；可查询状态确认，不盲目重复领取"
	if queryOnly {
		prefix = "查询失败："
		suffix = "；未发送领取请求"
	}
	res.Message = prefix + why + suffix
	return res
}

// CheckinResultFailure 由上游返回的原始响应推导失败结果。
//
// 上游会从 claimStatus / status 字段取 HTTP 状态码再走通用推导。
func (e *CheckinEvidence) CheckinResultFailure(raw map[string]any) *CheckinResult {
	if e != nil && raw != nil {
		if v := jsonNumber(raw["claimStatus"]); v != 0 {
			e.HTTP = v
		} else if v := jsonNumber(raw["status"]); v != 0 {
			e.HTTP = v
		}
	}
	return e.CheckinFailure(errors.New("provider response rejected"))
}

// isTLSError 判断是不是 TLS 相关错误。
func isTLSError(err error) bool {
	var recErr *tls.RecordHeaderError
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &recErr) || errors.As(err, &certErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:")
}

// isConnectError 判断是不是「连接未建立」。
func isConnectError(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connect: cannot assign") ||
		strings.Contains(msg, "no route to host")
}

// jsonNumber 把 JSON 里的数字取成 int，取不到返回 0。
func jsonNumber(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case string:
		n := 0
		for _, c := range x {
			if c < '0' || c > '9' {
				return 0
			}
			n = n*10 + int(c-'0')
		}
		return n
	}
	return 0
}

// isDigits 判断字符串是否全是数字。
func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
