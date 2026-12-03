package gateway

import (
	"context"
	"net/http"
	"sync"
	"time"

	"allin/internal/config"
	"allin/internal/provider"
)

// 全部账号额度汇总：GET /api/allowance/all[?provider=X]
//
// allowance_api.go 的注释里早就写了这个接口，但只在 /api/allowance 上
// 注册了单账号与 capabilities 两条路径，/api/allowance/all 一直返回
// 404 —— 面板因此只能挂着写死的「WorkBuddy 积分」，其它供应商的额度
// 在界面上完全看不到。这个文件把「全查」补上。
//
// 语义与单账号接口一致：
//   - ok=false 表示这家查不了（凭据过期、上游报错），error 里有原因；
//   - allowance 读不到 ≠ 用尽，这种账号 ok=true 且 note 说明「读不到」。

// allowanceAllTimeout 是全量查询的总超时。并发 8，18 个账号通常几秒。
const allowanceAllTimeout = 60 * time.Second

// allowanceAllAccountTimeout 是单个账号的查询超时。
const allowanceAllAccountTimeout = 25 * time.Second

// allowanceRow 是面板要的一行（一个账号）。
type allowanceRow struct {
	Provider            string                     `json:"provider"`
	ProviderName        string                     `json:"providerName,omitempty"`
	AccountID           string                     `json:"accountId"`
	Name                string                     `json:"name,omitempty"`
	Ok                  bool                       `json:"ok"`
	Error               string                     `json:"error,omitempty"`
	Unit                string                     `json:"unit,omitempty"`
	Remaining           *float64                   `json:"remaining,omitempty"`
	PercentRemaining    *float64                   `json:"percentRemaining,omitempty"`
	Windows             []provider.AllowanceWindow `json:"windows,omitempty"`
	ModelPools          []provider.AllowancePool   `json:"modelPools,omitempty"`
	DailyGrantRemaining *float64                   `json:"dailyGrantRemaining,omitempty"`
	ObservedAt          int64                      `json:"observedAt,omitempty"`
	Note                string                     `json:"note,omitempty"`
}

// allowanceProviderGroup 按供应商分组，方便面板折叠展示。
type allowanceProviderGroup struct {
	Provider     string         `json:"provider"`
	Name         string         `json:"name,omitempty"`
	Supports     bool           `json:"supports"`
	AccountCount int            `json:"accountCount"`
	Accounts     []allowanceRow `json:"accounts"`
}

// handleAllowanceAll 并发查所有账号的额度。
func (s *Server) handleAllowanceAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	cfg := s.store.Snapshot()
	only := r.URL.Query().Get("provider")

	type job struct {
		group  *allowanceProviderGroup
		acc    *config.Account
		pid    string
		accIdx int
	}

	groups := make([]*allowanceProviderGroup, 0, len(cfg.Providers))
	var jobs []job
	for _, p := range cfg.Providers {
		if p == nil {
			continue
		}
		if only != "" && p.ID != only {
			continue
		}
		g := &allowanceProviderGroup{
			Provider:     p.ID,
			Name:         p.Name,
			Supports:     provider.SupportsAllowance(p.ID),
			AccountCount: len(p.Accounts),
			Accounts:     make([]allowanceRow, len(p.Accounts)),
		}
		// 占位：先全部填成「未查」，后面 goroutine 覆盖。
		for i, a := range p.Accounts {
			row := allowanceRow{Provider: p.ID, ProviderName: p.Name}
			if a != nil {
				row.AccountID = a.ID
				row.Name = a.Name
			}
			g.Accounts[i] = row
		}
		groups = append(groups, g)

		if !g.Supports {
			for i := range g.Accounts {
				g.Accounts[i].Ok = false
				g.Accounts[i].Error = "该供应商没有额度接口"
			}
			continue
		}
		for i, a := range p.Accounts {
			if a == nil || !a.IsEnabled() {
				// 没参与查询的账号必须说明原因，否则面板只能显示「查询失败」。
				if a == nil {
					g.Accounts[i].Error = "账号数据不完整"
				} else if a.Key() == "" {
					g.Accounts[i].Error = "账号没有可用凭据"
				} else {
					g.Accounts[i].Error = "账号已停用"
				}
				continue
			}
			jobs = append(jobs, job{group: g, acc: a, pid: p.ID, accIdx: i})
		}
	}

	if len(jobs) > 0 {
		parent, cancel := context.WithTimeout(r.Context(), allowanceAllTimeout)
		defer cancel()

		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for _, j := range jobs {
			j := j
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				ctx, c := context.WithTimeout(parent, allowanceAllAccountTimeout)
				defer c()

				av := toAllowanceAccount(j.acc, j.pid)
				if av == nil {
					row := &j.group.Accounts[j.accIdx]
					row.Ok = false
					row.Error = "账号数据不完整"
					return
				}
				al, err := provider.FetchAllowance(ctx, j.pid, av.acc)
				row := &j.group.Accounts[j.accIdx]
				if err != nil {
					row.Ok = false
					row.Error = err.Error()
					return
				}
				row.Ok = true
				if al == nil || al.IsEmpty() {
					row.Note = "该账号读不到额度（不代表已用尽）"
					return
				}
				row.Unit = al.Unit
				row.Remaining = al.Remaining
				row.Windows = al.Windows
				row.ModelPools = al.ModelPools
				row.DailyGrantRemaining = al.DailyGrantRemaining
				row.ObservedAt = al.ObservedAt
				row.PercentRemaining = allowancePercent(al)
			}()
		}
		wg.Wait()
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "providers": groups})
}

// allowancePercent 尽量算出「剩余百分比 0~100」，算不出来就返 nil。
//
// 上游的三种情形：unit=percent 时 remaining 本身就是百分比；否则看窗口
// 的 remainingPercent；再否则用 remaining/total 现算。
func allowancePercent(al *provider.Allowance) *float64 {
	if al == nil {
		return nil
	}
	if al.Unit == "percent" && al.Remaining != nil {
		v := *al.Remaining
		return &v
	}
	for _, w := range al.Windows {
		if w.Aside || w.RemainingPercent == nil {
			continue
		}
		v := *w.RemainingPercent
		return &v
	}
	for _, w := range al.Windows {
		if w.Aside || w.Remaining == nil || w.Total == nil || *w.Total <= 0 {
			continue
		}
		v := *w.Remaining / *w.Total * 100
		return &v
	}
	for _, p := range al.ModelPools {
		for _, w := range p.Windows {
			if w.RemainingPercent != nil {
				v := *w.RemainingPercent
				return &v
			}
		}
	}
	return nil
}
