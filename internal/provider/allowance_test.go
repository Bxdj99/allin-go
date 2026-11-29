package provider

import (
	"encoding/json"
	"net/http"
	"testing"
)

// 这些用例的输入形状全部照抄上游 ProviderAllowance.java 处理的真实响应，
// 目的是锁住「读不到就 nil，绝不当 0」这条铁律。

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("测试数据本身不合法: %v", err)
	}
	return m
}

// Codex：used_percent 要换算成剩余百分比。
func TestAllowanceCodex(t *testing.T) {
	raw := decode(t, `{"rate_limit":{"primary_window":{"used_percent":25,"reset_at":1795943000},"secondary_window":{"used_percent":60}}}`)
	al := allowanceFromCodex(raw, 1795941838)
	if al == nil {
		t.Fatal("应能解析")
	}
	if len(al.Windows) != 2 {
		t.Fatalf("应有 2 个窗口，实际 %d", len(al.Windows))
	}
	if got := *al.Windows[0].RemainingPercent; got != 75 {
		t.Errorf("primary 剩余应为 75，实际 %v", got)
	}
	if got := *al.Windows[1].RemainingPercent; got != 40 {
		t.Errorf("secondary 剩余应为 40，实际 %v", got)
	}
}

// Codex：空 rate_limit 必须返回 nil，不能造一个「0 额度」。
func TestAllowanceCodexEmptyIsNil(t *testing.T) {
	if al := allowanceFromCodex(decode(t, `{}`), 1); al != nil {
		t.Errorf("读不到时应返回 nil，实际 %+v", al)
	}
}

// Cline：balanceUSD 是美元，limits 的 percentUsed 换算成剩余。
func TestAllowanceCline(t *testing.T) {
	raw := decode(t, `{"balanceUSD":12.5,"limits":[{"type":"daily","percentUsed":30,"resetsAt":"2026-12-01T00:00:00Z"}]}`)
	al := allowanceFromCline(raw, 1)
	if al == nil {
		t.Fatal("应能解析")
	}
	if al.Unit != "USD" {
		t.Errorf("有美元余额时单位应为 USD，实际 %s", al.Unit)
	}
	if al.Remaining == nil || *al.Remaining != 12.5 {
		t.Errorf("余额应为 12.5，实际 %v", al.Remaining)
	}
	if len(al.Windows) != 1 || *al.Windows[0].RemainingPercent != 70 {
		t.Errorf("daily 剩余应为 70%%，实际 %+v", al.Windows)
	}
}

// Copilot：unlimited + has_quota=false 是「用尽」，要记 0。
//
// 这是上游注释里点名的坑：GitHub 对已花光的池仍标 unlimited。
func TestAllowanceCopilotUnlimitedButExhausted(t *testing.T) {
	raw := decode(t, `{"quota_snapshots":{"premium_interactions":{"unlimited":true,"has_quota":false,"quota_reset_at":1795943000}}}`)
	al := allowanceFromCopilot(raw, 1)
	if al == nil {
		t.Fatal("应能解析")
	}
	if len(al.Windows) != 1 {
		t.Fatalf("应有 1 个窗口，实际 %d", len(al.Windows))
	}
	if got := *al.Windows[0].RemainingPercent; got != 0 {
		t.Errorf("unlimited 但 has_quota=false 应记 0，实际 %v", got)
	}
}

// Copilot：普通 unlimited 没有可陈述份额，必须跳过（不能编数）。
func TestAllowanceCopilotUnlimitedSkipped(t *testing.T) {
	raw := decode(t, `{"quota_snapshots":{"chat":{"unlimited":true}}}`)
	if al := allowanceFromCopilot(raw, 1); al != nil {
		t.Errorf("无可陈述份额时应返回 nil，实际 %+v", al)
	}
}

// Copilot：用计数而非百分比（计数更精确）。
func TestAllowanceCopilotPrefersCounts(t *testing.T) {
	raw := decode(t, `{"quota_snapshots":{"premium_interactions":{"entitlement":300,"quota_remaining":90,"percent_remaining":99}}}`)
	al := allowanceFromCopilot(raw, 1)
	if al == nil {
		t.Fatal("应能解析")
	}
	if got := *al.Windows[0].RemainingPercent; got != 30 {
		t.Errorf("应按 90/300=30%% 而不是 percent_remaining=99，实际 %v", got)
	}
	if al.Remaining == nil || *al.Remaining != 90 {
		t.Errorf("账号级余额应为 90，实际 %v", al.Remaining)
	}
}

