package provider

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// 响应体与 SSE 的有界读取。
//
// 移植自上游 BoundedResponse.java / BoundedSseReader.java。
//
// 为什么要做：
//   - 上游一旦返回超大响应（异常放大、被劫持、或恶意 302 到巨型文件），
//     io.ReadAll 会把整个进程的内存吃光，网关直接被 OOM kill。
//   - SSE 更危险：一条畸形事件可能没有换行符，缓冲会无限增长。
//
// 上游的取舍（照抄）：
//   - 普通响应：总字节上限 8MB，超了直接报错，不做截断。
//   - SSE：**没有**整流大小上限（合法长对话本来就能很长），
//     但限制单行 256KB、单事件 512KB，并给全局活跃内存设上限 16MB，
//     超了 fail-closed（立即报错，不等待）。

const (
	// MaxResponseBytes 是普通响应的字节上限。
	MaxResponseBytes = 8 * 1024 * 1024
	// MaxSSELineChars 是 SSE 单行字符上限。
	MaxSSELineChars = 256 * 1024
	// MaxSSEEventChars 是 SSE 单事件字符上限。
	MaxSSEEventChars = 512 * 1024
	// MaxActiveSSEBytes 是所有活跃 SSE 帧的全局内存上限。
	MaxActiveSSEBytes = 16 * 1024 * 1024
)

// ErrResponseTooLarge 表示响应体超过上限。
var ErrResponseTooLarge = errors.New("响应体超过上限")

// ReadBounded 读一个响应体，超过 maxBytes 报错。
//
// maxBytes <= 0 时用 MaxResponseBytes。
// 不做截断：截断后的 JSON 解析必然失败，报错更诚实。
func ReadBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = MaxResponseBytes
	}
	// 多读 1 字节用于判断是否超限
	buf, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > maxBytes {
		return nil, fmt.Errorf("%w（超过 %d 字节）", ErrResponseTooLarge, maxBytes)
	}
	return buf, nil
}

// ReadBoundedUTF8 读响应体并校验是合法 UTF-8。
//
// 上游 BoundedResponse.utf8 用 REPORT 模式解码，非法字节直接报错 ——
// 因为非法 UTF-8 进 JSON 解析只会得到更晦涩的错误。
func ReadBoundedUTF8(r io.Reader, maxBytes int64) (string, error) {
	buf, err := ReadBounded(r, maxBytes)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(buf) {
		return "", errors.New("响应不是合法 UTF-8")
	}
	return string(buf), nil
}

// sseActive 是所有活跃 SSE 帧占用的全局字节数。
var sseActive atomic.Int64

// SSEActiveBytes 返回当前 SSE 活跃内存占用，供诊断用。
func SSEActiveBytes() int64 { return sseActive.Load() }

// BoundedSSEReader 是按行有界读取的 SSE 读取器。
//
// 用法与 bufio.Reader 相同，但每行有长度上限，
// 且会向全局活跃内存池登记占用（Close 时归还）。
type BoundedSSEReader struct {
	r       *bufio.Reader
	maxLine int
	held    int64
	used    int64
	closed  bool
}

// NewBoundedSSEReader 创建一个有界 SSE 读取器。
//
// maxLine <= 0 时用 MaxSSELineChars。
func NewBoundedSSEReader(r io.Reader, maxLine int) *BoundedSSEReader {
	if maxLine <= 0 {
		maxLine = MaxSSELineChars
	}
	return &BoundedSSEReader{r: bufio.NewReaderSize(r, 4096), maxLine: maxLine}
}

// reserve 向全局池申请 8 字节额度（对齐上游：每字符按 8 字节保守估算）。
func (b *BoundedSSEReader) reserve() error {
	if b.used == b.held {
		for {
			cur := sseActive.Load()
			amount := int64(4096 * 8)
			if remain := MaxActiveSSEBytes - cur; remain < amount {
				amount = remain
			}
			amount -= amount % 8
			if amount < 8 {
				return errors.New("SSE 活跃帧内存超限")
			}
			if sseActive.CompareAndSwap(cur, cur+amount) {
				b.held += amount
				break
			}
		}
	}
	b.used += 8
	return nil
}

// release 归还本轮占用。
func (b *BoundedSSEReader) release() {
	if b.held != 0 {
		sseActive.Add(-b.held)
		b.held = 0
		b.used = 0
	}
}

// ReadLine 读一行（不含行尾）。返回 io.EOF 表示流结束。
//
// 行长度超过上限时报错，而不是截断 —— 截断的 SSE 帧解析出来是坏数据。
func (b *BoundedSSEReader) ReadLine() (string, error) {
	if b.closed {
		return "", io.EOF
	}
	b.release()

	var sb strings.Builder
	for {
		c, _, err := b.r.ReadRune()
		if err != nil {
			if err == io.EOF {
				if sb.Len() == 0 {
					return "", io.EOF
				}
				return sb.String(), nil
			}
			return "", err
		}
		if c == '\r' {
			// 吃掉紧跟的 \n
			if next, _, err2 := b.r.ReadRune(); err2 == nil && next != '\n' {
				_ = b.r.UnreadRune()
			}
			return sb.String(), nil
		}
		if c == '\n' {
			return sb.String(), nil
		}
		if sb.Len() >= b.maxLine {
			return "", fmt.Errorf("SSE 单行超过 %d 字符", b.maxLine)
		}
		if err := b.reserve(); err != nil {
			return "", err
		}
		sb.WriteRune(c)
	}
}

// Close 释放占用的全局额度。必须调用。
func (b *BoundedSSEReader) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	b.release()
	return nil
}
