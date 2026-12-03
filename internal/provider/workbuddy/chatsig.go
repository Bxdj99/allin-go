package workbuddy

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
)

// Chat 工具签名恢复。
//
// 背景（上游 1.2.162/1.2.174）：WorkBuddy 的 Chat 工具回传需要 assistant
// 消息带上游签发的 extra_fields（含 reasoning_detail.content_signature）。
// 客户端做多轮工具调用时，把上一轮 assistant 消息原样回传，但**extra_fields
// 会被客户端丢掉**（它不是 OpenAI 标准字段，多数客户端不认识就扔了）。
// 结果第二轮上游判「签名缺失」直接拒。
//
// 解法：网关自己记住「这一轮的工具调用 → extra_fields」的对应关系，
// 下一轮请求进来时按 tool_call id 集合把 extra_fields 补回去。
//
// 约束（照抄上游）：
//   - 键 = scope + 排序后的 tool_call id 集合
//   - TTL 20 分钟，最多 64 轮，单轮字段最多 64KB
//   - 只有 tool_call id 完全相同才复用（不同的调用绝不复用签名）
//   - 客户端已经带了 extra_fields 就不动（尊重客户端的）
//   - 客户端的 reasoning 与记录的不一致也不动（说明不是同一轮）

const (
	chatSigMaxTurns = 64
	chatSigMaxChars = 65536
	chatSigMaxIDs   = 64
	chatSigTTL      = 20 * time.Minute
)

type chatSigTurn struct {
	fields    string
	reasoning string
	created   time.Time
}

// ChatSignatures 是按 scope 隔离的签名缓存。
type ChatSignatures struct {
	mu    sync.Mutex
	turns map[string]*chatSigTurn
	order []string
}

// NewChatSignatures 构造一个签名缓存。
func NewChatSignatures() *ChatSignatures {
	return &ChatSignatures{turns: map[string]*chatSigTurn{}}
}

// sigKey 生成缓存键：scope + 排序后的 id 集合。
func sigKey(scope string, ids []string) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	return scope + "\x00" + strings.Join(sorted, ",")
}

// collectCallIDs 从一条 assistant 消息里取全部 tool_call id。
// 返回 ok=false 表示这条消息的调用结构不可用（id 太长或太多）。
func collectCallIDs(msg map[string]json.RawMessage) ([]string, bool) {
	raw, ok := msg["tool_calls"]
	if !ok {
		return nil, true
	}
	var calls []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return nil, false
	}
	ids := make([]string, 0, len(calls))
	seen := map[string]bool{}
	for _, c := range calls {
		if c.ID == "" {
			continue
		}
		if len(c.ID) > 256 {
			return nil, false
		}
		if seen[c.ID] {
			continue
		}
		if len(ids) >= chatSigMaxIDs {
			return nil, false
		}
		seen[c.ID] = true
		ids = append(ids, c.ID)
	}
	return ids, true
}

// Restore 把记住的 extra_fields 补回请求体里的 assistant 消息。
//
// 返回新的请求体；没有任何改动时原样返回（changed=false）。
func (c *ChatSignatures) Restore(scope string, body []byte) ([]byte, bool) {
	if c == nil || scope == "" || len(body) == 0 {
		return body, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body, false
	}
	rawMsgs, ok := m["messages"]
	if !ok {
		return body, false
	}
	var msgs []json.RawMessage
	if json.Unmarshal(rawMsgs, &msgs) != nil {
		return body, false
	}

	changed := false
	for i, rawMsg := range msgs {
		var msg map[string]json.RawMessage
		if json.Unmarshal(rawMsg, &msg) != nil {
			continue
		}
		var role string
		_ = json.Unmarshal(msg["role"], &role)
		if role != "assistant" {
			continue
		}
		// 客户端自己带了 extra_fields 就不动。
		if _, has := msg["extra_fields"]; has {
			continue
		}
		ids, ok := collectCallIDs(msg)
		if !ok || len(ids) == 0 {
			continue
		}

		key := sigKey(scope, ids)
		c.mu.Lock()
		turn := c.turns[key]
		if turn != nil && time.Since(turn.created) > chatSigTTL {
			c.removeLocked(key)
			turn = nil
		}
		c.mu.Unlock()
		if turn == nil {
			continue
		}

		// reasoning 不一致说明不是同一轮，不复用。
		var reasoning string
		if r, has := msg["reasoning"]; has {
			_ = json.Unmarshal(r, &reasoning)
		}
		if reasoning != "" && reasoning != turn.reasoning {
			continue
		}

		msg["extra_fields"] = json.RawMessage(turn.fields)
		if reasoning == "" && turn.reasoning != "" {
			if r, err := json.Marshal(turn.reasoning); err == nil {
				msg["reasoning"] = r
			}
		}
		if nb, err := json.Marshal(msg); err == nil {
			msgs[i] = nb
			changed = true
		}
	}

	if !changed {
		return body, false
	}
	nb, err := json.Marshal(msgs)
	if err != nil {
		return body, false
	}
	m["messages"] = nb
	out, err := json.Marshal(m)
	if err != nil {
		return body, false
	}
	return out, true
}

