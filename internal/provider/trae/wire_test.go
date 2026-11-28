package trae

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 这些测试锁住「trae 能通」的三个必要条件。
// 任何一个被改回去，都会重新变成 {code:4011, rate limit} 的假限流，
// 而且极难看出来 —— 之前排查花了几小时，就是把这三个当成「网络/限流」了。

// model_name 必须出现在请求体里。
//
// 实测（同一 token、同一 TLS 指纹、同一 IP）：
//
//	带 model_name=qwen3.8-flash__dev → HTTP 200 正常出流
//	不带                              → {code:4011, rate limit}
func TestTransformEmitsModelName(t *testing.T) {
	body := []byte(`{"model":"qwen3.8-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	out, err := TransformRequestWith(body, "", Options{ModelName: "qwen3.8-flash__dev"})
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, `"model_name":"qwen3.8-flash__dev"`) {
		t.Errorf("请求体里没有 model_name，上游会回假的 4011。实际: %s", s)
	}
	if !strings.Contains(s, `"config_name":"qwen3.8-flash"`) {
		t.Errorf("config_name 丢了: %s", s)
	}
	if !strings.Contains(s, `"function":"chat_v3"`) {
		t.Errorf("function 丢了: %s", s)
	}
}

// model 写成 xxx__max 时，config 取前半截、model_name 取整体。
func TestTransformSplitsVariantFromModel(t *testing.T) {
	body := []byte(`{"model":"glm-5.3__max","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	out, err := TransformRequestWith(body, "", Options{})
	if err != nil {
		t.Fatalf("转换失败: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, `"config_name":"glm-5.3"`) {
		t.Errorf("config_name 应取 __ 之前的部分: %s", s)
	}
	if !strings.Contains(s, `"model_name":"glm-5.3__max"`) {
		t.Errorf("model_name 应保留完整变体名: %s", s)
	}
}

// 内容必须是 [{type,text}] 数组结构，上游不认纯字符串。
func TestTransformWrapsContentAsParts(t *testing.T) {
	body := []byte(`{"model":"qwen3.8-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	out, _ := TransformRequestWith(body, "", Options{})
	s := string(out)
	if !strings.Contains(s, `"content":[{"text":"hi","type":"text"}]`) {
		t.Errorf("content 应是 parts 数组: %s", s)
	}
}

// 走指纹客户端时，必须自己设 User-Agent。
//
// Go 的 http.Client 会补 User-Agent: Go-http-client/1.1，
// 上游认这个特征并回 4011。这也是一次实测踩坑：
// 补完指纹、Content-Length 之后仍然 4011，改成 IDE 的 UA 才通。
func TestFingerprintClientSetsUserAgent(t *testing.T) {
	var gotUA, gotCL string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotCL = r.Header.Get("Transfer-Encoding")
		w.WriteHeader(200)
	}))
	defer srv.Close()

	req, _ := http.NewRequest("POST", srv.URL+"/x", strings.NewReader(`{"a":1}`))
	// 模拟 BuildRequest：有 Body 但没有 ContentLength
	req.ContentLength = 0

	c := &http.Client{Transport: &fingerprintTransport{dialer: newTestDialer(), hello: fingerprintCandidates[0].id}}
	resp, err := c.Do(req)
	if err != nil {
		t.Skipf("本地 TLS 自签环境跳过: %v", err)
	}
	defer resp.Body.Close()

	if strings.Contains(gotUA, "Go-http-client") {
		t.Errorf("不能把 Go 默认 UA 发出去，上游会回 4011。实际: %q", gotUA)
	}
	if gotCL != "" {
		t.Errorf("不该用 chunked（Transfer-Encoding=%q），上游要求固定 Content-Length", gotCL)
	}
}
