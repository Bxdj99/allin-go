package gateway

import (
	"encoding/json"

	"allin/internal/provider/workbuddy"
)

// tryFixRefusal 尝试把 WorkBuddy 的「可修复拒答」改写成能过的请求体。
//
// 按可靠性顺序试两种改写（对齐上游 WorkBuddyRefusalPolicy）：
//  1. 给身份声明补逗号（"an agent powered by X" → "an agent, powered by X"）
//  2. 把 system 消息合并成 user 消息
//
// 返回 (新请求体, 用了哪种改写)；两种都改不动就返回 (nil, "")，
// 让调用方按普通失败处理 —— 绝不硬改一个不认识的结构。
func tryFixRefusal(body []byte, status int, message string) ([]byte, string) {
	if len(body) == 0 {
		return nil, ""
	}
	var src map[string]any
	if err := json.Unmarshal(body, &src); err != nil {
		return nil, ""
	}

	// ① 补逗号
	if p := workbuddy.CommaCandidate(status, message, src); p != nil && p.Changed {
		if out, err := json.Marshal(p.Body); err == nil {
			return out, "补逗号"
		}
	}
	// ② system 合并进 user
	if p := workbuddy.SystemAsUserCandidate(status, message, src, true); p != nil && p.Changed {
		if out, err := json.Marshal(p.Body); err == nil {
			return out, "system转user"
		}
	}
	return nil, ""
}
