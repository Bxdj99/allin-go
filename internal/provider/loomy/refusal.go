package loomy

import (
	"encoding/json"
	"strings"
)

// Loomy 聊天拒答判定。
//
// 移植自上游 LoomyChatRefusal.java。
//
// 背景：Loomy 的 session 过期不会返回 HTTP 401，而是在**正常 200 的 JSON 体**
// 里给一个业务码。所以必须读正文才能判断「这次是真的回复」还是「登录失效了」。
//
// 判定顺序（照抄上游）：
//  1. 响应体超限或长度不符 → 不判（返回空码，当作正常响应继续走）
//  2. 正文不是严格 JSON → 不判
//  3. 正文里有 choices 字段 → 这是正常的聊天回复，不判
//  4. 否则取 code 字段，只认 020002 / 100002 为「登录已失效」
//
// 关键取舍：**只有确认的业务码才算过期**。
// 拿不到明确业务码时一律当正常响应处理，因为误判过期会让用户白重登。

// 聊天拒答的响应体上限。
const RefusalBodyLimit = 64 * 1024

// 表示「登录已失效」的业务码。
var expiredCodes = map[string]bool{
	"020002": true,
	"100002": true,
}

// IsJSONResponse 判断 Content-Type 是否是 JSON（且不是 SSE）。
func IsJSONResponse(contentType string) bool {
	if contentType == "" {
		return false
	}
	t := strings.ToLower(contentType)
	return strings.Contains(t, "json") && !strings.Contains(t, "event-stream")
}

// BusinessCode 从响应体里提取业务码。
//
// 返回空字符串表示「不构成拒答」或「读不懂」，调用方应按正常响应处理。
func BusinessCode(body []byte, expectedLength int64) string {
	if len(body) > RefusalBodyLimit {
		return ""
	}
	if expectedLength >= 0 && int64(len(body)) != expectedLength {
		return ""
	}
	text := string(body)
	var doc map[string]any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		return ""
	}
	// 有 choices 说明是正常的聊天回复
	if _, has := doc["choices"]; has {
		return ""
	}
	switch v := doc["code"].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		// 数字码：整数时按整数输出，避免 20002 变成 20002.000000
		if v == float64(int64(v)) {
			return itoa(int64(v))
		}
	}
	return ""
}

// RefusalExpired 判断业务码是否表示「登录已失效」。
func RefusalExpired(code string) bool {
	return expiredCodes[code]
}

// itoa 把整数转字符串。
func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
