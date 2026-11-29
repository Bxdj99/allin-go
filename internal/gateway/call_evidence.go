package gateway

import (
	"regexp"
	"strings"
)

// 请求诊断证据。
//
// 移植自上游 CallEvidence.java。
//
// 用途：把一次请求的关键事实（状态码、重试次数、耗时）冻结成结构化快照，
// 存进用量记录，供面板和诊断接口使用。
//
// 核心原则（上游注释原话）：
// **只放有界的事实，绝不放请求内容、请求头、工具名、凭据或重试决策。**
//
// 实现方式是**白名单 + 逐字段校验**：
// 每个字段都有明确的类型/范围/枚举约束，不合格的一律置 null，
// 而不是原样透传。这样即使上游塞进来脏数据，快照也是安全的。

// callEvidencePaths 是允许记录证据的路径白名单。
var callEvidencePaths = map[string]bool{
	"/api/test-model":      true,
	"/v1/chat/completions": true,
	"/v1/messages":         true,
	"/v1/responses":        true,
	"/responses":           true,
}

// callEvidenceEfforts 是允许的思考档位枚举。
var callEvidenceEfforts = map[string]bool{
	"none": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true,
	"extra-high": true, "extra-low": true,
}

// callEvidenceSources 是允许的失败来源枚举。
var callEvidenceSources = map[string]bool{
	"not_sent": true, "upstream": true, "send_unknown": true, "gateway_cooldown": true,
}

// callEvidenceStatuses 是允许的 Google 风格状态枚举。
var callEvidenceStatuses = map[string]bool{
	"RESOURCE_EXHAUSTED": true, "PERMISSION_DENIED": true, "UNAUTHENTICATED": true,
	"INVALID_ARGUMENT": true, "NOT_FOUND": true, "UNAVAILABLE": true,
	"INTERNAL": true, "DEADLINE_EXCEEDED": true, "FAILED_PRECONDITION": true,
	"ABORTED": true, "CANCELLED": true, "UNKNOWN": true, "OUT_OF_RANGE": true,
	"UNIMPLEMENTED": true, "DATA_LOSS": true,
}

// callEvidenceReasons 是允许的原因枚举。
var callEvidenceReasons = map[string]bool{
	"ACCESS_TOKEN_SCOPE_INSUFFICIENT": true, "RATE_LIMIT_EXCEEDED": true,
	"QUOTA_EXCEEDED": true, "SERVICE_DISABLED": true, "CONSUMER_INVALID": true,
	"LOCATION_POLICY_VIOLATED": true, "USER_PROJECT_DENIED": true,
	"ACCOUNT_STATE_INVALID": true,
}

