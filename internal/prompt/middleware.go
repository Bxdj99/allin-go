package prompt

import (
	"encoding/json"
	"strings"
)

// 网关中间件（Middleware）。
//
// 对齐上游 All-in 的 Middleware.java：配置驱动、零依赖的五项能力。
// Go 版之前完全没有这一层，README 里说的 model-map / param-override /
// system-prompt 一行都没生效 —— 这里补齐。
//
// 共同语义（照抄上游）：
//
//	**钩子抛错就原样放行，绝不因为中间件出问题而让请求失败。**
//
// 五项能力：
//  1. model-map      请求里的模型别名映射到真实模型，回复仍保留客户端的名字
//  2. param-override 强制/覆盖/删除请求参数（统一 temperature、限制 max_tokens）
//  3. system-prompt  注入统一的 system 提示词
//  4. think-tags     <think>…</think> 与 reasoning_content 互转（两个方向）
//  5. word-guard     敏感词：拒绝或打码，同时作用于用户输入与模型回复

// Middleware 是中间件配置。
//
// 全部字段都从 config 的 middleware 节点反序列化，缺失即不启用。
type Middleware struct {
	Enabled *bool `json:"enabled,omitempty"`

	// ModelMap 全局模型别名映射：{"gpt-4": "deepseek-v4.1-flash"}
	ModelMap map[string]string `json:"modelMap,omitempty"`
	// ModelMapByProvider 按供应商覆盖：{"workbuddy": {"gpt-4": "..."}}
	ModelMapByProvider map[string]map[string]string `json:"modelMapByProvider,omitempty"`

	// ParamOverride 全局参数覆盖。
	ParamOverride *ParamOverride `json:"paramOverride,omitempty"`
	// ParamOverrideByProvider 按供应商覆盖。
	ParamOverrideByProvider map[string]*ParamOverride `json:"paramOverrideByProvider,omitempty"`

	// SystemPrompt 要注入的 system 内容。
	SystemPrompt string `json:"systemPrompt,omitempty"`
	// SystemPromptMode prepend（默认，放到现有 system 前面）或 replace。
	SystemPromptMode string `json:"systemPromptMode,omitempty"`
	// SystemPromptSkipProviders 这些供应商不注入。
	SystemPromptSkipProviders []string `json:"systemPromptSkipProviders,omitempty"`

	// ThinkTags 思维链标签处理。
	ThinkTags *ThinkTagsConfig `json:"thinkTags,omitempty"`

	// WordGuard 敏感词处理。
	WordGuard *WordGuardConfig `json:"wordGuard,omitempty"`
}

// ParamOverride 是参数强制/删除规则。
type ParamOverride struct {
	// Set 强制设置的参数（覆盖客户端原值）。
	Set map[string]any `json:"set,omitempty"`
	// Delete 要删掉的参数名。
	Delete []string `json:"delete,omitempty"`
}

// ThinkTagsConfig 是思维链标签配置。
type ThinkTagsConfig struct {
	Enabled bool `json:"enabled,omitempty"`
	// Mode：strip（默认，把 <think> 挪进 reasoning）或 toContent（把 reasoning 包成 <think> 放正文前）。
	Mode string `json:"mode,omitempty"`
}

// WordGuardConfig 是敏感词配置。
type WordGuardConfig struct {
	Enabled bool `json:"enabled,omitempty"`
	// Mode：mask（默认，打码）或 reject（直接拒绝）。
	Mode string `json:"mode,omitempty"`
	// Words 要处理的词。
	Words []string `json:"words,omitempty"`
	// MaskWith 打码用的字符，默认 *。
	MaskWith string `json:"maskWith,omitempty"`
}

// IsEnabled 判断中间件是否启用。
//
// 上游语义：middleware.enabled 默认 true（配了就是开了）。
func (m *Middleware) IsEnabled() bool {
	if m == nil {
		return false
	}
	return m.Enabled == nil || *m.Enabled
}

