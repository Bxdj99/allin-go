package gateway

import (
	"strings"
	"testing"
)

// 合法输入要能解析。
func TestParseCallEvidenceOK(t *testing.T) {
	in := map[string]any{
		"schemaVersion": float64(1),
		"path":          "/v1/chat/completions",
		"method":        "POST",
		"requestId":     "550e8400-e29b-41d4-a716-446655440000",
		"sentModel":     "deepseek-v4.1-flash",
		"messageCount":  float64(5),
		"stream":        true,
	}
	ev := ParseCallEvidence(in)
	if ev == nil {
		t.Fatal("应能解析")
	}
	if ev.Path != "/v1/chat/completions" {
		t.Errorf("path 不对: %q", ev.Path)
	}
	if ev.Entry != "model-api" {
		t.Errorf("entry 应为 model-api，实际 %q", ev.Entry)
	}
	if ev.RequestID == nil || *ev.RequestID != "550e8400-e29b-41d4-a716-446655440000" {
		t.Errorf("requestId 不对: %v", ev.RequestID)
	}
	if ev.SentModel == nil || *ev.SentModel != "deepseek-v4.1-flash" {
		t.Errorf("sentModel 不对: %v", ev.SentModel)
	}
}

// 非白名单路径要拒绝。
func TestParseCallEvidenceRejectsPath(t *testing.T) {
	for _, path := range []string{"/v1/models", "/api/accounts", "/evil"} {
		in := map[string]any{
			"schemaVersion": float64(1),
			"path":          path,
			"method":        "POST",
		}
		if ev := ParseCallEvidence(in); ev != nil {
			t.Errorf("%q 应被拒绝", path)
		}
	}
}

// 非 POST 要拒绝。
func TestParseCallEvidenceRejectsMethod(t *testing.T) {
	in := map[string]any{
		"schemaVersion": float64(1),
		"path":          "/v1/chat/completions",
		"method":        "GET",
	}
	if ev := ParseCallEvidence(in); ev != nil {
		t.Error("GET 应被拒绝")
	}
}

// schemaVersion 必须是 1。
func TestParseCallEvidenceSchemaVersion(t *testing.T) {
	for _, v := range []any{float64(2), float64(0), "1", nil} {
		in := map[string]any{
			"schemaVersion": v,
			"path":          "/v1/chat/completions",
			"method":        "POST",
		}
		if ev := ParseCallEvidence(in); ev != nil {
			t.Errorf("schemaVersion=%v 应被拒绝", v)
		}
	}
}

// 关键：模型名不能是凭据。
func TestParseCallEvidenceRejectsCredentialAsModel(t *testing.T) {
	for _, m := range []string{
		"eyJhbGciOiJSUzI1NiIs", // JWT 前缀
		"sk-abcdefghijklmnop",  // API Key 前缀
	} {
		in := map[string]any{
			"schemaVersion": float64(1),
			"path":          "/v1/chat/completions",
			"method":        "POST",
			"sentModel":     m,
		}
		ev := ParseCallEvidence(in)
		if ev != nil && ev.SentModel != nil {
			t.Errorf("%q 不该被当模型名接受", m)
		}
	}
}

// 非法 UUID 要置 null。
func TestParseCallEvidenceInvalidUUID(t *testing.T) {
	in := map[string]any{
		"schemaVersion": float64(1),
		"path":          "/v1/chat/completions",
		"method":        "POST",
		"requestId":     "not-a-uuid",
	}
	ev := ParseCallEvidence(in)
	if ev.RequestID != nil {
		t.Errorf("非法 UUID 应为 nil，实际 %v", *ev.RequestID)
	}
}

// 非法账号引用要置 null。
func TestParseCallEvidenceInvalidAccountRef(t *testing.T) {
	in := map[string]any{
		"schemaVersion": float64(1),
		"path":          "/v1/chat/completions",
		"method":        "POST",
		"accountRef":    "real-email@example.com",
	}
	ev := ParseCallEvidence(in)
	if ev.AccountRef != nil {
		t.Errorf("非法引用应为 nil，实际 %v", *ev.AccountRef)
	}
	// 合法格式要接受
	in["accountRef"] = "acct-0123456789abcdef01234567"
	ev = ParseCallEvidence(in)
	if ev.AccountRef == nil {
		t.Error("合法引用应接受")
	}
}

// 数值超界要置 null。
func TestParseCallEvidenceNumberBounds(t *testing.T) {
	in := map[string]any{
		"schemaVersion": float64(1),
		"path":          "/v1/chat/completions",
		"method":        "POST",
		"physicalSends": float64(99), // 上限 8
		"messageCount":  float64(-1),
		"toolCount":     float64(1.5),
	}
	ev := ParseCallEvidence(in)
	if ev.PhysicalSends != nil {
		t.Error("超界应置 nil")
	}
	if ev.MessageCount != nil {
		t.Error("负数应置 nil")
	}
	if ev.ToolCount != nil {
		t.Error("小数应置 nil")
	}
}

