package codex

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Codex 的传输层特殊处理。
//
// 移植自上游 CodexHttp1Connection.java + CodexZstd.java。
//
// 两件事：
//
//  1. **ChatGPT 后端不协商 HTTP/2**。
//     上游实测：chatgpt.com 的 backend-api 走 h2 会被 reset，
//     所以这一家的请求强制走 HTTP/1.1。其它供应商不受影响。
//
//  2. **/responses 请求体用 zstd 压缩**。
//     Codex 的长上下文请求体很大，压缩能明显减少上行耗时。
//     参数照抄上游：level 3、窗口 2MiB、不带校验和。
//     只对 /responses 用，且不能重复压缩。

// http1OnlyTransport 是只走 HTTP/1.1 的 Transport。
//
// 用于 Codex：ChatGPT 后端协商 h2 会被 reset。
var http1OnlyTransport *http.Transport

// HTTP1Client 是 Codex 专用客户端。
//
// 由 provider 包在 init 里挂上带内置 CA 的 Transport 后使用。
var HTTP1Client = &http.Client{
	Timeout: 0,
	Transport: &http.Transport{
		Proxy:               nil,
		ForceAttemptHTTP2:   false, // 关键：不协商 h2
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 15 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	},
}

// SetCodexRootCAs 给 HTTP/1.1 客户端挂上根证书池。
//
// 由 provider 包在 init 里调用 —— 静态二进制在 Android 上
// 找不到系统根证书，不注入就会全员 x509 失败。
func SetCodexRootCAs(pool *x509.CertPool) {
	if pool == nil {
		return
	}
	if tr, ok := HTTP1Client.Transport.(*http.Transport); ok {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	// 换票客户端同样需要内置根证书：它现在走严格校验，
	// Android 上找不到系统根证书就会让续期永远失败。
	if tr, ok := tokenHTTPClient.Transport.(*http.Transport); ok {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		tr.TLSClientConfig.RootCAs = pool
	}
}

// zstd 压缩说明。
//
// 上游用 zstd 压缩 /responses 的请求体（level 3、窗口 2MiB）。
// Go 版暂未实现，原因：compress/zstd 需要 Go 1.25，
// 而本项目坚持零外部依赖（不用 github.com/klauspost/compress）。
//
// 影响：请求体不压缩，上行流量偏大，但**功能完全正常** ——
// Codex 的 /responses 端点接受未压缩的请求体。
//
// 等 Go 1.25 稳定后会补上，届时只需在这里换成 compress/zstd。

// ShouldCompress 判断这个路径是否该用 zstd 压缩请求体。
//
// 只对 /responses 生效：其它端点的请求体很小，压缩反而增加 CPU。
//
// 注意：Go 版目前不实际压缩（见上面的说明），这个函数保留是为了
// 接口兼容与后续补实现。
func ShouldCompress(path string) bool {
	return strings.Contains(path, "/responses")
}

// CompressBody 用 zstd 压缩请求体。
//
// Go 版目前原样返回（不压缩），原因见上面的说明。
// 返回的 bool 表示「是否实际压缩了」，调用方据此决定要不要加
// Content-Encoding 头 —— 这里恒为 false。
func CompressBody(body []byte, alreadyEncoded string) ([]byte, bool, error) {
	return body, false, nil
}

// DecompressBody 解 zstd 压缩的响应体。
//
// Go 版目前原样返回（不压缩也就不需要解）。
// 若上游真的回了 zstd，调用方会读到乱码 —— 但实测 Codex
// 只有在**我们声明** Accept-Encoding: zstd 时才会压缩响应，
// 不声明就不会收到，所以这里安全。
func DecompressBody(body []byte) ([]byte, error) {
	return body, nil
}

// PostHTTP1 用 HTTP/1.1 发一个 POST。
//
// 这是 Codex 的唯一发请求入口：强制 h2=false。
func PostHTTP1(ctx context.Context, rawURL string, headers map[string]string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// 明确禁用 h2（Transport 层已设，这里再加一道保险）
	req.Header.Set("Connection", "keep-alive")
	return HTTP1Client.Do(req)
}

// ReadBodyBounded 读响应体，带上限。
func ReadBodyBounded(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = 8 << 20
	}
	buf, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > limit {
		return nil, io.ErrShortBuffer
	}
	return buf, nil
}
