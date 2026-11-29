package provider

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// 各家用量响应的解析，逐条对齐上游 ProviderAllowance.java。
//
// 上游的取舍原则这里全部保留：
//   - 读不到就返回 nil，绝不当成 0；
//   - 百分比必须落在 0~100，否则视为读不到；
//   - 「unlimited 但 has_quota=false」其实是额度用尽（GitHub 就是这么标的）。

// allowanceFromCodex 解析 Codex 的 rate_limit 结构。
//
// 上游逻辑：rate_limit.primary_window / secondary_window 各是一个窗口，
// 给的是 used_percent，剩余百分比 = 100 - used。
func allowanceFromCodex(raw map[string]any, at int64) *Allowance {
	if raw == nil {
		return nil
	}
	out := newAllowance("percent", at)
	if limits, ok := raw["rate_limit"].(map[string]any); ok {
		for _, key := range []string{"primary_window", "secondary_window"} {
			w, ok := limits[key].(map[string]any)
			if !ok {
				continue
			}
			used := pct(w["used_percent"])
			var left *float64
			if used != nil {
				left = f64(100 - *used)
			}
			appendWindow(out, key, left, w["reset_at"])
		}
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

// allowanceFromCline 解析 Cline 的余额与套餐限额。
//
// balanceUSD 是美元余额；limits[] 每项有 type / percentUsed / resetsAt。
func allowanceFromCline(raw map[string]any, at int64) *Allowance {
	if raw == nil {
		return nil
	}
	dollars := nonneg(raw["balanceUSD"])
	unit := "percent"
	if dollars != nil {
		unit = "USD"
	}
	out := newAllowance(unit, at)
	if dollars != nil {
		out.Remaining = dollars
	}
	if limits, ok := raw["limits"].([]any); ok {
		for _, it := range limits {
			w, ok := it.(map[string]any)
			if !ok {
				continue
			}
			name, _ := w["type"].(string)
			name = strings.TrimSpace(name)
			if name == "" || len(name) > 64 {
				continue
			}
			used := pct(w["percentUsed"])
			var left *float64
			if used != nil {
				left = f64(100 - *used)
			}
			appendWindow(out, name, left, w["resetsAt"])
		}
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

// allowanceFromCatPaw 解析妙手的 credit 余额。
func allowanceFromCatPaw(raw map[string]any, at int64) *Allowance {
	if raw == nil {
		return nil
	}
	if _, bad := raw["error"]; bad {
		return nil
	}
	credit := nonneg(raw["credit"])
	if credit == nil {
		credit = nonneg(raw["availableCredits"])
	}
	if credit == nil {
		credit = nonneg(raw["balance"])
	}
	if credit == nil {
		credit = nonneg(raw["available"])
	}
	if credit == nil {
		return nil
	}
	out := newAllowance("credits", at)
	out.Remaining = credit
	return out
}

// allowanceFromCopilot 解析 GitHub Copilot 的配额快照。
//
// 这里有个必须照抄的细节：unlimited=true 但 has_quota=false 的 premium 池，
// 其实是「额度已用尽」，GitHub 会暂停席位 —— 上游把它记为剩余 0 而不是无限。
// 其它 unlimited 快照没有可陈述的份额，直接跳过（编一个数就是造假）。
func allowanceFromCopilot(raw map[string]any, at int64) *Allowance {
	if raw == nil {
		return nil
	}
	out := newAllowance("percent", at)
	snapshots, _ := raw["quota_snapshots"].(map[string]any)

	rootReset := raw["quota_reset_date_utc"]
	if rootReset == nil {
		rootReset = raw["quota_reset_date"]
	}
	if rootReset == nil {
		rootReset = raw["limited_user_reset_date"]
	}

	for _, name := range []string{"premium_interactions", "chat", "completions"} {
		q, ok := snapshots[name].(map[string]any)
		if !ok {
			continue
		}
		premium := name == "premium_interactions"
		reset := copilotReset(q["quota_reset_at"], rootReset)

		if unlimited, _ := q["unlimited"].(bool); unlimited {
			if premium {
				if hasQuota, present := q["has_quota"]; present {
					if b, _ := hasQuota.(bool); !b {
						appendWindow(out, name, f64(0), reset)
					}
				}
			}
			continue
		}

		limit := nonneg(q["entitlement"])
		if limit != nil && *limit <= 0 {
			continue
		}
		left := nonneg(q["quota_remaining"])
		if left == nil {
			left = nonneg(q["remaining"])
		}
		var p *float64
		if pctv := pct(q["percent_remaining"]); pctv != nil {
			p = pctv
		}
		// 计数才是精确读数，百分比只是兜底
		if limit != nil && *limit > 0 && left != nil {
			v := math.Max(0, math.Min(100, 100*(*left)/(*limit)))
			p = &v
		}
		appendWindow(out, name, p, reset)
		if premium && left != nil {
			out.Remaining = left
			tokenBased, _ := q["token_based_billing"].(bool)
			if !tokenBased {
				tokenBased, _ = raw["token_based_billing"].(bool)
			}
			if tokenBased {
				out.Unit = "credits"
			} else {
				out.Unit = "requests"
			}
		}
	}

	// 老格式：monthly_quotas + limited_user_quotas
	if snapshots == nil {
		totals, ok1 := raw["monthly_quotas"].(map[string]any)
		lefts, ok2 := raw["limited_user_quotas"].(map[string]any)
		if ok1 && ok2 {
			for _, name := range []string{"chat", "completions"} {
				total := nonneg(totals[name])
				left := nonneg(lefts[name])
				if total != nil && *total > 0 && left != nil {
					v := math.Max(0, math.Min(100, 100*(*left)/(*total)))
					appendWindow(out, name, &v, rootReset)
				}
			}
		}
	}

	if out.IsEmpty() {
		return nil
	}
	return out
}

// copilotReset 取窗口自己的重置时间；为 0 或空串时沿用根级。
func copilotReset(own, root any) any {
	if n, ok := own.(float64); ok {
		if n > 0 {
			return own
		}
		return root
	}
	if s, ok := own.(string); ok {
		if strings.TrimSpace(s) == "" {
			return root
		}
		return own
	}
	return root
}

// allowanceFromQoder 解析 Qoder 的三个顺序池（user / addOn / orgResourcePackage）。
//
// 上游对「未知」的处理很严格：任何一个池的 unit 不是 credits、或者拿不到
// total、或者既没有 used 也没有 remaining，整份快照就作废（返回 nil）。
// 因为 Qoder 的池是顺序消耗的，只读一部分会得出错误的总量。
func allowanceFromQoder(raw map[string]any, at int64) *Allowance {
	if raw == nil {
		return nil
	}
	if mode, _ := raw["displayMode"].(string); mode != "qoder" {
		return nil
	}
	usage, ok := raw["qoderUsage"].(map[string]any)
	if !ok {
		return nil
	}

	fields := [][2]string{
		{"userQuota", "user_quota"},
		{"addOnQuota", "add_on_quota"},
		{"orgResourcePackage", "org_resource_package"},
	}
	out := newAllowance("credits", at)
	var sum, totalSum float64
	known := 0

	var reset any
	if v, has := usage["expiresAt"]; has {
		reset = v
	} else {
		reset = usage["expires_at"]
	}

	for i, f := range fields {
		var value any
		if v, has := usage[f[0]]; has {
			value = v
		} else {
			value = usage[f[1]]
		}
		pool, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if u, has := pool["unit"]; has && u != nil {
			if s, _ := u.(string); s != "credits" {
				return nil
			}
		}
		capRaw := pool["total"]
		if _, isNum := capRaw.(float64); !isNum {
			capRaw = pool["cap"]
		}
		capv, isNum := capRaw.(float64)
		if !isNum || math.IsNaN(capv) || math.IsInf(capv, 0) || capv < 0 {
			return nil
		}
		cap := capv
		var left float64
		if cap > 0 {
			if usedv, ok := pool["used"].(float64); ok {
				left = cap - usedv
			} else if remv, ok := pool["remaining"].(float64); ok {
				left = remv
			} else {
				return nil
			}
			if math.IsNaN(left) || math.IsInf(left, 0) {
				return nil
			}
			left = math.Max(0, math.Min(cap, left))
		}
		w := AllowanceWindow{Name: qoderTurnPoolName(i), Unit: "credits", Remaining: f64(left), Total: f64(cap)}
		if cap > 0 {
			w.RemainingPercent = f64(100 * left / cap)
		}
		if i == 0 && cap > 0 && reset != nil {
			w.ResetAt = reset
		}
		out.Windows = append(out.Windows, w)
		sum += left
		totalSum += cap
		known++
	}

	if known == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) || math.IsNaN(totalSum) || math.IsInf(totalSum, 0) {
		return nil
	}
	if known > 1 && totalSum > 0 {
		all := AllowanceWindow{Name: "Total credits", Unit: "credits", Remaining: f64(sum), Total: f64(totalSum), RemainingPercent: f64(100 * sum / totalSum)}
		if reset != nil && len(out.Windows) > 0 && out.Windows[0].ResetAt != nil {
			all.ResetAt = reset
		}
		rest := make([]AllowanceWindow, 0, len(out.Windows))
		for _, w := range out.Windows {
			w.Aside = true
			rest = append(rest, w)
		}
		out.Windows = append([]AllowanceWindow{all}, rest...)
	}
	out.Remaining = f64(sum)
	return out
}

// qoderTurnPoolName 对应上游 QoderCredits.TURN_POOLS。
func qoderTurnPoolName(i int) string {
	names := []string{"userQuota", "addOnQuota", "orgResourcePackage"}
	if i >= 0 && i < len(names) {
		return names[i]
	}
	return "pool"
}

// allowanceFromMiniMax 解析 MiniMax 的 model_remains 结构。
//
// 这块是全上游最绕的：general 是账号级，其它 model 各成池；
// status 3 表示该窗口不存在（上游用「unlimited/0 计数」表示缺席），
// status 2 表示已用尽（剩余强制 0）。
func allowanceFromMiniMax(raw map[string]any, at int64) *Allowance {
	if raw == nil {
		return nil
	}
	if br, ok := raw["base_resp"].(map[string]any); ok {
		if code, ok := br["status_code"].(float64); ok && code != 0 {
			return nil
		}
	}
	rows, _ := raw["model_remains"].([]any)
	out := newAllowance("percent", at)
	var pools []AllowancePool

	for _, it := range rows {
		row, ok := it.(map[string]any)
		if !ok {
			continue
		}
		model, _ := row["model_name"].(string)
		model = strings.TrimSpace(model)
		if model == "" || len(model) > 64 {
			continue
		}
		general := strings.EqualFold(model, "general")

		intervalStatus := intOf(row["current_interval_status"])
		weeklyStatus := intOf(row["current_weekly_status"])
		if !general && intervalStatus == 3 && weeklyStatus == 3 {
			it0 := nonneg(row["current_interval_total_count"])
			wk0 := nonneg(row["current_weekly_total_count"])
			if it0 != nil && *it0 == 0 && wk0 != nil && *wk0 == 0 {
				continue
			}
		}

		var modelWindows []AllowanceWindow
		for _, part := range []string{"interval", "weekly"} {
			prefix := "current_" + part + "_"
			status := intOf(row[prefix+"status"])
			if status == 3 {
				continue
			}
			left := pct(row[prefix+"remaining_percent"])
			used := miniPercent(row[prefix+"used_percent"])
			total := miniPercent(row[prefix+"total_percent"])
			if total == nil && part == "weekly" {
				if boost := nonneg(row["weekly_boost_permille"]); boost != nil && *boost > 1000 {
					total = f64(*boost / 10)
				}
			}
			if status == 2 {
				left = f64(0)
			} else if used != nil {
				ok := true
				if general && total != nil && *total <= 0 {
					ok = false
				}
				if ok {
					divisor := 100.0
					if total != nil && *total > 0 {
						divisor = *total
					}
					left = f64(math.Max(0, 100-*used/divisor*100))
				}
			}
			var reset any
			if part == "weekly" {
				reset = row["weekly_end_time"]
			} else {
				reset = row["end_time"]
			}
			if n, ok := reset.(float64); ok && n > 0 && n < 1e12 {
				reset = int64(n) * 1000
			}
			if general {
				appendWindow(out, part, left, reset)
			} else {
				if left == nil {
					continue
				}
				w := AllowanceWindow{Name: part, RemainingPercent: left}
				cnt := nonneg(row[prefix+"used_count"])
				cntTotal := nonneg(row[prefix+"total_count"])
				if cnt != nil && cntTotal != nil && *cntTotal > 0 && *cnt <= *cntTotal {
					rem := *cntTotal - *cnt
					if status == 2 {
						rem = 0
					}
					w.Remaining = f64(rem)
					w.Total = cntTotal
					w.Unit = "count"
				}
				if n, ok := reset.(float64); ok && n > 0 {
					w.ResetAt = reset
				}
				modelWindows = append(modelWindows, w)
			}
		}
		if !general && len(modelWindows) > 0 {
			pools = append(pools, AllowancePool{Name: model, Windows: modelWindows})
		}
	}

	if len(pools) > 0 {
		out.ModelPools = pools
	}
	if out.IsEmpty() && len(pools) == 0 {
		return nil
	}
	return out
}

// allowanceFromLoomy 解析 Loomy 的钱包（永久 + 每日）。
func allowanceFromLoomy(permanent, dailyLimit, dailyRemaining, daily *float64, at int64) *Allowance {
	out := newAllowance("credits", at)
	p := nonnegPtr(permanent)
	limit := nonnegPtr(dailyLimit)
	left := nonnegPtr(dailyRemaining)

	exact := limit != nil && left != nil && *left <= *limit
	if !exact {
		left = nonnegPtr(daily)
	}
	// 北京时间的下一个零点
	midnight := (floorDiv(at+8*3600000, 86400000)+1)*86400000 - 8*3600000
	if p != nil {
		out.Remaining = p
	}
	if left != nil {
		dw := AllowanceWindow{Name: "daily", Unit: "credits", Remaining: left}
		if exact {
			dw.Total = limit
			if *limit > 0 {
				dw.RemainingPercent = f64(100 * *left / *limit)
			}
			dw.ResetAt = midnight
		} else {
			// 每日上限未知时不能编一个重置时间，标成附属窗口即可
			dw.Aside = true
		}
		out.Windows = append(out.Windows, dw)
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func nonnegPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return nil
	}
	return &v
}

// appendWindow 往快照里加一个窗口；remaining 为 nil 时不加。
func appendWindow(a *Allowance, name string, remaining *float64, reset any) {
	if remaining == nil {
		return
	}
	w := AllowanceWindow{Name: name, RemainingPercent: remaining}
	if reset != nil {
		w.ResetAt = reset
	}
	a.Windows = append(a.Windows, w)
}

// intOf 把 JSON 里的数字取成 int。
func intOf(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	}
	return 0
}

// miniPercent 解析 MiniMax 的百分比字段（可能是 "12.5%" 这种字符串）。
func miniPercent(v any) *float64 {
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		s = strings.TrimSuffix(s, "%")
		s = strings.TrimSpace(s)
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return nonneg(f)
		}
		return nil
	}
	return nonneg(v)
}
