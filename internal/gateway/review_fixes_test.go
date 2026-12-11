package gateway

import (
	"encoding/json"
	"testing"
	"time"

	"allin/internal/config"
)

func TestParseKeyUsageSnapshotSupportsObjectAndLegacyArray(t *testing.T) {
	obj := []byte(`{"savedAt":1,"rows":[{"id":"key-1","usedTokens":123,"usedDaily":45,"dailyDate":"2026-12-10","requests":2,"lastAt":9}]}`)
	rows := parseKeyUsageSnapshot(obj)
	if len(rows) != 1 || rows[0].ID != "key-1" || rows[0].UsedTokens != 123 || rows[0].UsedDaily != 45 {
		t.Fatalf("对象格式恢复失败: %#v", rows)
	}
	arr := []byte(`[{"id":"key-2","usedTokens":7}]`)
	rows = parseKeyUsageSnapshot(arr)
	if len(rows) != 1 || rows[0].ID != "key-2" || rows[0].UsedTokens != 7 {
		t.Fatalf("旧数组格式恢复失败: %#v", rows)
	}
	if rows := parseKeyUsageSnapshot([]byte(`not-json`)); rows != nil {
		t.Fatalf("坏 JSON 应返回 nil，实际 %#v", rows)
	}
}

func TestAdminAuthorizedSeparatesClientKeys(t *testing.T) {
	// 配了主口令：只有主口令能进管理面。
	cfg := &config.Config{Server: config.Server{AuthKey: "primary"}}
	if !adminAuthorized(cfg, "primary", "10.0.0.2") {
		t.Fatal("主口令应允许管理访问")
	}
	if adminAuthorized(cfg, "client-key", "10.0.0.2") {
		t.Fatal("客户端 Key 不应允许管理访问")
	}

	// 只有客户端 Key、没有主口令：本机回环仍可管理，远端不行。
	cfg = &config.Config{Server: config.Server{}, APIKeys: []*config.APIKey{{ID: "k", Key: "client-key"}}}
	if !adminAuthorized(cfg, "", "127.0.0.1") {
		t.Fatal("本机回环应允许管理访问")
	}
	if !adminAuthorized(cfg, "", "::1") {
		t.Fatal("IPv6 回环应允许管理访问")
	}
	if adminAuthorized(cfg, "", "10.0.0.2") {
		t.Fatal("远端无主口令时不应允许管理访问")
	}
	if adminAuthorized(cfg, "client-key", "10.0.0.2") {
		t.Fatal("远端客户端 Key 不应允许管理访问")
	}

	// 什么口令都没配：保持本机开放行为。
	cfg = &config.Config{}
	if !adminAuthorized(cfg, "", "10.0.0.2") {
		t.Fatal("未配置任何口令时应保持开放")
	}
}

func TestOpenAICompletionFrameKeepsFinishReason(t *testing.T) {
	raw := []byte(`{"choices":[{"message":{"content":"","tool_calls":[{"id":"c1","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`)
	frame, msg := openAICompletionFrame(raw)
	if msg != "" || len(frame) == 0 {
		t.Fatalf("解析失败: msg=%q frame=%q", msg, frame)
	}
	var obj struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(frame, &obj); err != nil {
		t.Fatal(err)
	}
	if len(obj.Choices) != 1 || obj.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish_reason 被改写: %s", frame)
	}
}

func TestUsageCtxAttemptFailureDoesNotBlockLaterSuccess(t *testing.T) {
	uc := newUsageCtx("workbuddy/deepseek-v4.1-flash")
	uc.noteAttemptFailure("workbuddy", "deepseek-v4.1-flash", 500)
	if uc.done {
		t.Fatal("尝试失败不应提前封账")
	}
	uc.record("workbuddy", "deepseek-v4.1-flash", true, usageTokens{In: 10, Out: 5, hasUsage: true})
	if !uc.done {
		t.Fatal("最终成功应封账")
	}
}

