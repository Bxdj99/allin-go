package gateway

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"allin/internal/config"
)

// 合法地址要规范成根地址。
func TestCustomBaseURLNormalize(t *testing.T) {
	cases := map[string]string{
		"https://api.example.com":                     "https://api.example.com/v1",
		"https://api.example.com/v1":                  "https://api.example.com/v1",
		"https://api.example.com/v1/":                 "https://api.example.com/v1",
		"https://api.example.com/v1/chat/completions": "https://api.example.com/v1",
		"https://api.example.com/v1/models":           "https://api.example.com/v1",
		"http://localhost:8080/v1":                    "http://localhost:8080/v1",
	}
	for in, want := range cases {
		got, err := NormalizeCustomBaseURL(in)
		if err != nil {
			t.Errorf("%q 应通过，实际 %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("%q 应为 %q，实际 %q", in, want, got)
		}
	}
}

// 关键：拒绝含凭据的地址。
func TestCustomBaseURLRejectsCredentials(t *testing.T) {
	if _, err := NormalizeCustomBaseURL("https://user:pass@api.example.com/v1"); !errors.Is(err, ErrInvalidCustomProvider) {
		t.Error("含 userinfo 应拒绝")
	}
}

// 拒绝 query 和 fragment。
func TestCustomBaseURLRejectsQueryFragment(t *testing.T) {
	for _, u := range []string{
		"https://api.example.com/v1?key=secret",
		"https://api.example.com/v1#frag",
	} {
		if _, err := NormalizeCustomBaseURL(u); !errors.Is(err, ErrInvalidCustomProvider) {
			t.Errorf("%q 应拒绝", u)
		}
	}
}

// 关键：拒绝路径穿越。
func TestCustomBaseURLRejectsTraversal(t *testing.T) {
	for _, u := range []string{
		"https://api.example.com/v1/../admin",
		"https://api.example.com/v1/./x",
		"https://api.example.com/v1/..",
	} {
		if _, err := NormalizeCustomBaseURL(u); !errors.Is(err, ErrInvalidCustomProvider) {
			t.Errorf("%q 应拒绝", u)
		}
	}
}

// 拒绝非 HTTP(S)。
func TestCustomBaseURLRejectsScheme(t *testing.T) {
	for _, u := range []string{"ftp://x.com/v1", "file:///etc/passwd", "javascript:alert(1)"} {
		if _, err := NormalizeCustomBaseURL(u); !errors.Is(err, ErrInvalidCustomProvider) {
			t.Errorf("%q 应拒绝", u)
		}
	}
}

// 合法请求头要能通过。
func TestCustomHeadersOK(t *testing.T) {
	got, err := NormalizeCustomHeaders(map[string]string{
		"X-Custom-Header": "value",
		"User-Agent":      "my-agent/1.0",
	}, "auto")
	if err != nil {
		t.Fatalf("应通过: %v", err)
	}
	if got["X-Custom-Header"] != "value" {
		t.Errorf("值不对: %v", got)
	}
}

// 关键：禁止自定义传输层头。
func TestCustomHeadersRejectsTransport(t *testing.T) {
	for _, name := range []string{
		"Host", "Content-Length", "Transfer-Encoding", "Connection",
		"Content-Type", "TE", "Upgrade", "Expect",
	} {
		if _, err := NormalizeCustomHeaders(map[string]string{name: "x"}, "auto"); !errors.Is(err, ErrInvalidCustomProvider) {
			t.Errorf("%s 应被拒绝", name)
		}
	}
}

// 关键：禁止网关安全头。
func TestCustomHeadersRejectsGatewayHeaders(t *testing.T) {
	for _, name := range []string{
		"X-All-In-Session", "Access-Control-Allow-Origin", "Sec-Fetch-Site", "Proxy-Authorization",
	} {
		if _, err := NormalizeCustomHeaders(map[string]string{name: "x"}, "auto"); !errors.Is(err, ErrInvalidCustomProvider) {
			t.Errorf("%s 应被拒绝", name)
		}
	}
}

// 关键：header 注入要拒绝（trim 之前校验）。
func TestCustomHeadersRejectsInjection(t *testing.T) {
	// 值里带 CRLF
	if _, err := NormalizeCustomHeaders(map[string]string{
		"X-Test": "value\r\nX-Injected: evil",
	}, "auto"); !errors.Is(err, ErrInvalidCustomProvider) {
		t.Error("含 CRLF 的值应被拒绝")
	}
	// 值里带制表符
	if _, err := NormalizeCustomHeaders(map[string]string{
		"X-Test": "value\twith-tab",
	}, "auto"); !errors.Is(err, ErrInvalidCustomProvider) {
		t.Error("含制表符的值应被拒绝")
	}
}

// 大小写重复要拒绝。
func TestCustomHeadersRejectsDuplicateCase(t *testing.T) {
	if _, err := NormalizeCustomHeaders(map[string]string{
		"X-Test": "a",
		"x-test": "b",
	}, "auto"); !errors.Is(err, ErrInvalidCustomProvider) {
		t.Error("大小写重复应被拒绝")
	}
}

// 关键：认证头只在 headers 模式允许。
func TestCustomHeadersAuthMode(t *testing.T) {
	for _, name := range []string{"Authorization", "X-Api-Key", "Cookie", "X-Goog-Api-Key"} {
		// auto 模式拒绝
		if _, err := NormalizeCustomHeaders(map[string]string{name: "secret"}, "auto"); !errors.Is(err, ErrInvalidCustomProvider) {
			t.Errorf("%s 在 auto 模式应被拒绝", name)
		}
		// headers 模式允许
		if _, err := NormalizeCustomHeaders(map[string]string{name: "secret"}, "headers"); err != nil {
			t.Errorf("%s 在 headers 模式应允许，实际 %v", name, err)
		}
	}
}

// 头数量上限。
func TestCustomHeadersCountLimit(t *testing.T) {
	h := map[string]string{}
	for i := 0; i < 33; i++ {
		h["X-H"+strconv.Itoa(i)] = "v"
	}
	if _, err := NormalizeCustomHeaders(h, "auto"); !errors.Is(err, ErrInvalidCustomProvider) {
		t.Error("超过 32 个应拒绝")
	}
}

// 完整校验：合法配置。
func TestValidateCustomProviderOK(t *testing.T) {
	p := &config.Provider{
		ID:       "custom-myrelay",
		Name:     "我的中转",
		Protocol: "openai",
		AuthMode: "auto",
		BaseURL:  "https://api.example.com/v1",
		Models:   []string{"gpt-4", "claude-3"},
	}
	out, err := ValidateCustomProvider(p)
	if err != nil {
		t.Fatalf("应通过: %v", err)
	}
	if out.Type != CustomProviderType {
		t.Errorf("Type 应为 %s，实际 %q", CustomProviderType, out.Type)
	}
	if out.BaseURL != "https://api.example.com/v1" {
		t.Errorf("baseURL 不对: %q", out.BaseURL)
	}
}

// ID 格式校验。
func TestValidateCustomProviderID(t *testing.T) {
	bad := []string{"myrelay", "custom-", "custom-Abc", "custom_abc", ""}
	for _, id := range bad {
		p := &config.Provider{
			ID: id, Name: "x", Protocol: "openai", AuthMode: "auto",
			BaseURL: "https://a.com/v1",
		}
		if _, err := ValidateCustomProvider(p); !errors.Is(err, ErrInvalidCustomProvider) {
			t.Errorf("id=%q 应被拒绝", id)
		}
	}
}

// 协议枚举。
func TestValidateCustomProviderProtocol(t *testing.T) {
	for _, proto := range []string{"openai", "responses", "anthropic"} {
		p := &config.Provider{
			ID: "custom-a", Name: "x", Protocol: proto, AuthMode: "auto",
			BaseURL: "https://a.com/v1",
		}
		if _, err := ValidateCustomProvider(p); err != nil {
			t.Errorf("%s 应通过，实际 %v", proto, err)
		}
	}
	p := &config.Provider{
		ID: "custom-a", Name: "x", Protocol: "gemini", AuthMode: "auto",
		BaseURL: "https://a.com/v1",
	}
	if _, err := ValidateCustomProvider(p); !errors.Is(err, ErrInvalidCustomProvider) {
		t.Error("gemini 应被拒绝")
	}
}

// 模型去重。
func TestValidateCustomProviderModelDedup(t *testing.T) {
	p := &config.Provider{
		ID: "custom-a", Name: "x", Protocol: "openai", AuthMode: "auto",
		BaseURL: "https://a.com/v1",
		Models:  []string{"gpt-4", "gpt-4", "claude-3"},
	}
	out, err := ValidateCustomProvider(p)
	if err != nil {
		t.Fatalf("应通过: %v", err)
	}
	if len(out.Models) != 2 {
		t.Errorf("去重后应为 2，实际 %d: %v", len(out.Models), out.Models)
	}
}

// 模型 ID 格式。
func TestValidateCustomProviderModelFormat(t *testing.T) {
	bad := []string{"", "/leading", "has?query", "has#frag", "has space"}
	for _, m := range bad {
		p := &config.Provider{
			ID: "custom-a", Name: "x", Protocol: "openai", AuthMode: "auto",
			BaseURL: "https://a.com/v1",
			Models:  []string{m},
		}
		if _, err := ValidateCustomProvider(p); !errors.Is(err, ErrInvalidCustomProvider) {
			t.Errorf("模型 %q 应被拒绝", m)
		}
	}
}

// 模型数量上限。
func TestValidateCustomProviderModelLimit(t *testing.T) {
	models := make([]string, 2001)
	for i := range models {
		models[i] = "model-" + strconv.Itoa(i)
	}
	p := &config.Provider{
		ID: "custom-a", Name: "x", Protocol: "openai", AuthMode: "auto",
		BaseURL: "https://a.com/v1", Models: models,
	}
	if _, err := ValidateCustomProvider(p); !errors.Is(err, ErrInvalidCustomProvider) {
		t.Error("超过 2000 个模型应拒绝")
	}
}

// IsCustomProvider 判断。
func TestIsCustomProvider(t *testing.T) {
	if IsCustomProvider(nil) {
		t.Error("nil 不该判自定义")
	}
	if IsCustomProvider(&config.Provider{Type: "workbuddy"}) {
		t.Error("workbuddy 不该判自定义")
	}
	if !IsCustomProvider(&config.Provider{Type: CustomProviderType}) {
		t.Error("custom-api 应判自定义")
	}
}

var _ = strings.TrimSpace