// HTTP 状态码必须 >= 100。
func TestParseCallEvidenceHTTPStatus(t *testing.T) {
	in := map[string]any{
		"schemaVersion":  float64(1),
		"path":           "/v1/chat/completions",
		"method":         "POST",
		"upstreamStatus": float64(50), // 小于 100
	}
	ev := ParseCallEvidence(in)
	if ev.UpstreamStatus != nil {
		t.Error("小于 100 的状态码应置 nil")
	}
	in["upstreamStatus"] = float64(429)
	ev = ParseCallEvidence(in)
	if ev.UpstreamStatus == nil || *ev.UpstreamStatus != 429 {
		t.Error("429 应接受")
	}
}

// 枚举字段要校验。
func TestParseCallEvidenceEnums(t *testing.T) {
	in := map[string]any{
		"schemaVersion": float64(1),
		"path":          "/v1/chat/completions",
		"method":        "POST",
		"effort":        "high",
		"source":        "upstream",
		"googleStatus":  "RESOURCE_EXHAUSTED",
		"googleReason":  "QUOTA_EXCEEDED",
	}
	ev := ParseCallEvidence(in)
	if ev.Effort == nil || *ev.Effort != "high" {
		t.Errorf("effort 应接受 high，实际 %v", ev.Effort)
	}
	if ev.Source == nil || *ev.Source != "upstream" {
		t.Errorf("source 应接受 upstream，实际 %v", ev.Source)
	}

	// 非法枚举
	in2 := map[string]any{
		"schemaVersion": float64(1),
		"path":          "/v1/chat/completions",
		"method":        "POST",
		"effort":        "insane",
		"source":        "made_up",
	}
	ev2 := ParseCallEvidence(in2)
	if ev2.Effort != nil {
		t.Error("非法 effort 应置 nil")
	}
	if ev2.Source != nil {
		t.Error("非法 source 应置 nil")
	}
}

// test-model 路径的 entry 应为 panel-test。
func TestParseCallEvidenceTestModelEntry(t *testing.T) {
	in := map[string]any{
		"schemaVersion": float64(1),
		"path":          "/api/test-model",
		"method":        "POST",
	}
	ev := ParseCallEvidence(in)
	if ev == nil {
		t.Fatal("应能解析")
	}
	if ev.Entry != "panel-test" {
		t.Errorf("entry 应为 panel-test，实际 %q", ev.Entry)
	}
}

// Builder：Shape 只生效一次。
func TestCallEvidenceBuilderShapeOnce(t *testing.T) {
	b := NewCallEvidenceBuilder("/v1/chat/completions", "POST", "", "")
	if b == nil {
		t.Fatal("应创建成功")
	}
	b.Shape(map[string]any{
		"messages": []any{map[string]any{"role": "user"}},
		"stream":   true,
	}, true)
	first := *b.ev.MessageCount

	// 第二次不该改
	b.Shape(map[string]any{
		"messages": []any{
			map[string]any{"role": "user"},
			map[string]any{"role": "user"},
			map[string]any{"role": "user"},
		},
	}, false)
	if *b.ev.MessageCount != first {
		t.Errorf("Shape 应只生效一次，实际 %d vs %d", *b.ev.MessageCount, first)
	}
}

// Builder：Shape 能识别 system。
func TestCallEvidenceBuilderDetectsSystem(t *testing.T) {
	b := NewCallEvidenceBuilder("/v1/chat/completions", "POST", "", "")
	b.Shape(map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "you are helpful"},
			map[string]any{"role": "user", "content": "hi"},
		},
	}, false)
	if b.ev.SystemPresent == nil || !*b.ev.SystemPresent {
		t.Error("应识别出 system")
	}
	if b.ev.MessageCount == nil || *b.ev.MessageCount != 2 {
		t.Errorf("消息数应为 2，实际 %v", b.ev.MessageCount)
	}
}

// Builder：MarkSend 累加。
func TestCallEvidenceBuilderMarkSend(t *testing.T) {
	b := NewCallEvidenceBuilder("/v1/chat/completions", "POST", "", "")
	if b.ev.PhysicalSends == nil || *b.ev.PhysicalSends != 0 {
		t.Fatal("初始应为 0")
	}
	b.MarkSend()
	b.MarkSend()
	if *b.ev.PhysicalSends != 2 {
		t.Errorf("应为 2，实际 %d", *b.ev.PhysicalSends)
	}
}

// Builder：非白名单路径返回 nil。
func TestCallEvidenceBuilderRejectsPath(t *testing.T) {
	if b := NewCallEvidenceBuilder("/v1/models", "POST", "", ""); b != nil {
		t.Error("非白名单路径应返回 nil")
	}
}

// Builder：Freeze 后 Shape 不再生效。
func TestCallEvidenceBuilderFreeze(t *testing.T) {
	b := NewCallEvidenceBuilder("/v1/chat/completions", "POST", "", "")
	b.Shape(map[string]any{"messages": []any{}}, true)
	ev := b.Freeze()
	if ev == nil {
		t.Fatal("Freeze 应返回快照")
	}
	// 冻结后再 Shape 不该改
	b.Shape(map[string]any{"messages": []any{map[string]any{}, map[string]any{}}}, false)
	if *ev.MessageCount != 0 {
		t.Error("冻结后不该再改")
	}
}

var _ = strings.TrimSpace
