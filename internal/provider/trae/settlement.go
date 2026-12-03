package trae

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// 会话账单结算。
//
// 背景（上游 1.2.162/1.2.174）：Trae 的流内 usage 有两处不准 ——
//   - 缓存命中数常常缺失（流里没有 cached_tokens）
//   - 已结算积分（credits）流里根本不给
// 但上游另有一个「按会话聚合的账单接口」，返回该会话的累计
// input/output/cache/credits。用「本次读数 − 上一次读数」就能反推出
// 单轮真实用量，补齐流内缺失的那部分。
//
// 关键约束（上游踩过的坑，必须照抄）：
//   - 反推结果必须与流内 usage **精确相等**才采信。对不上说明
//     账单里混进了别的请求（并发、或上一轮还没结算完），
//     这时标记该会话 unsafe，后续轮次不再尝试 —— 否则错账会一轮轮传染。
//   - 同一会话同时只允许一个 active 结算，并发就 unsafe。
//   - 只用来补 cache 与 credits，不改 prompt_tokens/completion_tokens
//     （那两个流内数据是准的）。

// settlementURL 是会话账单接口。
const settlementURL = "https://api5-normal.mchost.guru/api/v1/commercial/get_session_usage"

// settlementMaxSessions 是同时跟踪的会话数上限。
const settlementMaxSessions = 128

// Reading 是一次账单读数。
type Reading struct {
	Input   int64
	Output  int64
	Cache   int64
	Credits float64
	HasCred bool
}

type settleSlot struct {
	active   int
	unsafe   bool
	baseline *Reading
}

// Settlement 按会话跟踪账单基线。
type Settlement struct {
	mu       sync.Mutex
	sessions map[string]*settleSlot
	order    []string
}

// NewSettlement 构造一个结算器。
func NewSettlement() *Settlement {
	return &Settlement{sessions: map[string]*settleSlot{}}
}

// Turn 代表一轮请求的结算窗口。
type Turn struct {
	owner *Settlement
	key   string
	slot  *settleSlot
	done  bool
}

// Begin 开始一轮结算。同一会话已有 active 轮次时标记 unsafe 并返回 nil。
func (s *Settlement) Begin(key string) *Turn {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	slot := s.sessions[key]
	if slot == nil {
		if len(s.sessions) >= settlementMaxSessions {
			s.evictLocked()
		}
		slot = &settleSlot{}
		s.sessions[key] = slot
		s.order = append(s.order, key)
	}
	if slot.active != 0 {
		// 同会话并发：账单增量无法归属，这一轮不要碰结算。
		slot.unsafe = true
		return nil
	}
	slot.active++
	return &Turn{owner: s, key: key, slot: slot}
}

