package gateway

import (
	"encoding/json"
	"net/http"

	"allin/internal/prompt"
)

// 中间件面板接口。
//
//	GET  /api/middleware  读当前配置 + 各项说明
//	POST /api/middleware  改配置（整体替换）
//
// 对齐上游的 /api/middleware。

func (s *Server) handleMiddleware(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()

	if r.Method == http.MethodGet {
		mw := prompt.ParseMiddleware(cfg.Middleware)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"middleware": mw,
			"features":   middlewareFeatures(mw),
			"note":       "钩子出错一律原样放行，不会因为中间件让请求失败。",
		})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 GET/POST"})
		return
	}

	// 收原始 JSON：中间件配置形状灵活，不做强类型绑定
	var raw json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + err.Error()})
		return
	}
	// 先验证能解析
	if len(raw) > 0 && prompt.ParseMiddleware(raw) == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "中间件配置格式不对"})
		return
	}
	cfg.Middleware = raw
	if err := s.store.Save(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "已保存并生效"})
}

// middlewareFeatures 返回五项能力的当前状态，供面板展示。
func middlewareFeatures(mw *prompt.Middleware) []map[string]any {
	on := func(b bool) string {
		if b {
			return "开"
		}
		return "关"
	}
	enabled := mw != nil && mw.IsEnabled()

	modelMapOn := false
	modelCount := 0
	if mw != nil {
		modelCount = len(mw.ModelMap)
		for _, v := range mw.ModelMapByProvider {
			modelCount += len(v)
		}
		modelMapOn = modelCount > 0
	}
	paramOn := mw != nil && (mw.ParamOverride != nil || len(mw.ParamOverrideByProvider) > 0)
	sysOn := mw != nil && mw.SystemPrompt != ""
	thinkOn := mw != nil && mw.ThinkTags != nil && mw.ThinkTags.Enabled
	wordOn := mw != nil && mw.WordGuard != nil && mw.WordGuard.Enabled

	return []map[string]any{
		{"key": "modelMap", "name": "模型映射", "state": on(enabled && modelMapOn), "detail": "共 " + itoa(modelCount) + " 条映射"},
		{"key": "paramOverride", "name": "参数覆盖", "state": on(enabled && paramOn), "detail": "强制/删除请求参数"},
		{"key": "systemPrompt", "name": "system 注入", "state": on(enabled && sysOn), "detail": "统一提示词"},
		{"key": "thinkTags", "name": "思维链标签", "state": on(enabled && thinkOn), "detail": "think 标签与 reasoning 互转"},
		{"key": "wordGuard", "name": "敏感词", "state": on(enabled && wordOn), "detail": "打码或拒绝"},
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
