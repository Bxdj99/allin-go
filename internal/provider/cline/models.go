package cline

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Cline 的模型目录。
//
// Cline 走 WorkOS 设备码登录，没有独立的「模型列表」接口；
// 可用模型在 /api/v1/users/me 的返回里（与额度查询同一处）。
// 之前没实现同步，面板显示 0 个模型，用户以为这家用不了。

// MeURL 是用户信息接口（含可用模型）。
const MeURL = "https://api.cline.bot/api/v1/users/me"

// FetchModels 拉 Cline 的可用模型列表。
func FetchModels(ctx context.Context, acc *Account) ([]string, error) {
	if acc == nil || strings.TrimSpace(acc.Access) == "" {
		return nil, fmt.Errorf("cline 账号缺少 access token")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, MeURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+acc.Access)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "allin-gateway")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cline 拉用户信息失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cline 用户信息 HTTP %d", resp.StatusCode)
	}

	var doc map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("cline 用户信息格式无效: %w", err)
	}

	// 模型可能在几个位置，逐个试
	candidates := [][]any{}
	for _, path := range [][]string{
		{"data", "models"},
		{"models"},
		{"data", "availableModels"},
		{"availableModels"},
		{"data", "plan", "models"},
	} {
		if arr := digArr(doc, path...); arr != nil {
			candidates = append(candidates, arr)
		}
	}

	out := make([]string, 0, 16)
	seen := map[string]bool{}
	for _, arr := range candidates {
		for _, raw := range arr {
			id := ""
			switch v := raw.(type) {
			case string:
				id = strings.TrimSpace(v)
			case map[string]any:
				for _, k := range []string{"id", "model", "name", "slug"} {
					if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
						id = strings.TrimSpace(s)
						break
					}
				}
			}
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
		if len(out) > 0 {
			break
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("cline 返回里没有找到模型列表（接口结构可能变了）")
	}
	return out, nil
}

// digArr 按路径逐层取数组。
func digArr(m map[string]any, path ...string) []any {
	cur := m
	for i, k := range path {
		v, ok := cur[k]
		if !ok {
			return nil
		}
		if i == len(path)-1 {
			arr, _ := v.([]any)
			return arr
		}
		next, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return nil
}
