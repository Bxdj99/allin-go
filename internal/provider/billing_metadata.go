package provider

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// 各家模型的计费倍率解析。
//
// 移植自上游 ModelBillingMetadata.java。
//
// 用途：面板要显示「这个模型花多少倍积分」。各家把这个倍率放在完全不同的字段里：
//
//	qoder         price_factor / priceFactor（含促销折扣）
//	trae          display_contact_config.consumption_rate.data.rate
//	workbuddy     credits 字段里的 "x1.5" 这种文本
//	raccoon       billing_effective_multiplier / billing_multiplier
//	catpaw        extendedInfo.rateMultiplier
//	loomy         模型名末尾的 "(x2)" 括号
//	copilot       pricing.premium_requests.multiplier
//
// 核心原则（上游注释原话）：
// **只提取供应商文档明确给出的倍率，绝不猜测 token 价格。**
//
// 关键取舍：
//   - 读不到就是 nil，不能当 1 倍 —— 1 倍是「确定不花钱」，与「不知道」完全不同；
//   - 非法值不隐含免费（is_free 单独存在不算数字倍率）；
//   - 促销场景要保留原价，让面板能显示「原价 x2 → 现价 x1」；
//   - 有活动时间表时**只保留时间表，不冻结观察到的倍率**
//     （否则活动结束后面板还显示活动价）。

// 各家倍率的文本格式。
var (
	// workbuddyRe 匹配 "x1.5" / "×2" / "x1.5 credits"
	workbuddyBillingRe = regexp.MustCompile(`(?i)^\s*[x×]\s*(\d+(?:\.\d+)?)\s*(?:credits)?\s*$`)
	// loomyRe 匹配模型名末尾的 "(x2)"
	loomyBillingRe = regexp.MustCompile(`(?i)\(\s*x\s*(\d+(?:\.\d+)?)\s*\)\s*$`)
	// catpawRe 匹配 "x1.5" / "1.5x" / "1.5"
	catpawBillingRe = regexp.MustCompile(`(?i)^\s*(?:[x×]\s*)?(\d+(?:\.\d+)?)(?:\s*[x×])?\s*$`)
)

// BillingInfo 是一个模型的计费信息。
type BillingInfo struct {
	// Kind 固定 "multiplier"。
	Kind string `json:"kind"`
	// Value 是倍率值。
	Value float64 `json:"value"`
	// Source 是读取来源（字段路径），供排查。
	Source string `json:"source"`
	// Scope 固定 "model"。
	Scope string `json:"scope"`
	// ObservedAt 是观测时间戳（0 表示未知）。
	ObservedAt int64 `json:"observedAt,omitempty"`
	// Original 是促销前的原价（有促销时才有）。
	Original *float64 `json:"original,omitempty"`
	// RateRole 在活动场景下为 "base"。
	RateRole string `json:"rateRole,omitempty"`
}

// BillingSchedule 是活动折扣的时间表。
type BillingSchedule struct {
	Source   string         `json:"source"`
	Activity map[string]any `json:"activity"`
}

// BillingMetadata 是解析结果。
type BillingMetadata struct {
	Billing         *BillingInfo     `json:"billing,omitempty"`
	BillingSchedule *BillingSchedule `json:"billingSchedule,omitempty"`
	Multiplier      *float64         `json:"multiplier,omitempty"`
	Free            *bool            `json:"free,omitempty"`
}

// billingNumber 取一个非负数值（可接受数字字符串）。
func billingNumber(v any, allowString bool) *float64 {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	case string:
		if !allowString {
			return nil
		}
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		parsed, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil
		}
		f = parsed
	default:
		return nil
	}
	if f < 0 || f != f || f > 1e308 || f < -1e308 {
		return nil
	}
	return &f
}

// billingMatch 用正则从字符串里提取倍率。
func billingMatch(v any, re *regexp.Regexp) *float64 {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	m := re.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil || f < 0 {
		return nil
	}
	return &f
}

// billingFirst 返回第一个非 nil 的值。
func billingFirst(raw map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, has := raw[k]; has && v != nil {
			return v
		}
	}
	return nil
}

// billingObject 取一个对象（可能是 JSON 字符串）。
func billingObject(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		return x
	case string:
		var out map[string]any
		if json.Unmarshal([]byte(x), &out) == nil {
			return out
		}
	}
	return nil
}

