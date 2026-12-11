package gateway

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Manager 风格用量统计接口。
//
// 对齐 38 WorkBuddy Manager 的用量页：实时并发/RPM/近 3 分钟走势、今日/本周/
// 累计请求与 token、积分、缓存命中、成功率、吞吐、按模型/Key/账号/账号-模型
// 聚合、每日/每小时趋势、额度流水和上游账号状态。
//
// cost 字段按 DeepSeek 官方价目估算（见 pricing.go）；未收录价目的模型不计入
// 估算，界面显示“—”，不伪造金额。上游槽位并发没有单独配置，capacity 返回 null
// （界面显示“不限”）。

func (s *Server) handleUsageManager(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	days, _ := strconv.Atoi(q.Get("days"))
	if days <= 0 {
		days = 7
	}
	// 自定义日期范围（两端都含）。格式非法时退回 days 口径。
	start := strings.TrimSpace(q.Get("start"))
	end := strings.TrimSpace(q.Get("end"))
	if s, e, ok := normalizeDayRange(start, end); ok {
		start, end = s, e
	} else {
		start, end = "", ""
	}
	report := s.buildUsageManagerReportRange(days, start, end)
	report["ok"] = true
	writeJSON(w, http.StatusOK, report)
}

// normalizeDayRange 校验并规范化自定义日期范围，跨度上限为账本保留天数。
func normalizeDayRange(start, end string) (string, string, bool) {
	if start == "" || end == "" {
		return "", "", false
	}
	s, err1 := time.ParseInLocation("2006-01-02", start, time.Local)
	e, err2 := time.ParseInLocation("2006-01-02", end, time.Local)
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	if s.After(e) {
		s, e = e, s
	}
	if span := int(e.Sub(s).Hours()/24) + 1; span > usageLedgerRetentionDays {
		s = e.AddDate(0, 0, -(usageLedgerRetentionDays - 1))
	}
	return s.Format("2006-01-02"), e.Format("2006-01-02"), true
}

func (s *Server) handleUsageRepair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	events, days, ok := s.rebuildUsageLedger()
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok": false, "repaired": false,
			"error": "账本重建失败：源文件无法读取或写回未完成，已保留原有账本与统计",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "repaired": true, "events": events, "days": days,
	})
}

// handleUsageLedgerClear 清空用量账本（内存 + JSONL）。
//
//	POST /api/usage/ledger/clear
func (s *Server) handleUsageLedgerClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	if err := s.clearUsageLedger(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "清空账本失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": true})
}

func (s *Server) handleUsageRebuild(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	events, days, ok := s.rebuildUsageLedger()
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok": false, "rebuilt": false,
			"error": "账本重建失败：源文件无法读取或写回未完成，已保留原有账本与统计",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "rebuilt": true, "events": events, "days": days,
	})
}

func (s *Server) buildUsageManagerReport(days int) map[string]any {
	return s.buildUsageManagerReportRange(days, "", "")
}

