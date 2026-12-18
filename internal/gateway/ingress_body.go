package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// 入站请求体的有界读取与内存预算。
//
// 移植自上游 IngressBody.java + IngressMemoryBudget.java。
//
// 解决的问题：网关是并发服务的，多个大请求同时进来会瞬间吃光内存。
// 上游的做法是两道闸：
//  1. 单个请求体大小上限（默认 8MB，可配到 64MB 封顶）；
//  2. 进程级总分配预算（最多 4 个并发读者 + 总字节上限），
//     超了立即拒绝而不是排队等 —— 排队只会让内存压力更晚爆发。
//
// 另一个重点是 **framing 校验**：
// 同时带 Content-Length 和 Transfer-Encoding、重复的 Content-Length、
// 非 chunked 的 Transfer-Encoding、非 identity 的 Content-Encoding，
// 这些都是请求走私（request smuggling）的经典手法，必须直接拒绝。

const (
	// ingressDefaultLimit 是请求体默认上限。
	ingressDefaultLimit = 8 * 1024 * 1024
	// ingressMaxLimit 是请求体绝对上限。
	ingressMaxLimit = 64 * 1024 * 1024
	// ingressMaxReaders 是并发读请求体的最大数量。
	ingressMaxReaders = 4
	// ingressMaxBudget 是进程级总分配预算上限。
	ingressMaxBudget = 64 * 1024 * 1024
)

// IngressClassification 是入站读取的结果分类。
type IngressClassification string

const (
	IngressOK                     IngressClassification = "ok"
	IngressInvalidFraming         IngressClassification = "invalid_framing"
	IngressUnsupportedTransferEnc IngressClassification = "unsupported_transfer_encoding"
	IngressUnsupportedContentEnc  IngressClassification = "unsupported_content_encoding"
	IngressTooLarge               IngressClassification = "too_large"
	IngressIncomplete             IngressClassification = "incomplete"
	IngressTimeout                IngressClassification = "timeout"
	IngressInvalidUTF8            IngressClassification = "invalid_utf8"
	IngressIOError                IngressClassification = "io_error"
)

// IngressResult 是一次读取的结果。
type IngressResult struct {
	Body           []byte
	Status         int
	Message        string
	Classification IngressClassification
	BytesRead      int64
	// lease 是内存预算的占位，Close 时归还。
	lease *ingressLease
}

// OK 表示读取成功。
func (r *IngressResult) OK() bool { return r != nil && r.Status == http.StatusOK }

// Close 归还内存预算。必须调用。
func (r *IngressResult) Close() {
	if r == nil {
		return
	}
	if r.lease != nil {
		r.lease.Close()
		r.lease = nil
	}
}

// ingressBudget 是进程级内存预算。
type ingressBudget struct {
	readers chan struct{} // 并发读者名额
	used    atomic.Int64
}

var globalIngressBudget = &ingressBudget{
	readers: make(chan struct{}, ingressMaxReaders),
}

// ingressLease 是一次内存占位。
type ingressLease struct {
	bytes int64
	once  sync.Once
}

// Close 归还占位。幂等。
func (l *ingressLease) Close() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		globalIngressBudget.used.Add(-l.bytes)
		<-globalIngressBudget.readers
	})
}

// ingressAllocationBytes 估算一次读取实际需要的内存。
//
// 对齐上游：请求体字节数 × 6 + 8192。
// 乘 6 是因为除了原始字节，还要留出 UTF-8 解码缓冲和最终字符串的副本。
func ingressAllocationBytes(bodyBytes int64) int64 {
	return bodyBytes*6 + 8192
}

// acquireIngressBudget 申请内存预算。失败返回 nil。
func acquireIngressBudget(bytes int64) *ingressLease {
	if bytes <= 0 || bytes > ingressMaxBudget {
		return nil
	}
	// 先抢读者名额（非阻塞，超了立即失败）
	select {
	case globalIngressBudget.readers <- struct{}{}:
	default:
		return nil
	}
	for {
		cur := globalIngressBudget.used.Load()
		if bytes > ingressMaxBudget-cur {
			<-globalIngressBudget.readers
			return nil
		}
		if globalIngressBudget.used.CompareAndSwap(cur, cur+bytes) {
			return &ingressLease{bytes: bytes}
		}
	}
}

