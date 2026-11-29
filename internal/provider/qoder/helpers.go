package qoder

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// Qoder 的会话 ID 派生与文本抽取。
//
// 移植自上游 QoderAuth.sessionIdFor / textOf。

// SessionIDFor 由种子内容派生一个稳定的会话 ID。
//
// 算法（照抄上游）：SHA-256(seed) 的十六进制前 32 字符，
// 按 8-4-4-4-12 切成 UUID 形态。
//
// 为什么不用随机 UUID：同一个种子每次得到同一个 ID，
// 这样同一段对话在多次请求里能保持会话连续（保住上游缓存）。
// 种子为空时用 "chat" 兜底。
func SessionIDFor(seed string) string {
	if seed == "" {
		seed = "chat"
	}
	sum := sha256.Sum256([]byte(seed))
	h := hex.EncodeToString(sum[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// TextOf 从 content 里抽取纯文本。
//
// 兼容三种形态（照抄上游）：
//   - 字符串：直接返回
//   - 数组：[{type:"text",text:"..."}] 这类多模态块，拼接所有 text
//   - 其它：转成字符串
func TextOf(content any) string {
	if content == nil {
		return ""
	}
	switch x := content.(type) {
	case string:
		return x
	case []any:
		var sb strings.Builder
		for _, part := range x {
			switch p := part.(type) {
			case map[string]any:
				if t, ok := p["text"].(string); ok && t != "" {
					sb.WriteString(t)
				}
			case nil:
				// 跳过
			default:
				sb.WriteString(fmt.Sprint(p))
			}
		}
		return sb.String()
	}
	return fmt.Sprint(content)
}

// MaxReasonChars 是 reason 的长度上限。
//
// 够写 "<token>:<ExceptionSimpleName>"，又不至于把日志撑爆。
const MaxReasonChars = 96

// SanitizeReason 清理一段诊断文本，供日志使用。
//
// 做两件事（照抄上游）：
//  1. 把控制字符替换成 '?'（避免日志被换行/ANSI 转义搞乱）
//  2. 截断到 MaxReasonChars
//
// 注意：这个函数**不做脱敏**，调用方必须保证传进来的内容不含凭据。
func SanitizeReason(reason string) string {
	if reason == "" {
		return ""
	}
	var sb strings.Builder
	n := len(reason)
	if n > MaxReasonChars {
		n = MaxReasonChars
	}
	sb.Grow(n)
	count := 0
	for i := 0; i < len(reason) && count < MaxReasonChars; i++ {
		c := reason[i]
		if c < 0x20 || c == 0x7f {
			sb.WriteByte('?')
		} else {
			sb.WriteByte(c)
		}
		count++
	}
	return sb.String()
}
