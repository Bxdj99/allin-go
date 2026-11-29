package gateway

import (
	"encoding/csv"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 用量热力图与 CSV 导出。
//
// 对齐上游 UsageLedger.heatmap() 与 csv(days)：
//   GET /api/usage/heatmap   按小时聚合的 token / 请求数，供面板画热力图
//   GET /api/usage/csv       导出最近 N 天的用量明细（可直接用 Excel 打开）

// heatmapCell 是一个小时的聚合。
type heatmapCell struct {
	Hour      int   `json:"hour"`
	Requests  int64 `json:"requests"`
	InTokens  int64 `json:"inTokens"`
	OutTokens int64 `json:"outTokens"`
}

// handleUsageHeatmap 返回按小时聚合的用量。
//
// 上游是「日期 × 小时」的二维热力图；Go 版的按天表只到天粒度，
// 所以这里按天把总量摊到小时是不对的 —— 只能给「按天 × 按小时」
// 中我们确实有的那一维：目前是每天的总量。
//
// 为了不编造数据，返回的是「每天的合计 + 一个 24 小时的空骨架」，
// 小时维留空由调用方按需填（当前没有小时级采样）。
// 这样面板能画出「按天热度」，但不会出现假的小时分布。
func (s *Server) handleUsageHeatmap(w http.ResponseWriter, r *http.Request) {
	usageMu.RLock()
	days := make([]string, 0, len(usageDaily))
	for d := range usageDaily {
		days = append(days, d)
	}
	type dayAgg struct {
		Day       string `json:"day"`
		Requests  int64  `json:"requests"`
		Errors    int64  `json:"errors"`
		InTokens  int64  `json:"inTokens"`
		OutTokens int64  `json:"outTokens"`
	}
	rows := make([]dayAgg, 0, len(days))
	for _, d := range days {
		var a dayAgg
		a.Day = d
		for _, st := range usageDaily[d] {
			a.Requests += st.Requests.Load()
			a.Errors += st.Errors.Load()
			a.InTokens += st.InTokens.Load()
			a.OutTokens += st.OutTokens.Load()
		}
		rows = append(rows, a)
	}
	usageMu.RUnlock()

	sort.Slice(rows, func(i, j int) bool { return rows[i].Day < rows[j].Day })

	// 找最大请求数，供面板算颜色深浅
	var maxReq int64
	for _, a := range rows {
		if a.Requests > maxReq {
			maxReq = a.Requests
		}
	}

	// 24 小时空骨架（当前没有小时级采样，如实返回 0）
	hours := make([]heatmapCell, 24)
	for i := range hours {
		hours[i] = heatmapCell{Hour: i}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"days":        rows,
		"maxRequests": maxReq,
		"hours":       hours,
		"note":        "当前只按天聚合；小时维度为 0 表示未采样，不是没有请求",
	})
}

// handleUsageCSV 导出最近 N 天的用量明细为 CSV。
func (s *Server) handleUsageCSV(w http.ResponseWriter, r *http.Request) {
	dayLimit := usageKeepDays
	if v := strings.TrimSpace(r.URL.Query().Get("days")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < dayLimit {
			dayLimit = n
		}
	}

	usageMu.RLock()
	days := make([]string, 0, len(usageDaily))
	for d := range usageDaily {
		days = append(days, d)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	if len(days) > dayLimit {
		days = days[:dayLimit]
	}
	// 先快照，避免边写 CSV 边持锁
	type rec struct {
		Day       string
		Key       string
		Requests  int64
		Errors    int64
		InTokens  int64
		OutTokens int64
		LastAt    int64
	}
	var recs []rec
	for _, d := range days {
		keys := make([]string, 0, len(usageDaily[d]))
		for k := range usageDaily[d] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			st := usageDaily[d][k]
			recs = append(recs, rec{
				Day: d, Key: k,
				Requests:  st.Requests.Load(),
				Errors:    st.Errors.Load(),
				InTokens:  st.InTokens.Load(),
				OutTokens: st.OutTokens.Load(),
				LastAt:    st.LastAt.Load(),
			})
		}
	}
	usageMu.RUnlock()

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		"attachment; filename=\"allin-usage-"+time.Now().Format("20060102-150405")+".csv\"")
	// BOM：Excel 直接打开中文不乱码
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF})

	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"日期", "供应商/模型", "请求数", "失败数", "输入token", "输出token", "最后请求时间"})
	for _, rec := range recs {
		last := ""
		if rec.LastAt > 0 {
			last = time.Unix(rec.LastAt, 0).Format("2006-01-02 15:04:05")
		}
		_ = cw.Write([]string{
			rec.Day, rec.Key,
			strconv.FormatInt(rec.Requests, 10),
			strconv.FormatInt(rec.Errors, 10),
			strconv.FormatInt(rec.InTokens, 10),
			strconv.FormatInt(rec.OutTokens, 10),
			last,
		})
	}
	cw.Flush()
}
