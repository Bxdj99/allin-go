package trae

import "testing"

func reading(in, out, cache int64, credits float64, hasCred bool) *Reading {
	return &Reading{Input: in, Output: out, Cache: cache, Credits: credits, HasCred: hasCred}
}

// 首轮：没有基线时，账单全量就是本轮用量；补上缓存与积分。
func TestSettlementFirstTurn(t *testing.T) {
	s := NewSettlement()
	turn := s.Begin("acct:sess1")
	defer turn.Close()

	usage := map[string]any{
		"prompt_tokens":        int64(100),
		"completion_tokens":    int64(20),
		"magpie_cache_unknown": true,
	}
	out := turn.Finish(usage, func() *Reading {
		return reading(100, 20, 60, 1.5, true)
	})
	details, ok := out["prompt_tokens_details"].(map[string]any)
	if !ok {
		t.Fatalf("应补上缓存明细，实际 %v", out)
	}
	if details["cached_tokens"] != int64(60) {
		t.Errorf("cached_tokens=60，实际 %v", details["cached_tokens"])
	}
	if out["credits"] != 1.5 {
		t.Errorf("credits=1.5，实际 %v", out["credits"])
	}
	if _, has := out["magpie_cache_unknown"]; has {
		t.Error("补上缓存后应删掉 unknown 标记")
	}
}

// 第二轮：用增量，且必须与流内 usage 精确相等才采信。
func TestSettlementDeltaMatches(t *testing.T) {
	s := NewSettlement()
	// 第一轮建立基线
	t1 := s.Begin("acct:sess2")
	t1.Finish(map[string]any{
		"prompt_tokens": int64(100), "completion_tokens": int64(20),
	}, func() *Reading { return reading(100, 20, 50, 1.0, true) })
	t1.Close()

	// 第二轮：账单涨到 250/50，增量 150/30，与流内一致
	t2 := s.Begin("acct:sess2")
	defer t2.Close()
	out := t2.Finish(map[string]any{
		"prompt_tokens": int64(150), "completion_tokens": int64(30),
		"magpie_cache_unknown": true,
	}, func() *Reading { return reading(250, 50, 90, 2.5, true) })

	details, _ := out["prompt_tokens_details"].(map[string]any)
	if details == nil || details["cached_tokens"] != int64(40) {
		t.Errorf("缓存增量应为 40，实际 %v", details)
	}
	// 积分增量 1.5
	if out["credits"] != 1.5 {
		t.Errorf("积分增量应为 1.5，实际 %v", out["credits"])
	}
}

// 增量与流内对不上 → 标记 unsafe，不采信。
func TestSettlementMismatchMarksUnsafe(t *testing.T) {
	s := NewSettlement()
	t1 := s.Begin("acct:sess3")
	t1.Finish(map[string]any{
		"prompt_tokens": int64(100), "completion_tokens": int64(20),
	}, func() *Reading { return reading(100, 20, 50, 1.0, true) })
	t1.Close()

	// 第二轮流内说 150/30，但账单只涨了 50/10（说明混进了别的请求）
	t2 := s.Begin("acct:sess3")
	defer t2.Close()
	out := t2.Finish(map[string]any{
		"prompt_tokens": int64(150), "completion_tokens": int64(30),
		"magpie_cache_unknown": true,
	}, func() *Reading { return reading(150, 30, 60, 1.2, true) })

	if _, has := out["credits"]; has {
		t.Error("对不上时不该采信账单数据")
	}
	if _, has := out["prompt_tokens_details"]; has {
		t.Error("对不上时不该补缓存")
	}

	// 第三轮：已 unsafe，不再尝试
	t3 := s.Begin("acct:sess3")
	defer t3.Close()
	out3 := t3.Finish(map[string]any{
		"prompt_tokens": int64(10), "completion_tokens": int64(5),
	}, func() *Reading { return reading(160, 35, 70, 1.3, true) })
	if _, has := out3["credits"]; has {
		t.Error("unsafe 会话不该再采信")
	}
}

