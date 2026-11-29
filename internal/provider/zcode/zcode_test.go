package zcode

import (
	"testing"
)

// personalProject 要优先挑「默认机构 + 默认项目」，并跳过 projectType=2。
func TestPersonalProject(t *testing.T) {
	info := map[string]any{
		"organizations": []any{
			map[string]any{
				"organizationId":   "org-other",
				"organizationName": "别的机构",
				"projects": []any{
					map[string]any{"projectId": "p1", "projectName": "项目一"},
				},
			},
			map[string]any{
				"organizationId":   "org-default",
				"organizationName": "默认机构",
				"projects": []any{
					map[string]any{"projectId": "p-skip", "projectName": "跳过", "projectType": "2"},
					map[string]any{"projectId": "p-default", "projectName": "默认项目"},
				},
			},
		},
	}
	org, project := personalProject(info)
	if org != "org-default" {
		t.Errorf("应选默认机构，实际 %s", org)
	}
	if project != "p-default" {
		t.Errorf("应选默认项目，实际 %s", project)
	}
}

// 没有默认机构时退回第一个候选。
func TestPersonalProjectFallback(t *testing.T) {
	info := map[string]any{
		"organizations": []any{
			map[string]any{
				"organizationId":   "org-a",
				"organizationName": "机构A",
				"projects": []any{
					map[string]any{"projectId": "pa", "projectName": "项目A"},
				},
			},
		},
	}
	org, project := personalProject(info)
	if org != "org-a" || project != "pa" {
		t.Errorf("应退回 org-a/pa，实际 %s/%s", org, project)
	}
}

// 全被 projectType=2 排除时返回空。
func TestPersonalProjectAllSkipped(t *testing.T) {
	info := map[string]any{
		"organizations": []any{
			map[string]any{
				"organizationId": "org-a",
				"projects": []any{
					map[string]any{"projectId": "p1", "projectType": "2"},
				},
			},
		},
	}
	org, project := personalProject(info)
	if org != "" || project != "" {
		t.Errorf("应返回空，实际 %s/%s", org, project)
	}
}

// setQueryParam 必须替换同名参数而不是追加。
//
// 这是上游踩过的坑：原 authorize_url 已带 redirect_uri，追加会变成两个，
// 页面只认第一个。
func TestSetQueryParamReplaces(t *testing.T) {
	in := "https://zcode.z.ai/app/oauth/login?redirect_uri=old&other=1"
	out := setQueryParam(in, "redirect_uri", "new")
	if n := countSubstring(out, "redirect_uri="); n != 1 {
		t.Errorf("redirect_uri 应只出现一次，实际 %d 次：%s", n, out)
	}
	if !containsSubstring(out, "redirect_uri=new") {
		t.Errorf("应替换成 new，实际 %s", out)
	}
	if !containsSubstring(out, "other=1") {
		t.Errorf("其它参数应保留，实际 %s", out)
	}
}

// needsCaptcha 的三态：不需要 / 需要 / 读不懂。
func TestNeedsCaptcha(t *testing.T) {
	// 没有 captcha 字段
	if need, unknown := needsCaptcha(map[string]any{"configs": map[string]any{}}); need || unknown {
		t.Errorf("无 captcha 字段应判不需要，实际 need=%v unknown=%v", need, unknown)
	}
	// captcha 是 null
	if need, unknown := needsCaptcha(map[string]any{"configs": map[string]any{"captcha": nil}}); need || unknown {
		t.Errorf("null 应判不需要，实际 need=%v unknown=%v", need, unknown)
	}
	// enabled=true
	need, unknown := needsCaptcha(map[string]any{
		"configs": map[string]any{"captcha": map[string]any{"enabled": true}},
	})
	if !need || unknown {
		t.Errorf("enabled=true 应判需要，实际 need=%v unknown=%v", need, unknown)
	}
	// enabled=false
	need, unknown = needsCaptcha(map[string]any{
		"configs": map[string]any{"captcha": map[string]any{"enabled": false}},
	})
	if need || unknown {
		t.Errorf("enabled=false 应判不需要，实际 need=%v unknown=%v", need, unknown)
	}
	// captcha 不是对象 → 读不懂
	need, unknown = needsCaptcha(map[string]any{
		"configs": map[string]any{"captcha": "yes"},
	})
	if need || !unknown {
		t.Errorf("非对象应判读不懂，实际 need=%v unknown=%v", need, unknown)
	}
}

