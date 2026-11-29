package qoder

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Qoder 客户端历史修复（只补 tool call id）。
//
// 移植自上游 AnthropicBridge.repairQoderHistory + QoderProtocol.callID。
//
// 为什么需要这个独立入口：
//
// 网关对所有上游共用的「严格规范化」会把丢 id 的 tool 调用直接判错
// （tool call requires a nonempty string id）。严格本身是对的 ——
// 绝不能让上游读到客户端没说过的话。
//
// 但 Qoder 插件自己能修这类历史：它给丢 id 的调用按
// 「消息下标 + 调用下标 + 名称 + 参数」算出一个每次请求都稳定的 id。
// 如果网关在它之前就把历史判错，Qoder 永远收不到自己能修的历史，
// 请求直接 400。
//
// 所以这里给 Qoder 一个**只补 id** 的入口：
//   - 只补 id，顺序、配对、文字、图片、reasoning_content 一律原样不动
//   - 绝不补「不存在的结果」
//   - 形状不对就报错，不默默吞掉

// CallID 计算一个稳定的 tool call id。
//
// 算法（照抄上游）：SHA-256(消息下标 \0 调用下标 \0 名称 \0 参数)，
// 取前 16 字节转十六进制，前缀 "call_"。
//
// 关键：这个 id 必须**每次请求都一样** —— 否则同一段历史在不同请求里
// 得到不同 id，上游的缓存就对不上了。
func CallID(msgIndex, callIndex int, call map[string]any) string {
	var name string
	var argsStr string
	if fn, ok := call["function"].(map[string]any); ok {
		name = jsonValueToString(fn["name"])
		if a, has := fn["arguments"]; has {
			if s, isStr := a.(string); isStr {
				argsStr = s
			} else if a == nil {
				argsStr = "{}"
			} else {
				argsStr = jsonValueToString(a)
			}
		} else {
			argsStr = "{}"
		}
	} else {
		argsStr = "{}"
	}

	h := sha256.New()
	h.Write([]byte(fmt.Sprintf("%d\x00%d\x00%s\x00", msgIndex, callIndex, name)))
	h.Write([]byte(argsStr))
	sum := h.Sum(nil)
	return "call_" + hex.EncodeToString(sum[:16])
}

// jsonValueToString 把 JSON 值转成字符串（对齐 JSONObject.valueToString）。
func jsonValueToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// RepairHistory 只补 tool call id，其它一切保持原样。
//
// 返回深拷贝，不修改入参。
//
// 形状不对时返回错误（消息不是对象、role 不是字符串、
// tool_calls 不是数组、某一项不是对象）——
// 这些都是调用方要看到的错误，不是可以绕过的事情。
func RepairHistory(messages []any) ([]any, error) {
	if messages == nil {
		return nil, errors.New("messages 必须是数组")
	}
	// 深拷贝
	out := make([]any, len(messages))
	for i, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("messages[%d] 必须是对象", i)
		}
		role, ok := msg["role"].(string)
		if !ok || strings.TrimSpace(role) == "" {
			return nil, fmt.Errorf("messages[%d].role 必须是非空字符串", i)
		}
		cp := deepCopyMap(msg)
		out[i] = cp

		rawCalls, has := cp["tool_calls"]
		if !has || rawCalls == nil {
			continue
		}
		calls, ok := rawCalls.([]any)
		if !ok {
			return nil, fmt.Errorf("messages[%d].tool_calls 必须是数组", i)
		}
		for k, c := range calls {
			call, ok := c.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("messages[%d].tool_calls[%d] 必须是对象", i, k)
			}
			// 空白 id 等同于没有 id
			if id, ok := call["id"].(string); ok && strings.TrimSpace(id) != "" {
				continue
			}
			call["id"] = CallID(i, k, call)
		}
	}
	return out, nil
}

// HistoryRepairable 判断这份历史能不能只靠补 id 修好。
//
// 返回 false 表示形状本身就有问题，应当保持拒绝。
func HistoryRepairable(messages []any) bool {
	if messages == nil {
		return false
	}
	_, err := RepairHistory(messages)
	return err == nil
}

// deepCopyMap 深拷贝一个 JSON 对象。
func deepCopyMap(m map[string]any) map[string]any {
	b, err := json.Marshal(m)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return map[string]any{}
	}
	return out
}
