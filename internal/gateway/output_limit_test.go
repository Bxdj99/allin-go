package gateway

import "testing"

// 客户端值优先，绝不提高。
func TestEffectiveOutputLimitClientWins(t *testing.T) {
	// 客户端给 500，模型上限 128000 → 保持 500
	if got := EffectiveOutputLimit("zcode", "glm-5.3", 500, 0, 0); got != 500 {
		t.Errorf("应保持客户端 500，实际 %d", got)
	}
}

// 客户端没给时用模型上限。
func TestEffectiveOutputLimitModelDefault(t *testing.T) {
	if got := EffectiveOutputLimit("zcode", "glm-5.3", 0, 0, 0); got != 128000 {
		t.Errorf("应为 128000，实际 %d", got)
	}
	if got := EffectiveOutputLimit("minimax", "minimax-m2.7", 0, 0, 0); got != 128000 {
		t.Errorf("应为 128000，实际 %d", got)
	}
}

// 目录值优先于内置表。
func TestEffectiveOutputLimitCatalogWins(t *testing.T) {
	// 目录给 8000，内置表 128000 → 用 8000
	if got := EffectiveOutputLimit("zcode", "glm-5.3", 0, 8000, 0); got != 8000 {
		t.Errorf("应取目录值 8000，实际 %d", got)
	}
}

// Guard 上限总是取更小的。
func TestEffectiveOutputLimitGuardCap(t *testing.T) {
	// 客户端 50000，Guard 10000 → 10000
	if got := EffectiveOutputLimit("zcode", "glm-5.3", 50000, 0, 10000); got != 10000 {
		t.Errorf("应被 Guard 夹到 10000，实际 %d", got)
	}
	// 客户端 5000，Guard 10000 → 保持 5000（Guard 不提高）
	if got := EffectiveOutputLimit("zcode", "glm-5.3", 5000, 0, 10000); got != 5000 {
		t.Errorf("Guard 不该提高，应保持 5000，实际 %d", got)
	}
}

// 未知模型返回 0（表示不知道）。
func TestBuiltInOutputLimitUnknown(t *testing.T) {
	if got := builtInOutputLimit("zcode", "unknown-model"); got != 0 {
		t.Errorf("未知模型应返回 0，实际 %d", got)
	}
	if got := builtInOutputLimit("workbuddy", "glm-5.3"); got != 0 {
		t.Errorf("非 zcode 的 glm 不该走 zcode 表，实际 %d", got)
	}
}

// glm-5-turbo 是 64000。
func TestBuiltInOutputLimitGLMTurbo(t *testing.T) {
	if got := builtInOutputLimit("zcode", "glm-5-turbo"); got != 64000 {
		t.Errorf("应为 64000，实际 %d", got)
	}
}

// 模型名大小写不敏感。
func TestBuiltInOutputLimitCaseInsensitive(t *testing.T) {
	if got := builtInOutputLimit("zcode", "GLM-5.3"); got != 128000 {
		t.Errorf("应大小写不敏感，实际 %d", got)
	}
}

// OutputLimitKnown 判断。
func TestOutputLimitKnown(t *testing.T) {
	if OutputLimitKnown(0, 0, 0) {
		t.Error("全为 0 应判未知")
	}
	if !OutputLimitKnown(500, 0, 0) {
		t.Error("有客户端值应判已知")
	}
	if !OutputLimitKnown(0, 8000, 0) {
		t.Error("有目录值应判已知")
	}
	if !OutputLimitKnown(0, 0, 10000) {
		t.Error("有 Guard 值应判已知")
	}
}

// 推理预算。
func TestReasoningBudgetFor(t *testing.T) {
	// 无输出上限时按档位给
	if got := ReasoningBudgetFor("minimal", 0); got != 1024 {
		t.Errorf("minimal 应为 1024，实际 %d", got)
	}
	if got := ReasoningBudgetFor("low", 0); got != 4096 {
		t.Errorf("low 应为 4096，实际 %d", got)
	}
	if got := ReasoningBudgetFor("medium", 0); got != 8192 {
		t.Errorf("medium 应为 8192，实际 %d", got)
	}
	if got := ReasoningBudgetFor("high", 0); got != 16384 {
		t.Errorf("high 应为 16384，实际 %d", got)
	}
	// none 不分配预算
	if got := ReasoningBudgetFor("none", 100000); got != 0 {
		t.Errorf("none 应为 0，实际 %d", got)
	}
}

// 关键：预算不超过输出上限的一半（留一半给正文）。
func TestReasoningBudgetCapped(t *testing.T) {
	// 输出上限 10000，high 预算 16384 → 夹到 5000
	if got := ReasoningBudgetFor("high", 10000); got != 5000 {
		t.Errorf("应夹到 5000，实际 %d", got)
	}
	// 输出上限很大时不夹
	if got := ReasoningBudgetFor("high", 100000); got != 16384 {
		t.Errorf("应为 16384，实际 %d", got)
	}
}

// 预算有下限 1024。
func TestReasoningBudgetFloor(t *testing.T) {
	// 输出上限很小，预算也不低于 1024
	if got := ReasoningBudgetFor("high", 100); got != 1024 {
		t.Errorf("应有下限 1024，实际 %d", got)
	}
}

// NormalizeEffort 归一化。
func TestNormalizeEffort(t *testing.T) {
	cases := map[string]string{
		"disabled": "none",
		"enabled":  "high",
		"HIGH":     "high",
		"  low  ":  "low",
		"":         "",
	}
	for in, want := range cases {
		if got := NormalizeEffort(in); got != want {
			t.Errorf("%q 应为 %q，实际 %q", in, want, got)
		}
	}
}

// PreferredOutputLimit 不传 Guard。
func TestPreferredOutputLimit(t *testing.T) {
	if got := PreferredOutputLimit("zcode", "glm-5.3", 0, 0); got != 128000 {
		t.Errorf("应为 128000，实际 %d", got)
	}
	if got := PreferredOutputLimit("zcode", "glm-5.3", 5000, 0); got != 5000 {
		t.Errorf("目录值应优先，实际 %d", got)
	}
	if got := PreferredOutputLimit("zcode", "glm-5.3", 0, 3000); got != 3000 {
		t.Errorf("应被 Guard 夹住，实际 %d", got)
	}
}
