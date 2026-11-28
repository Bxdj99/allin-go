package trae

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
)

// Trae 的 TLS 指纹要求。
//
// 实测结论（2026-11-28，真机对照）：
// 同一个 token、同一份请求头、同一个请求体、同一个出口 IP，
// 用 OpenSSL（curl / Python）或 Go 默认 crypto/tls 发出去，
// 上游一律回 {code:4011, "your requests have exceeded the rate limit"}；
// 换成带 GREASE 的客户端指纹立刻 200 并正常出流。
//
// 上游 All In 用的是 Android 系统 SSLSocket（Java HttpURLConnection），
// 它的 ClientHello 里有 GREASE（0x4a4a）和 16 个 cipher suite，
// 这就是「同一个 token 上游能用、我们不行」的真正原因 ——
// 4011 不是限流，是客户端指纹不在白名单里。
//
// 之前排查走过的弯路（都已证伪，别再试）：
//   - 缺 x-uid       → 补了，仍然 4011
//   - 缺 model_name  → 补了，仍然 4011
//   - app_version_code 类型不对 → 改对了，仍然 4011
//   - IPv4 / IPv6 / 指定节点 IP → 都一样
//   - 换 function（5 个候选全试）→ 都一样
//   - system prompt 注入 → 纯净请求照样 4011
//   - HTTP/2 vs HTTP/1.1 → 都一样
// 唯一变量就是 TLS ClientHello 本身。

// fingerprintCandidates 是依次尝试的客户端指纹。
//
// 顺序有讲究：先 Chrome（桌面 IDE 形态），再 Android OkHttp（真机形态）。
// 实测三者都能通，保留多个是为了上游规则变化时不至于整条链路全挂。
var fingerprintCandidates = []struct {
	name string
	id   utls.ClientHelloID
}{
	{"Chrome-120", utls.HelloChrome_120},
	{"Android-11", utls.HelloAndroid_11_OkHttp},
	{"Chrome-106", utls.HelloChrome_106_Shuffle},
}

// httpClient 是给 trae 专用的客户端。
//
// 不用全局 provider.HTTPClient：那个走标准 crypto/tls，
// 指纹会被上游判死。这里每个请求单独建连接，
// 代价是一次 TLS 握手（trae 的请求本来就是长流式，握手占比很低）。
type fingerprintTransport struct {
	dialer *net.Dialer
	hello  utls.ClientHelloID
}

func (t *fingerprintTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := req.URL.Host
	if req.URL.Port() == "" {
		host = req.URL.Host + ":443"
	}

	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	raw, err := t.dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}

	cfg := &utls.Config{
		ServerName:         req.URL.Hostname(),
		InsecureSkipVerify: false,
		RootCAs:            rootCertPool,
	}
	u := utls.UClient(raw, cfg, t.hello)
	if err := u.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("trae TLS 握手失败: %w", err)
	}

	// 关键：必须带固定 Content-Length，不能用 chunked。
	//
	// BuildRequest 建请求时没设 ContentLength，req.Write 会自动改用
	// Transfer-Encoding: chunked。实测上游对 chunked 的聊天请求回
	// {code:4011, rate limit} —— 又一个假限流。
	// 上游 Java 端用的是 setFixedLengthStreamingMode，即固定长度。
	if req.ContentLength <= 0 && req.Body != nil {
		raw, rerr := io.ReadAll(req.Body)
		req.Body.Close()
		if rerr == nil {
			req.Body = io.NopCloser(bytes.NewReader(raw))
			req.ContentLength = int64(len(raw))
		}
	}
	req.TransferEncoding = nil
	req.Header.Del("Transfer-Encoding")
	// Go 默认会补 User-Agent: Go-http-client/1.1，上游认这个特征。
	// Trae IDE 的真实 UA 是带版本的 Windows 客户端串，换成它。
	if req.Header.Get("User-Agent") == "" || req.Header.Get("User-Agent") == "Go-http-client/1.1" {
		req.Header.Set("User-Agent", "Trae CN/0.1.69 (Windows 10; AMD)")
	}

	// 把请求写到这条已经握手好的连接上，再自己解析响应。
	if err := req.Write(u); err != nil {
		u.Close()
		return nil, err
	}

	br := bufio.NewReader(u)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		u.Close()
		return nil, err
	}
	// 响应读完就关连接：Connection: close 语义，不做连接复用
	resp.Body = &closeWrapper{ReadCloser: resp.Body, conn: u}
	return resp, nil
}

