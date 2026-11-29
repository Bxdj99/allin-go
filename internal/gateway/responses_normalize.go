package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Responses 协议请求的规范化与校验。
//
// 移植自上游 ResponsesBridge.normalize + hasUnknownFields。
//
// 背景：`/v1/responses` 是 OpenAI 的新协议，字段比 Chat 多得多。
// 如果直接把客户端请求透传给上游，遇到不认识的字段上游会 400，
// 但错误信息通常很含糊（"invalid request"），用户不知道是哪个字段。
//
// 上游的做法是：**先自己校验一遍**，不认识的字段直接剔除，
// 明显不合法的值给出明确错误。这样客户端拿到的是可读的报错。
//
// 关键取舍（照抄上游）：
//   - 未知字段**剔除**而不是报错 —— 新版本客户端可能带新字段，
//     剔除比拒绝更宽容；
//   - 显式 null 视为「未提供」，直接删掉；
//   - 有值的字段必须类型正确，否则明确报错；
//   - 某些字段（background=true、previous_response_id、conversation、prompt）
//     明确不支持，因为网关没有完整上下文，硬传会得到错误结果。

// responsesFields 是 Responses 协议认识的字段全集。
var responsesFields = map[string]bool{
	"model": true, "input": true, "instructions": true, "stream": true,
	"max_output_tokens": true, "temperature": true, "top_p": true,
	"tools": true, "tool_choice": true, "parallel_tool_calls": true,
	"reasoning": true, "text": true, "store": true, "metadata": true,
	"include": true, "prompt_cache_key": true, "service_tier": true,
	"truncation": true, "user": true, "stream_options": true,
	"background": true, "previous_response_id": true, "conversation": true,
	"prompt": true, "max_tool_calls": true, "safety_identifier": true,
	"top_logprobs": true, "prompt_cache_retention": true,
	"client_metadata": true, "context_management": true,
	"access_programs": true,
}

// nullableResponsesFields 是「显式 null 视为未提供」的字段。
var nullableResponsesFields = []string{
	"store", "max_output_tokens", "temperature", "top_p",
	"parallel_tool_calls", "reasoning", "instructions", "text",
	"service_tier", "prompt_cache_key", "include", "tools",
	"tool_choice", "user", "metadata", "stream", "stream_options",
	"background", "previous_response_id", "conversation", "prompt",
	"max_tool_calls", "safety_identifier", "top_logprobs",
	"prompt_cache_retention", "client_metadata", "context_management",
	"access_programs",
}

// ErrResponsesRequest 表示 Responses 请求不合法。
var ErrResponsesRequest = errors.New("Responses 请求不合法")

// responsesError 构造一个带说明的错误。
func responsesError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrResponsesRequest, fmt.Sprintf(format, args...))
}

// HasUnknownResponsesFields 判断请求里有没有不认识的字段。
func HasUnknownResponsesFields(req map[string]any) bool {
	for k := range req {
		if !responsesFields[k] {
			return true
		}
	}
	if opts, ok := req["stream_options"].(map[string]any); ok {
		for k := range opts {
			if k != "include_usage" && k != "include_obfuscation" {
				return true
			}
		}
	}
	return false
}

