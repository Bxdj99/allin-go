package zcode

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

// Gift / Start Plan 通道。
//
// 关键事实（上游注释原话）：
//
//	API Key 只能花 GLM Coding Plan，花不到 ZCode 送的 gift
//	（夜晚赠送 / Start Plan / Trust Build）。gift 挂在 ZCode 自己的
//	session JWT 上，走 zcode.z.ai 的 /api/v1/zcode-plan/...。
//	所以「key 有值但调用 1113」= 这个号本身没 Plan 或 Plan 额度用完，
//	额度在 gift 里。

const (
	// giftBase 是 gift 通道的根。
	giftBase = ZCode + "/api/v1/zcode-plan"
	// touchPath 是可领取计划 feed（v3.17 起取代 billing/preview）。
	touchPath = ZCode + "/api/v1/marketing/touch"
	// clientConfigsPath 是领取前的验证码配置。
	clientConfigsPath = ZCode + "/api/v1/client/configs"
	// claimAction 是 feed 里标识「可领某个计划」的 action 类型。
	claimAction = "claim_zcode_plan"
)

// marketingHeaders 返回 marketing 通道要的三个头。
//
// 缺一个上游都可能判「不是官方客户端」。
func marketingHeaders() map[string]string {
	return map[string]string{
		"X-ZCode-App-Version": AppVersion,
		"X-Platform":          platform(),
		"X-Client-Language":   "zh-CN",
	}
}

// platform 返回与插件一致的平台标识（linux-<arch> 形态）。
func platform() string {
	return "linux-x64"
}

// Plan 是一个可领取的计划。
type Plan struct {
	PlanID string `json:"planId"`
	Name   string `json:"name,omitempty"`
	EndsAt int64  `json:"endsAt,omitempty"`
}

// Balance 是 gift 余额。
type Balance struct {
	// Remaining 是可用额度（各 live plan 的 remaining_units 之和）。
	Remaining float64
	// Total 是总额度。
	Total float64
	// Plans 是活着的计划数。
	LivePlans int
	// Unknown 表示有包但摆不出额度（一个数都没有）。
	Unknown bool
}

// FetchPlans 读可领取计划 feed。
//
// 返回 (plans, known, err)：
//   - known=false 表示 feed 读不懂（data 不是对象），这时不能当成「没有可领」；
//   - err 非 nil 表示请求失败。
func FetchPlans(ctx context.Context, acc *Account) ([]Plan, bool, error) {
	auth := acc.Bearer()
	if auth == "" {
		return nil, false, fmt.Errorf("zcode: 没有 session JWT，无法读 gift")
	}
	env, err := doCall(ctx, "GET", touchPath, auth, nil, acc.Device, marketingHeaders())
	if err != nil {
		return nil, false, err
	}
	// data 不是对象（数组/标量）：这不是「没有可领」，是读不懂
	if raw, has := env["data"]; has && raw != nil {
		if _, ok := raw.(map[string]any); !ok {
			return nil, false, nil
		}
	}
	data, _ := env["data"].(map[string]any)
	if data == nil {
		return []Plan{}, true, nil
	}
	deliveries, _ := data["deliveries"].([]any)
	if deliveries == nil {
		return []Plan{}, true, nil
	}

	seen := map[string]bool{}
	out := []Plan{}
	for _, dit := range deliveries {
		d, ok := dit.(map[string]any)
		if !ok {
			continue
		}
		ids := []string{}
		names := []string{}
		ends := []int64{}
		collectClaimActions(d, 0, &ids)
		collectPlanNames(d, 0, &names, &ends)
		for _, id := range ids {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			p := Plan{PlanID: id, Name: id}
			if len(names) > 0 {
				p.Name = names[0]
			}
			if len(ends) > 0 && ends[0] > 0 {
				p.EndsAt = ends[0]
			}
			out = append(out, p)
		}
	}
	return out, true, nil
}

