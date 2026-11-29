package zcode

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ZCode 的本地拒答冷却。
//
// 移植自上游 ZCodeRefusalPolicy.java。
//
// 背景：ZCode 在两种情况下会拒绝请求，而且拒绝会持续一段时间 ——
//
//	ACCOUNT  上游回 code 3012（账号级限制）
//	EDGE     上游回 HTML 拦截页（阿里云/Cloudflare 1020）
//
// 如果我们不知道这件事，会不断重试，把冷却期越拉越长，
// 也会白白消耗请求配额。所以这里做一个进程内的「冷却闸门」：
// 一旦观察到这两类拒答，就在本地记一个 180 秒的冷却，
// 期间直接本地拒绝，不再打上游。
//
// 关键设计（照抄上游）：
//   - 180 秒是**本地保守策略**，不是上游规定的时长，
//     也不代表这个 IP/账号被封了。
//   - 作用域分两层：账号级 + 网络级（EDGE 影响整个网络出口）。
//   - 键做 SHA-256 哈希后再存，避免在内存里留明文账号标识。
//   - 只认白名单里的 URL —— 防止把任意响应误判成 ZCode 的拒答。
//   - 时钟用单调递增保护：时间倒退时不缩短冷却。

const (
	// refusalHold 是本地冷却时长。
	//
	// 上游明确：这是**我们的保守策略**，不是上游给的时长。
	refusalHold = 180 * time.Second
	// refusalMaxEntries 是冷却表容量上限。
	refusalMaxEntries = 512
)

// RefusalKind 是拒答类型。
type RefusalKind string

const (
	RefusalNone    RefusalKind = "none"
	RefusalAccount RefusalKind = "account"
	RefusalEdge    RefusalKind = "edge"
	RefusalUnknown RefusalKind = "unknown"
)

// RefusalHold 是一次冷却信息。
type RefusalHold struct {
	Kind RefusalKind
	// Until 是冷却截止时刻（单调时钟域）。
	Until time.Time
	// RetryAfter 是还剩多久。
	RetryAfter time.Duration
	Message    string
}

type refusalEntry struct {
	kind  RefusalKind
	until time.Time
}

// RefusalPolicy 是本地拒答冷却器。
type RefusalPolicy struct {
	mu            sync.Mutex
	entries       map[string]*refusalEntry
	lastNow       time.Time
	overflowUntil time.Time
	nowFunc       func() time.Time
}

// NewRefusalPolicy 创建一个冷却器。
func NewRefusalPolicy() *RefusalPolicy {
	return &RefusalPolicy{
		entries: map[string]*refusalEntry{},
		nowFunc: time.Now,
	}
}

// now 返回单调不减的当前时间。
//
// 系统时间被往回调整时不缩短冷却 —— 否则改一下时间就能绕过闸门。
func (p *RefusalPolicy) now() time.Time {
	n := p.nowFunc()
	if n.Before(p.lastNow) {
		return p.lastNow
	}
	p.lastNow = n
	return n
}

// prune 清理已过期条目。调用方必须持锁。
func (p *RefusalPolicy) prune(now time.Time) {
	for k, e := range p.entries {
		if !e.until.After(now) {
			delete(p.entries, k)
		}
	}
}

// trustedOrigin 校验 URL 是否属于 ZCode 的可信端点。
//
// 只认 https + 标准端口 + 无 userinfo/query/fragment，
// 且 host+path 必须在白名单里。
// 返回 "" 表示不可信。
func trustedOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return ""
	}
	if u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return ""
	}
	if u.Port() != "" && u.Port() != "443" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	path := u.EscapedPath()
	switch host {
	case "zcode.z.ai":
		if path == "/api/v1/zcode-plan/anthropic/v1/messages" {
			return "https://" + host
		}
	case "api.z.ai", "open.bigmodel.cn":
		switch path {
		case "/api/anthropic/v1/messages",
			"/api/coding/paas/v4/messages",
			"/api/coding/paas/v4/chat/completions":
			return "https://" + host
		}
	}
	return ""
}

// ClassifyRefusal 按状态码与正文判断拒答类型。
func ClassifyRefusal(status int, body string) RefusalKind {
	if status >= 200 && status < 300 {
		return RefusalNone
	}
	text := strings.TrimSpace(body)
	if text != "" {
		// 结构化错误码优先：code 3012 是账号级限制
		if strings.HasPrefix(text, "{") {
			var doc map[string]any
			if json.Unmarshal([]byte(text), &doc) == nil {
				if isCode3012(doc["code"]) {
					return RefusalAccount
				}
				if e, ok := doc["error"].(map[string]any); ok && isCode3012(e["code"]) {
					return RefusalAccount
				}
			}
		}
		lower := strings.ToLower(text)
		html := strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<html")
		blocked := strings.Contains(lower, "errors.aliyun.com") ||
			(strings.Contains(lower, "cloudflare") &&
				(strings.Contains(lower, "error 1020") ||
					strings.Contains(lower, "error code: 1020") ||
					strings.Contains(lower, "access denied") ||
					strings.Contains(lower, "blocked")))
		if (status == 403 || status == 405 || status == 429) && html && blocked {
			return RefusalEdge
		}
	}
	if status == 405 {
		return RefusalUnknown
	}
	return RefusalNone
}

