package provider

import (
	"encoding/json"
	"math"
)

// 缓存用量的跨供应商归一。
//
// 移植自上游 CacheUsage.java。
//
// 背景：各家上游回报「缓存命中」时字段名完全不同：
//
//	OpenAI        prompt_tokens_details.cached_tokens
//	Anthropic     cache_read_input_tokens / cache_creation_input_tokens
//	Google        cachedContentTokenCount
//	部分中转      prompt_cache_hit_tokens / num_cached_tokens
//	驼峰变体      cacheReadInputTokens / cacheCreationInputTokens
//
// 如果不归一，面板上的「缓存命中率」对某些家永远是 0。
//
// 两条铁律（照抄上游）：
//  1. **缺失的计数器保持缺失**（返回 nil），不能当成 0 ——
//     当成 0 会让命中率看起来是「完全没命中」，与事实不符。
//  2. **「已填充的规范计数器优先」**，但显式的 0 允许回退到别名 ——
//     因为有些上游会同时给一个 0 的规范字段和一个有值的别名。

// cacheMaxSafeInt 是 JS 的安全整数上限（2^53-1）。
const cacheMaxSafeInt = 9007199254740991

// cacheCount 取一个非负整数字段。
//
// 非数字、非有限、负数、非整数、超安全整数范围一律返回 nil。
func cacheCount(obj map[string]any, key string) *int64 {
	if obj == nil {
		return nil
	}
	v, ok := obj[key]
	if !ok {
		return nil
	}
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	case json.Number:
		n, err := x.Float64()
		if err != nil {
			return nil
		}
		f = n
	default:
		return nil
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f != math.Trunc(f) || f > cacheMaxSafeInt {
		return nil
	}
	n := int64(f)
	return &n
}

// cacheFirst 返回第一个非 nil 的值。
func cacheFirst(obj map[string]any, keys ...string) *int64 {
	for _, k := range keys {
		if n := cacheCount(obj, k); n != nil {
			return n
		}
	}
	return nil
}

// cachePrefer 优先返回第一个正值；全是 0 时返回那个 0；全 nil 返回 nil。
//
// 这条规则照抄上游：显式的 0 允许回退到别名，
// 因为有些上游会同时给一个 0 的规范字段和一个有值的别名。
func cachePrefer(values ...*int64) *int64 {
	var zero *int64
	for _, v := range values {
		if v == nil {
			continue
		}
		if *v > 0 {
			return v
		}
		if zero == nil {
			zero = v
		}
	}
	return zero
}

// subObj 取一个嵌套对象。
func subObj(obj map[string]any, key string) map[string]any {
	if obj == nil {
		return nil
	}
	if m, ok := obj[key].(map[string]any); ok {
		return m
	}
	return nil
}

// CacheReadTokens 读取「缓存命中」的 token 数。
//
// 返回 nil 表示这个上游没报这个字段。
func CacheReadTokens(usage map[string]any) *int64 {
	if usage == nil {
		return nil
	}
	return cachePrefer(
		cacheCount(subObj(usage, "prompt_tokens_details"), "cached_tokens"),
		cacheCount(subObj(usage, "input_tokens_details"), "cached_tokens"),
		cacheCount(usage, "prompt_cache_hit_tokens"),
		cacheCount(usage, "cached_tokens"),
		cacheCount(usage, "num_cached_tokens"),
		cacheCount(usage, "cache_read_input_tokens"),
		cacheCount(usage, "cacheReadInputTokens"),
		cacheCount(usage, "cachedContentTokenCount"),
	)
}

// CacheWriteTokens 读取「缓存写入」的 token 数。
func CacheWriteTokens(usage map[string]any) *int64 {
	if usage == nil {
		return nil
	}
	return cachePrefer(
		cacheCount(subObj(usage, "prompt_tokens_details"), "cache_write_tokens"),
		cacheCount(subObj(usage, "input_tokens_details"), "cache_write_tokens"),
		cacheCount(usage, "cache_creation_input_tokens"),
		cacheCount(usage, "cacheCreationInputTokens"),
	)
}

