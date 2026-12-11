package gateway

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 用量统计的按供应商 / 按小时 / 最近请求视图。
//
// 移植自上游 UsageLedger.providerStats / hourlyStats / recentRequests。
//
// Go 版原有的 usageTable 是按「供应商/模型」累计的，
// 这里在它上面再聚合出两个维度：
//
//	providerStats  按供应商汇总（请求数、token、成功率、平均延迟）
//	hourlyStats    按小时（0-23）分布，供热力图用
//	recentRequests 最近 N 条请求明细
//
// 口径照抄上游：
//   - 成功率 = (请求 - 失败) / 请求，四舍五入到 0.1%
//   - 平均延迟只算成功的请求（失败请求的耗时没有参考意义）
//   - 按小时的统计用请求发生的本地小时

// ProviderStat 是按供应商的汇总。
type ProviderStat struct {
	ProviderID   string  `json:"providerId"`
	Requests     int64   `json:"requests"`
	Tokens       int64   `json:"tokens"`
	Failures     int64   `json:"failures"`
	SuccessRate  float64 `json:"successRate"`
	AvgLatencyMS int64   `json:"avgLatencyMs"`
	// LatencyKnown=false 表示没有采样，面板应显示「—」而不是 0ms。
	LatencyKnown bool `json:"latencyKnown"`
}

// HourlyStat 是某个小时的用量。
type HourlyStat struct {
	Hour     int   `json:"hour"`
	Tokens   int64 `json:"tokens"`
	Requests int64 `json:"requests"`
}

// RecentRequest 是一条请求明细。
type RecentRequest struct {
	Key       string `json:"key"`
	Day       string `json:"day"`
	Requests  int64  `json:"requests"`
	Errors    int64  `json:"errors"`
	InTokens  int64  `json:"inTokens"`
	OutTokens int64  `json:"outTokens"`
	LastAt    int64  `json:"lastAt"`
}

// providerOf 从「供应商/模型」键里取供应商。
func providerOf(key string) string {
	if key == "" {
		return "未知"
	}
	if i := strings.IndexByte(key, '/'); i >= 0 {
		// 斜杠在最前面说明供应商名为空
		if i == 0 {
			return "未知"
		}
		return key[:i]
	}
	return key
}

// providerStatsLocked 按供应商汇总。调用方必须持 usageMu。
func (s *Server) providerStatsLocked(days int) []ProviderStat {
	from := time.Now().AddDate(0, 0, -days).Format("2006-01-02")

	type agg struct {
		requests int64
		tokens   int64
		failures int64
		// 只累加成功请求的耗时（失败请求耗时没有参考意义）
		msSum  int64
		okReqs int64
	}
	buckets := map[string]*agg{}

	for day, table := range usageDaily {
		if day < from {
			continue
		}
		for key, st := range table {
			pid := providerOf(key)
			a := buckets[pid]
			if a == nil {
				a = &agg{}
				buckets[pid] = a
			}
			req := st.Requests.Load()
			errs := st.Errors.Load()
			a.requests += req
			a.failures += errs
			a.tokens += st.InTokens.Load() + st.OutTokens.Load()
			// 成功率与平均延迟的口径：失败数不能超过请求数
			okReqs := req - errs
			if okReqs < 0 {
				okReqs = 0
			}
			a.okReqs += okReqs
		}
	}

	// 延迟从用量账本取：旧 usageStat 没有耗时字段，
	// 原来的 msSum 从未累加，面板永远显示 0ms。
	latMS := map[string]int64{}
	latN := map[string]int64{}
	for _, d := range usageDaySnapshots(days) {
		for pid, agg := range d.ByProvider {
			if agg == nil {
				continue
			}
			latMS[pid] += agg.LatencyMS
			latN[pid] += agg.LatencyN
		}
	}

	out := make([]ProviderStat, 0, len(buckets))
	for pid, a := range buckets {
		ps := ProviderStat{
			ProviderID: pid,
			Requests:   a.requests,
			Tokens:     a.tokens,
			Failures:   a.failures,
		}
		if a.requests > 0 {
			// 四舍五入到 0.1%
			ps.SuccessRate = float64(int64(float64(a.okReqs)*1000/float64(a.requests)+0.5)) / 10
			if latN[pid] > 0 {
				ps.AvgLatencyMS = latMS[pid] / latN[pid]
				ps.LatencyKnown = true
			}
		} else {
			// 没有请求时成功率按 100%（上游同口径）
			ps.SuccessRate = 100
		}
		out = append(out, ps)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].ProviderID < out[j].ProviderID
	})
	return out
}