// collectClaimActions 在一条 delivery 里找 claim_zcode_plan 的 args.plan_id。
//
// 位置不限（上游 walk 同口径），深度上限 12 防递归爆栈。
func collectClaimActions(node any, depth int, ids *[]string) {
	if node == nil || depth > 12 {
		return
	}
	switch n := node.(type) {
	case []any:
		for _, it := range n {
			collectClaimActions(it, depth+1, ids)
		}
	case map[string]any:
		if str(n, "type") == claimAction {
			if args, ok := n["args"].(map[string]any); ok {
				if id := strings.TrimSpace(str(args, "plan_id")); id != "" {
					*ids = append(*ids, id)
				}
			}
		}
		for _, v := range n {
			collectClaimActions(v, depth+1, ids)
		}
	}
}

// collectPlanNames 在同一条 delivery 里找 zcode_plan.name / ends_at。
func collectPlanNames(node any, depth int, names *[]string, ends *[]int64) {
	if node == nil || depth > 12 {
		return
	}
	switch n := node.(type) {
	case []any:
		for _, it := range n {
			collectPlanNames(it, depth+1, names, ends)
		}
	case map[string]any:
		if plan, ok := n["zcode_plan"].(map[string]any); ok {
			if name := strings.TrimSpace(str(plan, "name")); name != "" {
				*names = append(*names, name)
			}
			if v, ok := num(plan, "ends_at"); ok {
				*ends = append(*ends, int64(v))
			} else {
				*ends = append(*ends, 0)
			}
		}
		for _, v := range n {
			collectPlanNames(v, depth+1, names, ends)
		}
	}
}

// FetchBalance 读 gift 余额。
//
// 判定规则（照抄上游 startPlan / giftOf）：
//   - 计划算数要 status == active、已开始（starts_at 不在未来）、未结束（ends_at）
//   - 余额包要属于一个算数的计划（优先比 user_plan_id，否则比 plan_id）
//   - 包自己过期（expires_at <= now）算花完
//   - 一个数都没有的包摆不出额度，跳过（不是「剩 0」）
//   - 没有 remaining_units 但给了 used/total 时，剩余 = total - used
func FetchBalance(ctx context.Context, acc *Account) (*Balance, error) {
	auth := acc.Bearer()
	if auth == "" {
		return nil, fmt.Errorf("zcode: 没有 session JWT，无法读 gift")
	}
	// app_version 不能省：上游按它判能力，不带等于让上游按读不出能力的版本回答
	rawURL := giftBase + "/billing/balance?app_version=" + url.QueryEscape(AppVersion)
	data, err := doData(ctx, "GET", rawURL, auth, nil, acc.Device, nil)
	if err != nil {
		return nil, err
	}

	buckets, ok := data["balances"].([]any)
	if !ok {
		return nil, fmt.Errorf("zcode: gift 余额数据不完整")
	}
	plans, ok := data["plans"].([]any)
	if !ok {
		// 没有 plans 就是没答，不是「没有计划」，更不是「零额度」
		return nil, fmt.Errorf("zcode: gift 计划数据不完整")
	}

	now := time.Now().Unix()
	if st, ok := num(data, "server_time"); ok && st > 0 {
		now = int64(st)
	}

	liveCount := 0
	for _, pit := range plans {
		p, ok := pit.(map[string]any)
		if !ok {
			continue
		}
		if planLive(p, now) {
			liveCount++
		}
	}

	out := &Balance{LivePlans: liveCount}
	for _, bit := range buckets {
		b, ok := bit.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("zcode: gift 余额数据不完整")
		}
		// 找这个包属于哪个计划
		var owner map[string]any
		for _, pit := range plans {
			p, ok := pit.(map[string]any)
			if !ok {
				continue
			}
			if samePlan(b, p) {
				owner = p
				break
			}
		}
		if owner == nil || !planLive(owner, now) {
			continue
		}
		if exp, ok := num(b, "expires_at"); ok && exp > 0 && int64(exp) <= now {
			continue
		}

		left, hasLeft := num(b, "remaining_units")
		total, hasTotal := num(b, "total_units")
		used, hasUsed := num(b, "used_units")
		if !hasLeft && !hasTotal && !hasUsed {
			out.Unknown = true
			continue
		}
		if hasLeft {
			// 上游 giftSpent：有 remaining_units 就只看它，<= 0 即花完；0.4 是没花完
			if left <= 0 {
				continue
			}
			out.Remaining += left
		} else if hasTotal && hasUsed {
			if used >= total {
				continue
			}
			out.Remaining += total - used
		}
		if hasTotal {
			out.Total += total
		}
	}
	return out, nil
}

