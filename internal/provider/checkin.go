package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"allin/internal/provider/doubaowork"
	"allin/internal/provider/minimax"
	"allin/internal/provider/zcode"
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
	"workbuddy": true,
	// workbuddy-ai 是国际站（www.workbuddy.ai）。签到接口与国内站同一套路径，
	// 只是域名不同 —— 漏了它会让国际号被判成「供应商没有已接入的签到接口」。
	// 实测国际站 /v2/billing/meter/daily-checkin 真实存在：
	//   {"code":10001,"msg":"签到活动未开启或已过期"}
	// 这是「活动未开」而不是「没有接口」，属于正常业务返回。
	"workbuddy-ai": true,
	"minimax-code": true,
	"raccoon":      true,
	"loomy":        true,
	"trae-cn":      true,
	"zcode":        true,
	"qoder_cn":     true,
	// 豆包工作：签到走 /alice/ug/campaign/v3/*，与其它家完全不同。
	// 注意上游 Java 版只做了只读查询，写入接口是我们按 campaign 结构推的，
	// 首次跑会验证并记录结果。
	"doubao-work": true,
}

// SupportsCheckin 判断这家是否有签到接口。
func SupportsCheckin(kind string) bool {
	return CheckinKindOf(kind) != ""
}

// CheckinKindOf 把任意别名归一成 checkinSupported 里的键。
//
// 面板要按「支持签到的家」列清单（包括还没登录的），必须有一个稳定的键可比对，
// 否则 minimax / trae / qoder 这些 ID 与 canonical 名不一致的会被漏掉。
func CheckinKindOf(kind string) string {
	if kind == "" {
		return ""
	}
	if k := NormalizeKind(kind); k != "" && checkinSupported[k] {
		return k
	}
	if checkinSupported[kind] {
		return kind
	}
	return ""
}