// 各类值的格式约束。
var (
	uuidRe       = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)
	accountRefRe = regexp.MustCompile(`^acct-[a-f0-9]{24}$`)
	// 模型名允许的字符；同时必须不以 eyJ（JWT 前缀）或 sk-（API Key 前缀）开头
	safeModelRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/+-]{0,159}$`)
)

// CallEvidence 是一次请求的证据快照。
type CallEvidence struct {
	SchemaVersion int    `json:"schemaVersion"`
	Path          string `json:"path"`
	Method        string `json:"method"`
	Entry         string `json:"entry"`

	RequestID               *string `json:"requestId"`
	CooldownOriginRequestID *string `json:"cooldownOriginRequestId"`
	AccountRef              *string `json:"accountRef"`
	SentModel               *string `json:"sentModel"`

	MessageCount *int64 `json:"messageCount"`
	ToolCount    *int64 `json:"toolCount"`

	PhysicalSends        *int64 `json:"physicalSends"`
	UpstreamStatus       *int64 `json:"upstreamStatus"`
	CooldownOriginStatus *int64 `json:"cooldownOriginStatus"`

	UpstreamRetryAfterSeconds       *int64 `json:"upstreamRetryAfterSeconds"`
	CooldownOriginRetryAfterSeconds *int64 `json:"cooldownOriginRetryAfterSeconds"`

	CooldownOriginGoogleStatus *string `json:"cooldownOriginGoogleStatus"`
	LocalCooldownRemainingMS   *int64  `json:"localCooldownRemainingMs"`

	SystemPresent *bool `json:"systemPresent"`
	Stream        *bool `json:"stream"`

	Effort       *string `json:"effort"`
	Source       *string `json:"source"`
	GoogleStatus *string `json:"googleStatus"`
	GoogleReason *string `json:"googleReason"`

	ShapeStage string `json:"shapeStage"`
}

// evidenceUUID 校验并返回一个 UUID 字符串。
func evidenceUUID(s string) *string {
	if !uuidRe.MatchString(s) {
		return nil
	}
	return &s
}

// evidenceAccountRef 校验账号引用格式。
func evidenceAccountRef(s string) *string {
	if !accountRefRe.MatchString(s) {
		return nil
	}
	return &s
}

// evidenceModel 校验模型名安全性。
//
// 关键：拒绝以 eyJ（JWT 前缀）或 sk-（API Key 前缀）开头的值 ——
// 防止有人把凭据当模型名塞进来。
func evidenceModel(s string) *string {
	if !safeModelRe.MatchString(s) {
		return nil
	}
	if strings.HasPrefix(s, "eyJ") || strings.HasPrefix(s, "sk-") {
		return nil
	}
	return &s
}

// evidenceNumber 取一个有界非负整数。
func evidenceNumber(v any, max int64) *int64 {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	default:
		return nil
	}
	i := int64(f)
	if f != float64(i) || i < 0 || i > max {
		return nil
	}
	return &i
}

// evidenceHTTPStatus 取一个合法 HTTP 状态码。
func evidenceHTTPStatus(v any) *int64 {
	n := evidenceNumber(v, 599)
	if n == nil || *n < 100 {
		return nil
	}
	return n
}

// evidenceEnum 校验枚举值。
func evidenceEnum(s string, allowed map[string]bool) *string {
	if !allowed[s] {
		return nil
	}
	return &s
}

// ParseCallEvidence 从外部输入解析并净化一个证据快照。
//
// 返回 nil 表示输入不合法（schemaVersion 不是 1、路径不在白名单、方法不是 POST）。
//
// 每个字段都会经过类型/范围/枚举校验，不合格的置 nil 而不是原样保留。
func ParseCallEvidence(input map[string]any) *CallEvidence {
	if input == nil {
		return nil
	}
	if evidenceNumber(input["schemaVersion"], 100) == nil {
		return nil
	}
	if v, ok := input["schemaVersion"].(float64); !ok || v != 1 {
		return nil
	}
	path, _ := input["path"].(string)
	method, _ := input["method"].(string)
	if !callEvidencePaths[path] || method != "POST" {
		return nil
	}

	out := &CallEvidence{
		SchemaVersion: 1,
		Path:          path,
		Method:        method,
		Entry:         "model-api",
		ShapeStage:    "normalized_request",
	}
	if path == "/api/test-model" {
		out.Entry = "panel-test"
	}

	if s, ok := input["requestId"].(string); ok {
		out.RequestID = evidenceUUID(s)
	}
	if s, ok := input["cooldownOriginRequestId"].(string); ok {
		out.CooldownOriginRequestID = evidenceUUID(s)
	}
	if s, ok := input["accountRef"].(string); ok {
		out.AccountRef = evidenceAccountRef(s)
	}
	if s, ok := input["sentModel"].(string); ok {
		out.SentModel = evidenceModel(s)
	}

	out.MessageCount = evidenceNumber(input["messageCount"], 1000000)
	out.ToolCount = evidenceNumber(input["toolCount"], 1000000)
	out.PhysicalSends = evidenceNumber(input["physicalSends"], 8)
	out.UpstreamStatus = evidenceHTTPStatus(input["upstreamStatus"])
	out.CooldownOriginStatus = evidenceHTTPStatus(input["cooldownOriginStatus"])
	out.UpstreamRetryAfterSeconds = evidenceNumber(input["upstreamRetryAfterSeconds"], 21600)
	out.CooldownOriginRetryAfterSeconds = evidenceNumber(input["cooldownOriginRetryAfterSeconds"], 21600)
	out.LocalCooldownRemainingMS = evidenceNumber(input["localCooldownRemainingMS"], 21600000)

	if s, ok := input["cooldownOriginGoogleStatus"].(string); ok {
		out.CooldownOriginGoogleStatus = evidenceEnum(s, callEvidenceStatuses)
	}
	if b, ok := input["systemPresent"].(bool); ok {
		out.SystemPresent = &b
	}
	if b, ok := input["stream"].(bool); ok {
		out.Stream = &b
	}
	if s, ok := input["effort"].(string); ok {
		out.Effort = evidenceEnum(s, callEvidenceEfforts)
	}
	if s, ok := input["source"].(string); ok {
		out.Source = evidenceEnum(s, callEvidenceSources)
	}
	if s, ok := input["googleStatus"].(string); ok {
		out.GoogleStatus = evidenceEnum(s, callEvidenceStatuses)
	}
	if s, ok := input["googleReason"].(string); ok {
		out.GoogleReason = evidenceEnum(s, callEvidenceReasons)
	}
	return out
}

// CallEvidenceBuilder 在请求过程中累积事实。
type CallEvidenceBuilder struct {
	ev *CallEvidence
	// shaped 标记「请求形状已记录过」—— Shape 只生效一次
	shaped bool
	frozen bool
}

// NewCallEvidenceBuilder 创建证据构造器。
func NewCallEvidenceBuilder(path, method, requestID, accountRef string) *CallEvidenceBuilder {
	if !callEvidencePaths[path] || method != "POST" {
		return nil
	}
	entry := "model-api"
	if path == "/api/test-model" {
		entry = "panel-test"
	}
	sends := int64(0)
	src := "not_sent"
	ev := &CallEvidence{
		SchemaVersion: 1, Path: path, Method: method, Entry: entry,
		RequestID:     evidenceUUID(requestID),
		AccountRef:    evidenceAccountRef(accountRef),
		PhysicalSends: &sends,
		Source:        &src,
		ShapeStage:    "normalized_request",
	}
	return &CallEvidenceBuilder{ev: ev}
}

// Shape 记录请求形状（消息数、工具数、是否有 system、思考档位）。
//
// 只在第一次调用时生效（冻结语义）。
func (b *CallEvidenceBuilder) Shape(payload map[string]any, stream bool) {
	if b == nil || b.frozen || b.shaped || b.ev == nil {
		return
	}
	b.shaped = true
	system := false
	if _, has := payload["system"]; has {
		system = true
	}
	var msgCount, toolCount int64
	if msgs, ok := payload["messages"].([]any); ok {
		msgCount = int64(len(msgs))
		for _, m := range msgs {
			if mm, ok := m.(map[string]any); ok {
				if role, _ := mm["role"].(string); role == "system" || role == "developer" {
					system = true
				}
			}
		}
	}
	if tools, ok := payload["tools"].([]any); ok {
		toolCount = int64(len(tools))
	}
	b.ev.MessageCount = &msgCount
	b.ev.ToolCount = &toolCount
	b.ev.SystemPresent = &system
	b.ev.Stream = &stream

	// 思考档位：先看 reasoning_effort，再看 reasoning.effort
	effort, _ := payload["reasoning_effort"].(string)
	if effort == "" {
		if r, ok := payload["reasoning"].(map[string]any); ok {
			effort, _ = r["effort"].(string)
		}
	}
	if effort != "" {
		b.ev.Effort = evidenceEnum(effort, callEvidenceEfforts)
	}
}

// MarkSend 记录一次实际发出的上游请求。
func (b *CallEvidenceBuilder) MarkSend() {
	if b == nil || b.ev == nil || b.ev.PhysicalSends == nil {
		return
	}
	*b.ev.PhysicalSends++
}

// SetUpstreamStatus 记录上游状态码。
func (b *CallEvidenceBuilder) SetUpstreamStatus(status int) {
	if b == nil || b.ev == nil {
		return
	}
	v := int64(status)
	b.ev.UpstreamStatus = &v
}

// SetSource 记录失败来源。
func (b *CallEvidenceBuilder) SetSource(source string) {
	if b == nil || b.ev == nil {
		return
	}
	b.ev.Source = evidenceEnum(source, callEvidenceSources)
}

// Freeze 冻结证据，返回快照。
func (b *CallEvidenceBuilder) Freeze() *CallEvidence {
	if b == nil || b.ev == nil {
		return nil
	}
	b.frozen = true
	return b.ev
}
