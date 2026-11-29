package workbuddy

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// WorkBuddy 的模型窗口限流冷却。
//
// 移植自上游 WorkBuddyQuotaCooldown.java。
//
// 背景：WorkBuddy 对 deepseek-v4.1-flash 有「频率限制」，
// 但它不是普通的短时限流 —— 会明确告诉你**什么时候恢复**，
// 原文长这样：
//
//	您的使用量已超出频率限制，将在 2026-11-29 20:00:00 UTC+08:00 恢复
//	usage exceeds frequency limit, but don't worry, your usage will reset at 2026-11-29 20:00:00 UTC+08:00
//
// 如果能解析出这个时间，就可以把该账号该模型精确冷却到那一刻，
// 而不是盲目等 1 分钟再撞一次。
//
// 三条严格边界（照抄上游）：
//  1. 只认 429 且响应体不超 64KB；
//  2. 额度耗尽（14018 / credits_exhausted / 11140）不算窗口限流 ——
//     那种情况等到时间也不会恢复，必须换号或充值；
//  3. 解析出的时间必须「在未来」且「不超过 24 小时 + 5 分钟」——
//     超出这个范围说明解析错了或者上游给了离谱值，宁可不冷却。

const (
	// quotaModel 是受窗口限流影响的模型。
	quotaModel = "deepseek-v4.1-flash"
	// quotaMaxWindow 是允许的最大冷却窗口（24h + 5min）。
	quotaMaxWindow = 24*time.Hour + 5*time.Minute
	// quotaMaxEntries 是冷却表容量。
	quotaMaxEntries = 256
	// quotaMaxBody 是响应体大小上限。
	quotaMaxBody = 65536
)

// quotaResetRe 匹配恢复时间。
//
// 同时支持中英文两种措辞，时间格式固定为
// YYYY-MM-DD HH:MM:SS UTC±HH[:MM]。
// 注意：Go 的 regexp 不支持 lookahead，所以把「后面不能再跟词字符」
// 这条约束从正则里拿出来，改成匹配后手工校验（见 quotaResetAt 末尾）。
var quotaResetRe = regexp.MustCompile(
	`(?i)(?:您的使用量已超出频率限制[，,]\s*将在\s*` +
		`|usage exceeds frequency limit,\s*but don['’]t worry,\s*your usage will reset at\s+)` +
		`(\d{4})-(\d{2})-(\d{2})[ T](\d{2}):(\d{2}):(\d{2})\s*` +
		`(?:UTC|GMT)([+-])(\d{1,2})(?::?(\d{2}))?`)

// QuotaCooldown 是窗口限流冷却表。
type QuotaCooldown struct {
	mu        sync.Mutex
	deadlines map[string]time.Time
	nowFunc   func() time.Time
}

// NewQuotaCooldown 创建冷却表。
func NewQuotaCooldown() *QuotaCooldown {
	return &QuotaCooldown{
		deadlines: map[string]time.Time{},
		nowFunc:   time.Now,
	}
}

// QuotaWindow 判断「这个供应商 + 模型」是否受窗口限流管理。
//
// 返回空串表示不受管理。
func QuotaWindow(provider, model string) string {
	if provider != "workbuddy" && provider != "workbuddy-ai" {
		return ""
	}
	if model == quotaModel || model == quotaModel+"-sg" {
		return quotaModel
	}
	return ""
}

