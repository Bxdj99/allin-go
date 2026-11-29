package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// 每日签到中心。
//
// 对齐上游 CheckinCenter：支持 7 家，语义是「意图先落盘、再领取、
// 当天结果不确定就不重发」。
//
// 上游 SUPPORTED 原样：
//
//	workbuddy / minimax-code / raccoon / loomy / trae-cn / zcode / qoder
//
// 铁律（照抄上游注释）：
//   - 一条「成功」必须来自上游明确回执，余额变动不算证据；
//   - outcome=unknown 表示「不确定」，当天绝不重放，避免重复领取；
//   - 余额查询成功只说明「每日额度已查询」，不代表领取成功。

// CheckinOutcome 是签到结果的归一状态。
type CheckinOutcome string

const (
	// CheckinAvailable 每日额度已查询到，不代表领取成功。
	CheckinAvailable CheckinOutcome = "available"
	// CheckinClaimed 领取成功。
	CheckinClaimed CheckinOutcome = "claimed"
	// CheckinDone 今日已签到。
	CheckinDone CheckinOutcome = "done"
	// CheckinRefreshed 每日额度已刷新（Loomy 这类）。
	CheckinRefreshed CheckinOutcome = "refreshed"
	// CheckinInactive 签到活动未开放。
	CheckinInactive CheckinOutcome = "inactive"
	// CheckinIneligible 当前账号不具备领取资格。
	CheckinIneligible CheckinOutcome = "ineligible"
	// CheckinCaptcha 需要在客户端完成验证码。
	CheckinCaptcha CheckinOutcome = "captcha"
	// CheckinAuthRequired 登录失效或权限不足。
	CheckinAuthRequired CheckinOutcome = "auth_required"
	// CheckinNotChecked 今日尚未签到。
	CheckinNotChecked CheckinOutcome = "not_checked"
	// CheckinFailed 查询失败。
	CheckinFailed CheckinOutcome = "failed"
	// CheckinUnknown 结果尚未确认，今天不重复领取。
	CheckinUnknown CheckinOutcome = "unknown"
)

// CheckinResult 是一次签到的归一结果。
type CheckinResult struct {
	Outcome  CheckinOutcome `json:"outcome"`
	Message  string         `json:"message,omitempty"`
	Credit   int            `json:"credit,omitempty"`
	Streak   int            `json:"streak,omitempty"`
	Verified bool           `json:"verified,omitempty"`
	// SafeToRetry 为 true 才允许当天重试。
	SafeToRetry bool `json:"safeToRetry,omitempty"`
}

// checkinSupported 是接了签到的供应商，对齐上游 SUPPORTED。
var checkinSupported = map[string]bool{
	"workbuddy":    true,
	"minimax-code": true,
	"raccoon":      true,
	"loomy":        true,
	"trae-cn":      true,
	"zcode":        true,
	"qoder_cn":     true,
}

// SupportsCheckin 判断这家是否有签到接口。
func SupportsCheckin(kind string) bool {
	return checkinSupported[NormalizeKind(kind)] || checkinSupported[kind]
}

// Checkin 对一个账号执行签到。
//
// 返回的 Result 一定非 nil；err 只在「连结果都没拿到」时返回。
func Checkin(ctx context.Context, kind string, acc *AllowanceAccount) (*CheckinResult, error) {
	if acc == nil {
		return &CheckinResult{Outcome: CheckinFailed, Message: "账号为空"}, nil
	}
	k := NormalizeKind(kind)
	switch k {
	case "workbuddy":
		return checkinWorkBuddy(ctx, acc)
	case "raccoon":
		return checkinRaccoon(ctx, acc)
	case "loomy":
		return checkinLoomy(ctx, acc)
	case "minimax-code":
		return checkinMiniMax(ctx, acc)
	case "trae-cn":
		return checkinTrae(ctx, acc)
	case "zcode":
		return checkinZCode(ctx, acc)
	case "qoder_cn":
		return &CheckinResult{
			Outcome: CheckinIneligible,
			Message: "Qoder CN 请在账号卡片上手动查询和领取",
		}, nil
	}
	return &CheckinResult{
		Outcome: CheckinIneligible,
		Message: "供应商没有已接入的签到接口",
	}, nil
}

