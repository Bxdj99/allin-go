package workbuddy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// 国际站（www.workbuddy.ai）的两道硬门槛。
//
// 2026-12-02 实测（读 com.joy4fire.workbuddy2api 源码定位）：
//
//	无会话头 + 无 system → 11128 request illegal
//	有会话头 + 无 system → 11128 first message is not system prompt
//	有会话头 + 有 system → 200
//
// 缺任何一道都是 400，所以两条都必须锁住。

func decodeMsgs(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("解析请求体: %v", err)
	}
	msgs, _ := obj["messages"].([]any)
	out := make([]map[string]any, 0, len(msgs))
	for _, it := range msgs {
		m, _ := it.(map[string]any)
		out = append(out, m)
	}
	return out
}

// 首条不是 system 时必须补一条，且原消息顺序不变。
func TestEnsureGlobalSystemPrepends(t *testing.T) {
	body := []byte(`{"model":"glm-5.3","messages":[{"role":"user","content":"hi"}]}`)
	out, added := EnsureGlobalSystem(body)
	if !added {
		t.Fatal("首条是 user 时应该补 system")
	}
	msgs := decodeMsgs(t, out)
	if len(msgs) != 2 {
		t.Fatalf("messages 数量 = %d，应为 2", len(msgs))
	}
	if role, _ := msgs[0]["role"].(string); role != "system" {
		t.Fatalf("首条 role = %q，应为 system", role)
	}
	if content, _ := msgs[0]["content"].(string); content != GlobalSystemFallback {
		t.Fatalf("兜底 system 内容 = %q", content)
	}
	// 原来的 user 消息必须还在，且内容不变
	if role, _ := msgs[1]["role"].(string); role != "user" {
		t.Fatalf("第二条 role = %q，应为 user", role)
	}
	if content, _ := msgs[1]["content"].(string); content != "hi" {
		t.Fatalf("用户消息被改了: %q", content)
	}
}

// 首条已经是 system 时原样返回 —— 不做无谓的重新序列化（会白丢缓存）。
func TestEnsureGlobalSystemNoop(t *testing.T) {
	body := []byte(`{"model":"glm-5.3","messages":[{"role":"system","content":"自定义"},{"role":"user","content":"hi"}]}`)
	out, added := EnsureGlobalSystem(body)
	if added {
		t.Fatal("首条已是 system 时不该再补")
	}
	if string(out) != string(body) {
		t.Fatal("不该改写已有 system 的请求体")
	}
}

// developer 首条也算「不是 system」—— 国际站只认 system。
// 这条和 fold 那个开关是两件事：fold 是把 system 折成 user，这里是保证有 system。
func TestEnsureGlobalSystemWithDeveloperFirst(t *testing.T) {
	body := []byte(`{"model":"glm-5.3","messages":[{"role":"developer","content":"规则"}]}`)
	out, added := EnsureGlobalSystem(body)
	if !added {
		t.Fatal("首条是 developer 时应该补 system")
	}
	msgs := decodeMsgs(t, out)
	if role, _ := msgs[0]["role"].(string); role != "system" {
		t.Fatalf("首条 role = %q", role)
	}
}

// 坏 body 不能被二次错误化：原样返回。
func TestEnsureGlobalSystemBadBody(t *testing.T) {
	for _, body := range [][]byte{nil, []byte(""), []byte("not json"), []byte(`{"messages":[]}`)} {
		out, added := EnsureGlobalSystem(body)
		if added {
			t.Fatalf("坏 body 不该被改：%q", body)
		}
		if string(out) != string(body) {
			t.Fatalf("坏 body 被改了：%q → %q", body, out)
		}
	}
}

