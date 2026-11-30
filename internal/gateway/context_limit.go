package gateway

import (
	"regexp"
	"strconv"
	"strings"
)

// 从上游的「上下文超限」错误里解析出真实 token 数。
//
// 为什么需要这个：以前重裁是盲目「每轮砍掉 1/3」，而实测一次超限
// 是 1547976 tokens 对 1048576 上限 —— 砍 1/3 之后还有 103 万，仍然超，
// 再砍一轮才勉强落下。每一轮都是一次完整的上游请求，白烧额度也白等时间。
// 上游其实已经把两个数字都告诉我们了，直接用就行。
//
// 实测见过的两类文案：
//
//	WorkBuddy  {"code":11115,"msg":"prompt is too long: 1554318 tokens > 1048576 maximum"}
//	小浣熊      ContextWindowExceededError: ... maximum context length is 1048576 tokens.
//	           However, you requested 1391525 tokens (1391525 in the messages, 0 in the completion).
//
// 返回 (requested, limit)；任一解析不出来就是 0。
func contextLimitFromError(msg string) (requested int, limit int) {
	if msg == "" {
		return 0, 0
	}
	lower := strings.ToLower(msg)

	// 形态一：N tokens > M maximum（WorkBuddy / OpenAI 系）
	if m := tooLongRe.FindStringSubmatch(lower); m != nil {
		requested = atoiSafe(m[1])
		limit = atoiSafe(m[2])
		return requested, limit
	}
	// 形态二：maximum context length is M tokens. ... you requested N tokens
	if m := maxContextRe.FindStringSubmatch(lower); m != nil {
		limit = atoiSafe(m[1])
	}
	if m := requestedRe.FindStringSubmatch(lower); m != nil {
		requested = atoiSafe(m[1])
	}
	return requested, limit
}

var (
	// 1554318 tokens > 1048576 maximum
	tooLongRe = regexp.MustCompile(`(\d{4,})\s*tokens?\s*(?:>|exceeds?|over)\s*(\d{4,})`)
	// maximum context length is 1048576 tokens
	maxContextRe = regexp.MustCompile(`(?:maximum\s+context\s+length|max(?:imum)?\s+(?:context|prompt)\s*(?:length|size)?|context\s+window)\D{0,20}(\d{4,})`)
	// you requested 1391525 tokens / your messages resulted in 12000 tokens
	requestedRe = regexp.MustCompile(`(?:requested|you\s+sent|resulted\s+in|input\s+(?:is|was))\D{0,24}(\d{4,})\s*tokens?`)
)

func atoiSafe(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
