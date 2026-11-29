package gateway

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"allin/internal/config"
)

// 自定义供应商（用户自己的中转站）的校验。
//
// 移植自上游 CustomProvider.java。
//
// 这类供应商是用户手填的地址 + Key，所以校验必须严格：
// 地址可以被填成任意东西，Key 会被发出去，请求头也会被发出去。
//
// 安全边界（照抄上游，每一条都是必要的）：
//
//  1. **地址只接受 HTTP(S) 根地址**：拒绝 userinfo（会把凭据写进 URL）、
//     拒绝 query/fragment、拒绝路径穿越（`/../`、`/./`）。
//     末尾的 `/chat/completions` 之类会自动剥掉，规范成根地址。
//
//  2. **请求头白名单**：禁止自定义传输层头（Host、Content-Length、
//     Transfer-Encoding 等）和网关安全头（X-All-In-*、Access-Control-*）。
//     否则用户可以覆盖掉网关自己的安全策略。
//
//  3. **头值必须是单行 ASCII**：在 trim **之前**校验 ——
//     粘贴进来的 CR/LF 绝不能被 trim 掉后当成合法头（header 注入）。
//
//  4. **认证头必须在「仅自定义请求头」模式下才允许**：
//     否则用户可能用 Authorization 覆盖掉账号凭据。

// ErrInvalidCustomProvider 表示自定义供应商配置不合法。
var ErrInvalidCustomProvider = errors.New("自定义供应商配置不合法")

// CustomProviderType 是自定义供应商的类型标识。
const CustomProviderType = "custom-api"

func customError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidCustomProvider, fmt.Sprintf(format, args...))
}

// 自定义供应商的 ID 格式。
var customIDRe = regexp.MustCompile(`^custom-[a-z0-9][a-z0-9-]{0,55}$`)

// 请求头名称格式（RFC 7230 token）。
var headerNameRe = regexp.MustCompile(`^[!#$%&'*+.^_\x60|~0-9A-Za-z-]+$`)

// 禁止自定义的传输层与安全相关头。
var forbiddenHeaders = map[string]bool{
	"host": true, "connection": true, "content-length": true,
	"content-type": true, "content-encoding": true, "accept-encoding": true,
	"transfer-encoding": true, "te": true, "trailer": true,
	"upgrade": true, "keep-alive": true, "expect": true,
}

// 认证类头：只在 authMode=headers 时允许。
var authHeaders = map[string]bool{
	"authorization": true, "x-api-key": true, "api-key": true,
	"x-goog-api-key": true, "cookie": true,
}

// IsCustomProvider 判断一个供应商是否是自定义类型。
func IsCustomProvider(p *config.Provider) bool {
	if p == nil {
		return false
	}
	return p.Type == CustomProviderType
}

// NormalizeCustomBaseURL 校验并规范化自定义供应商的 API 地址。
//
// 返回规范化后的根地址（不含末尾斜杠、不含端点路径）。
func NormalizeCustomBaseURL(raw string) (string, error) {
	if raw == "" || len(raw) > 2048 {
		return "", customError("API 地址为空或过长")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", customError("API 地址格式错误")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", customError("API 地址必须是 HTTP(S)")
	}
	if u.User != nil {
		return "", customError("API 地址不能含凭据")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", customError("API 地址不能含查询参数或片段")
	}
	if u.Host == "" {
		return "", customError("API 地址缺少主机名")
	}
	if p := u.Port(); p != "" {
		var n int
		if _, err := fmt.Sscanf(p, "%d", &n); err != nil || n <= 0 || n > 65535 {
			return "", customError("API 地址端口非法")
		}
	}

	path := u.EscapedPath()
	// 剥掉末尾斜杠
	for strings.HasSuffix(path, "/") {
		path = path[:len(path)-1]
	}
	// 剥掉常见的端点后缀，规范成根地址
	for _, suffix := range []string{"/chat/completions", "/responses", "/messages", "/models"} {
		if strings.HasSuffix(path, suffix) {
			path = path[:len(path)-len(suffix)]
			break
		}
	}
	if path == "" {
		path = "/v1"
	}
	// 路径穿越
	if strings.Contains(path, "/../") || strings.HasSuffix(path, "/..") || strings.Contains(path, "/./") {
		return "", customError("API 地址不能含路径穿越")
	}
	return scheme + "://" + u.Host + path, nil
}

