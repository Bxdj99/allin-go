package qoder

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Qoder 失败的分类。
//
// 移植自上游 QoderFailurePolicy.java，逐条对齐 opencode-qoder-auth 的 failure()。
//
// 分类顺序极其关键（照抄上游，顺序错了诊断就错）：
//
//  1. 状态码不在 400~599 → 502
//  2. **队列状态最先读**（code 10605 或 isQueued / serviceAvailable=false）
//     → 503 + 队列给的等待时间。
//     队列要排在所有 code 之前：一个带 quota 码的 403 如果其实是队列，
//     就该「稍后重试」而不是「休掉账号」。
//  3. 配额码 → 429
//  4. 请求码 → 400
//  5. max_tokens 范围拒绝 → 400（不管状态码，只看正文）
//  6. 上游失败标记 → 502
//  7. 只有到这一步，401/403 才算登录失效
//  8. 429 或正文含 quota → 429
//  9. 其余保持原状态码
//
// 关键：**lapsed（登录失效）只由第 7 步置位**。
// 别的分支即使看到 105 这类码，只要状态不是 401/403，就不能置 lapsed ——
// 否则会白白花掉一个 refresh token。

// Qoder 的错误码分组。
var (
	// quotaCodes 是配额类错误码。
	quotaCodes = map[string]bool{
		"110": true, "112": true, "113": true, "114": true, "115": true,
		"116": true, "117": true, "118": true, "119": true, "122": true,
	}
	// requestCodes 是请求类错误码。
	requestCodes = map[string]bool{
		"406": true, "416": true, "430": true,
		"80411": true, "80412": true,
		"100400": true, "100401": true, "100403": true,
	}
	// queuedCode 是「模型队列忙」的错误码。
	//
	// 上游注释：这是「现在忙」，绝不是登录失效。
	queuedCode = "10605"
)

// 常量。
const (
	// ReloginGap 是重新登录的最小间隔。
	//
	// 本进程刚续期过的登录态，Qoder 再拒时不该立刻再刷 ——
	// 否则每个请求都会花掉一个 refresh token。
	ReloginGap = 5 * 60 * 1000 // 毫秒
	// MaxErrorBytes 是错误正文上限。
	MaxErrorBytes = 16384
	// FailureDefaultMaxTokens 是失败分类里用的默认输出上限。
	FailureDefaultMaxTokens = 32000
)

// rangeRe 匹配 max_tokens 范围拒绝。
var rangeRe = regexp.MustCompile(`(?i)\brange of max_tokens should be \[\s*(\d+)\s*,\s*(\d+)\s*\]`)

// vendorFailedRe 匹配「模型背后的厂商失败」。
var vendorFailedRe = regexp.MustCompile(`(?i)\berror in upstream response\b`)

// FailureResult 是一次分类结果。
type FailureResult struct {
	// Error 是给用户看的说明（自有文案，不含上游原文）。
	Error string `json:"error"`
	// Status 是归一后的状态码。
	Status int `json:"status"`
	// UpstreamStatus 是上游原始状态码。
	UpstreamStatus int `json:"upstream_status"`
	// QoderCode 是识别到的业务码。
	QoderCode string `json:"qoder_code"`
	// ErrorKind 是分类：queue / quota / request / upstream / auth。
	ErrorKind string `json:"error_kind"`
	// Lapsed 表示登录已失效（只有 auth 分支会置 true）。
	Lapsed bool `json:"lapsed"`
	// RetryAfter 是建议的重试等待秒数（队列分支才有）。
	RetryAfter int `json:"retry_after,omitempty"`
	// MaxTokensCap 是上游声明的输出上限（范围拒绝时才有）。
	MaxTokensCap int `json:"max_tokens_cap,omitempty"`
}