// CacheExcludesCache 判断 prompt_tokens 是否**不包含**缓存部分。
//
// 返回 nil 表示判断不了（保持上一次的约定不变）。
//
// 为什么要判断：Anthropic 的 input_tokens 不含缓存部分，
// OpenAI 的 prompt_tokens 含。归一成 Chat 格式时必须知道是哪种，
// 否则总 token 会算错。
func CacheExcludesCache(usage map[string]any) *bool {
	if usage == nil {
		return nil
	}
	t, f := true, false
	prompt := cacheFirst(usage, "prompt_tokens", "promptTokens", "promptTokenCount")
	if prompt != nil {
		detail := subObj(usage, "prompt_tokens_details")
		// 有标准字段就说明是 OpenAI 风格（含缓存）
		standard := cacheCount(detail, "cached_tokens") != nil ||
			cacheCount(detail, "cache_write_tokens") != nil ||
			cacheFirst(usage, "prompt_cache_hit_tokens", "cached_tokens", "num_cached_tokens", "cachedContentTokenCount") != nil

		read := cacheFirst(usage, "cache_read_input_tokens", "cacheReadInputTokens")
		write := cacheFirst(usage, "cache_creation_input_tokens", "cacheCreationInputTokens")
		// 没有标准字段但有 Anthropic 风格字段：如果 prompt 比缓存计数还小，
		// 说明 prompt 不含缓存部分
		if !standard && (read != nil || write != nil) {
			sum := int64(0)
			if read != nil {
				sum += *read
			}
			if write != nil {
				sum += *write
			}
			if *prompt < sum {
				return &t
			}
			return &f
		}
		return &f
	}
	detail := subObj(usage, "input_tokens_details")
	if cacheCount(detail, "cached_tokens") != nil || cacheCount(detail, "cache_write_tokens") != nil {
		return &f
	}
	if cacheFirst(usage, "cache_read_input_tokens", "cacheReadInputTokens",
		"cache_creation_input_tokens", "cacheCreationInputTokens") != nil {
		return &t
	}
	if cacheCount(usage, "cachedContentTokenCount") != nil {
		return &f
	}
	return nil
}

// NormalizeUsageToChat 把各家 usage 归一成 OpenAI Chat 格式。
//
// 输出保证有 prompt_tokens / completion_tokens / total_tokens（能取到时），
// 并把缓存计数放进 prompt_tokens_details。
func NormalizeUsageToChat(usage map[string]any) map[string]any {
	out := map[string]any{}
	if usage == nil {
		return out
	}
	// 先深拷贝一份，保留原始字段
	if b, err := json.Marshal(usage); err == nil {
		_ = json.Unmarshal(b, &out)
	}

	input := cacheFirst(usage, "prompt_tokens", "input_tokens", "promptTokenCount", "promptTokens", "inputTokens")
	output := cacheFirst(usage, "completion_tokens", "output_tokens", "candidatesTokenCount", "completionTokens", "outputTokens")
	read := CacheReadTokens(usage)
	write := CacheWriteTokens(usage)

	if input != nil {
		prompt := *input
		// 如果上游的 prompt 不含缓存，要把缓存部分加回去才是真实输入总量
		if ex := CacheExcludesCache(usage); ex != nil && *ex {
			if read != nil {
				prompt += *read
			}
			if write != nil {
				prompt += *write
			}
		}
		out["prompt_tokens"] = prompt
	}
	if output != nil {
		out["completion_tokens"] = *output
	}
	if read != nil || write != nil {
		details := map[string]any{}
		if old := subObj(out, "prompt_tokens_details"); old != nil {
			for k, v := range old {
				details[k] = v
			}
		}
		if read != nil {
			details["cached_tokens"] = *read
		}
		if write != nil {
			details["cache_write_tokens"] = *write
		}
		out["prompt_tokens_details"] = details
	}
	if input != nil && output != nil {
		p := int64(0)
		if v, ok := out["prompt_tokens"].(int64); ok {
			p = v
		}
		out["total_tokens"] = p + *output
	}
	return out
}
