package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
)

// 无状态对话的谱系识别。
//
// 移植自上游 ConversationHistory.java。
//
// 解决的问题：有些客户端每轮只发当前这一条消息，不带完整历史。
// 网关如果想做「同一对话固定绑一个账号」（保住上游前缀缓存），
// 就必须能从「这一条消息 + 已知历史」推断出它属于哪个对话。
//
// 做法：把「消息前缀」做成 HMAC 摘要当键。
//   - 客户端发来 [m1, m2, m3] 时，网关逐条累加并算摘要；
//     只要某个 assistant 位置的摘要命中过缓存，就说明这条链是见过的。
//   - 命中且 identity 唯一 → 认出谱系，继续用同一个账号。
//   - 命中但 identity 为空 → 说明历史上出现过分叉，**判定 ambiguous，不猜**。
//
// 三条硬规则（照抄上游）：
//  1. 摘要用 HMAC-SHA256，密钥进程内随机 —— 不落盘、不外泄，也不怕被反推。
//  2. 分叉（同一前缀对应多个谱系）时把 identity 置空，之后一律判 ambiguous。
//     宁可认不出，也不能认错 —— 认错会把 A 对话的历史串到 B 对话上。
//  3. 预占（reserve）与放弃（abandon）：请求发出前先占位，失败则撤回，
//     避免「发失败了却留下一个假历史」。

const (
	// convMaxMessages 是单次对话允许的最大消息数。
	convMaxMessages = 512
	// convMaxBytes 是历史序列化后的字节上限。
	convMaxBytes = 1024 * 1024
	// convCapacity 是缓存条目上限（LRU 淘汰）。
	convCapacity = 4096
	// convTTL 是条目存活时间。
	convTTL = 30 * 24 * time.Hour
	// convMaxProvisional 是单次请求最多预占多少个键。
	convMaxProvisional = 32
)

// ConversationContext 是一次请求识别出的对话上下文。
type ConversationContext struct {
	// Identity 是谱系标识。命中缓存时是原有值，首次出现时是新生成的。
	Identity string
	// Scope 是隔离域（一般用「供应商/账号」），防止跨账号串历史。
	Scope string
	// History 是规范化后的历史消息。
	History []map[string]any
	// Reservation 是本次预占的随机标识，用于 abandon 时精确撤回。
	Reservation string
	// ProvisionalKeys 是本次预占的缓存键。
	ProvisionalKeys []string
	// MatchedPending 表示命中的条目是别人预占中的（尚未确认）。
	MatchedPending bool
}

// convEntry 是一条缓存记录。
type convEntry struct {
	identity     string
	at           time.Time
	pendingOwner string
}

// ConversationHistory 是对话谱系缓存。
type ConversationHistory struct {
	mu      sync.Mutex
	secret  []byte
	entries map[string]*convEntry
	// order 用于 LRU：越靠后越新。
	order []string
}

// NewConversationHistory 创建缓存。
func NewConversationHistory() *ConversationHistory {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		// 取不到真随机就退回时间派生的值：摘要只用于内部识别，
		// 不是密码学保护，但仍要避免固定密钥。
		seed := time.Now().UnixNano()
		for i := range secret {
			secret[i] = byte(seed >> uint((i%8)*8))
			seed = seed*6364136223846793005 + 1442695040888963407
		}
	}
	return &ConversationHistory{secret: secret, entries: map[string]*convEntry{}}
}

// Clear 清空缓存。
func (h *ConversationHistory) Clear() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = map[string]*convEntry{}
	h.order = nil
}

