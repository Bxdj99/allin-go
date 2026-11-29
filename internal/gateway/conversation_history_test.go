package gateway

import (
	"testing"
)

func msg(role, content string) map[string]any {
	return map[string]any{"role": role, "content": content}
}

// 同一前缀 + 新消息应认出同一谱系。
func TestConversationLineageRecognition(t *testing.T) {
	h := NewConversationHistory()
	scope := "workbuddy/acc1"

	// 第一轮
	ctx1 := h.Start([]map[string]any{msg("user", "你好")}, scope)
	if ctx1 == nil {
		t.Fatal("第一轮应能识别")
	}
	id1 := ctx1.Identity
	h.Delivered(ctx1, msg("assistant", "你好，有什么可以帮你"))

	// 第二轮：带历史
	ctx2 := h.Start([]map[string]any{
		msg("user", "你好"),
		msg("assistant", "你好，有什么可以帮你"),
		msg("user", "再问一个"),
	}, scope)
	if ctx2 == nil {
		t.Fatal("第二轮应能识别")
	}
	if ctx2.Identity != id1 {
		t.Errorf("应认出同一谱系 %s，实际 %s", id1, ctx2.Identity)
	}
}

// 不同 scope 不能串（跨账号隔离）。
func TestConversationScopeIsolation(t *testing.T) {
	h := NewConversationHistory()
	msgs := []map[string]any{msg("user", "你好")}

	ctx1 := h.Start(msgs, "workbuddy/acc1")
	h.Delivered(ctx1, msg("assistant", "hi"))

	// 另一个 scope，同样的消息
	ctx2 := h.Start([]map[string]any{
		msg("user", "你好"),
		msg("assistant", "hi"),
		msg("user", "x"),
	}, "workbuddy/acc2")
	if ctx2.Identity == ctx1.Identity {
		t.Error("不同 scope 不该认出同一谱系")
	}
}

// 分叉：同一前缀对应两个不同谱系时，必须判 ambiguous（返回 nil）。
func TestConversationForkAmbiguous(t *testing.T) {
	h := NewConversationHistory()
	scope := "s"

	// 谱系 A
	ctxA := h.Start([]map[string]any{msg("user", "hi")}, scope)
	h.Delivered(ctxA, msg("assistant", "reply-A"))

	// 手动造分叉：直接写入同一前缀但不同 identity
	h.mu.Lock()
	prefix := []map[string]any{msg("user", "hi"), canonicalMessage(msg("assistant", "reply-A"))}
	key := h.digest(scope, prefix)
	if e, ok := h.entries[key]; ok {
		e.identity = "" // 模拟分叉
	}
	h.mu.Unlock()

	// 再查应判 ambiguous
	got := h.Start([]map[string]any{
		msg("user", "hi"),
		msg("assistant", "reply-A"),
		msg("user", "next"),
	}, scope)
	if got != nil {
		t.Errorf("分叉时应返回 nil（不猜），实际 identity=%s", got.Identity)
	}
}

// 超过消息数上限要拒绝。
func TestConversationTooManyMessages(t *testing.T) {
	h := NewConversationHistory()
	msgs := make([]map[string]any, convMaxMessages+1)
	for i := range msgs {
		msgs[i] = msg("user", "x")
	}
	if got := h.Start(msgs, "s"); got != nil {
		t.Error("超过消息上限应返回 nil")
	}
}

// 空历史要拒绝。
func TestConversationEmpty(t *testing.T) {
	h := NewConversationHistory()
	if got := h.Start(nil, "s"); got != nil {
		t.Error("空消息应返回 nil")
	}
	// 只有 system 也要拒绝
	if got := h.Start([]map[string]any{msg("system", "you are helpful")}, "s"); got != nil {
		t.Error("只有 system 应返回 nil")
	}
}

// 含图片的消息无法安全比较，必须拒绝。
func TestConversationRejectsImages(t *testing.T) {
	h := NewConversationHistory()
	msgs := []map[string]any{{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text", "text": "看图"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://x"}},
		},
	}}
	if got := h.Start(msgs, "s"); got != nil {
		t.Error("含图片的消息应返回 nil")
	}
}