// isCode3012 判断是否是 3012。
func isCode3012(v any) bool {
	switch x := v.(type) {
	case float64:
		return x == 3012
	case string:
		return x == "3012"
	}
	return false
}

// refusalHash 对标识做 SHA-256，避免内存里留明文。
func refusalHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// refusalKey 生成冷却键。
func refusalKey(typ, origin, network, account string) string {
	k := typ + refusalHash(origin) + refusalHash(network)
	if account != "" {
		k += refusalHash(account)
	}
	return k
}

// refusalMessage 返回冷却说明。
func refusalMessage(kind RefusalKind) string {
	switch kind {
	case RefusalAccount:
		return "ZCode 返回 code 3012，本地账号冷却中。"
	case RefusalEdge:
		return "ZCode 边缘节点拦截，本地网络冷却中。"
	}
	return "ZCode 保护需要有效的账号与网络标识。"
}

// Before 在发请求前检查是否处于冷却中。
//
// 返回 nil 表示可以发。
func (p *RefusalPolicy) Before(rawURL, accountScope, networkScope string) *RefusalHold {
	origin := trustedOrigin(rawURL)
	if origin == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.prune(now)

	// 标识不完整时无法精确冷却，只能给一个保守的短冷却
	if strings.TrimSpace(accountScope) == "" || strings.TrimSpace(networkScope) == "" {
		return &RefusalHold{
			Kind: RefusalUnknown, Until: now.Add(refusalHold),
			RetryAfter: refusalHold, Message: refusalMessage(RefusalUnknown),
		}
	}
	// 表满时的共享冷却
	if p.overflowUntil.After(now) {
		return &RefusalHold{
			Kind: RefusalEdge, Until: p.overflowUntil,
			RetryAfter: p.overflowUntil.Sub(now),
			Message:    "本地保护容量已满，临时共享冷却中。",
		}
	}
	edge := p.entries[refusalKey("E", origin, networkScope, "")]
	account := p.entries[refusalKey("A", origin, networkScope, accountScope)]
	// 取两者中更晚到期的一个
	var pick *refusalEntry
	switch {
	case edge == nil:
		pick = account
	case account == nil:
		pick = edge
	case !edge.until.Before(account.until):
		pick = edge
	default:
		pick = account
	}
	if pick == nil {
		return nil
	}
	return &RefusalHold{
		Kind: pick.kind, Until: pick.until,
		RetryAfter: pick.until.Sub(now), Message: refusalMessage(pick.kind),
	}
}

// Observe 记录一次响应，必要时建立冷却。
func (p *RefusalPolicy) Observe(rawURL, accountScope, networkScope string, status int, body string) RefusalKind {
	origin := trustedOrigin(rawURL)
	if origin == "" {
		return RefusalNone
	}
	kind := ClassifyRefusal(status, body)
	if kind != RefusalAccount && kind != RefusalEdge {
		return kind
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.prune(now)

	if strings.TrimSpace(accountScope) == "" || strings.TrimSpace(networkScope) == "" {
		if until := now.Add(refusalHold); until.After(p.overflowUntil) {
			p.overflowUntil = until
		}
		return kind
	}
	typ := "A"
	acct := accountScope
	if kind == RefusalEdge {
		typ = "E"
		acct = ""
	}
	k := refusalKey(typ, origin, networkScope, acct)
	if _, exists := p.entries[k]; !exists && len(p.entries) >= refusalMaxEntries {
		if until := now.Add(refusalHold); until.After(p.overflowUntil) {
			p.overflowUntil = until
		}
		return kind
	}
	p.entries[k] = &refusalEntry{kind: kind, until: now.Add(refusalHold)}
	return kind
}

// Clear 清空所有冷却。
func (p *RefusalPolicy) Clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.entries = map[string]*refusalEntry{}
	p.overflowUntil = time.Time{}
}

// Size 返回当前冷却条目数，供诊断用。
func (p *RefusalPolicy) Size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// DefaultRefusalPolicy 是全局冷却器。
var defaultRefusalPolicy = NewRefusalPolicy()

// DefaultRefusalPolicy 返回全局冷却器。
func DefaultRefusalPolicy() *RefusalPolicy { return defaultRefusalPolicy }
