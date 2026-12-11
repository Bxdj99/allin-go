package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"allin/internal/config"
)

// 客户端 API Key 的用量与限额（移植自 38 服务器 keysvc）。
//
// 用量单独落盘而不是写回 config：每次请求都重写整份配置既慢，又会和面板
// 编辑互相覆盖。这里只存每把 key 的累计/当日 token 数，文件很小。
const keyUsageFileName = "key-usage.json"

type keyUsageRow struct {
	ID         string `json:"id"`
	UsedTokens int64  `json:"usedTokens"`
	UsedDaily  int64  `json:"usedDaily"`
	DailyDate  string `json:"dailyDate"`
	Requests   int64  `json:"requests"`
	LastAt     int64  `json:"lastAt"`
}

// keyUsageSnapshot 是落盘格式。2026-12-10 修：保存端一直写这个对象，
// 读取端却按 []keyUsageRow 解码，失败后静默返回——每次重启都把 Key 用量归零。
type keyUsageSnapshot struct {
	SavedAt int64         `json:"savedAt"`
	Rows    []keyUsageRow `json:"rows"`
}

// parseKeyUsageSnapshot 兼容对象格式与早期数组格式。
func parseKeyUsageSnapshot(raw []byte) []keyUsageRow {
	var snap keyUsageSnapshot
	if json.Unmarshal(raw, &snap) == nil && snap.Rows != nil {
		return snap.Rows
	}
	// 早期版本可能直接写过数组；对象解析失败时再试一次。
	var rows []keyUsageRow
	if json.Unmarshal(raw, &rows) == nil {
		return rows
	}
	return nil
}

type keyUsageState struct {
	mu         sync.Mutex
	usedTokens int64
	usedDaily  int64
	// reserved* 是「已准入、尚未结算」的预估用量。
	// 没有它时，并发请求都在结算前读到同一个已用量，
	// 累计/每日上限会被正常并发突破。
	reservedTokens int64
	reservedDaily  int64
	dailyDate      string
	requests       int64
	lastAt         int64
}

var (
	keyUsageTableMu  sync.Mutex
	keyUsageTable    = map[string]*keyUsageState{}
	keyUsageDirtyGen uint64
)

func keyUsageGet(id string) *keyUsageState {
	keyUsageTableMu.Lock()
	defer keyUsageTableMu.Unlock()
	st := keyUsageTable[id]
	if st == nil {
		st = &keyUsageState{}
		keyUsageTable[id] = st
	}
	return st
}

func todayKey() string { return time.Now().Format("2006-01-02") }

// keyUsageTotals 返回已结算的累计用量与当日用量；跨天时把当日计数清零。
func keyUsageTotals(id string) (used, daily int64) {
	if id == "" {
		return 0, 0
	}
	st := keyUsageGet(id)
	st.mu.Lock()
	defer st.mu.Unlock()
	rolloverKeyUsageLocked(st)
	return st.usedTokens, st.usedDaily
}

// keyUsageAdmission 返回准入判断用的用量：已结算 + 已预留。
func keyUsageAdmission(id string) (used, daily int64) {
	if id == "" {
		return 0, 0
	}
	st := keyUsageGet(id)
	st.mu.Lock()
	defer st.mu.Unlock()
	rolloverKeyUsageLocked(st)
	return st.usedTokens + st.reservedTokens, st.usedDaily + st.reservedDaily
}

// rolloverKeyUsageLocked 跨天时清零当日计数（调用方已持有 st.mu）。
func rolloverKeyUsageLocked(st *keyUsageState) {
	today := todayKey()
	if st.dailyDate != today {
		st.dailyDate = today
		st.usedDaily = 0
		st.reservedDaily = 0
	}
}

// markKeyUsageDirtyLocked 标记有变更待落盘（调用方已持有 keyUsageTableMu）。
func markKeyUsageDirtyLocked() { keyUsageDirtyGen++ }

// keyUsageReservation 是一次请求的配额预留。
//
// settle 把预估预留换成真实用量（原子），cancel 只释放预留。
// 两者都只会生效一次；即使调用方在 defer 里再 cancel 也不会重复扣减。
type keyUsageReservation struct {
	id   string
	est  int64
	once sync.Once
}

