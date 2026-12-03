package raccoon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// 推理档位映射。
//
// 背景（上游 1.2.162）：Raccoon 不认 OpenAI 的 reasoning_effort，
// 它认的是 raccoon_thinking_level，而且**可选值由模型目录决定**
// （params.raccoon_thinking.display_levels），不同模型能开的档位不一样。
//
// 之前 Go 版把 reasoning_effort 原样透传：上游不认，档位静默失效 ——
// 客户端选 high，实际按默认档跑，用户以为调了其实没调。
//
// 策略（对齐上游 RaccoonThinking）：
//   - 目录没给 display_levels 就完全不动请求体（不知道能开哪些，瞎写反而报错）
//   - effort 按语义映射到 1..5，再向上取最近的受支持档位（ceiling）
//   - 超过最高档就取最高档
//   - none/off/disabled 直接删掉字段（关掉思考）

// levelRe 匹配目录里的档位标识，支持 level_1 / level-1 / level1 三种写法。
var levelRe = regexp.MustCompile(`(?i)^level[_-]?([1-5])$`)

// effortNumRe 允许客户端直接写 1..5 或 level1..level5。
var effortNumRe = regexp.MustCompile(`^(?:level[_-]?)?([1-5])$`)

// ApplyThinking 按模型目录把 reasoning_effort 换成 raccoon_thinking_level。
//
// catalog 是模型目录（模型名 → 目录项），model 是本次请求的真实模型名。
// 目录缺失、没有 display_levels、或请求里本来就没有 reasoning_effort 时原样返回。
func ApplyThinking(body []byte, catalog map[string]any, model string) ([]byte, bool) {
	if len(body) == 0 || catalog == nil || model == "" {
		return body, false
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, false
	}
	rawEffort, ok := payload["reasoning_effort"]
	if !ok {
		return body, false
	}

	allowed := allowedLevels(catalog, model)
	if len(allowed) == 0 {
		// 目录没提供档位：保持原请求格式（上游会用默认档）。
		return body, false
	}

	var effort string
	_ = json.Unmarshal(rawEffort, &effort)
	effort = strings.ToLower(strings.TrimSpace(effort))

	// 不管映射成功与否，reasoning_effort 都要删掉：上游不认这个字段。
	delete(payload, "reasoning_effort")

	levels := make([]int, 0, len(allowed))
	for lv := range allowed {
		levels = append(levels, lv)
	}
	sort.Ints(levels)

	requested, wantLevel := effortToLevel(effort)
	if !wantLevel {
		// 关掉思考
		delete(payload, "raccoon_thinking_level")
		return marshalBody(payload, body)
	}

	// 向上取最近的受支持档位；全都不够就用最高档。
	picked := levels[len(levels)-1]
	for _, lv := range levels {
		if lv >= requested {
			picked = lv
			break
		}
	}
	if v, err := json.Marshal(allowed[picked]); err == nil {
		payload["raccoon_thinking_level"] = v
	}
	return marshalBody(payload, body)
}

// effortToLevel 把档位名映射成 1..5。
// 第二个返回值为 false 表示「要关掉思考」。
func effortToLevel(effort string) (int, bool) {
	switch effort {
	case "", "auto":
		// auto/空：不指定，让上游按目录默认走。
		return 0, false
	case "none", "off", "disabled":
		return 0, false
	case "minimal":
		return 1, true
	case "low":
		return 2, true
	case "medium":
		return 3, true
	case "high":
		return 4, true
	case "max", "xhigh":
		return 5, true
	}
	if m := effortNumRe.FindStringSubmatch(effort); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	return 0, false
}

// allowedLevels 从模型目录里读出该模型支持的档位（级别数字 → 原始字符串值）。
func allowedLevels(catalog map[string]any, model string) map[int]string {
	entry := findEntry(catalog, model)
	if entry == nil {
		return nil
	}
	params, _ := entry["params"].(map[string]any)
	if params == nil {
		return nil
	}
	thinking, _ := params["raccoon_thinking"].(map[string]any)
	if thinking == nil {
		return nil
	}
	levels, _ := thinking["display_levels"].([]any)
	if len(levels) == 0 {
		return nil
	}
	out := map[int]string{}
	for _, raw := range levels {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		value := ""
		if s, ok := item["value"].(string); ok {
			value = strings.TrimSpace(s)
		}
		if value == "" {
			if s, ok := item["level"].(string); ok {
				value = strings.TrimSpace(s)
			}
		}
		if value == "" {
			continue
		}
		if m := levelRe.FindStringSubmatch(value); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				out[n] = value
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// findEntry 在目录里找模型条目；兼容带 -p 后缀与不带两种写法。
func findEntry(catalog map[string]any, model string) map[string]any {
	if e, ok := catalog[model].(map[string]any); ok {
		return e
	}
	alt := model + "-p"
	if strings.HasSuffix(model, "-p") {
		alt = strings.TrimSuffix(model, "-p")
	}
	if e, ok := catalog[alt].(map[string]any); ok {
		return e
	}
	return nil
}

func marshalBody(payload map[string]json.RawMessage, fallback []byte) ([]byte, bool) {
	out, err := json.Marshal(payload)
	if err != nil {
		return fallback, false
	}
	return out, true
}

// CatalogMeta 从模型目录原始 JSON 里抽出「模型名 → 完整目录项」的映射。
//
// 网关需要它做档位映射（params.raccoon_thinking.display_levels），
// 而 Models() 只保留了模型名。这里单独解析一次原始响应，
// 结构对不上就返回 nil，调用方按「没有元数据」处理。
func CatalogMeta(raw []byte) map[string]any {
	var doc struct {
		Data struct {
			Categories []struct {
				Models []map[string]any `json:"models"`
			} `json:"categories"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	out := map[string]any{}
	for _, cat := range doc.Data.Categories {
		for _, m := range cat.Models {
			name, _ := m["name"].(string)
			if strings.TrimSpace(name) == "" {
				name, _ = m["model_name"].(string)
			}
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if _, exists := out[name]; !exists {
				out[name] = m
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ModelsWithMeta 拉模型目录，同时返回模型名列表与完整元数据。
//
// 与 Models() 的区别只是多带回一份元数据，供网关存进 provider.ModelMeta，
// 请求时用它做推理档位映射。任何一步失败都退回只有名字的结果，
// 绝不因为「拿不到元数据」让目录同步整体失败。
func ModelsWithMeta(ctx context.Context, acc *Account) ([]string, map[string]any, error) {
	names, err := Models(ctx, acc)
	if err != nil {
		return names, nil, err
	}
	// 单独再拉一次原始响应取元数据：Models() 内部已经处理了刷新与重试，
	// 这里只在 token 可用时尽力拿，失败就算了。
	tok := acc.Bearer()
	if tok == "" {
		return names, nil, nil
	}
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, CatalogURL, nil)
	if rerr != nil {
		return names, nil, nil
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", CatalogUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", CatalogAcceptLanguage)
	resp, rerr := HTTPClient.Do(req)
	if rerr != nil {
		return names, nil, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return names, nil, nil
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil {
		return names, nil, nil
	}
	return names, CatalogMeta(raw), nil
}
