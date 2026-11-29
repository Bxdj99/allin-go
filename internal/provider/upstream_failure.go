package provider

import (
	"encoding/json"
	"strings"
)

// 上游失败的分类（路由层）。
//
// 移植自上游 UpstreamFailure.java。
//
// 与 gateway/failure_layers.go 的分工：
//   - 这里回答「要不要换账号、能不能重放」（参与路由与冷却）；
//   - FailureLayers 回答「哪一层坏了、该怎么办」（只用于展示）。
//
// 核心区分（上游注释原话）：
// **「被拒绝」与「发出后结果未知」是两件事。**
//   - 被拒绝：上游明确没处理，可以安全换号重试；
//   - 结果未知：请求可能已经执行，重放可能重复扣费。
//
// 这张表决定了 fallback（要不要换号）和 sameCredentialReplay
// （能不能用同一凭据重发）。

// FailureCategory 是路由层的失败类别。
type FailureCategory string

const (
	// CatRate 是限流。
	CatRate FailureCategory = "rate"
	// CatAccountThroughput 是账号级吞吐限制。
	CatAccountThroughput FailureCategory = "account_throughput"
	// CatQuota 是额度耗尽。
	CatQuota FailureCategory = "quota"
	// CatAuth 是凭据失效。
	CatAuth FailureCategory = "auth"
	// CatRequest 是请求本身有问题。
	CatRequest FailureCategory = "request"
	// CatOverload 是上游过载。
	CatOverload FailureCategory = "overload"
	// CatNetwork 是网络层失败（肯定没发出去）。
	CatNetwork FailureCategory = "network"
	// CatProxy 是代理认证失败。
	CatProxy FailureCategory = "proxy"
	// CatUnknownExecution 是「可能已执行」。
	CatUnknownExecution FailureCategory = "unknown_execution"
	// CatOther 是其它。
	CatOther FailureCategory = "other"
)

// UpstreamFailureInfo 是一次分类的结果。
type UpstreamFailureInfo struct {
	Kind FailureCategory
	Code string
	// Fallback 表示可以换下一个账号。
	Fallback bool
	// SameCredentialReplay 表示可以用同一凭据重发。
	// 只有「上游明确拒绝」才允许；结果未知一律 false。
	SameCredentialReplay bool
}

// ClassifyUpstreamFailure 把一次上游失败归类。
//
// sent 表示请求是否已经发出（决定「网络失败」还是「结果未知」）。
// business 表示这是业务层拒绝（上游 200 但内容是拒答）。
func ClassifyUpstreamFailure(providerID string, status int, body string, sent, business bool) *UpstreamFailureInfo {
	// code 提取必须在所有分支之前 —— business 分支也要带回 code
	code := ""
	text := strings.ToLower(body)
	if body != "" {
		var doc map[string]any
		if json.Unmarshal([]byte(body), &doc) == nil {
			if e, ok := doc["error"].(map[string]any); ok {
				code = codeString(e["code"])
			}
			if code == "" {
				code = codeString(doc["code"])
			}
		}
	}

	// 业务层拒绝：上游处理了但拒绝，结果未知
	if business {
		return &UpstreamFailureInfo{Kind: CatUnknownExecution, Code: code}
	}
	// 状态码 <= 0 说明没收到响应
	if status <= 0 {
		k := CatNetwork
		if sent {
			// 已经发了但没收到响应 —— 可能已执行
			k = CatUnknownExecution
		}
		return &UpstreamFailureInfo{Kind: k, Code: code}
	}
	// 代理认证
	if status == 407 {
		return &UpstreamFailureInfo{Kind: CatProxy, Code: code}
	}
	// 小浣熊的账号级吞吐限制：特判，可以换号但不能同凭据重发
	if providerID == "raccoon" && code == "user_model_rate_limited" {
		return &UpstreamFailureInfo{Kind: CatAccountThroughput, Code: code, Fallback: true}
	}
	// 额度耗尽：可换号
	if strings.Contains(text, "insufficient_quota") ||
		strings.Contains(text, "balance") ||
		strings.Contains(text, "credit") ||
		status == 402 {
		return &UpstreamFailureInfo{Kind: CatQuota, Code: code, Fallback: true}
	}
	// 凭据失效：可换号
	if status == 401 || status == 403 {
		return &UpstreamFailureInfo{Kind: CatAuth, Code: code, Fallback: true}
	}
	// 请求问题：换号也没用（请求本身不对）
	if status == 400 || status == 413 || status == 422 {
		return &UpstreamFailureInfo{Kind: CatRequest, Code: code}
	}
	// 限流：可换号
	if status == 429 {
		return &UpstreamFailureInfo{Kind: CatRate, Code: code, Fallback: true}
	}
	// 上游过载：不换号（换号也是同一个上游）
	if status == 503 || status == 502 {
		return &UpstreamFailureInfo{Kind: CatOverload, Code: code}
	}
	return &UpstreamFailureInfo{Kind: CatOther, Code: code}
}

