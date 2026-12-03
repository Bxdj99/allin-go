package doubaowork

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ProviderID 是供应商标识。
const ProviderID = "doubao-work"

// Account 是一个豆包工作账号（网页版 cookie）。
type Account struct {
	// Cookie 是完整 cookie 串（登录后从浏览器导出）。
	Cookie string
	// BotID 是上游 bot 标识，空则用 FallbackBot。
	BotID string
	// BaseURL 覆盖默认站点（测试用）。
	BaseURL string
}

// origin 返回实际使用的站点。
func (a *Account) origin() string {
	if a != nil && strings.TrimSpace(a.BaseURL) != "" {
		return strings.TrimRight(a.BaseURL, "/")
	}
	return Base
}

// BuildURL 拼出接口地址。
func BuildURL(acct *Account, path string) string {
	return acct.origin() + path
}

// standardHeaders 是上游要求的请求头。
func standardHeaders(acct *Account, accept string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", UA)
	h.Set("Accept", accept)
	h.Set("Accept-Language", "zh-CN,zh;q=0.9")
	h.Set("Origin", acct.origin())
	h.Set("Referer", acct.origin()+"/chat/")
	if acct != nil && acct.Cookie != "" {
		h.Set("Cookie", acct.Cookie)
	}
	return h
}

// Chat 发一次聊天请求，返回上游响应体（SSE 流）。
//
// 调用方负责关闭返回的 ReadCloser。
func Chat(ctx context.Context, acct *Account, p *Prepared, modelKey string, effortLevel int) (io.ReadCloser, error) {
	body, err := BuildUpstreamBody(acct.BotID, p, modelKey, effortLevel)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()

	url := BuildURL(acct, ChatPath)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, vs := range standardHeaders(acct, "text/event-stream") {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 180 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("豆包请求失败: %w", err)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !strings.Contains(ct, "text/event-stream") {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, mapUpstreamError(resp.StatusCode, raw)
	}
	return resp.Body, nil
}

// mapUpstreamError 把上游错误转成可读信息。
func mapUpstreamError(status int, raw []byte) error {
	var obj map[string]any
	_ = json.Unmarshal(raw, &obj)
	msg := ""
	if obj != nil {
		if m, ok := obj["message"].(string); ok {
			msg = m
		} else if m, ok := obj["msg"].(string); ok {
			msg = m
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300]
		}
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}

	// 验证码拦截要给明确指引：这是唯一必须人工处理的失败。
	low := strings.ToLower(msg)
	if strings.Contains(low, "captcha") || strings.Contains(low, "verify") ||
		strings.Contains(msg, "验证") {
		return fmt.Errorf("豆包要求人工验证：请打开 %s 手动发一句话过掉验证后再试（%s）", LoginURL, msg)
	}
	return fmt.Errorf("豆包上游 %d: %s", status, msg)
}