// Qoder：三个池求和，并生成 Total credits 汇总窗口。
func TestAllowanceQoder(t *testing.T) {
	raw := decode(t, `{"displayMode":"qoder","qoderUsage":{
		"userQuota":{"total":100,"used":40},
		"addOnQuota":{"total":50,"remaining":20},
		"orgResourcePackage":{"total":0}}}`)
	al := allowanceFromQoder(raw, 1)
	if al == nil {
		t.Fatal("应能解析")
	}
	if al.Remaining == nil || *al.Remaining != 80 {
		t.Errorf("总量应为 60+20+0=80，实际 %v", al.Remaining)
	}
	// 第一个是 Total credits，后面 3 个池是 aside
	if len(al.Windows) != 4 {
		t.Fatalf("应有 4 个窗口（1 汇总 + 3 池），实际 %d", len(al.Windows))
	}
	if al.Windows[0].Name != "Total credits" {
		t.Errorf("第一个应是汇总窗口，实际 %s", al.Windows[0].Name)
	}
	for _, w := range al.Windows[1:] {
		if !w.Aside {
			t.Errorf("池窗口 %s 应标记 aside", w.Name)
		}
	}
}

// Qoder：unit 不是 credits 时整份作废（顺序池只读一部分会算错）。
func TestAllowanceQoderWrongUnitIsNil(t *testing.T) {
	raw := decode(t, `{"displayMode":"qoder","qoderUsage":{"userQuota":{"unit":"tokens","total":100,"used":40}}}`)
	if al := allowanceFromQoder(raw, 1); al != nil {
		t.Errorf("单位不符时应返回 nil，实际 %+v", al)
	}
}

// Qoder：缺 used/remaining 时不能猜。
func TestAllowanceQoderMissingUsageIsNil(t *testing.T) {
	raw := decode(t, `{"displayMode":"qoder","qoderUsage":{"userQuota":{"total":100}}}`)
	if al := allowanceFromQoder(raw, 1); al != nil {
		t.Errorf("缺用量时应返回 nil，实际 %+v", al)
	}
}

// MiniMax：general 是账号级，status 2 = 用尽 → 0。
func TestAllowanceMiniMaxGeneral(t *testing.T) {
	raw := decode(t, `{"model_remains":[{"model_name":"general","current_interval_status":2,"current_interval_remaining_percent":88,"current_interval_end_time":1795943000}]}`)
	al := allowanceFromMiniMax(raw, 1)
	if al == nil {
		t.Fatal("应能解析")
	}
	if len(al.Windows) != 1 {
		t.Fatalf("应有 1 个窗口，实际 %d", len(al.Windows))
	}
	if got := *al.Windows[0].RemainingPercent; got != 0 {
		t.Errorf("status=2 表示用尽，应记 0（忽略 remaining_percent 88），实际 %v", got)
	}
}

// MiniMax：base_resp.status_code != 0 时整份作废。
func TestAllowanceMiniMaxBadStatus(t *testing.T) {
	raw := decode(t, `{"base_resp":{"status_code":1004},"model_remains":[{"model_name":"general","current_interval_remaining_percent":50}]}`)
	if al := allowanceFromMiniMax(raw, 1); al != nil {
		t.Errorf("上游报错时应返回 nil，实际 %+v", al)
	}
}

// MiniMax：非 general 的模型单独成池。
func TestAllowanceMiniMaxModelPool(t *testing.T) {
	raw := decode(t, `{"model_remains":[{"model_name":"general","current_interval_remaining_percent":80},{"model_name":"minimax-m2","current_interval_remaining_percent":45,"current_interval_used_count":55,"current_interval_total_count":100}]}`)
	al := allowanceFromMiniMax(raw, 1)
	if al == nil {
		t.Fatal("应能解析")
	}
	if len(al.ModelPools) != 1 {
		t.Fatalf("应有 1 个模型池，实际 %d", len(al.ModelPools))
	}
	if al.ModelPools[0].Name != "minimax-m2" {
		t.Errorf("池名应为 minimax-m2，实际 %s", al.ModelPools[0].Name)
	}
	if al.ModelPools[0].Windows[0].Remaining == nil || *al.ModelPools[0].Windows[0].Remaining != 45 {
		t.Errorf("剩余计数应为 45，实际 %v", al.ModelPools[0].Windows[0].Remaining)
	}
}