// 会话头族必须齐全：缺 X-Conversation-ID 上游直接 11128 conversation id missing。
func TestApplyGlobalChatHeaders(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://www.workbuddy.ai/v2/chat/completions", nil)
	ApplyGlobalChatHeaders(req, "")

	must := []string{
		"X-Conversation-ID",
		"X-Conversation-Request-ID",
		"X-Conversation-Message-ID",
		"X-Request-ID",
		"X-Root-Request-ID",
		"X-Trace-ID",
		"X-B3-TraceId",
		"X-B3-SpanId",
		"X-B3-Sampled",
		"X-No-Enterprise-Id",
		"X-Domain",
	}
	for _, h := range must {
		if req.Header.Get(h) == "" {
			t.Errorf("缺少头 %s", h)
		}
	}
	if got := req.Header.Get("X-Domain"); got != "www.workbuddy.ai" {
		t.Errorf("X-Domain = %q，应为 www.workbuddy.ai", got)
	}
	if got := req.Header.Get("X-No-Enterprise-Id"); got != "1" {
		t.Errorf("X-No-Enterprise-Id = %q，应为 1", got)
	}

	// ID 形态：32 位 hex
	cid := req.Header.Get("X-Conversation-ID")
	if len(cid) != 32 {
		t.Errorf("X-Conversation-ID 长度 = %d，应为 32 hex", len(cid))
	}
	// SpanId 要 16 hex
	if span := req.Header.Get("X-B3-SpanId"); len(span) != 16 {
		t.Errorf("X-B3-SpanId 长度 = %d，应为 16 hex", len(span))
	}
	// Message-ID 与 Request-ID 应相同（官方客户端就是同一个值）
	if req.Header.Get("X-Conversation-Message-ID") != req.Header.Get("X-Request-ID") {
		t.Error("X-Conversation-Message-ID 应与 X-Request-ID 相同")
	}
}

// 传入 convID 时要用它当会话 ID —— 同一段对话在官方后台是一个会话。
func TestApplyGlobalChatHeadersKeepsConvID(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://www.workbuddy.ai/v2/chat/completions", nil)
	ApplyGlobalChatHeaders(req, "abc123")
	if got := req.Header.Get("X-Conversation-ID"); got != "abc123" {
		t.Fatalf("X-Conversation-ID = %q，应复用传入值", got)
	}
}

// 两次调用生成的 ID 必须不同（不能所有请求共用同一会话）。
func TestApplyGlobalChatHeadersUniquePerCall(t *testing.T) {
	r1, _ := http.NewRequest(http.MethodPost, "https://x", nil)
	r2, _ := http.NewRequest(http.MethodPost, "https://x", nil)
	ApplyGlobalChatHeaders(r1, "")
	ApplyGlobalChatHeaders(r2, "")
	if r1.Header.Get("X-Conversation-Request-ID") == r2.Header.Get("X-Conversation-Request-ID") {
		t.Fatal("两次调用生成了相同的 Request-ID")
	}
}

// 国际号判定：三个来源任一命中即可。
func TestIsGlobalRequest(t *testing.T) {
	cases := []struct {
		pid, realm, domain string
		want               bool
	}{
		{"workbuddy-ai", "", "", true},                    // 供应商 ID
		{"workbuddy", "global", "", true},                 // realm
		{"workbuddy", "", "www.workbuddy.ai", true},       // domain
		{"workbuddy", "cn", "copilot.tencent.com", false}, // 国内号
		{"workbuddy", "", "", false},                      // 都没说
	}
	for _, c := range cases {
		if got := IsGlobalRequest(c.pid, c.realm, c.domain); got != c.want {
			t.Errorf("IsGlobalRequest(%q,%q,%q) = %v，应为 %v", c.pid, c.realm, c.domain, got, c.want)
		}
	}
}

// 兜底 system 的文案不能被改成空 —— 上游只校验 role，但空内容会撞 11151。
func TestGlobalSystemFallbackNotEmpty(t *testing.T) {
	if strings.TrimSpace(GlobalSystemFallback) == "" {
		t.Fatal("GlobalSystemFallback 不能为空，否则上游回 11151 empty content")
	}
}
