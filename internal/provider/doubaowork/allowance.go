package doubaowork

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 额度查询与签到状态（只读）。
//
// 上游 1.2.174 实现。四个接口：
//   /alice/commerce/sale/subscription/quota/summary/   额度汇总（分三类）
//   /alice/commerce/sale/subscription/overview/        订阅概览
//   /alice/commerce/marketing/card/list/               营销赠卡
//   /alice/ug/campaign/v3/detail/                      签到详情（只读）
//
// 重要：签到**只查不签**。上游注释明确写了 never writes checkin，
// 我们保持同样的口径 —— 自动签到是另一件事，需要单独确认。

const (
	quotaSummaryPath = "/alice/commerce/sale/subscription/quota/summary/"
	overviewPath     = "/alice/commerce/sale/subscription/overview/"
	cardListPath     = "/alice/commerce/marketing/card/list/"
	campaignPath     = "/alice/ug/campaign/v3/detail/"
)

// Allowance 是归一化后的额度视图。
type Allowance struct {
	Kind       string           `json:"kind"`
	Scope      string           `json:"scope"`
	Unit       string           `json:"unit"`
	ObservedAt int64            `json:"observedAt"`
	Remaining  float64          `json:"remaining,omitempty"`
	Total      float64          `json:"total,omitempty"`
	Plan       string           `json:"plan,omitempty"`
	Windows    []AllowanceEntry `json:"windows"`
}

// AllowanceEntry 是一个额度窗口。
type AllowanceEntry struct {
	Name             string  `json:"name"`
	Unit             string  `json:"unit"`
	Remaining        float64 `json:"remaining,omitempty"`
	Total            float64 `json:"total,omitempty"`
	Amount           float64 `json:"amount,omitempty"`
	Limit            float64 `json:"limit,omitempty"`
	RemainingPercent float64 `json:"remainingPercent,omitempty"`
	ResetAt          int64   `json:"resetAt,omitempty"`
	RunsOutAt        int64   `json:"runsOutAt,omitempty"`
	Aside            bool    `json:"aside,omitempty"`
}

// CheckinStatus 是签到状态（只读）。
type CheckinStatus struct {
	Found     bool `json:"found"`
	Claimed   bool `json:"claimed"`
	Streak    int  `json:"streak"`
	Points    int  `json:"points"`
	Claimable bool `json:"claimable"`
}

// FetchAllowance 拉并归一化额度。
//
// 任何单个接口失败都不影响整体：拿不到就少一项，不让整个查询失败。
// 只有「额度汇总」失败才算真失败（它是主数据源）。
func FetchAllowance(ctx context.Context, acct *Account) (*Allowance, error) {
	origin := acct.origin()

	summaryRaw, err := apiJSON(ctx, acct, origin+quotaSummaryPath, []byte("{}"))
	if err != nil {
		return nil, fmt.Errorf("豆包工作额度汇总暂时不可用: %w", err)
	}
	var summary map[string]any
	if err := json.Unmarshal(summaryRaw, &summary); err != nil {
		return nil, fmt.Errorf("额度汇总格式无效: %w", err)
	}

	var overview map[string]any
	if raw, err := apiJSON(ctx, acct, origin+overviewPath, []byte("{}")); err == nil {
		_ = json.Unmarshal(raw, &overview)
	}
	var cards map[string]any
	if raw, err := apiJSON(ctx, acct, origin+cardListPath, []byte("{}")); err == nil {
		_ = json.Unmarshal(raw, &cards)
	}

	// 签到：campaign_group_code 从账号里取，没有就用默认场景
	group := strings.TrimSpace(acct.BotID)
	if !strings.HasPrefix(group, "campaign:") {
		group = CampaignScene
	} else {
		group = strings.TrimPrefix(group, "campaign:")
	}
	var checkin *CheckinStatus
	if body, _ := json.Marshal(map[string]any{"campaign_group_code": group}); body != nil {
		if raw, err := apiJSON(ctx, acct, origin+campaignPath, body); err == nil {
			var detail map[string]any
			if json.Unmarshal(raw, &detail) == nil {
				checkin = parseCheckin(detail)
			}
		}
	}

	return normalizeAllowance(summary, overview, cards, checkin, time.Now().UnixMilli()), nil
}