// Reserve → Abandon 要能撤回预占。
func TestConversationReserveAbandon(t *testing.T) {
	h := NewConversationHistory()
	ctx := h.Start([]map[string]any{msg("user", "hi")}, "s")
	before := h.Size()

	h.Reserve(ctx, msg("assistant", "pending reply"))
	if h.Size() != before+1 {
		t.Errorf("预占后应多一条，实际 %d（之前 %d）", h.Size(), before)
	}
	if len(ctx.ProvisionalKeys) != 1 {
		t.Errorf("应记录 1 个预占键，实际 %d", len(ctx.ProvisionalKeys))
	}

	h.Abandon(ctx)
	if h.Size() != before {
		t.Errorf("撤回后应恢复，实际 %d（之前 %d）", h.Size(), before)
	}
	if len(ctx.ProvisionalKeys) != 0 {
		t.Errorf("撤回后预占键应清空，实际 %d", len(ctx.ProvisionalKeys))
	}
}

// 预占中的条目被命中时，MatchedPending 要为 true。
func TestConversationMatchedPending(t *testing.T) {
	h := NewConversationHistory()
	ctx1 := h.Start([]map[string]any{msg("user", "hi")}, "s")
	h.Reserve(ctx1, msg("assistant", "pending"))

	ctx2 := h.Start([]map[string]any{
		msg("user", "hi"),
		msg("assistant", "pending"),
		msg("user", "next"),
	}, "s")
	if ctx2 == nil {
		t.Fatal("应能识别预占中的前缀")
	}
	if !ctx2.MatchedPending {
		t.Error("命中的是预占条目时 MatchedPending 应为 true")
	}
}

// 工具调用的 arguments 键序不同不应影响识别。
func TestConversationToolCallKeyOrder(t *testing.T) {
	h := NewConversationHistory()

	// 第一次：arguments 是对象，键序 a,b
	m1 := map[string]any{
		"role":    "assistant",
		"content": "",
		"tool_calls": []any{
			map[string]any{
				"id": "call1",
				"function": map[string]any{
					"name":      "search",
					"arguments": map[string]any{"a": 1, "b": 2},
				},
			},
		},
	}
	ctx := h.Start([]map[string]any{msg("user", "搜一下")}, "s")
	h.Delivered(ctx, m1)
	id := ctx.Identity

	// 第二次：arguments 是 JSON 字符串，键序 b,a
	m2 := map[string]any{
		"role":    "assistant",
		"content": "",
		"tool_calls": []any{
			map[string]any{
				"id": "call1",
				"function": map[string]any{
					"name":      "search",
					"arguments": `{"b":2,"a":1}`,
				},
			},
		},
	}
	ctx2 := h.Start([]map[string]any{
		msg("user", "搜一下"),
		m2,
		msg("user", "next"),
	}, "s")
	if ctx2 == nil {
		t.Fatal("应能识别")
	}
	if ctx2.Identity != id {
		t.Errorf("键序不同不该影响识别，期望 %s 实际 %s", id, ctx2.Identity)
	}
}

// stableJSON 必须对键序不敏感。
func TestStableJSONKeyOrder(t *testing.T) {
	a := map[string]any{"b": 2, "a": 1}
	b := map[string]any{"a": 1, "b": 2}
	if stableJSON(a) != stableJSON(b) {
		t.Errorf("键序不同应产出相同 JSON:\n%s\n%s", stableJSON(a), stableJSON(b))
	}
}

// 容量上限要触发淘汰，不能无限增长。
func TestConversationCapacity(t *testing.T) {
	h := NewConversationHistory()
	for i := 0; i < convCapacity+50; i++ {
		ctx := h.Start([]map[string]any{msg("user", string(rune('a'+i%26))+string(rune('0'+i%10)))}, "s")
		if ctx != nil {
			h.Delivered(ctx, msg("assistant", "r"))
		}
	}
	if h.Size() > convCapacity {
		t.Errorf("不应超过容量 %d，实际 %d", convCapacity, h.Size())
	}
}

// Clear 要能清空。
func TestConversationClear(t *testing.T) {
	h := NewConversationHistory()
	ctx := h.Start([]map[string]any{msg("user", "hi")}, "s")
	h.Delivered(ctx, msg("assistant", "r"))
	if h.Size() == 0 {
		t.Fatal("清空前应有条目")
	}
	h.Clear()
	if h.Size() != 0 {
		t.Errorf("Clear 后应为 0，实际 %d", h.Size())
	}
}
