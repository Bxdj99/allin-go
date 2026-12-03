package doubaowork

import (
	"encoding/json"
	"testing"
)

func parseMap(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	return m
}

// 订阅额度：从 used/total 算剩余
func TestNormalizeSubscription(t *testing.T) {
	summary := parseMap(t, `{
		"window_limit_section": {
			"window_limit_groups": [{
				"feature_group_name": "对话",
				"window_limits": [
					{"window_type": "5h", "used_amount": 30, "total_amount": 100,
					 "end_time": 1800000000}
				]
			}]
		}
	}`)
	a := normalizeAllowance(summary, nil, nil, nil, 1000)
	if len(a.Windows) != 1 {
		t.Fatalf("应有 1 个窗口，实际 %d", len(a.Windows))
	}
	w := a.Windows[0]
	if w.Remaining != 70 || w.Total != 100 || w.Amount != 30 {
		t.Errorf("数值不对: %+v", w)
	}
	if w.RemainingPercent != 70 {
		t.Errorf("百分比应为 70，实际 %v", w.RemainingPercent)
	}
	if w.ResetAt == 0 {
		t.Error("订阅额度应带重置时间")
	}
	if a.Remaining != 70 || a.Total != 100 {
		t.Errorf("汇总不对: remaining=%v total=%v", a.Remaining, a.Total)
	}
}

// 活动赠送：用 runsOutAt 而不是 resetAt
func TestNormalizeIncentive(t *testing.T) {
	summary := parseMap(t, `{
		"incentive_quota_section": {
			"window_limit_groups": [{
				"window_limits": [
					{"used_amount": 10, "total_amount": 50, "end_time": 1800000000}
				]
			}]
		}
	}`)
	a := normalizeAllowance(summary, nil, nil, nil, 1000)
	w := a.Windows[0]
	if w.RunsOutAt == 0 {
		t.Error("活动赠送应带到期时间")
	}
	if w.ResetAt != 0 {
		t.Error("活动赠送不该带重置时间")
	}
	if w.Name != "bonus_1" {
		t.Errorf("name=%v", w.Name)
	}
}

// 营销赠卡计入总额
func TestNormalizeGiftCards(t *testing.T) {
	cards := parseMap(t, `{"cards":[
		{"track_params":{"card_balance":25}},
		{"track_params":{"card_balance":15},"usable_on_current_device":false}
	]}`)
	a := normalizeAllowance(parseMap(t, `{}`), nil, cards, nil, 1000)
	if len(a.Windows) != 2 {
		t.Fatalf("应有 2 张卡，实际 %d", len(a.Windows))
	}
	if a.Remaining != 40 {
		t.Errorf("总额应 40，实际 %v", a.Remaining)
	}
	// 第二张标记 aside
	if !a.Windows[1].Aside {
		t.Error("不可用卡应标 aside")
	}
}

// 段耗尽且有替代 → 标记 aside
func TestNormalizeExhaustedAside(t *testing.T) {
	summary := parseMap(t, `{
		"window_limit_section": {
			"usage_exhausted": true,
			"window_limit_groups": [{"window_limits":[{"used_amount":100,"total_amount":100}]}]
		},
		"incentive_quota_section": {
			"window_limit_groups": [{"window_limits":[{"used_amount":10,"total_amount":50}]}]
		}
	}`)
	a := normalizeAllowance(summary, nil, nil, nil, 1000)
	if len(a.Windows) != 2 {
		t.Fatalf("应有 2 个窗口，实际 %d", len(a.Windows))
	}
	if !a.Windows[0].Aside {
		t.Error("已耗尽的段在有替代时应标 aside")
	}
	if a.Windows[1].Aside {
		t.Error("未耗尽的段不该标 aside")
	}
}