// QuotaResetAt 从 429 响应里解析恢复时间。
//
// 返回零值表示「解析不到」或「不该冷却」。
func QuotaResetAt(status int, errorBody string, now time.Time) time.Time {
	if status != 429 || errorBody == "" || len(errorBody) > quotaMaxBody {
		return time.Time{}
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(errorBody), &body); err != nil {
		return time.Time{}
	}
	// 额度耗尽不是窗口限流 —— 等到时间也不会恢复
	if quotaCreditExhausted(body) || quotaCode(body) == "11140" {
		return time.Time{}
	}

	message := quotaMessage(body)
	if message == "" {
		return time.Time{}
	}

	loc := quotaResetRe.FindStringSubmatchIndex(message)
	if loc == nil {
		return time.Time{}
	}
	// 边界校验：时区偏移后面不能再跟词字符或冒号/加减号
	// （Go regexp 不支持 lookahead，只能在这里手工判）
	if loc[1] < len(message) {
		next := message[loc[1]]
		if isWordChar(next) || next == ':' || next == '+' || next == '-' {
			return time.Time{}
		}
	}
	m := quotaResetRe.FindStringSubmatch(message)
	// 时区偏移的合法性
	hours, _ := strconv.Atoi(m[8])
	minutes := 0
	if m[9] != "" {
		minutes, _ = strconv.Atoi(m[9])
	}
	if minutes > 59 || hours > 14 || (hours == 14 && minutes != 0) {
		return time.Time{}
	}
	sign := 1
	if m[7] == "-" {
		sign = -1
	}

	// 按 UTC 解析字面时间，再减去时区偏移得到真实 UTC
	year, _ := strconv.Atoi(m[1])
	month, _ := strconv.Atoi(m[2])
	day, _ := strconv.Atoi(m[3])
	hour, _ := strconv.Atoi(m[4])
	min, _ := strconv.Atoi(m[5])
	sec, _ := strconv.Atoi(m[6])

	literal := time.Date(year, time.Month(month), day, hour, min, sec, 0, time.UTC)
	// 校验日期合法性（time.Date 会把 2 月 30 日滚到 3 月）
	if literal.Year() != year || int(literal.Month()) != month || literal.Day() != day ||
		literal.Hour() != hour || literal.Minute() != min || literal.Second() != sec {
		return time.Time{}
	}

	offset := time.Duration(sign*(hours*60+minutes)) * time.Minute
	reset := literal.Add(-offset)

	// 必须在未来，且不超过最大窗口
	if !reset.After(now) || reset.Sub(now) > quotaMaxWindow {
		return time.Time{}
	}
	return reset
}

// quotaMessage 从响应里提取人类可读的错误信息。
func quotaMessage(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		if s, ok := e["message"].(string); ok {
			return s
		}
	}
	for _, k := range []string{"msg", "message", "error"} {
		if s, ok := body[k].(string); ok {
			return s
		}
	}
	return ""
}

// quotaCreditExhausted 判断是否是额度耗尽。
func quotaCreditExhausted(body map[string]any) bool {
	code := quotaCode(body)
	return code == "14018" || code == "credits_exhausted"
}

// quotaCode 取错误码。
func quotaCode(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		if s, ok := e["code"].(string); ok && s != "" {
			return s
		}
	}
	if s, ok := body["code"].(string); ok {
		return s
	}
	return ""
}

// Active 查询某个键的冷却截止时间。
//
// 返回零值表示不在冷却中。
func (q *QuotaCooldown) Active(key string) time.Time {
	if q == nil {
		return time.Time{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.nowFunc()
	reset, ok := q.deadlines[key]
	if !ok {
		return time.Time{}
	}
	if reset.After(now) {
		return reset
	}
	delete(q.deadlines, key)
	return time.Time{}
}

// Observe 记录一次冷却。
func (q *QuotaCooldown) Observe(key string, reset time.Time) {
	if q == nil || key == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.nowFunc()
	if !reset.After(now) {
		return
	}
	// 清理过期条目
	for k, v := range q.deadlines {
		if !v.After(now) {
			delete(q.deadlines, k)
		}
	}
	// 容量满时淘汰最早到期的
	if len(q.deadlines) >= quotaMaxEntries {
		if _, exists := q.deadlines[key]; !exists {
			var oldestKey string
			var oldest time.Time
			for k, v := range q.deadlines {
				if oldestKey == "" || v.Before(oldest) {
					oldestKey, oldest = k, v
				}
			}
			if oldestKey != "" {
				delete(q.deadlines, oldestKey)
			}
		}
	}
	// 已有更晚的截止时间就保留更晚的
	if existing, ok := q.deadlines[key]; ok && existing.After(reset) {
		return
	}
	q.deadlines[key] = reset
}

// Clear 清空。
func (q *QuotaCooldown) Clear() {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.deadlines = map[string]time.Time{}
}

// Size 返回条目数。
func (q *QuotaCooldown) Size() int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.deadlines)
}

// DefaultQuotaCooldown 是全局冷却表。
var defaultQuotaCooldown = NewQuotaCooldown()

// DefaultQuotaCooldown 返回全局冷却表。
func DefaultQuotaCooldown() *QuotaCooldown { return defaultQuotaCooldown }

// isWordChar 判断是否是 ASCII 词字符（字母、数字、下划线）。
//
// 只看 ASCII：中文等多字节字符的首字节都 >= 0x80，
// 不算词字符，这样「恢复」这类中文紧随其后也能正确匹配。
func isWordChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') || c == '_'
}

var _ = strings.TrimSpace
