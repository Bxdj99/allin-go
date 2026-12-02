package gateway

import (
	"context"
	"log"
	"sync"
	"time"

	"allin/internal/provider"
)

// 按需定向刷新：请求真正落到某个账号身上时，只给这一个账号补一次余额。
//
// 背景（2026-12-02 实测）：
// 后台全量轮询是 13 个账号一起排队查，遇到 401 死号单次就要 9.4 秒
// （http2: timeout awaiting response headers），一轮下来可能几分钟到几小时。
// 这段时间里 remaining 是个冻住的旧数，保底判断等于拿过期地图导航 ——
// 用户看到「余额 105，门槛 50」以为还能跑，实际十几次请求就把 105 烧穿。
//
// spentSinceSnap 已经按 token 记账兜住了大部分场景，但它有两个缺口：
//   1) 没有基准快照的账号（creditsAt 为零值）完全不记账；
//   2) 多个并发请求同时在飞时，每个请求各自按自己的 token 估算，
//      估算值与上游计费口径存在偏差，飞得越多偏得越远。
//
// 这里补上的正是「请求发生时余额是新鲜的」这件事：
// 活跃账号的余额年龄超过 onDemandFreshTTL 就异步刷一次，
// 不阻塞当前请求（活号实测 0.27 秒，但绝不把用户放在等待线上）。

const (
	// onDemandFreshTTL 是「余额算新鲜」的阈值。
	//
	// 取 60 秒而不是后台的 2 分钟：单次请求消耗 10~20 分，
	// 2 分钟的旧账在重度使用下已经能烧掉一半门槛，60 秒才有实际意义。
	onDemandFreshTTL = 60 * time.Second

	// onDemandMinInterval 是同一账号两次按需刷新的最小间隔。
	//
	// 连着 10 个请求打同一个号时，不去重就会发 10 次并发查询，
	// 直接把上游额度接口打成限流。60 秒内只允许一个飞行中的刷新。
	onDemandMinInterval = 60 * time.Second

	// onDemandTimeout 是单次按需刷新的上限。
	//
	// 远小于后台的 180 秒：这是个后台任务，卡住就应该早点放弃，
	// 把机会留给下一个请求，而不是占着 goroutine 硬等。
	onDemandTimeout = 15 * time.Second
)

// onDemandGuard 记录每个账号最近一次按需刷新的时间，用于去重。
type onDemandGuard struct {
	mu   sync.Mutex
	last map[string]time.Time
}

var odGuard = &onDemandGuard{last: make(map[string]time.Time)}

// tryClaim 判断现在能不能给这个账号发起一次按需刷新。
// 返回 false 表示刚刷过或正在刷，直接跳过。
func (g *onDemandGuard) tryClaim(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t, ok := g.last[key]; ok && now.Sub(t) < onDemandMinInterval {
		return false
	}
	g.last[key] = now
	return true
}

// refreshCreditsOnDemand 在请求已选中账号、即将发出之前调用。
//
// 它做的判断很轻：只看这个账号的余额快照有多旧，够新就直接返回。
// 需要刷新时起一个 goroutine，当前请求照常往下走，不等结果。
//
// 为什么不等：活号 0.27 秒、卡死号 9.4 秒。等 0.27 秒没意义
// （spentSinceSnap 已经够准），等 9.4 秒会直接毁掉首字延迟。
// 异步刷新的收益在**下一轮**兑现，这才是正确的兑现时点。
func (s *Server) refreshCreditsOnDemand(providerID, accountID string) {
	if !provider.SupportsAllowance(providerID) {
		return
	}
	if s.pool.NeedsRelogin(providerID, accountID) {
		return
	}

	// 余额还新鲜就什么都不做。这是绝大多数请求走的分支，零开销。
	if age, ok := s.pool.CreditsAge(providerID, accountID); ok && age < onDemandFreshTTL {
		return
	}

	key := providerID + "/" + accountID
	if !odGuard.tryClaim(key, time.Now()) {
		return
	}

	// 从配置里捞这个账号的凭据。捞不到就放弃，不要拿不准的数据去刷。
	acc := s.allowanceAccount(providerID, accountID)
	if acc == nil {
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), onDemandTimeout)
		defer cancel()

		al, err := provider.FetchAllowance(ctx, providerID, acc)
		if err != nil {
			// 失败保持沉默：后台轮询已经在负责刷屏与退避，
			// 这里再喊一遍只会把日志灌满。
			if isAuthError(err) {
				s.pool.Fail(providerID, accountID, 401, "额度接口鉴权失败")
			}
			return
		}
		if al == nil || al.IsEmpty() {
			return
		}
		remaining, ok := al.BestRemaining()
		if !ok {
			return
		}
		// 只有百分比的家（Codex/Copilot/MiniMax）不能当积分参与保底比较。
		if al.PercentOnly() {
			return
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
		log.Printf("[CREDITS-OD] %s/%s 按需刷新 -> 余额 %.0f", providerID, accountID, remaining)
	}()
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
