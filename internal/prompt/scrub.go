package prompt

import (
	"encoding/json"
	"regexp"
	"strings"
)

// mode=scrub：保留客户端自己的系统提示词，只剥掉里面暴露「第三方 agent 身份」的行。
//
// 为什么需要这个模式：
// 有些上游（DSHA / dshgo / dshmobile 经 allin 网关时就是这种情况）按内容指纹做风控，
// 提示词里只要出现「You are an AI agent powered by DeepSeek Harness」这类身份行，
// 或者带 dsh-file-reference / dsh-harness-dev-context 这些带产品名的说明段，
// 整个请求就被拒。客户端那边改源码不可维护（一升级就没了），
// 所以在网关这里统一处理最稳：不动客户端一个字节，进上游前把身份抹掉。
//
// 为什么是「剥行」而不是「改成中性表述」：
//   风控按关键词匹配，把 DeepSeek Harness 换成别的词，特征词还在，照样被拦。
//   要么整段去掉，要么像 antigravity 那样插 U+200B 把词打散。
//   剥行最干净，语义损失也最小（身份行对模型行为没有实质影响）。

// identityPatterns 是判定「这一行在暴露第三方 agent 身份」的规则。
//
// 只匹配明确的身份声明句式，不误伤普通业务描述。
// 特别注意不能匹配到用户自己写的内容 —— 所以只在 system 角色里应用。
var identityPatterns = []*regexp.Regexp{
	// You are an AI agent powered by DeepSeek Harness / You are X's coding agent
	regexp.MustCompile(`(?i)^\s*you are (an? )?(ai )?(agent|coding agent|assistant|autonomous agent)\b.*(powered by|built by|running on|based on)`),
	// You are DeepSeek Harness ... / You are DSH ...
	regexp.MustCompile(`(?i)^\s*you are (deepseek harness|dsh|dshgo|dsh-mobile)\b`),
	// 我是 DeepSeek 的 AI 助手 / I am an AI assistant made by DeepSeek
	regexp.MustCompile(`(?i)^\s*(you are|i am) .*(\bdeepseek\b|\bharness\b|\bdsh\b)`),
	// Powered by DeepSeek Harness（单独成行）
	regexp.MustCompile(`(?i)^\s*(powered by|built on|running on)\s+(deepseek|harness|dsh)`),
}

// productTagPatterns 匹配带产品名的内部标记段。
//
// dsh-file-reference / dsh-harness-dev-context 这类是功能说明段，
// 里面会写产品名和用法，也是最容易被抽特征的地方。
// 处理方式是「整段剥离」而不是逐行剥，因为它们是多行结构。
var productTagPatterns = []*regexp.Regexp{
	// <dsh-file-reference> ... </dsh-file-reference>
	regexp.MustCompile(`(?is)<dsh[-_]file[-_]reference>.*?</dsh[-_]file[-_]reference>`),
	// <dsh-harness-dev-context> ... </dsh-harness-dev-context>
	regexp.MustCompile(`(?is)<dsh[-_]harness[-_]dev[-_]context>.*?</dsh[-_]harness[-_]dev[-_]context>`),
	// DeepSeek Harness Web GUI 说明段（独占一行就整行删）
	regexp.MustCompile(`(?im)^.*\bdeepseek harness web gui\b.*$`),
}

// Scrub 把一段系统提示词里的身份痕迹去掉。
//
// 返回处理后的文本和被剥掉的行数，方便日志里说明「这次改了什么」。
func Scrub(text string) (string, int) {
	if strings.TrimSpace(text) == "" {
		return text, 0
	}
	removed := 0

	// 先剥整段（多行结构），再逐行剥身份声明
	for _, re := range productTagPatterns {
		before := text
		text = re.ReplaceAllString(text, "")
		if text != before {
			removed++
		}
	}

	var hn int
	text, hn = stripTaggedHeadings(text)
	removed += hn

	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if isIdentityLine(line) {
			removed++
			continue
		}
		kept = append(kept, line)
	}
	text = strings.Join(kept, "\n")

	// 折叠连续空行（剥完会留下大段空白）
	for strings.Contains(text, "\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(text), removed
}