// NormalizeCustomHeaders 校验自定义请求头。
//
// authMode 为 "headers" 时允许认证类头，否则拒绝。
func NormalizeCustomHeaders(raw map[string]string, authMode string) (map[string]string, error) {
	if len(raw) > 32 {
		return nil, customError("请求头最多 32 个")
	}
	out := make(map[string]string, len(raw))
	seen := map[string]bool{}
	size := 0

	for original, v := range raw {
		name := strings.TrimSpace(original)
		lower := strings.ToLower(name)

		// 名称必须是纯 ASCII 可打印字符
		for i := 0; i < len(original); i++ {
			c := original[i]
			if c < 32 || c > 126 {
				return nil, customError("请求头名称不能含控制字符或非 ASCII")
			}
		}
		if len(name) > 128 || !headerNameRe.MatchString(name) {
			return nil, customError("请求头名称非法: %s", name)
		}
		// 大小写不重复
		if seen[lower] {
			return nil, customError("请求头名称重复（大小写不敏感）: %s", name)
		}
		seen[lower] = true

		// 禁止的传输/安全头
		if forbiddenHeaders[lower] ||
			strings.HasPrefix(lower, "proxy-") ||
			strings.HasPrefix(lower, "sec-") ||
			strings.HasPrefix(lower, "x-all-in-") ||
			strings.HasPrefix(lower, "access-control-") {
			return nil, customError("不可自定义传输或网关安全请求头: %s", name)
		}

		// 关键：在 trim **之前**校验值 ——
		// 粘贴进来的 CR/LF 绝不能被 trim 掉后当成合法头
		for i := 0; i < len(v); i++ {
			c := v[i]
			if c < 32 || c > 126 {
				return nil, customError("请求头值只允许单行 ASCII（JSON 请压成一行）: %s", name)
			}
		}
		value := strings.TrimSpace(v)
		if len(value) > 4096 {
			return nil, customError("请求头值过长: %s", name)
		}
		size += len(name) + len(value)
		if size > 16384 {
			return nil, customError("请求头总大小超限")
		}
		// 认证头只在 headers 模式允许
		if authMode != "headers" && authHeaders[lower] {
			return nil, customError("认证请求头请选择「仅自定义请求头」模式: %s", name)
		}
		out[name] = value
	}
	return out, nil
}

// ValidateCustomProvider 校验并规范化一个自定义供应商配置。
//
// 返回规范化后的配置（不修改入参）。
func ValidateCustomProvider(p *config.Provider) (*config.Provider, error) {
	if p == nil {
		return nil, customError("供应商为空")
	}
	cp := *p

	// ID 格式
	if !customIDRe.MatchString(strings.TrimSpace(cp.ID)) {
		return nil, customError("自定义 ID 须以 custom- 开头，使用小写字母、数字或连字符")
	}
	// 名称
	name := strings.TrimSpace(cp.Name)
	if name == "" || len(name) > 80 {
		return nil, customError("供应商名称须为 1—80 字符")
	}
	cp.Name = name

	// 协议
	switch cp.Protocol {
	case "openai", "responses", "anthropic":
	default:
		return nil, customError("不支持的上游协议: %s", cp.Protocol)
	}

	// 认证方式
	switch cp.AuthMode {
	case "auto", "headers", "none":
	default:
		return nil, customError("不支持的认证方式: %s", cp.AuthMode)
	}

	// 地址
	base, err := NormalizeCustomBaseURL(cp.BaseURL)
	if err != nil {
		return nil, err
	}
	cp.BaseURL = base

	// 请求头
	headers, err := NormalizeCustomHeaders(cp.Headers, cp.AuthMode)
	if err != nil {
		return nil, err
	}
	cp.Headers = headers

	// API Key 列表
	if len(cp.Keys) > 32 {
		return nil, customError("最多 32 把 API Key")
	}
	for i, k := range cp.Keys {
		if len(k) > 16384 {
			return nil, customError("API Key 过长")
		}
		for j := 0; j < len(k); j++ {
			c := k[j]
			if c < 32 || c > 126 {
				return nil, customError("API Key 格式无效")
			}
		}
		cp.Keys[i] = strings.TrimSpace(k)
	}

	// 模型列表：去重 + 格式校验
	if len(cp.Models) > 2000 {
		return nil, customError("模型最多 2000 个")
	}
	cleaned := make([]string, 0, len(cp.Models))
	seenModel := map[string]bool{}
	for _, m := range cp.Models {
		m = strings.TrimSpace(m)
		if m == "" || len(m) > 256 || strings.HasPrefix(m, "/") ||
			strings.Contains(m, "?") || strings.Contains(m, "#") {
			return nil, customError("模型 ID 无效: %q", m)
		}
		for i := 0; i < len(m); i++ {
			if m[i] <= 32 || m[i] == 127 {
				return nil, customError("模型 ID 不可含空白或控制字符: %q", m)
			}
		}
		if !seenModel[m] {
			seenModel[m] = true
			cleaned = append(cleaned, m)
		}
	}
	cp.Models = cleaned

	// 模型别名
	if len(cp.ModelAliases) > 4000 {
		return nil, customError("模型别名格式无效")
	}
	for m, alias := range cp.ModelAliases {
		if m == "" || len(m) > 256 || alias == "" || len(alias) > 320 {
			return nil, customError("模型别名无效")
		}
		for i := 0; i < len(alias); i++ {
			if alias[i] <= 32 || alias[i] == 127 {
				return nil, customError("模型别名不可含空白或控制字符")
			}
		}
	}

	cp.Type = CustomProviderType
	return &cp, nil
}
