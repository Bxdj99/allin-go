package gateway

import (
	"net/http"
	"strings"

	"allin/internal/config"
	"allin/internal/prompt"
)

// handlePrompt 读写网关级系统提示词。
//
//	GET  /api/prompt  → {mode, inline, file, preview, length}
//	POST /api/prompt  {mode, inline, file}   保存
func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()

	switch r.Method {
	case http.MethodGet:
		text := ""
		if cfg.Prompt.Inline != "" {
			text = cfg.Prompt.Inline
		} else if cfg.Prompt.File != "" {
			loader := prompt.Config{Mode: prompt.ModeInject, File: cfg.Prompt.File}
			if loaded, err := loader.Load(); err == nil {
				text = loaded
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"mode":             cfg.Prompt.Mode,
			"inline":           text,
			"file":             cfg.Prompt.File,
			"length":           len(text),
			"foldSystemToUser": cfg.Prompt.FoldSystemToUserOn(),
			"foldTag":          cfg.Prompt.FoldTagOn(),
			"modes": []map[string]string{
				{"value": "passthrough", "label": "passthrough — 原样转发，不注入"},
				{"value": "inject", "label": "inject — 插在客户端提示词前面（压过它）"},
				{"value": "replace", "label": "replace — 丢掉客户端自带的，只用自己的"},
				{"value": "scrub", "label": "scrub — 保留客户端的，只剥掉 DeepSeek Harness 身份行（修 dshgo 被上游拒）"},
				{"value": "inject+scrub", "label": "inject+scrub — 先剥掉身份行，再把自己的提示词前置（既要人设又要过风控）"},
			},
		})
		return

	case http.MethodPost:
		var body struct {
			Mode   string `json:"mode"`
			Inline string `json:"inline"`
			File   string `json:"file"`
			// 两个折叠开关用指针：区分「没传」与「显式关掉」。
			// 用 bool 的话面板只改 mode 时会把开关意外重置成 false。
			FoldSystemToUser *bool `json:"foldSystemToUser"`
			FoldTag          *bool `json:"foldTag"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + err.Error()})
			return
		}
		mode := strings.TrimSpace(body.Mode)
		switch mode {
		case prompt.ModePassthrough, prompt.ModeInject, prompt.ModeReplace,
			prompt.ModeScrub, prompt.ModeInjectScrub:
		case "":
			mode = prompt.ModePassthrough
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "mode 只能是 passthrough / inject / replace / scrub / inject+scrub"})
			return
		}
		// scrub 不需要提示词正文：它是剥离模式，不是注入模式。
		// 其它模式要正文，但「原来就存过正文」也算数（见下面的保留逻辑）。
		hasText := body.Inline != "" || body.File != "" ||
			cfg.Prompt.Inline != "" || cfg.Prompt.File != ""
		if mode != prompt.ModePassthrough && mode != prompt.ModeScrub && !hasText {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "选了 " + mode + " 就必须填提示词正文或文件路径"})
			return
		}
		// 只改传进来的字段，没传的保留原值。
		//
		// 之前是整个替换，于是从 inject 切到 scrub（scrub 不需要正文）
		// 时 inline 被清空 —— 用户再切回来人设就没了，而且不报错，
		// 只有下次发请求才发现「怎么变成裸模型了」。
		_, inline, file := prompt.MergeConfig(
			cfg.Prompt.Mode, cfg.Prompt.Inline, cfg.Prompt.File,
			mode, body.Inline, strings.TrimSpace(body.File))
		// 折叠开关沿用原值，只有显式传了才改 —— 与上面 MergeConfig 的「只覆盖传进来的」同一口径。
		foldToUser := cfg.Prompt.FoldSystemToUser
		if body.FoldSystemToUser != nil {
			v := *body.FoldSystemToUser
			foldToUser = &v
		}
		foldTag := cfg.Prompt.FoldTag
		if body.FoldTag != nil {
			v := *body.FoldTag
			foldTag = &v
		}
		cfg.Prompt = config.PromptConfig{
			Mode:             mode,
			Inline:           inline,
			File:             file,
			FoldSystemToUser: foldToUser,
			FoldTag:          foldTag,
		}
		if err := s.store.Save(cfg); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"mode":             mode,
			"length":           len(inline),
			"foldSystemToUser": cfg.Prompt.FoldSystemToUserOn(),
			"foldTag":          cfg.Prompt.FoldTagOn(),
			"hint":             "已保存，下一个请求立即生效（无需重启）",
		})
		return
	}
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 GET/POST"})
}
