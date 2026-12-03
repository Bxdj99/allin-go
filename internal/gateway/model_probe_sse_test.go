package gateway

import "testing"

// 2026-12-04 实测的两个误判，锁死：
//   ① SSE 里的错误帧读不到（整体 json.Unmarshal 对 SSE 直接失败）
//   ② 只有 role 空帧也被判「可用」
//
// 这两个叠在一起，就是用户看到的「怎么那么多用不了的也能通过」。

func TestProbeBusinessCodeIgnoresSSE(t *testing.T) {
	// 复现旧 bug：整段 SSE 交给 probeBusinessCode 必然解析失败。
	sse := []byte("data: {\"error\":{\"data\":{\"code\":14018,\"msg\":\"额度已用尽\"}}}\n\n")
	if code, _ := probeBusinessCode(sse); code != 0 {
		t.Fatalf("SSE 整段不应被当 JSON 解析出码，got %d", code)
	}
}

func TestProbeSSEBusinessCodeFindsNestedCode(t *testing.T) {
	// 真实形态：先一帧 role 空帧，再来错误帧。
	sse := []byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n" +
		"data: {\"error\":{\"data\":{\"code\":14018,\"msg\":\"Credits exhausted\"}}}\n\n")
	code, msg := probeSSEBusinessCode(sse)
	if code != 14018 {
		t.Fatalf("应读到 14018，got code=%d msg=%q", code, msg)
	}
	if msg == "" {
		t.Fatal("应带回错误文案")
	}
}

func TestProbeSSEBusinessCodeCleanStream(t *testing.T) {
	// 正常流不该被误报错误码。
	sse := []byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"2\"}}]}\n\n" +
		"data: [DONE]\n\n")
	if code, _ := probeSSEBusinessCode(sse); code != 0 {
		t.Fatalf("正常流不应有错误码，got %d", code)
	}
}

func TestStreamHasContentRejectsRoleOnly(t *testing.T) {
	// 这是本次核心回归：只有 role 空帧 = 上游接了但没产出 = 不可用。
	sse := []byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n")
	if streamHasContent(sse) {
		t.Fatal("只有 role 空帧必须判不可用（这正是被误判成可用的情况）")
	}
}

func TestStreamHasContentAcceptsRealText(t *testing.T) {
	sse := []byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"2\"}}]}\n\n")
	if !streamHasContent(sse) {
		t.Fatal("有正文增量必须判可用")
	}
}

func TestStreamHasContentAcceptsReasoningOnly(t *testing.T) {
	// 推理模型可能只先吐 reasoning_content。
	sse := []byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"想一想\"}}]}\n\n")
	if !streamHasContent(sse) {
		t.Fatal("有 reasoning 增量必须判可用")
	}
}

func TestStreamHasContentAcceptsFinishReason(t *testing.T) {
	// 某些模型只给 finish_reason 不给增量文本，也算正常收尾。
	sse := []byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	if !streamHasContent(sse) {
		t.Fatal("有 finish_reason 必须判可用")
	}
}

func TestStreamHasContentRejectsEmpty(t *testing.T) {
	if streamHasContent([]byte("")) {
		t.Fatal("空响应必须判不可用")
	}
	if streamHasContent([]byte("data: [DONE]\n\n")) {
		t.Fatal("只有 [DONE] 必须判不可用")
	}
}

func TestStreamHasContentRejectsErrorCodeFrame(t *testing.T) {
	sse := []byte("data: {\"code\":11158,\"msg\":\"model not allowed\"}\n\n")
	if streamHasContent(sse) {
		t.Fatal("带业务错误码的帧必须判不可用")
	}
}