type closeWrapper struct {
	io.ReadCloser
	conn net.Conn
}

func (c *closeWrapper) Close() error {
	err := c.ReadCloser.Close()
	c.conn.Close()
	return err
}

// clientOnce 缓存客户端，避免每个请求都构造一遍。
var (
	clientOnce sync.Once
	client     *http.Client
)

// fingerprintHTTPClient 返回带指纹伪装的客户端。
//
// 选用第一个候选（Chrome-120）。实测它最稳，
// 也最接近「桌面 IDE」这个业务语义。
func fingerprintHTTPClient() *http.Client {
	clientOnce.Do(func() {
		client = &http.Client{
			Timeout: 0, // 流式响应不设总超时
			Transport: &fingerprintTransport{
				dialer: &net.Dialer{
					Timeout:   15 * time.Second,
					KeepAlive: 30 * time.Second,
					// 强制走系统 DNS，避免静态二进制找不到 ::1 解析器
					Resolver: &net.Resolver{
						PreferGo: false,
						Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
							var d net.Dialer
							return d.DialContext(ctx, "udp", "223.5.5.5:53")
						},
					},
				},
				hello: fingerprintCandidates[0].id,
			},
		}
	})
	return client
}

// DoFingerprinted 用带指纹伪装的客户端发请求。
//
// 失败时按候选顺序重试其它指纹 —— 只有「握手/建连」阶段的失败才重试，
// 因为那时请求还没发出去；已经发出去的请求不重放，
// 否则可能让上游执行两次（trae 是按消息计费的）。
func DoFingerprinted(req *http.Request, body []byte) (*http.Response, error) {
	var lastErr error
	for i, cand := range fingerprintCandidates {
		if i > 0 {
			req = req.Clone(req.Context())
			req.Body = io.NopCloser(newByteReader(body))
		}
		c := &http.Client{
			Timeout: 0,
			Transport: &fingerprintTransport{
				dialer: &net.Dialer{
					Timeout:   15 * time.Second,
					KeepAlive: 30 * time.Second,
					Resolver: &net.Resolver{
						PreferGo: false,
						Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
							var d net.Dialer
							return d.DialContext(ctx, "udp", "223.5.5.5:53")
						},
					},
				},
				hello: cand.id,
			},
		}
		resp, err := c.Do(req)
		if err == nil {
			return resp, nil
		}
		lastErr = fmt.Errorf("%s: %w", cand.name, err)
	}
	return nil, lastErr
}

// newByteReader 是个最小 io.Reader，避免为一次重试引入 bytes 包依赖判断。
func newByteReader(b []byte) io.Reader { return &sliceReader{b: b} }

type sliceReader struct {
	b []byte
	i int
}

func (r *sliceReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}

// rootCertPool 由 provider 包注入（它内嵌了 Mozilla CA bundle）。
//
// 静态链接的 Go 二进制在 Android 上找不到系统根证书，
// 不注入就会所有 HTTPS 报 x509: certificate signed by unknown authority。
var rootCertPool *x509.CertPool

// SetRootCertPool 让 provider 包把带内置 CA 的池子交进来。
func SetRootCertPool(p *x509.CertPool) { rootCertPool = p }

var _ = tls.VersionTLS13

// newTestDialer 给测试用：照常解析，但信任自签证书由调用方控制。
func newTestDialer() *net.Dialer {
	return &net.Dialer{Timeout: 10 * time.Second}
}
