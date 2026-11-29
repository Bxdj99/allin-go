package provider

import "testing"

// OpenAI 风格的 cached_tokens。
func TestCacheReadOpenAI(t *testing.T) {
	u := map[string]any{
		"prompt_tokens_details": map[string]any{"cached_tokens": float64(768)},
	}
	got := CacheReadTokens(u)
	if got == nil || *got != 768 {
		t.Errorf("应读 768，实际 %v", got)
	}
}

// Anthropic 风格。
func TestCacheReadAnthropic(t *testing.T) {
	u := map[string]any{"cache_read_input_tokens": float64(500)}
	got := CacheReadTokens(u)
	if got == nil || *got != 500 {
		t.Errorf("应读 500，实际 %v", got)
	}
}

// 驼峰变体。
func TestCacheReadCamelCase(t *testing.T) {
	u := map[string]any{"cacheReadInputTokens": float64(300)}
	got := CacheReadTokens(u)
	if got == nil || *got != 300 {
		t.Errorf("应读 300，实际 %v", got)
	}
}

// Google 风格。
func TestCacheReadGoogle(t *testing.T) {
	u := map[string]any{"cachedContentTokenCount": float64(200)}
	got := CacheReadTokens(u)
	if got == nil || *got != 200 {
		t.Errorf("应读 200，实际 %v", got)
	}
}

// 关键：缺失时返回 nil，不能当 0。
func TestCacheReadMissingIsNil(t *testing.T) {
	if got := CacheReadTokens(map[string]any{"prompt_tokens": float64(100)}); got != nil {
		t.Errorf("缺失应返回 nil，实际 %v", got)
	}
	if got := CacheReadTokens(nil); got != nil {
		t.Errorf("nil usage 应返回 nil，实际 %v", got)
	}
}

// 关键：规范字段是 0 时允许回退到别名。
func TestCacheReadPreferPositive(t *testing.T) {
	u := map[string]any{
		"prompt_tokens_details":   map[string]any{"cached_tokens": float64(0)},
		"prompt_cache_hit_tokens": float64(500),
	}
	got := CacheReadTokens(u)
	if got == nil || *got != 500 {
		t.Errorf("应回退到 500，实际 %v", got)
	}
}

// 全是 0 时返回 0（不是 nil）。
func TestCacheReadAllZero(t *testing.T) {
	u := map[string]any{
		"prompt_tokens_details": map[string]any{"cached_tokens": float64(0)},
	}
	got := CacheReadTokens(u)
	if got == nil || *got != 0 {
		t.Errorf("应返回 0，实际 %v", got)
	}
}

// 非法值要忽略。
func TestCacheReadInvalidValues(t *testing.T) {
	for _, v := range []any{-1.0, 1.5, "abc", true} {
		u := map[string]any{"cached_tokens": v}
		if got := CacheReadTokens(u); got != nil {
			t.Errorf("非法值 %v 应忽略，实际 %v", v, got)
		}
	}
}

// 缓存写入。
func TestCacheWrite(t *testing.T) {
	u := map[string]any{"cache_creation_input_tokens": float64(100)}
	got := CacheWriteTokens(u)
	if got == nil || *got != 100 {
		t.Errorf("应读 100，实际 %v", got)
	}
	u2 := map[string]any{
		"prompt_tokens_details": map[string]any{"cache_write_tokens": float64(50)},
	}
	if got := CacheWriteTokens(u2); got == nil || *got != 50 {
		t.Errorf("应读 50，实际 %v", got)
	}
}

// excludesCache：OpenAI 风格含缓存 → false。
func TestCacheExcludesOpenAI(t *testing.T) {
	u := map[string]any{
		"prompt_tokens":         float64(1000),
		"prompt_tokens_details": map[string]any{"cached_tokens": float64(768)},
	}
	got := CacheExcludesCache(u)
	if got == nil || *got {
		t.Errorf("OpenAI 风格应判 false（含缓存），实际 %v", got)
	}
}

// excludesCache：Anthropic 风格不含缓存。
func TestCacheExcludesAnthropic(t *testing.T) {
	// prompt 比缓存计数小 → 说明 prompt 不含缓存
	u := map[string]any{
		"prompt_tokens":           float64(100),
		"cache_read_input_tokens": float64(500),
	}
	got := CacheExcludesCache(u)
	if got == nil || !*got {
		t.Errorf("应判 true（不含缓存），实际 %v", got)
	}
}

// excludesCache：判断不了时返回 nil。
func TestCacheExcludesUnknown(t *testing.T) {
	if got := CacheExcludesCache(map[string]any{"other": 1}); got != nil {
		t.Errorf("判断不了应返回 nil，实际 %v", got)
	}
	if got := CacheExcludesCache(nil); got != nil {
		t.Errorf("nil 应返回 nil，实际 %v", got)
	}
}

// 归一化：OpenAI 风格。
func TestNormalizeUsageOpenAI(t *testing.T) {
	u := map[string]any{
		"prompt_tokens":         float64(1000),
		"completion_tokens":     float64(100),
		"prompt_tokens_details": map[string]any{"cached_tokens": float64(768)},
	}
	out := NormalizeUsageToChat(u)
	if out["prompt_tokens"] != int64(1000) {
		t.Errorf("prompt_tokens 应为 1000，实际 %v", out["prompt_tokens"])
	}
	if out["completion_tokens"] != int64(100) {
		t.Errorf("completion_tokens 应为 100，实际 %v", out["completion_tokens"])
	}
	if out["total_tokens"] != int64(1100) {
		t.Errorf("total_tokens 应为 1100，实际 %v", out["total_tokens"])
	}
}

// 归一化：Anthropic 风格要把缓存加回 prompt。
func TestNormalizeUsageAnthropic(t *testing.T) {
	u := map[string]any{
		"input_tokens":            float64(100),
		"output_tokens":           float64(50),
		"cache_read_input_tokens": float64(500),
	}
	out := NormalizeUsageToChat(u)
	// prompt 100 + 缓存 500 = 600
	if out["prompt_tokens"] != int64(600) {
		t.Errorf("prompt_tokens 应为 600，实际 %v", out["prompt_tokens"])
	}
	if out["completion_tokens"] != int64(50) {
		t.Errorf("completion_tokens 应为 50，实际 %v", out["completion_tokens"])
	}
}

// 归一化：nil 返回空 map。
func TestNormalizeUsageNil(t *testing.T) {
	out := NormalizeUsageToChat(nil)
	if len(out) != 0 {
		t.Errorf("nil 应返回空 map，实际 %v", out)
	}
}

// 归一化要保留原始字段。
func TestNormalizeUsagePreservesFields(t *testing.T) {
	u := map[string]any{
		"prompt_tokens":     float64(10),
		"completion_tokens": float64(5),
		"custom_field":      "keep-me",
	}
	out := NormalizeUsageToChat(u)
	if out["custom_field"] != "keep-me" {
		t.Errorf("应保留自定义字段，实际 %v", out["custom_field"])
	}
}
