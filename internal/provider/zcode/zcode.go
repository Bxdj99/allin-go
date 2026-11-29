// Package zcode 封装智谱 ZCode（zcode.z.ai）的登录、额度与 gift 领取。
//
// 移植自上游 All-in 的 ZCodeAuth / ZCodeGiftControl / ZCodeGift。
//
// 三个关键事实（上游注释里反复强调，代码里也处处体现）：
//
//  1. **API Key 花不到 gift**。gift（夜间赠送 / Start Plan / Trust Build）挂在
//     ZCode 自己的 session JWT 上，走 zcode.z.ai 的 /api/v1/zcode-plan/...，
//     不是 api.z.ai 的 /api/anthropic。所以「key 有值但调用 1113」= 额度在 gift 里。
//
//  2. **app_version 不能省**。登录换 Key、取余额、领取、能力同步都要带 3.17.2。
//     上游实测：marketing feed 对更老版本返回空；/billing/claim 在 3.16.3 的
//     header 下让六个账号全返 1004，换 3.17.2 后其中四个领取成功。
//
//  3. **领取前必须查验证码开关**。client/configs 说开着、或者读不懂，
//     一个请求都不发 —— 没有 App 的 captcha 证明，发出去只会换 3007。
//     读不懂是 unknown，不是「不用校验」。
package zcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// ProviderID 是配置里的供应商 id。
	ProviderID = "zcode"

	// ZCode 是主站，登录与 gift 都走它。
	ZCode = "https://zcode.z.ai"
	// ZAIApi 是 Z.ai 的业务 API 根。
	ZAIApi = "https://api.z.ai"
	// BigModelApi 是 BigModel 的业务 API 根。
	BigModelApi = "https://bigmodel.cn"

	// AppVersion 是向 ZCode 自称的客户端版本。
	//
	// 必须跟上游一致，不能自行挑版本：上游实测 marketing feed 对更老版本返回空，
	// billing/claim 在 3.16.3 下全返 1004（not eligible），换 3.17.2 才成功。
	AppVersion = "3.17.2"
)

// UA 是 ZCode 请求的统一 User-Agent。
var UA = "ZCode/" + AppVersion

// HTTPClient 是包内共用的客户端。
//
// Transport 由 provider 包在 init 里统一注入（带内置 CA 的那份）：
// 静态二进制在 Android 上找不到系统根证书，用默认 Transport 会全员 x509 失败。
var HTTPClient = &http.Client{Timeout: 30 * time.Second}

// 错误值。
var (
	// ErrPending 表示登录还在等用户在浏览器里授权。
	ErrPending = errors.New("zcode: 等待浏览器授权")
	// ErrNoProject 表示账号没有可用于创建 API Key 的项目。
	ErrNoProject = errors.New("zcode: 账号没有可用的项目")
	// ErrCaptcha 表示领取需要 App 端验证码。
	ErrCaptcha = errors.New("zcode: 领取需要 ZCode 客户端的验证码")
	// ErrUnknown 表示结果不确定，当天不能重放。
	ErrUnknown = errors.New("zcode: 结果未确认")
)

// Account 是一个 ZCode 账号的凭据。
type Account struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	// Site 是 zai 或 bigmodel。
	Site string `json:"site,omitempty"`
	// Key 是 <id>.<secret> 形式的 API Key，可为空（无编码套餐时）。
	Key string `json:"key,omitempty"`
	// JWT 是 ZCode session token，只有它能花 gift / Start Plan 额度。
	JWT string `json:"jwt,omitempty"`
	// Device 是 X-Device-Mid，gift 请求必须与登录时一致。
	Device string `json:"device,omitempty"`
	// Plan 是套餐名，可空。
	Plan string `json:"plan,omitempty"`
	// Base 是编码套餐的 Anthropic base。
	Base string `json:"base,omitempty"`
	// AddedAt 入池时间（毫秒）。
	AddedAt int64 `json:"addedAt,omitempty"`
}

// Bearer 返回 gift 请求用的 Authorization 值。
func (a *Account) Bearer() string {
	if a == nil {
		return ""
	}
	j := strings.TrimSpace(a.JWT)
	if j == "" {
		return ""
	}
	if strings.HasPrefix(j, "Bearer ") {
		return j
	}
	return "Bearer " + j
}

// apiRoot 返回业务 API 根。
func (a *Account) apiRoot() string {
	if a != nil && a.Site == "bigmodel" {
		return BigModelApi
	}
	return ZAIApi
}

// baseURL 返回编码套餐的 Anthropic base。
func (a *Account) baseURL() string {
	if a != nil && a.Site == "bigmodel" {
		return "https://open.bigmodel.cn/api/coding/paas/v4"
	}
	return "https://api.z.ai/api/coding/paas/v4"
}

// ---------------------------------------------------------------------------
// HTTP 基础
// ---------------------------------------------------------------------------

// doCall 发一个 ZCode 请求，返回整包 {code,msg,data}。
//
// 对齐上游 callEnvelope：
//   - 固定带 Content-Type / Accept / User-Agent
//   - 只有打 zcode.z.ai 时才带 X-Device-Mid
//   - extra 是额外头（marketing 通道的版本/平台/语言头）
func doCall(ctx context.Context, method, rawURL, auth string, body any, device string, extra map[string]string) (map[string]any, error) {
	var rdr io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UA)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	// 只有打 zcode.z.ai 时才带设备号
	if strings.HasPrefix(rawURL, ZCode+"/") {
		d := device
		if d == "" {
			d = newUUID()
		}
		req.Header.Set("X-Device-Mid", d)
	}
	for k, v := range extra {
		if k != "" && v != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("zcode: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("zcode: HTTP %d", resp.StatusCode)
	}
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("zcode: 响应不是 JSON: %w", err)
	}
	return env, nil
}

// doData 发请求并只取 data 对象。
func doData(ctx context.Context, method, rawURL, auth string, body any, device string, extra map[string]string) (map[string]any, error) {
	env, err := doCall(ctx, method, rawURL, auth, body, device, extra)
	if err != nil {
		return nil, err
	}
	if d, ok := env["data"].(map[string]any); ok {
		return d, nil
	}
	return map[string]any{}, nil
}

// newUUID 生成一个 UUID v4 形式的字符串。
func newUUID() string {
	var b [16]byte
	seed := time.Now().UnixNano()
	for i := range b {
		b[i] = byte(seed >> uint((i%8)*8))
		seed = seed*6364136223846793005 + 1442695040888963407
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

// str 取字符串字段。
func str(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// num 取数值字段（兼容字符串形式的数字）。
func num(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		var f float64
		if _, err := fmt.Sscanf(strings.TrimSpace(v), "%f", &f); err == nil {
			return f, true
		}
	}
	return 0, false
}

// escape 是 url.PathEscape 的别名，方便阅读。
func escape(s string) string { return url.PathEscape(s) }
