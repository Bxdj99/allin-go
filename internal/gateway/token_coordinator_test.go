package gateway

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"allin/internal/config"
)

// fakeStore 是测试用的存储。
type fakeStore struct {
	mu       sync.Mutex
	acc      *config.Account
	disabled bool
	commits  int32
}

func (s *fakeStore) Read(providerID, accountID string) (*config.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disabled || s.acc == nil {
		return nil, nil
	}
	return cloneAccount(s.acc), nil
}

func (s *fakeStore) Commit(providerID, accountID string, expected, candidate *config.Account) (*config.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acc == nil {
		return nil, errors.New("账号不存在")
	}
	// CAS：期望值必须与当前一致
	if s.acc.Access != expected.Access {
		return nil, errors.New("冲突：账号已被修改")
	}
	atomic.AddInt32(&s.commits, 1)
	s.acc = cloneAccount(candidate)
	return cloneAccount(s.acc), nil
}

// fakeRefresher 是测试用的刷新实现。
type fakeRefresher struct {
	calls  int32
	delay  time.Duration
	newTok string
}

func (r *fakeRefresher) Refresh(snapshot *config.Account, force bool) (*config.Account, error) {
	atomic.AddInt32(&r.calls, 1)
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	out := cloneAccount(snapshot)
	out.Access = r.newTok
	out.Expires = time.Now().Add(time.Hour).UnixMilli()
	return out, nil
}

func enabledAcc(access string, expires int64) *config.Account {
	en := true
	return &config.Account{ID: "a1", Access: access, Expires: expires, Enabled: &en}
}

// token 还够用时不刷新。
func TestCoordinatorSkipsWhenFresh(t *testing.T) {
	store := &fakeStore{acc: enabledAcc("good-token", time.Now().Add(time.Hour).UnixMilli())}
	ref := &fakeRefresher{newTok: "new-token"}
	c := NewTokenCoordinator()

	got, err := c.EnsureToken("p", "a1", 60000, "", store, ref)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got == nil || got.Access != "good-token" {
		t.Errorf("应返回原 token，实际 %+v", got)
	}
	if atomic.LoadInt32(&ref.calls) != 0 {
		t.Error("token 够用不该刷新")
	}
}

// token 快过期时要刷新。
func TestCoordinatorRefreshesWhenExpiring(t *testing.T) {
	// 10 秒后过期，margin 60 秒 → 该刷
	store := &fakeStore{acc: enabledAcc("old-token", time.Now().Add(10*time.Second).UnixMilli())}
	ref := &fakeRefresher{newTok: "new-token"}
	c := NewTokenCoordinator()

	got, err := c.EnsureToken("p", "a1", 60000, "", store, ref)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got == nil || got.Access != "new-token" {
		t.Errorf("应返回新 token，实际 %+v", got)
	}
	if atomic.LoadInt32(&ref.calls) != 1 {
		t.Errorf("应刷新一次，实际 %d", ref.calls)
	}
}

// 从 401 恢复：强制刷新。
func TestCoordinatorForceOn401(t *testing.T) {
	// token 名义上还有效，但刚被 401 拒了
	store := &fakeStore{acc: enabledAcc("failed-token", time.Now().Add(time.Hour).UnixMilli())}
	ref := &fakeRefresher{newTok: "new-token"}
	c := NewTokenCoordinator()

	got, err := c.EnsureToken("p", "a1", 60000, "failed-token", store, ref)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got == nil || got.Access != "new-token" {
		t.Errorf("应强制刷新，实际 %+v", got)
	}
}

// 关键：并发调用只刷新一次（分段锁的作用）。
func TestCoordinatorConcurrentSingleRefresh(t *testing.T) {
	store := &fakeStore{acc: enabledAcc("old-token", time.Now().Add(10*time.Second).UnixMilli())}
	ref := &fakeRefresher{newTok: "new-token", delay: 50 * time.Millisecond}
	c := NewTokenCoordinator()

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.EnsureToken("p", "a1", 60000, "", store, ref)
		}()
	}
	wg.Wait()

	// 第一个 goroutine 刷完后，其余进锁重读发现已是新 token，不再刷
	if calls := atomic.LoadInt32(&ref.calls); calls != 1 {
		t.Errorf("并发时只该刷新 1 次，实际 %d", calls)
	}
}

// 账号被禁用时返回 nil。
func TestCoordinatorDisabled(t *testing.T) {
	store := &fakeStore{acc: enabledAcc("tok", time.Now().Add(time.Hour).UnixMilli()), disabled: true}
	ref := &fakeRefresher{newTok: "new"}
	c := NewTokenCoordinator()

	got, err := c.EnsureToken("p", "a1", 60000, "", store, ref)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != nil {
		t.Errorf("禁用账号应返回 nil，实际 %+v", got)
	}
}

// 账号不存在时返回 nil。
func TestCoordinatorMissing(t *testing.T) {
	store := &fakeStore{}
	ref := &fakeRefresher{newTok: "new"}
	c := NewTokenCoordinator()

	got, err := c.EnsureToken("p", "a1", 60000, "", store, ref)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != nil {
		t.Errorf("不存在的账号应返回 nil，实际 %+v", got)
	}
}

// 参数校验。
func TestCoordinatorValidation(t *testing.T) {
	c := NewTokenCoordinator()
	if _, err := c.EnsureToken("", "a1", 0, "", nil, nil); err == nil {
		t.Error("空 provider 应报错")
	}
	if _, err := c.EnsureToken("p", "a1", -1, "", &fakeStore{}, &fakeRefresher{}); err == nil {
		t.Error("负 margin 应报错")
	}
}

// 刷新返回空 token 要报错。
func TestCoordinatorEmptyTokenError(t *testing.T) {
	store := &fakeStore{acc: enabledAcc("old", time.Now().Add(10*time.Second).UnixMilli())}
	ref := &fakeRefresher{newTok: ""} // 返回空
	c := NewTokenCoordinator()

	if _, err := c.EnsureToken("p", "a1", 60000, "", store, ref); err == nil {
		t.Error("刷新返回空 token 应报错")
	}
}

// 没有过期时间（expires=0）视为可复用。
func TestCoordinatorNoExpiryReusable(t *testing.T) {
	store := &fakeStore{acc: enabledAcc("tok", 0)}
	ref := &fakeRefresher{newTok: "new"}
	c := NewTokenCoordinator()

	got, err := c.EnsureToken("p", "a1", 60000, "", store, ref)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got.Access != "tok" {
		t.Errorf("无过期时间应视为可用，实际 %+v", got)
	}
	if atomic.LoadInt32(&ref.calls) != 0 {
		t.Error("不该刷新")
	}
}

// cloneAccount 要真正独立。
func TestCloneAccountIsolation(t *testing.T) {
	en := true
	a := &config.Account{
		ID: "a", Access: "tok", Enabled: &en,
		TasksRun: map[string]string{"x": "ok"},
	}
	b := cloneAccount(a)
	b.Access = "changed"
	b.TasksRun["x"] = "changed"
	*b.Enabled = false

	if a.Access != "tok" {
		t.Error("克隆不该影响原对象 Access")
	}
	if a.TasksRun["x"] != "ok" {
		t.Error("克隆不该影响原对象 map")
	}
	if !*a.Enabled {
		t.Error("克隆不该影响原对象 Enabled")
	}
}
