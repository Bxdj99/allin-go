package provider

import (
	"log"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"allin/internal/config"
)

// 账号健康状态。上游 401/403 视为凭据失效，429/5xx 视为临时故障，两者冷却时长不同。
const (
	// coolAuth 是首次收到 401/403 时的冷却。
	//
	// 原来写 30 分钟，配合「失败次数倍增」变成第 1 次 30 分、第 2 次 60 分，
	// 第 3 次直接 7 天 —— 对没有 refresh 的 cookie 账号（小浣熊这类）太狠了：
	// 上游偶尔一次 401（限流误报、网关抖动、短暂网络问题导致的鉴权失败）
	// 就让账号消失半小时，用户看到的就是「小浣熊很快就进冷却」。
	//
	// 改成 2 分钟起步：真的凭据失效会在 3 次内升到 7 天（见下面 failures>=3 分支），
	// 假 401 则 2 分钟就恢复，代价小得多。
	coolAuth = 2 * time.Minute
	// coolDeadCredential 是「凭据确定失效」的冷却时长。
	// token 过期或账号被封不会自己好，继续每 10 分钟试一次纯属浪费。
	coolDeadCredential = 7 * 24 * time.Hour
	coolRateLimit      = 2 * time.Minute  // 限流
	coolServer         = 1 * time.Minute  // 上游 5xx
	coolNetwork        = 30 * time.Second // 网络层错误
)

// acctState 是单个账号的运行时状态（不落盘）。
type acctState struct {
	failures    int
	coolUntil   time.Time
	lastUsed    time.Time
	lastFailure string
	successes   int64

	// needRelogin 表示凭据已被上游判死（连续多次 401 且本地没有 refresh）。
	// 这种账号不会再被选中，面板上要明确标出来让用户重新登录，
	// 否则用户只会看到「冷却中」，以为是临时限流。
	needRelogin bool

	// creditsSupported 表示「这个供应商本身能不能查余额」。
	//
	// 只有 WorkBuddy 系有积分接口；trae / copilot / 网页版等一律查不到。
	// 区分这件事很关键：余额未知在支持查询的供应商那里是「暂时没查到」，
	// 在不支持的供应商那里是「压根没有这个概念」——
	// 后者绝不能被保底判定拦下，否则那些家永远派不出活。
	creditsSupported bool

	// 积分快照：由后台刷新任务灌入，Pick 只读，绝不在此触发网络请求。
	creditsAt time.Time // 快照时间，零值表示从未刷新过
	// allowance 是各家的完整额度快照（窗口明细），供面板展示。
	// remaining 只是从它里面提炼出的「可比较的那个数」。
	allowance   *Allowance
	remaining   float64   // 当前可用余额
	creditTotal float64   // 当前周期总额度，用于算余额比例
	resetAt     time.Time // 最近一次额度重置/到期时间，零值表示未知

	// speed 是该账号近期生成速度的 EWMA（tokens/秒），只用成功且 token 足够
	// 的流式请求采样。选号时快号优先 —— 对齐 38 的 speed health：慢号在
	// 云端治不了，本地能做的是少派活给它。
	speed       float64
	speedN      int
	lastSpeedAt time.Time

	// riskUntil / riskReason 是「账号风险暂停」：上游明确返回风控/异常环境
	// 一类拒绝时，短时间不再派活，避免越撞越重。
	riskUntil  time.Time
	riskReason string

	// spentSinceSnap 是「快照之后又花掉多少」的估算值（单位与 remaining 一致）。
	//
	// 为什么必须有它（2026-12-02 实测）：
	// 余额只能靠后台轮询拿，而轮询是串行的 —— 10 个账号逐个查，
	// 单次 http2 超时就是 10 秒，一轮下来 100 秒以上。实测 10:47 之后
	// 下一次成功刷新到了 13:41，中间 3 小时没有任何新鲜余额。
	//
	// 这段时间里 remaining 是个冻住的旧数，保底判断等于拿过期地图导航：
	// 用户看到「余额 105，门槛 50」以为还能跑，实际十几次请求
	// （实测单次 10~20 分）就把 105 烧穿，然后一口气撞到 0。
	// 这就是「严格保底照样用完积分」的真相 —— 门槛是对的，账是旧的。
	//
	// 所以每次请求结束按 token 估算消耗累加到这里，判断时用
	// remaining - spentSinceSnap。新快照一到就清零（快照已含这段消耗）。
	spentSinceSnap float64
}

// CreditsFloor 是「余额还够用」的下限。低于它的账号不会被优先派活，
// 否则会选出只剩零点几分的号，请求立刻因额度不足失败、白跑一次换号重试。
const CreditsFloor = 1.0

// creditsStale 是积分快照的保鲜期。
//
// v1.39.0 从 30 分钟收紧到 2 分钟（对齐上游 AccountRoutingPolicy 的 FRESH_MS=120s）。
// 原因：半小时前的余额等于过期地图 —— 期间某个号可能已经耗尽，
// 却仍被当成「余额充足」选中，白打一次上游并触发 429。
// 线上 451 次 429 全部是额度耗尽，与慢刷新直接相关。
//
// 注意：光改这里没用，creditsRefreshInterval 必须同步调快，
// 否则快照永远「过期」，保底与选号会一起退化成未知状态。
const creditsStale = 2 * time.Minute

// loadTie 是「负载视为持平」的阈值。
// 上游用 0.5 个百分点的余额比例作为分档，这里对 token 负载取一个绝对值：
// 一次普通对话也就几千 token，小于这个数量级的差异不值得改变选号结果。
const loadTie = 2000.0

// cacheKeepMinHitRate 是「值得为缓存而保留账号」的最低命中率。
//
// 取值依据：命中部分的成本约为未命中的 1/10。
// 命中率 h 时的相对成本 ≈ h*0.1 + (1-h)。
//
//	h=90% → 0.19（省 81%）
//	h=50% → 0.55（省 45%）
//	h=30% → 0.73（省 27%）
//
// 取 50% 作为门槛：此时换号至少要多花 45% 的输入成本，
// 而保底想守住的那点余额几乎不可能补回这笔差价。
const cacheKeepMinHitRate = 0.5

// Pool 管理所有供应商的账号选择与健康状态。
//
// 选择策略：
//  1. 跳过冷却中的账号
//  2. 优先用得最少的（least-used），避免把所有请求压在一个号上
//  3. 全部冷却中时，挑冷却最早结束的那个（总比直接失败强）
type Pool struct {
	mu    sync.Mutex
	state map[string]*acctState // key: providerID + "/" + accountID

	// sessions 记录「会话 → 账号」绑定，供会话绑定策略使用。
	sessions *sessionTable

	// reserveMu 保护下面几个保底字段（配置可能热更新）。
	reserveMu     sync.RWMutex
	reserveOn     bool
	reserveAmount float64
	// reserveStrict 为真时，全部账号低于保底值就不派活（返回 nil）。
	// 为假时退化为「挑余额最高的那个用」，避免用户看到「全部不可用」。
	reserveStrict bool

	// load 按「近期真实 token 消耗」给账号打分，用于把重活摊开。
	// 见 scheduler.go 的说明：只按请求次数轮转会轻重大小不分。
	load *UsageScheduler

	// 换号策略（可在面板调，见 config.SwitchPolicy）。
	// 用独立的锁：这些字段和保底字段读写位置不同，共用一把锁会互相拖慢。
	policyMu        sync.RWMutex
	protectCache    bool    // 命中率高时不因保底换号
	cacheKeepRate   float64 // 上面的门槛
	cooldownOnError bool    // 出错后是否进入冷却
	// minSessionCredits 是新会话的最低余额门槛，0 表示不限制。
	minSessionCredits float64
}