// ParseMiddleware 从配置原始 JSON 解析中间件。
//
// 解析失败返回 nil —— 中间件不该让网关起不来。
func ParseMiddleware(raw json.RawMessage) *Middleware {
	if len(raw) == 0 {
		return nil
	}
	var m Middleware
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return &m
}

// MapModel 把客户端模型名映射成真实模型名。
//
// 优先级：按供应商覆盖 > 全局映射 > 原名。
func (m *Middleware) MapModel(providerID, model string) string {
	if !m.IsEnabled() || model == "" {
		return model
	}
	if m.ModelMapByProvider != nil && providerID != "" {
		if one, ok := m.ModelMapByProvider[providerID]; ok {
			if t, ok := one[model]; ok && t != "" {
				return t
			}
		}
	}
	if m.ModelMap != nil {
		if t, ok := m.ModelMap[model]; ok && t != "" {
			return t
		}
	}
	return model
}

// ApplyParamOverride 就地修改请求体里的参数。
//
// 返回是否改动过。改的是 body map，调用方负责重新序列化。
func (m *Middleware) ApplyParamOverride(providerID string, body map[string]any) bool {
	if !m.IsEnabled() || body == nil {
		return false
	}
	// 先全局再供应商级，后者覆盖前者
	merged := &ParamOverride{Set: map[string]any{}}
	if m.ParamOverride != nil {
		for k, v := range m.ParamOverride.Set {
			merged.Set[k] = v
		}
		merged.Delete = append(merged.Delete, m.ParamOverride.Delete...)
	}
	if m.ParamOverrideByProvider != nil && providerID != "" {
		if one, ok := m.ParamOverrideByProvider[providerID]; ok && one != nil {
			for k, v := range one.Set {
				merged.Set[k] = v
			}
			merged.Delete = append(merged.Delete, one.Delete...)
		}
	}
	if len(merged.Set) == 0 && len(merged.Delete) == 0 {
		return false
	}
	touched := false
	for k, v := range merged.Set {
		body[k] = v
		touched = true
	}
	for _, k := range merged.Delete {
		if k == "" {
			continue
		}
		if _, has := body[k]; has {
			delete(body, k)
			touched = true
		}
	}
	return touched
}

