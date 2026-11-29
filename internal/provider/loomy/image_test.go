package loomy

import (
	"strings"
	"testing"
)

// UsesTaggedImages 判断。
func TestUsesTaggedImages(t *testing.T) {
	// 老 DeepSeek 需要标签形式
	for _, m := range []string{"deepseek-v3", "DeepSeek-Chat", "deepseek-r1"} {
		if !UsesTaggedImages(m) {
			t.Errorf("%q 应需要标签形式", m)
		}
	}
	// v4.1+ 原生支持
	for _, m := range []string{"deepseek-v4.1-flash", "deepseek-v4-1", "DeepSeek-V4.1"} {
		if UsesTaggedImages(m) {
			t.Errorf("%q 不该需要标签形式", m)
		}
	}
	// 非 deepseek 模型不需要
	for _, m := range []string{"glm-5.3", "gpt-5.5", ""} {
		if UsesTaggedImages(m) {
			t.Errorf("%q 不该需要标签形式", m)
		}
	}
}

// 老 deepseek：data URI 要转成标签。
func TestPrepareImagesConvertsDataURI(t *testing.T) {
	input := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "看图"},
				map[string]any{"type": "image_url", "image_url": map[string]any{
					"url": "data:image/png;base64,AAAA",
				}},
			}},
		},
	}
	out, err := PrepareImages(input, "deepseek-v3")
	if err != nil {
		t.Fatalf("应成功: %v", err)
	}
	msgs := out["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	// 图片块应被移除，文本块里加了标签
	if len(content) != 1 {
		t.Fatalf("应只剩 1 个块，实际 %d", len(content))
	}
	text := content[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "<image_base64>") {
		t.Errorf("应包含标签，实际 %q", text)
	}
	if !strings.Contains(text, "data:image/png;base64,AAAA") {
		t.Errorf("应包含原 URI，实际 %q", text)
	}
}

// 关键：HTTP URL 不转（老模型也读不到）。
func TestPrepareImagesKeepsHTTPURL(t *testing.T) {
	input := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{
					"url": "https://example.com/a.png",
				}},
			}},
		},
	}
	out, err := PrepareImages(input, "deepseek-v3")
	if err != nil {
		t.Fatal(err)
	}
	content := out["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 1 {
		t.Errorf("HTTP URL 不该被移除，实际 %d 个块", len(content))
	}
	if content[0].(map[string]any)["type"] != "image_url" {
		t.Error("应保持 image_url 类型")
	}
}

// v4.1+ 模型完全不改。
func TestPrepareImagesSkipsV41(t *testing.T) {
	input := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{
					"url": "data:image/png;base64,AAAA",
				}},
			}},
		},
	}
	out, err := PrepareImages(input, "deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	content := out["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 1 {
		t.Errorf("不该改动，实际 %d 个块", len(content))
	}
	if content[0].(map[string]any)["type"] != "image_url" {
		t.Error("应保持 image_url 类型")
	}
}

// nil 输入报错。
func TestPrepareImagesNil(t *testing.T) {
	if _, err := PrepareImages(nil, "deepseek-v3"); err == nil {
		t.Error("nil 应报错")
	}
}

// 不修改入参。
func TestPrepareImagesNoMutate(t *testing.T) {
	input := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{
					"url": "data:image/png;base64,AAAA",
				}},
			}},
		},
	}
	_, err := PrepareImages(input, "deepseek-v3")
	if err != nil {
		t.Fatal(err)
	}
	origContent := input["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(origContent) != 1 {
		t.Error("不该修改入参")
	}
}

// 图片块前后都没有文本块时插入新块。
func TestPrepareImagesInsertsBlock(t *testing.T) {
	input := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{
					"url": "data:image/png;base64,AAAA",
				}},
			}},
		},
	}
	out, err := PrepareImages(input, "deepseek-v3")
	if err != nil {
		t.Fatal(err)
	}
	content := out["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("应插入 1 个文本块，实际 %d", len(content))
	}
	if content[0].(map[string]any)["type"] != "text" {
		t.Error("应是 text 块")
	}
	if !strings.Contains(content[0].(map[string]any)["text"].(string), "<image_base64>") {
		t.Error("应含标签")
	}
}

// input_image 类型也处理。
func TestPrepareImagesInputImageType(t *testing.T) {
	input := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64,BBBB"},
			}},
		},
	}
	out, err := PrepareImages(input, "deepseek-v3")
	if err != nil {
		t.Fatal(err)
	}
	content := out["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["type"] != "text" {
		t.Error("input_image 应被转成文本块")
	}
}
