package prompt

import (
	"encoding/json"
	"strings"
)

// system 角色折叠（fold）。
//
// 背景（2026-12-02 用户提交的缺陷报告 + 我自己的真机复测）：
// WorkBuddy 上游会对「system / developer 角色」的请求做第三方客户端指纹识别，
// 直接回
//
//	HTTP 400 {"code":11128,"msg":"Illegal API invocation from an unapproved channel"}
//
// 把 role 改成 user 就立刻 200。
//
// ⚠️ 报告里的判定矩阵有一处与真机实测不符，别照抄：
//
//	报告说 system / developer / assistant 全 400，user 200。
//	真机复测（同一账号、同一内容、各打 10 次）：
//	  developer  0/10 通过（全 400，11128）
//	  system    10/10 通过
//	  assistant  400（但 code 是 11151 a message has empty content，不是 11128）
//	  user      10/10 通过
//	换第二个账号复测结论一致。
//
// 所以「system 一律被拒」在当前上游不成立；真正稳定被拒的是 developer。
// 折叠对两者都做，因为：
//   - developer 是实测确证的；
//   - system 在别的账号 / 别的时段 / 更长的提示词下可能被拒（报告作者遇到过），
//     开关默认关闭，用户自己判断要不要开。
//
// 与 refusal.go 的 SystemAsUserCandidate 的区别（两个东西都要，别混）：
//
//	refusal.go   被动：收到 400 才改写重发，只认 system，且要求「只有 role+content
//	             两个键」才敢动 —— 保守，因为它是在猜上游为什么拒。
//	             注意它压根不认 developer，报告里那个真实请求首条就是 developer，
//	             所以旧代码在这条路上完全没救。
//	fold.go      主动：转发前按配置直接折叠，system 和 developer 都认，
//	             不改内容（可选加 [system] 标记），不需要先撞一次 400。
//
// 为什么做成「默认关闭」：折叠会丢掉「这是行为指令、不是用户发言」这个语义，
// 模型对 system 的遵循度通常高于 user。只在确实被上游风控挡住时才该开。
// 关掉时行为与之前完全一致。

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
// 目的：折叠后模型看不出这段本来是系统设定。加一个显式标记能保住大部分语义。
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
