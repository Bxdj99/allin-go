package gateway

import (
	"testing"

	"allin/internal/config"
)

func genCfg(accounts ...*config.Account) *config.Config {
	enabled := true
	return &config.Config{
		Providers: []*config.Provider{{
			ID: "workbuddy", Kind: "workbuddy", Enabled: &enabled,
			Accounts: accounts,
		}},
	}
}

func acc(id, access string) *config.Account {
	enabled := true
	return &config.Account{ID: id, Access: access, Enabled: &enabled}
}

// 首次观察：revision 和 incarnation 都应非 0。
func TestGenerationsFirstObserve(t *testing.T) {
	g := NewAccountGenerations()
	g.Observe(genCfg(acc("a1", "tok1")))
	if g.Revision("workbuddy", "a1") == 0 {
		t.Error("首次观察 revision 应非 0")
	}
	if g.Incarnation("workbuddy", "a1") == 0 {
		t.Error("首次观察 incarnation 应非 0")
	}
}

// 只改展示字段：revision 不变（内容相同），incarnation 也不变。
func TestGenerationsDisplayChangeOnly(t *testing.T) {
	g := NewAccountGenerations()
	a := acc("a1", "tok1")
	g.Observe(genCfg(a))
	rev1 := g.Revision("workbuddy", "a1")
	inc1 := g.Incarnation("workbuddy", "a1")

	// 只改名字（展示字段）
	a2 := acc("a1", "tok1")
	a2.Name = "新名字"
	g.Observe(genCfg(a2))

	if g.Revision("workbuddy", "a1") != rev1 {
		t.Error("只改展示字段，revision 不该变")
	}
	if g.Incarnation("workbuddy", "a1") != inc1 {
		t.Error("只改展示字段，incarnation 不该变")
	}
}

// 凭据变化：两个版本号都要变。
func TestGenerationsCredentialChange(t *testing.T) {
	g := NewAccountGenerations()
	g.Observe(genCfg(acc("a1", "tok1")))
	rev1 := g.Revision("workbuddy", "a1")
	inc1 := g.Incarnation("workbuddy", "a1")

	g.Observe(genCfg(acc("a1", "tok2")))

	if g.Revision("workbuddy", "a1") == rev1 {
		t.Error("凭据变化，revision 应变")
	}
	if g.Incarnation("workbuddy", "a1") == inc1 {
		t.Error("凭据变化，incarnation 应变")
	}
}

// 账号被删除：查不到（返回 0）。
func TestGenerationsDeleted(t *testing.T) {
	g := NewAccountGenerations()
	g.Observe(genCfg(acc("a1", "tok1")))
	g.Observe(genCfg()) // 空
	if g.Revision("workbuddy", "a1") != 0 {
		t.Error("删除后 revision 应为 0")
	}
}

// 重新加回来要拿到新的 revision。
func TestGenerationsReAddNewRevision(t *testing.T) {
	g := NewAccountGenerations()
	g.Observe(genCfg(acc("a1", "tok1")))
	rev1 := g.Revision("workbuddy", "a1")

	g.Observe(genCfg())                  // 删掉
	g.Observe(genCfg(acc("a1", "tok1"))) // 原样加回
	rev2 := g.Revision("workbuddy", "a1")
	if rev2 == rev1 {
		t.Errorf("重新加回应拿新 revision，都是 %d", rev1)
	}
}

// 禁用账号不参与判定。
func TestGenerationsDisabledIgnored(t *testing.T) {
	g := NewAccountGenerations()
	disabled := false
	a := &config.Account{ID: "a1", Access: "tok1", Enabled: &disabled}
	g.Observe(genCfg(a))
	if g.Revision("workbuddy", "a1") != 0 {
		t.Error("禁用的账号不该进表")
	}
}

// 同一 provider 下重复 id 要整个忽略（宁可不认，别认错）。
func TestGenerationsDuplicateIdIgnored(t *testing.T) {
	g := NewAccountGenerations()
	g.Observe(genCfg(acc("a1", "tok1"), acc("a1", "tok2")))
	if g.Revision("workbuddy", "a1") != 0 {
		t.Error("重复 id 应被忽略")
	}
}

// 没有 id 的账号要跳过。
func TestGenerationsEmptyIdSkipped(t *testing.T) {
	g := NewAccountGenerations()
	yes := true
	a := &config.Account{ID: "", Access: "tok", Enabled: &yes}
	g.Observe(genCfg(a))
	// 不应该 panic，且表里没有空 id
	if g.Revision("workbuddy", "") != 0 {
		t.Error("空 id 不该进表")
	}
}