// SetCreditReserve 设置「切号保底」：开启后余额低于 amount 的账号不再派活。
// 由网关在启动时与配置热更新时调用。
func (p *Pool) SetCreditReserve(on bool, amount float64, strict bool) {
	p.reserveMu.Lock()
	defer p.reserveMu.Unlock()
	p.reserveOn = on
	if amount < 0 {
		amount = 0
	}
	p.reserveAmount = amount
	p.reserveStrict = strict
}

// reserveActive 判断当前是否「保底生效」（开启且门槛确实被抬高）。
func (p *Pool) reserveActive() bool {
	p.reserveMu.RLock()
	defer p.reserveMu.RUnlock()
	return p.reserveOn && p.reserveAmount > CreditsFloor
}

// reserveIsStrict 判断严格模式是否开启。
func (p *Pool) reserveIsStrict() bool {
	p.reserveMu.RLock()
	defer p.reserveMu.RUnlock()
	return p.reserveStrict
}

// accountBelowReserve 判断账号是否「不该再派活」。
//
// 两种情况都算「低于保底」：
//  1. 有新鲜快照且余额 < 门槛 —— 明确不够；
//  2. 快照过期或从未拿到（余额未知）—— 判断不了。
//
// 第 2 条是 v1.36.0 的行为变更。旧实现把「未知」当成「够用」，于是
// 积分刷新一断（超过 creditsStale）保底就整体静默失效：
// 余额 0 的号照样被选中，日志和面板都没有任何提示。
// 线上表现就是「设了保底 50，账号耗到 0 还能正常用」。
//
// 「是否真的拦」由调用方结合严格模式判断，见 shouldSwitchAway。
func (p *Pool) accountBelowReserve(st *acctState, now time.Time) bool {
	if st == nil {
		return false
	}
	if p.creditUnknown(st, now) {
		// 供应商不支持查余额 → 未知不等于没额度，不算「低于保底」。
		// 否则 trae / copilot / 网页版这类在严格模式下永远派不出活。
		if !st.creditsSupported {
			return false
		}
		return p.reserveIsStrict()
	}
	// 与 shouldSwitchAway 保持一致：<= 门槛就算不足，
	// 且同样用扣减估算消耗后的余额。
	return p.effRemainingLocked(st) <= p.creditFloor()
}

// AdmissibleNow 用「刚刚查回来的余额」判断这个账号现在还能不能承接请求。
//
// 与 shouldSwitchAway 的区别：不看缓存命中率，只看钱，也不看快照年龄
// （调用方保证刚刷新成功）。用在「每次请求前同步查余额」这条路径上。
//
// 用户明确要求：保底必须靠新鲜账本判断，不能被 60 秒内的旧数字糊弄 ——
// 一次大请求就能吃掉 10~20 分，60 秒足够连发两次把门槛烧穿。
func (p *Pool) AdmissibleNow(pid, aid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil || st.creditsAt.IsZero() {
		// 没有任何余额信息：不额外拦截，交给原有 shouldSwitchAway 决定。
		// 在这里拦会让「余额接口临时故障」直接变成「全部账号不可用」。
		return true
	}
	floor := p.creditFloor()
	// 快照本身（未扣 spentSinceSnap）就够 → 直接放行。
	//
	// 为什么要这一条：spentSinceSnap 是「上次快照之后又花掉多少」的估算值，
	// 它只能在没有新快照时用。如果估算偏高（历史累积、单位不一致、
	// 或某些家返回的 token 数被当成了积分），effRemaining 会被压到负数，
	// 于是明明有 5000 积分的号被判「低于保底 10」拒绝派活
	// （2026-12-03 实测 loomy：remaining=5000，却报「低于保底值 10.0」）。
	// 快照是硬数据，估算只是辅助 —— 两者冲突时信快照。
	if st.remaining > floor {
		return true
	}
	return p.effRemainingLocked(st) > floor
}

// creditUnknown 判断余额快照是否「过期或不存在」。
func (p *Pool) creditUnknown(st *acctState, now time.Time) bool {
	return st == nil || st.creditsAt.IsZero() || now.Sub(st.creditsAt) > creditsStale
}

// shouldSwitchAway 判断选号时是否应该跳过这个账号。
//
// 保底关闭时只挡「余额见底」（CreditsFloor=1）：连 1 分都没有的号派了也白派。
//
// 余额未知的处理是这里最容易搞错的地方：
// 只有 WorkBuddy 系（workbuddy / workbuddy-ai）有积分查询接口，
// 其它供应商（trae、copilot、deepseek 网页版……）的余额永远是「未知」。
// 早先严格模式下「未知就跳过」，结果这些家一旦用户开了保底严格模式
// 就全部永久派不出去，报「所有账号的积分都已低于保底」，
// 但它们**根本没有积分这个概念**，上游明明是能用的。
//
// 正解：余额未知且该供应商压根不支持查余额 → 放行，让上游自己说话；
// 只有「这个供应商本来能查、但这轮还没查到」才在严格模式下谨慎跳过。
func (p *Pool) shouldSwitchAway(st *acctState, now time.Time) bool {
	if st == nil {
		return false
	}
	if p.creditUnknown(st, now) {
		// 供应商不支持查余额：未知不代表没额度，直接放行。
		if !st.creditsSupported {
			return false
		}
		// 有快照但已过期：先看快照本身够不够 —— 够就放行，别因为
		// 「快照旧了」把一个明明有 5000 积分的号拒掉。
		// （2026-12-03 实测 loomy：remaining=5000 却被判「低于保底 10」。）
		if st.remaining > p.creditFloor() {
			return false
		}
		// 快照也不够且已过期：严格模式宁可不动，非严格放行。
		return p.reserveActive() && p.reserveIsStrict()
	}
	// 用 <= 而不是 <：用户明确要求「到 5 及以下就换号，别烧到 0」。
	// 门槛 5 时，余额正好 5 也视为该换 —— 留一次请求的余量，
	// 避免「这次刚好用完最后一次额度」再报错。
	//
	// 比的是「扣掉本快照之后估算消耗」的余额，不是冻住的旧快照值：
	// 轮询最长几小时才更新一次，用旧值判断等于拿过期地图导航。
	return p.effRemainingLocked(st) <= p.creditFloor()
}

// creditFloor 返回当前生效的余额下限：
//   - 保底关闭时就是 CreditsFloor（只挡住余额见底的号）
//   - 保底开启时取 CreditsFloor 与 reserveAmount 的较大者
//
// 这样「保底」只是把门槛抬高，不会把原本的「够用」判断弄乱。
func (p *Pool) creditFloor() float64 {
	p.reserveMu.RLock()
	on, amount := p.reserveOn, p.reserveAmount
	p.reserveMu.RUnlock()
	if on && amount > CreditsFloor {
		return amount
	}
	return CreditsFloor
}

