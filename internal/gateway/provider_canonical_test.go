package gateway

import "testing"

// 各种插件写法都要归一。
func TestCanonicalProviderID(t *testing.T) {
	cases := map[string]string{
		// 直接标准 ID
		"workbuddy": "workbuddy",
		"zcode":     "zcode",
		"raccoon":   "raccoon",
		"loomy":     "loomy",
		// 别名
		"qoder":        "qoder_cn",
		"qoder-cn":     "qoder_cn",
		"trae":         "trae-cn",
		"trae_cn":      "trae-cn",
		"copilot":      "github-copilot",
		"minimax":      "minimax-code",
		"deepseek-web": "deepseek_web",
		"workbuddy-cn": "workbuddy",
		"raccoon-code": "raccoon",
		"chatgpt":      "codex",
		// 插件前缀
		"plugin:qoder":                            "qoder_cn",
		"@magpie-community/opencode-qoder-auth":   "qoder_cn",
		"@magpie-community/opencode-trae-cn-auth": "trae-cn",
		"opencode-workbuddy-auth":                 "workbuddy",
		// slot 后缀
		"qoder#slot1": "qoder_cn",
		"workbuddy#a": "workbuddy",
		// 大小写与空白
		"  WORKBUDDY  ": "workbuddy",
		"Qoder":         "qoder_cn",
	}
	for in, want := range cases {
		if got := CanonicalProviderID(in); got != want {
			t.Errorf("%q 应为 %q，实际 %q", in, want, got)
		}
	}
}

// 不在白名单的返回空。
func TestCanonicalProviderUnknown(t *testing.T) {
	for _, in := range []string{"", "unknown", "gemini", "some-random-plugin"} {
		if got := CanonicalProviderID(in); got != "" {
			t.Errorf("%q 应返回空，实际 %q", in, got)
		}
	}
}

// 白名单里的全部供应商都要能认。
func TestCanonicalProviderAllWhitelist(t *testing.T) {
	all := []string{
		"zcode", "workbuddy", "workbuddy-ai", "trae-cn", "catpaw",
		"deepseek_web", "raccoon", "loomy", "deepseek", "siliconflow",
		"openai", "anthropic", "openrouter", "tencent", "qoder_cn",
		"cline", "codex", "antigravity", "github-copilot", "minimax-code",
	}
	for _, p := range all {
		if got := CanonicalProviderID(p); got != p {
			t.Errorf("%q 应原样返回，实际 %q", p, got)
		}
	}
}

// IsTransferableProvider。
func TestIsTransferableProvider(t *testing.T) {
	if !IsTransferableProvider("qoder") {
		t.Error("qoder 应可传输")
	}
	if IsTransferableProvider("gemini") {
		t.Error("gemini 不该可传输")
	}
	if IsTransferableProvider("") {
		t.Error("空串不该可传输")
	}
}

// 组合：前缀 + 别名 + 后缀。
func TestCanonicalProviderCombined(t *testing.T) {
	cases := map[string]string{
		"plugin:opencode-chatgpt-auth":          "codex",
		"@magpie-community/plugin:minimax-auth": "minimax-code",
		"opencode-copilot-auth#slot":            "github-copilot",
	}
	for in, want := range cases {
		if got := CanonicalProviderID(in); got != want {
			t.Errorf("%q 应为 %q，实际 %q", in, want, got)
		}
	}
}