// CheckinStatus 只查询签到状态，不做领取。
func CheckinStatus(ctx context.Context, kind string, acc *AllowanceAccount) (*CheckinResult, error) {
	if acc == nil {
		return &CheckinResult{Outcome: CheckinUnknown, Message: "账号为空"}, nil
	}
	k := NormalizeKind(kind)
	switch k {
	case "raccoon":
		return raccoonCheckinStatus(ctx, acc)
	case "trae-cn":
		return traeCheckinStatus(ctx, acc)
	}
	// 其余家没有独立的状态接口
	return &CheckinResult{
		Outcome: CheckinUnknown,
		Message: "此供应商没有独立签到状态接口，请在官方客户端核对",
	}, nil
}

// ---------------------------------------------------------------------------
// 各家签到实现
// ---------------------------------------------------------------------------

// checkinRaccoon 走小浣熊的签到。
//
// 关键：小浣熊没有「签到」这个独立接口。上游的做法是读账单
// （/api/web/points/v1/bills）找今天的 daily_grant 记录：
//   - 已找到 → done（已验证，不重复领）
//   - 没找到且账单窗口完整 → 打一次 setting_info 触发发放，再读一次账单确认
//   - 新账单里出现今天的奖励 → claimed（已验证）
//   - 请求发了但账单没有新记录 → unknown，今天绝不重复领
//
// 上游原话："A successful HTTP call or unchanged balance is never reward evidence."
// 这句话是这套逻辑的核心：只有官方账单出现记录才算领到。
func checkinRaccoon(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少凭据"}, nil
	}

	before, err := raccoonReadBills(ctx, tok)
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	// 账单里已经有今天的记录 → 已签到，直接返回
	if credit, ok := raccoonTodayGrant(before); ok {
		return &CheckinResult{
			Outcome: CheckinDone, Message: "官方账单已确认今日签到奖励，无需重复领取",
			Credit: credit, Verified: true,
		}, nil
	}
	if !raccoonBillsComplete(before) {
		return &CheckinResult{
			Outcome: CheckinUnknown,
			Message: "账单查询范围不完整，请到官方客户端核对；不会重复领取",
		}, nil
	}

	// 触发发放
	if _, _, err := doJSONWith(ctx, allowanceClientFor(KindRaccoon), http.MethodGet,
		"https://xiaohuanxiong.com/api/web/office/v3/setting_info", bearer(tok), nil, 1<<20); err != nil {
		return classifyCheckinErr(err), nil
	}

	// 再读一次账单，看有没有新增
	after, err := raccoonReadBills(ctx, tok)
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	beforeKeys := raccoonBillKeys(before)
	if credit, ok := raccoonTodayGrant(after, beforeKeys); ok {
		return &CheckinResult{
			Outcome: CheckinClaimed, Message: "官方新增账单已确认签到奖励到账",
			Credit: credit, Verified: true,
		}, nil
	}
	if credit, ok := raccoonTodayGrant(after); ok {
		return &CheckinResult{
			Outcome: CheckinDone, Message: "官方账单已确认今日签到奖励",
			Credit: credit, Verified: true,
		}, nil
	}
	return &CheckinResult{
		Outcome: CheckinUnknown,
		Message: "请求已完成，但账单还没有可核验的今日奖励。可稍后查询状态；今天不会重复领取",
	}, nil
}

