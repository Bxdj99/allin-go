package gateway

import (
	"context"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"allin/internal/provider"
)

// 凭据到期预警。
//
// 背景：有些供应商**没有续期能力**，token 到期只能重新登录：
//
//	loomy   —— 短信验证码，session 约 14 天
//	zcode   —— CLI OAuth，gift 用的 JWT 有有效期
//	catpaw  —— 只有登录流，没有 refresh 接口
//	wenxin  —— 浏览器 Cookie，会自然失效
//	deepseekweb —— 网页版登录态
//
// 其余家（workbuddy / copilot / codex / cline / minimax / trae / qoder / raccoon）
// 由 startTokenRefresher 自动续期，不需要预警。
//
// 这里做的是：每天扫一遍，把这些「不能自动续」的账号里快过期的挑出来，
// 在日志里明确写「剩几天、去哪个接口重新登录」。
//
// 为什么不发通知：网关跑在 root 下，没有通知权限；
// 而且告警应该是面板读的，不是推给人看的。所以提供一个接口，
// 面板/外部脚本自己轮询。

// expiryWarnDays 是「快过期」的阈值。
//
// 取 3 天：短信重新登录需要人配合，太晚通知等于没通知；
// 太早（比如 7 天）会天天提醒，反而让人麻木。
const expiryWarnDays = 3

// expiryScanInterval 是扫描间隔。
//
// 一天扫一次足够：凭据有效期最短也是几天量级，
// 扫太勤没有意义，还白耗电。
const expiryScanInterval = 12 * time.Hour

// noRefreshKinds 是不能自动续期的供应商。
var noRefreshKinds = map[string]string{
	provider.KindLoomy:     "短信验证码登录（session 约 14 天），到期需重新发短信",
	provider.KindZCode:     "CLI OAuth 登录，JWT 到期需重新授权",
	provider.KindCatPaw:    "只有登录流，没有 token 续期接口",
	provider.KindWenxin:    "浏览器 Cookie 登录态，会自然失效",
	provider.KindDeepSeekW: "网页版登录态，无 refresh 机制",
}

// ExpiringCredential 是一条到期预警。
type ExpiringCredential struct {
	Provider     string `json:"provider"`
	ProviderName string `json:"providerName,omitempty"`
	AccountID    string `json:"accountId"`
	AccountName  string `json:"accountName,omitempty"`
	// ExpiresAt 是到期时间（毫秒），0 表示未知。
	ExpiresAt int64 `json:"expiresAt"`
	// DaysLeft 是剩余天数（负数表示已过期）。
	DaysLeft float64 `json:"daysLeft"`
	// CanRefresh 为 false 表示这家不能自动续，只能重新登录。
	CanRefresh bool `json:"canRefresh"`
	// Action 是给用户的处置建议。
	Action string `json:"action"`
}

// expiryState 记录已告警过的账号，避免每天重复刷同一条日志。
var (
	expiryStateMu sync.Mutex
	expiryWarned  = map[string]string{} // key -> 告警时的日期
)

// startExpiryWatcher 启动到期巡检。
func (s *Server) startExpiryWatcher(ctx context.Context) {
	go func() {
		// 启动后等 3 分钟再扫，避开启动高峰
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Minute):
		}
		ticker := time.NewTicker(expiryScanInterval)
		defer ticker.Stop()
		for {
			s.scanExpiringCredentials()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// scanExpiringCredentials 扫一遍所有账号，把快过期的写进日志。
func (s *Server) scanExpiringCredentials() {
	list := s.ExpiringCredentials()
	if len(list) == 0 {
		return
	}
	today := time.Now().Format("2006-01-02")
	expiryStateMu.Lock()
	defer expiryStateMu.Unlock()
	for _, it := range list {
		key := it.Provider + "/" + it.AccountID
		// 同一天只提醒一次
		if expiryWarned[key] == today {
			continue
		}
		expiryWarned[key] = today
		days := it.DaysLeft
		switch {
		case days < 0:
			log.Printf("[凭据过期] %s/%s 已过期 %.1f 天 —— %s", it.Provider, it.AccountID, -days, it.Action)
		default:
			log.Printf("[凭据将过期] %s/%s 还剩 %.1f 天 —— %s", it.Provider, it.AccountID, days, it.Action)
		}
	}
}

// ExpiringCredentials 返回快过期或已过期的凭据，按剩余天数升序。
//
// 只返回「不能自动续期」的家 —— 能续期的由 token_refresher 处理，
// 报出来只是噪音。
func (s *Server) ExpiringCredentials() []ExpiringCredential {
	cfg := s.store.Snapshot()
	if cfg == nil {
		return nil
	}
	now := time.Now().UnixMilli()
	threshold := int64(expiryWarnDays) * 24 * 3600 * 1000

	var out []ExpiringCredential
	for _, p := range cfg.Providers {
		if p == nil || !p.IsEnabled() {
			continue
		}
		action, noRefresh := noRefreshKinds[provider.NormalizeKind(p.Kind)]
		if !noRefresh {
			// 能自动续期的不管
			continue
		}
		for _, a := range p.Accounts {
			if a == nil || !a.IsEnabled() {
				continue
			}
			// Expires 为 0 表示未知，不参与预警（不知道就别瞎报）
			if a.Expires <= 0 {
				continue
			}
			left := a.Expires - now
			if left > threshold {
				continue
			}
			out = append(out, ExpiringCredential{
				Provider:     p.ID,
				ProviderName: p.Name,
				AccountID:    a.ID,
				AccountName:  a.Name,
				ExpiresAt:    a.Expires,
				DaysLeft:     float64(left) / (24 * 3600 * 1000),
				CanRefresh:   false,
				Action:       action,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DaysLeft < out[j].DaysLeft })
	return out
}

// handleExpiringCredentials 返回到期预警列表。
//
//	GET /api/credentials/expiring
//
// 面板可以用它做「即将过期」的提示条。
func (s *Server) handleExpiringCredentials(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	list := s.ExpiringCredentials()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"warnDays": expiryWarnDays,
		"count":    len(list),
		"expiring": list,
		"note":     "只列出不能自动续期的供应商；能续期的由 token_refresher 静默处理。",
	})
}
