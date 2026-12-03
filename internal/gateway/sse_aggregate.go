package gateway

import (
	"encoding/json"
	"strings"
)

// 把上游的 SSE 流聚合成一个标准的非流式 chat.completion 响应体。
//
// 为什么需要：有些上游只接受流式（WorkBuddy 强制 stream:true，豆包也是），
// 网关会把客户端的 stream:false 转成上游 stream:true（ForceStream）。
// 此时上游回来的是一整段 SSE 文本，而客户端要的是单个 JSON 对象。
//
// 之前 relay 的非流式分支直接把这段 SSE 原样写出 —— 客户端拿到的
// Content-Type 是 application/json 但内容是 "data: {...}\n\n"，
// 解析必然失败（实测 workbuddy 三家全部 JSONDecodeError）。
func aggregateSSEToCompletion(raw []byte, model string) []byte {
	var content, reasoning strings.Builder
	var id string
	var created int64
	var finish string
	var usage map[string]any
	var toolCalls []map[string]any
	toolIdx := map[int]map[string]any{}

	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue // 跳过 ": heartbeat"、event: 等
		}
		payload := strings.TrimSpace(line[len("data:"):])
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var chunk struct {
			ID      string `json:"id"`
			Created int64  `json:"created"`
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content          string           `json:"content"`
					ReasoningContent string           `json:"reasoning_content"`
					ToolCalls        []map[string]any `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]any `json:"usage"`
		}
		if json.Unmarshal([]byte(payload), &chunk) != nil {
			continue
		}
		if chunk.ID != "" {
			id = chunk.ID
		}
		if chunk.Created != 0 {
			created = chunk.Created
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		for _, ch := range chunk.Choices {
			content.WriteString(ch.Delta.Content)
			reasoning.WriteString(ch.Delta.ReasoningContent)
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				finish = *ch.FinishReason
			}
			// 工具调用按 index 归并（分片给出，同 index 要拼接 arguments）
			for _, tc := range ch.Delta.ToolCalls {
				idx := 0
				if v, ok := tc["index"].(float64); ok {
					idx = int(v)
				}
				cur, has := toolIdx[idx]
				if !has {
					cur = map[string]any{"id": "", "type": "function",
						"function": map[string]any{"name": "", "arguments": ""}}
					toolIdx[idx] = cur
					toolCalls = append(toolCalls, cur)
				}
				if v, ok := tc["id"].(string); ok && v != "" {
					cur["id"] = v
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					cf := cur["function"].(map[string]any)
					if v, ok := fn["name"].(string); ok && v != "" {
						cf["name"] = v
					}
					if v, ok := fn["arguments"].(string); ok && v != "" {
						cf["arguments"] = cf["arguments"].(string) + v
					}
				}
			}
		}
	}

	if id == "" {
		id = "chatcmpl-aggregated"
	}
	if finish == "" {
		finish = "stop"
	}
	if len(toolCalls) > 0 {
		finish = "tool_calls"
	}

	msg := map[string]any{"role": "assistant", "content": content.String()}
	if r := reasoning.String(); r != "" {
		msg["reasoning_content"] = r
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}

	resp := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
	}
	if usage != nil {
		resp["usage"] = usage
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return nil
	}
	return b
}