func (s *Server) buildUsageManagerReportRange(days int, start, end string) map[string]any {
	if days < 1 {
		days = 1
	}
	if days > usageLedgerRetentionDays {
		days = usageLedgerRetentionDays
	}
	from := time.Now().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	to := time.Now().Format("2006-01-02")
	custom := start != "" && end != ""
	var snaps []ledgerDaySnapshot
	if custom {
		from, to = start, end
		if s, err1 := time.ParseInLocation("2006-01-02", start, time.Local); err1 == nil {
			if e, err2 := time.ParseInLocation("2006-01-02", end, time.Local); err2 == nil {
				days = int(e.Sub(s).Hours()/24) + 1
			}
		}
		snaps = usageDaySnapshotsBetween(from, to)
	} else {
		snaps = usageDaySnapshots(days)
	}
	allSnaps := usageDaySnapshots(usageLedgerRetentionDays)
	today := time.Now().Format("2006-01-02")

	var total, week, todayAgg ledgerAgg
	for _, d := range allSnaps {
		total.merge(&d.Total)
	}
	for _, d := range usageDaySnapshots(7) {
		week.merge(&d.Total)
	}
	// today 可能不在所选范围内，单独从全量快照里取。
	for _, d := range allSnaps {
		if d.Day == today {
			todayAgg = ledgerAgg{}
			todayAgg.merge(&d.Total)
			break
		}
	}

	byModel := map[string]*ledgerAgg{}
	byKey := map[string]*ledgerAgg{}
	byAccount := map[string]*ledgerAgg{}
	byAccountModel := map[string]*ledgerAgg{}
	for _, d := range snaps {
		for k, a := range d.ByModel {
			aggFor(byModel, k).merge(a)
		}
		for k, a := range d.ByKey {
			aggFor(byKey, k).merge(a)
		}
		for k, a := range d.ByAccount {
			aggFor(byAccount, k).merge(a)
		}
		for k, a := range d.ByAccountModel {
			aggFor(byAccountModel, k).merge(a)
		}
	}

	cfg := s.store.Snapshot()
	keyNames := map[string]string{"": "主网关口令"}
	for _, k := range cfg.APIKeys {
		if k != nil {
			name := strings.TrimSpace(k.Note)
			if name == "" {
				name = k.ID
			}
			keyNames[k.ID] = name
		}
	}
	accountNames := map[string]string{}
	providerNames := map[string]string{}
	for _, p := range cfg.Providers {
		if p == nil {
			continue
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = p.ID
		}
		providerNames[p.ID] = name
		for _, a := range p.Accounts {
			if a == nil || !a.IsEnabled() || a.Key() == "" {
				continue
			}
			name := strings.TrimSpace(a.Name)
			if name == "" {
				name = a.ID
			}
			accountNames[p.ID+"\x00"+a.ID] = name
		}
	}

	report := map[string]any{
		"range": map[string]any{
			"days":   days,
			"from":   from,
			"to":     to,
			"custom": custom,
		},
		"summary": map[string]any{
			"today_requests":          todayAgg.Requests,
			"today_tokens":            todayAgg.In + todayAgg.Out,
			"today_prompt_tokens":     todayAgg.In,
			"today_completion_tokens": todayAgg.Out,
			"today_credit":            round4(todayAgg.Credit),
			"today_cost":              aggCost(&todayAgg),
			"today_unpriced":          aggUnpriced(&todayAgg),
			"today_failed":            todayAgg.Failures,
			"today_4xx":               todayAgg.Fail4xx,
			"today_5xx":               todayAgg.Fail5xx,
			"today_cache_read":        todayAgg.CacheRead,
			"today_cache_write":       todayAgg.CacheWrite,
			"today_cache_known":       todayAgg.CacheKnown,
			"today_cache_hit_rate":    aggCacheHit(&todayAgg),
			"today_success_rate":      aggSuccess(&todayAgg),
			"today_avg_latency_ms":    aggAvgLatency(&todayAgg),
			"today_tokens_per_sec":    aggThroughput(&todayAgg),

			"week_requests":          week.Requests,
			"week_tokens":            week.In + week.Out,
			"week_prompt_tokens":     week.In,
			"week_completion_tokens": week.Out,
			"week_credit":            round4(week.Credit),
			"week_cost":              aggCost(&week),
			"week_unpriced":          aggUnpriced(&week),
			"week_failed":            week.Failures,
			"week_cache_hit_rate":    aggCacheHit(&week),
			"week_success_rate":      aggSuccess(&week),
			"week_avg_latency_ms":    aggAvgLatency(&week),
			"week_tokens_per_sec":    aggThroughput(&week),

			"total_requests":          total.Requests,
			"total_tokens":            total.In + total.Out,
			"total_prompt_tokens":     total.In,
			"total_completion_tokens": total.Out,
			"total_credit":            round4(total.Credit),
			"total_cost":              aggCost(&total),
			"total_unpriced":          aggUnpriced(&total),
			"total_failed":            total.Failures,
			"total_canceled":          total.Canceled,
			"total_unknown_usage":     total.UnknownUsage,
			"total_cache_hit_rate":    aggCacheHit(&total),
			"total_success_rate":      aggSuccess(&total),
			"total_avg_latency_ms":    aggAvgLatency(&total),
			"total_tokens_per_sec":    aggThroughput(&total),

			"active_keys":    activeKeysToday(allSnaps, today),
			"top_model":      topModelName(byModel),
			"cost_available": true,
			"cost_currency":  "CNY",
			"usage_health": map[string]any{
				"ok":         !usageLedgerDegraded.Load(),
				"logs_today": todayAgg.Requests,
				"detail":     ledgerHealthDetail(),
				"canceled":   total.Canceled,
			},
			"failures": map[string]any{
				"today_4xx": todayAgg.Fail4xx, "today_5xx": todayAgg.Fail5xx,
				"week_4xx": week.Fail4xx, "week_5xx": week.Fail5xx,
			},
		},
		"realtime": s.usageRealtime(snaps),
		"daily":    usageDailyRows(snaps),
		"hourly":   usageHourlyRows(snaps),
		"by_model": usageDimensionRows(byModel, func(k string) string { return k }, true),
		"by_key": usageDimensionRows(byKey, func(k string) string {
			if v := keyNames[k]; v != "" {
				return v
			}
			return "未知"
		}, true),
		"by_account":       usageAccountRows(byAccount, accountNames),
		"by_account_model": usageAccountModelRows(byAccountModel, accountNames),
		"credits":          usageCreditRows(snaps),
		"upstream":         usageUpstreamRows(s.pool.Snapshot(), providerNames, accountNames),
	}
	return report
}