// ApplySystemPrompt 把统一的 system 提示词注入 messages。
//
// mode=prepend（默认）：插到最前面，保留原有 system；
// mode=replace：替换掉第一条 system。
// 供应商在 skip 列表里则不动。
func (m *Middleware) ApplySystemPrompt(providerID string, body map[string]any) bool {
	if !m.IsEnabled() || body == nil || strings.TrimSpace(m.SystemPrompt) == "" {
		return false
	}
	for _, skip := range m.SystemPromptSkipProviders {
		if skip != "" && skip == providerID {
			return false
		}
	}
	msgs, ok := body["messages"].([]any)
	if !ok {
		// 没有 messages 就不注入（Anthropic 用 system 顶层字段，交给它自己的路径）
		return false
	}
	sysMsg := map[string]any{"role": "system", "content": m.SystemPrompt}

	if m.SystemPromptMode == "replace" {
		for i, it := range msgs {
			mm, ok := it.(map[string]any)
			if !ok {
				continue
			}
			if role, _ := mm["role"].(string); role == "system" {
				msgs[i] = sysMsg
				body["messages"] = msgs
				return true
			}
		}
		// 没有现成的 system 就插到最前
		body["messages"] = append([]any{sysMsg}, msgs...)
		return true
	}

	// prepend
	body["messages"] = append([]any{sysMsg}, msgs...)
	return true
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

// ApplyThinkTags 处理助手回复的思维链标签。
//
// strip（默认）：把正文里的 <think>…</think> 挪进 reasoning，正文只留其余；
// toContent：把 reasoning 包成 <think>…</think> 塞到正文最前面。
func (m *Middleware) ApplyThinkTags(text, reasoning string) (string, string) {
	if !m.IsEnabled() || m.ThinkTags == nil || !m.ThinkTags.Enabled {
		return text, reasoning
	}
	if m.ThinkTags.Mode == "toContent" {
		if strings.TrimSpace(reasoning) == "" {
			return text, reasoning
		}
		var sb strings.Builder
		sb.WriteString(thinkOpen)
		sb.WriteString("\n")
		sb.WriteString(reasoning)
		sb.WriteString("\n")
		sb.WriteString(thinkClose)
		if text != "" {
			sb.WriteString("\n")
			sb.WriteString(text)
		}
		return sb.String(), ""
	}

	// strip：反复取出 <think>…</think> 段，拼进 reasoning
	var kept strings.Builder
	rest := text
	var moved strings.Builder
	for {
		start := strings.Index(rest, thinkOpen)
		if start < 0 {
			break
		}
		end := strings.Index(rest[start:], thinkClose)
		if end < 0 {
			break
		}
		end += start
		kept.WriteString(rest[:start])
		inner := rest[start+len(thinkOpen) : end]
		inner = strings.TrimPrefix(inner, "\n")
		inner = strings.TrimSuffix(inner, "\n")
		if inner != "" {
			if moved.Len() > 0 {
				moved.WriteString("\n")
			}
			moved.WriteString(inner)
		}
		rest = rest[end+len(thinkClose):]
	}
	kept.WriteString(rest)

	newText := strings.TrimSpace(kept.String())
	newReasoning := reasoning
	if moved.Len() > 0 {
		if newReasoning != "" {
			newReasoning = moved.String() + "\n" + newReasoning
		} else {
			newReasoning = moved.String()
		}
	}
	return newText, newReasoning
}

// WordGuardResult 是敏感词处理结果。
type WordGuardResult struct {
	// Text 处理后的文本。
	Text string
	// Rejected 为 true 表示该直接拒绝这个请求/回复。
	Rejected bool
	// Hit 命中的词（用于日志，不要回给客户端）。
	Hit string
}

// ApplyWordGuard 处理一段文本里的敏感词。
func (m *Middleware) ApplyWordGuard(text string) WordGuardResult {
	res := WordGuardResult{Text: text}
	if !m.IsEnabled() || m.WordGuard == nil || !m.WordGuard.Enabled || text == "" {
		return res
	}
	mask := m.WordGuard.MaskWith
	if mask == "" {
		mask = "*"
	}
	out := text
	for _, w := range m.WordGuard.Words {
		w = strings.TrimSpace(w)
		if w == "" || !strings.Contains(out, w) {
			continue
		}
		if m.WordGuard.Mode == "reject" {
			return WordGuardResult{Text: text, Rejected: true, Hit: w}
		}
		out = strings.ReplaceAll(out, w, strings.Repeat(mask, len([]rune(w))))
	}
	res.Text = out
	return res
}

// ApplyWordGuardToMessages 对请求体里的所有文本消息做敏感词处理。
//
// 返回 (是否拒绝, 命中的词)。
func (m *Middleware) ApplyWordGuardToMessages(body map[string]any) (bool, string) {
	if !m.IsEnabled() || m.WordGuard == nil || !m.WordGuard.Enabled || body == nil {
		return false, ""
	}
	msgs, ok := body["messages"].([]any)
	if !ok {
		return false, ""
	}
	changed := false
	for _, it := range msgs {
		mm, ok := it.(map[string]any)
		if !ok {
			continue
		}
		switch c := mm["content"].(type) {
		case string:
			r := m.ApplyWordGuard(c)
			if r.Rejected {
				return true, r.Hit
			}
			if r.Text != c {
				mm["content"] = r.Text
				changed = true
			}
		case []any:
			// 多模态消息：只处理 type=text 的片段
			for _, part := range c {
				pm, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if t, _ := pm["type"].(string); t != "text" {
					continue
				}
				s, _ := pm["text"].(string)
				r := m.ApplyWordGuard(s)
				if r.Rejected {
					return true, r.Hit
				}
				if r.Text != s {
					pm["text"] = r.Text
					changed = true
				}
			}
		}
	}
	_ = changed
	return false, ""
}
