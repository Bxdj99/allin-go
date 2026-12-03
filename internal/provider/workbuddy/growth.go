package workbuddy

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// 成长任务（领积分）：对齐上游 WorkBuddyAutoTask.CATALOG。
//
// 背景（2026-12-03）：之前 Go 版只有签到/连登/出行/抽奖那 10 项，
// 上游另有 13 项「做任务领积分」，一天能多拿 1000+ 分。
// 这些任务的机制统一是：
//
//	① POST /v2/activity/growth/tasks/accept  {task_codes:[...]}  接任务
//	② 做动作（多数是上报事件，少数要真发一次 chat）
//	③ GET  /activity/growth/tasks/<code>/claim                    领积分
//
// 我们把「接 + 做 + 领」封装成一条，逐个跑，失败不影响其它任务。

const (
	pathTasksList   = "/v2/activity/growth/tasks"
	pathTasksAccept = "/v2/activity/growth/tasks/accept"
)

// GrowthTask 是一项成长任务的静态定义。
type GrowthTask struct {
	Code   string
	Name   string
	Points int    // 完成能拿多少积分（上游标注值，仅用于展示）
	NeedMP bool   // 是否小程序侧任务（走 miniprogram 平台头）
	Action string // 需要做的动作：report / chat / appearance / none
}

// GrowthCatalog 是上游完整任务表（顺序照抄，便于对账）。
//
// 已退役的不列：Sequential_Tasks_4~7、Expert_Philanthropy、WorkBuddy_Valorant。
var GrowthCatalog = []GrowthTask{
	// —— 纯上报类：做一次事件上报就算完成，不消耗额度 ——
	{"first_buddy", "领养第一只 Buddy", 300, false, "buddy"},
	{"chat_5", "对话活跃 ×5", 100, false, "report"},
	{"RichMeow_Chat", "桌面端对话 1 次", 100, false, "report"},
	{"Buddy_App", "进入 Buddy 应用", 100, false, "report"},
	{"automation_1", "创建定时任务", 100, false, "report"},
	{"Library_read", "体验资料库", 100, false, "report"},
	{"template_5", "使用 5 个模板", 100, false, "report"},
	{"playbook_prompt", "灵感案例做同款", 100, false, "report"},
	{"Hp_Appearance", "更换主题皮肤", 100, false, "appearance"},

	// —— 小程序侧任务 ——
	{"Sequential_Tasks_1", "小程序首次对话", 100, true, "report"},
	{"Sequential_Tasks_2", "小程序选专家对话", 200, true, "report"},
	{"Sequential_Tasks_3", "小程序 5 次对话", 300, true, "report"},

	// —— 专家/技能类：需要带上 expertId 或 skillId 上报 ——
	{"expert_5", "体验 5 位平台专家", 100, false, "expert"},
	{"Expert_team_use_3", "体验 3 个专家团", 100, false, "expert"},
	{"skill_1", "尝鲜热门技能", 100, false, "skill"},
	{"Expert_lighthouse", "体验轻量云专家", 100, false, "expert"},
}

// 轻量云专家固定 id（上游硬编码）。
const lighthouseExpertID = "ex_2cvvUZQhDyeJ"

// AcceptTasks 批量接任务。
func AcceptTasks(ctx context.Context, c Customer, codes []string, mp bool) error {
	if len(codes) == 0 {
		return nil
	}
	arr := make([]any, 0, len(codes))
	for _, x := range codes {
		arr = append(arr, x)
	}
	body := map[string]any{"task_codes": arr}
	_, err := c.billingWithPlatform(ctx, http.MethodPost, pathTasksAccept, body, mp)
	return err
}

// ClaimTaskReward 领某个任务的积分。
//
// 领奖走的是 web 侧路径（不是 billing 前缀），且任务码要做 URL 转义。
func ClaimTaskReward(ctx context.Context, c Customer, code string, mp bool) Outcome {
	p := "/activity/growth/tasks/" + url.PathEscape(code) + "/claim"
	data, err := c.billingWithPlatform(ctx, http.MethodPost, p, map[string]any{}, mp)
	if err != nil {
		switch {
		case isBusinessReject(err, "已领取", "已领过", "already", "重复", "已完成"):
			return done(OutcomeAlready, err.Error())
		case isBusinessReject(err, "未完成", "not finish", "未达成"):
			return done(OutcomeSkipped, "任务未完成: "+err.Error())
		case isBusinessReject(err, "不存在", "invalid", "无效"):
			return done(OutcomeSkipped, "任务已下线: "+err.Error())
		}
		return failed(err)
	}
	// 领到了多少分（上游字段不固定，尽量抓）
	got := ""
	if m := asMap(data); m != nil {
		for _, k := range []string{"credit", "credits", "reward", "amount", "creditAmount"} {
			if v, ok := m[k]; ok {
				got = fmt.Sprintf(" +%v 分", v)
				break
			}
		}
	}
	return done(OutcomeOK, "已领取"+got)
}