func activeKeysToday(snaps []ledgerDaySnapshot, today string) int {
	for i := len(snaps) - 1; i >= 0; i-- {
		if snaps[i].Day != today {
			continue
		}
		n := 0
		for k, a := range snaps[i].ByKey {
			if a.Requests > 0 && k != "" {
				n++
			}
		}
		if a := snaps[i].ByKey[""]; a != nil && a.Requests > 0 {
			n++
		}
		return n
	}
	return 0
}

func topModelName(byModel map[string]*ledgerAgg) string {
	best, score := "", -1.0
	for k, a := range byModel {
		s := float64(a.Requests + a.In + a.Out)
		if s > score {
			best, score = k, s
		}
	}
	return best
}

// aggCost 返回该聚合的估算费用（元）；没有任何已计价请求时返回 nil，
// 界面显示「—」而不是 0，避免误以为不花钱。
// aggUnpriced 只统计「确实产生了 token 但没算钱」的请求；失败/无 token 的请求
// 不算未计价，否则界面会把所有报错都算成「未收录价目」。
func aggUnpriced(a *ledgerAgg) int64 {
	if a == nil {
		return 0
	}
	return a.Unpriced
}

func aggCost(a *ledgerAgg) any {
	if a == nil || a.CostN <= 0 {
		return nil
	}
	return round4(a.CostYuan)
}

func aggCacheHit(a *ledgerAgg) any {
	if a == nil || a.CacheKnown == 0 || a.In <= 0 {
		return nil
	}
	return round4(float64(a.CacheRead) / float64(a.In))
}

func aggSuccess(a *ledgerAgg) float64 {
	if a == nil || a.Requests <= 0 {
		return 0
	}
	v := float64(a.Requests-a.Failures) * 100 / float64(a.Requests)
	return math.Round(v*10) / 10
}

func aggAvgLatency(a *ledgerAgg) int64 {
	if a == nil || a.LatencyN <= 0 {
		return 0
	}
	return a.LatencyMS / a.LatencyN
}

func aggThroughput(a *ledgerAgg) any {
	if a == nil || a.LatencyMS <= 0 || a.Out <= 0 {
		return nil
	}
	return round4(float64(a.Out) / (float64(a.LatencyMS) / 1000))
}

func usageDimensionRows(m map[string]*ledgerAgg, name func(string) string, withThroughput bool) []map[string]any {
	rows := make([]map[string]any, 0, len(m))
	for k, a := range m {
		if a.Requests == 0 {
			continue
		}
		row := map[string]any{
			"name":              name(k),
			"requests":          a.Requests,
			"prompt_tokens":     a.In,
			"completion_tokens": a.Out,
			"tokens":            a.In + a.Out,
			"credit":            round4(a.Credit),
			"failed":            a.Failures,
			"success_rate":      aggSuccess(a),
			"avg_latency_ms":    aggAvgLatency(a),
			"cache_read":        a.CacheRead,
			"cache_write":       a.CacheWrite,
			"cache_hit_rate":    aggCacheHit(a),
			"cost":              aggCost(a),
			"unpriced_requests": aggUnpriced(a),
		}
		if withThroughput {
			row["tokens_per_sec"] = aggThroughput(a)
			row["throughput_samples"] = a.LatencyN
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		ti := rows[i]["tokens"].(int64)
		tj := rows[j]["tokens"].(int64)
		return ti > tj
	})
	return rows
}

