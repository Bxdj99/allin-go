package gateway

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
)

// handleCountTokens 实现 Anthropic 的 /v1/messages/count_tokens。
//
// 对齐 38 服务器 WorkBuddy 的估算口径：拿不到上游分词器，只能粗略估算，
// 但方向必须是「宁可高估」——低估会让客户端以为上下文还有余量，真正发出时
// 被上游以「上下文过长」拒绝，而用户从估算接口完全看不出原因。
//   - CJK（汉字/假名/韩文/CJK 标点）按 1 字符 1 token；
//   - 其余（拉丁、代码、JSON）按 4 字符 1 token；
//   - 每个 block 再加 4 token 的结构开销。
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.fail(w, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	ing := ReadIngressBody(r, maxBodyBytes)
	if !ing.OK() {
		msg := ing.Message
		if msg == "" {
			msg = "请求体读取失败"
		}
		s.fail(w, ing.Status, msg)
		return
	}
	defer ing.Close()

	var req struct {
		Model    string          `json:"model"`
		System   json.RawMessage `json:"system"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(ing.Body, &req); err != nil {
		s.fail(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}

	// count_tokens 与 /v1/messages 走同一套密钥约束（停用/过期/配额/IP/模型）。
	// 与 38 一致：允许不带 model，此时只跳过模型白名单，其余照常。
	if key := apiKeyFromContext(r.Context()); key != nil {
		if err := checkKeyAccess(key, clientIP(r), req.Model); err != nil {
			log.Printf("[KEY] count_tokens 拒绝 %s: %s", key.ID, err.Error())
			s.fail(w, keyErrStatus(err), err.Error())
			return
		}
	}

	total, blocks := 0, 0
	if len(req.System) > 0 && string(req.System) != "null" {
		var v any
		if json.Unmarshal(req.System, &v) == nil && v != nil {
			// 空 system 不计结构开销（与 38 的 `if system:` 一致）。
			if str, ok := v.(string); !ok || str != "" {
				blocks++
				total += estimateTokens(textOf(v))
			}
		}
	}
	for _, m := range req.Messages {
		blocks++
		var v any
		if len(m.Content) > 0 && json.Unmarshal(m.Content, &v) == nil {
			total += estimateTokens(textOf(v))
			// 工具结果的实际文本会随 role=tool 转发给上游；只跳过图片
			// 等非文本块，不能整块忽略，否则读文件后的长结果完全不计数。
			total += estimateTokens(toolResultText(v))
			// 历史 tool_use 的 input 参数同样会转发（桥接时原样带上），
			// 参数很长时漏计会系统性低估上下文。
			total += estimateTokens(toolUseInputText(v))
		}
	}
	for _, t := range req.Tools {
		if len(t) == 0 {
			continue
		}
		blocks++
		var v any
		if json.Unmarshal(t, &v) == nil {
			b, _ := json.Marshal(v)
			total += estimateTokens(string(b))
		}
	}
	if n := total + blocks*4; n > 1 {
		total = n
	} else {
		total = 1
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": total})
}

// textOf 从 Anthropic 的 system/content 结构里取出可计数的文本。
// 与 38 的 _text_of 口径一致：只计 type=text 的块。
// 图片块的 base64 数据不能按字符折算（一张图会算出几十万 token），
// tool_result / thinking 等块也不计入 —— 客户端据此留上下文余量，
// 宁可少算结构开销，也不能因为一张图把整段对话误判成超长。
func textOf(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []any:
		var sb strings.Builder
		for _, item := range x {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := m["type"].(string); t != "text" {
				continue
			}
			if t, ok := m["text"].(string); ok && t != "" {
				sb.WriteString(t)
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	case map[string]any:
		if t, _ := x["type"].(string); t == "text" {
			if s, ok := x["text"].(string); ok {
				return s
			}
		}
		return ""
	default:
		return ""
	}
}

// toolResultText 取 tool_result 里实际会转发的文本；图片块不计。
func toolResultText(v any) string {
	switch x := v.(type) {
	case map[string]any:
		if t, _ := x["type"].(string); t != "tool_result" {
			return ""
		}
		return textOf(x["content"])
	case []any:
		var sb strings.Builder
		for _, item := range x {
			if s := toolResultText(item); s != "" {
				sb.WriteString(s)
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	default:
		return ""
	}
}

// toolUseInputText 取 tool_use 块的 input 参数文本；非 tool_use 返回空。
func toolUseInputText(v any) string {
	switch x := v.(type) {
	case map[string]any:
		if t, _ := x["type"].(string); t != "tool_use" {
			return ""
		}
		if input, ok := x["input"]; ok {
			b, err := json.Marshal(input)
			if err == nil {
				return string(b)
			}
		}
		return ""
	case []any:
		var sb strings.Builder
		for _, item := range x {
			if s := toolUseInputText(item); s != "" {
				sb.WriteString(s)
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	default:
		return ""
	}
}

// estimateTokens 按字符类别估算 token 数（CJK 1:1，其它 4:1）。
// 区间与 38 的 _estimate_tokens 保持一致。
func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	cjk, other := 0, 0
	for _, r := range s {
		if isCJK(r) {
			cjk++
		} else {
			other++
		}
	}
	return cjk + (other+3)/4
}

func isCJK(r rune) bool {
	return (r >= 0x3000 && r <= 0x9FFF) ||
		(r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFF00 && r <= 0xFFEF) ||
		(r >= 0x20000 && r <= 0x2FA1F)
}