// codeString 把错误码取成字符串（兼容数字与字符串）。
func codeString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return itoa64(int64(x))
		}
		return ""
	}
	return ""
}

// ShouldFallback 判断是否该换下一个账号。
func ShouldFallback(info *UpstreamFailureInfo) bool {
	return info != nil && info.Fallback
}

// ShouldReplaySameCredential 判断是否能用同一凭据重发。
//
// 铁律：结果未知一律不许重发。
func ShouldReplaySameCredential(info *UpstreamFailureInfo) bool {
	return info != nil && info.SameCredentialReplay
}

// ChatToolCompletion 校验流式工具调用的完整性。
//
// 移植自上游 ChatToolCompletion.java。
//
// 问题：上游流式返回工具调用时，name 可能分片到达、也可能压根没给。
// 如果 finish_reason 是 tool_calls 但某个调用没有 name，
// 客户端会拿到一个无法执行的工具调用。
//
// 所以这里累积每个 index 是否见过非空 name，
// 结束时校验：要么没有 tool_calls，要么所有调用都有 name。

// IncompleteToolCallError 是工具调用不完整时的错误说明。
const IncompleteToolCallError = "上游工具调用不完整：缺少函数名或工具列表"

// ToolCompletionTracker 跟踪工具调用的完整性。
type ToolCompletionTracker struct {
	// named 记录每个 index 是否见过 name。
	named map[int]bool
}

// NewToolCompletionTracker 创建一个跟踪器。
func NewToolCompletionTracker() *ToolCompletionTracker {
	return &ToolCompletionTracker{named: map[int]bool{}}
}

// Observe 观察一批工具调用分片。
//
// 返回 false 表示数据形状不对（分片不是对象、或超过 1024 个索引）。
func (t *ToolCompletionTracker) Observe(calls []any) bool {
	if t == nil {
		return false
	}
	for i, cit := range calls {
		call, ok := cit.(map[string]any)
		if !ok {
			return false
		}
		index := i
		if v, ok := call["index"].(float64); ok {
			index = int(v)
		}
		// 索引太多了，拒绝（防内存膨胀）
		if len(t.named) >= 1024 {
			if _, exists := t.named[index]; !exists {
				return false
			}
		}
		hasName := false
		if fn, ok := call["function"].(map[string]any); ok {
			if s, ok := fn["name"].(string); ok && strings.TrimSpace(s) != "" {
				hasName = true
			}
		}
		// 一旦见过 name，后续分片没有 name 也算完整
		t.named[index] = hasName || t.named[index]
	}
	return true
}

// Valid 检查是否完整。
//
// finish 是 finish_reason 的值。
func (t *ToolCompletionTracker) Valid(finish string) bool {
	if t == nil {
		return true
	}
	// finish=tool_calls 时至少要有一次工具调用
	if finish == "tool_calls" && len(t.named) == 0 {
		return false
	}
	// 任何索引缺 name 都算不完整
	for _, has := range t.named {
		if !has {
			return false
		}
	}
	return true
}

// MergeIdentity 合并分片的 id / name。
//
// 上游把 id 或 name 分片发过来时，相同片段不重复拼接，
// 不同片段直接连接。
func MergeIdentity(current, fragment string) string {
	if current == fragment {
		return current
	}
	return current + fragment
}