func usageAccountRows(m map[string]*ledgerAgg, names map[string]string) []map[string]any {
	rows := make([]map[string]any, 0, len(m))
	for k, a := range m {
		if a.Requests == 0 {
			continue
		}
		provider, account := splitAccountKey(k)
		label := names[k]
		if label == "" {
			label = account
			if label == "" {
				label = "默认账号"
			}
		}
		rows = append(rows, map[string]any{
			"provider":          provider,
			"account":           label,
			"account_id":        account,
			"requests":          a.Requests,
			"tokens":            a.In + a.Out,
			"prompt_tokens":     a.In,
			"completion_tokens": a.Out,
			"credit":            round4(a.Credit),
			"failed":            a.Failures,
			"success_rate":      aggSuccess(a),
			"avg_latency_ms":    aggAvgLatency(a),
			"cost":              aggCost(a),
			"unpriced_requests": aggUnpriced(a),
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		return rows[i]["tokens"].(int64) > rows[j]["tokens"].(int64)
	})
	return rows
}

func usageAccountModelRows(m map[string]*ledgerAgg, names map[string]string) []map[string]any {
	rows := make([]map[string]any, 0, len(m))
	for k, a := range m {
		if a.Requests == 0 {
			continue
		}
		parts := strings.Split(k, "\x00")
		if len(parts) != 3 {
			continue
		}
		provider, account, model := parts[0], parts[1], parts[2]
		label := names[provider+"\x00"+account]
		if label == "" {
			label = account
			if label == "" {
				label = "默认账号"
			}
		}
		rows = append(rows, map[string]any{
			"provider":          provider,
			"account":           label,
			"account_id":        account,
			"model":             model,
			"requests":          a.Requests,
			"tokens":            a.In + a.Out,
			"prompt_tokens":     a.In,
			"completion_tokens": a.Out,
			"credit":            round4(a.Credit),
			"failed":            a.Failures,
			"success_rate":      aggSuccess(a),
			"cost":              aggCost(a),
			"unpriced_requests": aggUnpriced(a),
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		return rows[i]["tokens"].(int64) > rows[j]["tokens"].(int64)
	})
	return rows
}

func splitAccountKey(k string) (string, string) {
	parts := strings.SplitN(k, "\x00", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return k, ""
}

func usageDailyRows(snaps []ledgerDaySnapshot) []map[string]any {
	rows := make([]map[string]any, 0, len(snaps))
	for _, d := range snaps {
		if d.Total.Requests == 0 && d.Total.Failures == 0 {
			continue
		}
		rows = append(rows, map[string]any{
			"day":               d.Day,
			"requests":          d.Total.Requests,
			"prompt_tokens":     d.Total.In,
			"completion_tokens": d.Total.Out,
			"tokens":            d.Total.In + d.Total.Out,
			"credit":            round4(d.Total.Credit),
			"failed":            d.Total.Failures,
			"success":           d.Total.Requests - d.Total.Failures,
			"cache_read":        d.Total.CacheRead,
			"cache_hit_rate":    aggCacheHit(&d.Total),
			"tokens_per_sec":    aggThroughput(&d.Total),
			"cost":              aggCost(&d.Total),
			"unpriced_requests": aggUnpriced(&d.Total),
		})
	}
	return rows
}

func usageHourlyRows(snaps []ledgerDaySnapshot) []map[string]any {
	var hours [24]ledgerAgg
	for _, d := range snaps {
		for i := 0; i < 24; i++ {
			hours[i].merge(&d.Hourly[i])
		}
	}
	out := make([]map[string]any, 0, 24)
	for i := 0; i < 24; i++ {
		out = append(out, map[string]any{
			"hour":     i,
			"requests": hours[i].Requests,
			"tokens":   hours[i].In + hours[i].Out,
			"credit":   round4(hours[i].Credit),
			"cost":     aggCost(&hours[i]),
			"failed":   hours[i].Failures,
		})
	}
	return out
}

func usageCreditRows(snaps []ledgerDaySnapshot) []map[string]any {
	out := make([]map[string]any, 0, len(snaps))
	for _, d := range snaps {
		if d.Total.Requests == 0 {
			continue
		}
		out = append(out, map[string]any{
			"day": d.Day, "requests": d.Total.Requests, "credit": round4(d.Total.Credit),
			"cost": aggCost(&d.Total),
		})
	}
	return out
}

func (s *Server) usageRealtime(snaps []ledgerDaySnapshot) map[string]any {
	now := time.Now()
	nowMs := now.UnixMilli()
	recent := usageRecentSnapshot(nowMs - 5*60*1000)
	rpm60, rpm180, rpm300 := 0, 0, 0
	for _, e := range recent {
		age := nowMs - e.At
		if age <= 60*1000 {
			rpm60++
		}
		if age <= 180*1000 {
			rpm180++
		}
		if age <= 300*1000 {
			rpm300++
		}
	}
	peakRPM, peakConc := 0, 0
	for _, d := range snaps {
		if d.PeakRPM > peakRPM {
			peakRPM = d.PeakRPM
		}
		if d.PeakConcurrency > peakConc {
			peakConc = d.PeakConcurrency
		}
	}

	const step = 15 * 1000
	end := (nowMs/step + 1) * step
	start := end - 12*step
	rpm := make([]int, 12)
	conc := make([]int, 12)
	for _, e := range recent {
		if e.At >= start && e.At < end {
			idx := int((e.At - start) / step)
			if idx >= 0 && idx < 12 {
				rpm[idx]++
			}
		}
	}
	// 每个桶用事件跨度算最大重叠（只取最近 5 分钟内完成的事件）。
	for i := 0; i < 12; i++ {
		b0, b1 := start+int64(i)*step, start+int64(i+1)*step
		var spans []usageSpan
		for _, e := range recent {
			if e.At <= b0 || e.Start >= b1 {
				continue
			}
			s0, s1 := e.Start, e.At
			if s0 < b0 {
				s0 = b0
			}
			if s1 > b1 {
				s1 = b1
			}
			if s1 > s0 {
				spans = append(spans, usageSpan{start: s0, end: s1})
			}
		}
		conc[i] = maxSpanOverlap(spans)
	}

	accounts := 0
	if cfg := s.store.Snapshot(); cfg != nil {
		for _, p := range cfg.Providers {
			if p == nil {
				continue
			}
			for _, a := range p.Accounts {
				if a != nil && a.IsEnabled() && a.Key() != "" {
					accounts++
				}
			}
		}
	}
	return map[string]any{
		"available":          true,
		"updated_at":         now.Unix(),
		"client_inflight":    usageInflight.Load(),
		"inflight":           usageInflight.Load(),
		"capacity":           nil,
		"capacity_unlimited": true,
		"per_account_limit":  0,
		"accounts_total":     accounts,
		"busy_accounts":      distinctRecentAccounts(recent, nowMs-60*1000),
		"rpm_60":             rpm60,
		"rpm_3m":             round4(float64(rpm180) / 3),
		"rpm_5m":             round4(float64(rpm300) / 5),
		"peaks":              map[string]any{"rpm": peakRPM, "concurrency": peakConc},
		"series": map[string]any{
			"window": 180, "step": 15, "start": start / 1000, "end": end / 1000,
			"rpm": rpm, "concurrency": conc,
		},
	}
}

func distinctRecentAccounts(events []usageEvent, since int64) int {
	seen := map[string]bool{}
	for _, e := range events {
		if e.At >= since && e.Account != "" {
			seen[e.Provider+"\x00"+e.Account] = true
		}
	}
	return len(seen)
}

func usageUpstreamRows(poolRows []map[string]any, providerNames, accountNames map[string]string) []map[string]any {
	out := make([]map[string]any, 0, len(poolRows))
	for _, r := range poolRows {
		key, _ := r["key"].(string)
		pid, aid := "", ""
		if i := strings.IndexByte(key, '/'); i >= 0 {
			pid, aid = key[:i], key[i+1:]
		}
		name := accountNames[pid+"\x00"+aid]
		if name == "" {
			name = aid
		}
		pname := providerNames[pid]
		if pname == "" {
			pname = pid
		}
		row := map[string]any{
			"provider": pname, "account": name, "account_id": aid,
			"credits_remaining": r["creditsRemaining"],
			"credits_ready":     r["creditsReady"],
			"cooling":           r["cooling"] == true,
			"cool_remain_sec":   r["coolRemainSec"],
			"need_relogin":      r["needRelogin"] == true,
			"speed_tps":         r["speedTps"],
			"risk_paused":       r["riskPaused"] == true,
			"risk_reason":       r["riskReason"],
			"successes":         r["successes"],
			"failures":          r["failures"],
			"last_failure":      r["lastFailure"],
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		return toInt64(out[i]["successes"]) > toInt64(out[j]["successes"])
	})
	return out
}

func toInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case int32:
		return int64(x)
	}
	return 0
}