// CreditFloor 是 creditFloor 的公开版本，给「请求前同步查余额」这条路径用：
// 查到余额后需要把门槛值打日志、并和余额比较，那边在 gateway 包里拿不到私有方法。
func (p *Pool) CreditFloor() float64 {
	return p.creditFloor()
}

// NewPool 构造账号池。
func NewPool() *Pool {
	return &Pool{
		state:           make(map[string]*acctState),
		sessions:        newSessionTable(),
		load:            NewUsageScheduler(),
		protectCache:    true,
		cacheKeepRate:   cacheKeepMinHitRate,
		cooldownOnError: true,
	}
}

func key(pid, aid string) string { return pid + "/" + aid }

// Pick 选一个可用账号。exclude 里的账号会被跳过（用于重试时换号）。
//
// 排序优先级：
//  1. 跳过冷却中的账号（全部冷却时退化为「最早恢复」）
//  2. 余额充足（>= CreditsFloor 且有新鲜积分快照）的账号优先于余额不足/未知的
//  3. 同为余额充足时，按 least-used 轮转 —— 让多个号分摊负载
//  4. 只在「用得一样多」的账号之间，才用到期时间打破平局（先到期先上）
//
// 第 3 步先于第 4 步是刻意的：如果让「最早到期」无条件压倒轮转，
// 只要那个号余额充足就会被一直选中，其余账号永远闲置，
// 等于退化成单账号。「轮流用」和「优先用快过期的」要同时成立，
// 所以到期时间只用来决定同负载下的先后，不用来垄断选号。
func (p *Pool) Pick(prov *config.Provider, exclude map[string]bool) *config.Account {
	return p.PickForSession(prov, exclude, "")
}

// PickForSession 按供应商的路由策略挑账号。
//
// sessionKey 为空时退化为无绑定的普通选择。
// 返回的账号已经过：冷却过滤 → 余额过滤 → 策略排序。
func (p *Pool) PickForSession(prov *config.Provider, exclude map[string]bool, sessionKey string) *config.Account {
	if prov == nil {
		log.Printf("[PICK-NIL] %s 无可用账号（候选 %d，模式 %s，排除 %d）",
			prov.ID, len(prov.Accounts), prov.RouteModeOrDefault(), len(exclude))
		return nil
	}

	// 优先账号：只要它可用就一直用它。
	//
	// 这条优先于所有策略，理由是最省的用法：换号会让上游前缀缓存失效，
	// 整段输入从约 10% 计价变全价（实测同一会话 54.9 万 token 差 10 倍）。
	// 把主力号钉死，缓存能长期命中，比多账号分摊省得多。
	//
	// 不可用时（冷却/余额不足/被排除）照常往下走，不会卡死。
	if prov.PreferredAccountID != "" {
		if acct, ok := p.accountUsable(prov, prov.PreferredAccountID, exclude); ok {
			return acct
		}
		log.Printf("[PREFER] 优先账号 %s 当前不可用，退回 %s 策略选号",
			prov.PreferredAccountID, prov.RouteModeOrDefault())
	}

	mode := prov.RouteModeOrDefault()
	// 会话绑定：先看有没有现成的绑定，且该账号仍可用
	if mode == config.RouteSticky && sessionKey != "" {
		if aid := p.sessions.Lookup(sessionKey); aid != "" {
			if acct, ok := p.accountUsable(prov, aid, exclude); ok {
				return acct
			}
			// 账号不可用（冷却/余额不足/被排除）就解绑，重新选
			p.sessions.Unbind(sessionKey)
		}
	}

	// sticky 首次选号：直接取「已绑定会话数最少」的可用账号。
	//
	// 不能用 pickRanked：它做完整比较，全新会话的余额/到期/成功次数完全相同，
	// 最终会退化成「遍历到的第一个」，排序结果用不上。
	if mode == config.RouteSticky {
		if acct := p.pickLeastLoaded(prov, exclude); acct != nil {
			p.sessions.Bind(sessionKey, acct.ID)
			log.Printf("[STICKY] key=%.8s -> %s", sessionKey, acct.ID)
			return acct
		}
	}
	acct := p.pickByMode(prov, exclude, mode)
	if acct != nil && mode == config.RouteSticky && sessionKey != "" {
		p.sessions.Bind(sessionKey, acct.ID)
	}
	return acct
}

// accountUsable 检查指定账号现在能不能用（用于校验已有绑定）。
func (p *Pool) accountUsable(prov *config.Provider, aid string, exclude map[string]bool) (*config.Account, bool) {
	if exclude != nil && exclude[aid] {
		return nil, false
	}
	for _, a := range prov.Accounts {
		if a == nil || a.ID != aid {
			continue
		}
		if !a.IsEnabled() || a.Key() == "" {
			return nil, false
		}
		p.mu.Lock()
		st := p.state[key(prov.ID, aid)]
		now := time.Now()
		if st != nil && now.Before(st.coolUntil) {
			p.mu.Unlock()
			return nil, false
		}
		if st != nil && now.Before(st.riskUntil) {
			p.mu.Unlock()
			return nil, false
		}
		// 凭据已失效：已绑定的会话也要解绑换号，不能让死号继续吃流量。
		if st != nil && st.needRelogin {
			p.mu.Unlock()
			log.Printf("[DEAD] %s 凭据已失效，解绑换号", aid)
			return nil, false
		}
		// 余额低于下限就换号，否则接下来必然失败。
		//
		// 这里连带处理「余额未知」：快照过期在严格模式下同样视为不可用。
		// v1.36.0 前只拦「有新鲜快照且确实低于门槛」，快照一过期就静默放行，
		// 保底形同虚设。
		//
		// 会话已绑定的账号也会走到这里：余额跌破门槛时强制解绑换号。
		// 代价是长对话可能中途换号，换号后上游 prompt cache 会失效一次
		// （上下文由网关侧维护，对话本身不会断）。
		// 严格模式：已绑定的会话也要过统一判据，不达标即解绑换号。
		if p.reserveActive() && p.reserveIsStrict() {
			if ok, why := p.strictAdmit(st, now); !ok {
				log.Printf("[STRICT] %s", p.strictRejectReason(aid, st, why))
				p.mu.Unlock()
				return nil, false
			}
		}
		if st != nil && p.shouldSwitchAway(st, now) {
			// 缓存优先：命中率高的会话换号代价极大。
			//
			// 实测（同一会话 54.9 万 token）：
			//   留在原账号（余额 47，命中 99.9%）→ 等效约 5.5 万 token
			//   切到新账号（余额 1500，命中 0%） → 实际 54.9 万 token
			// 为保住 47 积分而多花 10 倍 token，明显是亏的。
			// 严格模式压过缓存保护：
			// 用户开了严格模式就是明确表态「宁可丢缓存，也不动底仓」。
			// 此时余额跌破门槛一律换号，不再看命中率。
			strictNow := p.reserveActive() && p.reserveIsStrict()
			rate, known := p.CacheHealth(prov.ID, aid)
			if !strictNow && p.cacheProtectOn() && known && rate >= p.cacheKeepRateValue() {
				log.Printf("[RESERVE] %s 余额 %.0f 低于门槛 %.0f，但缓存命中 %.0f%%，继续用（换号会丢缓存）",
					aid, p.effRemainingLocked(st), p.creditFloor(), rate*100)
				// 保持可用：不换号，继续沿用。下面走和正常路径一样的收尾。
				if st == nil {
					st = &acctState{}
					p.state[key(prov.ID, aid)] = st
				}
				st.lastUsed = now
				p.mu.Unlock()
				_ = a
				return a, true
			}
			p.mu.Unlock()
			if strictNow {
				if p.creditUnknown(st, now) {
					log.Printf("[RESERVE] %s 余额未知，严格模式强制换号（忽略缓存保护）", aid)
				} else {
					log.Printf("[RESERVE] %s 余额 %.0f 低于门槛 %.0f，严格模式强制换号（忽略缓存保护）",
						aid, p.effRemainingLocked(st), p.creditFloor())
				}
			} else if p.creditUnknown(st, now) {
				log.Printf("[RESERVE] %s 余额快照过期，解绑换号", aid)
			} else {
				log.Printf("[RESERVE] %s 余额 %.0f 低于门槛 %.0f，解绑换号", aid, p.effRemainingLocked(st), p.creditFloor())
			}
			return nil, false
		}
		if st == nil {
			st = &acctState{}
			p.state[key(prov.ID, aid)] = st
		}
		st.lastUsed = now
		p.mu.Unlock()
		return a, true
	}
	return nil, false
}

