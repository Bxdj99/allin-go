package zcode

import "testing"

// PlanIDFor 按 base URL 推导。
func TestPlanIDFor(t *testing.T) {
	cases := map[string]string{
		"https://zcode.z.ai/api/v1/zcode-plan/anthropic": PlanStart,
		"https://open.bigmodel.cn/api/coding/paas/v4":    PlanBigModel,
		"https://api.z.ai/api/coding/paas/v4":            PlanZAI,
		"":                                               PlanZAI,
	}
	for base, want := range cases {
		if got := PlanIDFor(base); got != want {
			t.Errorf("%q 应为 %q，实际 %q", base, want, got)
		}
	}
}

// ConfigURL 只接受 https。
func TestConfigURL(t *testing.T) {
	ok := map[string]any{
		"configs": map[string]any{
			"builtin_provider_config_json": "https://example.com/config.json",
		},
	}
	if got := ConfigURL(ok); got != "https://example.com/config.json" {
		t.Errorf("应取到 URL，实际 %q", got)
	}
	// 非 https
	bad := map[string]any{
		"configs": map[string]any{
			"builtin_provider_config_json": "http://example.com/config.json",
		},
	}
	if got := ConfigURL(bad); got != "" {
		t.Errorf("非 https 应返回空，实际 %q", got)
	}
	// 缺字段
	if got := ConfigURL(map[string]any{"configs": map[string]any{}}); got != "" {
		t.Errorf("缺字段应返回空，实际 %q", got)
	}
	if got := ConfigURL(nil); got != "" {
		t.Errorf("nil 应返回空，实际 %q", got)
	}
}

// effortsOf 归一化。
func TestEffortsOf(t *testing.T) {
	got := effortsOf([]any{"disabled", "low", "enabled", "low"})
	want := []string{"none", "low", "high"}
	if len(got) != len(want) {
		t.Fatalf("应有 %d 个，实际 %d: %v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个应为 %q，实际 %q", i, want[i], got[i])
		}
	}
	// 空与非法值
	if got := effortsOf(nil); len(got) != 0 {
		t.Errorf("nil 应返回空，实际 %v", got)
	}
	if got := effortsOf([]any{123, true}); len(got) != 0 {
		t.Errorf("非法值应跳过，实际 %v", got)
	}
}

// PlanModels 完整解析。
func TestPlanModels(t *testing.T) {
	cfg := map[string]any{
		"config": map[string]any{
			"providerConfigRules": map[string]any{
				"providerRules": []any{
					map[string]any{
						"providerId":      PlanZAI,
						"builtinModelIds": []any{"glm-5.3", "glm-5.2"},
					},
				},
			},
			"modelConfigRules": map[string]any{
				"builtinProviderModelRules": []any{
					map[string]any{
						"providerId": PlanZAI,
						"modelId":    "glm-5.3",
					},
					map[string]any{
						"providerId": PlanZAI,
						"modelId":    "disabled-model",
						"config":     map[string]any{"enabled": false},
					},
				},
				"modelRules": []any{
					map[string]any{
						"modelMatch": "glm-5\\.3",
						"config": map[string]any{
							"properties": map[string]any{
								"contextWindow": float64(200000),
								"inputFormat":   map[string]any{"supportsImage": true},
							},
							"optionSpecs": map[string]any{
								"maxOutputTokens": map[string]any{"max": float64(128000)},
								"reasoningLevel":  map[string]any{"values": []any{"disabled", "low", "high"}},
							},
						},
					},
				},
			},
		},
	}
	models := PlanModels(cfg, PlanZAI)
	if len(models) != 2 {
		t.Fatalf("应有 2 个模型，实际 %d: %v", len(models), models)
	}
	if models[0].ID != "glm-5.3" {
		t.Errorf("第一个应为 glm-5.3，实际 %q", models[0].ID)
	}
	if models[0].ContextWindow != 200000 {
		t.Errorf("上下文窗口应为 200000，实际 %d", models[0].ContextWindow)
	}
	if models[0].MaxOutput != 128000 {
		t.Errorf("输出上限应为 128000，实际 %d", models[0].MaxOutput)
	}
	if models[0].Image == nil || !*models[0].Image {
		t.Error("应支持图片")
	}
	if len(models[0].Efforts) != 3 {
		t.Errorf("应有 3 个档位，实际 %v", models[0].Efforts)
	}
	// glm-5.2 不匹配任何 modelRule，能力为空
	if models[1].ContextWindow != 0 || models[1].MaxOutput != 0 {
		t.Errorf("glm-5.2 不该有声明值，实际 %+v", models[1])
	}
}

