package workbuddy

import (
	"encoding/json"
	"fmt"
	"strings"
)

// WorkBuddy 生图 / 改图。
//
// 上游 1.2.174/1.2.190 新增。走的是独立端点，不是 chat：
//   POST /v2/images/generations   生图
//   POST /v2/images/edits         改图
// 鉴权仍用同一套账号 token，但路径白名单是独立的（见 WorkBuddyPolicy 的
// endpointHeaders：图片路由只允许这两个路径，防止 token 被带到别处）。
//
// 模型归属（必须严格区分，否则上游拒）：
//   国区 workbuddy：hunyuan-image-alpha、hunyuan-image-alpha-edit
//   国际版 workbuddy-ai：hy-image-3.5
// 已下线的 gpt-image-2.5-sunburst 不再出现在目录里。

const (
	// ImagesGenerationsPath 是生图端点路径。
	ImagesGenerationsPath = "/v2/images/generations"
	// ImagesEditsPath 是改图端点路径。
	ImagesEditsPath = "/v2/images/edits"

	// 国区与国际版的默认图片模型。
	CNImageDefault = "hunyuan-image-alpha"
	CNImageEdit    = "hunyuan-image-alpha-edit"
	AIImageDefault = "hy-image-3.5"

	// maxEditImages 是改图最多接受的参考图张数。
	maxEditImages = 10
)

// imageModelProvider 记录每个图片模型属于哪一家（空表示未知）。
var imageModelProvider = map[string]string{
	CNImageDefault: "workbuddy",
	CNImageEdit:    "workbuddy",
	AIImageDefault: "workbuddy-ai",
}

// videoModels 是已知视频模型。它们必须从文本 chat 目录里排除 ——
// 视频模型不走 chat completions，混进去会让目录里出现「能选但用不了」的模型。
var videoModels = map[string]struct{}{
	"kling-video-v3":   {},
	"minimax-video-h3": {},
	"seedance-2.5":     {},
}

// IsImageModel 判断裸模型名是不是图片模型。
func IsImageModel(bare string) bool {
	_, ok := imageModelProvider[bare]
	return ok
}

// IsVideoModel 判断裸模型名是不是视频模型。
func IsVideoModel(bare string) bool {
	_, ok := videoModels[bare]
	return ok
}

// IsMediaModel 判断是否需要从文本 chat 目录里排除。
func IsMediaModel(bare string) bool {
	return IsImageModel(bare) || IsVideoModel(bare)
}

// ImageModelProvider 返回图片模型归属的供应商 ID。
func ImageModelProvider(bare string) string { return imageModelProvider[bare] }

// ImageEndpoint 返回该模型该走的端点路径。
func ImageEndpoint(bare string, edit bool) string {
	if edit {
		return ImagesEditsPath
	}
	return ImagesGenerationsPath
}

