package fallback

import "strings"

// IsCreditExhausted 判断上游响应是不是「额度已耗尽」这类长期错误。
//
// 与「窗口限流」(code 6004) 的区别：额度耗尽不会自己恢复，
// 继续换号 / 换付费模型全是白试，只会让客户端空等几十秒。
// 正确做法是直接跳到链上的免费模型。
func IsCreditExhausted(body string) bool {
	for _, code := range []string{
		`"code":14018`, `"code": 14018`,
		"Credits exhausted", "credits_exhausted",
		"insufficient_quota", "quota_exceeded",
		"额度已用尽", "额度耗尽",
	} {
		if contains(body, code) {
			return true
		}
	}
	return false
}

// IsFreeModel 判断模型是不是免费档。
// WorkBuddy 的免费模型用 -free 后缀（实测 hy4flash-free 在额度耗尽后仍能 200）。
// 只认后缀而不猜其它名字，宁可少跳也不要跳到付费模型上白试。
func IsFreeModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return strings.HasSuffix(m, "-free")
}