// normalizeAllowance 把上游几个接口的原始数据归一化成一个视图。
//
// 三类额度段：
//
//	window_limit_section            订阅额度（有重置时间）
//	incentive_quota_section         活动赠送（有到期时间）
//	enterprise_window_limit_section 企业额度
func normalizeAllowance(summary, overview, cards map[string]any, checkin *CheckinStatus, now int64) *Allowance {
	out := &Allowance{
		Kind: "allowance", Scope: "account", Unit: "credits",
		ObservedAt: now, Windows: []AllowanceEntry{},
	}

	sections := []struct{ key, label, prefix string }{
		{"window_limit_section", "订阅额度", "subscription"},
		{"incentive_quota_section", "活动赠送", "bonus"},
		{"enterprise_window_limit_section", "企业额度", "subscription"},
	}

	// 先统计哪些段有数据、哪些已耗尽（用于 aside 标记）
	present := map[string]bool{}
	exhausted := map[string]bool{}
	for _, sec := range sections {
		s, _ := summary[sec.key].(map[string]any)
		groups := groupsOf(s)
		if len(groups) == 0 {
			continue
		}
		present[sec.key] = true
		exhausted[sec.key] = sectionExhausted(s)
	}

	var totalRemaining, totalCap float64
	hasAnyCount := false

	for _, sec := range sections {
		if !present[sec.key] {
			continue
		}
		s, _ := summary[sec.key].(map[string]any)
		hasAlternative := false
		for _, other := range sections {
			if other.key != sec.key && present[other.key] && !exhausted[other.key] {
				hasAlternative = true
				break
			}
		}

		for _, group := range groupsOf(s) {
			groupName, _ := group["feature_group_name"].(string)
			groupName = strings.TrimSpace(groupName)
			if groupName == "" {
				groupName = sec.label
			}
			limits, _ := group["window_limits"].([]any)
			for i, rawLimit := range limits {
				w, ok := rawLimit.(map[string]any)
				if !ok {
					continue
				}
				used, hasUsed := numOf(w["used_amount"])
				limit, hasLimit := numOf(w["total_amount"])
				usedPct, hasPct := numOf(w["used_percent"])
				endMs, hasEnd := epochMillis(w["end_time"])

				wType, _ := w["window_type"].(string)
				if wType == "" {
					wType = strconv.Itoa(i + 1)
				}
				wType = sanitizeName(wType)
				name := sec.prefix + "_" + wType
				if len(name) > 31 {
					name = name[:31]
				}

				item := AllowanceEntry{Name: name, Unit: "credits"}
				if hasUsed && hasLimit && limit > 0 {
					rem := maxF(0, limit-used)
					item.Remaining = rem
					item.Total = limit
					item.Amount = used
					item.Limit = limit
					item.RemainingPercent = clampPct(100 * rem / limit)
					totalRemaining += rem
					totalCap += limit
					hasAnyCount = true
				} else if hasPct {
					item.RemainingPercent = clampPct(100 - usedPct)
				}
				if hasEnd {
					if sec.key == "incentive_quota_section" {
						item.RunsOutAt = endMs
					} else {
						item.ResetAt = endMs
					}
				}
				if exhausted[sec.key] && hasAlternative {
					item.Aside = true
				}
				out.Windows = append(out.Windows, item)
			}
		}
	}

	// 营销赠卡
	if cards != nil {
		list, _ := cards["cards"].([]any)
		if list == nil {
			if d, ok := cards["data"].(map[string]any); ok {
				list, _ = d["cards"].([]any)
			}
		}
		for i, rawCard := range list {
			card, ok := rawCard.(map[string]any)
			if !ok {
				continue
			}
			track, _ := card["track_params"].(map[string]any)
			if track == nil {
				continue
			}
			balance, ok := numOf(track["card_balance"])
			if !ok {
				continue
			}
			entry := AllowanceEntry{
				Name: "gift_card_" + strconv.Itoa(i+1), Unit: "credits", Remaining: balance,
			}
			if usable, has := card["usable_on_current_device"].(bool); has && !usable {
				entry.Aside = true
			}
			totalRemaining += balance
			hasAnyCount = true
			out.Windows = append(out.Windows, entry)
		}
	}

	// 签到状态（只读，aside 标记表示不算进总额度）
	if checkin != nil && checkin.Found {
		rem := 0.0
		if !checkin.Claimed {
			rem = float64(maxI(0, checkin.Points))
		}
		name := "daily_checkin_done"
		if !checkin.Claimed {
			name = "daily_checkin_ready"
		}
		out.Windows = append(out.Windows, AllowanceEntry{
			Name: name, Unit: "credits", Remaining: rem, Aside: true,
		})
	}

	if !hasAnyCount {
		// 兜底：直接从 summary/overview 取「剩余总量」
		if v, ok := numOf(summary["quota_remaining_amount"]); ok {
			totalRemaining, hasAnyCount = v, true
		} else if overview != nil {
			if qb, ok := overview["quota_balance_overview"].(map[string]any); ok {
				if v, ok := numOf(qb["total_remaining_amount"]); ok {
					totalRemaining, hasAnyCount = v, true
				}
			}
		}
	}
	if hasAnyCount {
		out.Remaining = totalRemaining
	}
	if totalCap > 0 {
		out.Total = totalCap
	}

	// 套餐名
	var sub map[string]any
	if overview != nil {
		sub, _ = overview["current_subscription"].(map[string]any)
	}
	if sub == nil {
		sub, _ = summary["current_subscription"].(map[string]any)
	}
	if sub != nil {
		plan := "豆包工作"
		if disp, ok := sub["display"].(map[string]any); ok {
			if s, ok := disp["short_name"].(string); ok && s != "" {
				plan = s
			} else if s, ok := disp["product_name"].(string); ok && s != "" {
				plan = s
			}
		}
		if gift, ok := overview["is_membership_gift"].(bool); ok && gift && !strings.Contains(plan, "赠送") {
			plan += "（赠送）"
		}
		out.Plan = plan
	}
	return out
}

