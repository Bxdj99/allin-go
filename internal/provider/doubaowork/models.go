package doubaowork

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// 豆包工作模型目录。
//
// 模型不在独立接口里，而是夹在 /alice/user/launch 的返回中：
//
//	data.modeSelectData.menuConfV2.mode_list.item_list[]
//	  └─ 找到 default_conversation_mode == "office" 的那个 mode
//	       └─ model_list.item_list[]  ← 每个元素就是一个模型
//
// 每个模型的关键字段是 key（模型标识，请求时用）与 name（展示名）。
// 之前完全没实现这条同步，所以面板永远显示「0 个模型」，
// 用户以为豆包用不了。

// FetchModels 拉豆包的模型目录。
func FetchModels(ctx context.Context, acct *Account) ([]string, error) {
	if acct == nil || acct.Cookie == "" {
		return nil, fmt.Errorf("豆包账号缺少 Cookie")
	}
	raw, err := apiJSON(ctx, acct, "/alice/user/launch", []byte("{}"))
	if err != nil {
		return nil, err
	}
	var launch map[string]any
	if err := json.Unmarshal(raw, &launch); err != nil {
		return nil, fmt.Errorf("launch 返回格式无效: %w", err)
	}

	// 实测（2026-12-03）：model_list 直接在 launch 顶层，不在 menuConfV2 里。
	// 上游 Java 版读的是 modeSelectData.menuConfV2.mode_list，
	// 但网页版 /alice/user/launch 返回的形态不一样 —— 以上面的实测为准。
	if top, ok := launch["model_list"].([]any); ok && len(top) > 0 {
		out := make([]string, 0, len(top))
		seen := map[string]bool{}
		for _, raw := range top {
			it, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id := strings.TrimSpace(strOr(it["model_name"], ""))
			if id == "" {
				id = strings.TrimSpace(strOr(it["key"], ""))
			}
			if id == "" {
				id = strings.TrimSpace(strOr(it["name"], ""))
			}
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
		if len(out) > 0 {
			return out, nil
		}
	}

	// 兜底：老结构（modeSelectData.menuConfV2.mode_list）
	conf := dig(launch, "data", "modeSelectData", "menuConfV2")
	if conf == nil {
		conf = dig(launch, "modeSelectData", "menuConfV2")
	}
	if conf == nil {
		conf = dig(launch, "menuConfV2")
	}
	if conf == nil {
		return nil, fmt.Errorf("launch 里既没有 model_list 也没有 menuConfV2（豆包目录结构变了）")
	}
	modeList, _ := conf["mode_list"].(map[string]any)
	if modeList == nil {
		return nil, fmt.Errorf("menuConfV2 里没有 mode_list")
	}
	modes, _ := modeList["item_list"].([]any)

	// 优先取 office 模式（工作模式），没有就取第一个有模型的
	var chosen map[string]any
	for _, rawMode := range modes {
		m, ok := rawMode.(map[string]any)
		if !ok {
			continue
		}
		if m["default_conversation_mode"] == "office" {
			if ml := modelItems(m); len(ml) > 0 {
				chosen = m
				break
			}
		}
	}
	if chosen == nil {
		for _, rawMode := range modes {
			m, ok := rawMode.(map[string]any)
			if !ok {
				continue
			}
			if ml := modelItems(m); len(ml) > 0 {
				chosen = m
				break
			}
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("没有找到可用的模型列表")
	}

	items := modelItems(chosen)
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, it := range items {
		// 模型标识优先用 key，其次 model_name，最后 name
		id := strings.TrimSpace(strOr(it["key"], ""))
		if id == "" {
			id = strings.TrimSpace(strOr(it["model_name"], ""))
		}
		if id == "" {
			id = strings.TrimSpace(strOr(it["name"], ""))
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("模型列表为空")
	}
	return out, nil
}

// modelItems 取一个 mode 下的 model_list.item_list。
func modelItems(mode map[string]any) []map[string]any {
	ml, _ := mode["model_list"].(map[string]any)
	if ml == nil {
		return nil
	}
	arr, _ := ml["item_list"].([]any)
	out := make([]map[string]any, 0, len(arr))
	for _, raw := range arr {
		if it, ok := raw.(map[string]any); ok {
			out = append(out, it)
		}
	}
	return out
}

// dig 按路径逐层取 map。
func dig(m map[string]any, path ...string) map[string]any {
	cur := m
	for _, k := range path {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur
}