// hourlyStatsLocked 按小时汇总。
//
// 数据来自用量账本（按天聚合里带 Hourly 桶）；旧实现恒返回 24 个 0，
// 面板看起来像「这些小时没有请求」，实际只是没采样。
func (s *Server) hourlyStatsLocked(days int) []HourlyStat {
	out := make([]HourlyStat, 24)
	for i := range out {
		out[i] = HourlyStat{Hour: i}
	}
	for _, d := range usageDaySnapshots(days) {
		for h := 0; h < 24; h++ {
			out[h].Requests += d.Hourly[h].Requests
			out[h].Tokens += d.Hourly[h].In + d.Hourly[h].Out
		}
	}
	return out
}

// recentRequestsLocked 返回最近 N 条请求明细。
func (s *Server) recentRequestsLocked(limit int, failedOnly bool) []RecentRequest {
	if limit <= 0 {
		limit = 50
	}
	if limit > 1000 {
		limit = 1000
	}

	type row struct {
		day string
		key string
		st  *usageStat
	}
	var rows []row
	for day, table := range usageDaily {
		for key, st := range table {
			if failedOnly && st.Errors.Load() == 0 {
				continue
			}
			rows = append(rows, row{day: day, key: key, st: st})
		}
	}
	// 按最后请求时间倒序
	sort.Slice(rows, func(i, j int) bool {
		li := rows[i].st.LastAt.Load()
		lj := rows[j].st.LastAt.Load()
		if li != lj {
			return li > lj
		}
		if rows[i].day != rows[j].day {
			return rows[i].day > rows[j].day
		}
		return rows[i].key < rows[j].key
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}

	out := make([]RecentRequest, 0, len(rows))
	for _, r := range rows {
		out = append(out, RecentRequest{
			Key:       r.key,
			Day:       r.day,
			Requests:  r.st.Requests.Load(),
			Errors:    r.st.Errors.Load(),
			InTokens:  r.st.InTokens.Load(),
			OutTokens: r.st.OutTokens.Load(),
			LastAt:    r.st.LastAt.Load(),
		})
	}
	return out
}

// handleUsageProviderStats 返回按供应商的用量统计。
//
//	GET /api/usage/providers?days=7
func (s *Server) handleUsageProviderStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	days := parseDaysParam(r, usageKeepDays)

	usageMu.RLock()
	stats := s.providerStatsLocked(days)
	usageMu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"days":      days,
		"providers": stats,
	})
}

// handleUsageHourly 返回按小时的用量分布。
//
//	GET /api/usage/hourly?days=7
func (s *Server) handleUsageHourly(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	days := parseDaysParam(r, usageKeepDays)

	usageMu.RLock()
	stats := s.hourlyStatsLocked(days)
	usageMu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"days":  days,
		"hours": stats,
		"note":  "按小时统计来自用量账本；账本不可用或刚清零时可能为空",
	})
}

// handleUsageRecent 返回最近的请求明细。
//
//	GET /api/usage/recent?limit=50&failed=1
func (s *Server) handleUsageRecent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	limit := 50
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	failedOnly := r.URL.Query().Get("failed") == "1" ||
		strings.EqualFold(r.URL.Query().Get("failed"), "true")

	usageMu.RLock()
	rows := s.recentRequestsLocked(limit, failedOnly)
	usageMu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"limit":  limit,
		"failed": failedOnly,
		"count":  len(rows),
		"recent": rows,
	})
}

// parseDaysParam 解析 days 查询参数。
func parseDaysParam(r *http.Request, def int) int {
	v := strings.TrimSpace(r.URL.Query().Get("days"))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 || n > def {
		return def
	}
	return n
}

// UsageTotals 是一次窗口聚合的总量。
type UsageTotals struct {
	Requests int64 `json:"requests"`
	Tokens   int64 `json:"tokens"`
	Failures int64 `json:"failures"`
}

// totalsSinceLocked 聚合某个时间点之后的总量。调用方必须持 usageMu。
func (s *Server) totalsSinceLocked(days int) UsageTotals {
	var out UsageTotals
	var from string
	if days > 0 {
		from = time.Now().AddDate(0, 0, -days).Format("2006-01-02")
	}
	for day, table := range usageDaily {
		if from != "" && day < from {
			continue
		}
		for _, st := range table {
			out.Requests += st.Requests.Load()
			out.Failures += st.Errors.Load()
			out.Tokens += st.InTokens.Load() + st.OutTokens.Load()
		}
	}
	return out
}

// AllTimeTotals 返回全部历史的总量。
func (s *Server) AllTimeTotals() UsageTotals {
	usageMu.RLock()
	defer usageMu.RUnlock()
	return s.totalsSinceLocked(0)
}

// WindowTotals 返回最近 days 天的总量。
//
// 口径（照抄上游）：[请求数, token, 失败数]。
// 注意这是**进程内计数器**，网关重启会归零。
func (s *Server) WindowTotals(days int) UsageTotals {
	if days <= 0 {
		days = 1
	}
	usageMu.RLock()
	defer usageMu.RUnlock()
	return s.totalsSinceLocked(days)
}
