package gateway

import (
	"encoding/json"
	"net/http"
	"strings"

	"allin/internal/config"
	"allin/internal/prompt"
)

// 思考强度（reasoning effort）相关的读写与解析。
//
// 背景：各家上游的思考参数名不统一 ——
//   OpenAI 系 / WorkBuddy / Trae：reasoning_effort: low|medium|high|xhigh|max
//   Anthropic：thinking: {type:"enabled", budget_tokens:N}
//   DeepSeek 网页版：thinking_enabled: true/false
// 网关统一用「档位」这一层抽象，再按供应商协议翻译。

// EffortLevels 是面板下拉里出现的档位。
var EffortLevels = []map[string]string{
	{"value": "", "label": "跟随请求（客户端发什么就是什么）"},
	{"value": "off", "label": "关闭思考"},
	{"value": "low", "label": "低 —— 快，省 token"},
	{"value": "medium", "label": "中"},
	{"value": "high", "label": "高 —— 默认推荐"},
	{"value": "xhigh", "label": "极高"},
	{"value": "max", "label": "拉满 —— 最慢最贵"},
}

// handleEffort 读取或保存全局思考强度默认值。
//
//	GET  /api/effort  → {mode, effort, levels}
//	POST /api/effort  {mode, effort}
//
// mode:
//
//	auto     客户端带了就用客户端的；没带就用 effort 指定值
//	force    无条件用 effort 指定值，覆盖客户端
func (s *Server) handleEffort(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()

	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"mode":   cfg.Reasoning.Mode,
			"effort": cfg.Reasoning.Effort,
			"levels": EffortLevels,
			"hint":   "客户端也能在模型名后面加后缀覆盖，例如 workbuddy/glm-5.3:high",
		})
		return

	case http.MethodPost:
		var body struct {
			Mode   string `json:"mode"`
			Effort string `json:"effort"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败"})
			return
		}
		mode := strings.TrimSpace(body.Mode)
		switch mode {
		case "", "auto":
			mode = "auto"
		case "force":
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "mode 只能是 auto / force"})
			return
		}
		effort := strings.TrimSpace(body.Effort)
		if !validEffort(effort) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "effort 取值不对: " + effort})
			return
		}
		cfg.Reasoning = config.ReasoningConfig{Mode: mode, Effort: effort}
		if err := s.store.Save(cfg); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": mode, "effort": effort})
		return
	}
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 GET/POST"})
}

func validEffort(e string) bool {
	// 走 NormalizeEffort 归一化（output_limit.go）：客户端常见的
	// "disabled" / "enabled" 分别等价于 off / high，之前只认 off/高 那套
	// 英文档位，这两个写法会被直接丢掉。
	switch NormalizeEffort(e) {
	case "", "off", "none", "low", "medium", "high", "xhigh", "max":
		return true
	}
	return false
}

// splitModelEffort 从模型名里拆出后缀档位：workbuddy/glm-5.3:high → (workbuddy/glm-5.3, high)
func splitModelEffort(model string) (string, string) {
	i := strings.LastIndexByte(model, ':')
	if i <= 0 || i == len(model)-1 {
		return model, ""
	}
	suffix := model[i+1:]
	if !validEffort(suffix) {
		return model, ""
	}
	return model[:i], suffix
}

// resolveEffort 决定本次请求实际使用的档位。
//
// 优先级：模型名后缀 > 客户端请求体 > 全局配置（force 模式下压过客户端）
func resolveEffort(cfg *config.Config, modelSuffix string, body map[string]json.RawMessage) string {
	// 1) 模型名后缀最优先
	if modelSuffix != "" {
		return canonicalEffort(modelSuffix)
	}
	// 2) force 模式无条件用全局值
	if cfg.Reasoning.Mode == "force" && cfg.Reasoning.Effort != "" {
		return canonicalEffort(cfg.Reasoning.Effort)
	}
	// 3) 客户端自带的
	if raw, ok := body["reasoning_effort"]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil && validEffort(v) {
			return canonicalEffort(v)
		}
	}
	if raw, ok := body["reasoning"]; ok {
		var r map[string]json.RawMessage
		if json.Unmarshal(raw, &r) == nil {
			var v string
			if json.Unmarshal(r["effort"], &v) == nil && validEffort(v) {
				return canonicalEffort(v)
			}
		}
	}
	// Claude Code 2.1.3xx 的新形态：thinking.type="adaptive" +
	// output_config.effort="max"。旧代码只认 reasoning_effort，导致 max 被
	// 静默丢弃，上游按默认档位跑 —— 表现就是「选了 max 但不思考」。
	if raw, ok := body["output_config"]; ok {
		var o map[string]json.RawMessage
		if json.Unmarshal(raw, &o) == nil {
			var v string
			if json.Unmarshal(o["effort"], &v) == nil && validEffort(v) {
				return canonicalEffort(v)
			}
		}
	}
	// Anthropic 的 thinking 块：enabled/adaptive 都表示要思考。
	// 旧客户端只给 thinking.budget_tokens，这里按预算折算档位；adaptive 没有
	// 预算，按 high 处理（输出配置里的 effort 优先，见上）。
	if raw, ok := body["thinking"]; ok {
		var t struct {
			Type         string `json:"type"`
			BudgetTokens int    `json:"budget_tokens"`
		}
		if json.Unmarshal(raw, &t) == nil {
			switch t.Type {
			case "enabled":
				return effortFromBudget(t.BudgetTokens)
			case "adaptive":
				return "high"
			case "disabled":
				return "off"
			}
		}
	}
	// 4) auto 模式下的全局默认
	if cfg.Reasoning.Mode == "auto" && cfg.Reasoning.Effort != "" {
		return cfg.Reasoning.Effort
	}
	return ""
}

// effortOverrideExplicit 表示「用户在模型名后缀或全局 force 模式里明确指定了档位」。
// 只有这种时候才应该把原生 Anthropic 的 thinking 改写成手动预算；
// 跟随客户端请求时应保留 adaptive/display 等原字段。
func effortOverrideExplicit(cfg *config.Config, modelSuffix string) bool {
	if modelSuffix != "" {
		return true
	}
	return cfg != nil && cfg.Reasoning.Mode == "force" && cfg.Reasoning.Effort != ""
}

// hasNativeThinking 判断客户端请求体里是否已经带了原生思考字段。
func hasNativeThinking(body []byte) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return false
	}
	if raw, ok := m["thinking"]; ok && len(raw) > 0 && string(raw) != "null" {
		return true
	}
	if raw, ok := m["output_config"]; ok {
		var o map[string]json.RawMessage
		if json.Unmarshal(raw, &o) == nil {
			if v, ok := o["effort"]; ok && len(v) > 0 && string(v) != `""` {
				return true
			}
		}
	}
	return false
}

// effortFromBudget 把 Anthropic thinking.budget_tokens 折算成内部档位。
// 只用于旧客户端；新客户端直接给 output_config.effort。
func effortFromBudget(budget int) string {
	switch {
	case budget <= 0:
		return "high"
	case budget <= 2048:
		return "low"
	case budget <= 8192:
		return "medium"
	case budget <= 24576:
		return "high"
	case budget <= 49152:
		return "xhigh"
	default:
		return "max"
	}
}

// canonicalEffort 把档位统一成内部写法：关闭一律叫 "off"。
//
// NormalizeEffort 把 disabled→none、enabled→high；这里再把 none 归成 off，
// 让 applyEffortToBody 只需要判一个值。客户端发 disabled / none / off
// 三种写法现在都能正确关掉思考。
func canonicalEffort(e string) string {
	v := NormalizeEffort(e)
	if v == "none" {
		return "off"
	}
	return v
}

// applyEffortToBody 把档位写进请求体（按上游协议不同）。
//
// upstreamIsAnthropic 为真时写 thinking.budget_tokens，否则写 reasoning_effort。
func applyEffortToBody(body []byte, effort string, upstreamIsAnthropic bool) ([]byte, error) {
	if effort == "" {
		return body, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body, err
	}

	if upstreamIsAnthropic {
		if effort == "off" {
			m["thinking"] = json.RawMessage(`{"type":"disabled"}`)
		} else {
			// 预算统一走 output_limit.go 的 ReasoningBudgetFor。
			//
			// 2026-11-30 改：这里原来自己维护一张档位表（1024/4096/16384/32768/65536），
			// 与 output_limit.go 那份完全重复，而且**不看输出上限** ——
			// 客户端要 max_tokens=2048、档位 high 时会写 budget_tokens=16384，
			// 上游直接报「budget_tokens 不能大于 max_tokens」。
			// ReasoningBudgetFor 会把预算压到 maxOutput 的一半，留一半给正文。
			maxOut := 0
			if raw, ok := m["max_tokens"]; ok {
				var v float64
				if json.Unmarshal(raw, &v) == nil {
					maxOut = int(v)
				}
			}
			if maxOut <= 0 {
				if raw, ok := m["max_completion_tokens"]; ok {
					var v float64
					if json.Unmarshal(raw, &v) == nil {
						maxOut = int(v)
					}
				}
			}
			budget := ReasoningBudgetFor(effort, maxOut)
			if budget <= 0 {
				budget = 4096
			}
			v, _ := json.Marshal(map[string]any{"type": "enabled", "budget_tokens": budget})
			m["thinking"] = v
		}
	} else {
		if effort == "off" {
			// OpenAI 系没有统一的「关」字段，删掉即可
			delete(m, "reasoning_effort")
			delete(m, "reasoning")
		} else {
			v, _ := json.Marshal(effort)
			m["reasoning_effort"] = v
		}
	}
	return json.Marshal(m)
}

// ensure prompt 包被引用（handlePrompt 在另一个文件里用）
var _ = prompt.ModeInject

// stripEffort 从请求体里删掉思考档位（reasoning_effort 与 reasoning.effort）。
//
// 用于「降级换模型」：原模型的档位不一定被新模型支持，上游会直接报
// 11150 the reasoning effort value is not supported by the current model。
// 换模型时清掉，让上游按新模型的默认档位走；换号不换模型时不动它。
func stripEffort(body []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body, err
	}
	changed := false
	if _, ok := m["reasoning_effort"]; ok {
		delete(m, "reasoning_effort")
		changed = true
	}
	if raw, ok := m["reasoning"]; ok {
		var r map[string]json.RawMessage
		if json.Unmarshal(raw, &r) == nil {
			if _, has := r["effort"]; has {
				delete(r, "effort")
				if len(r) == 0 {
					delete(m, "reasoning")
				} else {
					buf, _ := json.Marshal(r)
					m["reasoning"] = buf
				}
				changed = true
			}
		}
	}
	if !changed {
		return body, nil
	}
	return json.Marshal(m)
}
