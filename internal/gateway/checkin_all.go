package gateway

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"allin/internal/config"
	"allin/internal/provider"
)

// 全供应商自动签到。
//
// 之前只有 WorkBuddy 的签到被 guard.sh 定时驱动（走 /api/workbuddy/tasks），
// 其它 6 家的签到接口虽然实现了，但没有任何东西会去调用它们。
// 这个文件补上统一入口：/api/checkin/run-all 把所有支持签到的供应商跑一遍。
//
// 语义对齐上游 CheckinCenter：
//   - 每账号每天只尝试一次；
//   - outcome=unknown 的当天不重放（避免重复领取）；
//   - 结果写回账号（checkinDate / checkinOutcome）。

// checkinRunAllTimeout 是全量签到总超时。
// 7 家 × 若干账号，每家最慢 25 秒，串行会太久，所以并发跑。
const checkinRunAllTimeout = 3 * time.Minute

// handleCheckinRunAll 跑一遍所有支持签到的供应商。
// checkinJob 是一个待签到的账号。
type checkinJob struct {
	providerID string
	accountID  string
	rev        int64
	acc        *provider.AllowanceAccount
}

func (s *Server) handleCheckinRunAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	cfg := s.store.Snapshot()

	var jobs []checkinJob
	for _, p := range cfg.Providers {
		if p == nil || !supportsCheckinFor(p) {
			continue
		}
		for _, a := range p.Accounts {
			if a == nil || !a.IsEnabled() || a.Key() == "" {
				continue
			}
			av := toAllowanceAccount(a, p.ID)
			if av == nil {
				continue
			}
			jobs = append(jobs, checkinJob{providerID: p.ID, accountID: a.ID, rev: a.Rev, acc: av.acc})
		}
	}
	if len(jobs) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": []any{}, "note": "没有可签到的账号"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), checkinRunAllTimeout)
	defer cancel()

	rows := s.runCheckinJobs(ctx, jobs)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": rows})
}

// CheckinRow 是一条签到结果（面板与调度器共用）。
type CheckinRow struct {
	Provider  string                  `json:"provider"`
	AccountID string                  `json:"accountId"`
	Result    *provider.CheckinResult `json:"result"`
}

// runCheckinJobs 并发跑一批签到任务，返回逐条结果。
//
// 抽出来是为了让「手动点立即签到」和「定时自动签到」走完全相同的逻辑 ——
// 之前只有 handler 里有实现，调度器根本没接（autoCheckin 开关是摆设）。
func (s *Server) runCheckinJobs(ctx context.Context, jobs []checkinJob) []CheckinRow {
	type row = CheckinRow
	if len(jobs) == 0 {
		return nil
	}
	rows := make([]row, len(jobs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4) // 并发 4，别一次把上游打爆

	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j checkinJob) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			// 今天已经签过且结果明确（claimed/done）就跳过
			if done, credit := s.checkinDoneToday(j.providerID, j.accountID); done {
				rows[i] = row{j.providerID, j.accountID, &provider.CheckinResult{
					Outcome:  provider.CheckinDone,
					Message:  "今日已签到（本地记录）",
					Credit:   credit,
					Verified: true,
				}}
				return
			}

			res, err := provider.Checkin(ctx, j.providerID, j.acc)
			if err != nil {
				log.Printf("[CHECKIN] %s/%s 失败: %v", j.providerID, j.accountID, err)
				rows[i] = row{j.providerID, j.accountID, &provider.CheckinResult{
					Outcome: provider.CheckinFailed,
					Message: err.Error(),
				}}
				return
			}
			rows[i] = row{j.providerID, j.accountID, res}
			if res != nil {
				s.recordCheckin(j.providerID, j.accountID, j.rev, res)
				log.Printf("[CHECKIN] %s/%s → %s %s", j.providerID, j.accountID, res.Outcome, res.Message)
			}
		}(i, j)
	}
	wg.Wait()
	return rows
}