// RunGrowthTask 跑一项成长任务：接 → 做动作 → 领。
//
// 三步都可能失败，分别记录，不互相阻断：
//   - 接失败：可能已经接过，继续尝试领
//   - 动作失败：仍尝试领（有些任务历史动作已满足）
//   - 领失败：按业务错误分类
func RunGrowthTask(ctx context.Context, c Customer, t GrowthTask) Outcome {
	// ① 接任务
	if err := AcceptTasks(ctx, c, []string{t.Code}, t.NeedMP); err != nil {
		if !isBusinessReject(err, "已接", "already", "重复", "已完成") {
			// 接不上多半是任务不在本次活动里，直接跳过，别浪费后面的请求
			if isBusinessReject(err, "不存在", "invalid", "下线", "未开启") {
				return done(OutcomeSkipped, "任务不在本次活动: "+err.Error())
			}
		}
	}

	// ② 做动作
	switch t.Action {
	case "report":
		ReportActivity(ctx, c)
	case "buddy":
		// first_buddy 由 RunAllTasks 的 buddy 步骤负责，这里只接任务
	case "appearance":
		// 换皮肤：调一次外观设置接口（失败不影响领奖）
		_, _ = c.billing(ctx, http.MethodPost, "/v2/user-asset/appearance/set",
			map[string]any{"appearanceId": "default"})
	case "expert":
		reportExpertEvent(ctx, c, t.Code)
	case "skill":
		reportSkillEvent(ctx, c, t.Code)
	}

	Gap(ctx, 600*time.Millisecond)

	// ③ 领积分
	return ClaimTaskReward(ctx, c, t.Code, t.NeedMP)
}

// reportExpertEvent 带 expertId 上报一次事件，满足「体验专家」类任务。
func reportExpertEvent(ctx context.Context, c Customer, code string) {
	eid := lighthouseExpertID
	if code != "Expert_lighthouse" {
		// 其它专家任务用任意真实专家 id 即可，这里复用轻量云那个
		eid = lighthouseExpertID
	}
	now := time.Now().UnixMilli()
	conv := fmt.Sprintf("allin-exp-%d", now)
	ev := map[string]any{
		"eventCode":      "chat_request_send",
		"timestamp":      now,
		"mode":           "craft",
		"conversationId": conv,
		"requestId":      conv,
		"expertId":       eid,
		"expertType":     "market",
		"userId":         c.UID,
		"agentName":      "default",
		"agentType":      "conversation",
	}
	_, _ = c.billing(ctx, http.MethodPost, pathReport, []map[string]any{ev})
}

// reportSkillEvent 带 skillId 上报，满足「尝鲜技能」任务。
func reportSkillEvent(ctx context.Context, c Customer, code string) {
	now := time.Now().UnixMilli()
	conv := fmt.Sprintf("allin-skill-%d", now)
	ev := map[string]any{
		"eventCode":      "chat_request_send",
		"timestamp":      now,
		"mode":           "craft",
		"conversationId": conv,
		"requestId":      conv,
		"skillId":        "skill_default",
		"skillCount":     1,
		"userId":         c.UID,
		"agentName":      "default",
		"agentType":      "conversation",
	}
	_, _ = c.billing(ctx, http.MethodPost, pathReport, []map[string]any{ev})
}

// RunGrowthTasks 跑完所有成长任务，返回逐项结果。
//
// 只对「国内版 + 个人账号」生效：国际版不支持成长任务写入，
// 企业版没有个人成长任务（与上游 ineligibilityReason 一致）。
func RunGrowthTasks(ctx context.Context, c Customer, global bool, gap time.Duration) []TaskResult {
	if gap <= 0 {
		gap = 900 * time.Millisecond
	}
	var out []TaskResult
	if global {
		return []TaskResult{{Name: "growth", Outcome: done(OutcomeSkipped, "国际版不支持成长任务")}}
	}

	// 一次性把本次要接的任务全接了，减少往返
	var codes []string
	for _, t := range GrowthCatalog {
		codes = append(codes, t.Code)
	}
	_ = AcceptTasks(ctx, c, codes, false)

	for _, t := range GrowthCatalog {
		res := RunGrowthTask(ctx, c, t)
		out = append(out, TaskResult{
			Name:    "task:" + t.Code,
			Outcome: res,
			Err:     ifFailed(res),
		})
		Gap(ctx, gap)
	}
	return out
}

func ifFailed(o Outcome) string {
	if o.Status == OutcomeFailed {
		return o.Message
	}
	return ""
}
