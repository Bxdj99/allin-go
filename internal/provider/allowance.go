package provider

import (
	"math"
	"time"
)

// 统一额度（allowance）抽象。
//
// 为什么需要这层：上游 All-in（Java 版）的 ProviderAllowance 把「各家
// 五花八门的用量响应」归一到同一个结构，选号、面板、保底都只看这一个结构。
// Go 版之前只给 WorkBuddy 接了积分，其它供应商一律「不支持查余额」，
// 结果 strictAdmit 里那条「不支持查余额 → 放行」把它们当成没有额度概念，
// 保底策略对它们完全失效。
//
// 这里的结构对齐上游：unit 说明单位（percent / credits / requests / USD），
// windows 是若干个额度窗口，remaining 是账号级余额（可能没有）。
//
// 铁律：nil 表示「读不到」，绝不表示「用完了」。上游注释原话：
// "Null means no readable allowance; it never means exhausted."

// AllowanceWindow 是一个额度窗口（如 Copilot 的 premium_interactions、
// MiniMax 的 interval/weekly）。
type AllowanceWindow struct {
	// Name 窗口名，如 premium_interactions / chat / interval / weekly。
	Name string `json:"name"`
	// Unit 单位，空表示沿用账号级 unit。
	Unit string `json:"unit,omitempty"`
	// Remaining 剩余量（单位见 Unit）。
	Remaining *float64 `json:"remaining,omitempty"`
	// Total 总额（用于算比例）。
	Total *float64 `json:"total,omitempty"`
	// RemainingPercent 剩余百分比 0~100。
	RemainingPercent *float64 `json:"remainingPercent,omitempty"`
	// ResetAt 重置时间（毫秒时间戳或 ISO 字符串，原样保留）。
	ResetAt any `json:"resetAt,omitempty"`
	// Aside 为 true 表示这是附属窗口，不参与总量求和（上游 Qoder 用）。
	Aside bool `json:"aside,omitempty"`
}

// Allowance 是账号级额度快照。
type Allowance struct {
	// Kind 固定 "allowance"，与上游对齐，方便直接透传给面板。
	Kind string `json:"kind"`
	// Scope 固定 "account"。
	Scope string `json:"scope"`
	// Unit 账号级单位：percent / credits / requests / USD / count。
	Unit string `json:"unit"`
	// Remaining 账号级剩余量。
	Remaining *float64 `json:"remaining,omitempty"`
	// Windows 各窗口明细。
	Windows []AllowanceWindow `json:"windows"`
	// ModelPools 按模型分池的额度（MiniMax 用）。
	ModelPools []AllowancePool `json:"modelPools,omitempty"`
	// DailyGrantRemaining 每日赠送剩余（Raccoon 用）。
	DailyGrantRemaining *float64 `json:"dailyGrantRemaining,omitempty"`
	// ObservedAt 观测时间（毫秒）。
	ObservedAt int64 `json:"observedAt"`
}

// AllowancePool 是按模型分的额度池。
type AllowancePool struct {
	Name    string            `json:"name"`
	Windows []AllowanceWindow `json:"windows"`
}

// IsEmpty 判断这份快照是否什么也没读到 —— 等价于上游的 done() 返回 nil。
func (a *Allowance) IsEmpty() bool {
	if a == nil {
		return true
	}
	return a.Remaining == nil && len(a.Windows) == 0 && len(a.ModelPools) == 0
}

// BestRemaining 取「最能代表这个账号还剩多少」的数值，供选号与保底使用。
//
// 优先账号级 remaining；没有就取第一个带 remaining 的窗口；
// 都没有则退回第一个窗口的 remainingPercent（此时 ok 仍为 true，
// 但单位是百分比，调用方要按 unit 判断能不能直接比大小）。
func (a *Allowance) BestRemaining() (float64, bool) {
	if a == nil {
		return 0, false
	}
	if a.Remaining != nil {
		return *a.Remaining, true
	}
	for _, w := range a.Windows {
		if w.Aside {
			continue
		}
		if w.Remaining != nil {
			return *w.Remaining, true
		}
	}
	for _, w := range a.Windows {
		if w.Aside {
			continue
		}
		if w.RemainingPercent != nil {
			return *w.RemainingPercent, true
		}
	}
	for _, p := range a.ModelPools {
		for _, w := range p.Windows {
			if w.Remaining != nil {
				return *w.Remaining, true
			}
		}
	}
	return 0, false
}

// PercentOnly 表示这份快照只有百分比、没有绝对量。
// 此时 BestRemaining 的返回值不能当成「积分」参与保底比较。
func (a *Allowance) PercentOnly() bool {
	if a == nil {
		return false
	}
	if a.Remaining != nil {
		return a.Unit == "percent"
	}
	for _, w := range a.Windows {
		if w.Aside {
			continue
		}
		if w.Remaining != nil {
			return false
		}
	}
	return true
}

// newAllowance 构造一个空快照。
func newAllowance(unit string, at int64) *Allowance {
	return &Allowance{Kind: "allowance", Scope: "account", Unit: unit, Windows: []AllowanceWindow{}, ObservedAt: at}
}

func f64(v float64) *float64 { return &v }

// nonneg 取非负数，取不到返回 nil（对齐上游 nonnegative）。
func nonneg(v any) *float64 {
	switch x := v.(type) {
	case float64:
		if x >= 0 && !math.IsNaN(x) && !math.IsInf(x, 0) {
			return &x
		}
	case int:
		if x >= 0 {
			f := float64(x)
			return &f
		}
	case int64:
		if x >= 0 {
			f := float64(x)
			return &f
		}
	case interface{ Float64() (float64, error) }:
		if f, err := x.Float64(); err == nil && f >= 0 {
			return &f
		}
	}
	return nil
}

// pct 取 0~100 的百分比（对齐上游 percent）。
func pct(v any) *float64 {
	p := nonneg(v)
	if p == nil || *p > 100 {
		return nil
	}
	return p
}

// ParseResetAny 把各家的重置时间统一成 time.Time。
// 可能给的是毫秒时间戳、秒时间戳或 ISO 字符串。
//
// 导出是因为 gateway 侧也要用；provider 内部另有同名小写版本避免重复。
func ParseResetAny(v any) time.Time {
	switch x := v.(type) {
	case int64:
		if x <= 0 {
			return time.Time{}
		}
		if x > 1e12 {
			return time.UnixMilli(x)
		}
		return time.Unix(x, 0)
	case float64:
		return ParseResetAny(int64(x))
	case string:
		for _, layout := range []string{
			time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02 15:04:05", "2006-01-02",
		} {
			if t, err := time.Parse(layout, x); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}