// ParseBillingMetadata 解析一个模型的计费倍率。
//
// 返回的 BillingMetadata 可能全为空（表示这家没给倍率）。
func ParseBillingMetadata(provider string, raw map[string]any) *BillingMetadata {
	out := &BillingMetadata{}
	if raw == nil || provider == "" {
		return out
	}

	var rate, original *float64
	var source string
	var schedule map[string]any

	switch strings.ToLower(provider) {
	case "qoder":
		price := billingFirst(raw, "price_factor", "priceFactor")
		rate = billingNumber(price, false)
		if _, has := raw["price_factor"]; has {
			source = "price_factor"
		} else {
			source = "priceFactor"
		}
		promo := billingObject(billingFirst(raw, "promotion", "prommotion"))
		before := billingNumber(billingFirst(promo, "before_promotion_price_factor", "beforePromotionPriceFactor"), false)
		discount := billingNumber(billingFirst(promo, "discount_factor", "discountFactor"), false)
		active, _ := promo["active"].(bool)
		if rate != nil && promo != nil && active && before != nil && *before > 0 {
			if *rate == 0 {
				if discount == nil {
					rate = nil
				} else {
					v := *before * *discount
					rate = &v
					source = "promotion.discount_factor"
				}
			}
			if rate != nil && *before > *rate {
				original = before
			}
		} else if rate != nil {
			was := billingNumber(billingFirst(raw, "original_price_factor", "originalPriceFactor"), false)
			if was != nil && *was > *rate {
				original = was
			}
		}
		// is_free 单独存在不算数字倍率；非法显式价格不隐含免费

	case "trae", "trae-cn", "trae-international":
		cfg := billingObject(raw["display_contact_config"])
		if cfg == nil {
			break
		}
		if cons, ok := cfg["consumption_rate"].(map[string]any); ok {
			if enabled, has := cons["enable"].(bool); !has || enabled {
				if data, ok := cons["data"].(map[string]any); ok {
					rate = billingNumber(data["rate"], true)
				}
			}
		}
		source = "display_contact_config.consumption_rate.data.rate"
		// 折扣优先于基础费率
		if disc, ok := cfg["discount"].(map[string]any); ok {
			if enabled, _ := disc["enable"].(bool); enabled {
				if dd, ok := disc["data"].(map[string]any); ok {
					after := billingNumber(dd["consumption_rate"], true)
					before := billingNumber(dd["original_consumption_rate"], true)
					if after != nil {
						rate = after
						source = "display_contact_config.discount.data.consumption_rate"
					}
					if before != nil && rate != nil && *before > *rate {
						original = before
					}
				}
			}
		}
		// 活动折扣：只保留时间表，不冻结观察到的费率
		if act, ok := cfg["activity_discount"].(map[string]any); ok {
			if enabled, _ := act["enable"].(bool); enabled {
				if ad, ok := act["data"].(map[string]any); ok {
					if off, ok := ad["off_peak"].(map[string]any); ok {
						if _, has := off["time_windows"].([]any); has {
							schedule = act
							if base := billingNumber(off["before_consumption_rate"], true); base != nil {
								rate = base
								source = "display_contact_config.activity_discount.data.off_peak.before_consumption_rate"
								original = nil
							} else {
								rate = nil
								original = nil
							}
						}
					}
				}
			}
		}

	case "workbuddy", "workbuddy-ai":
		rate = billingMatch(raw["credits"], workbuddyBillingRe)
		source = "credits"

	case "raccoon":
		base := billingNumber(raw["billing_multiplier"], true)
		eff := billingNumber(raw["billing_effective_multiplier"], true)
		if eff != nil {
			rate = eff
			source = "billing_effective_multiplier"
		} else {
			rate = base
			source = "billing_multiplier"
		}
		if rate == nil {
			rate = billingNumber(raw["multiplier"], false)
			source = "saved_catalog.multiplier"
		}
		if eff != nil && base != nil && *base > *eff {
			original = base
		}

	case "catpaw":
		if ext, ok := raw["extendedInfo"].(map[string]any); ok {
			v := ext["rateMultiplier"]
			if s, isStr := v.(string); isStr {
				// "x1.5x" 这种两头都是 x 的写法判为不可读
				trimmed := strings.TrimSpace(s)
				low := strings.ToLower(trimmed)
				if strings.HasPrefix(low, "x") || strings.HasPrefix(low, "×") {
					if strings.HasSuffix(low, "x") || strings.HasSuffix(low, "×") {
						rate = nil
					} else {
						rate = billingMatch(s, catpawBillingRe)
					}
				} else {
					rate = billingMatch(s, catpawBillingRe)
				}
			} else {
				rate = billingNumber(v, false)
			}
			source = "extendedInfo.rateMultiplier"
		}

	case "loomy":
		rate = billingMatch(raw["name"], loomyBillingRe)
		source = "name"
		if rate == nil {
			rate = billingMatch(raw["display_name"], loomyBillingRe)
			source = "display_name"
		}

	case "copilot", "github-copilot":
		if pricing, ok := raw["pricing"].(map[string]any); ok {
			if premium, ok := pricing["premium_requests"].(map[string]any); ok {
				rate = billingNumber(premium["multiplier"], true)
			}
		}
		source = "pricing.premium_requests.multiplier"

	default:
		return out
	}

	// 观测时间：优先 billing.observedAt，其次 catalogObservedAt
	var observed int64
	if prev, ok := raw["billing"].(map[string]any); ok {
		if v := billingNumber(prev["observedAt"], false); v != nil && *v > 0 {
			observed = int64(*v)
		}
	}
	if observed == 0 {
		if v := billingNumber(raw["catalogObservedAt"], false); v != nil && *v > 0 {
			observed = int64(*v)
		}
	}

	if schedule != nil {
		out.BillingSchedule = &BillingSchedule{
			Source:   "display_contact_config.activity_discount",
			Activity: schedule,
		}
	}

	if rate != nil {
		info := &BillingInfo{
			Kind: "multiplier", Value: *rate, Source: source,
			Scope: "model", ObservedAt: observed,
		}
		if original != nil {
			info.Original = original
		}
		if schedule != nil {
			info.RateRole = "base"
		}
		out.Billing = info
		// 有活动时间表时不写 multiplier/free（避免把活动价当常态价）
		if schedule == nil {
			v := *rate
			out.Multiplier = &v
			free := *rate == 0
			out.Free = &free
		}
	} else if strings.EqualFold(provider, "qoder") {
		// qoder 没给 price_factor 但明确 is_free 时才判免费
		if _, has1 := raw["price_factor"]; !has1 {
			if _, has2 := raw["priceFactor"]; !has2 {
				if isFree, ok := billingFirst(raw, "is_free", "isFree").(bool); ok && isFree {
					t := true
					out.Free = &t
				}
			}
		}
	}

	return out
}