// NormalizeResponsesRequest 校验并规范化一个 Responses 请求。
//
// 返回规范化后的副本（不修改入参）。
func NormalizeResponsesRequest(req map[string]any) (map[string]any, error) {
	if req == nil {
		return nil, responsesError("请求体为空")
	}
	// 深拷贝
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, responsesError("请求体无法序列化")
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, responsesError("请求体无法解析")
	}

	// 剔除未知字段
	for k := range out {
		if !responsesFields[k] {
			delete(out, k)
		}
	}

	// 显式 null 视为未提供
	for _, k := range nullableResponsesFields {
		if v, has := out[k]; has && v == nil {
			delete(out, k)
		}
	}

	// 逐个字段校验类型
	if v, has := out["safety_identifier"]; has {
		if _, ok := v.(string); !ok {
			return nil, responsesError("safety_identifier 必须是字符串")
		}
	}
	if v, has := out["prompt_cache_retention"]; has {
		s, ok := v.(string)
		if !ok || (s != "in_memory" && s != "24h") {
			return nil, responsesError("prompt_cache_retention 只支持 in_memory 或 24h")
		}
	}
	if v, has := out["client_metadata"]; has {
		if _, ok := v.(map[string]any); !ok {
			return nil, responsesError("client_metadata 必须是对象")
		}
	}
	if v, has := out["top_logprobs"]; has {
		n, ok := v.(float64)
		if !ok || n != float64(int64(n)) || n < 0 || n > 20 {
			return nil, responsesError("top_logprobs 必须是 0 到 20 的整数")
		}
	}
	if v, has := out["access_programs"]; has {
		if _, ok := v.(map[string]any); !ok {
			return nil, responsesError("access_programs 必须是对象")
		}
	}
	if v, has := out["context_management"]; has {
		arr, ok := v.([]any)
		if !ok || len(arr) != 0 {
			return nil, responsesError("context_management 不支持；请提供完整 input，不要依赖自动压缩")
		}
		// 空数组视为未提供
		delete(out, "context_management")
	}
	if v, has := out["user"]; has && v != nil {
		if _, ok := v.(string); !ok {
			return nil, responsesError("user 必须是字符串或 null")
		}
	}
	if v, has := out["metadata"]; has && v != nil {
		if _, ok := v.(map[string]any); !ok {
			return nil, responsesError("metadata 必须是对象或 null")
		}
	}
	if v, has := out["stream_options"]; has && v != nil {
		opts, ok := v.(map[string]any)
		if !ok {
			return nil, responsesError("stream_options 必须是对象或 null")
		}
		for k := range opts {
			if k != "include_usage" && k != "include_obfuscation" {
				delete(opts, k)
			}
		}
		for _, k := range []string{"include_usage", "include_obfuscation"} {
			if val, has := opts[k]; has {
				if _, ok := val.(bool); !ok {
					return nil, responsesError("stream_options.%s 必须是布尔值", k)
				}
			}
		}
	}
	if v, has := out["background"]; has && v != nil {
		b, ok := v.(bool)
		if !ok {
			return nil, responsesError("background 必须是布尔值或 null")
		}
		if b {
			return nil, responsesError("background=true 不支持；请用同步调用")
		}
	}
	if v, has := out["previous_response_id"]; has && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, responsesError("previous_response_id 必须是字符串或 null")
		}
		if s != "" {
			return nil, responsesError("previous_response_id 需要完整 input，网关不支持续接")
		}
	}
	if v, has := out["conversation"]; has && v != nil {
		if _, isStr := v.(string); !isStr {
			if _, isObj := v.(map[string]any); !isObj {
				return nil, responsesError("conversation 必须是字符串、对象或 null")
			}
		}
		return nil, responsesError("conversation 需要完整 input，网关不支持续接")
	}
	if v, has := out["prompt"]; has && v != nil {
		if _, ok := v.(map[string]any); !ok {
			return nil, responsesError("prompt 必须是对象或 null")
		}
		return nil, responsesError("prompt 需要完整 input，网关不支持续接")
	}
	if v, has := out["max_tool_calls"]; has && v != nil {
		n, ok := v.(float64)
		if !ok || n != float64(int64(n)) || n <= 0 {
			return nil, responsesError("max_tool_calls 必须是正整数或 null")
		}
	}
	if v, has := out["text"]; has {
		if text, ok := v.(map[string]any); ok {
			if verb, hasV := text["verbosity"]; hasV && verb != nil {
				s, ok := verb.(string)
				if !ok || (s != "low" && s != "medium" && s != "high") {
					return nil, responsesError("text.verbosity 只支持 low / medium / high")
				}
			}
		}
	}
	if v, has := out["reasoning"]; has {
		if r, ok := v.(map[string]any); ok {
			if sum, hasS := r["summary"]; hasS && sum != nil {
				s, ok := sum.(string)
				if !ok || (s != "auto" && s != "concise" && s != "detailed") {
					return nil, responsesError("reasoning.summary 只支持 auto / concise / detailed")
				}
			}
		}
	}

	return out, nil
}