// pickByMode 按策略从候选里挑一个。
func (p *Pool) pickByMode(prov *config.Provider, exclude map[string]bool, mode string) *config.Account {
	if mode == config.RouteSticky || mode == config.RouteRotate ||
		mode == config.RouteBalance || mode == config.RouteExpiry {
		return p.pickRanked(prov, exclude, mode)
	}
	return p.pickRanked(prov, exclude, config.RouteSticky)
}

// UnbindSession 在账号失败时解除绑定，下次请求重新选号。
func (p *Pool) UnbindSession(sessionKey string) {
	p.sessions.Unbind(sessionKey)
}

// pickRanked 是核心选择逻辑：过滤冷却与余额 → 按策略排序。
func (p *Pool) pickRanked(prov *config.Provider, exclude map[string]bool, mode string) *config.Account {
	if prov == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	var best *config.Account
	var fallback *config.Account
	var fallbackUntil time.Time
	// lowFallback 记住「余额不足但其它方面可用」的第一个账号。
	// 非严格模式下如果全都不足，就退回用它 —— 旧行为是「不会让用户看到全部不可用」。
	var lowFallback *config.Account

	// creditCoverage：只有当**所有候选**都有新鲜额度时，才允许拿额度来排序。
	//
	// 这是上游 AccountRoutingPolicy.java:107-118 的语义，也是我们曾经的坑：
	// 旧实现逐个账号判 creditsReady，于是在「A 有新鲜快照、B 快照过期」时
	// 直接让 A 压过 B —— 等于把「未知」当成「比 A 少」，
	// 积分刷新一断就会把流量全压到少数几个有数据的号上。
	// 覆盖率不全时统一退回 token/轮转指标，谁也不因「查不到」而吃亏。
	creditCoverage := true
	{
		floor := p.creditFloor()
		checked := 0
		for _, a := range prov.Accounts {
			if a == nil || !a.IsEnabled() || a.Key() == "" {
				continue
			}
			if exclude != nil && exclude[a.ID] {
				continue
			}
			st := p.state[key(prov.ID, a.ID)]
			if st != nil && now.Before(st.coolUntil) {
				continue
			}
			checked++
			if !creditsReady(st, now, floor) {
				creditCoverage = false
				break
			}
		}
		if checked == 0 {
			creditCoverage = false
		}
	}

	// 稳定排序键。
	//
	// 旧实现是两两比较，且用「差距小即平手」的模糊阈值。
	// 模糊关系不满足传递性：负载 A≈B、B≈C、A<C 时，
	// 再叠加速度/成功次数，就可能出现 A 优于 B、B 优于 C、C 又优于 A 的环，
	// 同样的样本仅调整配置顺序就会选出不同账号。
	// 现在先把各项分桶成整数，再按固定优先级做字典序比较，结果稳定可复现。
	type accountRankKey struct {
		creditReady  int
		balanceKnown int
		balancePct   int64
		expiryKnown  int
		expiry       int64
		loadBucket   int64
		speedBucket  int
		successes    int64
		lastUsed     int64
		id           string
	}
	makeRankKey := func(a *config.Account, st *acctState) accountRankKey {
		k := accountRankKey{id: a.ID}
		floor := p.creditFloor()
		ready := creditsReady(st, now, floor)
		// 覆盖率不完整时不比余额充足性：未知不等于不足。
		if creditCoverage && ready {
			k.creditReady = 1
		}
		switch mode {
		case config.RouteBalance:
			if ready {
				k.balanceKnown = 1
				k.balancePct = int64(creditPct(st) * 1000)
			}
		case config.RouteExpiry, config.RouteSticky:
			if ready {
				// 优先比「会真正作废」的窗口，跳过吞吐窗口
				// （小时级/interval 这类到期只是重置，不存在浪费）。
				t := firstExpiringReset(st)
				if t.IsZero() {
					t = creditReset(st)
				}
				if !t.IsZero() {
					k.expiryKnown = 1
					k.expiry = t.UnixNano()
				}
			}
		}
		// 负载按 loadTie 分桶：桶内视为持平，桶间严格有序。
		k.loadBucket = int64(p.load.Load(key(prov.ID, a.ID)) / loadTie)
		// 速度按 1.25 倍分桶：同一桶内视为噪声，桶间快号优先。
		// 样本不足或速度未知的桶为 0，不与有样本的账号硬比。
		if st != nil && st.speedN >= 2 && st.speed > 0 {
			k.speedBucket = int(math.Log(st.speed) / math.Log(1.25))
			if k.speedBucket < 0 {
				k.speedBucket = 0
			}
		}
		if st != nil {
			k.successes = st.successes
			k.lastUsed = st.lastUsed.UnixNano()
		}
		return k
	}
	lessKey := func(x, y accountRankKey) bool {
		if x.creditReady != y.creditReady {
			return x.creditReady > y.creditReady
		}
		switch mode {
		case config.RouteBalance:
			if x.balanceKnown == 1 && y.balanceKnown == 1 && x.balancePct != y.balancePct {
				return x.balancePct < y.balancePct
			}
		case config.RouteExpiry, config.RouteSticky:
			if x.expiryKnown != y.expiryKnown {
				return x.expiryKnown > y.expiryKnown // 到期未知的排后面
			}
			if x.expiryKnown == 1 && x.expiry != y.expiry {
				return x.expiry < y.expiry
			}
		}
		if x.loadBucket != y.loadBucket {
			return x.loadBucket < y.loadBucket
		}
		if x.speedBucket != y.speedBucket {
			return x.speedBucket > y.speedBucket
		}
		if x.successes != y.successes {
			return x.successes < y.successes
		}
		if x.lastUsed != y.lastUsed {
			return x.lastUsed < y.lastUsed
		}
		return x.id < y.id
	}
	var bestKey accountRankKey

	for _, a := range prov.Accounts {
		if a == nil || !a.IsEnabled() || a.Key() == "" {
			continue
		}
		if exclude != nil && exclude[a.ID] {
			continue
		}
		st := p.state[key(prov.ID, a.ID)]
		if st != nil && now.Before(st.riskUntil) {
			// 风控暂停：短期不派活，也不进「最早冷却」兜底，
			// 否则恢复窗口一到又会被选中继续撞。
			continue
		}
		if st != nil && now.Before(st.coolUntil) {
			// 凭据已判死的账号不参与兜底。
			//
			// 它的冷却长达 7 天，而「等它恢复」这件事根本不会发生：
			// refresh token 已被上游吊销，时间过去多久都不会自己变好。
			// 把它记进 fallback 的后果是 —— 当所有健康号都被门槛排除
			// 干净时，best 会退到它头上，白撞一次 401 再换号，用户看到
			// 的就是「网关一直失败」。
			if st.needRelogin {
				continue
			}
			// 冷却中，记下最早恢复的作为兜底
			if fallback == nil || st.coolUntil.Before(fallbackUntil) {
				fallback = a
				fallbackUntil = st.coolUntil
			}
			continue
		}
		// 严格模式统一准入：放最前面，任何不达标的账号直接排除，不留兜底。
		// 这里是所有选号路径的唯一入口，不允许下面再各自判一遍。
		if stx := p.state[key(prov.ID, a.ID)]; p.reserveActive() && p.reserveIsStrict() {
			if ok, why := p.strictAdmit(stx, now); !ok {
				if lowFallback == nil {
					lowFallback = a
				}
				log.Printf("[STRICT] %s", p.strictRejectReason(a.ID, stx, why))
				continue
			}
		}
		// 余额明确不够（或严格模式下余额未知）的账号在候选阶段就剔除。
		//
		// 这一步和下面的 rank 分工不同，别合并：
		//   这里判「够不够用」——低于门槛就是不够，是确定事实，与覆盖率无关；
		//   rank 比「谁更富余」——只有全部候选都有新鲜读数时才可比。
		//
		// 旧实现完全没有这一步，保底只靠函数末尾那一道 strict 检查，
		// 于是非严格模式下余额不足的号照样被选中。
		//
		// 只在这个账号**确实有读数且低于门槛**时剔除；
		// 余额未知交给严格模式决定（非严格视为可用，避免「全部不可用」）。
		if st != nil && !p.creditUnknown(st, now) && p.effRemainingLocked(st) <= p.creditFloor() {
			if lowFallback == nil {
				lowFallback = a
			}
			continue
		}
		// 余额未知 + 严格模式才剔除；但供应商本身不支持查余额时不能剔，
		// 那种「未知」是永久状态，剔掉等于永不起用。
		if st != nil && p.creditUnknown(st, now) && st.creditsSupported && p.reserveActive() && p.reserveIsStrict() {
			continue
		}
		if best == nil {
			best = a
			bestKey = makeRankKey(a, st)
			continue
		}
		if ak := makeRankKey(a, st); lessKey(ak, bestKey) {
			best, bestKey = a, ak
		}
	}

	if best == nil {
		best = fallback
	}
	// 连冷却兜底都没有，说明候选全被余额过滤掉了。
	// 非严格模式退回余额最低门槛的那个（旧行为：不让用户看到「全部不可用」）；
	// 严格模式保持 nil —— 严格模式没有兜底，这是用户明确要求的。
	if best == nil && !(p.reserveActive() && p.reserveIsStrict()) {
		best = lowFallback
	}
	// 严格模式：选出来的账号若也低于保底值，就别派活。
	// 这里覆盖两种情况——正常候选全被过滤掉后退到 fallback，
	// 或者 fallback 本身就是个余额见底的号。
	//
	// 凭据失效的账号无条件拒绝，不受严格模式开关影响：
	// 它跟余额无关，派出去必然 401。之前它靠「余额未知 = 不算不足」
	// 混过了这一关，是「网关一直失败」的直接原因。
	if best != nil {
		bst := p.state[key(prov.ID, best.ID)]
		if bst != nil && bst.needRelogin {
			log.Printf("[DEAD] %s 凭据已失效，跳过派活", best.ID)
			return nil
		}
		if p.reserveActive() && p.reserveIsStrict() {
			if p.accountBelowReserve(bst, now) {
				return nil
			}
		}
	}
	if best != nil {
		st := p.state[key(prov.ID, best.ID)]
		if st == nil {
			st = &acctState{}
			p.state[key(prov.ID, best.ID)] = st
		}
		st.lastUsed = now
	}
	return best
}

