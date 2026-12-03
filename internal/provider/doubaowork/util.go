package doubaowork

import (
	"strconv"
	"time"
)

func itoa(n int) string { return strconv.Itoa(n) }

func nowMillis() int64 { return time.Now().UnixMilli() }

func nowSeconds() int64 { return time.Now().Unix() }

// NormalizeUsagePublic 是对外暴露的用量归一化（网关非流式聚合用）。
func NormalizeUsagePublic(u map[string]any) map[string]any { return normalizeUsage(u) }

// strOr 取字符串值，空则用默认值。
func strOr(v any, def string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return def
}
