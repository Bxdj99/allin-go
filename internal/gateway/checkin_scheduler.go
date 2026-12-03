package gateway

import (
	"context"
	"log"
	"time"

	"allin/internal/config"
	"allin/internal/provider"
)

// 自动签到调度器。
//
// 背景（2026-12-03）：面板上一直有「自动签到」开关和 checkinHours 配置，
// 但**代码里没有任何东西读它们** —— 所有签到记录都来自用户手动点
// 「立即签到」。开关是摆设，用户以为开着就会自动跑，实际永远不会。
//
// 这里补上真正的调度：
//   - 每 5 分钟检查一次当前小时是否命中 checkinHours
//   - 命中且这个小时还没跑过（幂等键 = 年月日-小时），就跑一轮全量签到
//   - 跑完把结果写进日志，并回写每个账号的 checkinDate/checkinOutcome
//
// 为什么用「小时槽」而不是固定时刻：用户配的是 [9,21] 这种小时列表，
// 9 点这一小时内任何时候跑都算数；用槽位去重避免一小时内重复跑 12 次。

const (
	// autoCheckinTimeout 是单轮全量签到的上限。
	autoCheckinTimeout = 10 * time.Minute
	// autoCheckinMinTick 是检查间隔的下限，避免用户把值设太小空转。
	autoCheckinMinTick = time.Minute
)

// startAutoCheckinScheduler 启动自动签到循环，由 server 启动时调用一次。
func (s *Server) startAutoCheckinScheduler(ctx context.Context) {
	go func() {
		// 启动后等 1 分钟再第一次检查，避开启动高峰
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}

		lastSlot := ""
		for {
			if s.maybeAutoCheckin(ctx, &lastSlot) {
				// 刚跑完一轮
			}
			// 每次循环都重新读配置里的间隔：用户在面板改完立刻生效，
			// 不用重启网关。默认 10 分钟（见 CheckinIntervalValue）。
			d := s.checkinTick()
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
		}
	}()
}

// maybeAutoCheckin 到了配置的小时就跑一轮签到。
//
// 返回 true 表示这一轮真的跑了。
func (s *Server) maybeAutoCheckin(ctx context.Context, lastSlot *string) bool {
	cfg := s.store.Snapshot()
	if cfg == nil {
		return false
	}
	if !cfg.Schedule.AutoCheckinEnabled() {
		return false
	}
	hours := cfg.Schedule.Hours()
	if len(hours) == 0 {
		return false
	}

	now := time.Now()
	cur := now.Hour()
	hit := false
	for _, h := range hours {
		if h == cur {
			hit = true
			break
		}
	}
	if !hit {
		return false
	}

	// 幂等：同一个「年月日-小时」只跑一次
	slot := now.Format("20060102-15")
	if *lastSlot == slot {
		return false
	}
	*lastSlot = slot

	// 拿可签到账号
	jobs := s.collectCheckinJobs(cfg)
	if len(jobs) == 0 {
		log.Printf("[AUTO-CHECKIN] %s 点档：没有可签到的账号", slot)
		return true
	}

	log.Printf("[AUTO-CHECKIN] %s 点档开始，共 %d 个账号", slot, len(jobs))
	cctx, cancel := context.WithTimeout(ctx, autoCheckinTimeout)
	defer cancel()

	rows := s.runCheckinJobs(cctx, jobs)

	// 统计并打日志
	counts := map[provider.CheckinOutcome]int{}
	for _, r := range rows {
		if r.Result != nil {
			counts[r.Result.Outcome]++
		}
	}
	okN := counts[provider.CheckinClaimed] + counts[provider.CheckinDone] + counts[provider.CheckinRefreshed]
	failN := counts[provider.CheckinAuthRequired] + counts[provider.CheckinFailed]
	log.Printf("[AUTO-CHECKIN] %s 点档完成：成功 %d / 失败 %d / 共 %d",
		slot, okN, failN, len(rows))
	for o, n := range counts {
		if o != provider.CheckinClaimed && o != provider.CheckinDone && o != provider.CheckinRefreshed {
			log.Printf("[AUTO-CHECKIN]   %s × %d", o, n)
		}
	}
	return true
}

// collectCheckinJobs 收集所有「支持签到 + 已启用 + 有凭据」的账号。
//
// 与 handleCheckinRunAll 里的筛选逻辑一致，抽出来供调度器复用。
func (s *Server) collectCheckinJobs(cfg *config.Config) []checkinJob {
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
			jobs = append(jobs, checkinJob{providerID: p.ID, accountID: a.ID, acc: av.acc})
		}
	}
	return jobs
}

// checkinTick 读配置里的自动签到检查间隔。
//
// 只影响「多久看一眼时钟」，不影响签到次数 —— 小时槽去重保证同一小时只签一次。
func (s *Server) checkinTick() time.Duration {
	cfg := s.store.Snapshot()
	if cfg == nil {
		return 10 * time.Minute
	}
	d := time.Duration(cfg.Schedule.CheckinIntervalValue()) * time.Minute
	if d < autoCheckinMinTick {
		d = autoCheckinMinTick
	}
	return d
}
