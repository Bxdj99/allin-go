package gateway

import (
	"os"
	"testing"
)

// 非流式客户端 + 上游回 SSE（WorkBuddy 强制流式）时，必须能从整段
// SSE 文本里抽出 usage。
//
// 线上现象（2026-12-02）：请求 200 成功，但 [CACHE]/[SPENT] 一条日志都不打，
// 账号用量 inTokens 不涨，保底估算完全失效。
// 根因是这条路径用了 usageFromJSON(raw)，而 raw 是 "data: {...}\n\n" 形态，
// JSON 解析必然失败，usage 被静默记成 0。
func TestUsageFromSSEBody(t *testing.T) {
	frame, err := os.ReadFile("testdata/workbuddy_stream_frame.json")
	if err != nil {
		t.Skip("缺少样本帧")
	}
	var body []byte
	body = append(body, []byte(": heartbeat\n\n")...)
	body = append(body, []byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}],\"usage\":null}\n\n")...)
	body = append(body, []byte("data: "+string(frame)+"\n\n")...)
	body = append(body, []byte("data: [DONE]\n\n")...)

	u := usageFromSSEBytes(body)
	if u.In == 0 {
		t.Fatal("整段 SSE 里抽不到输入 token —— 这条路径会让用量统计与保底估算一起失效")
	}
	if !u.HasCacheInfo() {
		t.Fatal("WorkBuddy 的 cached_tokens 在 completion_tokens_details 里，必须能识别")
	}
	t.Logf("In=%d Out=%d CacheRead=%d 估算消耗=%.4f 分", u.In, u.Out, u.CacheRead, estimateCreditSpent(u))
}

// 真正的 JSON 响应体不该被当成 SSE 扫（否则会白扫一遍）。
func TestUsageFromSSEBodySkipsJSON(t *testing.T) {
	body := []byte(`{"usage":{"prompt_tokens":100,"completion_tokens":5}}`)
	if u := usageFromSSEBytes(body); !u.empty() {
		t.Fatal("JSON 响应体应返回空，交给 usageFromJSON 处理")
	}
	if u := usageFromJSON(body); u.In != 100 {
		t.Fatalf("usageFromJSON 应解析出 100，得到 %d", u.In)
	}
}
