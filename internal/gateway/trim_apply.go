package gateway

import (
	"log"

	"allin/internal/provider/workbuddy"
)

// applyContextTrim 是「历史压缩 + 上下文裁剪」的统一入口。
//
// 2026-12-03 起因：这两段逻辑原来写在 forward 的 if kind == KindWorkBuddy
// 块里，只有 WorkBuddy 系享受得到。实测证据（gateway.log）：
//   - 12-02 workbuddy size=6334060 → 裁到 51 万 token → 上游 200
//   - 12-03 trae-cn size=6293279 → 零裁剪 → 流到一半被 4026 掐断，7 次全败
//
// 同一天同一个体积，一个裁了能过，一个没裁全挂。
//
// 现在抽成独立函数，所有供应商都调它：
//   - 主链路（OpenAI / Anthropic / workbuddy / trae / loomy / raccoon /
//     copilot / cline / minimax / zcode / qoder / openai 兼容）在 forward 里调
//   - 网页版私有协议四家（catpaw / wenxin / antigravity）在 forwardWebChat 里调
//   - DeepSeek 网页版在 forwardDeepSeek 里调
//
// 唯一例外是 Codex：它走 Responses 协议，请求体形态完全不同，
// 由 BuildChatRequest 单独转换，不经过这里。
//
// label 只用于日志，方便区分是哪条链路触发的。
// 返回处理后的请求体；任何失败都原样返回入参，绝不因为裁剪把请求搞坏。
func applyContextTrim(cfg interface {
	HistoryCompressEnabled() bool
	CompressKeepRecentGroups() int
	TrimEnabledOn() bool
	TrimBudgetValue() int
}, body []byte, label string) (out []byte, preTrim []byte, budget int) {
	out = body
	preTrim = body
	if cfg == nil {
		return
	}

	if cfg.HistoryCompressEnabled() {
		opts := workbuddy.CompressOptions{
			KeepRecentGroups: cfg.CompressKeepRecentGroups(),
			MinGroupChars:    2000,
		}
		if compressed, n := workbuddy.CompressHistoryWith(out, opts); n > 0 {
			beforeTok := EstimateBodyTokens(out)
			afterTok := EstimateBodyTokens(compressed)
			// 压缩会改写中段内容 → 前缀失效 → 原本能命中的缓存全部按全价。
			// 只有省得足够多才值得，否则宁可不压。
			if ok, why := cachePrefixRewriteWorthwhile(beforeTok, afterTok, true); ok {
				log.Printf("历史压缩：%d 组工具调用已摘要（%d → %d tokens，%s，%s）",
					n, beforeTok, afterTok, why, label)
				logCachePrefixRisk("历史压缩", beforeTok, afterTok, why)
				out = compressed
			} else {
				log.Printf("历史压缩：跳过（%d → %d tokens，%s，%s）",
					beforeTok, afterTok, why, label)
			}
		}
	}

	// 裁剪前快照：上游嫌大要重裁时从它出发，
	// 避免在已裁产物上二次裁导致越裁越碎。
	preTrim = out
	budget = cfg.TrimBudgetValue()
	if !cfg.TrimEnabledOn() {
		return
	}
	tr, err := workbuddy.TrimToBodyBytes(out, budget, workbuddy.DefaultBodyByteCeiling)
	if err != nil || tr == nil {
		if err != nil {
			log.Printf("上下文裁剪失败（按原样发送，%s）: %v", label, err)
		}
		return
	}
	if tr.Trimmed {
		log.Printf("上下文裁剪：丢弃 %d 条历史，%d → %d tokens（%d → %d 字节，%s）",
			tr.Dropped, tr.Before, tr.Estimated, len(out), len(tr.Body), label)
		logCachePrefixRisk("上下文裁剪", tr.Before, tr.Estimated, "超出预算，必须裁")
		quality.RecordTrim(tr.Before, tr.Estimated)
	}
	out = tr.Body
	return
}
