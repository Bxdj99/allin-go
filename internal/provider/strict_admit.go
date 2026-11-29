package provider

import (
	"time"
)

// 严格模式的统一准入判定。
//
// 语义（用户明确要求）：
//   「严格模式就应该控制所有，放最上面，只要开了严格模式，
//     不符合要求全部排除，没有兜底。」
//
// 所以这里把「一个账号在严格模式下是否允许派活」收敛成**唯一一个函数**，
// 所有选号路径（首次选号、会话校验、fallback 兜底）都必须先过它，
// 不允许任何一条路径绕过。
//
// 之前的问题：门槛检查散落在 pickRanked / pickLeastLoaded / accountUsable 三处，
// 每处判的字段还不一样 —— 有的只看保底值，有的只看 sessionMinCredits，
// 而 fallback 兜底那条路径干脆没查 sessionMinCredits。
// 结果就是「开了严格模式，账号还是被派出去烧到 0」。

// strictAdmit 判断账号在严格模式下是否允许派活。
//
// 返回 (是否放行, 拒绝原因)。拒绝原因是给日志用的，说不清哪条门槛就说不清为什么被拦。
//
// 判定顺序（从高到低，命中即拒）：
//  1. 余额未知 —— 严格模式下不拿未知余额的号去赌
//  2. 余额 ≤ 保底值 —— 底仓不许动
//  3. 余额 < 会话门槛 sessionMinCredits —— 新会话起手就太瘦
//
// 注意第 2、3 条都是「低于」，用 <= 还是 < 取决于各自语义：
// 保底用 <=（到门槛就该换，留一次请求余量），会话门槛用 <（达到门槛即合格）。
func (p *Pool) strictAdmit(st *acctState, now time.Time) (bool, string) {
	if !p.reserveActive() || !p.reserveIsStrict() {
		return true, ""
	}
	if st == nil {
		return false, "无账号状态"
	}
	// 供应商本身不支持查余额 → 未知不代表没额度，放行（trae 这类）
	if !st.creditsSupported && p.creditUnknown(st, now) {
		return true, ""
	}
	if p.creditUnknown(st, now) {
		return false, "余额未知（快照过期或缺失）"
	}
	if floor := p.creditFloor(); st.remaining <= floor {
		return false, "余额低于保底"
	}
	if min := p.sessionCreditsValue(); min > 0 && st.remaining < min {
		return false, "余额低于会话门槛"
	}
	return true, ""
}

// strictRejectReason 是给日志用的完整描述。
func (p *Pool) strictRejectReason(aid string, st *acctState, why string) string {
	bal := "未知"
	if st != nil && !st.creditsAt.IsZero() {
		bal = formatCredits(st.remaining)
	}
	return aid + " 余额 " + bal + "，" + why +
		"（保底 " + formatCredits(p.creditFloor()) +
		"，会话门槛 " + formatCredits(p.sessionCreditsValue()) + "），严格模式排除"
}

// formatCredits 把积分格式化成一位小数的字符串，日志用。
func formatCredits(v float64) string {
	// 不引 fmt：这个包已经够重了，手写一个够用
	neg := v < 0
	if neg {
		v = -v
	}
	n := int64(v*10 + 0.5)
	whole := n / 10
	frac := n % 10
	s := itoa64(whole) + "." + string(rune('0'+frac))
	if neg {
		return "-" + s
	}
	return s
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
