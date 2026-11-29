package gateway

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
)

// HTTP 状态码分类。
func TestHTTPFailureKind(t *testing.T) {
	cases := map[int]FailureKind{
		401: FailAuth, 403: FailRestricted, 404: FailNotFound,
		405: FailMethodNotAllowed, 429: FailRate, 402: FailQuota,
		500: FailOther, 0: FailOther,
	}
	for status, want := range cases {
		if got := HTTPFailureKind(status); got != want {
			t.Errorf("HTTP %d 应为 %s，实际 %s", status, want, got)
		}
	}
}

// 正文里的结构化错误码优先。
func TestResponseFailureKindByCode(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   FailureKind
	}{
		{400, `{"error":{"code":"insufficient_quota"}}`, FailQuota},
		{400, `{"error":{"code":"invalid_api_key"}}`, FailAuth},
		{400, `{"error":{"code":"model_not_found"}}`, FailNotFound},
		{400, `{"error":{"code":"rate_limit_exceeded"}}`, FailRate},
		{400, `{"code":"11102"}`, FailNotFound},
		// 429 恒为 rate，即使正文说额度不足
		{429, `{"error":{"code":"insufficient_quota"}}`, FailRate},
	}
	for _, c := range cases {
		if got := ResponseFailureKind(c.status, c.body); got != c.want {
			t.Errorf("status=%d body=%s 应为 %s，实际 %s", c.status, c.body, c.want, got)
		}
	}
}

// 400/404 时按正文判「模型不存在」。
func TestResponseFailureKindModelNotFoundText(t *testing.T) {
	for _, body := range []string{
		`{"error":"model not found"}`,
		`{"message":"unknown model"}`,
		`{"msg":"模型不存在"}`,
		`{"msg":"请切换模型"}`,
	} {
		if got := ResponseFailureKind(400, body); got != FailNotFound {
			t.Errorf("body=%s 应判 not_found，实际 %s", body, got)
		}
	}
}

// 传输层错误分类。
func TestTransportFailureKind(t *testing.T) {
	if got := TransportFailureKind(nil); got != FailNone {
		t.Errorf("nil 应为 none，实际 %s", got)
	}
	if got := TransportFailureKind(errors.New("dial tcp: connection refused")); got != FailRefused {
		t.Errorf("connection refused 应为 refused，实际 %s", got)
	}
	if got := TransportFailureKind(errors.New("dial tcp: lookup api.x.com: no such host")); got != FailDNS {
		t.Errorf("no such host 应为 dns，实际 %s", got)
	}
	if got := TransportFailureKind(errors.New("tls: failed to verify certificate")); got != FailTLS {
		t.Errorf("tls 错误应为 tls，实际 %s", got)
	}
	if got := TransportFailureKind(fmt.Errorf("wrap: %w", errors.New("i/o timeout"))); got != FailTimeout {
		t.Errorf("timeout 应为 timeout，实际 %s", got)
	}
}

// 超时错误要通过 net.Error 判定，不能只靠字符串。
func TestTransportTimeoutViaNetError(t *testing.T) {
	var te net.Error = &fakeTimeout{}
	if got := TransportFailureKind(te); got != FailTimeout {
		t.Errorf("net.Error timeout 应为 timeout，实际 %s", got)
	}
}

type fakeTimeout struct{}

func (f *fakeTimeout) Error() string   { return "fake timeout" }
func (f *fakeTimeout) Timeout() bool   { return true }
func (f *fakeTimeout) Temporary() bool { return true }

// 层映射：传输层四类归 network，不算供应商的账。
func TestLayerOf(t *testing.T) {
	for _, k := range []FailureKind{FailDNS, FailTLS, FailTimeout, FailRefused, FailNetwork} {
		if got := LayerOf(k); got != LayerNetwork {
			t.Errorf("%s 应归 network 层，实际 %s", k, got)
		}
	}
	if got := LayerOf(FailAuth); got != LayerLogin {
		t.Errorf("auth 应归 login 层，实际 %s", got)
	}
	if got := LayerOf(FailQuota); got != LayerBalance {
		t.Errorf("quota 应归 balance 层，实际 %s", got)
	}
	if got := LayerOf(FailNotFound); got != LayerCatalog {
		t.Errorf("not_found 应归 catalog 层，实际 %s", got)
	}
	if got := LayerOf(FailRate); got != LayerInference {
		t.Errorf("rate 应归 inference 层，实际 %s", got)
	}
}

// 铁律：affectsInference / canTryOtherModel 必须是 null，不能编。
func TestDescribeFailureKeepsUnknownNull(t *testing.T) {
	m := map[string]any{}
	DescribeFailure(m, FailOther)
	if m["affectsInference"] != nil {
		t.Errorf("affectsInference 必须为 null，实际 %v", m["affectsInference"])
	}
	if m["canTryOtherModel"] != nil {
		t.Errorf("canTryOtherModel 必须为 null，实际 %v", m["canTryOtherModel"])
	}
	if m["errorKind"] != "other" {
		t.Errorf("errorKind 应为 other，实际 %v", m["errorKind"])
	}
}

// 未知错误不能给出确定结论。
func TestFailureAdviceUnknown(t *testing.T) {
	adv := FailureAdvice(FailOther)
	if adv == "" {
		t.Error("未知错误也要给一句提示")
	}
	// 不能把未知写成「连接超时或未配置有效 Key」这类伪确定
	for _, bad := range []string{"超时", "未配置", "密钥"} {
		if strings.Contains(adv, bad) {
			t.Errorf("未知错误的建议不能编造确定原因（含 %q），实际 %q", bad, adv)
		}
	}
}