// Remember 记住一轮的签名。
func (c *ChatSignatures) Remember(scope string, ids []string, fields string, reasoning string) {
	if c == nil || scope == "" || len(ids) == 0 || fields == "" {
		return
	}
	if len(fields) > chatSigMaxChars || len(reasoning) > chatSigMaxChars {
		return
	}
	key := sigKey(scope, ids)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.turns[key] = &chatSigTurn{fields: fields, reasoning: reasoning, created: time.Now()}
	c.order = append(c.order, key)
	for len(c.turns) > chatSigMaxTurns {
		if len(c.order) == 0 {
			break
		}
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.turns, oldest)
	}
}

func (c *ChatSignatures) removeLocked(key string) {
	delete(c.turns, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

// Tap 采集一轮流式响应里的签名。
//
// 用法：把上游每帧的 data 喂给 Feed；流结束时调 Finish 落库。
type Tap struct {
	owner     *ChatSignatures
	scope     string
	ids       []string
	fields    map[string]any
	reasoning strings.Builder
	complete  bool
	ended     bool
}

// NewTap 开一轮采集。
func (c *ChatSignatures) NewTap(scope string) *Tap {
	if c == nil || scope == "" {
		return nil
	}
	return &Tap{owner: c, scope: scope, fields: map[string]any{}}
}

// Feed 喂一帧上游 SSE 的 data。
func (t *Tap) Feed(data string) {
	if t == nil || t.ended {
		return
	}
	if data == "[DONE]" {
		t.ended = true
		return
	}
	if len(data) > chatSigMaxChars*16 {
		t.ended = true
		return
	}
	var frame map[string]any
	if json.Unmarshal([]byte(data), &frame) != nil {
		t.ended = true
		return
	}
	if _, hasErr := frame["error"]; hasErr && frame["error"] != nil {
		t.ended = true
		return
	}
	choices, _ := frame["choices"].([]any)
	for _, rawChoice := range choices {
		choice, _ := rawChoice.(map[string]any)
		if choice == nil {
			continue
		}
		if idx, ok := choice["index"]; ok {
			if f, isNum := idx.(float64); isNum && f != 0 {
				continue
			}
		}
		if fr, ok := choice["finish_reason"]; ok && fr != nil {
			t.complete = fr == "tool_calls"
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			delta, _ = choice["message"].(map[string]any)
		}
		if delta == nil {
			continue
		}
		// 收集 tool_call id
		if calls, ok := delta["tool_calls"].([]any); ok {
			for _, rawCall := range calls {
				call, _ := rawCall.(map[string]any)
				if call == nil {
					continue
				}
				if id, ok := call["id"].(string); ok && id != "" && len(id) <= 256 {
					if len(t.ids) < chatSigMaxIDs {
						t.ids = append(t.ids, id)
					}
				}
			}
		}
		// 累积 reasoning
		if r, ok := delta["reasoning_content"].(string); ok && r != "" {
			if t.reasoning.Len()+len(r) > chatSigMaxChars {
				t.ended = true
				return
			}
			t.reasoning.WriteString(r)
		} else if r, ok := delta["reasoning"].(string); ok && r != "" {
			if t.reasoning.Len()+len(r) > chatSigMaxChars {
				t.ended = true
				return
			}
			t.reasoning.WriteString(r)
		}
		// 合并 extra_fields
		if extra, ok := delta["extra_fields"].(map[string]any); ok {
			mergeSigFields(t.fields, extra)
			if b, err := json.Marshal(t.fields); err == nil && len(b) > chatSigMaxChars {
				t.ended = true
				return
			}
		}
	}
}

// Finish 落库。只有「完整的一轮工具调用 + 带 content_signature」才记。
//
// 注意不要用 ended 做前置判断：[DONE] 帧会把 ended 置真，
// 而落库恰恰发生在 [DONE] 之后。ended 的语义是「停止采集」，
// 不是「这一轮作废」—— 真正的作废条件由 complete / 签名检查决定。
func (t *Tap) Finish() {
	if t == nil {
		return
	}
	if !t.complete || len(t.ids) == 0 {
		return
	}
	detail, _ := t.fields["reasoning_detail"].(map[string]any)
	if detail == nil {
		return
	}
	sig, ok := detail["content_signature"].(string)
	if !ok || sig == "" {
		return
	}
	if text, has := detail["text"]; has && text != nil {
		if _, isStr := text.(string); !isStr {
			return
		}
	}
	if meta, has := t.fields["_meta"]; has && meta != nil {
		if _, isMap := meta.(map[string]any); !isMap {
			return
		}
	}
	fieldsJSON, err := json.Marshal(t.fields)
	if err != nil {
		return
	}
	reasoning := t.reasoning.String()
	if reasoning == "" {
		reasoning, _ = detail["text"].(string)
	}
	t.owner.Remember(t.scope, t.ids, string(fieldsJSON), reasoning)
}

// mergeSigFields 把新到的字段合并进去（一层深合并，与上游一致）。
func mergeSigFields(dst map[string]any, incoming map[string]any) {
	for k, v := range incoming {
		next, isMap := v.(map[string]any)
		if !isMap {
			dst[k] = v
			continue
		}
		prior, hasPrior := dst[k].(map[string]any)
		if !hasPrior {
			dst[k] = next
			continue
		}
		for ck, cv := range next {
			prior[ck] = cv
		}
	}
}