// 其他 plan 的模型不该出现。
func TestPlanModelsFiltersByPlan(t *testing.T) {
	cfg := map[string]any{
		"config": map[string]any{
			"providerConfigRules": map[string]any{
				"providerRules": []any{
					map[string]any{
						"providerId":      PlanStart,
						"builtinModelIds": []any{"start-model"},
					},
				},
			},
		},
	}
	// 查 ZAI plan 应为空
	if got := PlanModels(cfg, PlanZAI); len(got) != 0 {
		t.Errorf("ZAI plan 不该有模型，实际 %v", got)
	}
	// 查 START plan 应有
	if got := PlanModels(cfg, PlanStart); len(got) != 1 {
		t.Errorf("START plan 应有 1 个，实际 %v", got)
	}
}

// 禁用的模型要跳过。
func TestPlanModelsSkipsDisabled(t *testing.T) {
	cfg := map[string]any{
		"config": map[string]any{
			"providerConfigRules": map[string]any{
				"providerRules": []any{
					map[string]any{
						"providerId":      PlanZAI,
						"builtinModelIds": []any{"enabled-model", "disabled-model"},
					},
				},
			},
			"modelConfigRules": map[string]any{
				"builtinProviderModelRules": []any{
					map[string]any{
						"providerId": PlanZAI,
						"modelId":    "disabled-model",
						"config":     map[string]any{"enabled": false},
					},
				},
			},
		},
	}
	models := PlanModels(cfg, PlanZAI)
	if len(models) != 1 {
		t.Fatalf("应只剩 1 个，实际 %d", len(models))
	}
	if models[0].ID != "enabled-model" {
		t.Errorf("应保留 enabled-model，实际 %q", models[0].ID)
	}
}

// 去重：大小写不同视为同一个。
func TestPlanModelsDedup(t *testing.T) {
	cfg := map[string]any{
		"config": map[string]any{
			"providerConfigRules": map[string]any{
				"providerRules": []any{
					map[string]any{
						"providerId":      PlanZAI,
						"builtinModelIds": []any{"GLM-5.3", "glm-5.3", "Glm-5.3"},
					},
				},
			},
		},
	}
	models := PlanModels(cfg, PlanZAI)
	if len(models) != 1 {
		t.Fatalf("应去重为 1 个，实际 %d: %v", len(models), models)
	}
	// 保留首次拼写
	if models[0].ID != "GLM-5.3" {
		t.Errorf("应保留首次拼写 GLM-5.3，实际 %q", models[0].ID)
	}
}

// 非法正则要跳过，不 panic。
func TestPlanModelsBadPattern(t *testing.T) {
	cfg := map[string]any{
		"config": map[string]any{
			"providerConfigRules": map[string]any{
				"providerRules": []any{
					map[string]any{
						"providerId":      PlanZAI,
						"builtinModelIds": []any{"m1"},
					},
				},
			},
			"modelConfigRules": map[string]any{
				"modelRules": []any{
					map[string]any{
						"modelMatch": "[invalid(",
						"config": map[string]any{
							"properties": map[string]any{"contextWindow": float64(1000)},
						},
					},
				},
			},
		},
	}
	models := PlanModels(cfg, PlanZAI)
	if len(models) != 1 {
		t.Fatalf("应返回 1 个，实际 %d", len(models))
	}
	// 非法正则跳过 → 不该有窗口值
	if models[0].ContextWindow != 0 {
		t.Errorf("非法正则应跳过，窗口应为 0，实际 %d", models[0].ContextWindow)
	}
}

// nil / 空 plan 返回 nil。
func TestPlanModelsEmpty(t *testing.T) {
	if got := PlanModels(nil, PlanZAI); got != nil {
		t.Error("nil 配置应返回 nil")
	}
	if got := PlanModels(map[string]any{}, ""); got != nil {
		t.Error("空 plan 应返回 nil")
	}
	if got := PlanModels(map[string]any{}, PlanZAI); got != nil {
		t.Error("缺 config 应返回 nil")
	}
}
