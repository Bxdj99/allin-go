package bridge

import (
	"errors"
	"strings"
	"testing"
)

// 合法 data URI 要通过。
func TestValidateImageURLDataURI(t *testing.T) {
	ok := []string{
		"data:image/png;base64,iVBORw0KGgo=",
		"data:image/jpeg;base64,/9j/4AAQ",
		"data:image/webp;base64,UklGRg==",
	}
	for _, u := range ok {
		if err := ValidateImageURL(u); err != nil {
			t.Errorf("%q 应通过，实际 %v", u, err)
		}
	}
}

// 非法 data URI 要拒绝。
func TestValidateImageURLDataURIInvalid(t *testing.T) {
	bad := []string{
		"data:image/png,notbase64",       // 缺 ;base64
		"data:;base64,AAAA",              // 缺 MIME
		"data:image/;base64,AAAA",        // MIME 不完整
		"data:text/plain;base64,AAAA",    // 非 image
		"data:image/png;base64,AAA",      // 长度不是 4 的倍数
		"data:image/png;base64,",         // 空 payload
		"data:image/png;base64,AAAA====", // 填充过多
		"data:image/png;base64,AA=A",     // 填充在中间
		"data:image/png;base64,AA*=",     // 非法字符
	}
	for _, u := range bad {
		if err := ValidateImageURL(u); err == nil {
			t.Errorf("%q 应被拒绝", u)
		}
	}
}

// 合法 HTTP URL 要通过。
func TestValidateImageURLHTTP(t *testing.T) {
	ok := []string{
		"https://example.com/a.png",
		"http://example.com/a.jpg",
		"https://cdn.example.com/path/to/img.webp?x=1",
	}
	for _, u := range ok {
		if err := ValidateImageURL(u); err != nil {
			t.Errorf("%q 应通过，实际 %v", u, err)
		}
	}
}

// 关键：header 注入要拒绝。
func TestValidateImageURLRejectsCRLF(t *testing.T) {
	for _, u := range []string{
		"https://example.com/a.png%0d%0aX-Injected:1",
		"https://example.com/a.png%0aHost:evil",
	} {
		if err := ValidateImageURL(u); err == nil {
			t.Errorf("%q 含 CRLF 应被拒绝", u)
		}
	}
}

// 非法 HTTP URL 要拒绝。
func TestValidateImageURLHTTPInvalid(t *testing.T) {
	bad := []string{
		"ftp://example.com/a.png",             // 非 http
		"https://user:pass@example.com/a.png", // 含 userinfo
		"https://example.com/a.png#frag",      // 含 fragment
		"https:///a.png",                      // 缺 host
		"",                                    // 空
	}
	for _, u := range bad {
		if err := ValidateImageURL(u); err == nil {
			t.Errorf("%q 应被拒绝", u)
		}
	}
}

// ChatImageURL：字符串形式。
func TestChatImageURLString(t *testing.T) {
	part := map[string]any{
		"type":      "image_url",
		"image_url": "https://example.com/a.png",
	}
	got, err := ChatImageURL(part, false)
	if err != nil {
		t.Fatalf("应通过: %v", err)
	}
	if got != "https://example.com/a.png" {
		t.Errorf("URL 不对: %q", got)
	}
}

// ChatImageURL：对象形式带 detail。
func TestChatImageURLObject(t *testing.T) {
	part := map[string]any{
		"type": "image_url",
		"image_url": map[string]any{
			"url":    "https://example.com/a.png",
			"detail": "high",
		},
	}
	if _, err := ChatImageURL(part, false); err != nil {
		t.Errorf("OpenAI 应允许 detail=high，实际 %v", err)
	}
	// Anthropic 只能表达 auto
	if _, err := ChatImageURL(part, true); err == nil {
		t.Error("Anthropic 不该接受 detail=high")
	}
}

// ChatImageURL：未知字段要拒绝。
func TestChatImageURLUnknownField(t *testing.T) {
	part := map[string]any{
		"type":      "image_url",
		"image_url": "https://example.com/a.png",
		"extra":     "x",
	}
	if _, err := ChatImageURL(part, false); !errors.Is(err, ErrInvalidImage) {
		t.Error("未知字段应被拒绝")
	}
}

// 转换：OpenAI → Anthropic（URL）。
func TestToAnthropicImageURL(t *testing.T) {
	part := map[string]any{
		"type":      "image_url",
		"image_url": "https://example.com/a.png",
	}
	out, err := ToAnthropicImage(part)
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	if out["type"] != "image" {
		t.Errorf("type 应为 image，实际 %v", out["type"])
	}
	src := out["source"].(map[string]any)
	if src["type"] != "url" || src["url"] != "https://example.com/a.png" {
		t.Errorf("source 不对: %v", src)
	}
}

// 转换：OpenAI → Anthropic（data URI 要拆成 base64）。
func TestToAnthropicImageDataURI(t *testing.T) {
	part := map[string]any{
		"type":      "image_url",
		"image_url": "data:image/png;base64,iVBORw0KGgo=",
	}
	out, err := ToAnthropicImage(part)
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	src := out["source"].(map[string]any)
	if src["type"] != "base64" {
		t.Errorf("type 应为 base64，实际 %v", src["type"])
	}
	if src["media_type"] != "image/png" {
		t.Errorf("media_type 不对: %v", src["media_type"])
	}
	if src["data"] != "iVBORw0KGgo=" {
		t.Errorf("data 不对: %v", src["data"])
	}
}

