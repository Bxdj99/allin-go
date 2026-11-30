package gateway

import "strings"

// 供应商 ID 的别名归一化。
//
// 移植自上游 AccountTransferCodec.canonicalProvider。
//
// 为什么需要：从别的插件导出的账号文件里，供应商 ID 写法五花八门：
//
//	plugin:qoder
//	@magpie-community/opencode-qoder-auth
//	opencode-trae-cn-auth#some-slot
//	qoder-cn
//	chatgpt
//
// 不归一化就认不出这些是哪个供应商，导入直接失败。
//
// 归一化步骤（照抄上游顺序）：
//  1. 小写、去空白
//  2. 截掉 `#` 及之后（slot 后缀）
//  3. 剥前缀：`plugin:` / `@magpie-community/` / `opencode-`
//  4. 剥后缀：`-auth`
//  5. 按别名表映射
//  6. 不在白名单里的返回空串

// transferProviders 是账号传输支持的供应商白名单。
var transferProviders = map[string]bool{
	"zcode": true, "workbuddy": true, "workbuddy-ai": true, "trae-cn": true,
	"catpaw": true, "deepseek_web": true, "raccoon": true, "loomy": true,
	"deepseek": true, "siliconflow": true, "openai": true, "anthropic": true,
	"openrouter": true, "tencent": true, "qoder_cn": true, "cline": true,
	"codex": true, "antigravity": true, "github-copilot": true, "minimax-code": true,
}

// providerAliases 是别名到标准 ID 的映射。
var providerAliases = map[string]string{
	"qoder":          "qoder_cn",
	"qoder-cn":       "qoder_cn",
	"trae":           "trae-cn",
	"trae_cn":        "trae-cn",
	"copilot":        "github-copilot",
	"github_copilot": "github-copilot",
	"minimax":        "minimax-code",
	"minimax_code":   "minimax-code",
	"deepseek-web":   "deepseek_web",
	"workbuddy-cn":   "workbuddy",
	"workbuddy_cn":   "workbuddy",
	"raccoon-code":   "raccoon",
	"chatgpt":        "codex",
}

// CanonicalProviderID 把任意写法的供应商 ID 归一成标准 ID。
//
// 返回空串表示「不在支持的清单里」。
func CanonicalProviderID(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return ""
	}
	// 截掉 slot 后缀
	if i := strings.IndexByte(p, '#'); i >= 0 {
		p = p[:i]
	}
	// 剥前缀：可能要剥多层（如 @magpie-community/plugin:xxx）
	for {
		before := p
		p = strings.TrimPrefix(p, "plugin:")
		p = strings.TrimPrefix(p, "@magpie-community/")
		p = strings.TrimPrefix(p, "opencode-")
		if p == before {
			break
		}
	}
	// 剥后缀
	p = strings.TrimSuffix(p, "-auth")

	// 别名映射
	if std, ok := providerAliases[p]; ok {
		return std
	}
	// 白名单
	if transferProviders[p] {
		return p
	}
	return ""
}

// IsTransferableProvider 判断这个供应商是否支持账号传输。
func IsTransferableProvider(raw string) bool {
	return CanonicalProviderID(raw) != ""
}
