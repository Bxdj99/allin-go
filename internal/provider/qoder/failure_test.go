package qoder

import (
	"strings"
	"testing"
)

// 队列码 10605 → 503 + 重试等待。
func TestClassifyQueueCode(t *testing.T) {
	f := ClassifyQoderFailure(400, `{"code":"10605"}`)
	if f.Status != 503 {
		t.Errorf("队列码应为 503，实际 %d", f.Status)
	}
	if f.ErrorKind != "queue" {
		t.Errorf("kind 应为 queue，实际 %q", f.ErrorKind)
	}
	if f.RetryAfter <= 0 {
		t.Errorf("应有重试等待，实际 %d", f.RetryAfter)
	}
	if f.Lapsed {
		t.Error("队列不该判登录失效")
	}
}

// 队列状态排在 quota 码之前：带 quota 码的队列仍是队列。
func TestClassifyQueueBeforeQuota(t *testing.T) {
	f := ClassifyQoderFailure(403, `{"code":"110","isQueued":true}`)
	if f.Status != 503 {
		t.Errorf("队列应排在 quota 之前，应为 503，实际 %d", f.Status)
	}
	if f.Lapsed {
		t.Error("队列不该判登录失效")
	}
}

// serviceAvailable=false 也判队列。
func TestClassifyQueueServiceUnavailable(t *testing.T) {
	f := ClassifyQoderFailure(403, `{"serviceAvailable":false}`)
	if f.Status != 503 {
		t.Errorf("应为 503，实际 %d", f.Status)
	}
}

// 队列的 retryAfterSeconds 要生效并夹到 3600。
func TestClassifyQueueRetryAfter(t *testing.T) {
	f := ClassifyQoderFailure(400, `{"code":"10605","retryAfterSeconds":120}`)
	if f.RetryAfter != 120 {
		t.Errorf("应为 120，实际 %d", f.RetryAfter)
	}
	// 超上限夹住
	f = ClassifyQoderFailure(400, `{"code":"10605","retryAfterSeconds":99999}`)
	if f.RetryAfter != 3600 {
		t.Errorf("应夹到 3600，实际 %d", f.RetryAfter)
	}
}

// 配额码 → 429。
func TestClassifyQuotaCodes(t *testing.T) {
	for _, code := range []string{"110", "112", "115", "119", "122"} {
		f := ClassifyQoderFailure(400, `{"code":"`+code+`"}`)
		if f.Status != 429 {
			t.Errorf("code %s 应为 429，实际 %d", code, f.Status)
		}
		if f.ErrorKind != "quota" {
			t.Errorf("kind 应为 quota，实际 %q", f.ErrorKind)
		}
	}
}

// 请求码 → 400。
func TestClassifyRequestCodes(t *testing.T) {
	for _, code := range []string{"406", "416", "430", "80411", "100400"} {
		f := ClassifyQoderFailure(500, `{"code":"`+code+`"}`)
		if f.Status != 400 {
			t.Errorf("code %s 应为 400，实际 %d", code, f.Status)
		}
		if f.ErrorKind != "request" {
			t.Errorf("kind 应为 request，实际 %q", f.ErrorKind)
		}
	}
}

// max_tokens 范围拒绝 → 400 + cap。
func TestClassifyRangeRefusal(t *testing.T) {
	f := ClassifyQoderFailure(500, `{"message":"range of max_tokens should be [1, 32000]"}`)
	if f.Status != 400 {
		t.Errorf("范围拒绝应为 400，实际 %d", f.Status)
	}
	if f.MaxTokensCap != 32000 {
		t.Errorf("cap 应为 32000，实际 %d", f.MaxTokensCap)
	}
	if !strings.Contains(f.Error, "max_tokens") {
		t.Errorf("文案应提 max_tokens，实际 %q", f.Error)
	}
}

// 上游厂商失败标记 → 502。
func TestClassifyVendorFailure(t *testing.T) {
	f := ClassifyQoderFailure(500, `{"message":"Error in upstream response"}`)
	if f.Status != 502 {
		t.Errorf("厂商失败应为 502，实际 %d", f.Status)
	}
	if f.ErrorKind != "upstream" {
		t.Errorf("kind 应为 upstream，实际 %q", f.ErrorKind)
	}
	if f.Lapsed {
		t.Error("厂商失败不该判登录失效")
	}
}

