package zcode

import (
	"encoding/json"
	"regexp"
	"strings"
)

// ZCode 的 provider config：读取每个模型声明的能力。
//
// 移植自上游 ZCodeProviderConfig.java。
//
// 数据来源：/api/v1/client/configs 返回的 configs.builtin_provider_config_json
// 指向另一份文档，里面按 plan 列出了每个模型的：
//
//	properties.contextWindow            上下文窗口
//	optionSpecs.maxOutputTokens.max     输出上限
//	properties.inputFormat.supportsImage 是否支持视觉
//	optionSpecs.reasoningLevel.values    思考档位
//
// 为什么要读这个：不读就只能靠猜测或内置表，而这两者都会过时。
// 读了能拿到准确的能力值，避免「输出上限设错被拒」这类问题。
//
// 安全边界（照抄上游）：
//   - 文档是不可信输入，所有遍历都有限（模型 200 个、规则 200 条）；
//   - 文档没声明的字段就留空（0/nil），**不猜**；
//   - 正则编译失败或匹配异常时跳过该规则（上游也这么做）。

// Plan id 常量（上游按 base URL 推导）。
const (
	PlanStart    = "account:zai-start-plan"
	PlanBigModel = "account:bigmodel-individual-coding-plan"
	PlanZAI      = "account:zai-individual-coding-plan"
)

const (
	maxConfigModels  = 200
	maxConfigRules   = 200
	maxPatternChars  = 200
	maxModelIDChars  = 128
	maxConfigEfforts = 16
)

// ModelCapability 是一个模型的能力声明。
//
// 只有文档实际声明的字段才有值。
type ModelCapability struct {
	ID string `json:"id"`
	// ContextWindow 是上下文窗口；0 表示未声明。
	ContextWindow int `json:"contextWindow,omitempty"`
	// MaxOutput 是输出上限；0 表示未声明。
	MaxOutput int `json:"maxOutput,omitempty"`
	// Image 为 nil 表示未声明。
	Image *bool `json:"image,omitempty"`
	// Efforts 是思考档位列表。
	Efforts []string `json:"efforts,omitempty"`
}

// PlanIDFor 按 base URL 推导 plan id。
func PlanIDFor(base string) string {
	if strings.Contains(base, "/zcode-plan/") {
		return PlanStart
	}
	if strings.Contains(base, "bigmodel.cn") {
		return PlanBigModel
	}
	return PlanZAI
}

// ConfigURL 从 client/configs 文档里取 provider config 的地址。
//
// 返回空串表示「没有」或「不可信」（必须是 https）。
func ConfigURL(clientConfigs map[string]any) string {
	if clientConfigs == nil {
		return ""
	}
	configs, ok := clientConfigs["configs"].(map[string]any)
	if !ok {
		return ""
	}
	raw, ok := configs["builtin_provider_config_json"].(string)
	if !ok {
		return ""
	}
	url := strings.TrimSpace(raw)
	if len(url) > 2048 || !strings.HasPrefix(url, "https://") {
		return ""
	}
	return url
}

// positiveInt 取正整数字段。
func positiveInt(v any) int {
	n, ok := v.(float64)
	if !ok || n <= 0 || n != float64(int64(n)) {
		return 0
	}
	return int(n)
}

