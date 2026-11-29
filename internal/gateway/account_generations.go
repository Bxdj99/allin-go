package gateway

import (
	"encoding/json"
	"sync"

	"allin/internal/config"
)

// 账号代际追踪。
//
// 移植自上游 AccountGenerations.java。
//
// 解决的问题：配置里的账号会被各种流程改写（积分刷新回写、签到回写、
// token 续期、面板编辑）。有些改动只是「展示信息」（名字、模型清单、
// 签到日期），有些是「凭据真的换了」（access/refresh/expires）。
//
// 判断错会出事：
//   - 把展示改动当成凭据更换 → 无谓地重新绑定会话、丢缓存；
//   - 把凭据更换当成展示改动 → 继续用已经失效的旧 token 请求。
//
// 所以这里维护两个版本号：
//   Revision    —— 账号状态任何变化都会 +1
//   Incarnation —— 只有「凭据相关字段」变化才 +1
//
// 另外还要处理「重复」：同一 provider 下出现两个相同 id 的账号，
// 说明配置被写坏了，此时这个 id 一律不参与判定（宁可不认，也别认错）。

// accountGeneration 是一条账号记录。
type accountGeneration struct {
	// state 是去掉展示字段后的账号状态。
	state string
	// credState 是「只看凭据」的状态摘要。
	// 只有它变化才推进 incarnation。
	credState   string
	revision    int64
	incarnation int64
}

// AccountGenerations 是进程内的账号代际表。
type AccountGenerations struct {
	mu      sync.Mutex
	entries map[string]*accountGeneration
	next    int64
}

// NewAccountGenerations 创建代际表。
func NewAccountGenerations() *AccountGenerations {
	return &AccountGenerations{entries: map[string]*accountGeneration{}}
}

// accountIdentity 返回账号的稳定标识。
//
// 依次尝试 id / accountId / uid —— 取第一个非空的。
func accountIdentity(a *config.Account) string {
	if a == nil {
		return ""
	}
	for _, v := range []string{a.ID, a.UID} {
		if v != "" {
			return v
		}
	}
	return ""
}

// accountEnabled 判断账号是否启用。
func accountEnabled(a *config.Account) bool {
	if a == nil {
		return false
	}
	return a.IsEnabled()
}

// accountState 返回「去掉展示字段」后的账号状态。
//
// 展示字段（名字、模型清单、签到记录）的变化不算新账号。
func accountState(a *config.Account) string {
	if a == nil {
		return ""
	}
	cp := *a
	// 这些字段只是展示/记账，不影响「这是不是同一个账号」
	cp.Name = ""
	cp.CheckinDate = ""
	cp.CheckinOutcome = ""
	cp.CheckinCredit = 0
	cp.CheckinStreak = 0
	cp.LastTaskRun = 0
	cp.TasksRun = nil
	cp.TaskOutcomeDetail = nil
	b, _ := json.Marshal(cp)
	return string(b)
}

// accountIncarnationState 返回「只看凭据」的账号状态。
//
// 只有这些字段变化才算「凭据换了」。
func accountIncarnationState(a *config.Account) string {
	if a == nil {
		return ""
	}
	b, _ := json.Marshal([]any{
		a.Access,
		a.Refresh,
		a.Expires,
		a.UID,
		a.Domain,
		a.Realm,
		a.Type,
		a.DeviceID,
		a.MachineID,
		a.PublicKey,
		a.PrivateKey,
	})
	return string(b)
}

// key 生成表键。
func accountGenKey(provider, id string) string {
	return provider + "\x00" + id
}

// Observe 扫描一遍配置，更新代际表。
func (g *AccountGenerations) Observe(cfg *config.Config) {
	if g == nil {
		return
	}
	type snap struct {
		state       string
		incarnation string
	}
	states := map[string]snap{}
	dupProviders := map[string]bool{}
	seenProviders := map[string]bool{}

	if cfg != nil {
		for _, p := range cfg.Providers {
			if p == nil {
				continue
			}
			if seenProviders[p.ID] {
				dupProviders[p.ID] = true
			}
			seenProviders[p.ID] = true
		}
		for _, p := range cfg.Providers {
			if p == nil || !providerEnabled(p) || dupProviders[p.ID] {
				continue
			}
			dups := map[string]bool{}
			seen := map[string]bool{}
			for _, a := range p.Accounts {
				id := accountIdentity(a)
				if id == "" {
					continue
				}
				k := accountGenKey(p.ID, id)
				if seen[k] {
					dups[k] = true
					continue
				}
				seen[k] = true
				if accountEnabled(a) {
					states[k] = snap{state: accountState(a), incarnation: accountIncarnationState(a)}
				}
			}
			// 重复 id 的账号不参与判定
			for k := range dups {
				delete(states, k)
			}
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	updated := map[string]*accountGeneration{}
	for k, cur := range states {
		old := g.entries[k]
		// 代际：凭据变了才推进，否则沿用
		var incarnation int64
		if old != nil && old.credState == cur.incarnation {
			incarnation = old.incarnation
		} else {
			g.next++
			incarnation = g.next
		}
		// 修订：任何状态变化都推进
		var revision int64
		if old != nil && old.state == cur.state {
			revision = old.revision
		} else {
			g.next++
			revision = g.next
		}
		updated[k] = &accountGeneration{
			state:       cur.state,
			credState:   cur.incarnation,
			revision:    revision,
			incarnation: incarnation,
		}
	}
	// 被删/被禁用的账号自然消失；重新加回来会拿到新 revision
	g.entries = updated
}

// Revision 返回账号的修订号（任何变化都算）。0 表示未知。
func (g *AccountGenerations) Revision(provider, id string) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.entries[accountGenKey(provider, id)]; e != nil {
		return e.revision
	}
	return 0
}

// Incarnation 返回账号的代际号（只有凭据变化才变）。0 表示未知。
func (g *AccountGenerations) Incarnation(provider, id string) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.entries[accountGenKey(provider, id)]; e != nil {
		return e.incarnation
	}
	return 0
}

// providerEnabled 判断供应商是否启用。
func providerEnabled(p *config.Provider) bool {
	if p == nil {
		return false
	}
	return p.IsEnabled()
}
