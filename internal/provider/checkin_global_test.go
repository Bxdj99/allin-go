package provider

import "testing"

// 国际站（workbuddy-ai）必须被认成「支持签到」。
//
// 2026-12-02 实测：漏了它会让面板报
// 「ineligible 供应商没有已接入的签到接口」，
// 而实际接口是存在的（POST /v2/billing/meter/daily-checkin 返回 code:10001）。
func TestCheckinSupportsWorkBuddyGlobal(t *testing.T) {
	if !SupportsCheckin("workbuddy-ai") {
		t.Fatal("workbuddy-ai 应支持签到 —— 漏了会报「供应商没有已接入的签到接口」")
	}
	if got := CheckinKindOf("workbuddy-ai"); got != "workbuddy-ai" {
		t.Fatalf("CheckinKindOf(workbuddy-ai) = %q", got)
	}
	// 国内站不受影响
	if !SupportsCheckin("workbuddy") {
		t.Fatal("workbuddy 应支持签到")
	}
}

// CheckinKinds 里必须能列出国际站，面板靠它列清单。
func TestCheckinKindsIncludesGlobal(t *testing.T) {
	found := false
	for _, k := range CheckinKinds() {
		if k == "workbuddy-ai" {
			found = true
		}
	}
	if !found {
		t.Fatal("CheckinKinds 里没有 workbuddy-ai，面板列不出这一家")
	}
}