// planLive 判断一个计划现在算不算数。
func planLive(p map[string]any, now int64) bool {
	if p == nil {
		return false
	}
	if status := str(p, "status"); status != "" && status != "active" {
		return false
	}
	if v, ok := num(p, "starts_at"); ok && v > 0 && int64(v) > now {
		return false
	}
	if v, ok := num(p, "ends_at"); ok && v > 0 && int64(v) <= now {
		return false
	}
	return true
}

// samePlan 判断余额包属于哪个计划。
func samePlan(bucket, plan map[string]any) bool {
	if bucket == nil || plan == nil {
		return false
	}
	bu, hasBU := num(bucket, "user_plan_id")
	pu, hasPU := num(plan, "user_plan_id")
	if hasBU && hasPU {
		return bu == pu
	}
	bp, hasBP := num(bucket, "plan_id")
	pp, hasPP := num(plan, "plan_id")
	if hasBP && hasPP {
		return bp == pp
	}
	return false
}

// needsCaptcha 判断领取是否需要验证码。
//
// 返回 (需要, 读不懂)：
//   - configs 里没有 captcha 字段 → 不需要
//   - captcha 是对象 → 看 enabled（缺省 true）
//   - captcha 不是对象 → 读不懂
//
// 上游原话：说开着、或者读不懂，这里一个请求都不发 ——
// 没有 App 的 captcha 证明，发出去只会换一个 3007。
func needsCaptcha(configs map[string]any) (need bool, unknown bool) {
	if configs == nil {
		return false, false
	}
	cfg, ok := configs["configs"].(map[string]any)
	if !ok {
		return false, false
	}
	raw, has := cfg["captcha"]
	if !has || raw == nil {
		return false, false
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return false, true
	}
	if v, has := obj["enabled"].(bool); has {
		return v, false
	}
	return true, false
}

// Claim 领取一个计划。
//
// 发请求前先查 client/configs：需要验证码或读不懂就返回 ErrCaptcha，
// 一个请求都不发。
func Claim(ctx context.Context, acc *Account, planID string) error {
	auth := acc.Bearer()
	if auth == "" {
		return fmt.Errorf("zcode: 没有 session JWT，无法领取")
	}
	if planID == "" {
		return fmt.Errorf("zcode: 缺少 plan_id")
	}

	// 预检：验证码
	cfgURL := clientConfigsPath + "?app_version=" + url.QueryEscape(AppVersion)
	configs, cfgErr := doData(ctx, "GET", cfgURL, auth, nil, acc.Device, marketingHeaders())
	need, unknown := needsCaptcha(configs)
	if unknown {
		return fmt.Errorf("%w: 读不到领取校验配置，未发送领取请求", ErrUnknown)
	}
	if cfgErr != nil {
		// 读不到配置也不发：上游明确要求「读不到就不发」
		return fmt.Errorf("%w: 读不到 ZCode 的领取校验配置，未发送领取请求", ErrUnknown)
	}
	if need {
		return ErrCaptcha
	}

	// 领取
	env, err := doCall(ctx, "POST", giftBase+"/billing/claim", auth,
		map[string]any{"plan_id": planID}, acc.Device, marketingHeaders())
	if err != nil {
		return err
	}
	code, _ := num(env, "code")
	if int(code) != 0 {
		return fmt.Errorf("zcode: 领取被拒（code %d: %s）", int(code), str(env, "msg"))
	}
	return nil
}

// round2 保留两位小数（上游 traeUsageRound 同款，避免浮点噪声）。
func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
