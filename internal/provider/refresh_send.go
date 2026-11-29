package provider

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// 一次性 refresh token 的发送阶段证据。
//
// 移植自上游 RaccoonRefreshSend.java。
//
// 背景：小浣熊（以及同类）的 refresh token 是**一次性**的 ——
// 上游一处理完就可能轮换掉旧值。所以当 POST 没有拿到可用响应时，
// 调用方必须能分清两件截然不同的事：
//
//	确定没发出   —— 连接都没建立，一个请求字节都没写出去。
//	                旧 token 仍然有效，可以重发（网关可以释放一次性围栏）。
//	结果未知     —— 请求可能已经执行，或者证据缺失/矛盾。
//	                旧 token 可能已作废，**绝不能重放**。
//
// 分类规则（照抄上游，刻意保守）：
//
//	NOT_EXECUTED 当且仅当 stage 是 NOT_STARTED 或 NOT_CONNECTED
//	                 且 requestBytesWritten == 0
//	其它一律 UNKNOWN
//
// 保守方向：未知一律当 UNKNOWN。因为重放一次性 refresh token 是不可逆的，
// 而重新登录只是麻烦一点。
//
// 注意：分类只依据「声明的阶段 + 字节数」，绝不依据异常类型/类名/消息 ——
// 靠异常类型猜「有没有发出去」是不安全的。

// RefreshStage 是 refresh POST 失败时走到的阶段。
type RefreshStage string

const (
	// StageNotStarted 什么都没尝试：没开 socket，调用方主动拒绝发送。
	StageNotStarted RefreshStage = "not_started"
	// StageNotConnected DNS/TCP/代理/TLS 没完成，一个请求字节都没写出。
	StageNotConnected RefreshStage = "not_connected"
	// StageWriting 尝试写过请求流（无论有没有确认字节）。
	StageWriting RefreshStage = "writing"
	// StageWritten 整个请求写完，还没拿到状态行。
	StageWritten RefreshStage = "written"
	// StageReadingStatus 正在读状态行/头，还没拿到可用状态。
	StageReadingStatus RefreshStage = "reading_status"
	// StageReadingBody 读到了状态，但响应体不完整、读不懂或超限。
	StageReadingBody RefreshStage = "reading_body"
	// StageUnspecified 传输层失败且没声明阶段。
	StageUnspecified RefreshStage = "unspecified"
)

// RefreshExecution 是「是否可能已执行」的结论。
type RefreshExecution string

const (
	// ExecNotExecuted 确定没执行。
	ExecNotExecuted RefreshExecution = "not_executed"
	// ExecUnknown 可能已执行（或证据不足）。
	ExecUnknown RefreshExecution = "unknown"
)

// RefreshSendFailure 是带发送阶段证据的传输层失败。
type RefreshSendFailure struct {
	Stage RefreshStage
	// RequestBytesWritten 是传输层能确认已交给 socket 的字节数。
	RequestBytesWritten int64
	// RequestBytesTotal 是打算写的总字节数，-1 表示未知。
	RequestBytesTotal int64
	// Declared 为 true 表示阶段是传输层声明的，不是本层兜底的。
	Declared bool

	msg   string
	cause error
}

// Error 实现 error 接口。
func (f *RefreshSendFailure) Error() string {
	if f == nil {
		return ""
	}
	if f.msg != "" {
		return f.msg
	}
	return "refresh 发送失败"
}

// Unwrap 让 errors.Is/As 能穿透。
func (f *RefreshSendFailure) Unwrap() error {
	if f == nil {
		return nil
	}
	return f.cause
}

// Execution 返回执行结论。
func (f *RefreshSendFailure) Execution() RefreshExecution {
	if f == nil {
		return ExecUnknown
	}
	return RefreshExecutionOf(f.Stage, f.RequestBytesWritten)
}

// ProvablyNotExecuted 当且仅当上游确定没收到任何请求字节时返回 true。
func (f *RefreshSendFailure) ProvablyNotExecuted() bool {
	return f.Execution() == ExecNotExecuted
}

// Diagnostic 返回不含凭据的描述：只有阶段名和字节数。
func (f *RefreshSendFailure) Diagnostic() string {
	if f == nil {
		return "refresh 失败（无证据）"
	}
	verdict := "可能已经执行"
	if f.ProvablyNotExecuted() {
		verdict = "确定没有执行"
	}
	extra := ""
	if !f.Declared {
		extra = ", undeclared"
	}
	return fmt.Sprintf("refresh %s (stage=%s, bytes=%d/%d%s)",
		verdict, f.Stage, f.RequestBytesWritten, f.RequestBytesTotal, extra)
}