// CheckinKinds 返回所有接了签到的 canonical 供应商名（已排序）。
//
// 用途：面板「全供应商签到」要能列出「支持签到但还没登录」的家，
// 光看配置里有什么是不够的 —— 用户新登录一家后清单不该变样。
func CheckinKinds() []string {
	out := make([]string, 0, len(checkinSupported))
	for k := range checkinSupported {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Checkin 对一个账号执行签到。
//
// 返回的 Result 一定非 nil；err 只在「连结果都没拿到」时返回。
func Checkin(ctx context.Context, kind string, acc *AllowanceAccount) (*CheckinResult, error) {
	if acc == nil {
		return &CheckinResult{Outcome: CheckinFailed, Message: "账号为空"}, nil
	}
	// 证据链：记录阶段，失败时据此判断「能不能重试」。
	// 这是「查询失败」与「领取后未确认」的唯一区分依据。
	ev := BeginCheckinEvidence()
	ev.PrepareCredential()
	res, err := checkinWithEvidence(ctx, kind, acc, ev)
	if err != nil {
		// 连结果都没拿到：交给证据链推导
		return ev.CheckinFailure(err), nil
	}
	return res, nil
}

// checkinWithEvidence 按供应商分发，同时把阶段写进证据链。
func checkinWithEvidence(ctx context.Context, kind string, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	k := NormalizeKind(kind)
	// 除 ZCode / Qoder 这类「查询即领取」的之外，先标记进入状态查询阶段
	switch k {
	case "workbuddy", "raccoon", "loomy", "minimax-code", "trae-cn", "doubao-work":
		ev.QueryStatus()
	}
	switch k {
	case "workbuddy", "workbuddy-ai":
		// 两个站共用同一套签到路径，域名差异由 acc.Domain 决定
		// （checkinWorkBuddy 内部按 Domain 选 origin）。
		return checkinWorkBuddy(ctx, acc, ev)
	case "raccoon":
		return checkinRaccoon(ctx, acc, ev)
	case "loomy":
		return checkinLoomy(ctx, acc, ev)
	case "minimax-code":
		return checkinMiniMax(ctx, acc, ev)
	case "trae-cn":
		return checkinTrae(ctx, acc, ev)
	case "zcode":
		return checkinZCode(ctx, acc, ev)
	case "qoder_cn":
		// Qoder 的签到就是活动领奖，查询与领取共用同一套判定。
		return checkinQoder(ctx, acc, ev)
	case "doubao-work":
		return checkinDoubaoWork(ctx, acc, ev)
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
	case "qoder_cn":
		return qoderCampaignStatus(ctx, acc)
	case "doubao-work":
		return doubaoWorkCheckinStatus(ctx, acc)
	}
	// 其余家（workbuddy / workbuddy-ai / loomy / minimax-code / zcode）没有独立的
	// 「只读查状态」接口：上游只提供签到动作本身，状态就藏在签到响应里
	// （已签到 → code=10001 今天已签到；没活动 → code=10001 签到活动未开启或已过期；
	//  成功 → code=0 + credit）。所以这里不再让用户以为「功能坏了」，
	// 文案直接说清楚「点签到就会返回真实状态」。
	return &CheckinResult{
		Outcome: CheckinUnknown,
		Message: "该供应商没有只读的签到状态接口（上游把状态放签到响应里）：直接点「签到」就会返回真实状态 —— 已签到会回「今天已签到」，无活动会回「签到活动未开启或已过期」，成功会回本次积分",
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
func checkinRaccoon(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少凭据"}, nil
	}

	before, _, err := raccoonReadBills(ctx, tok)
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

	// 从这里开始「可能已经发出领取请求」—— 之后的失败不能当没发过。
	ev.Claim()

	// 触发发放。
	//
	// 关键：这一步必须带「桌面版 UA」，否则上游不认、不发放。
	// 上游 sendRaccoonAccountRequest 里 desktop=true 时用的是
	//   Mozilla/5.0 (Windows NT 10.0; Win64; x64) XiaoHuanXiong/1.0
	// 而账单接口用普通 "Mozilla/5.0"。
	// 之前我给两者都用了默认 UA，结果 setting_info 返回 200 但不发放，
	// 账单里永远没有新增记录，签到只能报 unknown。
	if _, _, err := doJSONWith(ctx, allowanceClientFor(KindRaccoon), http.MethodGet,
		"https://xiaohuanxiong.com/api/web/office/v3/setting_info",
		raccoonHeaders(tok, true), nil, 1<<20); err != nil {
		return classifyCheckinErr(err), nil
	}

	// 再读一次账单，看有没有新增
	after, _, err := raccoonReadBills(ctx, tok)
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

// 小浣熊账单翻页参数（对齐上游 BILL_PAGE_SIZE / BILL_MAX_PAGES）。
const (
	raccoonBillPageSize = 20
	raccoonBillMaxPages = 5
)

// raccoonReadBills 读小浣熊账单，按上游规则翻页。
//
// 上游 readBills 的逻辑（必须照抄，否则判断会错）：
//   - 最多翻 5 页，每页 20 条
//   - 某页返回不足 20 条 → 读全了，complete=true，停止
//   - 某页数据畸形、或这一页没有新增条目 → 停止，complete=false
//   - 达到 5 页上限仍未读全 → complete=false
//
// 我之前的实现只读一页，然后按「有没有非今天的记录」猜完整性 ——
// 账号用得勤时一页全是今天的记录，于是永远判「不完整」，
// 签到永远出不来结果。这是错的。
func raccoonReadBills(ctx context.Context, tok string) (map[string]any, bool, error) {
	cli := allowanceClientFor(KindRaccoon)
	seen := map[string]bool{}
	allItems := []any{}
	complete := false

	for page := 0; page < raccoonBillMaxPages; page++ {
		offset := page * raccoonBillPageSize
		url := fmt.Sprintf(
			"https://xiaohuanxiong.com/api/web/points/v1/bills?paging.limit=%d&paging.offset=%d",
			raccoonBillPageSize, offset)
		h := raccoonHeaders(tok, false)
		raw, _, err := doJSONWith(ctx, cli, http.MethodGet, url, h, nil, 1<<20)
		if err != nil {
			if page == 0 {
				return nil, false, err
			}
			break
		}
		items := raccoonBillItems(raw)
		before := len(seen)
		for _, it := range items {
			k := raccoonBillKey(it)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			allItems = append(allItems, it)
		}
		// 不足一页 → 读全了
		if len(items) < raccoonBillPageSize {
			complete = true
			break
		}
		// 这一页没有新增条目 → 上游在重复返回，停止
		if len(seen) == before {
			break
		}
	}

	// 组装成与单页响应同形的结构，供后续函数复用
	return map[string]any{
		"data": map[string]any{
			"items":    allItems,
			"complete": complete,
		},
	}, complete, nil
}

// raccoonHeaders 返回小浣熊请求头。
//
// desktop=true 用桌面版 UA（触发发放的 setting_info 必须用这套），
// 否则用普通 UA（账单、余额查询用这套）。
func raccoonHeaders(tok string, desktop bool) map[string]string {
	ua := "Mozilla/5.0"
	if desktop {
		ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) XiaoHuanXiong/1.0"
	}
	return map[string]string{
		"Authorization":   "Bearer " + tok,
		"Accept":          "application/json",
		"Accept-Encoding": "identity",
		"User-Agent":      ua,
	}
}

// raccoonBillKey 生成账单条目的去重键（对齐上游 key()）。
func raccoonBillKey(it any) string {
	m, ok := it.(map[string]any)
	if !ok {
		return ""
	}
	if id, _ := m["bill_id"].(string); id != "" {
		return id
	}
	if id, _ := m["biz_id"].(string); id != "" {
		return id
	}
	created, _ := m["created_at"].(string)
	points, _ := m["points"].(float64)
	return fmt.Sprintf("%s:%v", created, points)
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

// raccoonBillsComplete 读账单时算好的完整性标记。
//
// 上游的判据是「翻到某页不足 20 条」，不是猜。
func raccoonBillsComplete(raw map[string]any) bool {
	data, _ := raw["data"].(map[string]any)
	if data == nil {
		return false
	}
	if complete, ok := data["complete"].(bool); ok {
		return complete
	}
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
	raw, _, err := raccoonReadBills(ctx, tok)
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
func checkinLoomy(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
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
//
// 必须走签名接口，不能用裸 HTTP：
//
//	GET {agent.minimaxi.com}/minimax-cloud/api/v1/signin/status
//	GET {agent.minimaxi.com}/minimax-cloud/api/v1/signin/claim
//
// 两个都要带 yy / x-timestamp / x-signature 三个签名头，缺一个上游直接拒。
//
// 这套签名 + 面板解析在 minimax 包里已经完整实现了（CheckinFull），
// 这里直接调它，不要自己拼请求 —— 之前我拼了个 /v1/api/openplatform/user/sign_in，
// 那个端点根本不存在。
func checkinMiniMax(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	if acc.Access == "" && acc.Token == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少凭据"}, nil
	}
	tok := acc.Access
	if tok == "" {
		tok = acc.Token
	}
	ma := &minimax.Account{
		Name:    acc.Name,
		Access:  tok,
		Refresh: acc.Refresh,
		Expires: acc.Expires,
		UserID:  acc.UID,
		GroupID: acc.Group,
	}
	res, err := minimax.CheckinFull(ctx, ma)
	if err != nil {
		if errors.Is(err, minimax.ErrAlreadyChecked) {
			return &CheckinResult{Outcome: CheckinDone, Message: "今日已签到", Verified: true}, nil
		}
		if errors.Is(err, minimax.ErrNotEligible) {
			return &CheckinResult{Outcome: CheckinIneligible, Message: "今天不可领取"}, nil
		}
		if errors.Is(err, minimax.ErrInactive) {
			return &CheckinResult{Outcome: CheckinInactive, Message: "不在签到周期内"}, nil
		}
		return classifyCheckinErr(err), nil
	}
	if res == nil {
		return &CheckinResult{Outcome: CheckinUnknown, Message: "签到未返回结果"}, nil
	}
	out := &CheckinResult{Credit: res.Credit, Streak: res.DayStatus}
	switch res.Outcome {
	case "claimed":
		out.Outcome = CheckinClaimed
		out.Message = "签到成功"
		out.Verified = true
	case "done":
		out.Outcome = CheckinDone
		out.Message = "今日已签到"
		out.Verified = true
	case "ineligible":
		out.Outcome = CheckinIneligible
		out.Message = "今天不可领取"
	case "inactive":
		out.Outcome = CheckinInactive
		out.Message = "不在签到周期内"
	default:
		out.Outcome = CheckinUnknown
		out.Message = "签到结果未确认: " + res.Outcome
	}
	return out, nil
}

// checkinTrae 走 Trae 的签到。
func checkinTrae(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	// Trae 的签到需要签名，走 trae 包的实现
	return traeCheckin(ctx, acc, ev)
}

// traeCheckinStatus 只查 Trae 签到状态。
func traeCheckinStatus(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	return traeCheckinState(ctx, acc)
}

// Qoder CN 的签到实际是「活动领奖」（campaign）。
//
// 上游 QoderCheckin 的两个端点：
//
//	GET https://openapi.qoder.com.cn/sash/api/v1/me/campaigns        活动列表
//	GET https://gateway.qoder.com.cn/sash/api/v1/me/daily-check-in/status  老的每日签到（已休眠）
//
// 判定规则（照抄上游 campaignStatus）：
//   - 只看 actionType == "CLAIM_BENEFIT" 的活动
//   - 窗口必须有效：start > 0 且 end > start
//   - now < start  → 记下最早开始时间，继续
//   - now >= end   → 跳过（已过期）
//   - claimStatus 只能是 CLAIMED / CLAIMABLE，其它跳过
//   - 同一时刻出现两个有效窗口 → 报错（上游判为 Ambiguous）
//   - 一个有效窗口都没有 → not_offered（不是「没有签到功能」）
//
// 关键：上游明确「没有可领活动」不等于「签到不存在」，也不能据此判失败。
const (
	qoderCampaignsURL = "https://openapi.qoder.com.cn/sash/api/v1/me/campaigns"
)

// checkinQoder 是「签到」入口：Qoder 的签到即活动领奖。
//
// 领取需要具体的 campaignId，且上游要求面板二次确认，
// 所以这里只做到「查到状态」，可领时返回 available 并附上活动 id。
func checkinQoder(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	return qoderCampaignStatus(ctx, acc)
}

// qoderCampaignStatus 查 Qoder 当前可领活动。
func qoderCampaignStatus(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	if acc == nil {
		return &CheckinResult{Outcome: CheckinUnknown, Message: "账号为空"}, nil
	}
	tok := acc.Device
	if tok == "" {
		tok = acc.Access
	}
	if tok == "" {
		tok = acc.Token
	}
	if tok == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少凭据"}, nil
	}
	raw, status, err := doJSONWith(ctx, allowanceClientFor(KindQoder), http.MethodGet,
		qoderCampaignsURL, bearer(tok), nil, 1<<20)
	if err != nil {
		if errors.Is(err, ErrAllowanceAuth) || status == 401 || status == 403 {
			return &CheckinResult{Outcome: CheckinAuthRequired, Message: "Qoder 活动查询需要重新登录"}, nil
		}
		return classifyCheckinErr(err), nil
	}
	campaigns, _ := raw["campaigns"].([]any)
	if campaigns == nil {
		if data, ok := raw["data"].(map[string]any); ok {
			campaigns, _ = data["campaigns"].([]any)
		}
	}
	if campaigns == nil {
		return &CheckinResult{Outcome: CheckinUnknown, Message: "活动列表缺失，结果未确认"}, nil
	}

	now := time.Now().Unix()
	var next int64
	var current *CheckinResult
	var currentID string
	for _, it := range campaigns {
		item, ok := it.(map[string]any)
		if !ok {
			return &CheckinResult{Outcome: CheckinUnknown, Message: "活动数据格式异常"}, nil
		}
		if action, _ := item["actionType"].(string); action != "CLAIM_BENEFIT" {
			continue
		}
		id, _ := item["campaignId"].(string)
		start := qoderTime(item["startAt"])
		end := qoderTime(item["endAt"])
		if id == "" || start <= 0 || end <= start {
			return &CheckinResult{Outcome: CheckinUnknown, Message: "活动窗口数据异常"}, nil
		}
		if now < start {
			if next == 0 || start < next {
				next = start
			}
			continue
		}
		if now >= end {
			continue
		}
		claimStatus, _ := item["claimStatus"].(string)
		if claimStatus != "CLAIMED" && claimStatus != "CLAIMABLE" {
			continue
		}
		if current != nil {
			return &CheckinResult{Outcome: CheckinUnknown, Message: "同时存在多个有效活动窗口，结果未确认"}, nil
		}
		if claimStatus == "CLAIMED" {
			credit := qoderCredit(item)
			current = &CheckinResult{
				Outcome: CheckinDone, Message: "本轮活动已领取",
				Credit: credit, Verified: true,
			}
		} else {
			current = &CheckinResult{
				Outcome: CheckinAvailable, Message: "本轮活动可领取",
			}
		}
		currentID = id
	}
	if current != nil {
		_ = currentID
		return current, nil
	}
	res := &CheckinResult{
		Outcome: CheckinInactive,
		Message: "官方奖励活动列表当前未提供可领取的每日奖励（不代表签到功能不存在）",
	}
	if next > 0 {
		res.Message += "，下个活动 " + time.Unix(next, 0).Format("01-02 15:04") + " 开始"
	}
	return res, nil
}

// qoderTime 把活动时间解析成 Unix 秒。
func qoderTime(v any) int64 {
	switch x := v.(type) {
	case float64:
		n := int64(x)
		if n > 1e12 {
			return n / 1000
		}
		if n > 0 {
			return n
		}
	case string:
		for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02 15:04:05"} {
			if t, err := time.Parse(layout, x); err == nil {
				return t.Unix()
			}
		}
	}
	return 0
}

// qoderCredit 从活动条目里取奖励积分数（配置值，不是已到账证据）。
func qoderCredit(item map[string]any) int {
	for _, k := range []string{"rewardCredits", "reward_credits", "credits"} {
		if v, ok := item[k].(float64); ok && v > 0 {
			return int(v)
		}
	}
	if benefit, ok := item["benefit"].(map[string]any); ok {
		for _, k := range []string{"rewardCredits", "credits", "amount"} {
			if v, ok := benefit[k].(float64); ok && v > 0 {
				return int(v)
			}
		}
	}
	return 0
}

// checkinZCode 走 ZCode 的 gift 领取。
//
// 完整流程（对齐上游 ZCodeGiftControl.claimAll + ZCodeAuth）：
//  1. GET  /api/v1/marketing/touch            读可领计划 feed
//  2. GET  /api/v1/zcode-plan/billing/balance?app_version=3.17.2   读余额
//  3. GET  /api/v1/client/configs             查验证码开关
//  4. POST /api/v1/zcode-plan/billing/claim   带 plan_id 领取
//
// 铁律（全部照抄上游）：
//   - feed 读不懂 → 一个都不领（未知不是「没有」，更不是「全都领」）
//   - 可领列表为空 → not_offered，不是失败
//   - 需要验证码 / 读不到验证码配置 → 一个请求都不发
//   - 领取结果不确定 → unknown，当天不重放
func checkinZCode(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	jwt := acc.Refresh
	if jwt == "" && strings.Count(acc.Access, ".") == 2 {
		jwt = acc.Access
	}
	if jwt == "" {
		return &CheckinResult{Outcome: CheckinAuthRequired, Message: "缺少 ZCode session JWT（gift 额度挂在 JWT 上，API Key 花不到）"}, nil
	}
	za := &zcode.Account{
		ID:     acc.ID,
		Name:   acc.Name,
		Site:   acc.Realm,
		JWT:    jwt,
		Device: acc.Device,
		Key:    acc.Access,
	}

	plans, known, err := zcode.FetchPlans(ctx, za)
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	if !known {
		// feed 读不懂：不能当成「没有可领」
		return &CheckinResult{
			Outcome: CheckinUnknown,
			Message: "ZCode 可领取计划数据不完整，未发起领取",
		}, nil
	}
	if len(plans) == 0 {
		return &CheckinResult{
			Outcome: CheckinInactive,
			Message: "ZCode 当前没有可领取的赠送计划（不代表账号有问题）",
		}, nil
	}

	// 从这里开始可能已发出领取请求
	ev.Claim()

	// 逐个领
	var claimed []string
	var done []string
	var ineligible []string
	var failedMsg string
	for _, p := range plans {
		err := zcode.Claim(ctx, za, p.PlanID)
		switch {
		case err == nil:
			claimed = append(claimed, p.Name)
		case errors.Is(err, zcode.ErrCaptcha):
			return &CheckinResult{
				Outcome: CheckinCaptcha,
				Message: "ZCode 领取需要它自己客户端的验证码，请在 ZCode 客户端里领取",
			}, nil
		case errors.Is(err, zcode.ErrUnknown):
			return &CheckinResult{
				Outcome: CheckinUnknown,
				Message: "ZCode 领取结果未确认，今天不重复领取",
			}, nil
		default:
			msg := err.Error()
			low := strings.ToLower(msg)
			if strings.Contains(low, "already") || strings.Contains(msg, "已领") {
				done = append(done, p.Name)
			} else if strings.Contains(low, "not eligible") || strings.Contains(low, "ineligible") ||
				strings.Contains(msg, "1004") {
				ineligible = append(ineligible, p.Name)
			} else {
				failedMsg = msg
			}
		}
	}

	if len(claimed) > 0 {
		return &CheckinResult{
			Outcome:  CheckinClaimed,
			Message:  "已领取：" + strings.Join(claimed, "、"),
			Verified: true,
		}, nil
	}
	if len(done) > 0 {
		return &CheckinResult{
			Outcome:  CheckinDone,
			Message:  "今日已领取：" + strings.Join(done, "、"),
			Verified: true,
		}, nil
	}
	if len(ineligible) > 0 {
		return &CheckinResult{
			Outcome: CheckinIneligible,
			Message: "当前账号不具备领取资格：" + strings.Join(ineligible, "、"),
		}, nil
	}
	if failedMsg != "" {
		return &CheckinResult{Outcome: CheckinFailed, Message: failedMsg, SafeToRetry: true}, nil
	}
	return &CheckinResult{Outcome: CheckinUnknown, Message: "领取结果未确认"}, nil
}

// checkinWorkBuddy 复用已有的 workbuddy 任务中心（它已包含签到等 10 项任务）。
func checkinWorkBuddy(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	res, err := workbuddyCheckin(ctx, acc, ev)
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

// checkinDoubaoWork 是豆包工作的签到。
//
// 与其它家最大的不同：它要先查 campaign detail 判断「今天签没签」，
// 已签就立刻返回，不重复提交 —— 豆包对重复提交比较敏感。
// 签完还会再查一次确认（见 doubaowork.Checkin 的第三步），
// 不把「接口返回 ok」当成成功。
func checkinDoubaoWork(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	cookie := acc.Access
	if cookie == "" {
		cookie = acc.Token
	}
	da := &doubaowork.Account{Cookie: cookie, BotID: acc.Domain, CampaignGroup: acc.Realm}

	ev.QueryStatus()
	res := doubaowork.Checkin(ctx, da)
	if res.Status == "failed" {
		// 失败前先把阶段推进到「已发出」，证据链据此决定能不能重试
		ev.Claim()
		return &CheckinResult{
			Outcome: CheckinFailed,
			Message: res.Message,
		}, nil
	}

	switch res.Status {
	case "already":
		return &CheckinResult{
			Outcome: CheckinDone,
			Message: res.Message,
			Credit:  res.Points,
		}, nil
	case "skipped":
		return &CheckinResult{
			Outcome: CheckinIneligible,
			Message: res.Message,
		}, nil
	}

	ev.Confirm()
	return &CheckinResult{
		Outcome: CheckinClaimed,
		Message: res.Message,
		Credit:  res.Points,
	}, nil
}

// doubaoWorkCheckinStatus 只查豆包的签到状态，不领取。
//
// 与 checkinDoubaoWork 的区别：这里绝不提交领取请求，
// 面板「签到状态」页刷新时用，避免误触。
func doubaoWorkCheckinStatus(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	cookie := acc.Access
	if cookie == "" {
		cookie = acc.Token
	}
	da := &doubaowork.Account{Cookie: cookie, BotID: acc.Domain, CampaignGroup: acc.Realm}
	st, err := doubaowork.QueryCheckinStatus(ctx, da)
	if err != nil {
		return &CheckinResult{Outcome: CheckinUnknown, Message: err.Error()}, nil
	}
	if st == nil || !st.Found {
		return &CheckinResult{Outcome: CheckinIneligible, Message: "账号没有可签到的活动"}, nil
	}
	if st.Claimed {
		return &CheckinResult{
			Outcome: CheckinDone,
			Message: fmt.Sprintf("今天已签到（连签 %d 天）", st.Streak),
			Credit:  st.Points,
		}, nil
	}
	return &CheckinResult{
		Outcome: CheckinAvailable,
		Message: fmt.Sprintf("今天未签到，可领 %d 分（连签 %d 天）", st.Points, st.Streak),
		Credit:  st.Points,
	}, nil
}