func TestPricingOverrideDoesNotMutateBuiltin(t *testing.T) {
	defer setPricingOverride("")
	raw := `{"versions":[{"effective_from":"2026-09-01","models":{"deepseek-flash":{"output":{"peak":999,"off_peak":999}}}}]}`
	setPricingOverride(raw)
	_ = mergedPricing()
	setPricingOverride("")
	got := builtinPricing.Versions[0].Models["deepseek-flash"].Output
	if got.Peak == nil || *got.Peak != 8.0 || got.OffPeak == nil || *got.OffPeak != 4.0 {
		t.Fatalf("内置表被覆盖污染: %#v", got)
	}
}

func TestPricingNewVersionInheritsOtherModels(t *testing.T) {
	defer setPricingOverride("")
	raw := `{"versions":[{"effective_from":"2026-12-01","models":{"deepseek-flash":{"output":{"peak":9,"off_peak":5}}}}]}`
	setPricingOverride(raw)
	ts := time.Date(2026, 12, 2, 2, 0, 0, 0, cst) // 北京时间空闲档
	if _, ok := estimateCostYuan("deepseek-v4-pro", 10, 10, 0, false, ts); !ok {
		t.Fatal("新版本只改 Flash 时，Pro 不应变成未计价")
	}
	if _, ok := estimateCostYuan("deepseek-flash", 10, 10, 0, false, ts); !ok {
		t.Fatal("新版本只改输出价时，Flash 仍应继承输入价")
	}
}

func TestPricingAliasOverrideApplies(t *testing.T) {
	defer setPricingOverride("")
	raw := `{"versions":[{"effective_from":"2026-09-01","models":{"deepseek-v4.1-flash":{"output":{"peak":99,"off_peak":99}}}}]}`
	setPricingOverride(raw)
	ts := time.Date(2026, 12, 2, 2, 0, 0, 0, cst)
	cost, ok := estimateCostYuan("deepseek-v4.1-flash", 0, 1_000_000, 0, false, ts)
	if !ok || cost != 99 {
		t.Fatalf("别名键覆盖未生效: cost=%v ok=%v", cost, ok)
	}
}

func TestLedgerUnpricedCountsOnlyTokenBearingEvents(t *testing.T) {
	var a ledgerAgg
	a.add(usageEvent{OK: false}) // 没有 token 的失败不算未计价
	a.add(usageEvent{OK: true, In: 10, Out: 5, CostKnown: false})
	a.add(usageEvent{OK: true, In: 10, Out: 5, CostKnown: true})
	if got := aggUnpriced(&a); got != 1 {
		t.Fatalf("未计价数应按事件算，实际 %d", got)
	}
}

func TestUsageTokensHasUsageInfo(t *testing.T) {
	if (usageTokens{}).HasUsageInfo() {
		t.Fatal("空 usage 不应被视为已上报")
	}
	u := usageFromEvent([]byte(`{"usage":{"prompt_tokens":3,"completion_tokens":4}}`))
	if !u.HasUsageInfo() {
		t.Fatal("带 usage 的帧应标记为已上报")
	}
}

func TestNativeThinkingDetection(t *testing.T) {
	if !hasNativeThinking([]byte(`{"thinking":{"type":"adaptive","display":"updates"}}`)) {
		t.Fatal("adaptive 应识别为原生思考")
	}
	if !hasNativeThinking([]byte(`{"output_config":{"effort":"max"}}`)) {
		t.Fatal("output_config.effort 应识别为原生思考")
	}
	if hasNativeThinking([]byte(`{"messages":[]}`)) {
		t.Fatal("空请求不应识别为原生思考")
	}
	cfg := &config.Config{}
	if effortOverrideExplicit(cfg, "") {
		t.Fatal("跟随请求不应算显式覆盖")
	}
	if !effortOverrideExplicit(cfg, "high") {
		t.Fatal("模型后缀应算显式覆盖")
	}
	cfg.Reasoning = config.ReasoningConfig{Mode: "force", Effort: "max"}
	if !effortOverrideExplicit(cfg, "") {
		t.Fatal("force 模式应算显式覆盖")
	}
}