// 同会话并发 → Begin 返回 nil，不碰结算。
func TestSettlementConcurrentSkipped(t *testing.T) {
	s := NewSettlement()
	t1 := s.Begin("acct:sess4")
	if t1 == nil {
		t.Fatal("第一轮应能开始")
	}
	t2 := s.Begin("acct:sess4")
	if t2 != nil {
		t.Error("同会话并发时第二轮应返回 nil")
	}
	t1.Close()
}

// 没走到 Finish 就 Close → 下一轮不采信（基线不可靠）。
func TestSettlementCloseWithoutFinish(t *testing.T) {
	s := NewSettlement()
	t1 := s.Begin("acct:sess5")
	t1.Close() // 中途放弃

	t2 := s.Begin("acct:sess5")
	defer t2.Close()
	out := t2.Finish(map[string]any{
		"prompt_tokens": int64(10), "completion_tokens": int64(5),
		"magpie_cache_unknown": true,
	}, func() *Reading { return reading(110, 25, 50, 1.0, true) })
	if _, has := out["prompt_tokens_details"]; has {
		t.Error("上一轮没结算成功时不该采信")
	}
}

// 解析账单响应
func TestParseSettlement(t *testing.T) {
	raw := []byte(`{"data":{"code":"0","user_usage_group_by_session":{
		"extra_info":{"input_token":19236,"output_token":63,"cache_read_token":19200},
		"credits_by_source":{"model":1.25,"tool":0.25}}}}`)
	r := ParseSettlement(raw)
	if r == nil {
		t.Fatal("应能解析")
	}
	if r.Input != 19236 || r.Output != 63 || r.Cache != 19200 {
		t.Errorf("读数错误: %+v", r)
	}
	if !r.HasCred || r.Credits != 1.5 {
		t.Errorf("积分应合计 1.5，实际 %v (has=%v)", r.Credits, r.HasCred)
	}
}

// 驼峰字段兼容
func TestParseSettlementCamel(t *testing.T) {
	raw := []byte(`{"data":{"code":0,"userUsageGroupBySession":{
		"extraInfo":{"inputToken":100,"outputToken":20,"cacheReadToken":50},
		"creditsFloat":2.5}}}`)
	r := ParseSettlement(raw)
	if r == nil {
		t.Fatal("驼峰字段应能解析")
	}
	if r.Input != 100 || r.Output != 20 || r.Cache != 50 {
		t.Errorf("读数错误: %+v", r)
	}
	if r.Credits != 2.5 {
		t.Errorf("积分=2.5，实际 %v", r.Credits)
	}
}

// code 非 0 视为失败
func TestParseSettlementBadCode(t *testing.T) {
	raw := []byte(`{"data":{"code":"500","extra_info":{"input_token":1,"output_token":1}}}`)
	if r := ParseSettlement(raw); r != nil {
		t.Errorf("code 非 0 应返回 nil，实际 %+v", r)
	}
}

// 缓存大于输入是脏数据
func TestParseSettlementCacheExceedsInput(t *testing.T) {
	raw := []byte(`{"data":{"code":"0","extra_info":{"input_token":10,"output_token":1,"cache_read_token":100}}}`)
	if r := ParseSettlement(raw); r != nil {
		t.Errorf("缓存大于输入应拒绝，实际 %+v", r)
	}
}

// SessionOf 从请求体取 session_id
func TestSessionOf(t *testing.T) {
	body := []byte(`{"session_id":"abc-123","messages":[]}`)
	if got := SessionOf(body); got != "abc-123" {
		t.Errorf("session=abc-123，实际 %q", got)
	}
	if got := SessionOf([]byte(`{"messages":[]}`)); got != "" {
		t.Errorf("没有 session_id 应返回空，实际 %q", got)
	}
}