// groupsOf 取 window_limit_groups。
func groupsOf(section map[string]any) []map[string]any {
	if section == nil {
		return nil
	}
	arr, _ := section["window_limit_groups"].([]any)
	out := make([]map[string]any, 0, len(arr))
	for _, raw := range arr {
		if g, ok := raw.(map[string]any); ok {
			out = append(out, g)
		}
	}
	return out
}

// sectionExhausted 判断一个额度段是否已耗尽。
func sectionExhausted(section map[string]any) bool {
	if section == nil {
		return false
	}
	if v, ok := section["usage_exhausted"].(bool); ok && v {
		return true
	}
	for _, group := range groupsOf(section) {
		limits, _ := group["window_limits"].([]any)
		for _, rawLimit := range limits {
			w, ok := rawLimit.(map[string]any)
			if !ok {
				continue
			}
			used, hasUsed := numOf(w["used_amount"])
			limit, hasLimit := numOf(w["total_amount"])
			if hasUsed && hasLimit && limit > 0 && used >= limit {
				return true
			}
			if pct, ok := numOf(w["used_percent"]); ok && pct >= 100 {
				return true
			}
		}
	}
	return false
}

// parseCheckin 从 campaign detail 里取签到状态。
func parseCheckin(detail map[string]any) *CheckinStatus {
	if detail == nil {
		return nil
	}
	data := detail
	if d, ok := detail["data"].(map[string]any); ok {
		data = d
	}
	tasks, _ := data["tasks"].([]any)
	if tasks == nil {
		if cg, ok := data["campaign_group"].(map[string]any); ok {
			tasks, _ = cg["tasks"].([]any)
		}
	}
	if tasks == nil {
		return nil
	}

	var chosen map[string]any
	for _, rawTask := range tasks {
		t, ok := rawTask.(map[string]any)
		if !ok {
			continue
		}
		code, _ := t["campaign_code"].(string)
		if code == "" {
			continue
		}
		if _, has := t["daily_checkin"]; !has {
			continue
		}
		if code == "daily_signin" {
			chosen = t
			break
		}
		if chosen == nil {
			chosen = t
		}
	}
	if chosen == nil {
		return &CheckinStatus{Found: false}
	}

	daily, _ := chosen["daily_checkin"].(map[string]any)
	if daily == nil {
		return &CheckinStatus{Found: false}
	}
	claimed, _ := daily["checked_in_today"].(bool)
	streak := 0
	if v, ok := numOf(daily["continuous_days"]); ok {
		streak = int(v)
	}
	points := 0
	if reward, ok := daily["reward"].(map[string]any); ok {
		if v, ok := numOf(reward["reward_amount"]); ok {
			points = int(v)
		}
	}
	claimable := false
	if v, ok := numOf(chosen["task_status"]); ok && int(v) == 2 {
		claimable = true
	}
	return &CheckinStatus{
		Found: true, Claimed: claimed, Streak: streak,
		Points: points, Claimable: claimable,
	}
}

// numOf 把任意数值转 float64。
func numOf(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	}
	return 0, false
}

// epochMillis 解析时间戳（秒/毫秒/字符串都认）。
func epochMillis(v any) (int64, bool) {
	if v == nil {
		return 0, false
	}
	if f, ok := numOf(v); ok && f > 0 {
		// 小于 1e11 当秒
		if f < 1e11 {
			return int64(f * 1000), true
		}
		return int64(f), true
	}
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, false
		}
		for _, layout := range []string{
			time.RFC3339, "2006-01-02T15:04:05Z07:00",
			"2006-01-02 15:04:05", "2006-01-02",
		} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UnixMilli(), true
			}
		}
	}
	return 0, false
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-'
		if ok {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func maxF(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func maxI(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
