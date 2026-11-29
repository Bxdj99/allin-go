package gateway

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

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
func (s *Server) handleCheckinRunAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	cfg := s.store.Snapshot()

	type job struct {
		providerID string
		accountID  string
		acc        *provider.AllowanceAccount
	}
	var jobs []job
	for _, p := range cfg.Providers {
		if p == nil || !provider.SupportsCheckin(p.ID) {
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
			jobs = append(jobs, job{providerID: p.ID, accountID: a.ID, acc: av.acc})
		}
	}
	if len(jobs) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": []any{}, "note": "没有可签到的账号"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), checkinRunAllTimeout)
	defer cancel()

	type row struct {
		Provider  string                  `json:"provider"`
		AccountID string                  `json:"accountId"`
		Result    *provider.CheckinResult `json:"result"`
	}
	rows := make([]row, len(jobs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4) // 并发 4，别一次把上游打爆

	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j job) {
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
				s.recordCheckin(j.providerID, j.accountID, res)
				log.Printf("[CHECKIN] %s/%s → %s %s", j.providerID, j.accountID, res.Outcome, res.Message)
			}
		}(i, j)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": rows})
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