// CatPaw：credit 字段直接就是余额。
func TestAllowanceCatPaw(t *testing.T) {
	al := allowanceFromCatPaw(decode(t, `{"credit":1234.5}`), 1)
	if al == nil || al.Remaining == nil || *al.Remaining != 1234.5 {
		t.Fatalf("应读出 1234.5，实际 %+v", al)
	}
	if al.Unit != "credits" {
		t.Errorf("单位应为 credits，实际 %s", al.Unit)
	}
}

// CatPaw：带 error 时返回 nil。
func TestAllowanceCatPawError(t *testing.T) {
	if al := allowanceFromCatPaw(decode(t, `{"error":"signIn expired"}`), 1); al != nil {
		t.Errorf("有 error 时应返回 nil，实际 %+v", al)
	}
}

// BestRemaining / PercentOnly 的语义。
func TestAllowanceBestRemaining(t *testing.T) {
	al := newAllowance("credits", 1)
	al.Remaining = f64(500)
	if v, ok := al.BestRemaining(); !ok || v != 500 {
		t.Errorf("应取账号级 500，实际 %v/%v", v, ok)
	}
	if al.PercentOnly() {
		t.Error("有绝对余额时不应判为仅百分比")
	}

	onlyPct := newAllowance("percent", 1)
	onlyPct.Windows = append(onlyPct.Windows, AllowanceWindow{Name: "w", RemainingPercent: f64(40)})
	if !onlyPct.PercentOnly() {
		t.Error("只有百分比时应判为仅百分比")
	}
	if v, ok := onlyPct.BestRemaining(); !ok || v != 40 {
		t.Errorf("应退回百分比 40，实际 %v/%v", v, ok)
	}
}

// 空快照必须 IsEmpty。
func TestAllowanceIsEmpty(t *testing.T) {
	if !(*Allowance)(nil).IsEmpty() {
		t.Error("nil 应判为空")
	}
	if !newAllowance("credits", 1).IsEmpty() {
		t.Error("新建空快照应判为空")
	}
	al := newAllowance("credits", 1)
	al.Remaining = f64(0)
	if al.IsEmpty() {
		t.Error("余额 0 是有效读数，不该判为空")
	}
}

// SupportsAllowance / SupportsCheckin 的覆盖面。
func TestAllowanceCapabilities(t *testing.T) {
	for _, k := range []string{KindWorkBuddy, KindCodex, KindCline, KindCopilot,
		KindCatPaw, KindQoder, KindRaccoon, KindMiniMax, KindLoomy, KindTrae} {
		if !SupportsAllowance(k) {
			t.Errorf("%s 应支持额度查询", k)
		}
	}
	if SupportsAllowance("wenxin") {
		t.Error("wenxin 不该声称支持额度查询")
	}
	for _, k := range []string{"workbuddy", "minimax-code", "raccoon", "loomy", "trae-cn", "zcode", "qoder_cn"} {
		if !SupportsCheckin(k) {
			t.Errorf("%s 应支持签到", k)
		}
	}
	if SupportsCheckin("codex") {
		t.Error("codex 没有签到接口")
	}
}

// 额度查询必须用带内置 CA 的 Transport。
//
// 回归：静态二进制在 Android 上找不到系统根证书（证书在
// /system/etc/security/cacerts，Go 只认 /etc/ssl/certs），
// 用默认 Transport 会全员 x509: certificate signed by unknown authority。
func TestAllowanceTransportUsesBuiltinCA(t *testing.T) {
	ensureAllowanceTransport()
	tr, ok := allowanceHTTP.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatal("额度查询必须挂共享 Transport，不能留默认 Transport")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs == nil {
		t.Fatal("Transport 必须带内置 CA 池，否则 Android 上全员 x509 失败")
	}
}

// Trae：credits_limit = -1 表示无限。
func TestAllowanceTraeUnlimited(t *testing.T) {
	raw := decode(t, `{"user_entitlement_pack_list":[
		{"entitlement_base_info":{"quota":{"credits_limit":-1}}}]}`)
	al := allowanceFromTrae(raw, 1)
	if al == nil {
		t.Fatal("应能解析")
	}
	if len(al.Windows) != 1 || al.Windows[0].Remaining != nil {
		t.Errorf("无限额度不该给出剩余数，实际 %+v", al.Windows)
	}
}

