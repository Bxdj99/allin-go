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
	// UID 是豆包用户 id（冷却键用，稳定）。
	UID string
	// Country 是账号国家（登录时从 launch 拿），空则不带 region 参数。
	Country string
	// CampaignGroup 是签到活动的分组码（登录时从 launch 的
	// ug_campaign_info.campaign_group_code 拿）。空表示没有签到活动。
	CampaignGroup string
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
//
// 两个容易漏但必须有的（2026-12-03 实测）：
//
//	Agw-Js-Conv: str   —— 豆包网关的转换标记，缺了 /alice/* 一律回
//	                       710010702 系统错误或 common invalid param，
//	                       看起来像「参数不对」，其实是缺头。
//	Accept-Encoding     —— 普通请求用 gzip（响应要自己解压），
//	                       流式必须 identity（否则整条回答攒完才 flush）。
func standardHeaders(acct *Account, accept string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", UA)
	h.Set("Accept", accept)
	h.Set("Accept-Language", "zh-CN,zh;q=0.9")
	h.Set("Agw-Js-Conv", "str")
	h.Set("Origin", acct.origin())
	h.Set("Referer", acct.origin()+"/")
	// 只对流式设 identity；普通请求不设，交给 Go 自动加 gzip 并自动解压。
	//
	// 踩过的坑：手动 Set("Accept-Encoding","gzip") 会让 Go 认为「调用方自己管解压」，
	// 于是它不再自动解压，返回的是一堆二进制 —— 表现为「解析失败」，
	// 看起来像上游返回了脏数据，其实是自己把解压关掉了。
	if accept == "text/event-stream" {
		h.Set("Accept-Encoding", "identity")
	}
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

	// 必须用 buildURL（带公共查询参数），不能用 BuildURL（只拼 origin+path）。
	// 少了那些参数，豆包会把请求当成「普通页面访问」，返回一整个 SSR HTML 页面
	// 而不是 SSE 事件流 —— 表现为 HTTP 200 但内容是一坨 HTML，
	// 客户端解析时直接崩，看起来像「假成功」。
	url := buildURL(acct, ChatPath, nil)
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

	client := HTTPClient
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("豆包请求失败: %w", err)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !strings.Contains(ct, "text/event-stream") {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		// 拿到 HTML 说明请求被当成「页面访问」处理了（缺公共查询参数、
		// 或 Cookie 已失效被重定向到登录页）。必须明确报出来，
		// 不能把 HTML 当正常响应透传给客户端 —— 那会让客户端解析崩溃，
		// 而用户只看到「假成功」。
		if strings.Contains(ct, "text/html") || strings.HasPrefix(strings.TrimSpace(string(raw)), "<!DOCTYPE") {
			return nil, fmt.Errorf("豆包返回了网页而不是事件流（Cookie 可能已失效，或请求被当成页面访问）")
		}
		err := mapUpstreamError(resp.StatusCode, raw)
		// 滑块验证要打冷却，否则客户端重试只会越试越重。
		if ce, ok := err.(*CaptchaError); ok {
			MarkCaptcha(captchaKey(acct))
			_ = ce
		}
		return nil, err
	}
	return resp.Body, nil
}

// mapUpstreamError 把上游错误转成可读信息。
//
// 最先判滑块验证：豆包把 710022004 的 error_msg 写成 "rate limited"，
// 但实际是风控滑块。按「限流」理解会一直重试，越试风控越重。
func mapUpstreamError(status int, raw []byte) error {
	if ce := DetectCaptcha(string(raw)); ce != nil {
		return ce
	}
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
