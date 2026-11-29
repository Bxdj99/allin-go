package provider

import "testing"

// 限流可换号。
func TestClassifyRate(t *testing.T) {
	info := ClassifyUpstreamFailure("workbuddy", 429, `{}`, true, false)
	if info.Kind != CatRate {
		t.Errorf("应为 rate，实际 %s", info.Kind)
	}
	if !info.Fallback {
		t.Error("限流应可换号")
	}
	if info.SameCredentialReplay {
		t.Error("限流不该同凭据重发")
	}
}

// 凭据失效可换号。
func TestClassifyAuth(t *testing.T) {
	for _, status := range []int{401, 403} {
		info := ClassifyUpstreamFailure("x", status, `{}`, true, false)
		if info.Kind != CatAuth {
			t.Errorf("%d 应为 auth，实际 %s", status, info.Kind)
		}
		if !info.Fallback {
			t.Errorf("%d 应可换号", status)
		}
	}
}

// 额度耗尽可换号。
func TestClassifyQuota(t *testing.T) {
	cases := []struct {
		status int
		body   string
	}{
		{400, `{"error":"insufficient_quota"}`},
		{400, `{"msg":"insufficient balance"}`},
		{400, `{"msg":"no credit left"}`},
		{402, `{}`},
	}
	for _, c := range cases {
		info := ClassifyUpstreamFailure("x", c.status, c.body, true, false)
		if info.Kind != CatQuota {
			t.Errorf("status=%d body=%s 应为 quota，实际 %s", c.status, c.body, info.Kind)
		}
		if !info.Fallback {
			t.Error("额度耗尽应可换号")
		}
	}
}

// 请求问题不该换号（换号也没用）。
func TestClassifyRequest(t *testing.T) {
	for _, status := range []int{400, 413, 422} {
		info := ClassifyUpstreamFailure("x", status, `{}`, true, false)
		if info.Kind != CatRequest {
			t.Errorf("%d 应为 request，实际 %s", status, info.Kind)
		}
		if info.Fallback {
			t.Errorf("%d 不该换号", status)
		}
	}
}

// 上游过载不该换号。
func TestClassifyOverload(t *testing.T) {
	for _, status := range []int{502, 503} {
		info := ClassifyUpstreamFailure("x", status, `{}`, true, false)
		if info.Kind != CatOverload {
			t.Errorf("%d 应为 overload，实际 %s", status, info.Kind)
		}
		if info.Fallback {
			t.Errorf("%d 不该换号", status)
		}
	}
}

// 关键：网络失败 vs 结果未知。
func TestClassifyNetworkVsUnknown(t *testing.T) {
	// 没发出 + 无响应 → 网络失败
	info := ClassifyUpstreamFailure("x", 0, ``, false, false)
	if info.Kind != CatNetwork {
		t.Errorf("没发出应为 network，实际 %s", info.Kind)
	}
	// 已发出 + 无响应 → 结果未知
	info = ClassifyUpstreamFailure("x", 0, ``, true, false)
	if info.Kind != CatUnknownExecution {
		t.Errorf("已发出应为 unknown_execution，实际 %s", info.Kind)
	}
	if info.SameCredentialReplay {
		t.Error("结果未知绝不能重发")
	}
}

// 业务层拒绝 → 结果未知。
func TestClassifyBusiness(t *testing.T) {
	info := ClassifyUpstreamFailure("x", 200, `{"code":1113}`, true, true)
	if info.Kind != CatUnknownExecution {
		t.Errorf("业务拒绝应为 unknown_execution，实际 %s", info.Kind)
	}
	if info.SameCredentialReplay {
		t.Error("业务拒绝不该重发")
	}
	if info.Code != "1113" {
		t.Errorf("应提取 code 1113，实际 %q", info.Code)
	}
}

// 代理认证失败。
func TestClassifyProxy(t *testing.T) {
	info := ClassifyUpstreamFailure("x", 407, `{}`, true, false)
	if info.Kind != CatProxy {
		t.Errorf("407 应为 proxy，实际 %s", info.Kind)
	}
}

