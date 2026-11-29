package provider

import "testing"

// qoder 的 price_factor。
func TestBillingQoder(t *testing.T) {
	out := ParseBillingMetadata("qoder", map[string]any{
		"price_factor": float64(2),
	})
	if out.Billing == nil || out.Billing.Value != 2 {
		t.Fatalf("应读出 2，实际 %+v", out.Billing)
	}
	if out.Billing.Source != "price_factor" {
		t.Errorf("source 不对: %q", out.Billing.Source)
	}
	if out.Free != nil && *out.Free {
		t.Error("倍率 2 不该判免费")
	}
}

// qoder 驼峰形式。
func TestBillingQoderCamelCase(t *testing.T) {
	out := ParseBillingMetadata("qoder", map[string]any{
		"priceFactor": float64(1.5),
	})
	if out.Billing == nil || out.Billing.Value != 1.5 {
		t.Fatalf("应读出 1.5，实际 %+v", out.Billing)
	}
	if out.Billing.Source != "priceFactor" {
		t.Errorf("source 不对: %q", out.Billing.Source)
	}
}

// qoder 促销：保留原价。
func TestBillingQoderPromotion(t *testing.T) {
	out := ParseBillingMetadata("qoder", map[string]any{
		"price_factor": float64(1),
		"promotion": map[string]any{
			"active":                        true,
			"before_promotion_price_factor": float64(3),
		},
	})
	if out.Billing == nil {
		t.Fatal("应解析")
	}
	if out.Billing.Value != 1 {
		t.Errorf("现价应为 1，实际 %v", out.Billing.Value)
	}
	if out.Billing.Original == nil || *out.Billing.Original != 3 {
		t.Errorf("原价应为 3，实际 %v", out.Billing.Original)
	}
}

// 关键：非法值不隐含免费。
func TestBillingQoderInvalidNotFree(t *testing.T) {
	out := ParseBillingMetadata("qoder", map[string]any{
		"price_factor": "not-a-number",
	})
	if out.Billing != nil {
		t.Error("非法值不该解析出倍率")
	}
	if out.Free != nil && *out.Free {
		t.Error("非法值不该判免费")
	}
}

// 关键：is_free 单独存在不算数字倍率。
func TestBillingQoderIsFreeOnly(t *testing.T) {
	out := ParseBillingMetadata("qoder", map[string]any{
		"is_free": true,
	})
	if out.Billing != nil {
		t.Error("只有 is_free 不该产出倍率")
	}
	if out.Free == nil || !*out.Free {
		t.Error("只有 is_free 时应判免费")
	}
}

// trae 的 consumption_rate。
func TestBillingTrae(t *testing.T) {
	out := ParseBillingMetadata("trae-cn", map[string]any{
		"display_contact_config": map[string]any{
			"consumption_rate": map[string]any{
				"data": map[string]any{"rate": "1.5"},
			},
		},
	})
	if out.Billing == nil || out.Billing.Value != 1.5 {
		t.Fatalf("应读出 1.5，实际 %+v", out.Billing)
	}
}

// trae 折扣优先。
func TestBillingTraeDiscount(t *testing.T) {
	out := ParseBillingMetadata("trae", map[string]any{
		"display_contact_config": map[string]any{
			"consumption_rate": map[string]any{
				"data": map[string]any{"rate": float64(2)},
			},
			"discount": map[string]any{
				"enable": true,
				"data": map[string]any{
					"consumption_rate":          float64(1),
					"original_consumption_rate": float64(2),
				},
			},
		},
	})
	if out.Billing == nil {
		t.Fatal("应解析")
	}
	if out.Billing.Value != 1 {
		t.Errorf("折扣价应为 1，实际 %v", out.Billing.Value)
	}
	if out.Billing.Original == nil || *out.Billing.Original != 2 {
		t.Errorf("原价应为 2，实际 %v", out.Billing.Original)
	}
}

