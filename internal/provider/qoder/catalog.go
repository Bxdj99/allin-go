package qoder

import (
	"strconv"
	"strings"
	"time"
)

// Qoder 模型目录的「下线」记录。
//
// 移植自上游 QoderCatalog.java。
//
// 背景：Qoder 在额度耗尽时会把模型从列表里下掉，等额度刷新再放回来。
// 所以「模型被下线」这件事有两个完全不同的来源：
//
//	请求时读到的列表（statedOff）  —— 可以作为拒绝依据
//	上次同步留下的记录（storedOff）—— **只能作为提示，绝不能拒绝**
//
// 为什么区分：记录说的是「那个同步时刻」的状态。Qoder 会在额度刷新时
// 把模型放回来，所以几小时前的记录可能已经过时。拿过时记录拒绝请求，
// 会把一个本来能用的模型判成不可用。
//
// 上游注释原话：
//
//	"Never authorizes a refusal. It is a statement about the moment that sync
//	 ran, and Qoder turns a model back on when its credits refresh."

const (
	// catalogMaxOff 是下线列表的长度上限。
	catalogMaxOff = 512
	// offField 是账号记录里存下线列表的字段名。
	offField = "disabledModels"
	// offObservedField 是记录观测时间的字段名。
	offObservedField = "disabledModelsObservedAt"
)

// statedOff 判断一个目录条目是否明确标为下线。
//
// 兼容两种写法（照抄上游）：
//   - enable: false（布尔）
//   - enable: 0（数字）
func statedOff(entry map[string]any) bool {
	if entry == nil {
		return false
	}
	switch v := entry["enable"].(type) {
	case bool:
		return !v
	case float64:
		return v == 0
	}
	return false
}

// statedOffKeys 把「下线条目数组」转成 key 集合。
//
// 条目可能是 {"key":"...","name":"..."} 对象，也可能是裸字符串。
func statedOffKeys(off []any) map[string]bool {
	out := map[string]bool{}
	for _, item := range off {
		if len(out) >= catalogMaxOff {
			break
		}
		var raw any
		if m, ok := item.(map[string]any); ok {
			raw = m["key"]
		} else {
			raw = item
		}
		k := modelKeyOf(raw)
		if k != "" {
			out[k] = true
		}
	}
	return out
}

// modelKeyOf 把值转成模型 key。
func modelKeyOf(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		// 数字形式的 key 少见，但上游也接受
		return strings.TrimSpace(itoaFloat(x))
	}
	return ""
}

// StoredOffKeys 返回账号记录里保存的下线 key 集合。
//
// **这是提示，不是拒绝依据。**
func StoredOffKeys(account map[string]any) map[string]bool {
	if account == nil {
		return map[string]bool{}
	}
	arr, ok := account[offField].([]any)
	if !ok {
		return map[string]bool{}
	}
	return statedOffKeys(arr)
}

// StoredOff 判断账号记录的上次同步是否标这个模型为下线。
//
// **只能用于面板展示，绝不能据此拒绝请求。**
func StoredOff(account map[string]any, model string) bool {
	wanted := ModelKey(model)
	if wanted == "" {
		return false
	}
	return StoredOffKeys(account)[wanted]
}

// OffObservedAt 返回记录里下线列表的观测时间（毫秒）。0 表示未知。
func OffObservedAt(account map[string]any) int64 {
	if account == nil {
		return 0
	}
	v, ok := account[offObservedField].(float64)
	if !ok || v <= 0 {
		return 0
	}
	return int64(v)
}

// RememberOff 把刚读到的下线列表写进账号记录。
//
// 覆盖旧值（最后一次读到的才是判断依据），空列表会清空字段而不是留旧值。
func RememberOff(account map[string]any, disabled []any) {
	if account == nil {
		return
	}
	// 过滤掉 Qoder 客户端自己路由的 key 和无效 key
	cleaned := make([]any, 0, len(disabled))
	for _, item := range disabled {
		if len(cleaned) >= catalogMaxOff {
			break
		}
		var k, name string
		if m, ok := item.(map[string]any); ok {
			k = modelKeyOf(m["key"])
			if n, ok := m["name"].(string); ok {
				name = n
			}
		} else {
			k = modelKeyOf(item)
		}
		if k == "" || isAppRoutedKey(k) {
			continue
		}
		entry := map[string]any{"key": k}
		if name != "" {
			entry["name"] = name
		}
		cleaned = append(cleaned, entry)
	}

	if len(cleaned) == 0 {
		delete(account, offField)
		delete(account, offObservedField)
		return
	}
	account[offField] = cleaned
	account[offObservedField] = float64(time.Now().UnixMilli())
}

// isAppRoutedKey 判断是否是 Qoder 客户端自己路由的 key。
//
// "auto" / "default" 不是真实模型，不该进下线列表。
func isAppRoutedKey(key string) bool {
	lower := strings.ToLower(key)
	return lower == "auto" || lower == "default"
}

// DisabledEntries 从一份目录列表里提取下线条目。
//
// listing 的 models 数组里，enable=false 或 enable=0 的条目就是下线的。
func DisabledEntries(listing map[string]any) []any {
	if listing == nil {
		return nil
	}
	models, ok := listing["models"].([]any)
	if !ok {
		return nil
	}
	var out []any
	for _, item := range models {
		entry, ok := item.(map[string]any)
		if !ok || !statedOff(entry) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// itoaFloat 把浮点转成字符串（整数形态不带小数点）。
func itoaFloat(f float64) string {
	if f == float64(int64(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}
