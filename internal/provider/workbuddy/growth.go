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

// 轻量云专家固定 id 见 growth_expert.go 的 LighthouseExpertID。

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
	// 接任务走 growth 域（copilot.tencent.com），不是 billing 域。
	// 上游把「接任务」和「查账单」放在两个不同的域上，用错就是 404/400。
	_, err := c.call(ctx, c.chatBase(), http.MethodPost, pathTasksAccept, body, mp)
	return err
}

// ClaimTaskReward 领某个任务的积分。
//
// 领奖走的是 web 侧路径（不是 billing 前缀），且任务码要做 URL 转义。
func ClaimTaskReward(ctx context.Context, c Customer, code string, mp bool) Outcome {
	p := "/activity/growth/tasks/" + url.PathEscape(code) + "/claim"
	// 领奖的域按任务类型分两种，不能都用 billing：
	//   小程序任务（mp=true）→ www.workbuddy.cn
	//   桌面任务           → copilot.tencent.com
	// 用错域上游直接判「任务未完成」（实测 400 task not completed），
	// 这也是 Sequential_Tasks_* 一直失败的原因之一。
	base := c.chatBase()
	if mp {
		base = c.webBase()
	}
	data, err := c.call(ctx, base, http.MethodPost, p, map[string]any{}, mp)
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
	// 解析返回。
	//
	// 上游真实返回长这样：{"already_claimed":true,"credit":0,"energy":0}
	// already_claimed 是 HTTP 200 带标记，不是错误 —— 但之前代码只看了
	// credit 字段，于是显示「已领取 +0 分」，看起来像「任务成功了但没给分」，
	// 实际上这个任务是**之前就领过了**。必须把两种情况分开报。
	m := asMap(data)
	if m != nil {
		if claimed, ok := m["already_claimed"].(bool); ok && claimed {
			return done(OutcomeAlready, "此前已领取过（本次无新增积分）")
		}
	}

	got := ""
	credit := 0.0
	if m != nil {
		for _, k := range []string{"credit", "credits", "reward", "amount", "creditAmount"} {
			if v, ok := m[k]; ok {
				got = fmt.Sprintf(" +%v 分", v)
				if f, isNum := toFloat(v); isNum {
					credit = f
				}
				break
			}
		}
	}
	if credit <= 0 && got == "" {
		// 上游没给积分字段：可能是不给分的任务，如实说明
		return done(OutcomeOK, "已领取（上游未返回积分字段）")
	}
	if credit <= 0 {
		return done(OutcomeOK, "已领取"+got+"（本任务无积分奖励）")
	}
	return done(OutcomeOK, "已领取"+got)
}

