package gateway

import (
	"strconv"
	"time"
)

// 请求超时预算。
//
// 移植自上游 RequestTiming.java。
//
// 要分开的两个时间：
//
//	requestBudgetMs  整个请求的生命周期（含所有换号重试）
//	                 默认 15 分钟，上限 30 分钟
//	attemptBudgetMs  单次尝试的窗口（决定「还敢不敢再试下一个号」）
//	                 默认 60 秒，上限 5 分钟
//
// 为什么必须分开：
//   - 只有总预算：单次尝试可以吃掉全部时间，第一个号卡住就没机会换号；
//   - 只有单次预算：换号可以无限重试，客户端永远等不到响应。
//
// 还有一个兼容性细节（照抄上游）：
// 老配置里只有 attemptBudgetMs 一个字段，当时它同时管两个期限。
// 现在如果用户没显式给 requestBudgetMs，要**沿用老配置的总期限**，
// 否则升级后请求总时长会从用户设的值跳回 15 分钟。

const (
	// 默认与上限（毫秒）。
	defaultRequestBudgetMS = 15 * 60 * 1000
	maxRequestBudgetMS     = 30 * 60 * 1000
	defaultAttemptBudgetMS = 60 * 1000
	maxAttemptBudgetMS     = 5 * 60 * 1000
)

// RequestBudgetMillis 计算整个请求的超时预算。
func RequestBudgetMillis(cfg map[string]any) int64 {
	if v := positiveInt64Field(cfg, "requestBudgetMs"); v > 0 {
		return clampMillis(v, maxRequestBudgetMS)
	}
	// 老配置只有 attemptBudgetMs：沿用它作为总期限
	if cfg != nil {
		if _, has := cfg["attemptBudgetMs"]; has {
			return clampMillis(int64Field(cfg, "attemptBudgetMs", defaultAttemptBudgetMS), maxAttemptBudgetMS)
		}
	}
	return defaultRequestBudgetMS
}

// AttemptBudgetMillis 计算单次尝试的超时预算。
func AttemptBudgetMillis(cfg map[string]any) int64 {
	return clampMillis(int64Field(cfg, "attemptBudgetMs", defaultAttemptBudgetMS), maxAttemptBudgetMS)
}

// RequestBudget 返回整个请求的超时 Duration。
func RequestBudget(cfg map[string]any) time.Duration {
	return time.Duration(RequestBudgetMillis(cfg)) * time.Millisecond
}

// AttemptBudget 返回单次尝试的超时 Duration。
func AttemptBudget(cfg map[string]any) time.Duration {
	return time.Duration(AttemptBudgetMillis(cfg)) * time.Millisecond
}

// clampMillis 把值夹到 [1000, max]。
func clampMillis(v, max int64) int64 {
	if v < 1000 {
		return 1000
	}
	if v > max {
		return max
	}
	return v
}

// positiveInt64Field 取一个正整数字段。
//
// 兼容数字与「十进制整数字符串」（老配置导入的形态）。
func positiveInt64Field(obj map[string]any, key string) int64 {
	if obj == nil {
		return 0
	}
	v, has := obj[key]
	if !has || v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		if x <= 0 || x != float64(int64(x)) {
			return 0
		}
		return int64(x)
	case int:
		if x <= 0 {
			return 0
		}
		return int64(x)
	case int64:
		if x <= 0 {
			return 0
		}
		return x
	case string:
		// 只接受纯数字
		if x == "" {
			return 0
		}
		for i := 0; i < len(x); i++ {
			if x[i] < '0' || x[i] > '9' {
				return 0
			}
		}
		n, err := strconv.ParseInt(x, 10, 64)
		if err != nil || n <= 0 {
			return 0
		}
		return n
	}
	return 0
}

// int64Field 取一个整数字段，缺失时用 defaultVal。
func int64Field(obj map[string]any, key string, defaultVal int64) int64 {
	if v := positiveInt64Field(obj, key); v > 0 {
		return v
	}
	return defaultVal
}
