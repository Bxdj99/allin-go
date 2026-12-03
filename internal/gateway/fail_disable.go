package gateway

// 失败自动禁用（模型 / 路由目标）。
//
// 背景（2026-12-04 实测）：
//   group/1 的候选里排在前面的 workbuddy-ai 号已经额度耗尽（429 code 14018），
//   但每个请求仍然按顺序先撞它一遍，再撞一个必超时的 hy4flash-free（每次干等 6 秒），
//   最后才轮到 trae-cn。26 个请求里 23 次 429、6 次首字节超时，
//   平均降级耗时 7.3 秒、最长 10.2 秒 —— 时间全花在「明知会失败的目标」上。
//
// 原有 groupRest 只解决「本轮/几秒内别再撞」，时长写死且不覆盖非 group 场景。
// 这里补一层面向用户可配的自动禁用：
//   - 开关：总开关，用户可随时关掉，行为回到改动前
//   - 时长：失败目标禁用多久，默认 1 小时，可配
//   - 范围：既管 group 路由目标（groupID|provider/model），
//           也管全局的 provider/model（裸模型调用没有 groupID 时用 * 通配）
//
// 关键取舍：禁用只影响「选谁先试」，不影响「能不能用」。
// 全部候选都被禁用时不干等，按原顺序照打 —— 否则一次上游抖动就会把用户彻底锁死。

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// failDisableEntry 是一条禁用记录。
type failDisableEntry struct {
	// Key 是禁用键：groupID|provider/model，或 *|provider/model。
	Key string `json:"key"`
	// ProviderID / Model 拆开存，面板直接展示，不用再解析 Key。
	ProviderID string `json:"providerId"`
	Model      string `json:"model"`
	// GroupID 为空表示这是全局禁用（裸模型调用），用 * 表示。
	GroupID string `json:"groupId"`
	// Until 是禁用截止时刻。
	Until time.Time `json:"until"`
	// Since 是首次失败时刻。
	Since time.Time `json:"since"`
	// Reason 是最近一次失败原因（截断），面板展示用。
	Reason string `json:"reason"`
	// Status 是最近一次失败的上游状态码，0 表示网络层失败。
	Status int `json:"status"`
	// Hits 是连续失败次数。
	Hits int `json:"hits"`
}

// failDisableTable 是失败禁用表。
//
// 只放内存不落盘：禁用是「躲开当前坏渠道」的短期手段，
// 重启后从零重新探测是正确行为 —— 落盘反而会让一次重启前的故障
// 在重启后继续压制本来已经恢复的渠道。
type failDisableTable struct {
	mu      sync.Mutex
	entries map[string]*failDisableEntry
}

var failDisable = &failDisableTable{entries: map[string]*failDisableEntry{}}

// failDisableGlobalGroup 是裸模型调用（没有路由组）时使用的组标识。
const failDisableGlobalGroup = "*"

// failDisableKey 拼禁用键。
func failDisableKey(groupID, providerID, model string) string {
	if groupID == "" {
		groupID = failDisableGlobalGroup
	}
	return groupID + "|" + providerID + "/" + model
}

// parseFailDisableKey 把键拆回三段，拆不出时返回空。
func parseFailDisableKey(key string) (groupID, providerID, model string) {
	i := strings.Index(key, "|")
	if i < 0 {
		return "", "", ""
	}
	groupID = key[:i]
	rest := key[i+1:]
	j := strings.Index(rest, "/")
	if j < 0 {
		return groupID, rest, ""
	}
	return groupID, rest[:j], rest[j+1:]
}

// resting 判断某个目标当前是否被禁用。
//
// groupID 传空表示裸模型调用：此时既要看全局键，也要看
// 「任一 group 下该目标是否被禁」—— 一个渠道在某个组里挂了，
// 裸调用同样会挂，没必要再撞一次。
func (t *failDisableTable) resting(groupID, providerID, model string) bool {
	if providerID == "" || model == "" {
		return false
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		return false
	}
	check := func(key string) bool {
		e, ok := t.entries[key]
		if !ok {
			return false
		}
		if now.After(e.Until) {
			delete(t.entries, key)
			return false
		}
		return true
	}
	if groupID != "" {
		return check(failDisableKey(groupID, providerID, model))
	}
	if check(failDisableKey(failDisableGlobalGroup, providerID, model)) {
		return true
	}
	// 裸调用：扫一遍所有 group 的键，命中任意一条就算禁用。
	suffix := "|" + providerID + "/" + model
	for key := range t.entries {
		if strings.HasSuffix(key, suffix) && check(key) {
			return true
		}
	}
	return false
}

// put 登记一次失败。
//
// 连续失败会累加 Hits 并刷新截止时间，但不会无限延长：
// 每次都以「现在 + 时长」覆盖，等于「最后一次失败后再等这么久」。
func (t *failDisableTable) put(groupID, providerID, model string, d time.Duration, status int, reason string) {
	if providerID == "" || model == "" || d <= 0 {
		return
	}
	now := time.Now()
	key := failDisableKey(groupID, providerID, model)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = map[string]*failDisableEntry{}
	}
	e, ok := t.entries[key]
	if !ok {
		gid, _, _ := parseFailDisableKey(key)
		e = &failDisableEntry{
			Key:        key,
			ProviderID: providerID,
			Model:      model,
			GroupID:    gid,
			Since:      now,
		}
		t.entries[key] = e
	}
	e.Until = now.Add(d)
	e.Status = status
	e.Hits++
	e.Reason = truncate(reason, 200)
}

// clear 立刻解除某个目标的禁用（面板「恢复」按钮）。
func (t *failDisableTable) clear(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.entries[key]; !ok {
		return false
	}
	delete(t.entries, key)
	return true
}

// clearAll 清空整张表。
func (t *failDisableTable) clearAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries = map[string]*failDisableEntry{}
}

// list 返回当前仍生效的禁用记录，按剩余时间从长到短排。
func (t *failDisableTable) list() []failDisableEntry {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]failDisableEntry, 0, len(t.entries))
	for key, e := range t.entries {
		if now.After(e.Until) {
			delete(t.entries, key)
			continue
		}
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Until.After(out[j].Until) })
	return out
}

// sweep 清掉已过期的条目，避免长期运行时 map 无限增长。
func (t *failDisableTable) sweep() {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, e := range t.entries {
		if now.After(e.Until) {
			delete(t.entries, key)
		}
	}
}
