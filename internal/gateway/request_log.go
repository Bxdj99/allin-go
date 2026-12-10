package gateway

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 逐请求明细（每次请求一行）。
//
// 为什么单独做一份：原有的 /api/usage/recent 是按「天 + 模型」聚合的，
// 只能看出「这个模型今天花了多少」，看不出「刚才那一次花了多少」。
// 用户要的正是后者 —— 积分为什么掉得快，得能一条条对账。
//
// 设计取舍：
//   - 环形缓冲，固定容量，内存占用恒定，不需要落盘
//   - 只存最近 N 条（默认 200），够核对最近一段即可
//   - 估算消耗与真实 credit 分开存：上游不返回 credit（实测确认），
//     所以 credit 基本恒为 0，真正有意义的是 estCredit

// requestLogCap 是环形缓冲容量。200 条足够核对「刚才那一波」。
const requestLogCap = 200

// RequestLogRow 是一次请求的明细。
type RequestLogRow struct {
	// Seq 是自增序号，方便前端判断「有没有新的」。
	Seq int64 `json:"seq"`
	// At 是请求完成的 unix 秒。
	At int64 `json:"at"`
	// Provider / Account / Model 是这次实际用的服务方与账号。
	Provider string `json:"provider"`
	Account  string `json:"account"`
	Model    string `json:"model"`
	// OK 表示上游是否成功（状态码 2xx）。
	OK bool `json:"ok"`
	// ClientGone 表示这次请求因客户端主动断开而结束（不是上游失败）。
	ClientGone bool `json:"clientGone,omitempty"`

	// 真实 token 用量。
	In  int `json:"in"`
	Out int `json:"out"`
	// CacheRead 是命中的缓存 token；CacheKnown=false 表示上游没报，显示「—」。
	CacheRead  int64 `json:"cacheRead"`
	CacheKnown bool  `json:"cacheKnown"`
	// HitRate 是本次命中率（0~1），CacheKnown=false 时无意义。
	HitRate float64 `json:"hitRate"`

	// Credit 是上游直接返回的本次消耗积分（实测多数供应商不给，恒为 0）。
	Credit float64 `json:"credit"`
	// EstCredit 是按 token 估算的本次消耗积分 —— 这才是能用于对账的数。
	EstCredit float64 `json:"estCredit"`

	// LatencyMS 是上游耗时（毫秒），0 表示没测到。
	LatencyMS int64 `json:"latencyMs"`
}

var (
	requestLogMu   sync.RWMutex
	requestLogRing = make([]RequestLogRow, requestLogCap)
	// requestLogNext 指向下一个要写入的位置（环形）。
	requestLogNext int
	// requestLogCount 是已写入条数（封顶 requestLogCap）。
	requestLogCount int
	// requestLogSeq 是自增序号。
	requestLogSeq int64
)

// recordRequestLog 写一条逐请求明细。满了就覆盖最旧的。
func recordRequestLog(row RequestLogRow) {
	requestLogMu.Lock()
	defer requestLogMu.Unlock()

	requestLogSeq++
	row.Seq = requestLogSeq
	if row.At == 0 {
		row.At = time.Now().Unix()
	}

	requestLogRing[requestLogNext] = row
	requestLogNext = (requestLogNext + 1) % requestLogCap
	if requestLogCount < requestLogCap {
		requestLogCount++
	}
}

// snapshotRequestLog 按时间倒序返回最近 n 条。
func snapshotRequestLog(n int) []RequestLogRow {
	requestLogMu.RLock()
	defer requestLogMu.RUnlock()

	if n <= 0 || n > requestLogCount {
		n = requestLogCount
	}
	out := make([]RequestLogRow, 0, n)
	// 从最新一条往回取
	idx := requestLogNext - 1
	if idx < 0 {
		idx = requestLogCap - 1
	}
	for i := 0; i < n; i++ {
		out = append(out, requestLogRing[idx])
		idx--
		if idx < 0 {
			idx = requestLogCap - 1
		}
	}
	return out
}

// resetRequestLog 清空（供「清零统计」用）。
func resetRequestLog() {
	requestLogMu.Lock()
	defer requestLogMu.Unlock()
	requestLogRing = make([]RequestLogRow, requestLogCap)
	requestLogNext = 0
	requestLogCount = 0
}

// handleRequestLog 返回逐请求明细。
//
//	GET /api/usage/requests?limit=100
func (s *Server) handleRequestLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	limit := 100
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	rows := snapshotRequestLog(limit)

	// 顺带给出这段窗口内的估算总消耗，方便和面板余额下降量对账。
	var sumEst float64
	var sumIn, sumOut int
	for _, row := range rows {
		sumEst += row.EstCredit
		sumIn += row.In
		sumOut += row.Out
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"limit":    limit,
		"count":    len(rows),
		"rows":     rows,
		"sumEst":   round4(sumEst),
		"sumIn":    sumIn,
		"sumOut":   sumOut,
		"capacity": requestLogCap,
		"hint":     "estCredit 是按 token 估算的积分消耗（上游不返回 credit 字段）；余额变化以积分快照为准",
	})
}

// round4 保留 4 位小数，避免 JSON 里出现 0.028599999999。
func round4(v float64) float64 {
	return float64(int64(v*10000+0.5)) / 10000
}
