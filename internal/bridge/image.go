package bridge

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// 跨协议图片语法处理与校验。
//
// 移植自上游 ImageContent.java。
//
// 用途：在 OpenAI（image_url）和 Anthropic（image/source）两种图片语法间转换。
//
// 安全边界（照抄上游，全部必要）：
//   - **只扫描编码数据，不解码** —— 不解码就不可能因为恶意图片触发解码器漏洞；
//   - data URI 必须是 image/* + base64，且 base64 长度和填充必须规范；
//   - HTTP URL 拒绝 %0d / %0a（防 header 注入）、拒绝 userinfo、拒绝 fragment；
//   - 字段白名单：出现不认识的字段就报错，不静默忽略。

// ErrInvalidImage 表示图片语法不合法。
var ErrInvalidImage = errors.New("图片内容不合法")

func imageError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidImage, fmt.Sprintf(format, args...))
}

// imageKeys 校验对象只含允许的键。
func imageKeys(obj map[string]any, allowed ...string) error {
	for k := range obj {
		ok := false
		for _, a := range allowed {
			if a == k {
				ok = true
				break
			}
		}
		if !ok {
			return imageError("不支持的图片/内容字段 %q", k)
		}
	}
	return nil
}

// isImageMimeChar 判断是否是合法的 MIME 字符。
func isImageMimeChar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	return strings.IndexByte("!#$&^_.+-", c) >= 0
}

// base64CharVal 返回 base64 字符的值（-1 表示非法）。
func base64CharVal(c byte) int {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26
	case c >= '0' && c <= '9':
		return int(c-'0') + 52
	case c == '+':
		return 62
	case c == '/':
		return 63
	}
	return -1
}

// ValidateImageURL 校验一个图片 URL（data URI 或 HTTP URL）。
//
// 关键：**只做语法校验，不下载、不解码**。
func ValidateImageURL(value string) error {
	if value == "" {
		return imageError("图片 URL 不能为空")
	}

	if strings.HasPrefix(value, "data:") {
		comma := strings.IndexByte(value, ',')
		if comma < 0 {
			return imageError("图片 data URI 格式错误")
		}
		header := value[5:comma]
		if !strings.HasSuffix(header, ";base64") {
			return imageError("图片 data URI 必须是 base64 编码")
		}
		mime := header[:len(header)-7]
		if !strings.HasPrefix(mime, "image/") || len(mime) == 6 {
			return imageError("图片 data URI 缺少 MIME 类型")
		}
		for i := 6; i < len(mime); i++ {
			if !isImageMimeChar(mime[i]) {
				return imageError("图片 MIME 类型非法")
			}
		}
		payload := value[comma+1:]
		if len(payload) == 0 || len(payload)%4 != 0 {
			return imageError("图片 base64 长度非法")
		}
		pads := 0
		for i := 0; i < len(payload); i++ {
			c := payload[i]
			if c == '=' {
				pads++
				// 填充符最多 2 个，且必须在末尾
				if pads > 2 || i < len(payload)-2 {
					return imageError("图片 base64 填充非法")
				}
				continue
			}
			if pads > 0 {
				return imageError("图片 base64 填充位置非法")
			}
			if base64CharVal(c) < 0 {
				return imageError("图片 base64 含非法字符")
			}
		}
		// 拒绝非规范的未用位（不解码就能判断）
		if pads > 0 {
			c := payload[len(payload)-pads-1]
			x := base64CharVal(c)
			if (pads == 2 && (x&15) != 0) || (pads == 1 && (x&3) != 0) {
				return imageError("图片 base64 填充位非法")
			}
		}
		return nil
	}

	// HTTP URL
	lower := strings.ToLower(value)
	if strings.Contains(lower, "%0d") || strings.Contains(lower, "%0a") {
		return imageError("图片 URL 含非法字符（防 header 注入）")
	}
	u, err := url.Parse(value)
	if err != nil {
		return imageError("图片 URL 格式错误")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return imageError("图片 URL 只支持 http/https")
	}
	if u.Opaque != "" {
		return imageError("图片 URL 不能是不透明形式")
	}
	if u.Host == "" || u.Hostname() == "" {
		return imageError("图片 URL 缺少主机名")
	}
	if u.User != nil {
		return imageError("图片 URL 不能含用户信息")
	}
	if u.Fragment != "" {
		return imageError("图片 URL 不能含 fragment")
	}
	if u.Port() != "" {
		var p int
		if _, err := fmt.Sscanf(u.Port(), "%d", &p); err != nil || p > 65535 {
			return imageError("图片 URL 端口非法")
		}
	}
	return nil
}