func (s *Settlement) evictLocked() {
	for i, k := range s.order {
		if sl := s.sessions[k]; sl != nil && sl.active == 0 {
			delete(s.sessions, k)
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

// Close 结束这一轮。没走到 Finish 就关，说明这轮没结算成功，标记 unsafe。
func (t *Turn) Close() {
	if t == nil {
		return
	}
	t.owner.mu.Lock()
	defer t.owner.mu.Unlock()
	// active 必须无条件归还，否则这个会话永远被当成「有在途轮次」，
	// 后续每轮都会判并发而放弃结算。
	if t.slot.active > 0 {
		t.slot.active--
	}
	if t.done {
		return
	}
	t.done = true
	// 没走到 Finish 就关：基线没更新，下一轮算增量会错，标记 unsafe。
	t.slot.unsafe = true
}

// Finish 用账单读数补齐流内 usage。
//
// read 是「现在去读一次账单」的函数；返回 nil 表示读不到，原样返回 usage。
// 返回的 map 是新的，不改入参。
func (t *Turn) Finish(usage map[string]any, read func() *Reading) map[string]any {
	if t == nil || usage == nil {
		return usage
	}
	t.owner.mu.Lock()
	if t.done || t.slot.unsafe {
		t.owner.mu.Unlock()
		return usage
	}
	t.done = true
	t.owner.mu.Unlock()

	cur := read()
	if cur == nil {
		t.markUnsafe()
		return usage
	}

	t.owner.mu.Lock()
	defer t.owner.mu.Unlock()
	if t.slot.unsafe {
		return usage
	}
	before := t.slot.baseline

	var dInput, dOutput int64 = -1, -1
	if before != nil {
		dInput = cur.Input - before.Input
		dOutput = cur.Output - before.Output
	} else {
		dInput = cur.Input
		dOutput = cur.Output
	}

	// 必须与流内 usage 精确相等才采信。
	streamIn, okIn := countAny(usage, "prompt_tokens")
	streamOut, okOut := countAny(usage, "completion_tokens")
	if dInput <= 0 || dOutput < 0 || !okIn || !okOut ||
		dInput != streamIn || dOutput != streamOut {
		t.slot.unsafe = true
		return usage
	}
	t.slot.baseline = cur

	var baseCache int64
	if before != nil {
		baseCache = before.Cache
	}
	if cur.Cache < 0 || baseCache < 0 {
		return usage
	}
	dCache := cur.Cache - baseCache

	out := cloneMap(usage)

	// 只在流里确实没有缓存数（或报了 0 且标记 unknown）时补，
	// 不覆盖上游已经给准的值。
	if dCache >= 0 && dCache <= dInput && needCacheFill(out) {
		details, _ := out["prompt_tokens_details"].(map[string]any)
		if details == nil {
			details = map[string]any{}
		} else {
			details = cloneMap(details)
		}
		details["cached_tokens"] = dCache
		out["prompt_tokens_details"] = details
		delete(out, "magpie_cache_unknown")
	}

	// 积分增量
	if cur.HasCred && before != nil && before.HasCred {
		if delta := cur.Credits - before.Credits; delta >= 0 {
			out["credits"] = delta
		}
	} else if cur.HasCred && before == nil {
		if cur.Credits >= 0 {
			out["credits"] = cur.Credits
		}
	}
	return out
}

func (t *Turn) markUnsafe() {
	t.owner.mu.Lock()
	t.slot.unsafe = true
	t.owner.mu.Unlock()
}

// needCacheFill 判断流内 usage 是否需要补缓存数。
func needCacheFill(u map[string]any) bool {
	if _, ok := u["prompt_tokens_details"].(map[string]any); ok {
		if n, has := countAny(u["prompt_tokens_details"].(map[string]any), "cached_tokens"); has && n > 0 {
			return false
		}
	}
	if n, has := countAny(u, "cached_tokens"); has && n > 0 {
		return false
	}
	// 标了 unknown 或压根没有缓存字段 → 需要补
	return true
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// countAny 取第一个有效的非负整数。
func countAny(o map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		v, ok := o[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			return int64(n), true
		case int64:
			return n, true
		case int:
			return int64(n), true
		case json.Number:
			if x, err := n.Int64(); err == nil {
				return x, true
			}
		}
	}
	return 0, false
}

var numericRe = regexp.MustCompile(`^[0-9]{1,15}(?:\.[0-9]{1,12})?$`)

// parseNumber 从任意值里取数字（字符串也认，但必须是纯数字格式）。
func parseNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		if !numericRe.MatchString(n) {
			return 0, false
		}
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return 0, false
}

// ParseSettlement 解析账单接口的响应。
//
// 结构（上游实测）：
//
//	{"data":{"code":"0",
//	  "user_usage_group_by_session":{
//	     "extra_info":{"input_token":N,"output_token":N,"cache_read_token":N},
//	     "credits_by_source":{"xxx":1.23} | "credits_float":1.23 }}}
//
// 字段名同时兼容下划线与驼峰两种写法。
func ParseSettlement(raw []byte) *Reading {
	var envelope map[string]any
	if json.Unmarshal(raw, &envelope) != nil {
		return nil
	}
	data, _ := envelope["data"].(map[string]any)
	if data == nil {
		data = envelope
	}
	// code 必须是 "0"（字符串或数字都认）
	if c, ok := data["code"]; ok {
		if s, isStr := c.(string); isStr && s != "0" {
			return nil
		}
		if f, isNum := parseNumber(c); isNum && f != 0 {
			return nil
		}
	}

	bill := data
	if g, ok := pickField(data, "user_usage_group_by_session", "userUsageGroupBySession"); ok {
		if gm, isMap := g.(map[string]any); isMap {
			bill = gm
		}
	}

	extra, ok := pickField(bill, "extra_info", "extraInfo")
	if !ok {
		return nil
	}
	info, ok := extra.(map[string]any)
	if !ok {
		return nil
	}

	in, okIn := pickCount(info, "input_token", "inputToken")
	out, okOut := pickCount(info, "output_token", "outputToken")
	cache, okCache := pickCount(info, "cache_read_token", "cacheReadToken")
	if !okIn || !okOut {
		return nil
	}
	if !okCache {
		cache = -1 // 未知
	}
	if cache > in || (in == 0 && out == 0) {
		return nil
	}

	r := &Reading{Input: in, Output: out, Cache: cache}

	if src, ok := pickField(bill, "credits_by_source", "creditsBySource"); ok {
		if sm, isMap := src.(map[string]any); isMap && len(sm) > 0 {
			total := 0.0
			valid := true
			for _, v := range sm {
				f, ok := parseNumber(v)
				if !ok {
					valid = false
					break
				}
				total += f
			}
			if valid {
				r.Credits, r.HasCred = total, true
			}
		}
	}
	if !r.HasCred {
		if v, ok := pickField(bill, "credits_float", "creditsFloat"); ok {
			if f, ok := parseNumber(v); ok {
				r.Credits, r.HasCred = f, true
			}
		}
	}
	if !r.HasCred {
		if v, ok := pickField(bill, "credits_consumed", "consumed_credits"); ok {
			if f, ok := parseNumber(v); ok {
				r.Credits, r.HasCred = f, true
			}
		}
	}
	return r
}

func pickField(m map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v, true
		}
	}
	return nil, false
}

func pickCount(m map[string]any, keys ...string) (int64, bool) {
	v, ok := pickField(m, keys...)
	if !ok {
		return 0, false
	}
	f, ok := parseNumber(v)
	if !ok {
		return 0, false
	}
	if f < 0 || f != float64(int64(f)) {
		return 0, false
	}
	return int64(f), true
}

// FetchSettlement 拉一次会话账单。
//
// 失败一律返回 nil（结算只是锦上添花，不能因为账单接口抖动影响主流程）。
func FetchSettlement(ctx context.Context, token, sessionID string, timeout time.Duration) *Reading {
	if token == "" || sessionID == "" {
		return nil
	}
	body, _ := json.Marshal(map[string]any{"session_id": sessionID})
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, settlementURL, bytes.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+token)

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil
	}
	return ParseSettlement(raw)
}

// SessionOf 从请求体里取 session_id。
//
// 账单接口按 session 聚合，所以结算必须用与本次请求相同的 session。
// 请求体里没有（或格式不对）就返回空，调用方据此跳过结算。
func SessionOf(body []byte) string {
	var m struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	return m.SessionID
}