// 只读签到：已签 / 未签
func TestParseCheckinClaimed(t *testing.T) {
	detail := parseMap(t, `{"data":{"tasks":[
		{"campaign_code":"daily_signin","task_status":3,
		 "daily_checkin":{"checked_in_today":true,"continuous_days":7,
		   "reward":{"reward_amount":100}}}
	]}}`)
	ck := parseCheckin(detail)
	if ck == nil || !ck.Found {
		t.Fatal("应找到签到任务")
	}
	if !ck.Claimed {
		t.Error("应已签到")
	}
	if ck.Streak != 7 || ck.Points != 100 {
		t.Errorf("连签/积分不对: %+v", ck)
	}
}

func TestParseCheckinReady(t *testing.T) {
	detail := parseMap(t, `{"data":{"tasks":[
		{"campaign_code":"daily_signin","task_status":2,
		 "daily_checkin":{"checked_in_today":false,"continuous_days":3,
		   "reward":{"reward_amount":50}}}
	]}}`)
	ck := parseCheckin(detail)
	if ck.Claimed {
		t.Error("不该是已签")
	}
	if !ck.Claimable {
		t.Error("task_status=2 应可领")
	}
}

// 没有签到任务
func TestParseCheckinNotFound(t *testing.T) {
	detail := parseMap(t, `{"data":{"tasks":[{"campaign_code":"other"}]}}`)
	ck := parseCheckin(detail)
	if ck == nil || ck.Found {
		t.Errorf("不该找到签到任务: %+v", ck)
	}
}

// campaign_group 嵌套形态
func TestParseCheckinNested(t *testing.T) {
	detail := parseMap(t, `{"data":{"campaign_group":{"tasks":[
		{"campaign_code":"daily_signin","daily_checkin":{"checked_in_today":false}}
	]}}}`)
	ck := parseCheckin(detail)
	if ck == nil || !ck.Found {
		t.Fatal("嵌套形态应能解析")
	}
}

// 签到在 windows 里标 aside（不计入总额度）
func TestNormalizeCheckinAside(t *testing.T) {
	ck := &CheckinStatus{Found: true, Claimed: false, Points: 100}
	a := normalizeAllowance(parseMap(t, `{}`), nil, nil, ck, 1000)
	found := false
	for _, w := range a.Windows {
		if w.Name == "daily_checkin_ready" {
			found = true
			if !w.Aside {
				t.Error("签到项应标 aside")
			}
			if w.Remaining != 100 {
				t.Errorf("未签时剩余应等于积分 100，实际 %v", w.Remaining)
			}
		}
	}
	if !found {
		t.Error("应有 daily_checkin_ready 项")
	}
}

// 时间戳：秒 / 毫秒 / 字符串
func TestEpochMillis(t *testing.T) {
	cases := []struct {
		in   any
		want int64
	}{
		{float64(1800000000), 1800000000000},
		{float64(1800000000000), 1800000000000},
		{"2026-12-03T10:00:00Z", 1796292000000},
	}
	for _, c := range cases {
		got, ok := epochMillis(c.in)
		if !ok {
			t.Errorf("%v 应能解析", c.in)
			continue
		}
		if got != c.want {
			t.Errorf("%v → %d，期望 %d", c.in, got, c.want)
		}
	}
	if _, ok := epochMillis(nil); ok {
		t.Error("nil 不该解析成功")
	}
}

// 兜底：没有窗口数据时取 quota_remaining_amount
func TestNormalizeFallbackRemaining(t *testing.T) {
	a := normalizeAllowance(parseMap(t, `{"quota_remaining_amount":888}`), nil, nil, nil, 1000)
	if a.Remaining != 888 {
		t.Errorf("兜底剩余应 888，实际 %v", a.Remaining)
	}
}

// 套餐名（含赠送标记）
func TestNormalizePlan(t *testing.T) {
	summary := parseMap(t, `{"current_subscription":{"display":{"short_name":"专业版"}}}`)
	overview := parseMap(t, `{"is_membership_gift":true}`)
	a := normalizeAllowance(summary, overview, nil, nil, 1000)
	if a.Plan != "专业版（赠送）" {
		t.Errorf("套餐名不对: %q", a.Plan)
	}
}