// BuildImageBody 把 OpenAI 风格的图片请求转成上游要的形状。
//
// 只保留上游认识的字段，其余一律丢掉 —— 上游对未知字段是直接拒，
// 不像 chat 那样宽容。n 只允许 1（上游一次只出一张）。
func BuildImageBody(input []byte, bareModel string, edit bool) ([]byte, error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, fmt.Errorf("图片请求体解析失败: %w", err)
	}

	var prompt string
	if raw, ok := in["prompt"]; ok {
		if err := json.Unmarshal(raw, &prompt); err != nil {
			return nil, fmt.Errorf("prompt 必须是字符串")
		}
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, fmt.Errorf("缺少 prompt")
	}

	out := map[string]any{
		"model":  bareModel,
		"prompt": prompt,
	}

	// n：只接受 1
	if raw, ok := in["n"]; ok && string(raw) != "null" {
		var n float64
		if err := json.Unmarshal(raw, &n); err != nil {
			var s string
			if err2 := json.Unmarshal(raw, &s); err2 != nil {
				return nil, fmt.Errorf("n 必须是整数")
			}
			if _, err3 := fmt.Sscanf(strings.TrimSpace(s), "%f", &n); err3 != nil {
				return nil, fmt.Errorf("n 必须是整数")
			}
		}
		if n < 1 || n > 1 {
			return nil, fmt.Errorf("不支持 n>1：上游一次只生成一张图")
		}
		out["n"] = 1
	}

	// size / quality / user：字符串直传
	for _, field := range []string{"size", "quality", "user"} {
		raw, ok := in[field]
		if !ok || string(raw) == "null" {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("%s 必须是字符串", field)
		}
		if s = strings.TrimSpace(s); s != "" {
			out[field] = s
		}
	}

	if edit {
		imgs, err := collectEditImages(in["image"])
		if err != nil {
			return nil, err
		}
		if len(imgs) == 0 || len(imgs) > maxEditImages {
			return nil, fmt.Errorf("改图需要 1~%d 张参考图", maxEditImages)
		}
		out["image"] = imgs

		if raw, ok := in["mask"]; ok && string(raw) != "null" {
			var mask string
			if err := json.Unmarshal(raw, &mask); err != nil {
				return nil, fmt.Errorf("mask 必须是字符串")
			}
			if mask = strings.TrimSpace(mask); mask != "" {
				if err := validateEditImage(mask); err != nil {
					return nil, err
				}
				out["mask"] = mask
			}
		}
	}

	return json.Marshal(out)
}

// collectEditImages 取参考图（单个字符串或数组都认）。
func collectEditImages(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		one = strings.TrimSpace(one)
		if one == "" {
			return nil, nil
		}
		if err := validateEditImage(one); err != nil {
			return nil, err
		}
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, fmt.Errorf("image 必须是字符串或字符串数组")
	}
	out := make([]string, 0, len(many))
	for _, s := range many {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if err := validateEditImage(s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// validateEditImage 校验参考图：只接受 data:image/(jpeg|png|webp|heic|heif);base64,...
//
// 为什么卡这么死：上游会把 image 字段当 URL 去取，允许 http(s) 就等于
// 让调用方用网关做内网探测（SSRF）。只放行内嵌 base64 最安全，
// 也正好覆盖客户端实际用法（OpenAI 的图片接口就是传 base64）。
func validateEditImage(value string) error {
	if !strings.HasPrefix(value, "data:") {
		return fmt.Errorf("参考图必须是 data:image/...;base64 内嵌数据")
	}
	comma := strings.Index(value, ",")
	if comma < 0 || comma > 64 {
		return fmt.Errorf("参考图的 data URL 格式不合法")
	}
	header := value[:comma]
	ok := false
	for _, mime := range []string{"image/jpeg", "image/png", "image/webp", "image/heic", "image/heif"} {
		if header == "data:"+mime+";base64" {
			ok = true
			break
		}
	}
	if !ok {
		return fmt.Errorf("参考图的 MIME 只支持 jpeg/png/webp/heic/heif")
	}
	if len(value) <= comma+1 {
		return fmt.Errorf("参考图内容为空")
	}
	return nil
}

// UnwrapImageResponse 拆开上游的 {"code":0,"data":{...}} 外壳。
//
// 上游成功时 code 是 0；非 0 一律当错误，把上游原话带出来。
// 没有外壳（直接就是图片 JSON）时原样返回。
func UnwrapImageResponse(raw []byte) ([]byte, error) {
	var envelope struct {
		Code *float64        `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return raw, nil
	}
	if envelope.Code == nil {
		return raw, nil
	}
	if *envelope.Code != 0 {
		msg := strings.TrimSpace(envelope.Msg)
		if msg == "" {
			msg = "上游返回错误"
		}
		return nil, fmt.Errorf("WorkBuddy 图片接口报错 code=%v: %s", *envelope.Code, msg)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil, fmt.Errorf("WorkBuddy 图片接口返回空数据")
	}
	return envelope.Data, nil
}
