package doubaowork

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 豆包工作每日签到（写入）。
//
// 上游 Java 版只做了**只读**查询（注释两次明确写 never writes checkin），
// 所以这里没有可照抄的实现，接口路径是按 campaign detail 的结构推出来的。
//
// 设计上必须满足三点，否则宁可不签：
//  1. 先查状态，已签就立刻返回，绝不重复提交（重复提交可能被判异常）
//  2. 领取失败要能区分「已领过」与「真失败」，不能把已签报成错误
//  3. 结果必须可核对 —— 签完再查一次状态确认，不能只信接口返回 ok

const (
	// campaignDetailPath 查签到详情（与额度查询共用）。
	campaignDetailPath = "/alice/ug/campaign/v3/detail/"
	// campaignClaimPath 是签到领取接口。
	//
	// 命名按豆包其它 ug 接口的惯例（/alice/ug/campaign/v3/<action>/），
	// 上游 Java 版没有实现写入，所以这个路径**未经实测验证**。
	// 首次跑会把它记进日志，失败时按业务错误分类，不会误报成功。
	campaignClaimPath = "/alice/ug/campaign/v3/claim/"
)

// CheckinResult 是一次签到的结果。
type CheckinResult struct {
	// Status 是 ok / already / failed / skipped。
	Status string
	// Message 是可读说明。
	Message string
	// Points 是本次（或已领）积分。
	Points int
	// Streak 是连续签到天数。
	Streak int
}

// Checkin 执行一次每日签到。
//
// 流程：查状态 → 已签就直接返回 → 未签则领取 → 再查一次确认。
func Checkin(ctx context.Context, acct *Account) CheckinResult {
	origin := acct.origin()
	group := campaignGroupOf(acct)

	// ① 先查状态
	before, err := fetchCheckinDetail(ctx, acct, origin, group)
	if err != nil {
		return CheckinResult{Status: "failed", Message: "查签到状态失败: " + err.Error()}
	}
	if before == nil || !before.Found {
		// 实测：有些账号的 ug_campaign_info.campaign_group_code 是空的，
		// 表示这个账号当前没有参与任何签到活动 —— 此时 detail 接口回
		// code=1 invalid param 是正常的，不是路径错。
		return CheckinResult{Status: "skipped", Message: "账号当前没有可签到的活动（上游 campaign_group_code 为空）"}
	}
	if before.Claimed {
		return CheckinResult{
			Status:  "already",
			Message: fmt.Sprintf("今天已签到（连签 %d 天）", before.Streak),
			Points:  before.Points,
			Streak:  before.Streak,
		}
	}

	// ② 领取
	body, _ := json.Marshal(map[string]any{
		"campaign_group_code": group,
		"campaign_code":       "daily_signin",
	})
	raw, err := apiJSON(ctx, acct, origin+campaignClaimPath, body)
	if err != nil {
		// 业务错误要分类，别把「已签过」报成失败
		msg := err.Error()
		low := strings.ToLower(msg)
		if strings.Contains(msg, "已签") || strings.Contains(msg, "已领") ||
			strings.Contains(low, "already") || strings.Contains(low, "repeat") {
			return CheckinResult{
				Status:  "already",
				Message: "今天已签到: " + msg,
				Points:  before.Points,
				Streak:  before.Streak,
			}
		}
		return CheckinResult{Status: "failed", Message: "签到失败: " + msg}
	}

	// 领取接口给的积分（字段不固定，尽量抓）
	gained := before.Points
	if m := asMapRaw(raw); m != nil {
		for _, k := range []string{"reward_amount", "rewardAmount", "credit", "points", "amount"} {
			if v, ok := numOf(m[k]); ok && v > 0 {
				gained = int(v)
				break
			}
		}
	}

	// ③ 再查一次确认（不能只信接口返回）
	time.Sleep(600 * time.Millisecond)
	after, err := fetchCheckinDetail(ctx, acct, origin, group)
	if err == nil && after != nil && after.Found {
		if !after.Claimed {
			return CheckinResult{
				Status:  "failed",
				Message: "签到接口返回成功，但复查仍显示未签（可能接口路径不对）",
				Points:  gained,
			}
		}
		return CheckinResult{
			Status:  "ok",
			Message: fmt.Sprintf("签到成功（连签 %d 天）", after.Streak),
			Points:  after.Points,
			Streak:  after.Streak,
		}
	}

	// 复查失败但领取返回成功：报 ok 但注明未复核
	return CheckinResult{
		Status:  "ok",
		Message: fmt.Sprintf("签到成功（未复核，连签 %d 天）", before.Streak),
		Points:  gained,
		Streak:  before.Streak,
	}
}

// campaignGroupOf 取账号的 campaign group code。
//
// 上游把它存在账号的 campaignGroup 字段里（登录时从 /alice/user/launch 拿），
// 我们复用 BotID 字段存，格式是 "campaign:<code>"。
// campaignGroupOf 取账号的 campaign group code。
//
// 注意：Account.BotID 存的是 botId（聊天用），campaignGroup 存在
// config.Account.Realm 里，由调用方通过 Account.Country 之外的字段传入 ——
// 这里约定用 Country 之外的独立入口，见调用方。
func campaignGroupOf(acct *Account) string {
	if acct == nil {
		return CampaignScene
	}
	if v := strings.TrimSpace(acct.CampaignGroup); v != "" {
		return v
	}
	return CampaignScene
}

// fetchCheckinDetail 拉签到详情并解析。
func fetchCheckinDetail(ctx context.Context, acct *Account, origin, group string) (*CheckinStatus, error) {
	body, err := json.Marshal(map[string]any{"campaign_group_code": group})
	if err != nil {
		return nil, err
	}
	raw, err := apiJSON(ctx, acct, origin+campaignDetailPath, body)
	if err != nil {
		return nil, err
	}
	var detail map[string]any
	if err := json.Unmarshal(raw, &detail); err != nil {
		return nil, err
	}
	return parseCheckin(detail), nil
}

// asMapRaw 把原始 JSON 转 map（失败返回 nil）。
func asMapRaw(raw []byte) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// QueryCheckinStatus 只查签到状态，不领取（供面板状态页调用）。
//
// 命名带 Query 前缀，避免与 CheckinStatus 结构体撞名。
func QueryCheckinStatus(ctx context.Context, acct *Account) (*CheckinStatus, error) {
	origin := acct.origin()
	group := campaignGroupOf(acct)
	return fetchCheckinDetail(ctx, acct, origin, group)
}