// ClassifyQoderFailure 把 Qoder 的错误响应归类。
func ClassifyQoderFailure(upstreamStatus int, body string) *FailureResult {
	answered := upstreamStatus
	if answered < 400 || answered > 599 {
		answered = 502
	}

	raw := strings.TrimSpace(body)
	root := qoderObject(raw)
	answer := root

	// 上游做的一次「解包」：外层没有 code（或是 401/403），
	// 且 message 本身是 JSON 且其 code 是队列码 —— 那个内层才是真答案。
	// 别的什么都不解包，避免把不该认的 code 认出来。
	if root != nil {
		outer := qoderCode(root)
		if outer == "" || outer == "401" || outer == "403" {
			if msg, ok := root["message"].(string); ok {
				inner := qoderObject(strings.TrimSpace(msg))
				if inner != nil && inner["code"] != nil &&
					qoderCodeString(inner["code"]) == queuedCode {
					answer = inner
				}
			}
		}
	}

	found := ""
	if answer != nil {
		found = qoderCode(answer)
	}

	// 正文措辞：msg 初始是整段正文，只有 message 字段为真时才替换。
	// 这样 {"error":{"message":"Error in upstream response"}} 这类
	// 消息在下一层的也能被后面的范围/厂商测试看到。
	said := raw
	var queue map[string]any
	if answer != nil {
		if msg := answer["message"]; jsTruthy(msg) {
			said = jsString(msg)
		}
		// details 可能是对象，也可能是对象的 JSON 字符串。
		// 字符串解析失败时上游会抛异常并放弃后续读取 —— 这里用 aborted 模拟。
		details := answer["details"]
		var detailObject map[string]any
		aborted := false
		if s, ok := details.(string); ok {
			detailObject = qoderObject(strings.TrimSpace(s))
			aborted = detailObject == nil
		} else if obj, ok := details.(map[string]any); ok {
			detailObject = obj
		}
		if detailObject != nil {
			if de, ok := detailObject["error"].(map[string]any); ok {
				if dm := de["message"]; jsTruthy(dm) {
					said = said + ": " + jsString(dm)
				}
			}
		}
		if !aborted {
			queue = queueState(answer)
		}
	}

	// 队列要排在所有 code 之前读。
	queued := found == queuedCode
	if !queued && queue != nil {
		if b, ok := queue["isQueued"].(bool); ok && b {
			queued = true
		}
		if v, has := queue["serviceAvailable"]; has {
			if b, ok := v.(bool); ok && !b {
				queued = true
			}
		}
	}

	// 范围与厂商标记都只看正文措辞，不管状态码。
	rangeMatch := rangeRe.FindStringSubmatch(said)
	rangeFailure := rangeMatch != nil
	vendorFailure := !rangeFailure && vendorFailedRe.MatchString(said)

	var status int
	var kind, message string
	retry := 0
	lapsed := false

	switch {
	case queued:
		status = 503
		kind = "queue"
		message = "Qoder 已把请求排队，请稍后重试"
		n := 0.0
		if queue != nil {
			if v, ok := queue["retryAfterSeconds"].(float64); ok {
				n = v
			}
		}
		if n <= 0 {
			retry = 30
		} else {
			retry = int(n)
			if float64(retry) < n {
				retry++ // 向上取整
			}
			if retry > 3600 {
				retry = 3600
			}
		}
	case quotaCodes[found]:
		status = 429
		kind = "quota"
		message = "Qoder 用量已达上限"
	case requestCodes[found]:
		status = 400
		kind = "request"
		message = "Qoder 拒绝了该请求"
	case rangeFailure:
		status = 400
		kind = "request"
		message = "Qoder 拒绝了请求的 max_tokens"
	case vendorFailure:
		status = 502
		kind = "upstream"
		message = "Qoder 上游厂商失败"
	case answered == 401 || answered == 403:
		// 登录失效只由这一步置位。
		status = 401
		kind = "auth"
		message = "Qoder 登录已失效"
		lapsed = true
	case answered == 429 || strings.Contains(strings.ToLower(said), "quota"):
		status = 429
		kind = "quota"
		message = "Qoder 用量已达上限"
	default:
		status = answered
		kind = "upstream"
		message = "Qoder 请求失败"
	}

	out := &FailureResult{
		Error: message, Status: status, UpstreamStatus: upstreamStatus,
		QoderCode: found, ErrorKind: kind, Lapsed: lapsed,
	}
	if retry > 0 {
		out.RetryAfter = retry
	}
	if rangeFailure {
		if cap, ok := parseRangeCap(said); ok {
			out.MaxTokensCap = cap
		}
	}
	return out
}

// parseRangeCap 从范围拒绝里取上限。
func parseRangeCap(body string) (int, bool) {
	m := rangeRe.FindStringSubmatch(body)
	if m == nil {
		return 0, false
	}
	lo, err1 := strconv.Atoi(m[1])
	hi, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return 0, false
	}
	// 范围必须合法：下界 > 0、上界 >= 下界
	if lo <= 0 || hi < lo {
		return 0, false
	}
	return hi, true
}

// RangeCap 只从正文里取输出上限。
func RangeCap(body string) int {
	if body == "" || len(body) > MaxErrorBytes {
		return 0
	}
	cap, ok := parseRangeCap(body)
	if !ok {
		return 0
	}
	return cap
}

// LapsedFailure 判断是否该判登录失效。
//
// 只有 401 且不是队列/配额/请求码时才算。
func LapsedFailure(status int, code int) bool {
	if status != 401 {
		return false
	}
	c := ""
	if code > 0 {
		c = strconv.Itoa(code)
	}
	return c != queuedCode && !quotaCodes[c] && !requestCodes[c]
}

// qoderObject 把字符串解析成对象，失败返回 nil。
func qoderObject(s string) map[string]any {
	if s == "" || len(s) > MaxErrorBytes {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil
	}
	return out
}

// qoderCode 取错误码字符串。
func qoderCode(o map[string]any) string {
	if o == nil {
		return ""
	}
	if e, ok := o["error"].(map[string]any); ok {
		if c, ok := e["code"]; ok {
			if s := qoderCodeString(c); s != "" {
				return s
			}
		}
	}
	if c, ok := o["code"]; ok {
		return qoderCodeString(c)
	}
	return ""
}

// qoderCodeString 把 code 值转成字符串。
func qoderCodeString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}

// queueState 读队列状态。
func queueState(answer map[string]any) map[string]any {
	if answer == nil {
		return nil
	}
	// 队列状态可能在顶层，也可能在 details 里
	if v, ok := answer["queue"].(map[string]any); ok {
		return v
	}
	if d, ok := answer["details"].(map[string]any); ok {
		if v, ok := d["queue"].(map[string]any); ok {
			return v
		}
	}
	// 也可能直接平铺在 answer 上
	if _, has := answer["isQueued"]; has {
		return answer
	}
	if _, has := answer["serviceAvailable"]; has {
		return answer
	}
	if _, has := answer["retryAfterSeconds"]; has {
		return answer
	}
	return nil
}

// jsTruthy 模拟 JavaScript 的真值判断。
func jsTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}

// jsString 模拟 JavaScript 的字符串转换。
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	}
	b, _ := json.Marshal(v)
	return string(b)
}
