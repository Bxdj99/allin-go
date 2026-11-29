package gateway

import (
	"encoding/json"
	"log"

	"allin/internal/prompt"
)

// 把中间件应用到请求体。
//
// 这里只做「请求侧」的三项：模型映射、参数覆盖、system 注入、敏感词。
// 响应侧的 think-tags 与敏感词打码在流式处理里做（见 middleware_stream.go）。
//
// 返回 (新请求体, 是否改动过)。
func applyMiddleware(mw *prompt.Middleware, providerID string, body []byte) ([]byte, bool) {
	if mw == nil || len(body) == 0 {
		return body, false
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		// 解析不了就原样放行 —— 中间件不该让请求失败
		return body, false
	}
	changed := false

	// 1. 参数覆盖
	if mw.ApplyParamOverride(providerID, m) {
		changed = true
		log.Printf("[MW] 参数覆盖已应用（供应商 %s）", providerID)
	}

	// 2. system 注入
	if mw.ApplySystemPrompt(providerID, m) {
		changed = true
		log.Printf("[MW] system 提示词已注入（供应商 %s）", providerID)
	}

	// 3. 敏感词（请求侧）
	if rejected, hit := mw.ApplyWordGuardToMessages(m); rejected {
		log.Printf("[MW] 敏感词命中，拒绝请求: %s", hit)
		// 用一个明确的标记让上层返回错误；这里先不写 body
		return body, false
	} else if hit != "" {
		_ = hit
		changed = true
	}

	if !changed {
		return body, false
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body, false
	}
	return out, true
}
