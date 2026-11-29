package raccoon

import (
	"encoding/json"
	"strings"
)

// 小浣熊的响应侧处理。
//
// 移植自上游 RaccoonResponsePolicy.java。
//
// 两件事：
//
//  1. **模型名回显**：客户端请求的模型名要原样回给客户端，
//     而不是上游返回的内部名。这样客户端看到的是自己配的名字。
//
//  2. **登录状态走响应头**：上游把「登录是否还有效」放在 header 里
//     传给调用方，而不是塞进正文。
//
// 关键约束（照抄上游）：
//   - 只改**已经有 model 键**的响应体，没有 model 键就原样返回；
//   - 其它字段一个字节都不动；
//   - 流式的每一行单独处理，解析不了的行原样透传而不是丢掉 ——
//     丢一行可能导致客户端解析出错。
//
// 纯函数：不做 HTTP、不碰凭据。

// SignInHeader 是登录状态头。
const SignInHeader = "X-Magpie-Sign-In"

// SignInState 计算一次交换的登录状态。
//
//	expired  —— 请求被拒（401）
//	renewed  —— token 刚被轮换且请求成功
//	kept     —— 其它情况（包括没碰凭据的失败）
func SignInState(status int, renewed, ok bool) string {
	if status == 401 {
		return "expired"
	}
	if renewed && ok {
		return "renewed"
	}
	return "kept"
}

// RewriteJSON 把响应体里的 model 改成客户端请求的名字。
//
// 返回原文本表示不需要改（不是 JSON 对象、没有 model 键、或没指定模型名）。
//
// 调用方在改成功时必须**丢掉 Content-Length** ——
// 模型名变短会让正文变短，旧的 Content-Length 就对不上了。
func RewriteJSON(text, requestedModel string) string {
	if text == "" || requestedModel == "" {
		return text
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		return text
	}
	if _, has := body["model"]; !has {
		return text
	}
	body["model"] = requestedModel
	out, err := json.Marshal(body)
	if err != nil {
		return text
	}
	return string(out)
}

// RewriteSSELine 改写一行 SSE。
//
// 只处理 `data:` 开头的行；[DONE]、空载荷、解析不了的一律原样返回。
func RewriteSSELine(line, requestedModel string) string {
	if requestedModel == "" {
		return line
	}
	if !strings.HasPrefix(line, "data:") {
		return line
	}
	data := strings.TrimSpace(line[len("data:"):])
	if data == "" || data == "[DONE]" {
		return line
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(data), &frame); err != nil {
		return line
	}
	cur, _ := frame["model"].(string)
	if _, has := frame["model"]; !has || cur == requestedModel {
		return line
	}
	frame["model"] = requestedModel
	out, err := json.Marshal(frame)
	if err != nil {
		return line
	}
	return "data: " + string(out)
}

// RewriteJSONChanged 判断 RewriteJSON 是否真的改了内容。
//
// 调用方据此决定要不要丢掉 Content-Length。
func RewriteJSONChanged(original, rewritten string) bool {
	return original != rewritten
}