// ChatImageURL 从 OpenAI 的 image_url 块里取 URL 并校验。
//
// anthropic 为 true 时额外检查 detail（Anthropic 只能表达 auto）。
func ChatImageURL(part map[string]any, anthropic bool) (string, error) {
	if err := imageKeys(part, "type", "image_url"); err != nil {
		return "", err
	}
	raw, has := part["image_url"]
	if !has {
		return "", imageError("图片 URL 不能为空")
	}

	var imageURL string
	switch v := raw.(type) {
	case string:
		imageURL = v
	case map[string]any:
		if err := imageKeys(v, "url", "detail"); err != nil {
			return "", err
		}
		s, ok := v["url"].(string)
		if !ok {
			return "", imageError("图片 URL 不能为空")
		}
		imageURL = s
		if d, hasD := v["detail"]; hasD {
			ds, ok := d.(string)
			if !ok || (ds != "auto" && ds != "low" && ds != "high") {
				return "", imageError("图片 detail 非法")
			}
			if anthropic && ds != "auto" {
				return "", imageError("Anthropic 无法表达 detail=%s", ds)
			}
		}
	default:
		return "", imageError("图片 URL 不能为空")
	}

	if err := ValidateImageURL(imageURL); err != nil {
		return "", err
	}
	return imageURL, nil
}

// ToAnthropicImage 把 OpenAI 的 image_url 块转成 Anthropic 的 image 块。
func ToAnthropicImage(part map[string]any) (map[string]any, error) {
	imageURL, err := ChatImageURL(part, true)
	if err != nil {
		return nil, err
	}
	source := map[string]any{}
	if strings.HasPrefix(imageURL, "data:") {
		comma := strings.IndexByte(imageURL, ',')
		// header 形如 "image/png;base64"
		mediaType := imageURL[5 : comma-7]
		source["type"] = "base64"
		source["media_type"] = mediaType
		source["data"] = imageURL[comma+1:]
	} else {
		source["type"] = "url"
		source["url"] = imageURL
	}
	return map[string]any{"type": "image", "source": source}, nil
}

// FromAnthropicImage 把 Anthropic 的 image 块转成 OpenAI 的 image_url 块。
func FromAnthropicImage(block map[string]any) (map[string]any, error) {
	if err := imageKeys(block, "type", "source"); err != nil {
		return nil, err
	}
	src, ok := block["source"].(map[string]any)
	if !ok {
		return nil, imageError("图片 source 不能为空")
	}
	kind, _ := src["type"].(string)

	var imageURL string
	switch kind {
	case "base64":
		if err := imageKeys(src, "type", "media_type", "data"); err != nil {
			return nil, err
		}
		mt, ok1 := src["media_type"].(string)
		data, ok2 := src["data"].(string)
		if !ok1 || !ok2 {
			return nil, imageError("base64 图片必须同时有 media_type 和 data")
		}
		imageURL = "data:" + mt + ";base64," + data
	case "url":
		if err := imageKeys(src, "type", "url"); err != nil {
			return nil, err
		}
		u, ok := src["url"].(string)
		if !ok {
			return nil, imageError("图片 URL 不能为空")
		}
		if strings.HasPrefix(u, "data:") {
			return nil, imageError("url 类型的 source 必须是 HTTP URL，不能是 data URI")
		}
		imageURL = u
	default:
		return nil, imageError("不支持的图片 source 类型 %q", kind)
	}

	if err := ValidateImageURL(imageURL); err != nil {
		return nil, err
	}
	return map[string]any{
		"type":      "image_url",
		"image_url": map[string]any{"url": imageURL},
	}, nil
}

