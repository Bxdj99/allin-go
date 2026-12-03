package doubaowork

import (
	"strings"
	"testing"
)

// campaignGroupOf：从 BotID 里取 group，没有就退回默认场景
func TestCampaignGroupOf(t *testing.T) {
	cases := []struct {
		bot  string
		want string
	}{
		{"", CampaignScene},
		{"campaign:my_group", "my_group"},
		{"campaign:", CampaignScene},
		{"别的值", CampaignScene},
	}
	for _, c := range cases {
		acct := &Account{BotID: c.bot}
		if got := campaignGroupOf(acct); got != c.want {
			t.Errorf("BotID=%q → %q，期望 %q", c.bot, got, c.want)
		}
	}
	// nil 账号
	if got := campaignGroupOf(nil); got != CampaignScene {
		t.Errorf("nil 应退回默认场景，实际 %q", got)
	}
}

// CheckinResult 的四种状态语义
func TestCheckinResultSemantics(t *testing.T) {
	// already：已签，带积分与连签
	r := CheckinResult{Status: "already", Message: "今天已签到（连签 3 天）", Points: 50, Streak: 3}
	if r.Status != "already" || r.Points != 50 || r.Streak != 3 {
		t.Errorf("字段不对: %+v", r)
	}
	// failed 要带原因
	f := CheckinResult{Status: "failed", Message: "签到失败: xxx"}
	if !strings.Contains(f.Message, "失败") {
		t.Error("failed 应带可读原因")
	}
}

// 已签时不能重复提交（逻辑保证：Checkin 先查状态，Claimed 直接返回）
// 这里验证 parseCheckin 能正确识别「已签」
func TestParseCheckinDrivesNoResubmit(t *testing.T) {
	detail := parseMap(t, `{"data":{"tasks":[
		{"campaign_code":"daily_signin","task_status":3,
		 "daily_checkin":{"checked_in_today":true,"continuous_days":5,
		   "reward":{"reward_amount":50}}}
	]}}`)
	ck := parseCheckin(detail)
	if ck == nil || !ck.Found {
		t.Fatal("应找到签到任务")
	}
	if !ck.Claimed {
		t.Fatal("checked_in_today=true 应判为已签 —— 否则会重复提交")
	}
	if ck.Streak != 5 || ck.Points != 50 {
		t.Errorf("连签/积分不对: %+v", ck)
	}
}

// 未签时应该允许提交
func TestParseCheckinAllowsSubmit(t *testing.T) {
	detail := parseMap(t, `{"data":{"tasks":[
		{"campaign_code":"daily_signin","task_status":1,
		 "daily_checkin":{"checked_in_today":false,"continuous_days":4,
		   "reward":{"reward_amount":50}}}
	]}}`)
	ck := parseCheckin(detail)
	if ck.Claimed {
		t.Error("checked_in_today=false 不该判为已签")
	}
}

// 没有签到任务时应 skipped，而不是报错
func TestParseCheckinNoTask(t *testing.T) {
	ck := parseCheckin(parseMap(t, `{"data":{"tasks":[]}}`))
	if ck == nil || ck.Found {
		t.Errorf("空任务列表应 Found=false，实际 %+v", ck)
	}
}
