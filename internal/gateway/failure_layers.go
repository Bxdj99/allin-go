package gateway

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
)

// 失败的「层」与「类」。
//
// 移植自上游 FailureLayers.java。
//
// 分工（上游原话）：
//   - 路由层（provider/pool.go 的 Fail）只回答「要不要换账号、能不能重放」；
//   - 本文件只回答「哪一层坏了、还影不影响推理、换别的模型还行不行、该怎么办」，
//     喂给面板和诊断接口。
//   两者之间只有 FromUpstream 一条单向映射，避免出现两套互相漂移的词表。
//
// 一条硬规则（上游原话）：**不把不同原因折叠成一句「查询失败」**。
// 缺省是 unknown，不能是「连接超时或未配置有效 Key」这类伪确定结论 ——
// 把未知写成确定，用户会去换本来没坏的密钥。

// FailureLayer 是状态分层。
//
// 前五层是供应商自己的；Network 是本机到上游这一跳，
// 单独列出来正是为了不把本机网络问题算到账号头上。
type FailureLayer string

const (
	LayerLogin     FailureLayer = "login"
	LayerActivity  FailureLayer = "activity"
	LayerBalance   FailureLayer = "balance"
	LayerCatalog   FailureLayer = "catalog"
	LayerInference FailureLayer = "inference"
	LayerNetwork   FailureLayer = "network"
	LayerNone      FailureLayer = "none"
)

// FailureKind 是失败分类。
//
// 粒度只到「查出来的原因不同、处置不同」，不再往下拆。
type FailureKind string

const (
	FailDNS              FailureKind = "dns"
	FailTLS              FailureKind = "tls"
	FailTimeout          FailureKind = "timeout"
	FailRefused          FailureKind = "refused"
	FailNetwork          FailureKind = "network"
	FailAuth             FailureKind = "auth"
	FailRestricted       FailureKind = "restricted"
	FailNotFound         FailureKind = "not_found"
	FailMethodNotAllowed FailureKind = "method_not_allowed"
	FailRate             FailureKind = "rate"
	FailQuota            FailureKind = "quota"
	FailBusiness         FailureKind = "business"
	FailSchema           FailureKind = "schema"
	FailEmptyReply       FailureKind = "empty_reply"
	FailUnread           FailureKind = "unread"
	FailUnknownExecution FailureKind = "unknown_execution"
	FailLocalRejection   FailureKind = "local_rejection"
	FailCooldown         FailureKind = "cooldown"
	FailNoCandidate      FailureKind = "no_candidate"
	FailOther            FailureKind = "other"
	FailNone             FailureKind = "none"
)

