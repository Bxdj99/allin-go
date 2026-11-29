package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"allin/internal/provider/loomy"
	"allin/internal/provider/trae"
	"allin/internal/provider/workbuddy"
)

// 把各家已有的签到实现桥接到统一的 CheckinResult。

// WorkBuddyCheckinFunc 是外部注入的 WorkBuddy 签到实现。
//
// 为什么要注入：WorkBuddy 的签到逻辑在 gateway 包里（doCheckin），
// 它还要做 heatmap 交叉验证、写回配置等只有 gateway 知道的事。
// provider 包不能反向依赖 gateway，所以留一个注册点。
//
// 注册方：gateway 包在初始化时调用 SetWorkBuddyCheckin。
var WorkBuddyCheckinFunc func(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error)

// SetWorkBuddyCheckin 注册 WorkBuddy 的签到实现。
func SetWorkBuddyCheckin(fn func(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error)) {
	WorkBuddyCheckinFunc = fn
}

// workbuddyCheckin 调注入的 WorkBuddy 签到实现。
//
// 之前的实现有个 bug：这里直接调 workbuddy.RunAllTasks，但
// TaskOptions.Checkin 是 nil（签到回调由 gateway 注入），
// 所以 RunAllTasks 里的签到这一步压根没跑，10 个账号全返回
// 「签到未产生结果」。现在改成走注入。
func workbuddyCheckin(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	if WorkBuddyCheckinFunc == nil {
		return &CheckinResult{
			Outcome: CheckinUnknown,
			Message: "WorkBuddy 签到实现未注册（内部错误）",
		}, nil
	}
	return WorkBuddyCheckinFunc(ctx, acc)
}

// mapWorkbuddyOutcome 把 workbuddy 的 Outcome 翻译成统一状态。
func mapWorkbuddyOutcome(r workbuddy.TaskResult) *CheckinResult {
	msg := r.Outcome.Message
	status := strings.ToLower(string(r.Outcome.Status))
	switch status {
	case "ok", "success", "claimed":
		return &CheckinResult{Outcome: CheckinClaimed, Message: msg, Verified: true}
	case "already", "done":
		return &CheckinResult{Outcome: CheckinDone, Message: msg, Verified: true}
	case "skipped", "locked":
		return &CheckinResult{Outcome: CheckinInactive, Message: msg}
	case "failed":
		return &CheckinResult{Outcome: CheckinFailed, Message: msg, SafeToRetry: true}
	}
	return &CheckinResult{Outcome: CheckinUnknown, Message: msg}
}

// loomyRefreshDaily 调 Loomy 的每日首次登录刷新。
//
// 上游语义：refreshed = 「每日额度已刷新」，不是「签到成功」。
func loomyRefreshDaily(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	la := &loomy.Account{ID: acc.ID, Name: acc.Name, Token: acc.Token, ExpiresAt: acc.Expires}
	outcome, before, after, err := loomy.RefreshDaily(ctx, la)
	if err != nil {
		return nil, err
	}
	res := &CheckinResult{Outcome: CheckinRefreshed, Message: "每日额度已刷新"}
	if before != nil && after != nil && *after > *before {
		res.Credit = int(*after - *before)
	}
	switch strings.ToLower(outcome) {
	case "already", "done":
		res.Outcome = CheckinDone
		res.Message = "今日已领取"
	case "failed":
		res.Outcome = CheckinFailed
		res.SafeToRetry = true
	case "refreshed", "ok", "success":
		res.Outcome = CheckinRefreshed
	}
	return res, nil
}

