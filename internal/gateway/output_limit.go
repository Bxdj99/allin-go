package gateway

import (
	"strings"

	"allin/internal/config"
)

// 输出 token 上限的计算。
//
// 移植自上游 AnthropicReasoningPolicy 的 outputLimit 系列。
//
// 核心规则（上游注释原话）：
// **绝不提高客户端给的上限**；已知的模型上限和 Guard 上限只能把它降低。
//
// 唯一例外：当 max_tokens 只是「翻译兜底值」（客户端没给、目录也没有、
// Guard 也没设），推理预算可以把输出上限抬高 —— 否则思考过程会把
// 输出额度吃光，客户端拿不到正文。
//
// 优先级（从高到低）：
//  1. 客户端显式给的 max_tokens
//  2. 供应商实测的模型上限（MiniMax 有）
//  3. 目录里声明的上限
//  4. 内置的模型上限表
//
// Guard 上限（用户设置的全局封顶）总是取更小的那个。

// builtInOutputLimit 返回内置的模型输出上限表。
//
// 返回 0 表示「不知道」，不要当成「没有限制」。
func builtInOutputLimit(kind, modelName string) int {
	model := strings.ToLower(strings.TrimSpace(modelName))
	switch kind {
	case "zcode":
		switch model {
		case "glm-5.3", "glm-5.3-flash", "glm-5.3-flashx", "glm-5.2":
			return 128000
		case "glm-5-turbo":
			return 64000
		}
	default:
		switch model {
		case "minimax-m2.7", "minimax-m2.7-highspeed":
			return 128000
		}
	}
	return 0
}

// PreferredOutputLimit 计算「模型倾向的上限」。
//
// catalogOutput 是目录里声明的值，guardCap 是用户设置的全局封顶。
func PreferredOutputLimit(kind, model string, catalogOutput, guardCap int) int {
	limit := catalogOutput
	if limit <= 0 {
		limit = builtInOutputLimit(kind, model)
	}
	if guardCap > 0 {
		if limit > 0 {
			limit = minInt(limit, guardCap)
		} else {
			limit = guardCap
		}
	}
	return limit
}

// EffectiveOutputLimit 计算最终生效的输出上限。
//
// clientOutput 是客户端显式给的值（0 表示没给）。
func EffectiveOutputLimit(kind, model string, clientOutput, catalogOutput, guardCap int) int {
	modelLimit := PreferredOutputLimit(kind, model, catalogOutput, 0)
	selected := clientOutput
	if selected <= 0 {
		selected = modelLimit
	}
	if guardCap > 0 {
		if selected > 0 {
			selected = minInt(selected, guardCap)
		} else {
			selected = guardCap
		}
	}
	return selected
}

// OutputLimitKnown 判断输出上限是否是「已知值」。
//
// 返回 false 说明当前 max_tokens 只是翻译兜底值 ——
// 只有这种情况推理预算才允许抬高上限。
func OutputLimitKnown(clientOutput, catalogOutput, guardCap int) bool {
	return clientOutput > 0 || catalogOutput > 0 || guardCap > 0
}

// ReasoningBudgetFor 返回某个思考档位对应的推理预算。
//
// 预算过大会把输出额度吃光，所以上限受 maxOutput 约束：
// 最多用掉 maxOutput 的一半（留一半给正文）。
func ReasoningBudgetFor(effort string, maxOutput int) int {
	var budget int
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "minimal":
		budget = 1024
	case "low":
		budget = 4096
	case "medium":
		budget = 8192
	case "high":
		budget = 16384
	case "xhigh", "extra-high":
		budget = 32768
	case "max":
		budget = 65536
	case "none", "":
		return 0
	default:
		return 0
	}
	// 预算不能超过输出上限的一半（留一半给正文）
	if maxOutput > 0 && budget > maxOutput/2 {
		budget = maxOutput / 2
	}
	if budget < 1024 {
		budget = 1024
	}
	return budget
}

// NormalizeEffort 归一化思考档位。
//
// "disabled" → "none"，"enabled" → "high"（对齐上游）。
func NormalizeEffort(effort string) string {
	e := strings.ToLower(strings.TrimSpace(effort))
	switch e {
	case "disabled":
		return "none"
	case "enabled":
		return "high"
	}
	return e
}

// minInt 返回较小值。
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var _ = config.Config{}
