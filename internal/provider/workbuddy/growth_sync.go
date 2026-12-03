package workbuddy

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
)

// 成长任务目录的动态同步。
//
// 这是这一轮最重要的修正（2026-12-03 实测）：
// 我们之前把 16 个任务**写死在代码里**，但上游的真实任务列表是**动态下发**的，
// 而且会随活动上下架。实测当前账号只返回 4 个任务：
//
//	RichMeow_Chat  claimed   桌面端对话1次           50 分
//	Library_read   claimed   体验资料库              50 分
//	wb_finder_follow accepted 关注公众号/视频号       50 分
//	first_buddy    claimed   领取一只 Buddy         300 分
//
// Hp_Appearance / Sequential_Tasks_1/2/3 早就不在列表里了 ——
// 我们还在发对应的事件、还在尝试领奖，上游当然回 400 task not completed。
// 这不是「动作没做到」，是「任务已经不存在」。
//
// 另一个关键：上游用的是 accept_status（claimed / accepted / 其它），
// 不是我们猜的 status/claimable/claimed 三件套。字段名对不上，
// 判定就永远是错的。

// LiveGrowthTask 是上游下发的任务条目（只保留我们用到的字段）。
type LiveGrowthTask struct {
	Code         string `json:"task_code"`
	Title        string `json:"title"`
	TaskType     string `json:"task_type"` // single / auto
	AcceptStatus string `json:"accept_status"`
	RewardCredit int    `json:"reward_credit"`
	RewardEnergy int    `json:"reward_energy"`
	Locked       bool   `json:"locked"`
	HasReward    bool   `json:"has_reward"`
	Current      int    `json:"-"`
	Target       int    `json:"-"`
	Raw          map[string]any
}

// Done 判断这个任务是否已经完成且领过奖。
func (t LiveGrowthTask) Done() bool {
	return t.AcceptStatus == "claimed"
}

// Accepted 判断是否已接但未完成。
func (t LiveGrowthTask) Accepted() bool {
	return t.AcceptStatus == "accepted"
}

// ProgressDone 判断进度是否达标（可以领奖了）。
func (t LiveGrowthTask) ProgressDone() bool {
	return t.Target > 0 && t.Current >= t.Target
}

// FetchGrowthTasks 拉上游当前的成长任务列表。
//
// 这是唯一可信的任务来源 —— 不要再用写死的清单。
func FetchGrowthTasks(ctx context.Context, c Customer) ([]LiveGrowthTask, error) {
	raw, err := c.call(ctx, c.chatBase(), http.MethodGet, "/v2/activity/growth/tasks", nil, false)
	if err != nil {
		return nil, err
	}
	var env struct {
		Tasks []map[string]any `json:"tasks"`
		Data  struct {
			Tasks []map[string]any `json:"tasks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	rows := env.Tasks
	if rows == nil {
		rows = env.Data.Tasks
	}

	out := make([]LiveGrowthTask, 0, len(rows))
	for _, m := range rows {
		if m == nil {
			continue
		}
		t := LiveGrowthTask{
			Code:         strOr(m["task_code"], ""),
			Title:        strOr(m["title"], ""),
			TaskType:     strOr(m["task_type"], ""),
			AcceptStatus: strOr(m["accept_status"], ""),
			Raw:          m,
		}
		if t.Code == "" {
			continue
		}
		if v, ok := toFloat(m["reward_credit"]); ok {
			t.RewardCredit = int(v)
		}
		if v, ok := toFloat(m["reward_energy"]); ok {
			t.RewardEnergy = int(v)
		}
		if v, ok := m["locked"].(bool); ok {
			t.Locked = v
		}
		if v, ok := m["has_reward"].(bool); ok {
			t.HasReward = v
		}
		if prog, ok := m["progress"].(map[string]any); ok {
			if v, ok := toFloat(prog["current"]); ok {
				t.Current = int(v)
			}
			if v, ok := toFloat(prog["target"]); ok {
				t.Target = int(v)
			}
		}
		out = append(out, t)
	}

	// 稳定排序：未完成的在前（先干活），已领的在后
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Done() != out[j].Done() {
			return !out[i].Done()
		}
		return out[i].Code < out[j].Code
	})
	return out, nil
}

// RunLiveGrowthTasks 按上游实时任务列表跑一遍。
//
// 与旧实现的区别：不再遍历写死的 GrowthCatalog，而是先拉列表，
// 只处理「列表里真实存在且未领取」的任务。已下架的任务自然就不会再试。
func RunLiveGrowthTasks(ctx context.Context, c Customer, gap time.Duration) []TaskResult {
	if gap <= 0 {
		gap = 900 * time.Millisecond
	}
	if c.Global {
		// 国际版不支持成长任务写入（上游 ineligibilityReason 口径一致）
		return []TaskResult{{
			Name:    "growth",
			Outcome: done(OutcomeSkipped, "国际版账号不支持成长任务"),
		}}
	}

	live, err := FetchGrowthTasks(ctx, c)
	if err != nil {
		return []TaskResult{{
			Name:    "growth",
			Outcome: failed(err),
		}}
	}

	var results []TaskResult
	for _, t := range live {
		if t.Done() {
			results = append(results, TaskResult{
				Name:    "task:" + t.Code,
				Outcome: done(OutcomeAlready, "上游显示已领取（"+itoa(t.RewardCredit)+" 分）"),
			})
			continue
		}
		if t.Locked {
			results = append(results, TaskResult{
				Name:    "task:" + t.Code,
				Outcome: done(OutcomeSkipped, "任务未解锁"),
			})
			continue
		}

		// 已接但进度没到 → 需要做动作
		// 未接 → 先接再做
		mp := strings.Contains(t.Code, "wb_finder") || strings.Contains(t.Code, "Sequential")
		if !t.Accepted() {
			_ = AcceptTasks(ctx, c, []string{t.Code}, mp)
			Gap(ctx, gap)
		}

		gt := GrowthTask{Code: t.Code, Action: actionForCode(t.Code), NeedMP: mp}
		_ = runGrowthAction(ctx, c, gt, gap)
		Gap(ctx, gap)

		outcome := ClaimTaskReward(ctx, c, t.Code, mp)
		results = append(results, TaskResult{Name: "task:" + t.Code, Outcome: outcome})
		Gap(ctx, gap)
	}
	return results
}

// actionForCode 按任务代码决定动作类型。
//
// 只覆盖当前真实存在的任务；新任务出现时退回泛化上报（有总比没有好）。
func actionForCode(code string) string {
	switch code {
	case "RichMeow_Chat", "chat_5", "Library_read":
		return "chat"
	case "first_buddy":
		return "buddy"
	case "wb_finder_follow":
		return "follow"
	case "Hp_Appearance":
		return "appearance"
	case "Buddy_App":
		return "buddyapp"
	case "automation_1":
		return "automation"
	case "template_5":
		return "template"
	case "playbook_prompt":
		return "playbook"
	case "expert_5", "Expert_team_use_3", "Expert_lighthouse":
		return "expert"
	case "skill_1":
		return "skill"
	}
	return "report"
}