// Trae 签到：上游 TraeAuth.checkin 的真实流程。
//
// 端点（AUTH_HOST = https://api.trae.cn）：
//
//	POST /trae/api/v2/ug/checkin_credits/status   查状态
//	POST /trae/api/v2/ug/checkin_credits/claim    领取
//	POST /trae/api/v2/ug/checkin_credits/status   领完再查一次确认
//
// body 固定 {"req_source":1}，头要用 ugHeaders（带 x-device-id 的 15 位数字）。
//
// 上游的业务码语义：
//
//	9074 → ineligible（上游拒绝签到，不执行备用请求）
//	9095 → ineligible
//	其他非 0 → rejected
//	claim 后 checked_in=true 才算 done，否则 unknown
func traeCheckin(ctx context.Context, acc *AllowanceAccount, ev *CheckinEvidence) (*CheckinResult, error) {
	status, err := traeCheckinCall(ctx, acc, "status")
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	if code := traeBusinessCode(status); code != "" && code != "0" {
		return &CheckinResult{Outcome: CheckinIneligible, Message: "上游拒绝查询签到状态: " + code}, nil
	}
	if checked, _ := status["checked_in"].(bool); checked {
		return &CheckinResult{Outcome: CheckinDone, Message: "今日已签到", Verified: true}, nil
	}
	if enable, has := status["enable"].(bool); has && !enable {
		return &CheckinResult{Outcome: CheckinInactive, Message: "签到活动未开放"}, nil
	}

	ev.Claim()
	claim, err := traeCheckinCall(ctx, acc, "claim")
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	switch code := traeBusinessCode(claim); code {
	case "9074":
		return &CheckinResult{Outcome: CheckinIneligible, Message: "9074：上游拒绝签到"}, nil
	case "9095":
		return &CheckinResult{Outcome: CheckinIneligible, Message: "9095：当前账号不具备领取资格"}, nil
	case "", "0":
		// 继续确认
	default:
		return &CheckinResult{Outcome: CheckinUnknown, Message: "领取被上游拒绝: " + code}, nil
	}

	after, err := traeCheckinCall(ctx, acc, "status")
	if err != nil {
		// 领取已发出但确认失败 → unknown，今天不重领
		return &CheckinResult{Outcome: CheckinUnknown, Message: "领取已发出但状态确认失败，今天不重复领取"}, nil
	}
	if code := traeBusinessCode(after); code != "" && code != "0" {
		return &CheckinResult{Outcome: CheckinUnknown, Message: "领取后状态查询异常，今天不重复领取"}, nil
	}
	if checked, _ := after["checked_in"].(bool); checked {
		return &CheckinResult{Outcome: CheckinClaimed, Message: "签到成功", Verified: true}, nil
	}
	return &CheckinResult{Outcome: CheckinUnknown, Message: "领取已发出但上游未确认，今天不重复领取"}, nil
}

// traeCheckinState 只查状态，不领取。
func traeCheckinState(ctx context.Context, acc *AllowanceAccount) (*CheckinResult, error) {
	status, err := traeCheckinCall(ctx, acc, "status")
	if err != nil {
		return classifyCheckinErr(err), nil
	}
	if code := traeBusinessCode(status); code != "" && code != "0" {
		return &CheckinResult{Outcome: CheckinUnknown, Message: "上游返回业务码 " + code}, nil
	}
	if checked, _ := status["checked_in"].(bool); checked {
		return &CheckinResult{Outcome: CheckinDone, Message: "今日已签到", Verified: true}, nil
	}
	if enable, has := status["enable"].(bool); has && !enable {
		return &CheckinResult{Outcome: CheckinInactive, Message: "签到活动未开放"}, nil
	}
	return &CheckinResult{Outcome: CheckinNotChecked, Message: "今日尚未签到"}, nil
}

// traeCheckinCall 打一次签到相关接口（status / claim）。
func traeCheckinCall(ctx context.Context, acc *AllowanceAccount, action string) (map[string]any, error) {
	if acc.Token == "" {
		return nil, ErrAllowanceAuth
	}
	// uid 缺失时从 token 里解：x-uid 缺了上游会回假的限流或 9004，
	// 看起来像参数错误，其实是身份没带上。
	uid := acc.UID
	if uid == "" {
		uid = trae.UIDFromToken(acc.Token)
	}
	ta := &trae.Account{
		UID: uid, Token: acc.Token, DeviceID: acc.Device,
		MachineID: acc.Machine, PublicKey: acc.PublicK, PrivateKey: acc.PrivateK,
		Expires: acc.Expires, Name: acc.Name,
	}
	body := []byte(`{"req_source":1}`)
	url := "https://api.trae.cn/trae/api/v2/ug/checkin_credits/" + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	for k, v := range trae.Headers(ta) {
		req.Header.Set(k, v)
	}
	// ugHeaders 的额外字段（上游 checkinCall 用的是这套）
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) TRAE-SOLO-CN/0.1.69 Chrome/120.0.6099.291 Electron/28.2.10 Safari/537.36")
	req.Header.Set("x-device-type", "Windows")
	req.Header.Set("x-os-version", "10.0.22631")

	resp, err := trae.DoFingerprinted(req, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, ErrAllowanceAuth
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Trae 签到 HTTP %d", resp.StatusCode)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("Trae 签到响应解析失败: %w", err)
	}
	if d, ok := doc["data"].(map[string]any); ok {
		doc = d
	}
	return doc, nil
}

// traeBusinessCode 取上游业务码。
func traeBusinessCode(m map[string]any) string {
	if m == nil {
		return ""
	}
	for _, k := range []string{"code", "biz_code", "err_code"} {
		switch v := m[k].(type) {
		case string:
			if v != "" {
				return v
			}
		case float64:
			return fmt.Sprintf("%d", int64(v))
		}
	}
	return ""
}
