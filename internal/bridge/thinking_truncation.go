package bridge

import (
	"encoding/json"
	"strings"
)

// 思考被截断时的客户端兼容处理。
//
// 移植自上游 ThinkingTruncationStream.java。
//
// 问题：当 max_tokens 太小（或者思考吃掉了全部额度）时，
// 上游会返回「只有 reasoning_content、没有 content」的流，
// finish_reason 是 length。客户端看到的是一个空回复 ——
// 用户以为模型坏了，其实是思考把额度用完了。
//
// 处理：在最后插入一句提示「（思考输出已达到上限，未生成正文）」，
// 并把 finish_reason 从 length 改成 stop，让客户端正常收尾。
//
// 触发条件必须**同时**满足（少一个都不该改）：
//  1. finish_reason 是 length
//  2. 这次流里出现过非空 reasoning_content
//  3. 从未出现过非空 content
//  4. 没有工具调用、function_call、refusal、error
//
// 第 4 条尤其重要：一旦有工具调用或错误，那条流本来就有实际内容，
// 再插提示就是画蛇添足。

// ThinkingTruncationNotice 是插入的提示文本。
const ThinkingTruncationNotice = "（思考输出已达到上限，未生成正文）"

// ThinkingTruncationState 跟踪一次流的状态。
type ThinkingTruncationState struct {
	reasoning bool
	content   bool
	tools     bool
	// injected 标记已经插过提示（只插一次）
	injected bool
}

// ObserveChunk 观察一个 SSE data 帧，必要时返回要额外发出的帧。
//
// 返回 (注入帧, 是否改写了原帧的 finish_reason)。
//
// 调用方应按顺序输出：先注入帧，再输出（可能被改写的）原帧。
func (s *ThinkingTruncationState) ObserveChunk(data string) (inject map[string]any, rewriteFinish bool) {
	if s == nil || s.injected {
		return nil, false
	}
	raw := strings.TrimSpace(data)
	if raw == "" || raw == "[DONE]" {
		return nil, false
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(raw), &frame); err != nil {
		// 解析不了说明这条流有异常内容，不再干预
		s.tools = true
		return nil, false
	}

	// 有 error 就不干预
	if e, has := frame["error"]; has && e != nil {
		s.tools = true
		return nil, false
	}

	choices, ok := frame["choices"].([]any)
	if !ok {
		return nil, false
	}
	if len(choices) != 1 {
		// 多 choice 不干预（结构复杂，改错风险高）
		s.tools = true
		return nil, false
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil, false
	}
	if delta, ok := choice["delta"].(map[string]any); ok {
		if r, ok := delta["reasoning_content"].(string); ok && r != "" {
			s.reasoning = true
		}
		if c, ok := delta["content"].(string); ok && c != "" {
			s.content = true
		}
		if calls, ok := delta["tool_calls"].([]any); ok && len(calls) > 0 {
			s.tools = true
		}
		if fc, has := delta["function_call"]; has && fc != nil {
			s.tools = true
		}
		if rf, has := delta["refusal"]; has && rf != nil {
			s.tools = true
		}
	}

	// 核心判断
	finish, _ := choice["finish_reason"].(string)
	if finish != "length" || !s.reasoning || s.content || s.tools {
		return nil, false
	}

	// 构造注入帧：一个带提示内容的 delta，finish_reason 置 null
	injected, err := cloneMapDeep(frame)
	if err != nil {
		return nil, false
	}
	if ics, ok := injected["choices"].([]any); ok && len(ics) == 1 {
		if ic, ok := ics[0].(map[string]any); ok {
			ic["delta"] = map[string]any{"content": ThinkingTruncationNotice}
			ic["finish_reason"] = nil
		}
	}
	s.injected = true
	s.content = true
	return injected, true
}

// cloneMapDeep 深拷贝一个 JSON 对象。
func cloneMapDeep(m map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
