package gateway

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"allin/internal/config"
	"allin/internal/provider"
)

// 通用额度与签到接口。
//
// 之前只有 /api/workbuddy/credits 和 /api/workbuddy/checkin，
// 其它供应商在面板上完全看不到余额。上游（Java 版）是 11 家全查的，
// 这里补上通用入口：
//
//	GET  /api/allowance?provider=X&accountId=Y   查单个账号额度
//	GET  /api/allowance/all                      查全部账号额度
//	POST /api/checkin                            对单个账号签到
//	GET  /api/checkin/status                     查签到状态汇总
//	GET  /api/allowance/capabilities             哪些供应商支持额度/签到

// allowanceTimeout 是单次额度查询的超时。
const allowanceTimeout = 25 * time.Second

// handleAllowance 处理额度查询。
func (s *Server) handleAllowance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	cfg := s.store.Snapshot()

	if strings.HasSuffix(r.URL.Path, "/capabilities") {
		s.replyAllowanceCapabilities(w, cfg)
		return
	}

	pid := strings.TrimSpace(r.URL.Query().Get("provider"))
	aid := strings.TrimSpace(r.URL.Query().Get("accountId"))

	if pid == "" || aid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "需要 provider 与 accountId"})
		return
	}
	p := cfg.FindProvider(pid)
	if p == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "供应商不存在"})
		return
	}
	var acc *configAccountView
	for _, a := range p.Accounts {
		if a != nil && a.ID == aid {
			acc = toAllowanceAccount(a, p.ID)
			break
		}
	}
	if acc == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "账号不存在"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), allowanceTimeout)
	defer cancel()

	al, err := provider.FetchAllowance(ctx, p.ID, acc.acc)
	if err != nil {
		status := http.StatusBadGateway
		if err == provider.ErrAllowanceAuth {
			status = http.StatusUnauthorized
		}
		writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if al == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "provider": p.ID, "accountId": aid,
			"allowance": nil, "note": "该账号读不到额度（不代表已用尽）",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "provider": p.ID, "accountId": aid, "allowance": al,
	})
}

// replyAllowanceCapabilities 返回哪些供应商支持额度/签到。
func (s *Server) replyAllowanceCapabilities(w http.ResponseWriter, cfg *config.Config) {
	type row struct {
		Provider     string `json:"provider"`
		Name         string `json:"name,omitempty"`
		Allowance    bool   `json:"allowance"`
		Checkin      bool   `json:"checkin"`
		AccountCount int    `json:"accountCount"`
	}
	var out []row
	for _, p := range cfg.Providers {
		if p == nil {
			continue
		}
		out = append(out, row{
			Provider:     p.ID,
			Name:         p.Name,
			Allowance:    provider.SupportsAllowance(p.ID),
			Checkin:      supportsCheckinFor(p),
			AccountCount: len(p.Accounts),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "providers": out})
}

// handleCheckin 处理签到。
func (s *Server) handleCheckin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET/POST"})
		return
	}
	var pid, aid string
	if r.Method == http.MethodPost {
		var in struct {
			Provider  string `json:"provider"`
			AccountID string `json:"accountId"`
		}
		if err := decodeJSON(r, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + err.Error()})
			return
		}
		pid, aid = strings.TrimSpace(in.Provider), strings.TrimSpace(in.AccountID)
	} else {
		pid = strings.TrimSpace(r.URL.Query().Get("provider"))
		aid = strings.TrimSpace(r.URL.Query().Get("accountId"))
	}

	cfg := s.store.Snapshot()
	if pid == "" || aid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "需要 provider 与 accountId"})
		return
	}
	p := cfg.FindProvider(pid)
	if p == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "供应商不存在"})
		return
	}
	var av *configAccountView
	var accRev int64
	for _, a := range p.Accounts {
		if a != nil && a.ID == aid {
			av = toAllowanceAccount(a, p.ID)
			accRev = a.Rev
			break
		}
	}
	if av == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "账号不存在"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), allowanceTimeout)
	defer cancel()

	var res *provider.CheckinResult
	var err error
	if r.Method == http.MethodGet {
		res, err = provider.CheckinStatus(ctx, p.ID, av.acc)
	} else {
		res, err = provider.Checkin(ctx, p.ID, av.acc)
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// 把结果写回配置，面板和下次运行都能看到
	if r.Method == http.MethodPost && res != nil {
		s.recordCheckin(pid, aid, accRev, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "provider": p.ID, "accountId": aid, "result": res,
	})
}

// recordCheckin 把签到结果落到账号上。
//
// rev 是发起签到时的账号代次：同 ID 重新登录后，旧签到结果不能写到新账号上。
func (s *Server) recordCheckin(pid, aid string, rev int64, res *provider.CheckinResult) {
	day := time.Now().Format("2006-01-02")
	err := s.store.Update(func(cfg *config.Config) error {
		p := cfg.FindProvider(pid)
		if p == nil {
			return nil
		}
		for _, a := range p.Accounts {
			if a == nil || a.ID != aid {
				continue
			}
			if rev != 0 && a.Rev != rev {
				log.Printf("签到结果丢弃: %s/%s 代次已变（%d → %d）", pid, aid, rev, a.Rev)
				return nil
			}
			a.CheckinDate = day
			a.CheckinOutcome = string(res.Outcome)
			if res.Credit > 0 {
				a.CheckinCredit = res.Credit
			}
			if res.Streak > 0 {
				a.CheckinStreak = res.Streak
			}
			break
		}
		return nil
	})
	if err != nil {
		log.Printf("签到结果写入失败: %s/%s: %v", pid, aid, err)
	}
}

// configAccountView 包一层，避免本文件直接依赖 config 包的字段名。
type configAccountView struct {
	acc *provider.AllowanceAccount
}