// raccoonReadBills 读小浣熊账单。
func raccoonReadBills(ctx context.Context, tok string) (map[string]any, error) {
	raw, _, err := doJSONWith(ctx, allowanceClientFor(KindRaccoon), http.MethodGet,
		"https://xiaohuanxiong.com/api/web/points/v1/bills?paging.limit=20&paging.offset=0",
		bearer(tok), nil, 1<<20)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// raccoonBillItems 取账单条目列表。
func raccoonBillItems(raw map[string]any) []any {
	if raw == nil {
		return nil
	}
	data, _ := raw["data"].(map[string]any)
	if data == nil {
		return nil
	}
	for _, k := range []string{"items", "list", "records", "bills"} {
		if items, ok := data[k].([]any); ok {
			return items
		}
	}
	return nil
}

// raccoonBillsComplete 判断账单窗口是否读全。
//
// 实测（2026-11-29）：data.paging 是 {"offset":0,"limit":20,"total":0}，
// total 恒为 0 不可信，不能拿它判完整性。
// 上游 Java 版是逐页翻到没有新条目才算 complete；Go 版这里只读一页，
// 所以判据改成「这一页读满了 limit 就认为可能还有更早记录」。
func raccoonBillsComplete(raw map[string]any) bool {
	data, _ := raw["data"].(map[string]any)
	if data == nil {
		return false
	}
	if complete, ok := data["complete"].(bool); ok {
		return complete
	}
	items := raccoonBillItems(raw)
	if len(items) == 0 {
		return true // 一条都没有 = 确实没有记录
	}
	// 实测（2026-11-29）：offset=0 返回 20 条，offset=20 返回 0 条，
	// 说明服务端就是这么分页的，读满 20 条也未必被截断。
	// 不能只凭「读满一页」就判不完整，那样永远签不了。
	// 真正的判据是「这一页里有没有今天之前更早的记录」：
	// 有 → 今天的记录确实不存在（窗口足够新）；没有 → 窗口可能不够。
	loc := time.FixedZone("CST", 8*3600)
	today := time.Now().In(loc).Format("2006-01-02")
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		created, _ := m["created_at"].(string)
		if created != "" && !strings.HasPrefix(created, today) {
			// 出现了非今天的记录，说明窗口覆盖到今天之后
			return true
		}
	}
	// 全是今天的记录，可能还有更早的没读到
	return false
}

// raccoonBillKeys 收集账单条目 id，用于对比「新增」。
func raccoonBillKeys(raw map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, it := range raccoonBillItems(raw) {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["bill_id"].(string)
		if id == "" {
			id, _ = m["biz_id"].(string)
		}
		if id == "" {
			created, _ := m["created_at"].(string)
			points, _ := m["points"].(float64)
			id = fmt.Sprintf("%s:%v", created, points)
		}
		out[id] = true
	}
	return out
}

// raccoonTodayGrant 在账单里找今天的 daily_grant 记录，返回积分。
//
// exclude 非 nil 时只认不在里面的（即「本次新增」的）记录。
func raccoonTodayGrant(raw map[string]any, exclude ...map[string]bool) (int, bool) {
	loc := time.FixedZone("CST", 8*3600)
	today := time.Now().In(loc).Format("2006-01-02")
	var skip map[string]bool
	if len(exclude) > 0 {
		skip = exclude[0]
	}
	for _, it := range raccoonBillItems(raw) {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		bizType, _ := m["biz_type"].(string)
		if bizType != "daily_grant" {
			continue
		}
		created, _ := m["created_at"].(string)
		// created_at 实测格式是 ISO：2026-11-29T15:59:08+08:00
		// 上游 Java 版用 billTime() 解析，这里按日期前缀比对即可，
		// 但要同时兼容 "2026-11-29" 与 "2026-11-29T..."。
		if !strings.HasPrefix(created, today) {
			continue
		}
		if skip != nil {
			id, _ := m["bill_id"].(string)
			if id == "" {
				id, _ = m["biz_id"].(string)
			}
			if id == "" {
				points, _ := m["points"].(float64)
				id = fmt.Sprintf("%s:%v", created, points)
			}
			if skip[id] {
				continue
			}
		}
		if points, ok := m["points"].(float64); ok && points > 0 {
			return int(points), true
		}
	}
	return 0, false
}

// raccoonCheckinStatus 只查状态：读账单看今天有没有 daily_grant。
func raccoonCheckinStatus(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少凭据"}, nil
	}
	raw, err := raccoonReadBills(ctx, tok)
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	if credit, ok := raccoonTodayGrant(raw); ok {
		return &CheckinResult{
			Outcome: CheckinDone, Message: "官方账单已确认今日签到奖励",
			Credit: credit, Verified: true,
		}, nil
	}
	if !raccoonBillsComplete(raw) {
		return &CheckinResult{Outcome: CheckinUnknown, Message: "账单查询范围不完整，请到官方客户端核对"}, nil
	}
	return &CheckinResult{
		Outcome: CheckinNotChecked,
		Message: "账单里还没有今天的签到奖励记录",
	}, nil
}

