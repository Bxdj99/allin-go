package gateway

import (
	"path/filepath"
	"testing"
	"time"

	"allin/internal/config"
	"allin/internal/provider"
)

// newExpiryTestServer 用临时配置文件建一个 Server。
func newExpiryTestServer(t *testing.T, providers []*config.Provider) *Server {
	t.Helper()
	st, err := config.NewStore(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	cfg := st.Snapshot()
	cfg.Providers = providers
	if err := st.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return &Server{store: st}
}

// 只报「不能自动续期」的家。
func TestExpiringCredentialsOnlyNoRefreshKinds(t *testing.T) {
	enabled := true
	now := time.Now()
	soon := now.Add(1 * 24 * time.Hour).UnixMilli()

	provs := []*config.Provider{
		{
			ID: "loomy", Kind: provider.KindLoomy, Enabled: &enabled,
			Accounts: []*config.Account{
				{ID: "13827377032", Enabled: &enabled, Expires: soon},
			},
		},
		{
			ID: "workbuddy", Kind: provider.KindWorkBuddy, Enabled: &enabled,
			Accounts: []*config.Account{
				// 能自动续期，即使快过期也不该报
				{ID: "wb1", Enabled: &enabled, Expires: soon},
			},
		},
	}
	s := newExpiryTestServer(t, provs)
	list := s.ExpiringCredentials()
	if len(list) != 1 {
		t.Fatalf("应只报 1 条（loomy），实际 %d 条：%+v", len(list), list)
	}
	if list[0].Provider != "loomy" {
		t.Errorf("应报 loomy，实际 %s", list[0].Provider)
	}
	if list[0].CanRefresh {
		t.Error("loomy 应标为不能自动续期")
	}
}

// 还早的不报。
func TestExpiringCredentialsSkipsFarFuture(t *testing.T) {
	enabled := true
	far := time.Now().Add(10 * 24 * time.Hour).UnixMilli()
	provs := []*config.Provider{{
		ID: "loomy", Kind: provider.KindLoomy, Enabled: &enabled,
		Accounts: []*config.Account{{ID: "a", Enabled: &enabled, Expires: far}},
	}}
	s := newExpiryTestServer(t, provs)
	if list := s.ExpiringCredentials(); len(list) != 0 {
		t.Errorf("10 天后到期不该报，实际 %+v", list)
	}
}

// Expires=0（未知）不报 —— 不知道就别瞎报。
func TestExpiringCredentialsSkipsUnknownExpiry(t *testing.T) {
	enabled := true
	provs := []*config.Provider{{
		ID: "loomy", Kind: provider.KindLoomy, Enabled: &enabled,
		Accounts: []*config.Account{{ID: "a", Enabled: &enabled, Expires: 0}},
	}}
	s := newExpiryTestServer(t, provs)
	if list := s.ExpiringCredentials(); len(list) != 0 {
		t.Errorf("到期时间未知不该报，实际 %+v", list)
	}
}

// 已过期的要报，DaysLeft 为负。
func TestExpiringCredentialsReportsExpired(t *testing.T) {
	enabled := true
	past := time.Now().Add(-2 * 24 * time.Hour).UnixMilli()
	provs := []*config.Provider{{
		ID: "loomy", Kind: provider.KindLoomy, Enabled: &enabled,
		Accounts: []*config.Account{{ID: "a", Enabled: &enabled, Expires: past}},
	}}
	s := newExpiryTestServer(t, provs)
	list := s.ExpiringCredentials()
	if len(list) != 1 {
		t.Fatalf("应报 1 条，实际 %d", len(list))
	}
	if list[0].DaysLeft >= 0 {
		t.Errorf("已过期时 DaysLeft 应为负，实际 %v", list[0].DaysLeft)
	}
}

// 禁用的账号不报。
func TestExpiringCredentialsSkipsDisabled(t *testing.T) {
	enabled, disabled := true, false
	soon := time.Now().Add(1 * 24 * time.Hour).UnixMilli()
	provs := []*config.Provider{{
		ID: "loomy", Kind: provider.KindLoomy, Enabled: &enabled,
		Accounts: []*config.Account{{ID: "a", Enabled: &disabled, Expires: soon}},
	}}
	s := newExpiryTestServer(t, provs)
	if list := s.ExpiringCredentials(); len(list) != 0 {
		t.Errorf("禁用的账号不该报，实际 %+v", list)
	}
}

// 按剩余天数升序（最急的排前面）。
func TestExpiringCredentialsSorted(t *testing.T) {
	enabled := true
	provs := []*config.Provider{{
		ID: "loomy", Kind: provider.KindLoomy, Enabled: &enabled,
		Accounts: []*config.Account{
			{ID: "later", Enabled: &enabled, Expires: time.Now().Add(2 * 24 * time.Hour).UnixMilli()},
			{ID: "urgent", Enabled: &enabled, Expires: time.Now().Add(1 * time.Hour).UnixMilli()},
		},
	}}
	s := newExpiryTestServer(t, provs)
	list := s.ExpiringCredentials()
	if len(list) != 2 {
		t.Fatalf("应报 2 条，实际 %d", len(list))
	}
	if list[0].AccountID != "urgent" {
		t.Errorf("最急的应排第一，实际 %s", list[0].AccountID)
	}
}
