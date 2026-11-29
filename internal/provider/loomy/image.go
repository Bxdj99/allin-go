package loomy

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Loomy 的图片兼容处理。
//
// 移植自上游 LoomyImagePolicy.java。
//
// 背景：Loomy 上跑的老 DeepSeek 模型（v4.1 之前）**不支持 OpenAI 的图片块**，
// 只认一种自定义标签形式：把 data URI 包成
//
//	<image_base64>data:image/png;base64,...</image_base64>
//
// 所以发给这些模型时要把 image_url / input_image 块转成文本标签。
// v4.1 及之后的模型已经原生支持，不要动。
//
// 关键取舍：
//   - **只转 data URI**（base64 内联的），HTTP 图片 URL 不转 ——
//     远程 URL 老模型也读不到，硬转成标签反而会让模型看到一串无意义的 URL；
//   - 纯函数，返回深拷贝，调用方决定要不要真的发出去。

// deepSeekV41Re 匹配 v4.1 及之后的版本号（这些原生支持图片）。
var deepSeekV41Re = regexp.MustCompile(`(?i)v4[.-]1`)

// UsesTaggedImages 判断这个模型是否需要用「标签形式」的图片。
//
// 规则（照抄上游）：是 deepseek 模型，且不是 v4.1 及之后的版本。
func UsesTaggedImages(model string) bool {
	m := strings.ToLower(model)
	if !strings.Contains(m, "deepseek") {
		return false
	}
	// v4.1+ 原生支持，不需要转换
	return !deepSeekV41Re.MatchString(m)
}

// PrepareImages 把 data URI 图片块转成文本标签。
//
// 返回深拷贝；不需要转换时原样返回。
func PrepareImages(input map[string]any, model string) (map[string]any, error) {
	if input == nil {
		return nil, ErrMissingRequest
	}
	// 深拷贝
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if !UsesTaggedImages(model) {
		return out, nil
	}

	messages, _ := out["messages"].([]any)
	for _, mit := range messages {
		message, ok := mit.(map[string]any)
		if !ok {
			continue
		}
		content, ok := message["content"].([]any)
		if !ok {
			continue
		}
		// 从后往前处理：删元素不影响前面的下标
		for j := len(content) - 1; j >= 0; j-- {
			part, ok := content[j].(map[string]any)
			if !ok {
				continue
			}
			typ := strings.ToLower(strings.TrimSpace(stringField(part, "type")))
			if typ != "image_url" && typ != "input_image" {
				continue
			}
			// 取 URI
			var uri string
			switch img := part["image_url"].(type) {
			case string:
				uri = img
			case map[string]any:
				uri = stringField(img, "url")
			}
			// 只转 data URI
			if !strings.HasPrefix(uri, "data:") {
				continue
			}

			// 移除这个块
			content = append(content[:j], content[j+1:]...)
			tag := "<image_base64>" + uri + "</image_base64>"

			// 优先拼到前一个文本块
			var prev map[string]any
			if j > 0 {
				prev, _ = content[j-1].(map[string]any)
			}
			if prev != nil && stringField(prev, "type") == "text" {
				prev["text"] = stringField(prev, "text") + "\n" + tag
				continue
			}
			// 其次拼到后一个文本块
			var next map[string]any
			if j < len(content) {
				next, _ = content[j].(map[string]any)
			}
			if next != nil && stringField(next, "type") == "text" {
				next["text"] = tag + "\n" + stringField(next, "text")
				continue
			}
			// 都没有就插入一个新文本块
			newPart := map[string]any{"type": "text", "text": tag}
			content = append(content[:j], append([]any{newPart}, content[j:]...)...)
		}
		message["content"] = content
	}
	return out, nil
}

// ErrMissingRequest 表示请求为空。
var ErrMissingRequest = loomyErr("缺少请求体")

type loomyErr string

func (e loomyErr) Error() string { return string(e) }
