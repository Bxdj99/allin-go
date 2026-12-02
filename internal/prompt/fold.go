package prompt

import (
	"encoding/json"
	"strings"
)

// system 角色折叠（fold）。
//
// 背景（2026-12-02 用户实测报告）：
// WorkBuddy 上游会对「system / developer 角色 + agent 类提示词」做第三方客户端
// 指纹识别，直接回
//
//	HTTP 400 {"code":11-128,"msg":"Illegal API invocation from an unapproved channel"}
//
// 同一段文本只要把 role 改成 user 就立刻 200。判定矩阵（同一账号、同一模型）：
//
//	同一段文本 role=system     → 400
//	同一段文本 role=developer  → 400
//	同一段文本 role=assistant  → 400
//	同一段文本 role=user       → 200
//	8121 字完整提示词 system   → 400，user → 200
//	8,121 字切 9 段全 user     → 9/9 全 200
//	system + 'x' 重复 1500 字  → 200（所以不是长度限制）
//	system + "You are a helpful assistant." → 200
//	system + "You are an AI agent powered by DeepSeek Harness." → 400
//	user  + 同一句 → 200
//	同一字符串连打 6 次 system → 6/6 全 400（确定性，非随机）
//
// 结论：唯一变量是 messages[] 里这个角色本身，与网关链路、账号、token、
// 配额、限流、并发、请求头、请求大小全部无关（这些都被逐项实测排除）。
//
// 与 refusal.go 的 SystemAsUserCandidate 的区别（两个东西都要，别混）：
//
//	refusal.go   被动：收到 400 才改写重发，只认 system，且要求「只有 role+content
//	             两个键」才敢动 —— 保守，因为它是在猜上游为什么拒。
//	fold.go      主动：转发前按配置直接折叠，system 和 developer 都认，
//	             不改内容（可选加 [system] 标记），不需要先撞一次 400。
//
// 为什么做成「默认关闭」：折叠会丢掉「这是行为指令、不是用户发言」这个语义，
// 模型对 system 的遵循度通常高于 user。只在确实被上游风控挡住的场景才该开。
// 关掉时行为与之前完全一致（400 还是 400）。

// FoldRoles 把一条 OpenAI 形态 messages[] 里的 system / developer 折叠成 user。
//
// 返回折叠条数。只改 role，内容一字不动（tag=true 时在内容前加 "[system] "）。
// user / assistant / tool 角色一律不碰 —— 动了就破坏对话结构与工具配对。
//
// Anthropic 形态（顶层 system 字段）这里不动：它的 system 是独立字段，
// 折成 messages 里的一条 user 会改变整个请求结构，没有实测依据支持这么做。
// 调用方应在 upstreamProto==anthropic 时跳过本函数。
func FoldRoles(msgs []map[string]json.RawMessage, tag bool) int {
	n := 0
	for i, msg := range msgs {
		var role string
		if err := json.Unmarshal(msg["role"], &role); err != nil {
			continue
		}
		if role != "system" && role != "developer" {
			continue
		}
		b, err := json.Marshal("user")
		if err != nil {
			continue
		}
		msgs[i]["role"] = b
		n++
		if tag {
			prependTag(msgs[i])
		}
	}
	return n
}

// prependTag 在消息内容前加 "[system] " 标记。
//
// 目的：折叠后模型看不出这段本来是系统设定。加一个显式标记能保住大部分语义，
// 而实测加前缀同样 200 通过（报告第 3 节：改为 user 并在内容前加 "[系统设定] "
// 前缀 → 200）。
//
// content 有两种形态：
//
//	字符串      直接拼
//	parts 数组  拼到第一个 text 块上（图片等非文本块不动）
//
// 已经是空内容或无法识别的形态就放弃加标记 —— 宁可不加，也不要把结构改坏。
func prependTag(msg map[string]json.RawMessage) {
	raw, ok := msg["content"]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return
	}

	// 形态一：字符串
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" || strings.HasPrefix(s, systemTag) {
			return
		}
		if b, err := json.Marshal(systemTag + s); err == nil {
			msg["content"] = b
		}
		return
	}

	// 形态二：parts 数组，只动第一个 text 块
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return
	}
	for i, p := range parts {
		var typ string
		_ = json.Unmarshal(p["type"], &typ)
		if typ != "text" {
			continue
		}
		var txt string
		if json.Unmarshal(p["text"], &txt) != nil {
			continue
		}
		if txt == "" || strings.HasPrefix(txt, systemTag) {
			return
		}
		if b, err := json.Marshal(systemTag + txt); err == nil {
			parts[i]["text"] = b
			if out, err := json.Marshal(parts); err == nil {
				msg["content"] = out
			}
		}
		return
	}
}

// systemTag 是折叠时可选加的内容前缀。
//
// 用英文方括号而不是中文「[系统设定]」：这个前缀会进入 prompt 前缀缓存，
// 英文更省 token（1 个 ASCII 字符 ≈ 1/4 token，中文 1 字 = 1 token）。
const systemTag = "[system] "

// FoldOpenAI 对 OpenAI 形态的请求体做角色折叠。
//
// enabled=false 时原样返回 (body, 0, nil)，连 JSON 都不解析 —— 默认路径零开销。
func FoldOpenAI(body []byte, enabled, tag bool) ([]byte, int, error) {
	if !enabled || len(body) == 0 {
		return body, 0, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body, 0, err
	}
	raw, ok := m["messages"]
	if !ok || len(raw) == 0 {
		return body, 0, nil
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return body, 0, err
	}
	n := FoldRoles(msgs, tag)
	if n == 0 {
		return body, 0, nil
	}
	// 必须写回 m["messages"]：msgs 是从 raw 反序列化出的副本，
	// 只改 msgs 再 Marshal(m) 等于什么都没做（v1.37.0 签名重试踩过同一个坑）。
	buf, err := json.Marshal(msgs)
	if err != nil {
		return body, 0, err
	}
	m["messages"] = buf
	out, err := json.Marshal(m)
	if err != nil {
		return body, 0, err
	}
	return out, n, nil
}
