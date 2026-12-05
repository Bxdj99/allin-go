package gateway

import (
	"log"
	"time"

	"allin/internal/config"
)

// failDisableMark 在失败后登记「这个目标禁用一段时间」。
//
// 调用点有三处，覆盖全部会让后续请求白跑一遍的失败形态：
//   - 网络层失败（首字节超时、连不上）
//   - 上游 5xx / 429 / 401 / 402 / 403
//
// 刻意不做的事：
//   - 不碰 400：签名失效、拒答改写这些自愈路径都是 400，
//     一次重发就能过，禁 1 小时属于误伤。
//   - 不区分额度耗尽与窗口限流：两种情况下继续撞它都是纯浪费，
//     而窗口限流的恢复时刻已经由 workbuddy.QuotaCooldown 单独处理，
//     这里只负责「这段时间先别选它」。
//
// 时长与开关都从配置读，用户随时可在面板改；关掉开关后本函数立即变成空操作，
// 已经登记的记录也会随开关失效而不再影响选路（见调用方的 resting 判断）。
func (s *Server) failDisableMark(cfg *config.Config, groupID, providerID, model string, status int, reason string) {
	if cfg == nil || providerID == "" || model == "" {
		return
	}
	sp := cfg.Server.SwitchPolicyOf()
	if !sp.FailDisableOnFailureOn() {
		return
	}
	d := sp.FailDisableDuration()
	if d <= 0 {
		return
	}
	// 网络层失败（status==0：首字节超时、DNS 失败、连接被重置）单独用短禁用。
	//
	// 2026-12-05 实测教训：面板把时长设成 1400 分钟（23h20m）本意是压住「额度耗尽」
	// 这种白天不会恢复的坏渠道，结果一条 6 秒首字节超时就把 workbuddy/hy4flash-free
	// 封到第二天同一时刻，用户看到的现象是「所有 workbuddy 账号突然都不能用了」。
	// 网络失败是瞬时的，用 2 分钟退避足够躲开抖动，且不会把好渠道锁死一天。
	if status == 0 && d > 2*time.Minute {
		d = 2 * time.Minute
	}
	failDisable.put(groupID, providerID, model, d, status, reason)
	if groupID == "" {
		groupID = failDisableGlobalGroup
	}
	log.Printf("[DISABLE] 目标 %s/%s 禁用 %s（组=%s status=%d 原因=%s）",
		providerID, model, d, groupID, status, truncate(reason, 120))
}