// planLive 的三种情况：未开始 / 已结束 / 非 active。
func TestPlanLive(t *testing.T) {
	now := int64(1000)
	if !planLive(map[string]any{"status": "active"}, now) {
		t.Error("无时间约束的 active 计划应活着")
	}
	if planLive(map[string]any{"status": "active", "starts_at": float64(2000)}, now) {
		t.Error("未开始的计划不该算活")
	}
	if planLive(map[string]any{"status": "active", "ends_at": float64(500)}, now) {
		t.Error("已结束的计划不该算活")
	}
	if planLive(map[string]any{"status": "expired"}, now) {
		t.Error("非 active 不该算活")
	}
}

// samePlan 优先比 user_plan_id，其次 plan_id。
func TestSamePlan(t *testing.T) {
	b := map[string]any{"user_plan_id": float64(1), "plan_id": float64(9)}
	p := map[string]any{"user_plan_id": float64(1), "plan_id": float64(8)}
	if !samePlan(b, p) {
		t.Error("user_plan_id 相同应判同一计划（优先于 plan_id）")
	}
	b2 := map[string]any{"plan_id": float64(9)}
	p2 := map[string]any{"plan_id": float64(9)}
	if !samePlan(b2, p2) {
		t.Error("plan_id 相同应判同一计划")
	}
	if samePlan(map[string]any{"plan_id": float64(1)}, map[string]any{"plan_id": float64(2)}) {
		t.Error("都不同不该判同一计划")
	}
}

// collectClaimActions 要能深层找到 claim_zcode_plan。
func TestCollectClaimActions(t *testing.T) {
	delivery := map[string]any{
		"cards": []any{
			map[string]any{
				"buttons": []any{
					map[string]any{
						"type": "claim_zcode_plan",
						"args": map[string]any{"plan_id": "plan-abc"},
					},
				},
			},
		},
	}
	var ids []string
	collectClaimActions(delivery, 0, &ids)
	if len(ids) != 1 || ids[0] != "plan-abc" {
		t.Errorf("应找到 plan-abc，实际 %v", ids)
	}
}

// collectPlanNames 要能找到 zcode_plan.name 与 ends_at。
func TestCollectPlanNames(t *testing.T) {
	delivery := map[string]any{
		"zcode_plan": map[string]any{"name": "Start Plan", "ends_at": float64(1795943000)},
	}
	var names []string
	var ends []int64
	collectPlanNames(delivery, 0, &names, &ends)
	if len(names) != 1 || names[0] != "Start Plan" {
		t.Errorf("应找到 Start Plan，实际 %v", names)
	}
	if len(ends) != 1 || ends[0] != 1795943000 {
		t.Errorf("ends_at 应被记录，实际 %v", ends)
	}
}

// marketingHeaders 三个头都不能少。
func TestMarketingHeaders(t *testing.T) {
	h := marketingHeaders()
	for _, k := range []string{"X-ZCode-App-Version", "X-Platform", "X-Client-Language"} {
		if h[k] == "" {
			t.Errorf("%s 不能为空", k)
		}
	}
	if h["X-ZCode-App-Version"] != AppVersion {
		t.Errorf("版本应是 %s，实际 %s", AppVersion, h["X-ZCode-App-Version"])
	}
}

func countSubstring(s, sub string) int {
	n := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			n++
		}
	}
	return n
}

func containsSubstring(s, sub string) bool { return countSubstring(s, sub) > 0 }
