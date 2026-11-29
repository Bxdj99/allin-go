package gateway

import (
	"errors"
	"sync"
	"time"

	"allin/internal/config"
)

// Token 刷新的并发协调。
//
// 移植自上游 AccountTokenCoordinator.java。
//
// 解决的问题：多个请求同时发现「token 快过期」，会同时发起刷新。
// 对一次性 refresh token 的供应商（小浣熊、MiniMax）来说，
// 这等于把同一个 refresh token 用了 N 次 —— 第一个成功后其余全废，
// 而且可能导致账号被上游判定为异常。
//
// 做法（照抄上游）：
//   - 按 (provider, accountID) 哈希到 64 个分段锁之一，同账号串行；
//   - 进锁后先**重读**当前状态：可能前一个 goroutine 已经刷好了；
//   - token 仍可用（未过期且离过期还有 margin）就直接返回，不刷；
//   - 只有确实需要刷才调用 refresher；
//   - 提交时用 CAS 语义：期望值与实际不符就报冲突，不覆盖别人的更新。

// tokenStripes 是分段锁的数量。
const tokenStripes = 64

// TokenStore 是协调器依赖的存储接口。
type TokenStore interface {
	// Read 返回账号的深拷贝快照；账号不存在或供应商被禁用时返回 nil。
	Read(providerID, accountID string) (*config.Account, error)
	// Commit 原子地把 candidate 写入，前提是当前值仍等于 expected。
	// 冲突或写入失败时返回错误。
	Commit(providerID, accountID string, expected, candidate *config.Account) (*config.Account, error)
}

// TokenRefresher 是刷新实现。
//
// 返回 nil 表示刷新失败。
type TokenRefresher interface {
	Refresh(snapshot *config.Account, force bool) (*config.Account, error)
}

// TokenCoordinator 协调同一账号的刷新。
type TokenCoordinator struct {
	stripes [tokenStripes]sync.Mutex
}

// NewTokenCoordinator 创建一个协调器。
func NewTokenCoordinator() *TokenCoordinator {
	return &TokenCoordinator{}
}

// stripe 按 (provider, accountID) 取分段锁。
func (c *TokenCoordinator) stripe(providerID, accountID string) *sync.Mutex {
	h := 31*stringHash(providerID) + stringHash(accountID)
	return &c.stripes[(h^(h>>16))&(tokenStripes-1)]
}

// stringHash 是 FNV-1a 的简化版，与 Java 的 hashCode 不同但用途一致。
func stringHash(s string) int {
	h := 0
	for i := 0; i < len(s); i++ {
		h = 31*h + int(s[i])
	}
	return h
}

// EnsureToken 确保账号有一个可用的 token。
//
// marginMs：离过期还有多久就认为「快过期」，需要提前刷。
// failedAccess：非空表示刚从 401 恢复，强制刷新（除非已有不同的可用 token）。
//
// 返回 nil 表示账号不存在、被禁用或刷新失败。
func (c *TokenCoordinator) EnsureToken(
	providerID, accountID string,
	marginMs int64,
	failedAccess string,
	store TokenStore,
	refresher TokenRefresher,
) (*config.Account, error) {
	if providerID == "" || accountID == "" || store == nil || refresher == nil {
		return nil, errors.New("provider、accountID、store、refresher 都是必需的")
	}
	if marginMs < 0 {
		return nil, errors.New("margin 不能为负")
	}

	mu := c.stripe(providerID, accountID)
	mu.Lock()
	defer mu.Unlock()

	current, err := store.Read(providerID, accountID)
	if err != nil {
		return nil, err
	}
	if current == nil || !current.IsEnabled() {
		return nil, nil
	}
	expected := cloneAccount(current)

	token := accountAccess(expected)
	expires := expected.Expires
	now := nowMillis()

	if token != "" {
		reusable := expires <= 0 || (expires > now && expires-now > marginMs)
		// 从 401 恢复：如果已经有一个「不同的」可用 token，说明别人刷过了
		if failedAccess != "" && token != failedAccess && reusable {
			return cloneAccount(expected), nil
		}
		// 正常路径：token 还够用就直接返回
		if failedAccess == "" && reusable {
			return cloneAccount(expected), nil
		}
	}

	force := failedAccess != ""
	candidate, err := refresher.Refresh(cloneAccount(expected), force)
	if err != nil {
		return nil, err
	}
	if candidate == nil {
		return nil, nil
	}
	if accountAccess(candidate) == "" {
		return nil, errors.New("刷新后没有 access token")
	}

	committed, err := store.Commit(providerID, accountID, expected, cloneAccount(candidate))
	if err != nil {
		return nil, err
	}
	if committed == nil {
		return nil, errors.New("存储没有返回已提交的账号")
	}
	return cloneAccount(committed), nil
}

// accountAccess 取账号的 access token（回退 token 字段）。
func accountAccess(a *config.Account) string {
	if a == nil {
		return ""
	}
	if a.Access != "" {
		return a.Access
	}
	return a.Key()
}

// cloneAccount 深拷贝一个账号。
//
// 用值拷贝 + 显式复制指针字段与 map，避免并发修改互相影响。
func cloneAccount(a *config.Account) *config.Account {
	if a == nil {
		return nil
	}
	cp := *a
	if a.Enabled != nil {
		v := *a.Enabled
		cp.Enabled = &v
	}
	if a.TasksRun != nil {
		cp.TasksRun = make(map[string]string, len(a.TasksRun))
		for k, v := range a.TasksRun {
			cp.TasksRun[k] = v
		}
	}
	if a.TaskOutcomeDetail != nil {
		cp.TaskOutcomeDetail = make(map[string]string, len(a.TaskOutcomeDetail))
		for k, v := range a.TaskOutcomeDetail {
			cp.TaskOutcomeDetail[k] = v
		}
	}
	return &cp
}

// nowMillis 返回当前毫秒时间戳。
func nowMillis() int64 {
	return time.Now().UnixMilli()
}
