package gateway

import (
	"errors"
	"strings"
	"testing"

	"allin/internal/config"
)

func aliasCfg(provs ...*config.Provider) *config.Config {
	return &config.Config{Providers: provs}
}

func customProv(id, name string, models ...string) *config.Provider {
	return &config.Provider{ID: id, Name: name, Custom: true, Models: models}
}

func builtinProv(id string, models ...string) *config.Provider {
	return &config.Provider{ID: id, Models: models}
}

// 自定义供应商的模型要生成别名。
func TestAliasesGenerate(t *testing.T) {
	m, err := NewModelAliases(aliasCfg(
		customProv("relay1", "中转一号", "claude-sonnet-4.5"),
	))
	if err != nil {
		t.Fatalf("构建失败: %v", err)
	}
	pub := m.PublicID("relay1", "claude-sonnet-4.5")
	if pub == "" {
		t.Fatal("应生成别名")
	}
	// 反解要回到原地址
	if got := m.Canonical(pub); got != "relay1/claude-sonnet-4.5" {
		t.Errorf("反解应为 relay1/claude-sonnet-4.5，实际 %q", got)
	}
}

// 带保留命名空间的模型名要把斜杠换成 ~。
func TestAliasesReservedNamespace(t *testing.T) {
	m, err := NewModelAliases(aliasCfg(
		customProv("relay1", "中转", "group/foo"),
	))
	if err != nil {
		t.Fatalf("构建失败: %v", err)
	}
	pub := m.PublicID("relay1", "group/foo")
	if strings.Contains(pub, "group/") {
		t.Errorf("别名不该含保留命名空间 group/，实际 %q", pub)
	}
	if !strings.Contains(pub, "~") {
		t.Errorf("应把斜杠换成 ~，实际 %q", pub)
	}
	if got := m.Canonical(pub); got != "relay1/group/foo" {
		t.Errorf("反解不对: %q", got)
	}
}

// 与内置模型撞名时要加后缀。
func TestAliasesCollisionWithBuiltin(t *testing.T) {
	m, err := NewModelAliases(aliasCfg(
		builtinProv("workbuddy", "gpt-4"),
		customProv("relay1", "中转", "gpt-4"),
	))
	if err != nil {
		t.Fatalf("构建失败: %v", err)
	}
	pub := m.PublicID("relay1", "gpt-4")
	if pub == "gpt-4" {
		t.Error("不该直接占用内置模型名")
	}
	if got := m.Canonical(pub); got != "relay1/gpt-4" {
		t.Errorf("反解不对: %q", got)
	}
	// 内置模型名仍解析为自己
	if got := m.Canonical("gpt-4"); got != "gpt-4" {
		t.Errorf("内置名不该被占用，实际 %q", got)
	}
}

// 两个自定义供应商的同名模型要得到不同别名。
func TestAliasesTwoCustomSameModel(t *testing.T) {
	m, err := NewModelAliases(aliasCfg(
		customProv("relay1", "一号", "shared-model"),
		customProv("relay2", "二号", "shared-model"),
	))
	if err != nil {
		t.Fatalf("构建失败: %v", err)
	}
	p1 := m.PublicID("relay1", "shared-model")
	p2 := m.PublicID("relay2", "shared-model")
	if p1 == p2 {
		t.Errorf("两个供应商不该得到同一别名: %q", p1)
	}
	if got := m.Canonical(p1); got != "relay1/shared-model" {
		t.Errorf("relay1 反解不对: %q", got)
	}
	if got := m.Canonical(p2); got != "relay2/shared-model" {
		t.Errorf("relay2 反解不对: %q", got)
	}
}

// 显式配置的别名要优先保留。
func TestAliasesExplicitPreserved(t *testing.T) {
	p := customProv("relay1", "中转", "real-model")
	p.ModelAliases = map[string]string{"real-model": "my-favorite"}
	m, err := NewModelAliases(aliasCfg(p))
	if err != nil {
		t.Fatalf("构建失败: %v", err)
	}
	if got := m.PublicID("relay1", "real-model"); got != "my-favorite" {
		t.Errorf("应保留显式别名，实际 %q", got)
	}
	if got := m.Canonical("my-favorite"); got != "relay1/real-model" {
		t.Errorf("反解不对: %q", got)
	}
}

