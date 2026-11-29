package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func req(method string, body io.Reader, headers map[string]string) *http.Request {
	r := httptest.NewRequest(method, "/v1/chat/completions", body)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// 正常请求体要能读到。
func TestIngressReadOK(t *testing.T) {
	payload := `{"model":"x"}`
	r := req("POST", strings.NewReader(payload), map[string]string{
		"Content-Length": "13",
	})
	res := ReadIngressBody(r, 0)
	defer res.Close()
	if !res.OK() {
		t.Fatalf("应成功，实际 %d %s", res.Status, res.Message)
	}
	if string(res.Body) != payload {
		t.Errorf("内容不对: %q", res.Body)
	}
}

// 超过上限要 413。
func TestIngressTooLarge(t *testing.T) {
	big := strings.Repeat("x", 2000)
	r := req("POST", strings.NewReader(big), map[string]string{
		"Content-Length": "2000",
	})
	res := ReadIngressBody(r, 100)
	defer res.Close()
	if res.Status != http.StatusRequestEntityTooLarge {
		t.Errorf("应 413，实际 %d", res.Status)
	}
	if res.Classification != IngressTooLarge {
		t.Errorf("分类应为 too_large，实际 %s", res.Classification)
	}
}

// 同时带 Content-Length 和 Transfer-Encoding 要拒绝（请求走私）。
func TestIngressRejectsCLAndTE(t *testing.T) {
	r := req("POST", strings.NewReader("x"), map[string]string{
		"Content-Length":    "1",
		"Transfer-Encoding": "chunked",
	})
	res := ReadIngressBody(r, 0)
	defer res.Close()
	if res.Status != http.StatusBadRequest {
		t.Errorf("CL+TE 应 400，实际 %d", res.Status)
	}
	if res.Classification != IngressInvalidFraming {
		t.Errorf("分类应为 invalid_framing，实际 %s", res.Classification)
	}
}

// 重复的 Content-Length 要拒绝。
func TestIngressRejectsDuplicateCL(t *testing.T) {
	r := req("POST", strings.NewReader("x"), nil)
	r.Header["Content-Length"] = []string{"1", "2"}
	res := ReadIngressBody(r, 0)
	defer res.Close()
	if res.Status != http.StatusBadRequest {
		t.Errorf("重复 CL 应 400，实际 %d", res.Status)
	}
}

// 非 identity 的 Content-Encoding 要 415。
func TestIngressRejectsContentEncoding(t *testing.T) {
	r := req("POST", strings.NewReader("x"), map[string]string{
		"Content-Length":   "1",
		"Content-Encoding": "gzip",
	})
	res := ReadIngressBody(r, 0)
	defer res.Close()
	if res.Status != http.StatusUnsupportedMediaType {
		t.Errorf("gzip 应 415，实际 %d", res.Status)
	}
	if res.Classification != IngressUnsupportedContentEnc {
		t.Errorf("分类应为 unsupported_content_encoding，实际 %s", res.Classification)
	}
}

// identity 的 Content-Encoding 要放行。
func TestIngressAllowsIdentityEncoding(t *testing.T) {
	r := req("POST", strings.NewReader("hi"), map[string]string{
		"Content-Length":   "2",
		"Content-Encoding": "identity",
	})
	res := ReadIngressBody(r, 0)
	defer res.Close()
	if !res.OK() {
		t.Errorf("identity 应放行，实际 %d %s", res.Status, res.Message)
	}
}

// GET 带体要拒绝。
func TestIngressRejectsBodyOnGET(t *testing.T) {
	r := req("GET", strings.NewReader("x"), map[string]string{
		"Content-Length": "1",
	})
	res := ReadIngressBody(r, 0)
	defer res.Close()
	if res.Status != http.StatusBadRequest {
		t.Errorf("GET 带体应 400，实际 %d", res.Status)
	}
}

// 非法 UTF-8 要拒绝。
func TestIngressRejectsInvalidUTF8(t *testing.T) {
	r := req("POST", strings.NewReader("\xff\xfe"), nil)
	res := ReadIngressBody(r, 0)
	defer res.Close()
	if res.Classification != IngressInvalidUTF8 {
		t.Errorf("非法 UTF-8 应判 invalid_utf8，实际 %s（status %d）",
			res.Classification, res.Status)
	}
}

// 读取后预算要归零。
func TestIngressBudgetReleased(t *testing.T) {
	before := IngressUsedBytes()
	r := req("POST", strings.NewReader("hello"), map[string]string{
		"Content-Length": "5",
	})
	res := ReadIngressBody(r, 0)
	if !res.OK() {
		t.Fatalf("应成功: %d %s", res.Status, res.Message)
	}
	if IngressUsedBytes() <= before {
		t.Error("读取期间应占用预算")
	}
	res.Close()
	if IngressUsedBytes() != before {
		t.Errorf("Close 后应归零，实际 %d（before %d）", IngressUsedBytes(), before)
	}
}

// Close 幂等。
func TestIngressCloseIdempotent(t *testing.T) {
	r := req("POST", strings.NewReader("hi"), map[string]string{"Content-Length": "2"})
	res := ReadIngressBody(r, 0)
	res.Close()
	before := IngressUsedBytes()
	res.Close() // 第二次不该再减
	if IngressUsedBytes() != before {
		t.Errorf("重复 Close 不该改变预算，实际 %d vs %d", IngressUsedBytes(), before)
	}
}

// 上限归一化。
func TestEffectiveIngressLimit(t *testing.T) {
	if got := EffectiveIngressLimit(0); got != ingressDefaultLimit {
		t.Errorf("0 应返回默认 %d，实际 %d", ingressDefaultLimit, got)
	}
	if got := EffectiveIngressLimit(1000); got != ingressDefaultLimit {
		t.Errorf("小于 64KB 应返回默认，实际 %d", got)
	}
	if got := EffectiveIngressLimit(1 << 20); got != 1<<20 {
		t.Errorf("1MB 应原样，实际 %d", got)
	}
	if got := EffectiveIngressLimit(1 << 30); got != ingressMaxLimit {
		t.Errorf("超过绝对上限应封顶 %d，实际 %d", ingressMaxLimit, got)
	}
}

// 分类标签要能给出中文说明。
func TestIngressClassificationLabel(t *testing.T) {
	for _, c := range []IngressClassification{
		IngressOK, IngressInvalidFraming, IngressTooLarge, IngressIncomplete,
	} {
		if label := IngressClassificationLabel(c); label == "" {
			t.Errorf("%s 应有标签", c)
		}
	}
}
