package qoder

import (
	"fmt"
	"strings"
)

// Qoder 的「额度用尽」本地判定。
//
// 移植自上游 QoderRefusal.java。
//
// 背景：Qoder 在额度耗尽时会做一件隐蔽的事 ——
// 把需要花额度的模型**从模型列表里下掉**，等额度刷新再放回来。
// 这时发请求会得到一个含糊的错误，客户端很难判断「是这个模型不可用」
// 还是「账号没额度了」。
//
// 所以上游自己判断：当「模型被列表明确标为下线」**且**
// 「账号的额度池全空」同时成立时，直接回 429，
// 让路由层按限流处理（换号、冷却），而不是当成普通错误。
//
// 关键：**两个条件必须同时确认**，任一读不到就返回 nil（保持原判）。
// 因为误判成额度不足会把还能用的账号误冷却。

// QuotaStatus 是 Qoder 自己回额度错误时用的状态码。
const QuotaStatus = 429

// QuotaKind 是账本与诊断里记录的类型。
const QuotaKind = "quota"

// QuotaSaid 是 Qoder 对额度错误的原话前缀。
const QuotaSaid = "usage limit reached: "

// ModelKey 把模型名归一成列表里的键。
//
// 空名返回空串（调用方据此判「无法确认」）。
func ModelKey(model string) string {
	return strings.TrimSpace(model)
}

// DisabledModel 判断是否该回「额度用尽」。
//
// liveListing 是**本次请求时**读到的「已下线模型」集合；
// 传 nil 表示读不到列表 —— 读不到就是没确认，必须返回 nil。
//
// spentPerAccount 是每个已确认账号的额度读数（如 "800 / 800 credits"），
// 按账号顺序给出。任何一项为空都返回 nil。
//
// 返回 nil 表示「不改变原有判断」。
func DisabledModel(liveListing map[string]bool, model string, spentPerAccount []string) *QuotaRefusal {
	key := ModelKey(model)
	if key == "" {
		return nil
	}
	if liveListing == nil || !liveListing[key] {
		return nil
	}
	if len(spentPerAccount) == 0 {
		return nil
	}
	for _, s := range spentPerAccount {
		if strings.TrimSpace(s) == "" {
			return nil
		}
	}

	accounts := len(spentPerAccount)
	var counted strings.Builder
	for i := 0; i < accounts; i++ {
		if i > 0 {
			counted.WriteString("; ")
		}
		if accounts > 1 {
			counted.WriteString(fmt.Sprintf("account %d: ", i+1))
		}
		counted.WriteString(strings.TrimSpace(spentPerAccount[i]))
	}

	var subject, pronoun string
	if accounts > 1 {
		subject = "the accounts' credits are used up ("
		pronoun = "them"
	} else {
		subject = "the account's credits are used up ("
		pronoun = "it"
	}

	return &QuotaRefusal{
		Status: QuotaStatus,
		Kind:   QuotaKind,
		Error: QuotaSaid + subject + counted.String() + "), and Qoder lists \"" +
			key + "\" off for " + pronoun + " until they refresh",
		// 额度是账号的用量问题，不是登录问题 ——
		// token 对「列表里仍然在线的模型」和「读用量」都还是有效的，
		// 所以这里必须显式清空 sign_in，避免调用方误判成需要重登。
		SignIn: "",
	}
}

// QuotaRefusal 是一次额度拒答。
type QuotaRefusal struct {
	Status int
	Kind   string
	Error  string
	// SignIn 恒为空串：额度问题不等于登录失效。
	SignIn string
}

// IsQuota 判断这个响应是否是额度拒答。
func (r *QuotaRefusal) IsQuota() bool {
	return r != nil && r.Status == QuotaStatus
}

// SpentString 把额度读数格式化成上游的写法。
//
// 例：SpentString(800, 800) → "800 / 800 credits"
func SpentString(used, total float64) string {
	return fmt.Sprintf("%s / %s credits", formatNum(used), formatNum(total))
}

// formatNum 去掉无意义的小数。
func formatNum(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%g", v)
}