// 关键：只有 401/403 才判登录失效。
func TestClassifyLapsedOnly401And403(t *testing.T) {
	for _, status := range []int{401, 403} {
		f := ClassifyQoderFailure(status, `{}`)
		if !f.Lapsed {
			t.Errorf("状态 %d 应判登录失效", status)
		}
		if f.Status != 401 {
			t.Errorf("状态 %d 应归一成 401，实际 %d", status, f.Status)
		}
	}
	// 其它状态不判
	for _, status := range []int{400, 429, 500} {
		f := ClassifyQoderFailure(status, `{}`)
		if f.Lapsed {
			t.Errorf("状态 %d 不该判登录失效", status)
		}
	}
}

// 关键：401 但带配额码时不算登录失效。
func TestClassifyLapsedExcludesKnownCodes(t *testing.T) {
	// 401 + 配额码 → 走配额分支
	f := ClassifyQoderFailure(401, `{"code":"110"}`)
	if f.Lapsed {
		t.Error("带配额码的 401 不该判登录失效")
	}
	if f.Status != 429 {
		t.Errorf("应走配额分支为 429，实际 %d", f.Status)
	}
}

// 429 或正文含 quota → 429。
func TestClassifyFallbackQuota(t *testing.T) {
	f := ClassifyQoderFailure(429, `{}`)
	if f.Status != 429 {
		t.Errorf("429 应保持，实际 %d", f.Status)
	}
	f = ClassifyQoderFailure(400, `{"message":"your quota is exhausted"}`)
	if f.Status != 429 {
		t.Errorf("正文含 quota 应为 429，实际 %d", f.Status)
	}
}

// 非 4xx/5xx → 502。
func TestClassifyInvalidStatus(t *testing.T) {
	f := ClassifyQoderFailure(200, `{}`)
	if f.Status != 502 {
		t.Errorf("应为 502，实际 %d", f.Status)
	}
	if f.UpstreamStatus != 200 {
		t.Errorf("upstream_status 应保留 200，实际 %d", f.UpstreamStatus)
	}
}

// 其余状态保持原样。
func TestClassifyKeepsOtherStatus(t *testing.T) {
	f := ClassifyQoderFailure(500, `{"message":"something broke"}`)
	if f.Status != 500 {
		t.Errorf("应保持 500，实际 %d", f.Status)
	}
	if f.ErrorKind != "upstream" {
		t.Errorf("kind 应为 upstream，实际 %q", f.ErrorKind)
	}
}

// 内层解包：外层无 code + message 是队列 JSON → 用内层。
func TestClassifyInnerUnwrap(t *testing.T) {
	body := `{"message":"{\"code\":\"10605\"}"}`
	f := ClassifyQoderFailure(403, body)
	if f.Status != 503 {
		t.Errorf("应解包出队列，实际 %d", f.Status)
	}
	if f.QoderCode != "10605" {
		t.Errorf("应识别出 10605，实际 %q", f.QoderCode)
	}
}

// RangeCap 单独可用。
func TestRangeCap(t *testing.T) {
	if got := RangeCap(`range of max_tokens should be [1, 8000]`); got != 8000 {
		t.Errorf("应为 8000，实际 %d", got)
	}
	if got := RangeCap(`no range here`); got != 0 {
		t.Errorf("无范围应返回 0，实际 %d", got)
	}
	// 非法范围
	if got := RangeCap(`range of max_tokens should be [8000, 1]`); got != 0 {
		t.Errorf("上下界颠倒应返回 0，实际 %d", got)
	}
}

// LapsedFailure 辅助判断。
func TestLapsedFailure(t *testing.T) {
	if !LapsedFailure(401, 0) {
		t.Error("401 无码应判失效")
	}
	if LapsedFailure(401, 10605) {
		t.Error("401 + 队列码不该判失效")
	}
	if LapsedFailure(401, 110) {
		t.Error("401 + 配额码不该判失效")
	}
	if LapsedFailure(500, 0) {
		t.Error("500 不该判失效")
	}
}