// creditsReady 判断账号的积分快照是否可用参与排序：
// 必须有新鲜快照，且余额不低于下限。没有快照时不参与积分排序，
// 退回到原有的 least-used 行为，避免因为查不到积分就改变选号结果。
func creditsReady(st *acctState, now time.Time, floor float64) bool {
	if st == nil || st.creditsAt.IsZero() {
		return false
	}
	if now.Sub(st.creditsAt) > creditsStale {
		return false
	}
	// 用扣减估算消耗后的余额：排序时也不能拿冻住的旧值。
	return effRemaining(st) >= floor
}

// creditPct 返回账号剩余额度比例（0~1）。无数据时返回 2（排后面）。
func creditPct(st *acctState) float64 {
	if st == nil || st.creditTotal <= 0 {
		return 2
	}
	return effRemaining(st) / st.creditTotal
}

// isThroughputWindow 判断一个额度窗口是不是「吞吐窗口」而不是会过期的积分。
//
// 对齐上游 AccountRoutingPolicy 的判据：
//
//	名字含 hour / 等于 interval / primary_window / five_hour → 吞吐窗口
//
// 为什么必须区分：吞吐窗口（如 MiniMax 的 interval、Codex 的 primary_window）
// 到期就重置，剩余额度不会作废；而积分池（如 WorkBuddy 的资源包）
// 到期是真的作废。expiry 策略的意图是「把要作废的先用掉」，
// 把吞吐窗口也当成要作废的，会导致明明刚重置的账号被优先打爆。
func isThroughputWindow(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if strings.Contains(n, "hour") {
		return true
	}
	switch n {
	case "interval", "primary_window", "five_hour":
		return true
	}
	return false
}