// Trae：多个包的额度求和，已用求和，剩余 = limit - used。
func TestAllowanceTraeSum(t *testing.T) {
	raw := decode(t, `{"user_entitlement_pack_list":[
		{"entitlement_base_info":{"quota":{"credits_limit":100},"end_time":1795943000000},"usage":{"credits_amount":30}},
		{"entitlement_base_info":{"quota":{"credits_limit":50}},"usage":{"credits_amount":10}}]}`)
	al := allowanceFromTrae(raw, 1)
	if al == nil {
		t.Fatal("应能解析")
	}
	if al.Remaining == nil || *al.Remaining != 110 {
		t.Errorf("剩余应为 150-40=110，实际 %v", al.Remaining)
	}
	if al.Windows[0].Total == nil || *al.Windows[0].Total != 150 {
		t.Errorf("总额应为 150，实际 %v", al.Windows[0].Total)
	}
	if al.Windows[0].ResetAt == nil {
		t.Error("应带到期时间")
	}
}

// Trae：全是功能包（没有 credits_limit）→ 未知，不是 0。
func TestAllowanceTraeNoCreditPacks(t *testing.T) {
	raw := decode(t, `{"user_entitlement_pack_list":[{"entitlement_base_info":{"quota":{}}}]}`)
	if al := allowanceFromTrae(raw, 1); al != nil {
		t.Errorf("没有额度字段时应返回 nil，实际 %+v", al)
	}
}

// 供应商 id 带后缀时也要能识别。
//
// 回归：配置里 Trae 的 id 是 "trae-cn"（不是 KindTrae 的 "trae"），
// 之前 SupportsAllowance/FetchAllowance 都只认 "trae"，
// 导致面板显示「该供应商不支持额度查询」。
func TestAllowanceProviderIDAliases(t *testing.T) {
	if !SupportsAllowance("trae-cn") {
		t.Error("trae-cn 应支持额度查询")
	}
	if !SupportsAllowance("trae") {
		t.Error("trae 应支持额度查询")
	}
	if !SupportsCheckin("trae-cn") {
		t.Error("trae-cn 应支持签到")
	}
}

// 吞吐窗口不是会过期的积分，expiry 策略下不能拿它当「快作废」的依据。
//
// 回归：MiniMax 的 interval、Codex 的 primary_window 到期只是重置，
// 剩余额度不会作废。把这类窗口当成「快过期」会导致刚重置的号被优先打爆。
func TestIsThroughputWindow(t *testing.T) {
	throughput := []string{"interval", "primary_window", "five_hour", "five_hours", "one_hour"}
	for _, n := range throughput {
		if !isThroughputWindow(n) {
			t.Errorf("%s 应判为吞吐窗口", n)
		}
	}
	credits := []string{"credits", "weekly", "secondary_window", "premium_interactions", "daily", "Total credits"}
	for _, n := range credits {
		if isThroughputWindow(n) {
			t.Errorf("%s 不该判为吞吐窗口", n)
		}
	}
}

// firstExpiringReset 要跳过吞吐窗口，只取会作废的那个。
func TestFirstExpiringResetSkipsThroughput(t *testing.T) {
	al := newAllowance("credits", 1)
	// 吞吐窗口排前面，且时间更早
	al.Windows = append(al.Windows,
		AllowanceWindow{Name: "interval", ResetAt: int64(1000)},
		AllowanceWindow{Name: "credits", ResetAt: int64(2000)},
	)
	st := &acctState{allowance: al}
	got := firstExpiringReset(st)
	if got.IsZero() {
		t.Fatal("应取到 credits 窗口的重置时间")
	}
	// 1000 会被解析成 time.Unix(1000,0)
	if got.Unix() != 2000 {
		t.Errorf("应跳过 interval 取 credits(2000)，实际 %v", got.Unix())
	}
}

// 只有吞吐窗口时返回零值（表示不会作废）。
func TestFirstExpiringResetOnlyThroughput(t *testing.T) {
	al := newAllowance("percent", 1)
	al.Windows = append(al.Windows, AllowanceWindow{Name: "interval", ResetAt: int64(1000)})
	st := &acctState{allowance: al}
	if got := firstExpiringReset(st); !got.IsZero() {
		t.Errorf("只有吞吐窗口时应返回零值，实际 %v", got)
	}
}