// digest 计算「scope + 历史」的 HMAC 摘要。
func (h *ConversationHistory) digest(scope string, history []map[string]any) string {
	mac := hmac.New(sha256.New, h.secret)
	mac.Write([]byte(scope))
	mac.Write([]byte{0})
	mac.Write([]byte(stableJSON(history)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Start 从消息列表识别对话上下文。
//
// 返回 nil 表示无法识别（消息过多、超大、格式不支持、或存在分叉）。
func (h *ConversationHistory) Start(messages []map[string]any, scope string) *ConversationContext {
	if len(messages) == 0 || len(messages) > convMaxMessages {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	// 清理过期条目
	now := time.Now()
	for k, e := range h.entries {
		if now.Sub(e.at) > convTTL || now.Before(e.at) {
			delete(h.entries, k)
			h.removeOrderLocked(k)
		}
	}

	history := make([]map[string]any, 0, len(messages))
	identity := ""
	ambiguous := false
	pending := false
	size := 0

	for _, original := range messages {
		role, _ := original["role"].(string)
		if role == "system" || role == "developer" {
			continue
		}
		msg := canonicalMessage(original)
		if msg == nil {
			return nil
		}
		b, _ := json.Marshal(msg)
		size += len(b)
		if size > convMaxBytes {
			return nil
		}
		history = append(history, msg)

		// 只在 assistant 位置查缓存：前缀到 assistant 结束才算「完整一轮」
		if role == "assistant" {
			lookup := h.digest(scope, history)
			if known, ok := h.entries[lookup]; ok {
				identity = known.identity
				// identity 为空 = 这个前缀历史上出现过分叉
				ambiguous = identity == ""
				pending = known.pendingOwner != ""
			}
		}
	}

	if len(history) == 0 || ambiguous {
		return nil
	}
	if identity == "" {
		identity = "lineage:" + randomID()
	}
	return &ConversationContext{
		Identity:       identity,
		Scope:          scope,
		History:        history,
		Reservation:    randomID(),
		MatchedPending: pending,
	}
}

// Delivered 记录「这一轮已成功返回」，把新前缀写进缓存。
func (h *ConversationHistory) Delivered(ctx *ConversationContext, assistant map[string]any) {
	if ctx == nil || assistant == nil {
		return
	}
	normalized := canonicalMessage(assistant)
	if normalized == nil {
		return
	}
	history := append(append([]map[string]any{}, ctx.History...), normalized)
	if len(history) > convMaxMessages {
		return
	}
	if b, _ := json.Marshal(history); len(b) > convMaxBytes {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	key := h.digest(ctx.Scope, history)
	now := time.Now()
	if old, ok := h.entries[key]; ok {
		// 同一个前缀出现不同谱系 → 分叉，置空 identity
		if old.identity != ctx.Identity {
			old.identity = ""
		}
		old.at = now
		old.pendingOwner = ""
		h.touchOrderLocked(key)
		return
	}
	h.evictIfNeededLocked()
	h.entries[key] = &convEntry{identity: ctx.Identity, at: now}
	h.touchOrderLocked(key)
}

// Reserve 预占「这一轮即将返回的前缀」，但还没确认成功。
//
// 好处：如果同一对话的下一个请求在本次响应写回之前就到达，
// 也能被认出属于同一谱系。
func (h *ConversationHistory) Reserve(ctx *ConversationContext, assistant map[string]any) {
	if ctx == nil || assistant == nil || len(ctx.ProvisionalKeys) >= convMaxProvisional {
		return
	}
	normalized := canonicalMessage(assistant)
	if normalized == nil {
		return
	}
	history := append(append([]map[string]any{}, ctx.History...), normalized)
	if len(history) > convMaxMessages {
		return
	}
	if b, _ := json.Marshal(history); len(b) > convMaxBytes {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	key := h.digest(ctx.Scope, history)
	if known, ok := h.entries[key]; ok {
		if known.identity != ctx.Identity {
			known.identity = ""
			known.pendingOwner = ""
		}
		return
	}
	h.evictIfNeededLocked()
	h.entries[key] = &convEntry{
		identity:     ctx.Identity,
		at:           time.Now(),
		pendingOwner: ctx.Reservation,
	}
	h.touchOrderLocked(key)
	ctx.ProvisionalKeys = append(ctx.ProvisionalKeys, key)
}

// Abandon 撤回本次预占（请求失败时调用）。
func (h *ConversationHistory) Abandon(ctx *ConversationContext) {
	if ctx == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, key := range ctx.ProvisionalKeys {
		if known, ok := h.entries[key]; ok && known.pendingOwner == ctx.Reservation {
			delete(h.entries, key)
			h.removeOrderLocked(key)
		}
	}
	ctx.ProvisionalKeys = nil
}

// evictIfNeededLocked 容量满时按 LRU 淘汰最旧的。调用方必须持锁。
func (h *ConversationHistory) evictIfNeededLocked() {
	if len(h.entries) < convCapacity {
		return
	}
	for len(h.order) > 0 {
		oldest := h.order[0]
		h.order = h.order[1:]
		if _, ok := h.entries[oldest]; ok {
			delete(h.entries, oldest)
			return
		}
	}
}

// touchOrderLocked 把 key 移到 order 末尾。调用方必须持锁。
func (h *ConversationHistory) touchOrderLocked(key string) {
	h.removeOrderLocked(key)
	h.order = append(h.order, key)
}

// removeOrderLocked 从 order 里删掉 key。调用方必须持锁。
func (h *ConversationHistory) removeOrderLocked(key string) {
	for i, k := range h.order {
		if k == key {
			h.order = append(h.order[:i], h.order[i+1:]...)
			return
		}
	}
}

// Size 返回当前缓存条目数，供诊断用。
func (h *ConversationHistory) Size() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.entries)
}

// ---------------------------------------------------------------------------
// 规范化
// ---------------------------------------------------------------------------

// canonicalMessage 把一条消息规范化成可比较的形式。
//
// 返回 nil 表示这条消息不支持（含无法提取的富文本块等）。
func canonicalMessage(message map[string]any) map[string]any {
	if message == nil {
		return nil
	}
	role, _ := message["role"].(string)
	if role != "user" && role != "assistant" && role != "tool" {
		return nil
	}
	content, ok := messageText(message["content"])
	if !ok {
		return nil
	}
	out := map[string]any{"role": role, "content": content}
	if role == "tool" {
		id, _ := message["tool_call_id"].(string)
		out["tool_call_id"] = id
	}

	// 工具调用：OpenAI 的 tool_calls，或 Anthropic 的 content 里的 tool_use
	calls, _ := message["tool_calls"].([]any)
	blocks, _ := message["content"].([]any)
	if calls == nil && blocks != nil {
		calls = []any{}
		for _, b := range blocks {
			block, ok := b.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := block["type"].(string); t == "tool_use" {
				calls = append(calls, map[string]any{
					"id": block["id"],
					"function": map[string]any{
						"name":      block["name"],
						"arguments": block["input"],
					},
				})
			}
		}
	}
	if len(calls) > 0 {
		normalized := make([]map[string]any, 0, len(calls))
		for _, c := range calls {
			call, ok := c.(map[string]any)
			if !ok {
				return nil
			}
			fn, ok := call["function"].(map[string]any)
			if !ok {
				return nil
			}
			args := fn["arguments"]
			// arguments 可能是 JSON 字符串，要解析成对象再排序，
			// 否则键序不同会被当成不同消息
			if s, isStr := args.(string); isStr {
				var parsed any
				if json.Unmarshal([]byte(s), &parsed) == nil {
					args = parsed
				}
			}
			id, _ := call["id"].(string)
			name, _ := fn["name"].(string)
			normalized = append(normalized, map[string]any{
				"id":        id,
				"name":      name,
				"arguments": orderedValue(args),
			})
		}
		out["tool_calls"] = normalized
	}
	return out
}

// messageText 提取消息正文。
//
// 返回 ok=false 表示含不支持的块（图片、未知类型等）——
// 这种消息无法安全比较，宁可不进缓存。
func messageText(content any) (string, bool) {
	if content == nil {
		return "", true
	}
	if s, ok := content.(string); ok {
		return s, true
	}
	blocks, ok := content.([]any)
	if !ok {
		return "", false
	}
	var sb strings.Builder
	for _, b := range blocks {
		block, ok := b.(map[string]any)
		if !ok {
			return "", false
		}
		t, _ := block["type"].(string)
		switch t {
		case "text", "input_text", "output_text":
			s, _ := block["text"].(string)
			sb.WriteString(s)
		case "tool_use", "thinking":
			// 这两类不含正文，跳过但不判失败
		default:
			// 图片等：不支持
			return "", false
		}
	}
	return sb.String(), true
}

// stableJSON 把值序列化成键序稳定的 JSON。
//
// 必须稳定：摘要就是拿它算的，键序一变摘要就变，
// 同一对话会被认成两个。
func stableJSON(v any) string {
	var sb strings.Builder
	writeStableJSON(&sb, v)
	return sb.String()
}

func writeStableJSON(sb *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		sb.WriteString("null")
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		sb.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			sb.Write(kb)
			sb.WriteByte(':')
			writeStableJSON(sb, x[k])
		}
		sb.WriteByte('}')
	case []any:
		sb.WriteByte('[')
		for i, it := range x {
			if i > 0 {
				sb.WriteByte(',')
			}
			writeStableJSON(sb, it)
		}
		sb.WriteByte(']')
	case []map[string]any:
		sb.WriteByte('[')
		for i, it := range x {
			if i > 0 {
				sb.WriteByte(',')
			}
			writeStableJSON(sb, it)
		}
		sb.WriteByte(']')
	default:
		b, _ := json.Marshal(x)
		sb.Write(b)
	}
}

// orderedValue 递归地把 map 的键排序（返回新对象）。
func orderedValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(x))
		for _, k := range keys {
			out[k] = orderedValue(x[k])
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, it := range x {
			out[i] = orderedValue(it)
		}
		return out
	}
	return v
}

// randomID 生成一个随机标识。
func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		seed := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(seed >> uint((i%8)*8))
			seed = seed*6364136223846793005 + 1442695040888963407
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:])
}
