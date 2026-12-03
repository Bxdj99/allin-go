package gateway

import (
	"encoding/json"
	"io"
	"net/http"

	"allin/internal/prompt"
)

// 隐私脱敏配置接口。
//
//	GET  /api/privacy   读当前配置 + 默认值 + 各规则说明
//	POST /api/privacy   改配置（与默认值合并，只改传了的字段）
//
// 说明（对齐上游语义，也是这里最容易误解的一点）：
// 脱敏**只作用于落盘/展示的副本**（诊断文件、面板回显），
// 不改发往上游的请求体 —— 改了模型看到的就是 {{MASK_PHONE_xx}}，
// 那是功能损坏不是隐私保护。
func (s *Server) handlePrivacy(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()
	if cfg == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "配置不可用"})
		return
	}
	cur := prompt.ParsePrivacyConfig(cfg.Privacy)
	def := prompt.DefaultPrivacyConfig()

	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"privacy":    cur,
			"defaults":   def,
			"configured": len(cfg.Privacy) > 0,
			"note": "只脱敏落盘与面板展示的副本；发往上游的请求体不改。" +
				"不填任何字段即为默认值（API Key / 邮箱 / 手机号 默认打码）",
			"rules": []map[string]string{
				{"key": "maskApiKeys", "name": "API Key", "detail": "sk- / ghp_ / github_pat_ / xox?- / AIza / Bearer"},
				{"key": "maskEmails", "name": "邮箱", "detail": "xxx@yyy.zz"},
				{"key": "maskPhones", "name": "手机号", "detail": "中国大陆 1[3-9] 开头 11 位，可带国家码"},
				{"key": "maskIds", "name": "身份证", "detail": "18 位，含出生日期粗校验（默认关）"},
				{"key": "maskBankCards", "name": "银行卡", "detail": "16-19 位连续数字（默认关，易误伤订单号）"},
				{"key": "maskLandlines", "name": "座机", "detail": "0xx(x)-xxxxxxx（默认关）"},
			},
		})
		return
	}

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 GET/POST"})
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "读取失败"})
		return
	}
	var body struct {
		Enabled        *bool    `json:"enabled"`
		MaskAPIKeys    *bool    `json:"maskApiKeys"`
		MaskEmails     *bool    `json:"maskEmails"`
		MaskPhones     *bool    `json:"maskPhones"`
		MaskIDs        *bool    `json:"maskIds"`
		MaskBankCards  *bool    `json:"maskBankCards"`
		MaskLandlines  *bool    `json:"maskLandlines"`
		CustomPatterns []string `json:"customPatterns"`
	}
	if err := decodeJSON(r, &body); err != nil {
		// decodeJSON 已经读过 body 时会失败，这里退回按原始 JSON 解析
		if jerr := json.Unmarshal(raw, &body); jerr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + jerr.Error()})
			return
		}
	}

	next := *cur
	if body.Enabled != nil {
		next.Enabled = *body.Enabled
	}
	if body.MaskAPIKeys != nil {
		next.MaskAPIKeys = *body.MaskAPIKeys
	}
	if body.MaskEmails != nil {
		next.MaskEmails = *body.MaskEmails
	}
	if body.MaskPhones != nil {
		next.MaskPhones = *body.MaskPhones
	}
	if body.MaskIDs != nil {
		next.MaskIDs = *body.MaskIDs
	}
	if body.MaskBankCards != nil {
		next.MaskBankCards = *body.MaskBankCards
	}
	if body.MaskLandlines != nil {
		next.MaskLandlines = *body.MaskLandlines
	}
	if body.CustomPatterns != nil {
		// 每条都先编译验证：写错的正则留在配置里只会静默失效
		cleaned := make([]string, 0, len(body.CustomPatterns))
		for _, p := range body.CustomPatterns {
			p = trimSpace(p)
			if p == "" {
				continue
			}
			if err := prompt.ValidatePrivacyPattern(p); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"ok": false, "error": "自定义正则无效: " + p + " —— " + err.Error(),
				})
				return
			}
			cleaned = append(cleaned, p)
		}
		next.CustomPatterns = cleaned
	}

	encoded, merr := json.Marshal(next)
	if merr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "序列化失败"})
		return
	}
	cfg.Privacy = encoded
	if err := s.store.Save(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "privacy": next, "message": "已保存并生效"})
}