// 转换：Anthropic → OpenAI（base64）。
func TestFromAnthropicImageBase64(t *testing.T) {
	block := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "image/png",
			"data":       "iVBORw0KGgo=",
		},
	}
	out, err := FromAnthropicImage(block)
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	if out["type"] != "image_url" {
		t.Errorf("type 应为 image_url，实际 %v", out["type"])
	}
	iu := out["image_url"].(map[string]any)
	want := "data:image/png;base64,iVBORw0KGgo="
	if iu["url"] != want {
		t.Errorf("url 应为 %q，实际 %v", want, iu["url"])
	}
}

// 转换：Anthropic → OpenAI（url）。
func TestFromAnthropicImageURL(t *testing.T) {
	block := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type": "url",
			"url":  "https://example.com/a.png",
		},
	}
	out, err := FromAnthropicImage(block)
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	iu := out["image_url"].(map[string]any)
	if iu["url"] != "https://example.com/a.png" {
		t.Errorf("url 不对: %v", iu["url"])
	}
}

// url 类型的 source 不能是 data URI。
func TestFromAnthropicImageRejectsDataInURL(t *testing.T) {
	block := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type": "url",
			"url":  "data:image/png;base64,AAAA",
		},
	}
	if _, err := FromAnthropicImage(block); err == nil {
		t.Error("url 类型不该接受 data URI")
	}
}

// NeedsNativeImage 判断。
func TestNeedsNativeImage(t *testing.T) {
	clean := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "image/png",
			"data":       "AAAA",
		},
	}
	if NeedsNativeImage(clean) {
		t.Error("干净块不该需要原生")
	}
	// 含额外字段
	opaque := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "image/png",
			"data":       "AAAA",
			"extra":      "x",
		},
	}
	if !NeedsNativeImage(opaque) {
		t.Error("含额外字段应判需要原生")
	}
}

// base64 填充位规范性。
func TestValidateImageURLPaddingBits(t *testing.T) {
	// 2 个填充时，最后一位有效字符的低 4 位必须为 0
	// "AB==" → B 的值为 1，低 4 位为 1 ≠ 0 → 非法
	if err := ValidateImageURL("data:image/png;base64,AB=="); err == nil {
		t.Error("AB== 的填充位不合法，应拒绝")
	}
	// "AA==" → A 的值为 0，低 4 位为 0 → 合法
	if err := ValidateImageURL("data:image/png;base64,AA=="); err != nil {
		t.Errorf("AA== 应通过，实际 %v", err)
	}
}

// MIME 字符校验。
func TestImageMimeChars(t *testing.T) {
	if err := ValidateImageURL("data:image/png;base64,AAAA"); err != nil {
		t.Errorf("png 应通过: %v", err)
	}
	// 含非法字符的 MIME
	bad := "data:image/p ng;base64,AAAA"
	if err := ValidateImageURL(bad); err == nil {
		t.Error("含空格的 MIME 应拒绝")
	}
}

var _ = strings.TrimSpace

// 纯文本请求可以投影。
func TestRequiresNativePlainText(t *testing.T) {
	req := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "hi"},
			}},
		},
	}
	if RequiresNativeRequest(req) {
		t.Error("纯文本不该需要原生")
	}
}

// 不认识的块类型要保护。
func TestRequiresNativeUnknownBlock(t *testing.T) {
	req := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "future_block_v9", "data": "x"},
			}},
		},
	}
	if !RequiresNativeRequest(req) {
		t.Error("未知块应当需要原生")
	}
}

// 图片块含额外元数据要保护。
func TestRequiresNativeOpaqueImage(t *testing.T) {
	req := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{
					"type": "image",
					"source": map[string]any{
						"type": "base64", "media_type": "image/png", "data": "AAAA",
						"extra": "x",
					},
				},
			}},
		},
	}
	if !RequiresNativeRequest(req) {
		t.Error("含额外元数据的图片应当需要原生")
	}
}

// 干净的图片块可以投影。
func TestRequiresNativeCleanImage(t *testing.T) {
	req := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{
					"type": "image",
					"source": map[string]any{
						"type": "base64", "media_type": "image/png", "data": "AAAA",
					},
				},
			}},
		},
	}
	if RequiresNativeRequest(req) {
		t.Error("干净图片不该需要原生")
	}
}

// tool_result 带图要保护（Chat 的 tool 消息不能带图）。
func TestRequiresNativeToolResultImage(t *testing.T) {
	req := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{
					"type": "tool_result", "tool_use_id": "c1",
					"content": []any{
						map[string]any{"type": "image", "source": map[string]any{
							"type": "base64", "media_type": "image/png", "data": "AAAA",
						}},
					},
				},
			}},
		},
	}
	if !RequiresNativeRequest(req) {
		t.Error("tool_result 带图应当需要原生")
	}
}

// assistant 带图要保护。
func TestRequiresNativeAssistantImage(t *testing.T) {
	req := map[string]any{
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "image", "source": map[string]any{
					"type": "url", "url": "https://example.com/a.png",
				}},
			}},
		},
	}
	if !RequiresNativeRequest(req) {
		t.Error("assistant 带图应当需要原生")
	}
}

// 非对象的块要保护（形状异常）。
func TestRequiresNativeNonObjectBlock(t *testing.T) {
	req := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{"plain string"}},
		},
	}
	if !RequiresNativeRequest(req) {
		t.Error("非对象块应当需要原生")
	}
}

// nil / 无 messages 返回 false。
func TestRequiresNativeEmpty(t *testing.T) {
	if RequiresNativeRequest(nil) {
		t.Error("nil 不该需要原生")
	}
	if RequiresNativeRequest(map[string]any{}) {
		t.Error("缺 messages 不该需要原生")
	}
}
