package workbuddy

import (
	"encoding/json"
	"strings"
	"testing"
)

// 生图：最小请求体
func TestBuildImageBodyMinimal(t *testing.T) {
	in := []byte(`{"model":"hunyuan-image-alpha","prompt":"一只猫"}`)
	out, err := BuildImageBody(in, "hunyuan-image-alpha", false)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["model"] != "hunyuan-image-alpha" || m["prompt"] != "一只猫" {
		t.Errorf("字段不对: %v", m)
	}
	if _, has := m["image"]; has {
		t.Error("生图不该带 image 字段")
	}
}

// 缺 prompt 要报错
func TestBuildImageBodyNoPrompt(t *testing.T) {
	if _, err := BuildImageBody([]byte(`{"model":"x"}`), "x", false); err == nil {
		t.Error("缺 prompt 应报错")
	}
}

// n>1 不支持
func TestBuildImageBodyNTooLarge(t *testing.T) {
	in := []byte(`{"prompt":"x","n":2}`)
	if _, err := BuildImageBody(in, "x", false); err == nil {
		t.Error("n=2 应报错")
	}
}

// n=1 允许
func TestBuildImageBodyN1(t *testing.T) {
	out, err := BuildImageBody([]byte(`{"prompt":"x","n":1}`), "x", false)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["n"] != float64(1) {
		t.Errorf("n=%v", m["n"])
	}
}

// 改图：单张与数组都认
func TestBuildImageBodyEditSingle(t *testing.T) {
	img := "data:image/png;base64,iVBORw0KGgo="
	in := []byte(`{"prompt":"改一下","image":"` + img + `"}`)
	out, err := BuildImageBody(in, CNImageEdit, true)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	imgs, ok := m["image"].([]any)
	if !ok || len(imgs) != 1 {
		t.Fatalf("image 应归一化成数组，实际 %v", m["image"])
	}
	if imgs[0] != img {
		t.Errorf("图内容不对: %v", imgs[0])
	}
}

// 改图：http URL 必须被拒（防 SSRF）
func TestBuildImageBodyEditRejectsURL(t *testing.T) {
	in := []byte(`{"prompt":"改","image":"http://127.0.0.1/secret.png"}`)
	if _, err := BuildImageBody(in, CNImageEdit, true); err == nil {
		t.Error("http URL 应被拒绝")
	}
}

// 改图：不支持的 MIME 拒绝
func TestBuildImageBodyEditRejectsMime(t *testing.T) {
	in := []byte(`{"prompt":"改","image":"data:image/gif;base64,R0lGOD"}`)
	if _, err := BuildImageBody(in, CNImageEdit, true); err == nil {
		t.Error("image/gif 应被拒绝")
	}
}

// 改图：超过 10 张拒绝
func TestBuildImageBodyEditTooMany(t *testing.T) {
	img := "data:image/png;base64,AAA"
	parts := make([]string, 11)
	for i := range parts {
		parts[i] = `"` + img + `"`
	}
	in := []byte(`{"prompt":"改","image":[` + strings.Join(parts, ",") + `]}`)
	if _, err := BuildImageBody(in, CNImageEdit, true); err == nil {
		t.Error("11 张应被拒绝")
	}
}

// 模型归属判定
func TestImageModelClassification(t *testing.T) {
	if !IsImageModel(CNImageDefault) || !IsImageModel(AIImageDefault) {
		t.Error("图片模型应被识别")
	}
	if IsImageModel("glm-5") {
		t.Error("文本模型不该被当图片模型")
	}
	if !IsVideoModel("kling-video-v3") {
		t.Error("视频模型应被识别")
	}
	if !IsMediaModel(CNImageDefault) || !IsMediaModel("seedance-2.5") {
		t.Error("IsMediaModel 应覆盖图片与视频")
	}
	if IsMediaModel("glm-5") {
		t.Error("文本模型不该被排除")
	}
	if ImageModelProvider(CNImageDefault) != "workbuddy" {
		t.Error("国区模型归属不对")
	}
	if ImageModelProvider(AIImageDefault) != "workbuddy-ai" {
		t.Error("国际版模型归属不对")
	}
}

// 端点
func TestImageEndpoint(t *testing.T) {
	if ImageEndpoint("x", false) != ImagesGenerationsPath {
		t.Error("生图端点不对")
	}
	if ImageEndpoint("x", true) != ImagesEditsPath {
		t.Error("改图端点不对")
	}
}

// 拆外壳：成功
func TestUnwrapImageResponseOK(t *testing.T) {
	raw := []byte(`{"code":0,"data":{"data":[{"url":"https://x/1.png"}]}}`)
	out, err := UnwrapImageResponse(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	if _, ok := m["data"]; !ok {
		t.Errorf("应返回内层 data，实际 %v", m)
	}
}

// 拆外壳：非 0 code 报错
func TestUnwrapImageResponseError(t *testing.T) {
	raw := []byte(`{"code":4001,"msg":"模型不可用"}`)
	if _, err := UnwrapImageResponse(raw); err == nil {
		t.Error("非 0 code 应报错")
	}
}

// 拆外壳：没有外壳原样返回
func TestUnwrapImageResponseNoEnvelope(t *testing.T) {
	raw := []byte(`{"data":[{"url":"https://x/1.png"}]}`)
	out, err := UnwrapImageResponse(raw)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if string(out) != string(raw) {
		t.Error("没有外壳时应原样返回")
	}
}