// IngressUsedBytes 返回当前已占用的入站内存预算，供诊断用。
func IngressUsedBytes() int64 { return globalIngressBudget.used.Load() }

// EffectiveIngressLimit 归一化用户配置的请求体上限。
//
// 小于 64KB 视为无效配置，用默认值；超过绝对上限则封顶。
func EffectiveIngressLimit(configured int64) int {
	if configured < 65536 {
		return ingressDefaultLimit
	}
	if configured > ingressMaxLimit {
		return ingressMaxLimit
	}
	return int(configured)
}

// ReadIngressBody 读一个入站请求体。
//
// limit <= 0 时用默认上限；仍会再夹到绝对上限一次。
func ReadIngressBody(r *http.Request, limit int) *IngressResult {
	return readIngressBody(r, limit, true)
}

// ReadIngressBodyBinary 与 ReadIngressBody 相同，但允许 multipart/二进制内容。
// 图片上传不能走 UTF-8 校验，不过仍必须经过 framing、大小和进程内存预算检查。
func ReadIngressBodyBinary(r *http.Request, limit int) *IngressResult {
	return readIngressBody(r, limit, false)
}

func readIngressBody(r *http.Request, limit int, validateUTF8 bool) *IngressResult {
	if r == nil || r.Body == nil {
		return &IngressResult{Status: http.StatusBadRequest, Message: "缺少请求体",
			Classification: IngressIncomplete}
	}
	bound := limit
	if bound <= 0 {
		bound = ingressDefaultLimit
	}
	if bound > ingressMaxLimit {
		bound = ingressMaxLimit
	}

	// ---------- framing 校验 ----------
	// 这些组合是请求走私的经典手法，必须拒绝而不是"尽量理解"。
	cls := ingressFramingHeaders(r.Header)
	if cls != nil {
		return cls
	}

	// Content-Length 校验
	if raw := r.Header.Get("Content-Length"); raw != "" {
		value := strings.TrimSpace(raw)
		if value == "" {
			return ingressFail(http.StatusBadRequest, "Invalid request framing", IngressInvalidFraming)
		}
		for i := 0; i < len(value); i++ {
			if value[i] < '0' || value[i] > '9' {
				return ingressFail(http.StatusBadRequest, "Invalid request framing", IngressInvalidFraming)
			}
		}
		length, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return ingressFail(http.StatusBadRequest, "Invalid request framing", IngressInvalidFraming)
		}
		if length > int64(bound) {
			return ingressFail(http.StatusRequestEntityTooLarge, "Request body too large", IngressTooLarge)
		}
		// 只有 POST/PUT/PATCH 允许带体
		switch strings.ToUpper(r.Method) {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
		default:
			return ingressFail(http.StatusBadRequest, "Request body not supported for method", IngressInvalidFraming)
		}
		if length == 0 {
			return &IngressResult{Status: http.StatusOK, Classification: IngressOK}
		}
		// 内存预算
		allocation := ingressAllocationBytes(length)
		if allocation > ingressMaxBudget {
			return ingressFail(http.StatusRequestEntityTooLarge,
				"Request body exceeds device memory budget", IngressTooLarge)
		}
		lease := acquireIngressBudget(allocation)
		if lease == nil {
			return ingressFail(http.StatusServiceUnavailable,
				"网关正在处理其他大请求，请稍后重试", IngressTooLarge)
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, length+1))
		if err != nil {
			lease.Close()
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return ingressFail(http.StatusBadRequest, "Incomplete request body", IngressIncomplete)
			}
			return ingressFail(http.StatusBadRequest, "Request body read failed", IngressIOError)
		}
		if int64(len(body)) > length {
			lease.Close()
			return ingressFail(http.StatusRequestEntityTooLarge, "Request body exceeds Content-Length", IngressTooLarge)
		}
		if int64(len(body)) < length {
			lease.Close()
			return ingressFail(http.StatusBadRequest, "Incomplete request body", IngressIncomplete)
		}
		return &IngressResult{
			Body: body, Status: http.StatusOK, Classification: IngressOK,
			BytesRead: int64(len(body)), lease: lease,
		}
	}

	// 没有 Content-Length：读到上限为止（http.Request.Body 已由 net/http 处理分块）
	switch strings.ToUpper(r.Method) {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return &IngressResult{Status: http.StatusOK, Classification: IngressOK}
	}
	allocation := ingressAllocationBytes(int64(bound))
	if allocation > ingressMaxBudget {
		return ingressFail(http.StatusRequestEntityTooLarge,
			"Request body exceeds device memory budget", IngressTooLarge)
	}
	lease := acquireIngressBudget(allocation)
	if lease == nil {
		return ingressFail(http.StatusServiceUnavailable,
			"网关正在处理其他大请求，请稍后重试", IngressTooLarge)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(bound)+1))
	if err != nil {
		lease.Close()
		return ingressFail(http.StatusBadRequest, "Request body read failed", IngressIOError)
	}
	if len(body) > bound {
		lease.Close()
		return ingressFail(http.StatusRequestEntityTooLarge, "Request body too large", IngressTooLarge)
	}
	if validateUTF8 && !utf8.Valid(body) {
		lease.Close()
		return ingressFail(http.StatusBadRequest, "Request body is not valid UTF-8", IngressInvalidUTF8)
	}
	return &IngressResult{
		Body: body, Status: http.StatusOK, Classification: IngressOK,
		BytesRead: int64(len(body)), lease: lease,
	}
}