// firstExpiringReset 取账号「第一个会真正作废」的额度窗口重置时间。
//
// 跳过吞吐窗口；没有这样的窗口时返回零值（表示这个号的额度不会过期，
// expiry 策略下应排后面）。
func firstExpiringReset(st *acctState) time.Time {
	if st == nil || st.allowance == nil {
		return time.Time{}
	}
	for _, w := range st.allowance.Windows {
		if w.Aside || isThroughputWindow(w.Name) {
			continue
		}
		if t := ParseResetAny(w.ResetAt); !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// creditReset 取账号的额度重置时间，未知返回零值。
func creditReset(st *acctState) time.Time {
	if st == nil {
		return time.Time{}
	}
	return st.resetAt
}

// SetCredits 写入一个账号的积分快照。remaining 是当前可用余额，
// resetAt 是最近一次额度重置/到期时间。由后台刷新任务调用。
func (p *Pool) SetCredits(pid, aid string, remaining float64, resetAt time.Time) {
	p.SetCreditsFull(pid, aid, remaining, 0, resetAt)
}

// SetCreditsFull 额外记录周期总额度，供「用量均衡」策略计算比例。
func (p *Pool) SetCreditsFull(pid, aid string, remaining, total float64, resetAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil {
		st = &acctState{}
		p.state[key(pid, aid)] = st
	}
	st.remaining = remaining
	st.creditTotal = total
	st.resetAt = resetAt
	st.creditsAt = time.Now()
	// 能写进来就说明这家支持查询余额
	st.creditsSupported = true
	// 新快照已经包含了此前所有消耗，估算值必须清零。
	// 不清的话会「重复扣减」：真实余额 70 再减掉已花掉的 30，算成 40，
	// 于是账号被过早判为余额不足、无谓地换号丢缓存。
	st.spentSinceSnap = 0
}

// SetAllowance 保存账号的完整额度快照（窗口明细），供面板展示。
func (p *Pool) SetAllowance(pid, aid string, al *Allowance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil {
		st = &acctState{}
		p.state[key(pid, aid)] = st
	}
	st.allowance = al
}

// AllowanceOf 读取账号的额度快照。
func (p *Pool) AllowanceOf(pid, aid string) *Allowance {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil {
		return nil
	}
	return st.allowance
}

// Success 记录一次成功。
func (p *Pool) Success(pid, aid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil {
		st = &acctState{}
		p.state[key(pid, aid)] = st
	}
	st.failures = 0
	st.coolUntil = time.Time{}
	st.lastFailure = ""
	st.needRelogin = false
	st.riskUntil = time.Time{}
	st.riskReason = ""
	st.successes++
	st.lastUsed = time.Now()
}

// RecordSpeed 记一次成功请求的生成速度（tokens/秒），用 EWMA 平滑。
// 样本太短（<50 token）噪声大，直接不要。
func (p *Pool) RecordSpeed(pid, aid string, tokens int, elapsed time.Duration) {
	if tokens < 50 || elapsed <= 0 {
		return
	}
	rate := float64(tokens) / elapsed.Seconds()
	if rate <= 0 || rate > 10000 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil {
		st = &acctState{}
		p.state[key(pid, aid)] = st
	}
	if st.speedN == 0 {
		st.speed = rate
	} else {
		st.speed = st.speed*0.7 + rate*0.3
	}
	st.speedN++
	st.lastSpeedAt = time.Now()
}

// SpeedOf 返回账号的 EWMA 生成速度与是否有足够样本。
func (p *Pool) SpeedOf(pid, aid string) (float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil || st.speedN < 2 || st.speed <= 0 {
		return 0, false
	}
	return st.speed, true
}

// MarkRiskPause 让账号在 d 时间内退出轮换（上游风控/异常环境）。
func (p *Pool) MarkRiskPause(pid, aid, reason string, d time.Duration) {
	if d <= 0 {
		d = 10 * time.Minute
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil {
		st = &acctState{}
		p.state[key(pid, aid)] = st
	}
	until := time.Now().Add(d)
	if until.After(st.riskUntil) {
		st.riskUntil = until
	}
	st.riskReason = reason
}

// looksLikeRisk 判断上游错误体是否属于账号风控/异常环境，而不是普通的
// 参数错误或限流。命中后只做短期暂停，不做永久拉黑。
func looksLikeRisk(text string) bool {
	for _, kw := range []string{"风控", "风险", "异常环境", "登录异常", "验证环境",
		"verify", "verification", "captcha", "suspicious", "unusual activity",
		"risk control", "risk_control", "security check"} {
		if strings.Contains(text, kw) {
			return true
		}
	}
	return false
}

// Fail 记录一次失败，并按状态码决定冷却时长。
//
// 只知道状态码时用这个；如果手上有 429 的响应体，
// 请用 FailWithBody —— 它能区分「额度用尽」与「窗口限流」。
func (p *Pool) Fail(pid, aid string, status int, reason string) {
	p.fail(pid, aid, status, reason, "")
}

// FailWithBody 与 Fail 相同，但会解析 429 响应体来决定冷却时长。
//
// 为什么要区分：实测 451 次 429 全部是 code 14018「额度已用尽」，
// 那是不会自愈的状态。按限流冷却 2 分钟的话，
// 每 2 分钟就会拿一个没额度的号去打一次上游，纯浪费。
func (p *Pool) FailWithBody(pid, aid string, status int, reason, errBody string) {
	p.fail(pid, aid, status, reason, errBody)
}

func (p *Pool) fail(pid, aid string, status int, reason, errBody string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil {
		st = &acctState{}
		p.state[key(pid, aid)] = st
	}
	st.failures++
	st.lastFailure = reason

	// 冷却可关：关掉后账号出错也不进入冷却，下次照样可能被选中。
	// 好处是单账号场景不会因一次抖动就被晾着；坏处是死号会被反复重试。
	if !p.cooldownOnErrorOn() {
		return
	}

	// 账号风险暂停：上游明确说风控/异常环境/需要验证时，短期不再派活。
	// 这类错误继续撞只会让风控窗口变长，与普通 401/429 的恢复规律不同。
	if status == 400 || status == 401 || status == 403 || status == 429 {
		if looksLikeRisk(strings.ToLower(errBody + " " + reason)) {
			until := time.Now().Add(10 * time.Minute)
			if until.After(st.riskUntil) {
				st.riskUntil = until
			}
			if st.riskReason == "" {
				st.riskReason = "上游风控/异常环境，暂停 10 分钟"
			}
		}
	}

	var cool time.Duration
	switch {
	case (status == 401 || status == 403) && authFailureIsActuallyRateLimit(errBody):
		// 401/403 但内容是限流文案 —— 按限流处理，不能当凭据失效。
		// 否则一次上游误报就把账号冻 30 分钟起步（小浣熊那边就是这样卡住的）。
		cool = coolRateLimit
	case status == 401 || status == 403:
		cool = coolAuth
	case status == 429:
		cool = coolRateLimit
		now := time.Now()
		switch {
		case IsCreditExhausted(errBody):
			// 额度用尽：不会自己恢复。用冷却凭据的时长，
			// 等用户充值或额度周期重置后再试。
			st.coolUntil = now.Add(coolDeadCredential)
			st.lastFailure = "额度已用尽"
			return
		default:
			// 真正的窗口限流：冷却到上游给出的重置时刻。
			if reset := QuotaWindowResetAt(errBody, now); !reset.IsZero() {
				st.coolUntil = reset
				st.lastFailure = "频率限制，等待窗口重置"
				return
			}
		}
	case status >= 500:
		cool = coolServer
	default:
		cool = coolNetwork
	}
	// 连续失败越多次，冷却越久（上限 8 倍）
	mult := st.failures
	if mult > 8 {
		mult = 8
	}
	// 凭据失效不会自愈：401/403 连续 3 次就按「长期失效」处理，冷却 7 天。
	//
	// 为什么不是首次就判死：单个 401 也可能来自瞬时故障，
	// 一次就冻 7 天代价太大。连续 3 次才是足够可靠的信号。
	//
	// 积分刷新那条路径另有一套更快的判定（见 gateway.credits_refresh）：
	// 它 90 秒一轮，等 3 次会白刷 6 分钟，所以在那里用 MarkNeedRelogin 直接打标。
	if (status == 401 || status == 403) && st.failures >= 3 && !authFailureIsActuallyRateLimit(errBody) {
		st.coolUntil = time.Now().Add(coolDeadCredential)
		st.needRelogin = true
		return
	}
	st.coolUntil = time.Now().Add(cool * time.Duration(mult))
}

// Reset 清空某个账号的冷却状态。
// MarkNeedRelogin 供检测接口在确认账号失效时打标。
func (p *Pool) MarkNeedRelogin(pid, aid string, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil {
		st = &acctState{}
		p.state[key(pid, aid)] = st
	}
	st.needRelogin = on
	if on {
		st.coolUntil = time.Now().Add(coolDeadCredential)
	}
}

func (p *Pool) Reset(pid, aid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.state, key(pid, aid))
}

// ResetCreditSnapshots 丢弃所有账号的余额基线。
//
// 面板「清零账号用量」后调用：不清基线的话，下一次额度刷新会把
// 「清零前 → 现在」的整段余额下降量重新记进刚清零的统计。
func (p *Pool) ResetCreditSnapshots() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, st := range p.state {
		if st == nil {
			continue
		}
		st.creditsAt = time.Time{}
		st.spentSinceSnap = 0
	}
}

// Snapshot 导出全部账号健康状态，供管理接口展示。
func (p *Pool) Snapshot() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	out := make([]map[string]any, 0, len(p.state))
	for k, st := range p.state {
		row := map[string]any{
			"key":       k,
			"successes": st.successes,
			"failures":  st.failures,
		}
		if !st.lastUsed.IsZero() {
			row["lastUsedSec"] = int64(now.Sub(st.lastUsed).Seconds())
		}
		if now.Before(st.coolUntil) {
			row["cooling"] = true
			row["coolRemainSec"] = int64(st.coolUntil.Sub(now).Seconds())
		}
		if st.lastFailure != "" {
			row["lastFailure"] = st.lastFailure
		}
		if st.needRelogin {
			row["needRelogin"] = true
		}
		if st.speedN > 0 {
			row["speedTps"] = float64(int(st.speed*10+0.5)) / 10
			row["speedSamples"] = st.speedN
		}
		if now.Before(st.riskUntil) {
			row["riskPaused"] = true
			row["riskRemainSec"] = int64(st.riskUntil.Sub(now).Seconds())
			row["riskReason"] = st.riskReason
		}
		if !st.creditsAt.IsZero() {
			// creditsRemaining 报「扣掉估算消耗后」的有效余额 ——
			// 面板要显示的是「现在还能花多少」，不是几小时前的快照值。
			// 快照原值与估算消耗分开给出，便于判断数字为什么和上游对不上。
			row["creditsRemaining"] = effRemaining(st)
			row["creditsSnapshot"] = st.remaining
			if st.spentSinceSnap > 0 {
				row["creditsSpentSinceSnap"] = st.spentSinceSnap
			}
			row["creditsAgeSec"] = int64(now.Sub(st.creditsAt).Seconds())
			row["creditsReady"] = creditsReady(st, now, p.creditFloor())
			if !st.resetAt.IsZero() {
				row["creditsResetAt"] = st.resetAt.Format("2006-01-02 15:04")
			}
		}
		out = append(out, row)
	}
	return out
}

