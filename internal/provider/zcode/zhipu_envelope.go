package zcode

import (
	"encoding/json"
	"net/url"
	"strings"
)

// 智谱平台拒答信封的归一。
//
// 移植自上游 ZhipuEnvelope.java。
//
// 背景：智谱的 coding 端点有一个很坑的行为 ——
// **HTTP 200 但正文里是一个拒答信封**，真正的错误码在 body 的 code 字段里：
//
//	{"code": 1113, "msg": "..."}
//
// 如果不识别，网关会把它当成正常响应，把这段 JSON 当正文吐给客户端。
// 更糟的是：code 1113 其实是限流，code 1000-1005 是凭据失效 ——
// 不归一的话账号池永远不知道要换号。
//
// 所以这里做两件事：
//  1. 判断这个响应是否是「200 的拒答信封」（只认智谱的 coding 路径）；
//  2. 把业务码映射成 HTTP 状态码，让上层按正常失败流程处理。

// zhipuEnvelopeLimit 是信封正文的大小上限。
const zhipuEnvelopeLimit = 64 * 1024

// zhipuFieldLimit 是单个字段的长度上限。
const zhipuFieldLimit = 4096

// ZhipuCodeStatus 把智谱的业务码映射成 HTTP 状态码。
//
// 映射表（照抄上游）：
//
//	1000-1005     → 401  凭据失效
//	1113          → 429  限流
//	1302-1399     → 429  限流
//	1220          → 403  权限不足
//	3012          → 405  账号级限制
//	1210-1229     → 400  请求参数问题
//	1261 / 1301   → 400  请求参数问题
//	其它          → 502  上游故障
func ZhipuCodeStatus(code int) int {
	switch {
	case code >= 1000 && code <= 1005:
		return 401
	case code == 1113 || (code >= 1302 && code <= 1399):
		return 429
	case code == 1220:
		return 403
	case code == 3012:
		return 405
	case (code >= 1210 && code <= 1229) || code == 1261 || code == 1301:
		return 400
	}
	return 502
}

// IsZhipuCodingEndpoint 判断 URL 是否是智谱的 coding 端点。
//
// 只认 open.bigmodel.cn 和 api.z.ai 的特定路径 ——
// 别的域名即使返回同样的 JSON 也不能当信封处理。
func IsZhipuCodingEndpoint(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Port() != "" && u.Port() != "443" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "open.bigmodel.cn" && host != "api.z.ai" {
		return false
	}
	switch u.EscapedPath() {
	case "/api/v1", "/api/v1/responses", "/api/monitor",
		"/api/anthropic/v1/messages",
		"/api/coding/paas/v4/messages",
		"/api/coding/paas/v4/chat/completions":
		return true
	}
	return strings.HasPrefix(u.EscapedPath(), "/api/monitor/")
}

// ZhipuEnvelopeResult 是一次信封检查的结果。
type ZhipuEnvelopeResult struct {
	// IsEnvelope 为 true 表示这确实是智谱的拒答信封。
	IsEnvelope bool
	// Code 是业务码。
	Code int
	// Message 是上游给的说明（已截断）。
	Message string
	// Status 是映射出的 HTTP 状态码。
	Status int
}

// InspectZhipuEnvelope 检查一个响应是否是智谱的拒答信封。
//
// 判据（照抄上游）：
//   - 状态码必须 2xx（信封藏在成功响应里）
//   - Content-Type 含 json 且不含 event-stream
//   - Content-Encoding 必须是 identity 或空
//   - URL 必须在智谱 coding 白名单
//   - 正文是 JSON 对象且 code 是非零数字
func InspectZhipuEnvelope(rawURL string, status int, contentType, contentEncoding string, body []byte) *ZhipuEnvelopeResult {
	none := &ZhipuEnvelopeResult{}

	// 只处理 2xx
	if status < 200 || status >= 300 {
		return none
	}
	ct := strings.ToLower(contentType)
	if ct == "" || !strings.Contains(ct, "json") || strings.Contains(ct, "event-stream") {
		return none
	}
	if ce := strings.TrimSpace(contentEncoding); ce != "" && !strings.EqualFold(ce, "identity") {
		return none
	}
	if !IsZhipuCodingEndpoint(rawURL) {
		return none
	}
	if len(body) == 0 || len(body) > zhipuEnvelopeLimit {
		return none
	}

	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return none
	}
	raw, has := doc["code"]
	if !has {
		return none
	}
	var code int
	switch x := raw.(type) {
	case float64:
		code = int(x)
	case string:
		// 有些响应把 code 写成字符串
		n := 0
		for i := 0; i < len(x); i++ {
			if x[i] < '0' || x[i] > '9' {
				return none
			}
			n = n*10 + int(x[i]-'0')
		}
		code = n
	default:
		return none
	}
	// code 0 表示成功，不是信封
	if code == 0 {
		return none
	}

	msg, _ := doc["msg"].(string)
	if msg == "" {
		msg, _ = doc["message"].(string)
	}
	if len(msg) > zhipuFieldLimit {
		msg = msg[:zhipuFieldLimit]
	}

	return &ZhipuEnvelopeResult{
		IsEnvelope: true,
		Code:       code,
		Message:    msg,
		Status:     ZhipuCodeStatus(code),
	}
}
