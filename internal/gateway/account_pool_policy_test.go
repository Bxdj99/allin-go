package gateway

import (
	"errors"
	"testing"

	"allin/internal/config"
)

func mkAcc(id, uid, access string) *config.Account {
	en := true
	return &config.Account{ID: id, UID: uid, Access: access, Enabled: &en}
}

// uid 相同 → 同一个账号。
func TestSameAccountByUID(t *testing.T) {
	a := mkAcc("a1", "uid-1", "tok-a")
	b := mkAcc("a2", "uid-1", "tok-b")
	if !SameAccount(a, b, "workbuddy") {
		t.Error("uid 相同应判同一个")
	}
}

// uid 不同 → 不同账号（即使 email 相同）。
func TestSameAccountUIDConflictWins(t *testing.T) {
	a := mkAcc("a1", "uid-1", "tok")
	b := mkAcc("a2", "uid-2", "tok")
	a.Email = "x@example.com"
	b.Email = "x@example.com"
	if SameAccount(a, b, "workbuddy") {
		t.Error("uid 冲突时不该用 email 判同一个")
	}
}

// 作用域不同（domain）→ 不同账号。
func TestSameAccountScopeDiffers(t *testing.T) {
	a := mkAcc("a1", "uid-1", "tok")
	b := mkAcc("a2", "uid-1", "tok")
	a.Domain = "copilot.tencent.com"
	b.Domain = "www.workbuddy.ai"
	if SameAccount(a, b, "workbuddy") {
		t.Error("domain 不同应判不同")
	}
}

// type 两边都有值时冲突 → 不同账号。
func TestSameAccountTypeConflict(t *testing.T) {
	a := mkAcc("a1", "uid-1", "tok")
	b := mkAcc("a2", "uid-1", "tok")
	a.Type = "oauth"
	b.Type = "apikey"
	if SameAccount(a, b, "workbuddy") {
		t.Error("type 冲突应判不同")
	}
}

// 没有任何身份字段时，凭据相同才算同一个。
func TestSameAccountByCredential(t *testing.T) {
	a := &config.Account{ID: "a1", Access: "same-token"}
	b := &config.Account{ID: "a2", Access: "same-token"}
	if !SameAccount(a, b, "workbuddy") {
		t.Error("凭据相同应判同一个")
	}
	c := &config.Account{ID: "a3", Access: "other-token"}
	if SameAccount(a, c, "workbuddy") {
		t.Error("凭据不同应判不同")
	}
}

// Codex 的 API Key 账号必须比凭据材料。
func TestSameAccountCodexAPIKey(t *testing.T) {
	a := &config.Account{ID: "a1", Type: "apikey", Access: "sk-1"}
	b := &config.Account{ID: "a2", Type: "apikey", Access: "sk-1"}
	if !SameAccount(a, b, "codex") {
		t.Error("Codex API Key 凭据相同应判同一个")
	}
	c := &config.Account{ID: "a3", Type: "apikey", Access: "sk-2"}
	if SameAccount(a, c, "codex") {
		t.Error("凭据不同应判不同")
	}
	// API Key 与 OAuth 不该判同一个
	o := &config.Account{ID: "a4", Type: "oauth", Access: "sk-1"}
	if SameAccount(a, o, "codex") {
		t.Error("API Key 与 OAuth 不该判同一个")
	}
}

// 新增账号。
func TestAddOrUpdateNew(t *testing.T) {
	var accounts []*config.Account
	incoming := mkAcc("new-1", "uid-x", "tok")
	got, created, err := AddOrUpdateAccount(accounts, incoming, "workbuddy")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if !created {
		t.Error("应判为新建")
	}
	if got.ID != "new-1" {
		t.Errorf("id 应保留，实际 %q", got.ID)
	}
	if got.AddedAt == 0 {
		t.Error("应设置 addedAt")
	}
	if got.Enabled == nil || !*got.Enabled {
		t.Error("新建应默认启用")
	}
}

// id 冲突时生成新 id。
func TestAddOrUpdateIDCollision(t *testing.T) {
	accounts := []*config.Account{mkAcc("dup", "uid-1", "tok-1")}
	incoming := mkAcc("dup", "uid-2", "tok-2")
	got, created, err := AddOrUpdateAccount(accounts, incoming, "workbuddy")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if !created {
		t.Error("应判为新建")
	}
	if got.ID == "dup" {
		t.Error("id 冲突时应生成新 id")
	}
}

// 已有账号要被更新。
func TestAddOrUpdateExisting(t *testing.T) {
	existing := mkAcc("a1", "uid-1", "old-token")
	accounts := []*config.Account{existing}
	incoming := mkAcc("a1", "uid-1", "new-token")
	got, created, err := AddOrUpdateAccount(accounts, incoming, "workbuddy")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if created {
		t.Error("应判为更新")
	}
	if got.Access != "new-token" {
		t.Errorf("凭据应更新，实际 %q", got.Access)
	}
	if got.AddedAt != existing.AddedAt {
		t.Error("addedAt 不该变")
	}
}

// 身份有歧义时报错。
func TestAddOrUpdateAmbiguous(t *testing.T) {
	// 两条 uid 相同的记录
	accounts := []*config.Account{
		mkAcc("a1", "uid-1", "tok-1"),
		mkAcc("a2", "uid-1", "tok-2"),
	}
	incoming := mkAcc("a3", "uid-1", "tok-3")
	_, _, err := AddOrUpdateAccount(accounts, incoming, "workbuddy")
	if !errors.Is(err, ErrAmbiguousAccount) {
		t.Errorf("应报 ErrAmbiguousAccount，实际 %v", err)
	}
}

// RoutingAccounts 只返回启用且有凭据的。
func TestRoutingAccounts(t *testing.T) {
	en, dis := true, false
	p := &config.Provider{
		ID: "x",
		Accounts: []*config.Account{
			{ID: "a1", Access: "tok", Enabled: &en},
			{ID: "a2", Access: "tok", Enabled: &dis}, // 禁用
			{ID: "a3", Access: "", Enabled: &en},     // 无凭据
			{ID: "a4", Refresh: "rt", Enabled: &en},  // 有 refresh
		},
	}
	got := RoutingAccounts(p)
	if len(got) != 2 {
		t.Fatalf("应返回 2 个，实际 %d", len(got))
	}
	if got[0].ID != "a1" || got[1].ID != "a4" {
		t.Errorf("返回的账号不对: %v", []string{got[0].ID, got[1].ID})
	}
}

// 空 provider 不 panic。
func TestRoutingAccountsNil(t *testing.T) {
	if got := RoutingAccounts(nil); got != nil {
		t.Error("nil 应返回 nil")
	}
}

// 生成的 id 要带前缀且唯一。
func TestNewAccountID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		id := newAccountID("wb_")
		if len(id) <= 3 {
			t.Errorf("id 太短: %q", id)
		}
		if id[:3] != "wb_" {
			t.Errorf("前缀不对: %q", id)
		}
		if seen[id] {
			t.Errorf("id 重复: %q", id)
		}
		seen[id] = true
	}
}