// checkinKeyFor 把供应商归一成 provider.CheckinKinds() 里的键。
//
// 三层尝试：kind → canonical(ID) → 原样 ID。少一层就会漏掉
// minimax / trae / qoder 这类「ID 与 canonical 名不一致」的家。
func checkinKeyFor(p *config.Provider) string {
	if p == nil {
		return ""
	}
	for _, cand := range []string{p.Kind, CanonicalProviderID(p.ID), p.ID} {
		if cand == "" {
			continue
		}
		if k := provider.CheckinKindOf(cand); k != "" {
			return k
		}
	}
	return ""
}

// handleCheckinStatus 返回全供应商签到状态汇总。
//
// 以前这里是空实现（/api/checkin/status 直接落到单账号查询，不带参就 400），
// 面板只能从「额度」那张卡片顺带看签到，结果就是：
// 不支持额度接口的家 / 还没登录的家，在任务页里根本看不到签到条目。
//
// 现在固定按「所有支持签到的供应商」出清单，没配置的家也列出来（configured=false），
// 用户新登录一家之后刷新一下就能在那儿看到它并直接签到。
func (s *Server) handleCheckinStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET"})
		return
	}
	cfg := s.store.Snapshot()
	today := time.Now().Format("2006-01-02")

	type accRow struct {
		AccountID string `json:"accountId"`
		// Name 是账号的显示名（手机号/邮箱）。前端优先显示它，
		// 没有才退回 accountId —— 否则一屏全是 wb-workbuddy-1335315 这种内部 id。
		Name    string `json:"name,omitempty"`
		Enabled bool   `json:"enabled"`
		Date    string `json:"date,omitempty"`
		Outcome string `json:"outcome,omitempty"`
		Credit  int    `json:"credit,omitempty"`
		Today   bool   `json:"today"`
		Done    bool   `json:"done"`
	}
	type provRow struct {
		Provider   string   `json:"provider"`
		Name       string   `json:"name,omitempty"`
		Configured bool     `json:"configured"`
		AccountNum int      `json:"accountCount"`
		Accounts   []accRow `json:"accounts"`
	}

	doneOutcome := func(o string) bool {
		switch provider.CheckinOutcome(o) {
		case provider.CheckinClaimed, provider.CheckinDone, provider.CheckinRefreshed:
			return true
		}
		return false
	}

	rows := make([]provRow, 0, len(cfg.Providers)+8)
	seen := map[string]bool{}
	for _, p := range cfg.Providers {
		if p == nil {
			continue
		}
		key := checkinKeyFor(p)
		if key == "" {
			continue
		}
		row := provRow{Provider: p.ID, Name: p.Name, Configured: true, Accounts: []accRow{}}
		if row.Name == "" {
			row.Name = key
		}
		seen[key] = true
		for _, a := range p.Accounts {
			if a == nil {
				continue
			}
			ar := accRow{AccountID: a.ID, Name: a.Name, Enabled: a.IsEnabled(), Date: a.CheckinDate,
				Outcome: a.CheckinOutcome, Credit: a.CheckinCredit}
			ar.Today = a.CheckinDate == today
			ar.Done = ar.Today && doneOutcome(a.CheckinOutcome)
			row.Accounts = append(row.Accounts, ar)
		}
		row.AccountNum = len(row.Accounts)
		rows = append(rows, row)
	}
	// 支持签到但配置里还没有的家：也列出来，面板显示「未登录」
	for _, k := range provider.CheckinKinds() {
		if seen[k] {
			continue
		}
		rows = append(rows, provRow{Provider: k, Name: k, Configured: false, Accounts: []accRow{}})
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "date": today, "providers": rows})
}

// checkinDoneToday 判断账号今天是否已经签到成功。
func (s *Server) checkinDoneToday(pid, aid string) (bool, int) {
	cfg := s.store.Snapshot()
	p := cfg.FindProvider(pid)
	if p == nil {
		return false, 0
	}
	today := time.Now().Format("2006-01-02")
	for _, a := range p.Accounts {
		if a == nil || a.ID != aid {
			continue
		}
		if a.CheckinDate != today {
			return false, 0
		}
		switch a.CheckinOutcome {
		case string(provider.CheckinClaimed), string(provider.CheckinDone),
			string(provider.CheckinRefreshed):
			return true, a.CheckinCredit
		}
		return false, 0
	}
	return false, 0
}