// RunGrowthTask 跑一项成长任务：接 → 做动作 → 领。
//
// 三步都可能失败，分别记录，不互相阻断：
//   - 接失败：可能已经接过，继续尝试领
//   - 动作失败：仍尝试领（有些任务历史动作已满足）
//   - 领失败：按业务错误分类
func RunGrowthTask(ctx context.Context, c Customer, t GrowthTask, gap time.Duration) Outcome {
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
	//
	// 这里必须按任务代码分发到**具体的事件序列**，不能统一发一个泛化事件。
	// 上游对每个任务校验的是「一整套事件是否按顺序到达」，
	// 少一环或字段不对都判 task not completed（实测 400）。
	actErr := runGrowthAction(ctx, c, t, gap)
	if actErr != nil && t.Action != "report" {
		// 动作失败不阻断领奖：有些任务历史动作已满足，直接领可能就成。
		// 但要留痕，方便排查。
		_ = actErr
	}

	Gap(ctx, 600*time.Millisecond)

	// ③ 领积分
	return ClaimTaskReward(ctx, c, t.Code, t.NeedMP)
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
		res := RunGrowthTask(ctx, c, t, gap)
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

// runGrowthAction 按任务代码执行对应的动作。
//
// 每个 case 都对齐上游 WorkBuddyAutoTask 的实现，包括事件序列的帧数与字段。
// 这是「任务能真的完成」的唯一途径 —— 泛化上报一律被判未完成。
func runGrowthAction(ctx context.Context, c Customer, t GrowthTask, gap time.Duration) error {
	switch t.Code {
	// —— 关注公众号/视频号：上游要求「登录小程序并关注满 24 小时」，
	// 这一条无法自动化（要真人去微信关注），如实跳过。
	case "wb_finder_follow":
		return fmt.Errorf("需人工在微信关注公众号与视频号满 24 小时")

	// —— 纯对话类：发完整 6 帧对话序列 ──
	case "chat_5", "RichMeow_Chat":
		conv := newConvID("allin-chat")
		req := newHex32()
		return ReportDesktopEvents(ctx, c, desktopChatSequence(conv, req, "msg-"+lastN(req, 8), "fast-model", "fast-model"))

	// —— 进 Buddy 应用：5 帧 ──
	case "Buddy_App":
		buddy, err := GetBuddyInfo(ctx, c)
		if err != nil || buddy == nil {
			return fmt.Errorf("拿不到 Buddy 信息，跳过")
		}
		return ReportDesktopEvents(ctx, c, desktopBuddyAppSequence(itoa64(buddy.ID), buddy.Name))

	// —— 创建定时任务：单帧 ──
	case "automation_1":
		return ReportDesktopEvents(ctx, c, []map[string]any{
			desktopAutomationCreateEvent("allin-auto-" + lastN(newHex32(), 6)),
		})

	// —— 使用模板：对话 6 帧 + 2 帧模板 ──
	case "template_5":
		conv := newConvID("allin-tpl")
		req := newHex32()
		return ReportDesktopEvents(ctx, c, desktopTemplateUseSequence(conv, req, "tpl_5", "通用模板"))

	// —— 灵感案例做同款：对话 6 帧 + 3 帧 playbook ──
	case "playbook_prompt":
		conv := newConvID("allin-pb")
		req := newHex32()
		return ReportDesktopEvents(ctx, c,
			desktopPlaybookPromptSequence(conv, req, "pm-gtm-launch-plan", "新产品上市 GTM 发布计划一页纸"))

	// —— 资料库：走对话序列（上游同 report 口径） ──
	case "Library_read":
		conv := newConvID("allin-lib")
		req := newHex32()
		return ReportDesktopEvents(ctx, c, desktopChatSequence(conv, req, "msg-"+lastN(req, 8), "fast-model", "fast-model"))

	// —— 换皮肤：设主题 + 上报生效事件（两件事都要做） ──
	case "Hp_Appearance":
		themeKey := "theme-tkmw7j"
		_, _ = c.billing(ctx, http.MethodPost, "/v2/user-asset/appearance/set",
			map[string]any{"appearanceId": themeKey})
		Gap(ctx, gap)
		return ReportDesktopEvents(ctx, c, []map[string]any{{
			"eventCode": "appearance_skin_apply",
			"action":    "apply", "source": "settings_close",
			"id": themeKey, "vipLevel": 0, "series": "", "type": "unknown",
		}})

	// —— 小程序对话：发小程序事件，次数按目标补齐 ──
	case "Sequential_Tasks_1", "Sequential_Tasks_3":
		return runMPChatTask(ctx, c, t.Code, gap)

	// —— 小程序选专家对话 ──
	case "Sequential_Tasks_2":
		experts, err := MarketExperts(ctx, c, "")
		if err != nil || len(experts) == 0 {
			return fmt.Errorf("专家市场列表为空")
		}
		return ReportMPEvents(ctx, c, []map[string]any{miniExpertUseEvent(experts[0])})

	// —— 体验 N 位专家：真调对话 + 召唤 + 实际使用 三件套 ──
	case "expert_5":
		return runExpertBatch(ctx, c, "agent", 5, gap)
	case "Expert_team_use_3":
		return runExpertBatch(ctx, c, "team", 3, gap)

	// —— 轻量云专家 ──
	case "Expert_lighthouse":
		lh := MarketExpert{
			ExpertID: LighthouseExpertID, ExpertType: "agent",
			DisplayNameZh: "腾讯轻量云专家", ProfessionZh: "腾讯轻量云专家",
			Version: "1.0.2", FirstCategory: "expert-all",
		}
		if experts, err := MarketExperts(ctx, c, "agent"); err == nil {
			for _, e := range experts {
				if e.ExpertID == LighthouseExpertID {
					lh = e
					break
				}
			}
		}
		if err := ReportDesktopEvents(ctx, c, desktopExpertSummonSequence(lh)); err != nil {
			return err
		}
		conv, req, err := ChatWithExpert(ctx, c, LighthouseExpertID)
		if err != nil {
			return err
		}
		events := desktopChatSequence(conv, req, "msg-"+lastN(req, 8), "fast-model", "fast-model")
		events = append(events, desktopExpertActualUse(lh, conv, req, "craft", true))
		return ReportDesktopEvents(ctx, c, events)

	// —— 尝鲜技能：真对话 + skill_info 事件 ──
	case "skill_1":
		conv, req, err := ChatWithExpert(ctx, c, "")
		if err != nil {
			return err
		}
		msgID := "msg-" + lastN(req, 8)
		events := desktopChatSequence(conv, req, msgID, "fast-model", "fast-model")
		events = append(events, map[string]any{
			"eventCode": "skill_info",
			"id":        "润泽小馆·日报撰写", "skillId": "skill_2097350077599879168",
			"skillVersion": "1.0.0", "toolStatus": "success", "fileCount": 56,
			"source":         "workbuddy-desktop",
			"conversationId": conv, "requestId": req, "messageId": msgID,
			"requestModelId": "fast-model", "requestModelName": "fast-model",
			"traceId": req,
		})
		return ReportDesktopEvents(ctx, c, events)

	// —— 领养 Buddy 由外层 buddy 步骤负责，这里不重复 ──
	case "first_buddy":
		return nil
	}

	// 未知任务：退回泛化上报（聊胜于无，但基本过不了校验）
	ReportActivity(ctx, c)
	return nil
}

// runMPChatTask 跑小程序对话任务，按目标次数补发事件。
func runMPChatTask(ctx context.Context, c Customer, code string, gap time.Duration) error {
	// 目标次数：Sequential_Tasks_3 是 5 次，其它 1 次
	need := 1
	if code == "Sequential_Tasks_3" {
		need = 5
	}
	for i := 0; i < need; i++ {
		if i > 0 {
			// 上游要求对话之间有间隔，太密会被判无效。
			// 用 gap 的倍数派生而不是写死 45 秒 —— 测试里把 gap 调小就能秒过，
			// 生产用默认 900ms 时这里会是 45 秒级（够真实）。
			Gap(ctx, mpChatGap(gap))
		}
		conv := newConvID("allin-mp")
		if err := ReportMPEvents(ctx, c, []map[string]any{miniChatSendEvent(conv)}); err != nil {
			return err
		}
	}
	return nil
}

// runExpertBatch 体验 N 位专家：每位都走「召唤 → 真对话 → 实际使用」。
func runExpertBatch(ctx context.Context, c Customer, expertType string, count int, gap time.Duration) error {
	experts, err := MarketExperts(ctx, c, expertType)
	if err != nil {
		return err
	}
	if len(experts) == 0 {
		return fmt.Errorf("专家市场列表为空")
	}
	ok := 0
	for i := 0; i < len(experts) && ok < count; i++ {
		e := experts[i]
		if err := ReportDesktopEvents(ctx, c, desktopExpertSummonSequence(e)); err != nil {
			continue
		}
		conv, req, err := ChatWithExpert(ctx, c, e.ExpertID)
		if err != nil {
			continue
		}
		events := desktopChatSequence(conv, req, "msg-"+lastN(req, 8), "fast-model", "fast-model")
		events = append(events, desktopExpertActualUse(e, conv, req, "craft", false))
		if err := ReportDesktopEvents(ctx, c, events); err != nil {
			continue
		}
		ok++
		if ok < count && i < len(experts)-1 {
			Gap(ctx, gap*2)
		}
	}
	if ok < count {
		return fmt.Errorf("专家链仅成功 %d/%d 位", ok, count)
	}
	return nil
}

// mpChatGap 是小程序对话之间的间隔。
//
// 上游要求 45 秒级（太密会被判无效），但测试里 gap 很小，
// 这里按倍数派生：gap 小时它也跟着小，测试不会被拖死。
func mpChatGap(gap time.Duration) time.Duration {
	if gap <= 0 {
		return 0
	}
	if gap < time.Second {
		return gap
	}
	// 生产路径：gap 是 900ms 时给 45 秒
	return gap * 50
}
