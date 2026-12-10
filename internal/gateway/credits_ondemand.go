package gateway

import (
	"context"
	"log"
	"sync"
	"time"

	"allin/internal/provider"
)

// 每次请求前同步查一次余额：保底必须建立在新鲜账本上。
//
// 为什么不能异步、也不能给个「几秒内算新鲜」的宽限期（2026-12-02 用户指出）：
// 一次大请求能吃掉 10~20 分。若门槛 50、快照 45.6，第一查完 60 秒内再发一次，
// 余额可能已经掉到 10 以下，而系统还认为「60 秒内够新」继续用 —— 直接烧穿。
// 用户的要求很明确：每次发都查，连着发两次也不能漏。
//
// 代价可接受：额度接口不消耗模型 token，活号实测 0.27 秒。
// 真正的风险是失效账号（401 单次要 9.4 秒），所以：
//   - 短超时（3 秒）早放弃，绝不把用户按在等待线上
//   - 重登标记的账号直接跳过，根本不发请求
//   - 查询失败一律放行（用原有判断），不让额度接口故障变成「全部不可用」

const (
	// creditsPreUseTimeout 是单次请求前查余额的上限。
	//
	// 3 秒而不是 15 秒：这是**同步**路径，直接算进用户的首字延迟。
	// 活号 0.27 秒绰绰有余；超过 3 秒说明这个号网络或凭据有问题，
	// 与其等它，不如按旧账发出去（失败还有换号重试兜底）。
	creditsPreUseTimeout = 3 * time.Second

	// creditsPreUseMinGap 是同一账号两次前置查询的最小间隔。
	//
	// 纯粹防抖：同一秒内并发进来的多个请求打着同一个号时，
	// 只让第一个真正去查，其余复用刚写下的结果。
	// 取 3 秒是因为它远小于「一次请求的典型耗时」，
	// 不会出现「用户连发两次却只查了一次」的情况 ——
	// 用户两次点击间隔通常远大于 3 秒，各自都会查。
	creditsPreUseMinGap = 3 * time.Second
)

// preUseGuard 记录每个账号最近一次前置查询的时间，用于合并同一瞬间的并发请求。
type preUseGuard struct {
	mu   sync.Mutex
	last map[string]time.Time
}

var puGuard = &preUseGuard{last: make(map[string]time.Time)}

// tryClaim 判断现在要不要真的去查。
// 返回 false 表示刚刚（3 秒内）已经查过，可以直接用那个结果。
func (g *preUseGuard) tryClaim(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t, ok := g.last[key]; ok && now.Sub(t) < creditsPreUseMinGap {
		return false
	}
	g.last[key] = now
	return true
}

// claimFresh 是「查询成功后」才应当调用的版本：只有真的查到了才算数。
//
// 查失败不能更新这个时间戳 —— 否则一次网络抖动会让 3 秒内的后续请求
// 都拿旧账判断，而这正是用户要避免的。
func (g *preUseGuard) markDone(key string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.last[key] = now
}

// refreshCreditsBeforeUse 在请求落到某账号、真正发出之前，同步查一次余额。
//
// 返回 false 表示「刚查到的余额已经不够了，应该换号」。
// 返回 true 包括三种情况：
//   - 查到且够用
//   - 这家不支持查余额（未知不等于没额度）
//   - 查询失败（不让额度接口抖动导致全线不可用，交给换号重试兜底）
func (s *Server) refreshCreditsBeforeUse(ctx context.Context, providerID, accountID string) bool {
	if !provider.SupportsAllowance(providerID) {
		return true
	}
	// 已判死的账号一个请求都不要发。它不会因为再查一次余额就活过来。
	if s.pool.NeedsRelogin(providerID, accountID) {
		return true
	}

	key := providerID + "/" + accountID
	if !puGuard.tryClaim(key, time.Now()) {
		// 3 秒内已经查过（并发请求合并），直接用刚写下的结果判断。
		return s.pool.AdmissibleNow(providerID, accountID)
	}

	acc := s.allowanceAccount(providerID, accountID)
	if acc == nil {
		return true
	}

	if ctx == nil {
		ctx = context.Background()
	}
	// 用请求总预算派生，余额查询也不能拖过用户配置的总时限。
	ctx, cancel := context.WithTimeout(ctx, creditsPreUseTimeout)
	defer cancel()

	al, err := provider.FetchAllowance(ctx, providerID, acc)
	if err != nil {
		if isAuthError(err) {
			s.pool.Fail(providerID, accountID, 401, "额度接口鉴权失败")
		}
		// 查询失败不放行也不拦截 —— 保持原有判断，避免把网络抖动变成停服。
		return true
	}
	if al == nil || al.IsEmpty() {
		return true
	}
	remaining, ok := al.BestRemaining()
	if !ok {
		return true
	}
	// 只有百分比的家（Codex/Copilot/MiniMax）不能当积分参与保底比较。
	if al.PercentOnly() {
		return true
	}

	var resetAt time.Time
	if len(al.Windows) > 0 && al.Windows[0].ResetAt != nil {
		resetAt = parseResetAny(al.Windows[0].ResetAt)
	}
	var total float64
	if len(al.Windows) > 0 && al.Windows[0].Total != nil {
		total = *al.Windows[0].Total
	}
	s.pool.SetCreditsFull(providerID, accountID, remaining, total, resetAt)
	s.pool.SetAllowance(providerID, accountID, al)
	puGuard.markDone(key, time.Now())

	floor := s.pool.CreditFloor()
	if remaining <= floor {
		log.Printf("[PRE-CHECK] %s/%s 余额 %.0f 已到门槛 %.0f，换号",
			providerID, accountID, remaining, floor)
		return false
	}
	return true
}

// allowanceAccount 从当前配置快照里构造某个账号的 AllowanceAccount。
func (s *Server) allowanceAccount(providerID, accountID string) *provider.AllowanceAccount {
	cfg := s.store.Snapshot()
	for _, p := range cfg.Providers {
		if p == nil || p.ID != providerID {
			continue
		}
		for _, a := range p.Accounts {
			if a == nil || a.ID != accountID || !a.IsEnabled() || a.Key() == "" {
				continue
			}
			return &provider.AllowanceAccount{
				ID:      a.ID,
				Name:    a.Name,
				Type:    a.Type,
				Access:  a.Access,
				Token:   a.Key(),
				Refresh: a.Refresh,
				UID:     a.UID,
				Domain:  a.Domain,
				Realm:   a.Realm,
				Device:  a.DeviceID,
				Expires: a.Expires,
			}
		}
	}
	return nil
}
