package gateway

import (
	"strings"

	"allin/internal/config"
)

// 供应商保存时的安全检查接线。
//
// 背景（2026-11-30 审计发现）：custom_provider.go 里那套防路径穿越、
// 防 header 注入、防 userinfo 写凭据的校验**一行都没被调用** ——
// handleProviderWrite 直接 `p.BaseURL = in.BaseURL` 就存盘了。
// 等于上游有的防护我们写了却没生效。
//
// 这里补上接线，并分成两层：
//
//	SanitizeProviderEndpoint —— 所有供应商保存时都跑（最小安全底线）
//	ValidateCustomProvider   —— 新建/编辑自定义供应商时跑（完整规则）
//
// 为什么不在所有供应商上强制 ValidateCustomProvider：它的 ID 规则要求
// `custom-` 前缀，而内置供应商（workbuddy / trae-cn ...）和用户早先
// 建的非前缀自定义供应商都会被误拒。安全底线用第一层保证，语义完整性
// 用第二层保证。

// SanitizeProviderEndpoint 对所有供应商做最小安全校验与规范化。
//
// 校验项（都是真实攻击面，不是理论风险）：
//   - 地址不能含 userinfo（会把 Key 写进 URL 进日志）
//   - 地址不能含 query / fragment
//   - 地址不能含路径穿越
//   - 请求头不能覆盖传输层头（Host / Content-Length / Transfer-Encoding …）
//   - 请求头不能覆盖网关安全头（X-All-In-* / Access-Control-*）
//   - 请求头值必须是单行 ASCII（CR/LF 会被 trim 掉变成 header 注入）
//
// baseURL 为空表示「不改」，直接跳过。headers 为 nil 表示「不改」。
func SanitizeProviderEndpoint(p *config.Provider) error {
	if p == nil {
		return customError("供应商为空")
	}

	if strings.TrimSpace(p.BaseURL) != "" {
		base, err := NormalizeCustomBaseURL(p.BaseURL)
		if err != nil {
			return err
		}
		p.BaseURL = base
	}

	if p.Headers != nil {
		// authMode 为空时按 "auto" 处理：不放开认证类头，
		// 但也不因为已有配置里带了 Authorization 就整条拒掉 ——
		// 已有配置是历史遗留，拒绝会让用户没法编辑其它字段。
		mode := strings.TrimSpace(p.AuthMode)
		if mode == "" {
			mode = "auto"
		}
		headers, err := NormalizeCustomHeaders(p.Headers, mode)
		if err != nil {
			return err
		}
		p.Headers = headers
	}

	return nil
}

// IsCustomProviderPayload 判断这次保存请求是否在声明「我要建自定义供应商」。
//
// 判定依据（任一命中即是）：显式 type=custom-api、显式 custom=true、
// ID 以 custom- 开头、或者填了自定义供应商才有的字段。
func IsCustomProviderPayload(p *config.Provider) bool {
	if p == nil {
		return false
	}
	if p.Type == CustomProviderType || p.Custom {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(p.ID)), "custom-") {
		return true
	}
	if strings.TrimSpace(p.Protocol) != "" || strings.TrimSpace(p.AuthMode) != "" ||
		len(p.Headers) > 0 || len(p.Keys) > 0 {
		return true
	}
	return false
}
