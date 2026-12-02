package gateway

import (
	"context"
	"fmt"
	"strings"

	"allin/internal/config"
	"allin/internal/provider"
)

// 把 gateway 侧的 WorkBuddy 签到实现注册进 provider 包。
//
// WorkBuddy 的签到不能只发一个请求了事：doCheckin 还要做
// heatmap 交叉验证（区分「真已签」和「状态位被占但没到账」），
// 并且要把结果写回配置。这些只有 gateway 知道，所以由这里注册。

func init() {
	provider.SetWorkBuddyCheckin(workbuddyCheckinViaGateway)
}

// workbuddyCheckinViaGateway 供 provider.Checkin 调用。
func workbuddyCheckinViaGateway(ctx context.Context, acc *provider.AllowanceAccount) (*provider.CheckinResult, error) {
	if acc == nil || acc.Token == "" {
		return &provider.CheckinResult{Outcome: provider.CheckinAuthRequired, Message: "缺少凭据"}, nil
	}
	// 还原成 config.Account 交给 doCheckin
	ca := &config.Account{
		ID:      acc.ID,
		Name:    acc.Name,
		Type:    acc.Type,
		Access:  acc.Access,
		Refresh: acc.Refresh,
		UID:     acc.UID,
		Domain:  acc.Domain,
		Realm:   acc.Realm,
		Expires: acc.Expires,
	}
	if ca.Access == "" {
		ca.Access = acc.Token
	}
	origin := "https://copilot.tencent.com"
	if acc.Realm == "global" {
		origin = "https://www.workbuddy.ai"
	}

	credit, streak, outcome, err := defaultServerForCheckin.doCheckin(origin, ca)
	if err != nil {
		return mapWorkBuddyCheckinOutcome(outcome, credit, streak, err.Error()), nil
	}
	return mapWorkBuddyCheckinOutcome(outcome, credit, streak, ""), nil
}

// mapWorkBuddyCheckinOutcome 把 doCheckin 的字符串结果翻译成统一状态。
func mapWorkBuddyCheckinOutcome(outcome string, credit, streak int, errMsg string) *provider.CheckinResult {
	o := strings.ToLower(strings.TrimSpace(outcome))
	res := &provider.CheckinResult{Credit: credit, Streak: streak}
	switch o {
	case "ok", "claimed":
		res.Outcome = provider.CheckinClaimed
		res.Message = "签到成功"
		res.Verified = true
	case "already", "done":
		res.Outcome = provider.CheckinDone
		res.Message = "今日已签到"
		res.Verified = true
	case "sign_in_required":
		res.Outcome = provider.CheckinAuthRequired
		res.Message = "登录失效，请重新登录"
	case "network":
		res.Outcome = provider.CheckinFailed
		res.Message = "网络错误"
		res.SafeToRetry = true
	case "bad_response":
		res.Outcome = provider.CheckinUnknown
		res.Message = "上游返回非 JSON，结果未确认"
	case "failed":
		res.Outcome = provider.CheckinFailed
		res.SafeToRetry = true
	case "inactive":
		// 这个号没有签到活动（上游 checkin-status 明确 active=false）。
		// 不是故障，不该标红，也不该反复重试。
		res.Outcome = provider.CheckinInactive
		if errMsg != "" {
			res.Message = "无签到活动：" + errMsg
		} else {
			res.Message = "无签到活动（该账号未开启签到）"
		}
	case "":
		res.Outcome = provider.CheckinUnknown
		res.Message = "上游未给出明确结果"
	default:
		// 未知 outcome 一律按「结果未确认」处理，当天不重放
		res.Outcome = provider.CheckinUnknown
		res.Message = "签到结果未确认: " + outcome
	}
	if errMsg != "" && res.Message == "" {
		res.Message = errMsg
	}
	return res
}

// defaultServerForCheckin 是注册用的 Server 句柄。
//
// doCheckin 只用到 a（账号）与常量，不碰 Server 的字段，
// 所以这里给一个零值实例就够。不用全局 *Server 是因为
// 注册发生在 init 期，此时真正的 Server 还没创建。
var defaultServerForCheckin = &Server{}

var _ = fmt.Sprintf