// 关键：活动时间表存在时不冻结费率。
func TestBillingTraeActivitySchedule(t *testing.T) {
	out := ParseBillingMetadata("trae", map[string]any{
		"display_contact_config": map[string]any{
			"activity_discount": map[string]any{
				"enable": true,
				"data": map[string]any{
					"off_peak": map[string]any{
						"time_windows":            []any{"22:00-06:00"},
						"before_consumption_rate": float64(1),
					},
				},
			},
		},
	})
	if out.BillingSchedule == nil {
		t.Fatal("应保留活动时间表")
	}
	if out.Billing == nil {
		t.Fatal("应解析出基础费率")
	}
	if out.Billing.RateRole != "base" {
		t.Errorf("应为 base 角色，实际 %q", out.Billing.RateRole)
	}
	// 有活动时不该写 multiplier（避免把活动价当常态价）
	if out.Multiplier != nil {
		t.Error("有活动时间表时不该写 multiplier")
	}
}

// workbuddy 的 credits 文本。
func TestBillingWorkBuddy(t *testing.T) {
	cases := map[string]float64{
		"x1.5":         1.5,
		"×2":           2,
		"x1":           1,
		"x0.5 credits": 0.5,
	}
	for text, want := range cases {
		out := ParseBillingMetadata("workbuddy", map[string]any{"credits": text})
		if out.Billing == nil {
			t.Errorf("%q 应解析出倍率", text)
			continue
		}
		if out.Billing.Value != want {
			t.Errorf("%q 应为 %v，实际 %v", text, want, out.Billing.Value)
		}
	}
}

// raccoon 的有效倍率优先。
func TestBillingRaccoon(t *testing.T) {
	out := ParseBillingMetadata("raccoon", map[string]any{
		"billing_multiplier":           float64(2),
		"billing_effective_multiplier": float64(1),
	})
	if out.Billing == nil || out.Billing.Value != 1 {
		t.Fatalf("应取有效倍率 1，实际 %+v", out.Billing)
	}
	if out.Billing.Original == nil || *out.Billing.Original != 2 {
		t.Errorf("原价应为 2，实际 %v", out.Billing.Original)
	}
}

// catpaw 的 rateMultiplier。
func TestBillingCatPaw(t *testing.T) {
	out := ParseBillingMetadata("catpaw", map[string]any{
		"extendedInfo": map[string]any{"rateMultiplier": "1.5"},
	})
	if out.Billing == nil || out.Billing.Value != 1.5 {
		t.Fatalf("应读出 1.5，实际 %+v", out.Billing)
	}
	// "x1.5x" 两头都是 x 应判不可读
	out2 := ParseBillingMetadata("catpaw", map[string]any{
		"extendedInfo": map[string]any{"rateMultiplier": "x1.5x"},
	})
	if out2.Billing != nil {
		t.Error("两头 x 的写法应判不可读")
	}
}

// loomy 的模型名末尾括号。
func TestBillingLoomy(t *testing.T) {
	out := ParseBillingMetadata("loomy", map[string]any{
		"name": "GLM-5.3-Flash (x2)",
	})
	if out.Billing == nil || out.Billing.Value != 2 {
		t.Fatalf("应读出 2，实际 %+v", out.Billing)
	}
	if out.Billing.Source != "name" {
		t.Errorf("source 不对: %q", out.Billing.Source)
	}
}

// copilot 的 pricing。
func TestBillingCopilot(t *testing.T) {
	out := ParseBillingMetadata("github-copilot", map[string]any{
		"pricing": map[string]any{
			"premium_requests": map[string]any{"multiplier": float64(1)},
		},
	})
	if out.Billing == nil || out.Billing.Value != 1 {
		t.Fatalf("应读出 1，实际 %+v", out.Billing)
	}
}

// 未知供应商返回空。
func TestBillingUnknownProvider(t *testing.T) {
	out := ParseBillingMetadata("unknown-provider", map[string]any{
		"price_factor": float64(2),
	})
	if out.Billing != nil {
		t.Error("未知供应商不该解析")
	}
}

// nil 输入不 panic。
func TestBillingNilInput(t *testing.T) {
	out := ParseBillingMetadata("qoder", nil)
	if out == nil {
		t.Fatal("应返回非 nil")
	}
	if out.Billing != nil {
		t.Error("nil 输入不该解析出倍率")
	}
}

// 倍率 0 应判免费。
func TestBillingZeroIsFree(t *testing.T) {
	out := ParseBillingMetadata("qoder", map[string]any{
		"price_factor": float64(0),
	})
	if out.Billing == nil || out.Billing.Value != 0 {
		t.Fatalf("应读出 0，实际 %+v", out.Billing)
	}
	if out.Free == nil || !*out.Free {
		t.Error("倍率 0 应判免费")
	}
}
