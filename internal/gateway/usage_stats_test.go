package gateway

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// providerOf 从键里取供应商。
func TestProviderOf(t *testing.T) {
	cases := map[string]string{
		"workbuddy/deepseek-v4.1-flash": "workbuddy",
		"loomy/GLM-5.3-Flash":           "loomy",
		"raccoon":                       "raccoon",
		"":                              "未知",
		"/leading":                      "未知",
	}
	for in, want := range cases {
		if got := providerOf(in); got != want {
			t.Errorf("providerOf(%q) 应为 %q，实际 %q", in, want, got)
		}
	}
}

// 按供应商汇总要正确聚合多个模型。
func TestProviderStatsAggregation(t *testing.T) {
	resetUsage(t)
	day := time.Now().Format("2006-01-02")

	usageMu.Lock()
	usageDaily[day] = map[string]*usageStat{
		"workbuddy/model-a": newUsageStat(10, 1, 100, 50),
		"workbuddy/model-b": newUsageStat(20, 2, 200, 100),
		"loomy/model-c":     newUsageStat(5, 0, 50, 25),
	}
	usageMu.Unlock()

	s := &Server{}
	usageMu.RLock()
	stats := s.providerStatsLocked(7)
	usageMu.RUnlock()

	if len(stats) != 2 {
		t.Fatalf("应有 2 个供应商，实际 %d", len(stats))
	}
	// 按请求数降序，workbuddy 应在前
	if stats[0].ProviderID != "workbuddy" {
		t.Errorf("workbuddy 应排第一，实际 %s", stats[0].ProviderID)
	}
	if stats[0].Requests != 30 {
		t.Errorf("workbuddy 请求数应为 30，实际 %d", stats[0].Requests)
	}
	if stats[0].Failures != 3 {
		t.Errorf("workbuddy 失败数应为 3，实际 %d", stats[0].Failures)
	}
	if stats[0].Tokens != 450 {
		t.Errorf("workbuddy token 应为 450，实际 %d", stats[0].Tokens)
	}
	// 成功率 = (30-3)/30 = 90%
	if stats[0].SuccessRate != 90 {
		t.Errorf("成功率应为 90，实际 %v", stats[0].SuccessRate)
	}
}

// 按小时统计如实返回 24 格（未采样就是 0）。
func TestHourlyStatsShape(t *testing.T) {
	s := &Server{}
	usageMu.RLock()
	stats := s.hourlyStatsLocked(7)
	usageMu.RUnlock()

	if len(stats) != 24 {
		t.Fatalf("应返回 24 格，实际 %d", len(stats))
	}
	for i, h := range stats {
		if h.Hour != i {
			t.Errorf("第 %d 格的 hour 应为 %d，实际 %d", i, i, h.Hour)
		}
	}
}

// 最近请求要按时间倒序。
func TestRecentRequestsOrder(t *testing.T) {
	resetUsage(t)
	now := time.Now()
	day := now.Format("2006-01-02")

	usageMu.Lock()
	usageDaily[day] = map[string]*usageStat{
		"p/old": newUsageStatAt(5, 0, 10, 10, now.Add(-time.Hour).Unix()),
		"p/new": newUsageStatAt(5, 0, 10, 10, now.Unix()),
		"p/mid": newUsageStatAt(5, 0, 10, 10, now.Add(-30*time.Minute).Unix()),
	}
	usageMu.Unlock()

	s := &Server{}
	usageMu.RLock()
	rows := s.recentRequestsLocked(10, false)
	usageMu.RUnlock()

	if len(rows) != 3 {
		t.Fatalf("应有 3 条，实际 %d", len(rows))
	}
	if rows[0].Key != "p/new" {
		t.Errorf("最新的应排第一，实际 %q", rows[0].Key)
	}
	if rows[2].Key != "p/old" {
		t.Errorf("最旧的应排最后，实际 %q", rows[2].Key)
	}
}

// failedOnly 过滤。
func TestRecentRequestsFailedOnly(t *testing.T) {
	resetUsage(t)
	day := time.Now().Format("2006-01-02")
	now := time.Now().Unix()

	usageMu.Lock()
	usageDaily[day] = map[string]*usageStat{
		"p/ok":   newUsageStatAt(10, 0, 10, 10, now),
		"p/fail": newUsageStatAt(10, 3, 10, 10, now-1),
	}
	usageMu.Unlock()

	s := &Server{}
	usageMu.RLock()
	rows := s.recentRequestsLocked(10, true)
	usageMu.RUnlock()

	if len(rows) != 1 {
		t.Fatalf("只应有 1 条失败记录，实际 %d", len(rows))
	}
	if rows[0].Key != "p/fail" {
		t.Errorf("应为 p/fail，实际 %q", rows[0].Key)
	}
}

// limit 要生效并夹到 1000。
func TestRecentRequestsLimit(t *testing.T) {
	resetUsage(t)
	day := time.Now().Format("2006-01-02")
	now := time.Now().Unix()

	usageMu.Lock()
	table := map[string]*usageStat{}
	for i := 0; i < 100; i++ {
		key := "p/m" + strconv.Itoa(i)
		table[key] = newUsageStatAt(1, 0, 1, 1, now-int64(i))
	}
	usageDaily[day] = table
	usageMu.Unlock()

	s := &Server{}
	usageMu.RLock()
	rows := s.recentRequestsLocked(10, false)
	usageMu.RUnlock()

	if len(rows) != 10 {
		t.Errorf("应限制为 10 条，实际 %d", len(rows))
	}
}

// days 参数解析。
func TestParseDaysParam(t *testing.T) {
	mk := func(q string) *http.Request {
		return httptest.NewRequest("GET", "/x?"+q, nil)
	}
	if got := parseDaysParam(mk(""), 7); got != 7 {
		t.Errorf("空参数应用默认 7，实际 %d", got)
	}
	if got := parseDaysParam(mk("days=3"), 7); got != 3 {
		t.Errorf("应为 3，实际 %d", got)
	}
	if got := parseDaysParam(mk("days=0"), 7); got != 7 {
		t.Errorf("0 应用默认，实际 %d", got)
	}
	if got := parseDaysParam(mk("days=999"), 7); got != 7 {
		t.Errorf("超上限应用默认，实际 %d", got)
	}
	if got := parseDaysParam(mk("days=abc"), 7); got != 7 {
		t.Errorf("非数字应用默认，实际 %d", got)
	}
}

// 辅助构造。
func newUsageStat(req, errs, in, out int64) *usageStat {
	return newUsageStatAt(req, errs, in, out, time.Now().Unix())
}

func newUsageStatAt(req, errs, in, out, lastAt int64) *usageStat {
	st := &usageStat{}
	st.Requests.Store(req)
	st.Errors.Store(errs)
	st.InTokens.Store(in)
	st.OutTokens.Store(out)
	st.LastAt.Store(lastAt)
	return st
}