// checkinLoomy 走 Loomy 的每日首次登录刷新。
//
// 上游语义：refreshed 表示「每日额度已刷新」，不是「签到成功」。
func checkinLoomy(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	if acc.Token == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少 session"}, nil
	}
	// Loomy 的 refreshDaily 在 loomy 包里有完整实现（含读后写顺序保护），
	// 这里只做状态判定，实际领取交给 loomy.RefreshDaily。
	res, err := loomyRefreshDaily(ctx, acc)
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	return res, nil
}

// checkinMiniMax 走 MiniMax 的签到。
func checkinMiniMax(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少凭据"}, nil
	}
	h := bearer(tok)
	h["Content-Type"] = "application/json"
	raw, _, err := doJSON(ctx, http.MethodPost, "https://agent.minimaxi.com/v1/api/openplatform/user/sign_in", h, strings.NewReader("{}"), 1<<20)
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	return normalizeGenericCheckin(raw), nil
}

// checkinTrae 走 Trae 的签到。
func checkinTrae(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	// Trae 的签到需要签名，走 trae 包的实现
	return traeCheckin(ctx, acc)
}

// traeCheckinStatus 只查 Trae 签到状态。
func traeCheckinStatus(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	return traeCheckinState(ctx, acc)
}

// checkinZCode 走 ZCode 的礼包领取。
func checkinZCode(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少 jwt"}, nil
	}
	h := bearer(tok)
	h["Content-Type"] = "application/json"
	raw, _, err := doJSON(ctx, http.MethodPost, "https://zcode.z.ai/api/v1/zcode-plan/gift/claim", h, strings.NewReader("{}"), 1<<20)
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	return normalizeGenericCheckin(raw), nil
}

// checkinWorkBuddy 复用已有的 workbuddy 任务中心（它已包含签到等 10 项任务）。
func checkinWorkBuddy(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	res, err := workbuddyCheckin(ctx, acc)
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	return res, nil
}

// normalizeGenericCheckin 是通用归一：认 claimed / done / already 这几种说法。
func normalizeGenericCheckin(raw map[string]any) *CheckinResult {
	if raw == nil {
		return &CheckinResult{Outcome: CheckinUnknown, Message: "上游无响应"}
	}
	if msg, ok := raw["msg"].(string); ok && msg != "" {
		low := strings.ToLower(msg)
		switch {
		case strings.Contains(low, "already"), strings.Contains(msg, "已签"), strings.Contains(msg, "已领"):
			return &CheckinResult{Outcome: CheckinDone, Message: msg}
		case strings.Contains(low, "success"), strings.Contains(msg, "成功"):
			return &CheckinResult{Outcome: CheckinClaimed, Message: msg, Verified: true}
		}
	}
	if okv, ok := raw["success"].(bool); ok {
		if okv {
			return &CheckinResult{Outcome: CheckinClaimed, Message: "签到成功", Verified: true}
		}
		return &CheckinResult{Outcome: CheckinUnknown, Message: "上游返回失败，结果未确认"}
	}
	if code, ok := raw["code"].(float64); ok {
		switch int(code) {
		case 0:
			return &CheckinResult{Outcome: CheckinClaimed, Message: "签到成功", Verified: true}
		case 40001, 401:
			return &CheckinResult{Outcome: CheckinAuthRequired, Message: "登录失效，请重新登录"}
		}
	}
	return &CheckinResult{Outcome: CheckinUnknown, Message: "上游未给出明确结果，今天不重复领取"}
}

// classifyCheckinErr 把错误翻译成归一结果。
func classifyCheckinErr(err error) *CheckinResult {
	if err == nil {
		return &CheckinResult{Outcome: CheckinUnknown}
	}
	if errors.Is(err, ErrAllowanceAuth) {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "登录失效或接口权限不足，请重新登录后查询"}
	}
	return &CheckinResult{Outcome: CheckinFailed, Message: fmt.Sprintf("签到查询失败: %v", err), SafeToRetry: true}
}

// checkinDay 返回北京时间的日期字符串（上游用的是 GMT+08:00）。
func checkinDay(t time.Time) string {
	loc := time.FixedZone("CST", 8*3600)
	return t.In(loc).Format("2006-01-02")
}