// stripTaggedHeadings 剥掉以产品名开头的小标题及其到下一个标题之间的内容。
//
// Go 的 regexp 不支持前瞻（(?=...)），所以这段没法用正则一次做完，
// 改成按行扫描的状态机：命中标题就进入丢弃态，遇到下一个标题恢复。
func stripTaggedHeadings(text string) (string, int) {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	dropping := false
	removed := 0

	headingRe := regexp.MustCompile(`^#{1,3}\s`)
	tagHeadingRe := regexp.MustCompile(`(?i)^#{1,3}\s*dsh[-_](file[-_]reference|harness[-_]dev[-_]context)\b`)

	for _, line := range lines {
		if tagHeadingRe.MatchString(line) {
			dropping = true
			removed++
			continue
		}
		if dropping && headingRe.MatchString(line) {
			dropping = false // 遇到下一个标题，恢复保留
		}
		if dropping {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), removed
}

// isIdentityLine 判断单行是不是身份声明。
func isIdentityLine(line string) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	for _, re := range identityPatterns {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

// ApplyScrubOpenAI 对 OpenAI 形态的请求体做 scrub。
//
// 只动 role=system / developer 的消息，用户消息一个字不改 ——
// 用户可能就是在讨论这些产品名，改了反而出问题。
func ApplyScrubOpenAI(body []byte) ([]byte, int, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body, 0, err
	}
	raw, ok := m["messages"]
	if !ok {
		return body, 0, nil
	}
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return body, 0, err
	}

	total := 0
	for i, msg := range msgs {
		var role string
		_ = json.Unmarshal(msg["role"], &role)
		if role != "system" && role != "developer" {
			continue
		}
		// content 可能是字符串，也可能是 parts 数组
		var s string
		if json.Unmarshal(msg["content"], &s) == nil {
			out, n := Scrub(s)
			if n > 0 {
				b, _ := json.Marshal(out)
				msgs[i]["content"] = b
				total += n
			}
			continue
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(msg["content"], &parts) != nil {
			continue
		}
		for j, p := range parts {
			var pt string
			_ = json.Unmarshal(p["type"], &pt)
			if pt != "text" {
				continue
			}
			var txt string
			if json.Unmarshal(p["text"], &txt) != nil {
				continue
			}
			out, n := Scrub(txt)
			if n > 0 {
				b, _ := json.Marshal(out)
				parts[j]["text"] = b
				total += n
			}
		}
		if total > 0 {
			b, _ := json.Marshal(parts)
			msgs[i]["content"] = b
		}
	}

	if total == 0 {
		return body, 0, nil
	}
	buf, err := json.Marshal(msgs)
	if err != nil {
		return body, 0, err
	}
	m["messages"] = buf
	out, err := json.Marshal(m)
	if err != nil {
		return body, 0, err
	}
	return out, total, nil
}

// ApplyScrubAnthropic 对 Anthropic 形态（顶层 system 字段）做 scrub。
func ApplyScrubAnthropic(body []byte) ([]byte, int, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body, 0, err
	}
	raw, ok := m["system"]
	if !ok {
		return body, 0, nil
	}

	var s string
	if json.Unmarshal(raw, &s) == nil {
		out, n := Scrub(s)
		if n == 0 {
			return body, 0, nil
		}
		b, _ := json.Marshal(out)
		m["system"] = b
		res, err := json.Marshal(m)
		return res, n, err
	}

	var blocks []map[string]json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return body, 0, nil
	}
	total := 0
	for i, blk := range blocks {
		var txt string
		if json.Unmarshal(blk["text"], &txt) != nil {
			continue
		}
		out, n := Scrub(txt)
		if n > 0 {
			b, _ := json.Marshal(out)
			blocks[i]["text"] = b
			total += n
		}
	}
	if total == 0 {
		return body, 0, nil
	}
	buf, _ := json.Marshal(blocks)
	m["system"] = buf
	res, err := json.Marshal(m)
	return res, total, err
}