// ingressFramingHeaders 校验传输相关的头组合。
//
// 返回 nil 表示通过。
func ingressFramingHeaders(h http.Header) *IngressResult {
	var clCount, teCount, ceCount int
	var te, ce string
	for k, vs := range h {
		switch strings.ToLower(k) {
		case "content-length":
			clCount += len(vs)
		case "transfer-encoding":
			teCount += len(vs)
			if len(vs) > 0 {
				te = vs[len(vs)-1]
			}
		case "content-encoding":
			ceCount += len(vs)
			if len(vs) > 0 {
				ce = vs[len(vs)-1]
			}
		}
	}
	// 重复头一律拒绝（走私经典手法）
	if clCount > 1 || teCount > 1 {
		return ingressFail(http.StatusBadRequest, "Invalid request framing", IngressInvalidFraming)
	}
	// Content-Length 与 Transfer-Encoding 同时存在 → 拒绝
	if clCount > 0 && teCount > 0 {
		return ingressFail(http.StatusBadRequest, "Invalid request framing", IngressInvalidFraming)
	}
	if teCount > 0 {
		if strings.EqualFold(strings.TrimSpace(te), "chunked") {
			// Go 的 net/http 已经解了分块，这里放行；
			// 但上游是自建服务器，收到 chunked 会 501，这里对齐「不支持其它编码」
			return nil
		}
		return ingressFail(http.StatusBadRequest,
			"Invalid or unsupported transfer encoding", IngressInvalidFraming)
	}
	if ceCount > 0 && !strings.EqualFold(strings.TrimSpace(ce), "identity") {
		return ingressFail(http.StatusUnsupportedMediaType,
			"Unsupported content encoding", IngressUnsupportedContentEnc)
	}
	return nil
}

// ingressFail 构造一个失败结果。
func ingressFail(status int, msg string, cls IngressClassification) *IngressResult {
	return &IngressResult{Status: status, Message: msg, Classification: cls}
}

// IngressClassificationLabel 返回分类的中文说明，供日志与面板用。
func IngressClassificationLabel(c IngressClassification) string {
	switch c {
	case IngressOK:
		return "正常"
	case IngressInvalidFraming:
		return "请求分帧不合法"
	case IngressUnsupportedTransferEnc:
		return "不支持的传输编码"
	case IngressUnsupportedContentEnc:
		return "不支持的内容编码"
	case IngressTooLarge:
		return "请求体过大"
	case IngressIncomplete:
		return "请求体不完整"
	case IngressTimeout:
		return "请求超时"
	case IngressInvalidUTF8:
		return "请求体不是合法 UTF-8"
	case IngressIOError:
		return "读取请求体失败"
	}
	return fmt.Sprintf("未知分类(%s)", c)
}