// Stats 是进程级的计数（供状态接口）。
type Stats struct {
	Requests atomic.Int64
	Errors   atomic.Int64
	Retries  atomic.Int64
	Switches atomic.Int64
}

// pickLeastLoaded 取「已绑定会话数最少」的可用账号，用于 sticky 首次选号。
// 完全跳过冷却中、被排除、余额不足的账号。
// fasterAccount 只在两边都有足够速度样本时比较，避免拿一个样本的偶然值
// 打破同负载平局。没有样本时保持原顺序。
func fasterAccount(a, b *acctState) bool {
	if a == nil || b == nil || a.speedN < 2 || b.speedN < 2 {
		return false
	}
	return a.speed > 0 && b.speed > 0 && a.speed > b.speed
}

func (p *Pool) pickLeastLoaded(prov *config.Provider, exclude map[string]bool) *config.Account {
	if prov == nil {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	var best *config.Account
	var bestSt *acctState
	bestLoad := -1
	var fallback *config.Account
	for _, a := range prov.Accounts {
		if a == nil || !a.IsEnabled() || a.Key() == "" {
			continue
		}
		if exclude != nil && exclude[a.ID] {
			continue
		}
		st := p.state[key(prov.ID, a.ID)]
		if st != nil && now.Before(st.coolUntil) {
			continue
		}
		if st != nil && now.Before(st.riskUntil) {
			continue
		}
		// 凭据已失效的账号直接排除：它不可能成功，不该占用会话绑定位。
		if st != nil && st.needRelogin {
			continue
		}
		if p.shouldSwitchAway(st, now) {
			continue
		}
		if fallback == nil {
			fallback = a
		}
		// 严格模式统一准入：新会话选号同样不允许绕过。
		if stx := p.state[key(prov.ID, a.ID)]; p.reserveActive() && p.reserveIsStrict() {
			if ok, why := p.strictAdmit(stx, now); !ok {
				log.Printf("[STRICT] 新会话排除 %s", p.strictRejectReason(a.ID, stx, why))
				continue
			}
		}
		// 新会话门槛：余额达到 minSessionCredits 的账号优先。
		//
		// 为什么单独一档：新会话本来没有缓存可保，
		// 此时「挑余额厚的号」比「挑负载最轻的号」更值 ——
		// 会话一旦开头绑在低余额号上，中途换号就得重建缓存。
		if minC := p.sessionCreditsValue(); minC > 0 {
			st := p.state[key(prov.ID, a.ID)]
			if st != nil && !p.creditUnknown(st, now) && p.effRemainingLocked(st) < minC {
				continue
			}
		}

		load := p.sessions.loadOf(a.ID)
		if bestLoad < 0 || load < bestLoad || (load == bestLoad && fasterAccount(st, bestSt)) {
			best, bestSt, bestLoad = a, st, load
		}
	}
	// 严格模式：所有账号都低于保底值时，一个都不给。
	// 注意 fallback 里记的是「第一个可用账号」，与余额无关，
	// 所以这里必须显式判断，不能指望 fallback 为 nil。
	if best == nil && p.reserveActive() && p.reserveIsStrict() {
		if fallback != nil && p.accountBelowReserve(p.state[key(prov.ID, fallback.ID)], now) {
			p.mu.Unlock()
			return nil
		}
	}
	if best != nil {
		st := p.state[key(prov.ID, best.ID)]
		if st == nil {
			st = &acctState{}
			p.state[key(prov.ID, best.ID)] = st
		}
		st.lastUsed = now
	}
	// 严格模式：返回前再过一次统一判据，任何路径都不许绕过，也不留兜底。
	if best == nil && fallback != nil && p.reserveActive() && p.reserveIsStrict() {
		if ok, why := p.strictAdmit(p.state[key(prov.ID, fallback.ID)], now); !ok {
			log.Printf("[STRICT] 兜底也被拒 %s", p.strictRejectReason(fallback.ID, p.state[key(prov.ID, fallback.ID)], why))
			fallback = nil
		}
	}
	p.mu.Unlock()
	if best != nil {
		return best
	}
	return fallback
}

// NeedRelogin 返回某账号是否已被标记为「需要重新登录」。
func (p *Pool) NeedRelogin(pid, aid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	return st != nil && st.needRelogin
}

// LastRemaining 返回该账号上一次快照里的余额。
// ok=false 表示还没有过快照，调用方不该用它算差值。
// effRemaining 是包级版本的「扣减后余额」，给不持有 p.mu 的纯函数用
// （creditsReady / creditPct 只读单个 st，不涉及其它账号，无需锁）。
func effRemaining(st *acctState) float64 {
	if st == nil {
		return 0
	}
	v := st.remaining - st.spentSinceSnap
	if v < 0 {
		return 0
	}
	return v
}

// effRemainingLocked 返回扣掉估算消耗后的余额。调用方必须已持有 p.mu。
//
// 抽出来是为了让三处保底判断（shouldSwitchAway / accountBelowReserve /
// pickRanked 的候选剔除）用完全相同的口径 —— 之前它们各自读 st.remaining，
// 改一处漏两处就会出现「某个路径还在用枯号」。
func (p *Pool) effRemainingLocked(st *acctState) float64 {
	if st == nil {
		return 0
	}
	v := st.remaining - st.spentSinceSnap
	if v < 0 {
		return 0
	}
	return v
}

// AddSpent 记录「快照之后又花掉多少」，供保底判断扣减。
//
// 由请求收尾处调用（拿到真实 token 数之后）。单位与 remaining 一致。
// 只累加正数：token 数为 0 的失败请求不该影响余额估算。
func (p *Pool) AddSpent(pid, aid string, amount float64) {
	if amount <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil || st.creditsAt.IsZero() {
		// 没有基准快照就没法扣减 —— 记了也无从比较，直接忽略。
		return
	}
	st.spentSinceSnap += amount
}

// EffectiveRemaining 返回「扣掉本快照之后的估算消耗」的可用余额。
//
// 这是保底判断该用的数，而不是裸的 st.remaining：
// 后台轮询最长可能几小时才拿到新余额，期间 remaining 是冻住的旧数，
// 用它做判断会让「门槛 50」在十几次请求内被烧穿。
func (p *Pool) EffectiveRemaining(pid, aid string) (float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil || st.creditsAt.IsZero() {
		return 0, false
	}
	v := st.remaining - st.spentSinceSnap
	if v < 0 {
		v = 0
	}
	return v, true
}

func (p *Pool) LastRemaining(pid, aid string) (float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil || st.creditsAt.IsZero() {
		return 0, false
	}
	return st.remaining, true
}

// NeedsRelogin 判断账号是否已被标记为「需要重新登录」。
//
// 用途：积分刷新这类周期性任务据此跳过死号，
// 避免每轮都对着一个不可能成功的账号打一次请求（线上曾累积 882 条 401）。
// 用户重新登录后由 MarkNeedRelogin(false) 或 Success() 清除。
func (p *Pool) NeedsRelogin(pid, aid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	return st != nil && st.needRelogin
}

// ReserveLoad 为某个账号占一个在途名额，返回释放函数。
//
// 用途：请求真正发出前后各调用一次，让调度器知道「这个号正在跑」。
// 不占用的话，并发首请求会全压到同一个「此刻最轻」的号上。
//
// 释放函数幂等，且必须调用 —— 否则名额泄漏，该号会被永久低估价值。
func (p *Pool) ReserveLoad(pid, aid string) func(tokens float64) {
	ref := key(pid, aid)
	_, release, ok := p.load.PickAndReserve([]string{ref})
	if !ok {
		return func(float64) {}
	}
	return release
}

// ChargeLoad 直接给账号记一次消耗（没有走 ReserveLoad 的场景）。
func (p *Pool) ChargeLoad(pid, aid string, tokens float64) {
	p.load.Charge(key(pid, aid), tokens)
}

// LoadOf 返回账号当前负载，供诊断与面板展示。
func (p *Pool) LoadOf(pid, aid string) float64 {
	return p.load.Load(key(pid, aid))
}

// RecordCacheRate 由网关在记账时调用，记录账号的缓存命中情况。
func (p *Pool) RecordCacheRate(pid, aid string, cacheRead, prompt int64, known bool) {
	recordCacheRate(pid, aid, cacheRead, prompt, known)
}

// SetSwitchPolicy 应用换号策略（面板改完即时生效）。
func (p *Pool) SetSwitchPolicy(protectCache bool, cacheKeepRate float64, cooldownOnError bool) {
	p.policyMu.Lock()
	defer p.policyMu.Unlock()
	p.protectCache = protectCache
	if cacheKeepRate > 0 && cacheKeepRate <= 1 {
		p.cacheKeepRate = cacheKeepRate
	} else {
		p.cacheKeepRate = cacheKeepMinHitRate
	}
	p.cooldownOnError = cooldownOnError
}

func (p *Pool) cacheProtectOn() bool {
	p.policyMu.RLock()
	defer p.policyMu.RUnlock()
	return p.protectCache
}

func (p *Pool) cacheKeepRateValue() float64 {
	p.policyMu.RLock()
	defer p.policyMu.RUnlock()
	return p.cacheKeepRate
}

func (p *Pool) cooldownOnErrorOn() bool {
	p.policyMu.RLock()
	defer p.policyMu.RUnlock()
	return p.cooldownOnError
}

// CreditsOf 返回账号当前的余额快照，供面板展示。
func (p *Pool) CreditsOf(pid, aid string) (float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil || st.creditsAt.IsZero() {
		return 0, false
	}
	return st.remaining, true
}

// CreditsAge 返回余额快照的年龄，供「按需定向刷新」判断要不要补一次。
//
// ok=false 表示从来没有过快照 —— 这种账号最该刷，调用方必须能区分
// 「刚刷过（年龄很小）」和「压根没刷过（年龄未知）」，
// 否则无快照的号会被当成永远新鲜，一次都不会去刷。
func (p *Pool) CreditsAge(pid, aid string) (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state[key(pid, aid)]
	if st == nil || st.creditsAt.IsZero() {
		return 0, false
	}
	return time.Since(st.creditsAt), true
}

// ResetSessions 清空会话绑定表。
// 选号规则改动后调用，避免旧绑定把请求继续钉在原来的账号上。
func (p *Pool) ResetSessions() {
	p.sessions.Reset()
}

// SetSessionCredits 设置新会话最低余额门槛（0 = 不限制）。
func (p *Pool) SetSessionCredits(min float64) {
	p.policyMu.Lock()
	p.minSessionCredits = min
	p.policyMu.Unlock()
}

func (p *Pool) sessionCreditsValue() float64 {
	p.policyMu.RLock()
	defer p.policyMu.RUnlock()
	return p.minSessionCredits
}