// reserveKeyUsage 在准入时原子预留一份预估用量。
//
// 预留是「硬上限」的主要防线：并发请求各自先占住预估额度，
// 结算时多退少补。上游实际用量超过预估时仍可能小幅超出上限，
// 所以这是软硬结合的限额，不是绝对精确的硬闸。
func reserveKeyUsage(k *config.APIKey, est int64) (*keyUsageReservation, error) {
	if k == nil || k.ID == "" {
		return nil, nil
	}
	if est <= 0 {
		est = 1
	}
	st := keyUsageGet(k.ID)
	st.mu.Lock()
	defer st.mu.Unlock()
	rolloverKeyUsageLocked(st)
	if k.QuotaTokens > 0 && st.usedTokens+st.reservedTokens+est > k.QuotaTokens {
		return nil, &keyAccessError{http.StatusTooManyRequests,
			"该密钥的 token 配额不足（已用 " + formatInt64(st.usedTokens+st.reservedTokens) +
				" / " + formatInt64(k.QuotaTokens) + "，本次需要预留 " + formatInt64(est) + "）"}
	}
	if k.DailyQuota > 0 && st.usedDaily+st.reservedDaily+est > k.DailyQuota {
		return nil, &keyAccessError{http.StatusTooManyRequests,
			"该密钥今日 token 配额不足（今日 " + formatInt64(st.usedDaily+st.reservedDaily) +
				" / " + formatInt64(k.DailyQuota) + "，本次需要预留 " + formatInt64(est) + "）"}
	}
	st.reservedTokens += est
	st.reservedDaily += est
	return &keyUsageReservation{id: k.ID, est: est}, nil
}

// settle 把预留换成实际用量。actual <= 0 时按预估用量计（未知用量不当作免费）。
func (r *keyUsageReservation) settle(actual int64) {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if actual <= 0 {
			actual = r.est
		}
		st := keyUsageGet(r.id)
		st.mu.Lock()
		rolloverKeyUsageLocked(st)
		st.reservedTokens -= r.est
		st.reservedDaily -= r.est
		if st.reservedTokens < 0 {
			st.reservedTokens = 0
		}
		if st.reservedDaily < 0 {
			st.reservedDaily = 0
		}
		st.usedTokens += actual
		st.usedDaily += actual
		st.requests++
		st.lastAt = time.Now().Unix()
		st.mu.Unlock()

		keyUsageTableMu.Lock()
		markKeyUsageDirtyLocked()
		keyUsageTableMu.Unlock()
	})
}

// cancel 释放预留，不计用量（失败请求不扣额度）。
func (r *keyUsageReservation) cancel() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		st := keyUsageGet(r.id)
		st.mu.Lock()
		st.reservedTokens -= r.est
		st.reservedDaily -= r.est
		if st.reservedTokens < 0 {
			st.reservedTokens = 0
		}
		if st.reservedDaily < 0 {
			st.reservedDaily = 0
		}
		st.mu.Unlock()
	})
}

// recordKeyUsage 记一次成功请求的 token 消耗（输入 + 输出）。
//
// 没有预留的调用方（测试、非标准入口）仍可用它直接结算。
func recordKeyUsage(id string, tokens int64) {
	if id == "" || tokens <= 0 {
		return
	}
	st := keyUsageGet(id)
	st.mu.Lock()
	now := time.Now()
	if st.dailyDate != now.Format("2006-01-02") {
		st.dailyDate = now.Format("2006-01-02")
		st.usedDaily = 0
		st.reservedDaily = 0
	}
	st.usedTokens += tokens
	st.usedDaily += tokens
	st.requests++
	st.lastAt = now.Unix()
	st.mu.Unlock()

	keyUsageTableMu.Lock()
	markKeyUsageDirtyLocked()
	keyUsageTableMu.Unlock()
}

// removeKeyUsage 删除一把已删除 Key 的用量行。
//
// 不删的话，同 ID 的新 Key（或恢复的配置）会继承旧累计，配额直接少一截。
func (s *Server) removeKeyUsage(id string) {
	if id == "" {
		return
	}
	keyUsageTableMu.Lock()
	delete(keyUsageTable, id)
	keyUsageDirtyGen++
	keyUsageTableMu.Unlock()
	s.saveKeyUsage()
}

func (s *Server) keyUsagePath() string {
	dir := filepath.Dir(s.store.Path())
	if dir == "" || dir == "." {
		return keyUsageFileName
	}
	return filepath.Join(dir, keyUsageFileName)
}

func (s *Server) loadKeyUsage() {
	raw, err := os.ReadFile(s.keyUsagePath())
	if err != nil {
		return
	}
	rows := parseKeyUsageSnapshot(raw)
	for _, r := range rows {
		if r.ID == "" {
			continue
		}
		st := keyUsageGet(r.ID)
		st.mu.Lock()
		st.usedTokens = r.UsedTokens
		st.usedDaily = r.UsedDaily
		st.dailyDate = r.DailyDate
		st.requests = r.Requests
		st.lastAt = r.LastAt
		st.mu.Unlock()
	}
}