// NeedsNativeImage 判断一个 Anthropic 图片块是否含无法投影的元数据。
//
// 返回 true 表示只能原样走原生通道，不能投影成 Chat 格式。
func NeedsNativeImage(block map[string]any) bool {
	if err := imageKeys(block, "type", "source"); err != nil {
		return true
	}
	src, ok := block["source"].(map[string]any)
	if !ok {
		return true
	}
	switch kind, _ := src["type"].(string); kind {
	case "base64":
		return imageKeys(src, "type", "media_type", "data") != nil
	case "url":
		return imageKeys(src, "type", "url") != nil
	}
	return true
}

// RequiresNativeRequest 判断一个 Anthropic 请求是否**不能**安全投影成 Chat 格式。
//
// 移植自上游 NativeAnthropicPolicy.requiresNative。
//
// 什么情况不能投影：
//   - content 里出现不认识的块类型（可能是新版协议，投影会丢信息）
//   - 图片块含无法投影的元数据（ImageContent.NeedsNativeImage）
//   - tool_result 里含图片（Chat 格式的 tool 消息不能带图）
//   - tool_result 的 content 里又有保护性内容（递归判断）
//   - assistant 消息里含图片（Anthropic 允许，Chat 不允许）
//
// 返回 true 表示只能走原生通道，不能走 Chat 投影。
// 这个判断宁可保守：误判成「需要原生」只是多走一条通道，
// 误判成「可以投影」会丢内容。
func RequiresNativeRequest(request map[string]any) bool {
	if request == nil {
		return false
	}
	messages, ok := request["messages"].([]any)
	if !ok {
		return false
	}
	for _, mit := range messages {
		message, ok := mit.(map[string]any)
		if !ok {
			continue
		}
		content := message["content"]
		if hasProtectedContent(content) {
			return true
		}
		// assistant 消息里不能有图片
		if role, _ := message["role"].(string); role == "assistant" && hasImageBlock(content) {
			return true
		}
	}
	return false
}

// knownAnthropicBlockType 判断是否是已知的块类型。
func knownAnthropicBlockType(t string) bool {
	return t == "text" || t == "tool_use" || t == "tool_result" || t == "image"
}

// hasProtectedContent 判断 content 里有没有不能投影的内容。
func hasProtectedContent(content any) bool {
	blocks, ok := content.([]any)
	if !ok {
		return false
	}
	for _, bit := range blocks {
		b, ok := bit.(map[string]any)
		if !ok {
			// 不是对象 —— 形状异常，保守判保护
			return true
		}
		typ, _ := b["type"].(string)
		if !knownAnthropicBlockType(typ) {
			return true
		}
		if typ == "image" && NeedsNativeImage(b) {
			return true
		}
		if typ == "tool_result" {
			inner := b["content"]
			if hasImageBlock(inner) {
				// tool_result 带图：Chat 的 tool 消息不能带图
				return true
			}
			// tool_result 的内容里还有保护性块
			if hasProtectedContent(inner) {
				return true
			}
		}
	}
	return false
}

// hasImageBlock 判断 content 里有没有图片块（递归看 tool_result）。
func hasImageBlock(content any) bool {
	blocks, ok := content.([]any)
	if !ok {
		return false
	}
	for _, bit := range blocks {
		b, ok := bit.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := b["type"].(string)
		if typ == "image" {
			return true
		}
		if typ == "tool_result" && hasImageBlock(b["content"]) {
			return true
		}
	}
	return false
}