// 小浣熊的账号级吞吐特判。
func TestClassifyRaccoonThroughput(t *testing.T) {
	body := `{"error":{"code":"user_model_rate_limited"}}`
	info := ClassifyUpstreamFailure("raccoon", 429, body, true, false)
	// 注意：小浣熊特判排在配额和 auth 之后，但排在 429 之前
	// 由于 body 含 "rate_limited" 但不含 quota/balance/credit，会走到特判
	if info.Kind != CatAccountThroughput {
		t.Errorf("应为 account_throughput，实际 %s", info.Kind)
	}
	if !info.Fallback {
		t.Error("账号级吞吐应可换号")
	}
	// 其它供应商同样的 code 不算特判
	info2 := ClassifyUpstreamFailure("workbuddy", 429, body, true, false)
	if info2.Kind == CatAccountThroughput {
		t.Error("其它供应商不该走小浣熊特判")
	}
}

// ShouldFallback / ShouldReplaySameCredential。
func TestShouldHelpers(t *testing.T) {
	if ShouldFallback(nil) {
		t.Error("nil 不该换号")
	}
	if ShouldReplaySameCredential(nil) {
		t.Error("nil 不该重发")
	}
	info := &UpstreamFailureInfo{Kind: CatRate, Fallback: true}
	if !ShouldFallback(info) {
		t.Error("应可换号")
	}
	if ShouldReplaySameCredential(info) {
		t.Error("限流不该同凭据重发")
	}
}

// 工具调用完整性：分片补全 name。
func TestToolCompletionFragments(t *testing.T) {
	tr := NewToolCompletionTracker()
	// 第一片只有 id，没有 name
	if !tr.Observe([]any{
		map[string]any{"index": float64(0), "id": "call_1", "function": map[string]any{"arguments": `{"a`}},
	}) {
		t.Fatal("观察应成功")
	}
	// 此时不完整
	if tr.Valid("") {
		t.Error("缺 name 时不该 valid")
	}
	// 第二片补上 name
	if !tr.Observe([]any{
		map[string]any{"index": float64(0), "function": map[string]any{"name": "search", "arguments": `":1}`}},
	}) {
		t.Fatal("观察应成功")
	}
	if !tr.Valid("tool_calls") {
		t.Error("补全 name 后应 valid")
	}
}

// 多个调用都要有 name。
func TestToolCompletionMultiple(t *testing.T) {
	tr := NewToolCompletionTracker()
	tr.Observe([]any{
		map[string]any{"index": float64(0), "function": map[string]any{"name": "a"}},
		map[string]any{"index": float64(1), "function": map[string]any{"name": "b"}},
	})
	if !tr.Valid("tool_calls") {
		t.Error("两个都有 name 应 valid")
	}
	// 有一个缺 name
	tr2 := NewToolCompletionTracker()
	tr2.Observe([]any{
		map[string]any{"index": float64(0), "function": map[string]any{"name": "a"}},
		map[string]any{"index": float64(1), "function": map[string]any{"arguments": `{}`}},
	})
	if tr2.Valid("tool_calls") {
		t.Error("有一个缺 name 不该 valid")
	}
}

// finish=tool_calls 但没有任何调用 → 不完整。
func TestToolCompletionMissingCalls(t *testing.T) {
	tr := NewToolCompletionTracker()
	if tr.Valid("tool_calls") {
		t.Error("finish=tool_calls 但无调用，不该 valid")
	}
	// finish 不是 tool_calls 时，无调用也是 valid
	if !tr.Valid("stop") {
		t.Error("finish=stop 且无调用应 valid")
	}
}

// 形状错误要返回 false。
func TestToolCompletionBadShape(t *testing.T) {
	tr := NewToolCompletionTracker()
	if tr.Observe([]any{"not-an-object"}) {
		t.Error("分片不是对象应返回 false")
	}
}

// MergeIdentity。
func TestMergeIdentity(t *testing.T) {
	if got := MergeIdentity("abc", "abc"); got != "abc" {
		t.Errorf("相同片段不该重复拼接，实际 %q", got)
	}
	if got := MergeIdentity("abc", "def"); got != "abcdef" {
		t.Errorf("不同片段应拼接，实际 %q", got)
	}
	if got := MergeIdentity("", "abc"); got != "abc" {
		t.Errorf("空串拼 abc 应为 abc，实际 %q", got)
	}
}