func (s *Server) saveKeyUsage() {
	keyUsageTableMu.Lock()
	gen := keyUsageDirtyGen
	if gen == 0 {
		keyUsageTableMu.Unlock()
		return
	}
	table := make([]*keyUsageState, 0, len(keyUsageTable))
	ids := make([]string, 0, len(keyUsageTable))
	for id, st := range keyUsageTable {
		ids = append(ids, id)
		table = append(table, st)
	}
	keyUsageTableMu.Unlock()

	rows := make([]keyUsageRow, 0, len(ids))
	for i, id := range ids {
		st := table[i]
		st.mu.Lock()
		rows = append(rows, keyUsageRow{
			ID: id, UsedTokens: st.usedTokens, UsedDaily: st.usedDaily,
			DailyDate: st.dailyDate, Requests: st.requests, LastAt: st.lastAt,
		})
		st.mu.Unlock()
	}
	buf, err := json.Marshal(keyUsageSnapshot{SavedAt: time.Now().Unix(), Rows: rows})
	if err != nil {
		return
	}
	path := s.keyUsagePath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		// 保留脏代次，下一轮重试；否则这次失败后没有新计量就永远不写了。
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		return
	}
	keyUsageTableMu.Lock()
	if keyUsageDirtyGen == gen {
		keyUsageDirtyGen = 0
	}
	keyUsageTableMu.Unlock()
}

func (s *Server) startKeyUsageSaver(ctx context.Context) {
	go func() {
		t := time.NewTicker(2 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				s.saveKeyUsage()
				return
			case <-t.C:
				s.saveKeyUsage()
			}
		}
	}()
}

// ---------- 密钥约束 ----------

type apiKeyCtxKey struct{}

func apiKeyFromContext(ctx context.Context) *config.APIKey {
	if ctx == nil {
		return nil
	}
	k, _ := ctx.Value(apiKeyCtxKey{}).(*config.APIKey)
	return k
}

func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return strings.Trim(r.RemoteAddr, "[]")
}

// keyAccessError 带 HTTP 状态码，方便调用方区分「无权限」与「配额用尽」。
type keyAccessError struct {
	Status int
	Msg    string
}

func (e *keyAccessError) Error() string { return e.Msg }

func keyErrStatus(err error) int {
	var ke *keyAccessError
	if errors.As(err, &ke) && ke.Status != 0 {
		return ke.Status
	}
	return http.StatusForbidden
}

// checkKeyStatus 检查与请求内容无关的约束：停用、到期、来源 IP。
func checkKeyStatus(k *config.APIKey, ip string) error {
	if k == nil {
		return nil
	}
	if !k.IsEnabled() {
		return &keyAccessError{http.StatusForbidden, "该密钥已停用"}
	}
	if k.ExpiresAt > 0 {
		exp := k.ExpiresAt
		if exp < 1e12 { // 兼容按秒填的值
			exp *= 1000
		}
		if time.Now().UnixMilli() > exp {
			return &keyAccessError{http.StatusForbidden, "该密钥已过期"}
		}
	}
	if len(k.IPAllowlist) > 0 && !ipAllowed(ip, k.IPAllowlist) {
		return &keyAccessError{http.StatusForbidden, "来源 IP 不在该密钥的白名单内"}
	}
	return nil
}

// checkKeyAccess 检查完整约束：状态 + 配额 + 模型白名单。
func checkKeyAccess(k *config.APIKey, ip, model string) error {
	if err := checkKeyStatus(k, ip); err != nil {
		return err
	}
	// 用「已结算 + 已预留」判断，避免并发请求都看到同一个旧用量。
	used, daily := keyUsageAdmission(k.ID)
	if k.QuotaTokens > 0 && used >= k.QuotaTokens {
		return &keyAccessError{http.StatusTooManyRequests,
			"该密钥的 token 配额已用尽（已用 " + formatInt64(used) + " / " + formatInt64(k.QuotaTokens) + "）"}
	}
	if k.DailyQuota > 0 && daily >= k.DailyQuota {
		return &keyAccessError{http.StatusTooManyRequests,
			"该密钥今日 token 配额已用尽（今日 " + formatInt64(daily) + " / " + formatInt64(k.DailyQuota) + "）"}
	}
	if model != "" && len(k.Models) > 0 && !modelAllowed(model, k.Models) {
		return &keyAccessError{http.StatusForbidden,
			"该密钥无权使用模型 " + model}
	}
	return nil
}

func ipAllowed(ip string, allow []string) bool {
	if ip == "" {
		return false
	}
	parsed := net.ParseIP(ip)
	for _, item := range allow {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if item == "*" {
			return true
		}
		if strings.Contains(item, "/") {
			_, cidr, err := net.ParseCIDR(item)
			if err == nil && parsed != nil && cidr.Contains(parsed) {
				return true
			}
			continue
		}
		if item == ip {
			return true
		}
		if p := net.ParseIP(item); p != nil && parsed != nil && p.Equal(parsed) {
			return true
		}
	}
	return false
}

func modelAllowed(model string, allow []string) bool {
	candidates := []string{model}
	if i := strings.LastIndex(model, "/"); i >= 0 && i+1 < len(model) {
		candidates = append(candidates, model[i+1:])
	}
	for _, item := range allow {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		for _, c := range candidates {
			if item == "*" || item == c {
				return true
			}
			if strings.HasSuffix(item, "*") && strings.HasPrefix(c, strings.TrimSuffix(item, "*")) {
				return true
			}
		}
	}
	return false
}

// cleanList 去掉空白项并 trim，避免面板传空行导致规则意外收紧。
func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func formatInt64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