// TransportFailureKind 把传输层错误判成具体的类。
//
// 未知错误返回 other，nil 返回 none。
func TransportFailureKind(err error) FailureKind {
	if err == nil {
		return FailNone
	}
	// 逐层剥 cause，最多 8 层（对齐上游）
	cur := err
	for depth := 0; cur != nil && depth < 8; depth++ {
		var dnsErr *net.DNSError
		if errors.As(cur, &dnsErr) {
			return FailDNS
		}
		var tlsErr *tls.RecordHeaderError
		if errors.As(cur, &tlsErr) {
			return FailTLS
		}
		var certErr *tls.CertificateVerificationError
		if errors.As(cur, &certErr) {
			return FailTLS
		}
		var netErr net.Error
		if errors.As(cur, &netErr) && netErr.Timeout() {
			return FailTimeout
		}
		var opErr *net.OpError
		if errors.As(cur, &opErr) {
			if opErr.Op == "dial" {
				return FailRefused
			}
			return FailNetwork
		}
		// 字符串兜底：Go 的 TLS 错误没有统一类型
		msg := strings.ToLower(cur.Error())
		switch {
		case strings.Contains(msg, "certificate") || strings.Contains(msg, "tls:"):
			return FailTLS
		case strings.Contains(msg, "no such host"):
			return FailDNS
		case strings.Contains(msg, "connection refused"):
			return FailRefused
		case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
			return FailTimeout
		case strings.Contains(msg, "network is unreachable") || strings.Contains(msg, "no route to host"):
			return FailNetwork
		}
		next := errors.Unwrap(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return FailOther
}

// HTTPFailureKind 只按 HTTP 状态判类，不看正文。
func HTTPFailureKind(status int) FailureKind {
	switch status {
	case 401:
		return FailAuth
	case 403:
		return FailRestricted
	case 404:
		return FailNotFound
	case 405:
		return FailMethodNotAllowed
	case 429:
		return FailRate
	case 402:
		return FailQuota
	}
	return FailOther
}

// ResponseFailureKind 结合状态码与正文判断失败类。
//
// 结构化错误码优先；429 保持既有 rate 契约。
func ResponseFailureKind(status int, body string) FailureKind {
	if status <= 0 {
		return FailOther
	}
	if status == 429 {
		return FailRate
	}
	text := strings.ToLower(body)

	var doc map[string]any
	hasError := false
	if err := json.Unmarshal([]byte(body), &doc); err == nil {
		// error.code 优先，其次顶层 code
		var code any
		if e, ok := doc["error"].(map[string]any); ok {
			code = e["code"]
		}
		if code == nil {
			code = doc["code"]
		}
		if code != nil {
			c := strings.ToLower(strings.TrimSpace(toString(code)))
			switch c {
			case "insufficient_quota", "quota_exceeded", "insufficient_balance", "insufficient_credits":
				return FailQuota
			case "model_not_found", "11102":
				return FailNotFound
			case "rate_limit_exceeded":
				return FailRate
			case "invalid_api_key", "authentication_error":
				return FailAuth
			case "", "0", "200", "ok", "success":
				// 不算错误码
			default:
				if k := HTTPFailureKind(status); k != FailOther {
					return k
				}
				return FailBusiness
			}
		}
		if v, ok := doc["error"]; ok && v != nil {
			if b, isBool := v.(bool); !isBool || b {
				hasError = true
			}
		}
		if b, ok := doc["success"].(bool); ok && !b {
			hasError = true
		}
		if b, ok := doc["ok"].(bool); ok && !b {
			hasError = true
		}
		if data, ok := doc["data"].(map[string]any); ok {
			if v, ok := data["error"]; ok && v != nil {
				hasError = true
			}
			if b, ok := data["success"].(bool); ok && !b {
				hasError = true
			}
		}
	}

	k := HTTPFailureKind(status)
	// 400/404 时按正文判「模型不存在」——这类错误换模型能解决，
	// 归到 not_found 才能给出正确建议
	if status == 400 || status == 404 {
		for _, needle := range []string{
			"model not found", "model_not_found", "unknown model", "invalid model",
			"no such model", "model not exist", "service info not found", "model unavailable",
			"模型不存在", "模型不可用", "不支持该模型", "请切换模型",
		} {
			if strings.Contains(text, needle) {
				return FailNotFound
			}
		}
	}
	if k == FailOther {
		for _, needle := range []string{
			"insufficient_quota", "exceed quota", "insufficient balance", "insufficient credits",
		} {
			if strings.Contains(text, needle) {
				return FailQuota
			}
		}
	}
	if hasError && k == FailOther {
		return FailBusiness
	}
	return k
}

// LayerOf 返回某个失败类属于哪一层。
//
// 传输层四类统一归 Network，不算供应商的账。
func LayerOf(k FailureKind) FailureLayer {
	switch k {
	case FailAuth, FailRestricted:
		return LayerLogin
	case FailQuota:
		return LayerBalance
	case FailNotFound:
		return LayerCatalog
	case FailRate, FailBusiness, FailSchema, FailEmptyReply:
		return LayerInference
	case FailDNS, FailTLS, FailTimeout, FailRefused, FailNetwork:
		return LayerNetwork
	case FailNone:
		return LayerNone
	}
	return LayerNone
}

// LayerLabel 是层的中文名。
func LayerLabel(l FailureLayer) string {
	switch l {
	case LayerLogin:
		return "登录"
	case LayerActivity:
		return "活动"
	case LayerBalance:
		return "余额"
	case LayerCatalog:
		return "模型目录"
	case LayerInference:
		return "推理"
	case LayerNetwork:
		return "本机网络"
	}
	return "未知"
}

// FailureKindLabel 是失败类的中文名。
func FailureKindLabel(k FailureKind) string {
	switch k {
	case FailDNS:
		return "DNS 解析失败"
	case FailTLS:
		return "TLS 握手失败"
	case FailTimeout:
		return "请求超时"
	case FailRefused:
		return "连接被拒绝"
	case FailNetwork:
		return "网络不可达"
	case FailAuth:
		return "凭据失效"
	case FailRestricted:
		return "被上游限制"
	case FailNotFound:
		return "模型不存在"
	case FailMethodNotAllowed:
		return "请求方式不被支持"
	case FailRate:
		return "频率限制"
	case FailQuota:
		return "额度不足"
	case FailBusiness:
		return "上游业务拒绝"
	case FailSchema:
		return "响应结构不符"
	case FailEmptyReply:
		return "上游返回空"
	case FailUnread:
		return "响应读不懂"
	case FailUnknownExecution:
		return "结果未知"
	case FailLocalRejection:
		return "本地拒绝"
	case FailCooldown:
		return "冷却中"
	case FailNoCandidate:
		return "没有可用账号"
	case FailNone:
		return "正常"
	}
	return "未知错误"
}

// FailureAdvice 给出处置建议。
//
// 铁律：不确定的就说「未知」，不要编一个看起来确定的结论。
func FailureAdvice(k FailureKind) string {
	switch k {
	case FailDNS:
		return "本机解析不了上游域名，检查 DNS 或网络。与账号无关。"
	case FailTLS:
		return "TLS 握手失败，多为网络中间层拦截或系统时间不对。与账号无关。"
	case FailTimeout:
		return "请求超时，可能上游慢或网络抖动。稍后重试。"
	case FailRefused:
		return "连接被拒绝，上游可能临时不可达。与账号无关。"
	case FailNetwork:
		return "网络不可达，检查本机联网状态。与账号无关。"
	case FailAuth:
		return "凭据失效，需要重新登录这个账号。"
	case FailRestricted:
		return "被上游限制（风控或权限不足），确认账号状态或联系上游。"
	case FailNotFound:
		return "模型不存在或当前账号无权限，换一个模型试试。"
	case FailMethodNotAllowed:
		return "请求方式不被支持，可能是接口变更。"
	case FailRate:
		return "触发频率限制，等一会儿再试，或增加账号分摊。"
	case FailQuota:
		return "额度不足，充值、等周期重置，或换一个余额充足的账号。"
	case FailBusiness:
		return "上游业务层拒绝，看具体报错信息。"
	case FailSchema:
		return "上游返回结构不符预期，可能是接口变更。"
	case FailEmptyReply:
		return "上游返回空内容，重试通常能好。"
	case FailUnknownExecution:
		return "结果未知（请求可能已发出），先确认再重放，避免重复扣费。"
	case FailNoCandidate:
		return "没有可用账号，补充账号或调低保底门槛。"
	case FailNone:
		return ""
	}
	return "原因未知，需要看原始报错。"
}

// DescribeFailure 把失败信息写进 map，供面板与诊断接口使用。
func DescribeFailure(into map[string]any, k FailureKind) {
	if into == nil {
		return
	}
	l := LayerOf(k)
	into["errorKind"] = string(k)
	into["errorLayer"] = string(l)
	into["errorLabel"] = FailureKindLabel(k)
	into["layerLabel"] = LayerLabel(l)
	into["advice"] = FailureAdvice(k)
	// 上游明确：这两项恒为 null —— 从单个失败无法断定「是否影响推理」
	// 或「换模型是否可行」，编一个布尔值就是在骗人。
	into["affectsInference"] = nil
	into["canTryOtherModel"] = nil
}

// toString 把 JSON 值转成字符串。
func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		// 避免 11102 变成 11102.000000
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	return ""
}