// effortsOf 把档位值列表转成标准档位。
//
// disabled → none，enabled → high，去重保序。
func effortsOf(values []any) []string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, v := range values {
		if len(out) >= maxConfigEfforts {
			break
		}
		s, ok := v.(string)
		if !ok {
			continue
		}
		e := strings.ToLower(strings.TrimSpace(s))
		switch e {
		case "disabled":
			e = "none"
		case "enabled":
			e = "high"
		}
		if e == "" || seen[e] {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	return out
}

// addModelID 往有序集合里加模型 id（小写去重，保留首次拼写）。
func addModelID(ids map[string]string, order *[]string, raw any) {
	s, ok := raw.(string)
	if !ok {
		return
	}
	id := strings.TrimSpace(s)
	if id == "" || len(id) > maxModelIDChars {
		return
	}
	key := strings.ToLower(id)
	if _, exists := ids[key]; exists {
		return
	}
	if len(*order) >= maxConfigModels {
		return
	}
	ids[key] = id
	*order = append(*order, id)
}

// describeModel 按 per-model 规则描述一个模型。
//
// 匹配成功时「最后一个匹配的规则赢」—— 对齐上游。
func describeModel(id string, perModel []any) ModelCapability {
	model := ModelCapability{ID: id}
	for i, rit := range perModel {
		if i >= maxConfigRules {
			break
		}
		rule, ok := rit.(map[string]any)
		if !ok {
			continue
		}
		pattern, ok := rule["modelMatch"].(string)
		if !ok || pattern == "" || len(pattern) > maxPatternChars {
			continue
		}
		// 正则编译失败就跳过（上游也跳过）
		re, err := regexp.Compile("^(?:" + pattern + ")$")
		if err != nil {
			// 大小写不敏感版本
			re, err = regexp.Compile("(?i)^(?:" + pattern + ")$")
			if err != nil {
				continue
			}
		}
		if !re.MatchString(id) {
			// 试一次大小写不敏感
			re2, err2 := regexp.Compile("(?i)^(?:" + pattern + ")$")
			if err2 != nil || !re2.MatchString(id) {
				continue
			}
		}
		settings, ok := rule["config"].(map[string]any)
		if !ok {
			continue
		}
		if props, ok := settings["properties"].(map[string]any); ok {
			if w := positiveInt(props["contextWindow"]); w > 0 {
				model.ContextWindow = w
			}
			if inFmt, ok := props["inputFormat"].(map[string]any); ok {
				if sup, ok := inFmt["supportsImage"].(bool); ok {
					v := sup
					model.Image = &v
				}
			}
		}
		if specs, ok := settings["optionSpecs"].(map[string]any); ok {
			if out, ok := specs["maxOutputTokens"].(map[string]any); ok {
				if m := positiveInt(out["max"]); m > 0 {
					model.MaxOutput = m
				}
			}
			if rl, ok := specs["reasoningLevel"].(map[string]any); ok {
				if vals, ok := rl["values"].([]any); ok && len(vals) > 0 {
					model.Efforts = effortsOf(vals)
				}
			}
		}
	}
	return model
}

// PlanModels 从 provider config 文档里读出某个 plan 的所有模型能力。
//
// 顺序保持文档顺序，按小写 id 去重（保留首次拼写），禁用的模型跳过。
func PlanModels(providerConfig map[string]any, plan string) []ModelCapability {
	if providerConfig == nil || plan == "" {
		return nil
	}
	config, ok := providerConfig["config"].(map[string]any)
	if !ok {
		return nil
	}

	ids := map[string]string{}
	var order []string
	disabled := map[string]bool{}

	// 1. providerConfigRules.providerRules[].builtinModelIds
	if pcr, ok := config["providerConfigRules"].(map[string]any); ok {
		if rules, ok := pcr["providerRules"].([]any); ok {
			for i, rit := range rules {
				if i >= maxConfigRules {
					break
				}
				rule, ok := rit.(map[string]any)
				if !ok {
					continue
				}
				if pid, _ := rule["providerId"].(string); pid != plan {
					continue
				}
				if builtin, ok := rule["builtinModelIds"].([]any); ok {
					for _, b := range builtin {
						addModelID(ids, &order, b)
					}
				}
			}
		}
	}

	// 2. modelConfigRules.builtinProviderModelRules
	var perModel []any
	if mcr, ok := config["modelConfigRules"].(map[string]any); ok {
		if bpmr, ok := mcr["builtinProviderModelRules"].([]any); ok {
			for i, rit := range bpmr {
				if i >= maxConfigRules {
					break
				}
				rule, ok := rit.(map[string]any)
				if !ok {
					continue
				}
				if pid, _ := rule["providerId"].(string); pid != plan {
					continue
				}
				idRaw, ok := rule["modelId"].(string)
				if !ok {
					continue
				}
				// 被禁用的模型记进 disabled
				if settings, ok := rule["config"].(map[string]any); ok {
					if en, has := settings["enabled"].(bool); has && !en {
						key := strings.ToLower(strings.TrimSpace(idRaw))
						if key != "" {
							disabled[key] = true
						}
						continue
					}
				}
				addModelID(ids, &order, idRaw)
			}
		}
		perModel, _ = mcr["modelRules"].([]any)
	}

	// 3. 逐个描述
	out := make([]ModelCapability, 0, len(order))
	for _, id := range order {
		if disabled[strings.ToLower(id)] {
			continue
		}
		out = append(out, describeModel(id, perModel))
	}
	return out
}

var _ = json.Marshal
