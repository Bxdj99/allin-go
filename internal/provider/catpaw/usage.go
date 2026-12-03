package catpaw

import "encoding/json"

// 用量解析。
//
// 上游 1.2.162/1.2.174 的功能：CatPaw 的实际输入/输出/缓存用量在
// 每一帧的 contextInfo.usage 里。之前完全不读，等于：
//   - 面板「Token 消耗」永远 0，用户看不出花了多少
//   - 积分/额度统计偏差，保底判断拿不到真实数据
//
// 两个易错点（上游踩过）：
//  1. prompt_tokens 是**不含缓存**的原始输入，真实计费要加回
//     cache_read_tokens + cache_write_tokens；
//     若上游同时给了 total_tokens，用 total - completion 更可信。
//  2. 一次工具调用可能分两轮完成推理，两轮各报一份用量，
//     必须合计而不是取最后一次。

// usageCounters 是参与求和的计数器字段。
var usageCounters = []string{"prompt_tokens", "completion_tokens", "total_tokens"}

// usageCache 是缓存相关的明细字段。
var usageCache = []string{"cached_tokens", "cache_write_tokens"}

// counter 从对象里取第一个有效整数（>0 且是整数值）。
//
// 为什么这么挑：上游有时给 0 表示「这一维没数据」而不是「真的是 0」，
// 所以 0 只作为兜底候选，有正数就用正数。
func counter(obj map[string]any, keys ...string) (int64, bool) {
	if obj == nil {
		return 0, false
	}
	var zero int64
	hasZero := false
	for _, k := range keys {
		v, ok := obj[k]
		if !ok {
			continue
		}
		f, ok := toFloat(v)
		if !ok {
			continue
		}
		if f > 0 && f <= float64(1<<31-1) && f == float64(int64(f)) {
			return int64(f), true
		}
		if f == 0 {
			zero, hasZero = 0, true
		}
	}
	return zero, hasZero
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// usageFromFrame 从一帧里抽出 OpenAI 形状的 usage 对象；没有就返回 nil。
func usageFromFrame(frame map[string]any) map[string]any {
	ctx, ok := frame["contextInfo"].(map[string]any)
	if !ok {
		return nil
	}
	usage, ok := ctx["usage"].(map[string]any)
	if !ok {
		// 有些版本把用量直接铺在 contextInfo 上，不套 usage。
		usage = ctx
	}

	input, hasInput := counter(usage, "prompt_tokens", "promptTokens")
	output, hasOutput := counter(usage, "completion_tokens", "completionTokens")
	read, hasRead := counter(usage, "cache_read_tokens", "cacheReadTokens")
	write, hasWrite := counter(usage, "cache_write_tokens", "cacheWriteTokens")
	total, hasTotal := counter(usage, "total_tokens", "totalTokens")

	result := map[string]any{}
	details := map[string]any{}
	if hasRead {
		details["cached_tokens"] = read
	}
	if hasWrite {
		details["cache_write_tokens"] = write
	}
	if len(details) > 0 {
		result["prompt_tokens_details"] = details
	}
	if hasInput {
		// 输入要含缓存：prompt_tokens 是不含缓存的那部分。
		inclusive := input
		if hasRead {
			inclusive += read
		}
		if hasWrite {
			inclusive += write
		}
		// total 更可信时用它反推（上游的 total 通常是最终计费口径）。
		if hasTotal && hasOutput && total >= output && total-output >= inclusive {
			inclusive = total - output
		}
		if inclusive <= int64(1<<31-1) {
			result["prompt_tokens"] = inclusive
		}
	}
	if hasOutput {
		result["completion_tokens"] = output
	}
	if hasTotal {
		result["total_tokens"] = total
	} else if _, ok := result["prompt_tokens"]; ok && hasOutput {
		result["total_tokens"] = result["prompt_tokens"].(int64) + output
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// sumUsage 把两轮用量逐字段相加。
//
// 只在两轮都报了该维度时才相加 —— 缺一份就宁可不给，
// 免得把「只算了一半」的数字当完整用量报上去。
func sumUsage(first, second map[string]any) map[string]any {
	if first == nil || second == nil {
		return nil
	}
	out := map[string]any{}
	details := map[string]any{}

	sumInto := func(dst map[string]any, a, b map[string]any, keys []string) {
		for _, k := range keys {
			x, okx := counter(a, k)
			y, oky := counter(b, k)
			if okx && oky && x+y <= int64(1<<31-1) {
				dst[k] = x + y
			}
		}
	}
	sumInto(out, first, second, usageCounters)

	d1, _ := first["prompt_tokens_details"].(map[string]any)
	d2, _ := second["prompt_tokens_details"].(map[string]any)
	sumInto(details, d1, d2, usageCache)
	if len(details) > 0 {
		out["prompt_tokens_details"] = details
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// usageFromFrameRaw 解析一帧的原始 JSON 并取用量。
func usageFromFrameRaw(data string) map[string]any {
	var frame map[string]any
	if err := json.Unmarshal([]byte(data), &frame); err != nil {
		return nil
	}
	return usageFromFrame(frame)
}

// mergeTurns 把多轮用量合起来。
//
// 只有一轮就直接用；两轮则逐字段相加。
//
// 两轮里只要有一轮缺某个维度，那个维度就凑不出合计 —— 这时退回只用最后一轮，
// 而不是给一个只加了一半的错数字。宁可少报（低估成本）也不能虚报，
// 否则保底判断会误判「这个号快用完了」而提前换号。
//
// 超过两轮（极端情况）同样只用最后一轮：上游明确说「一次工具调用最多两轮推理」，
// 再多说明我们对协议的理解有偏差，这时候更不该自己复合数字。
func mergeTurns(turns []map[string]any) map[string]any {
	switch len(turns) {
	case 0:
		return nil
	case 1:
		return turns[0]
	case 2:
		if merged := sumUsage(turns[0], turns[1]); merged != nil {
			return merged
		}
		return turns[1]
	default:
		return turns[len(turns)-1]
	}
}
