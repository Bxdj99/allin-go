package codex

import (
	"crypto/tls"
	"net/http"
	"strings"
	"testing"
)

// Codex 的客户端必须禁用 HTTP/2。
//
// 上游实测：chatgpt.com 的 backend-api 协商 h2 会被 reset。
func TestHTTP1ClientDisablesH2(t *testing.T) {
	tr, ok := HTTP1Client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatal("Transport 类型不对")
	}
	if tr.ForceAttemptHTTP2 {
		t.Error("必须禁用 HTTP/2，否则 ChatGPT 后端会 reset")
	}
}

// 必须设置 TLS 最低版本。
func TestHTTP1ClientTLSMinVersion(t *testing.T) {
	tr, ok := HTTP1Client.Transport.(*http.Transport)
	if !ok || tr == nil || tr.TLSClientConfig == nil {
		t.Fatal("TLSClientConfig 缺失")
	}
	if tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Errorf("TLS 最低版本应 >= 1.2，实际 %x", tr.TLSClientConfig.MinVersion)
	}
}

// 只对 /responses 路径考虑压缩。
func TestShouldCompress(t *testing.T) {
	if !ShouldCompress("/backend-api/codex/responses") {
		t.Error("/responses 应返回 true")
	}
	if ShouldCompress("/v1/chat/completions") {
		t.Error("chat/completions 不该压缩")
	}
	if ShouldCompress("/v1/models") {
		t.Error("models 不该压缩")
	}
}

// 当前实现不压缩：原样返回，且标记为未压缩。
//
// 这是刻意的取舍：compress/zstd 需要 Go 1.25，项目坚持零外部依赖。
// 不压缩不影响功能，只是上行流量偏大。
func TestCompressBodyNoop(t *testing.T) {
	body := []byte(strings.Repeat("hello ", 100))
	out, compressed, err := CompressBody(body, "")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if compressed {
		t.Error("当前实现不该声明已压缩")
	}
	if string(out) != string(body) {
		t.Error("不该改动内容")
	}
}

// 已声明 zstd 时也不二次压缩。
func TestCompressBodyAlreadyEncoded(t *testing.T) {
	body := []byte("data")
	out, compressed, err := CompressBody(body, "zstd")
	if err != nil {
		t.Fatal(err)
	}
	if compressed {
		t.Error("已压缩不该再压")
	}
	if string(out) != "data" {
		t.Error("不该改动")
	}
}

// 解压目前是恒等。
func TestDecompressBodyNoop(t *testing.T) {
	body := []byte("raw")
	out, err := DecompressBody(body)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "raw" {
		t.Error("不该改动")
	}
}

// 有界读取：超限报错。
func TestReadBodyBoundedTooLarge(t *testing.T) {
	big := strings.NewReader(strings.Repeat("x", 200))
	if _, err := ReadBodyBounded(big, 100); err == nil {
		t.Error("超限应报错")
	}
}

// 有界读取：正常。
func TestReadBodyBoundedOK(t *testing.T) {
	body := strings.NewReader("hello")
	out, err := ReadBodyBounded(body, 100)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "hello" {
		t.Errorf("内容不对: %q", out)
	}
}

// SetCodexRootCAs 要能挂上。
func TestSetCodexRootCAs(t *testing.T) {
	SetCodexRootCAs(nil) // 不该 panic
	tr, ok := HTTP1Client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatal("Transport 类型不对")
	}
	// 挂 nil 不该破坏已有配置
	if tr.TLSClientConfig == nil {
		t.Error("TLSClientConfig 不该被置空")
	}
}
