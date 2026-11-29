package zcode

import "testing"

// 业务码映射。
func TestZhipuCodeStatus(t *testing.T) {
	cases := map[int]int{
		1000: 401, 1003: 401, 1005: 401,
		1113: 429, 1302: 429, 1399: 429,
		1220: 403,
		3012: 405,
		1210: 400, 1229: 400, 1261: 400, 1301: 400,
		999: 502, 9999: 502, 1300: 502,
	}
	for code, want := range cases {
		if got := ZhipuCodeStatus(code); got != want {
			t.Errorf("code %d 应为 %d，实际 %d", code, want, got)
		}
	}
}

// 端点白名单。
func TestIsZhipuCodingEndpoint(t *testing.T) {
	ok := []string{
		"https://open.bigmodel.cn/api/v1",
		"https://open.bigmodel.cn/api/v1/responses",
		"https://open.bigmodel.cn/api/anthropic/v1/messages",
		"https://open.bigmodel.cn/api/coding/paas/v4/messages",
		"https://open.bigmodel.cn/api/coding/paas/v4/chat/completions",
		"https://api.z.ai/api/coding/paas/v4/chat/completions",
		"https://open.bigmodel.cn/api/monitor/x",
	}
	for _, u := range ok {
		if !IsZhipuCodingEndpoint(u) {
			t.Errorf("%s 应在白名单", u)
		}
	}
	bad := []string{
		"http://open.bigmodel.cn/api/v1",       // 非 https
		"https://evil.com/api/v1",              // 非白名单 host
		"https://open.bigmodel.cn/other",       // 非白名单 path
		"https://open.bigmodel.cn/api/v1?x=1",  // 带 query
		"https://open.bigmodel.cn:8443/api/v1", // 非 443
	}
	for _, u := range bad {
		if IsZhipuCodingEndpoint(u) {
			t.Errorf("%s 不该在白名单", u)
		}
	}
}

// 正常识别信封。
func TestInspectZhipuEnvelope(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/coding/paas/v4/chat/completions",
		200, "application/json", "",
		[]byte(`{"code":1113,"msg":"rate limited"}`),
	)
	if !res.IsEnvelope {
		t.Fatal("应识别为信封")
	}
	if res.Code != 1113 {
		t.Errorf("code 应为 1113，实际 %d", res.Code)
	}
	if res.Status != 429 {
		t.Errorf("状态码应为 429，实际 %d", res.Status)
	}
	if res.Message != "rate limited" {
		t.Errorf("msg 不对: %q", res.Message)
	}
}

// code 0 不是信封（表示成功）。
func TestInspectZhipuEnvelopeCodeZero(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "",
		[]byte(`{"code":0,"data":"ok"}`),
	)
	if res.IsEnvelope {
		t.Error("code 0 不该判信封")
	}
}

// 非 2xx 不处理。
func TestInspectZhipuEnvelopeNon2xx(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 401, "application/json", "",
		[]byte(`{"code":1000}`),
	)
	if res.IsEnvelope {
		t.Error("非 2xx 不该判信封")
	}
}

// SSE 不处理。
func TestInspectZhipuEnvelopeSSE(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "text/event-stream", "",
		[]byte(`{"code":1113}`),
	)
	if res.IsEnvelope {
		t.Error("SSE 不该判信封")
	}
}

// 非 identity 编码不处理。
func TestInspectZhipuEnvelopeEncoding(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "gzip",
		[]byte(`{"code":1113}`),
	)
	if res.IsEnvelope {
		t.Error("gzip 编码不该判信封")
	}
	// identity 要处理
	res = InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "identity",
		[]byte(`{"code":1113}`),
	)
	if !res.IsEnvelope {
		t.Error("identity 应判信封")
	}
}

// 非白名单 URL 不处理。
func TestInspectZhipuEnvelopeWrongURL(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://evil.com/api/v1", 200, "application/json", "",
		[]byte(`{"code":1113}`),
	)
	if res.IsEnvelope {
		t.Error("非白名单 URL 不该判信封")
	}
}

// 字符串形式的 code 也要识别。
func TestInspectZhipuEnvelopeStringCode(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "",
		[]byte(`{"code":"1113"}`),
	)
	if !res.IsEnvelope || res.Code != 1113 {
		t.Errorf("应识别字符串 code，实际 %+v", res)
	}
	// 非数字字符串不认
	res = InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "",
		[]byte(`{"code":"abc"}`),
	)
	if res.IsEnvelope {
		t.Error("非数字 code 不该判信封")
	}
}

// 缺 code 字段不处理。
func TestInspectZhipuEnvelopeNoCode(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "",
		[]byte(`{"data":"normal response"}`),
	)
	if res.IsEnvelope {
		t.Error("缺 code 不该判信封")
	}
}

// 非 JSON 不处理。
func TestInspectZhipuEnvelopeNotJSON(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "",
		[]byte(`<html>error</html>`),
	)
	if res.IsEnvelope {
		t.Error("非 JSON 不该判信封")
	}
}

// 超长正文不处理。
func TestInspectZhipuEnvelopeTooLarge(t *testing.T) {
	big := make([]byte, zhipuEnvelopeLimit+1)
	for i := range big {
		big[i] = 'x'
	}
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "", big,
	)
	if res.IsEnvelope {
		t.Error("超长正文不该判信封")
	}
}

// message 字段也认。
func TestInspectZhipuEnvelopeMessageField(t *testing.T) {
	res := InspectZhipuEnvelope(
		"https://open.bigmodel.cn/api/v1", 200, "application/json", "",
		[]byte(`{"code":1000,"message":"auth failed"}`),
	)
	if !res.IsEnvelope || res.Message != "auth failed" {
		t.Errorf("应读 message 字段，实际 %+v", res)
	}
}