// 显式别名非法要报错。
func TestAliasesInvalidExplicit(t *testing.T) {
	p := customProv("relay1", "中转", "m")
	p.ModelAliases = map[string]string{"m": "has space"}
	if _, err := NewModelAliases(aliasCfg(p)); !errors.Is(err, ErrInvalidModelAlias) {
		t.Errorf("含空格的别名应报错，实际 %v", err)
	}
}

// 显式别名占用保留地址要报错。
func TestAliasesExplicitReserved(t *testing.T) {
	p := customProv("relay1", "中转", "m")
	p.ModelAliases = map[string]string{"m": "workbuddy/gpt-4"}
	cfg := aliasCfg(builtinProv("workbuddy", "gpt-4"), p)
	if _, err := NewModelAliases(cfg); !errors.Is(err, ErrInvalidModelAlias) {
		t.Errorf("占用保留地址应报错，实际 %v", err)
	}
}

// 两个供应商用同一显式别名要报错。
func TestAliasesDuplicateExplicit(t *testing.T) {
	p1 := customProv("relay1", "一号", "m1")
	p1.ModelAliases = map[string]string{"m1": "same-alias"}
	p2 := customProv("relay2", "二号", "m2")
	p2.ModelAliases = map[string]string{"m2": "same-alias"}
	if _, err := NewModelAliases(aliasCfg(p1, p2)); !errors.Is(err, ErrInvalidModelAlias) {
		t.Errorf("重复别名应报错，实际 %v", err)
	}
}

// 别名生成要确定性（多次构建结果一致）。
func TestAliasesDeterministic(t *testing.T) {
	cfg := func() *config.Config {
		return aliasCfg(
			customProv("relay2", "二号", "a", "b", "c"),
			customProv("relay1", "一号", "a", "b", "c"),
		)
	}
	m1, err := NewModelAliases(cfg())
	if err != nil {
		t.Fatal(err)
	}
	m2, err := NewModelAliases(cfg())
	if err != nil {
		t.Fatal(err)
	}
	for _, prov := range []string{"relay1", "relay2"} {
		for _, model := range []string{"a", "b", "c"} {
			if m1.PublicID(prov, model) != m2.PublicID(prov, model) {
				t.Errorf("%s/%s 别名不稳定: %q vs %q",
					prov, model, m1.PublicID(prov, model), m2.PublicID(prov, model))
			}
		}
	}
}

// 未选中的目录模型也要能解析。
func TestAliasesCatalogModels(t *testing.T) {
	p := customProv("relay1", "中转", "selected")
	p.CatalogModels = []string{"selected", "not-selected"}
	m, err := NewModelAliases(aliasCfg(p))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Canonical("not-selected"); got != "relay1/not-selected" {
		t.Errorf("目录模型应能解析，实际 %q", got)
	}
}

// 解析不了的名字原样返回。
func TestAliasesUnknownPassthrough(t *testing.T) {
	m, err := NewModelAliases(aliasCfg(customProv("relay1", "中转", "m")))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Canonical("完全不存在的东西"); got != "完全不存在的东西" {
		t.Errorf("未知名应原样返回，实际 %q", got)
	}
}

// Persist 要把别名写回配置。
func TestAliasesPersist(t *testing.T) {
	p := customProv("relay1", "中转", "m")
	cfg := aliasCfg(p)
	m, err := NewModelAliases(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.Persist(cfg)
	if len(p.ModelAliases) == 0 {
		t.Error("Persist 后应有别名")
	}
	if p.ModelAliases["m"] != m.PublicID("relay1", "m") {
		t.Errorf("写回的别名不对: %v", p.ModelAliases)
	}
}

// 内置供应商不需要别名。
func TestAliasesBuiltinNoAlias(t *testing.T) {
	m, err := NewModelAliases(aliasCfg(builtinProv("workbuddy", "gpt-4")))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.PublicID("workbuddy", "gpt-4"); got != "workbuddy/gpt-4" {
		t.Errorf("内置供应商应保持 供应商/模型，实际 %q", got)
	}
}