// RefreshExecutionOf 是严格的分类器。
//
// 只有「发送前阶段」且「写了 0 字节」才判 NOT_EXECUTED。
// 其它所有组合 —— 包括 NOT_CONNECTED 却写了字节这种矛盾情况 —— 一律 UNKNOWN。
func RefreshExecutionOf(stage RefreshStage, requestBytesWritten int64) RefreshExecution {
	if stage == StageNotStarted || stage == StageNotConnected {
		if requestBytesWritten == 0 {
			return ExecNotExecuted
		}
	}
	return ExecUnknown
}

// NewRefreshNotSent 构造一个「确定没发出」的失败。
//
// 只接受 NOT_STARTED / NOT_CONNECTED。
func NewRefreshNotSent(stage RefreshStage, total int64, msg string, cause error) (*RefreshSendFailure, error) {
	if stage != StageNotStarted && stage != StageNotConnected {
		return nil, fmt.Errorf("notSent 只接受 not_started / not_connected，收到 %s", stage)
	}
	return &RefreshSendFailure{
		Stage: stage, RequestBytesWritten: 0, RequestBytesTotal: total,
		Declared: true, msg: msg, cause: cause,
	}, nil
}

// NewRefreshUnknown 构造一个「结果未知」的失败。
//
// written 可以传 -1 表示未知。
func NewRefreshUnknown(stage RefreshStage, written, total int64, msg string, cause error) (*RefreshSendFailure, error) {
	if stage == StageNotStarted || stage == StageNotConnected {
		return nil, fmt.Errorf("发送前失败请用 NewRefreshNotSent")
	}
	return &RefreshSendFailure{
		Stage: stage, RequestBytesWritten: written, RequestBytesTotal: total,
		Declared: true, msg: msg, cause: cause,
	}, nil
}

// WrapRefreshFailure 把任意传输层错误包成 RefreshSendFailure。
//
// 关键：**没有声明证据的错误一律判 UNKNOWN，绝不当成「没发出」**。
// 这是 fail-closed 的方向。
func WrapRefreshFailure(err error) *RefreshSendFailure {
	if err == nil {
		return nil
	}
	if f, ok := err.(*RefreshSendFailure); ok {
		return f
	}
	return &RefreshSendFailure{
		Stage:               StageUnspecified,
		RequestBytesWritten: -1,
		RequestBytesTotal:   -1,
		Declared:            false,
		msg:                 refreshErrorText(err),
		cause:               err,
	}
}

// ClassifyRefreshTransportError 按 Go 的错误特征推断阶段。
//
// 这是 Go 版特有的补充：Java 的 HttpURLConnection 能声明阶段，
// Go 的 net/http 不能，所以这里按错误特征做**保守**推断 ——
// 只有明确是「拨号阶段失败」才判 NOT_CONNECTED，其余全判 UNKNOWN。
func ClassifyRefreshTransportError(err error) *RefreshSendFailure {
	if err == nil {
		return nil
	}
	if f, ok := err.(*RefreshSendFailure); ok {
		return f
	}

	var dnsErr *net.DNSError
	var opErr *net.OpError

	switch {
	case errors.As(err, &dnsErr):
		// DNS 解析失败：连接根本没建立
		f, _ := NewRefreshNotSent(StageNotConnected, -1, refreshErrorText(err), err)
		return f
	case errors.As(err, &opErr) && opErr.Op == "dial":
		// 拨号失败：TCP 没连上，一个字节都没写
		f, _ := NewRefreshNotSent(StageNotConnected, -1, refreshErrorText(err), err)
		return f
	}

	msg := strings.ToLower(refreshErrorText(err))
	// 这些措辞明确表示「连接未建立」
	for _, needle := range []string{
		"connection refused", "no such host", "network is unreachable",
		"no route to host", "i/o timeout",
	} {
		if strings.Contains(msg, needle) {
			// 注意：i/o timeout 可能是读超时（请求已发出），
			// 只有在拨号错误里才安全判 NOT_CONNECTED。
			// 这里不判 NOT_CONNECTED，走 UNKNOWN 更安全。
			break
		}
	}
	if strings.Contains(msg, "connection refused") || strings.Contains(msg, "no such host") {
		f, _ := NewRefreshNotSent(StageNotConnected, -1, refreshErrorText(err), err)
		return f
	}

	// 其余一律 UNKNOWN（fail-closed）
	return WrapRefreshFailure(err)
}

// ReleasesRefreshReservation 判断一个失败是否证明「一次性值没发出」。
//
// 网关只有在这个返回 true 时才能释放围栏；
// 其它任何失败（以及所有非发送阶段失败）都必须保留。
func ReleasesRefreshReservation(err error) bool {
	f, ok := err.(*RefreshSendFailure)
	if !ok || f == nil {
		return false
	}
	return f.ProvablyNotExecuted()
}

// refreshErrorText 提取错误文本，空时给兜底。
func refreshErrorText(err error) string {
	if err == nil {
		return "refresh transport failed"
	}
	s := strings.TrimSpace(err.Error())
	if s == "" {
		return "refresh transport failed"
	}
	return s
}
