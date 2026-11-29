package zcode

import (
	"encoding/json"
	"errors"
)

// ZCode 的 ToolSearch 工具改名。
//
// 移植自上游 ZCodeToolSearchPolicy.java。
//
// 背景：客户端的工具列表里有个叫 `ToolSearch` 的工具，但 ZCode 上游
// 自己的工具列表里也有同名工具 —— 两者撞名，上游会判成「重复定义」而拒绝。
//
// 解决方式是发给上游前把它改名成 `ToolSearchTool`，收到响应后再改回来。
// 这样客户端看到的还是自己定义的名字，行为不变。
//
// 触发条件（照抄上游）：
//   - 工具列表里**确实有** ToolSearch
//   - 且**没有**已经叫 ToolSearchTool 的（否则改名会撞车）
//
// 另一个处理：`defer_loading` 字段 ZCode 不认，要删掉；
// `DeferredToolPlaceholder` 这个占位工具也要剔除。

const (
	toolSearchName  = "ToolSearch"
	toolSearchAlias = "ToolSearchTool"
	deferredMarker  = "DeferredToolPlaceholder"
)

// errInvalidJSON 表示请求体不是合法 JSON。
var errInvalidJSON = errors.New("zcode: 请求体不是合法 JSON")

// ToolSearchResult 是一次改名的结果。
type ToolSearchResult struct {
	// Body 是改过名的请求体。
	Body map[string]any
	// Renamed 为 true 表示确实改了名（响应需要改回来）。
	Renamed bool
}

// TransformToolSearch 按需把 ToolSearch 改成 ToolSearchTool。
//
// 不需要改名时返回原 body 的深拷贝且 Renamed=false。
func TransformToolSearch(body map[string]any) (*ToolSearchResult, error) {
	if body == nil {
		return nil, errInvalidJSON
	}
	// 深拷贝
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, errInvalidJSON
	}
	var copyBody map[string]any
	if err := json.Unmarshal(raw, &copyBody); err != nil {
		return nil, errInvalidJSON
	}

	tools, _ := copyBody["tools"].([]any)
	found, collision := false, false
	for _, tit := range tools {
		tool, ok := tit.(map[string]any)
		if !ok {
			continue
		}
		name, _ := tool["name"].(string)
		if name == toolSearchName {
			found = true
		}
		if name == toolSearchAlias {
			collision = true
		}
	}
	// 没找到、或已经有人占了别名 → 什么都不做
	if !found || collision {
		return &ToolSearchResult{Body: copyBody}, nil
	}

	// 过滤 + 改名
	filtered := make([]any, 0, len(tools))
	for _, tit := range tools {
		tool, ok := tit.(map[string]any)
		if !ok {
			filtered = append(filtered, tit)
			continue
		}
		// 剔除占位工具
		if name, _ := tool["name"].(string); name == deferredMarker {
			continue
		}
		// ZCode 不认 defer_loading
		delete(tool, "defer_loading")
		if name, _ := tool["name"].(string); name == toolSearchName {
			tool["name"] = toolSearchAlias
		}
		filtered = append(filtered, tool)
	}
	copyBody["tools"] = filtered

	// 历史里的 tool_use 块也要改名
	if messages, ok := copyBody["messages"].([]any); ok {
		for _, mit := range messages {
			message, ok := mit.(map[string]any)
			if !ok {
				continue
			}
			if role, _ := message["role"].(string); role != "assistant" {
				continue
			}
			if content, ok := message["content"].([]any); ok {
				for _, cit := range content {
					if block, ok := cit.(map[string]any); ok {
						renameBlock(block, toolSearchName, toolSearchAlias)
					}
				}
			}
		}
	}

	// tool_choice 里指名 ToolSearch 的也要改
	if choice, ok := copyBody["tool_choice"].(map[string]any); ok {
		if t, _ := choice["type"].(string); t == "tool" {
			if name, _ := choice["name"].(string); name == toolSearchName {
				choice["name"] = toolSearchAlias
			}
		}
	}

	return &ToolSearchResult{Body: copyBody, Renamed: true}, nil
}

// renameBlock 把一个 tool_use 块的名字从 from 改成 to。
func renameBlock(block map[string]any, from, to string) bool {
	if block == nil {
		return false
	}
	if t, _ := block["type"].(string); t != "tool_use" {
		return false
	}
	if name, _ := block["name"].(string); name == from {
		block["name"] = to
		return true
	}
	return false
}

// RestoreToolSearchJSON 把响应里的工具名改回客户端定义的名字。
//
// renamed 为 false 时原样返回。
func RestoreToolSearchJSON(response map[string]any, renamed bool) map[string]any {
	if response == nil || !renamed {
		return response
	}
	raw, err := json.Marshal(response)
	if err != nil {
		return response
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return response
	}
	if content, ok := out["content"].([]any); ok {
		for _, cit := range content {
			if block, ok := cit.(map[string]any); ok {
				renameBlock(block, toolSearchAlias, toolSearchName)
			}
		}
	}
	return out
}

// RestoreToolSearchLine 把 SSE 的一行里的工具名改回原名。
//
// 只处理 data: 行；[DONE]、空载荷、解析不了的原样返回。
func RestoreToolSearchLine(line string, renamed bool) string {
	if !renamed {
		return line
	}
	const prefix = "data:"
	if len(line) < len(prefix) || line[:len(prefix)] != prefix {
		return line
	}
	payload := trimSpaceASCII(line[len(prefix):])
	if payload == "" || payload == "[DONE]" {
		return line
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(payload), &frame); err != nil {
		return line
	}
	// 流式帧里的工具名可能在 content_block 里
	changed := false
	if block, ok := frame["content_block"].(map[string]any); ok {
		if renameBlock(block, toolSearchAlias, toolSearchName) {
			changed = true
		}
	}
	if !changed {
		return line
	}
	out, err := json.Marshal(frame)
	if err != nil {
		return line
	}
	return "data: " + string(out)
}

// trimSpaceASCII 去掉首尾 ASCII 空白。
func trimSpaceASCII(s string) string {
	start, end := 0, len(s)
	for start < end {
		c := s[start]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			break
		}
		start++
	}
	for end > start {
		c := s[end-1]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			break
		}
		end--
	}
	return s[start:end]
}
