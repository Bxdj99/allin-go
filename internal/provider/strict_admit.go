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
		// 全新账号（从未被使用、也没有余额快照）在这里放行。
		//
		// 旧实现在这里直接返回「无账号状态」拒绝，会死锁：acctState 是
		// 在选号成功或写入余额快照时才创建的，被拒绝就永远创建不出来，
		// 于是 trae / raccoon 这类不支持查余额的供应商，全新账号一辈子
		// 派不出活 —— 严格模式一开，那几家就等于整体下线。
		//
		// 放行的依据：「没有任何信息」不等于「确定不行」。真正该拒的是
		// 已知失效（上面 needRelogin）和已知余额不足（下面两条）。
		return true, ""
	}
	// 凭据已判死的账号一律拒绝，不看余额。
	//
	// 这一条必须排在「余额未知就放行」前面，否则会踩一个反向筛选的坑：
	// 死号的积分刷新永远失败（401），于是它永远没有余额快照，
	// creditsSupported 一直是 false，被当成「这家不支持查余额」而放行；
	// 反倒是余额查得到、只是偏低的健康号被门槛挡在门外。
	// 结果就是「能用的全被排除，不能用的全被派出去」。
	if st.needRelogin {
		return false, "凭据已失效（需重新登录）"
	}
	// 供应商本身不支持查余额 → 未知不代表没额度，放行（trae 这类）
	if !st.creditsSupported && p.creditUnknown(st, now) {
		return true, ""
	}
	if p.creditUnknown(st, now) {
		return false, "余额未知（快照过期或缺失）"
	}
	// 用扣掉本快照之后估算消耗的余额，与 shouldSwitchAway / pickRanked 同口径。
	// 读裸 st.remaining 会让「轮询几小时没更新」期间的门槛判断失效。
	eff := p.effRemainingLocked(st)
	if floor := p.creditFloor(); eff <= floor {
		return false, "余额低于保底"
	}
	if min := p.sessionCreditsValue(); min > 0 && eff < min {
		return false, "余额低于会话门槛"
	}
	return true, ""
}

// strictRejectReason 是给日志用的完整描述。
func (p *Pool) strictRejectReason(aid string, st *acctState, why string) string {
	bal := "未知"
	if st != nil && !st.creditsAt.IsZero() {
		bal = formatCredits(p.effRemainingLocked(st))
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
