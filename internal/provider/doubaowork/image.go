package doubaowork

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// 豆包图片上传（四步流程）。
//
// 上游 1.2.174 实现。因为网页版聊天只接受「已上传到它自己图床的图片」，
// 客户端给的外链必须先传进去。四步：
//
//   1. POST /alice/resource/prepare_upload  拿临时 AK/SK/session_token + 上传域名
//   2. GET  <host>/?Action=ApplyImageUpload 拿 TOS 上传地址与凭证
//   3. POST https://<uploadHost>/upload/v1/<storeUri>  直传字节（Content-CRC32 校验）
//   4. POST <host>/?Action=CommitImageUpload  提交，换回 image_uri
//
// 第 1、2、4 步走 AWS S3 V4 签名（service=imagex，region=cn-north-1）。
// 第 3 步是 TOS 自己的凭证，直接放 Authorization 头。

const (
	// preparePath 是申请上传凭据的路径。
	preparePath = "/alice/resource/prepare_upload"
	// imagexService 是默认 service id。
	imagexService = "a9rns2rl98"
	// imagexRegion 是签名用的 region。
	imagexRegion = "cn-north-1"
	// imagexServiceName 是签名用的 service 名。
	imagexServiceName = "imagex"
	// imagexVersion 是 API 版本。
	imagexVersion = "2018-08-01"
	// MaxImageBytes 是单张图片上限。
	MaxImageBytes = 20 << 20
)

// ImageInfo 是嗅探出来的图片元信息。
type ImageInfo struct {
	Format string
	Mime   string
	Width  int
	Height int
}

// sniffImage 按文件头判图片格式与尺寸。
//
// 只认 png / jpeg / webp / gif —— 上游也只接受这几种。
func sniffImage(b []byte) *ImageInfo {
	if len(b) < 12 {
		return nil
	}
	// PNG
	if b[0] == 0x89 && b[1] == 'P' && b[2] == 'N' && b[3] == 'G' {
		w, h := 0, 0
		if len(b) >= 24 {
			w = int(u32be(b, 16))
			h = int(u32be(b, 20))
		}
		return &ImageInfo{Format: "png", Mime: "image/png", Width: w, Height: h}
	}
	// JPEG
	if b[0] == 0xFF && b[1] == 0xD8 {
		w, h := jpegSize(b)
		return &ImageInfo{Format: "jpeg", Mime: "image/jpeg", Width: w, Height: h}
	}
	// GIF
	if string(b[0:4]) == "GIF8" {
		w := int(b[6]) | int(b[7])<<8
		h := int(b[8]) | int(b[9])<<8
		return &ImageInfo{Format: "gif", Mime: "image/gif", Width: w, Height: h}
	}
	// WebP（RIFF....WEBP）
	if len(b) >= 16 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP" {
		return &ImageInfo{Format: "webp", Mime: "image/webp"}
	}
	return nil
}

func u32be(b []byte, off int) uint32 {
	return uint32(b[off])<<24 | uint32(b[off+1])<<16 | uint32(b[off+2])<<8 | uint32(b[off+3])
}

// jpegSize 扫 JPEG 段找 SOF 里的宽高。
func jpegSize(b []byte) (int, int) {
	i := 2
	for i+9 < len(b) {
		if b[i] != 0xFF {
			i++
			continue
		}
		marker := b[i+1]
		// SOF0..SOF3、SOF5..SOF7、SOF9..SOF11、SOF13..SOF15
		if (marker >= 0xC0 && marker <= 0xC3) || (marker >= 0xC5 && marker <= 0xC7) ||
			(marker >= 0xC9 && marker <= 0xCB) || (marker >= 0xCD && marker <= 0xCF) {
			if i+9 < len(b) {
				h := int(b[i+5])<<8 | int(b[i+6])
				w := int(b[i+7])<<8 | int(b[i+8])
				return w, h
			}
		}
		segLen := int(b[i+2])<<8 | int(b[i+3])
		if segLen < 2 {
			return 0, 0
		}
		i += 2 + segLen
	}
	return 0, 0
}

// uploadToken 是第 1 步拿到的凭据。
type uploadToken struct {
	AccessKey    string `json:"access_key"`
	SecretKey    string `json:"secret_key"`
	SessionToken string `json:"session_token"`
}

// UploadImage 把图片字节传进豆包图床，返回可直接放进消息的附件对象。
//
// 返回的 map 就是上游 attachments 数组里的元素。
func UploadImage(ctx context.Context, acct *Account, img []byte) (map[string]any, error) {
	info := sniffImage(img)
	if info == nil {
		return nil, fmt.Errorf("仅支持 png / jpeg / webp / gif 图片")
	}
	if len(img) > MaxImageBytes {
		return nil, fmt.Errorf("图片超过 20MB 限制")
	}

	origin := acct.origin()

	// Step 1: prepare_upload
	prepBody, _ := json.Marshal(map[string]any{
		"tenant_id": "5", "scene_id": "5", "resource_type": 2,
	})
	prepRaw, err := apiJSON(ctx, acct, origin+preparePath, prepBody)
	if err != nil {
		return nil, fmt.Errorf("申请上传凭据失败: %w", err)
	}
	var prep struct {
		UploadAuthToken uploadToken `json:"upload_auth_token"`
		UploadHost      string      `json:"upload_host"`
		ServiceID       string      `json:"service_id"`
	}
	if err := json.Unmarshal(prepRaw, &prep); err != nil {
		return nil, fmt.Errorf("上传凭据格式无效: %w", err)
	}
	if prep.UploadAuthToken.AccessKey == "" || prep.UploadAuthToken.SecretKey == "" || prep.UploadHost == "" {
		return nil, fmt.Errorf("豆包未返回图片上传凭据")
	}
	serviceID := prep.ServiceID
	if serviceID == "" {
		serviceID = imagexService
	}
	host := strings.TrimSpace(prep.UploadHost)
	if host == "" || strings.Contains(host, "/") {
		return nil, fmt.Errorf("豆包返回的上传域名不可信: %q", host)
	}

	// Step 2: ApplyImageUpload
	ext := info.Format
	if ext == "jpeg" {
		ext = "jpg"
	}
	applyQuery := map[string]string{
		"ServiceId":     serviceID,
		"NeedFallback":  "true",
		"FileSize":      itoa(len(img)),
		"FileExtension": "." + ext,
	}
	applyRaw, err := imagexCall(ctx, prep.UploadAuthToken, host, "ApplyImageUpload", applyQuery, nil, http.MethodGet)
	if err != nil {
		return nil, fmt.Errorf("申请上传地址失败: %w", err)
	}
	var applied struct {
		UploadAddress struct {
			StoreInfos []struct {
				StoreUri string `json:"StoreUri"`
				Auth     string `json:"Auth"`
			} `json:"StoreInfos"`
			UploadHosts []string `json:"UploadHosts"`
			SessionKey  string   `json:"SessionKey"`
		} `json:"UploadAddress"`
	}
	if err := json.Unmarshal(applyRaw, &applied); err != nil {
		return nil, fmt.Errorf("上传地址格式无效: %w", err)
	}
	addr := applied.UploadAddress
	if len(addr.StoreInfos) == 0 || len(addr.UploadHosts) == 0 || addr.SessionKey == "" {
		return nil, fmt.Errorf("豆包未返回图片上传地址")
	}
	storeURI := addr.StoreInfos[0].StoreUri
	storeAuth := addr.StoreInfos[0].Auth
	uploadHost := addr.UploadHosts[0]

	// 防路径穿越：StoreUri 只能是安全的相对路径
	if storeURI == "" || strings.HasPrefix(storeURI, "/") || strings.Contains(storeURI, "..") ||
		!safeStoreURI(storeURI) {
		return nil, fmt.Errorf("豆包返回的图片对象路径不受信任: %q", storeURI)
	}
	if uploadHost == "" || strings.Contains(uploadHost, "/") {
		return nil, fmt.Errorf("豆包返回的上传域名不可信: %q", uploadHost)
	}

	// Step 3: 直传 TOS
	if err := putToTOS(ctx, uploadHost, storeURI, storeAuth, acct, img); err != nil {
		return nil, err
	}

	// Step 4: CommitImageUpload
	commitBody, _ := json.Marshal(map[string]any{
		"SessionKey":  addr.SessionKey,
		"SuccessOids": []string{storeURI},
	})
	commitQuery := map[string]string{"ServiceId": serviceID}
	commitRaw, err := imagexCall(ctx, prep.UploadAuthToken, host, "CommitImageUpload", commitQuery, commitBody, http.MethodPost)
	if err != nil {
		return nil, fmt.Errorf("提交图片失败: %w", err)
	}
	var committed struct {
		Results []struct {
			URI string `json:"Uri"`
		} `json:"Results"`
		PluginResult []struct {
			ImageURI    string `json:"ImageUri"`
			ImageWidth  int    `json:"ImageWidth"`
			ImageHeight int    `json:"ImageHeight"`
			ImageFormat string `json:"ImageFormat"`
		} `json:"PluginResult"`
	}
	_ = json.Unmarshal(commitRaw, &committed)

	imageURI := ""
	if len(committed.Results) > 0 {
		imageURI = committed.Results[0].URI
	}
	var plugin *struct {
		ImageURI    string `json:"ImageUri"`
		ImageWidth  int    `json:"ImageWidth"`
		ImageHeight int    `json:"ImageHeight"`
		ImageFormat string `json:"ImageFormat"`
	}
	if len(committed.PluginResult) > 0 {
		plugin = &committed.PluginResult[0]
		if imageURI == "" {
			imageURI = plugin.ImageURI
		}
	}
	if imageURI == "" {
		imageURI = storeURI
	}

	width, height, format := info.Width, info.Height, info.Format
	if plugin != nil {
		if plugin.ImageWidth > 0 {
			width = plugin.ImageWidth
		}
		if plugin.ImageHeight > 0 {
			height = plugin.ImageHeight
		}
		if plugin.ImageFormat != "" {
			format = strings.ToLower(plugin.ImageFormat)
		}
	}

	return map[string]any{
		"type":       1,
		"identifier": newUUID(),
		"image": map[string]any{
			"name": "image." + format,
			"uri":  imageURI,
			"image_ori": map[string]any{
				"url": "", "width": width, "height": height,
				"format": format, "url_formats": map[string]any{},
			},
		},
		"parse_state":   0,
		"review_state":  1,
		"upload_status": 1,
		"progress":      100,
		"src":           "",
	}, nil
}

// safeStoreURI 校验对象路径。
//
// 两道检查，缺一不可：
//  1. 只允许安全字符（字符白名单挡不住 ".."，因为点本身是合法字符）
//  2. 任何一段都不能是 ".."（防路径穿越）
func safeStoreURI(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") {
		return false
	}
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '.' || r == '/' || r == '~' || r == '-'
		if !ok {
			return false
		}
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// putToTOS 把字节直传到 TOS。
func putToTOS(ctx context.Context, host, storeURI, auth string, acct *Account, img []byte) error {
	u := "https://" + host + "/upload/v1/" + storeURI
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(img))
	if err != nil {
		return err
	}
	req.Header.Set("Content-CRC32", crc32Hex(img))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", auth)
	req.Header.Set("Connection", "close")
	// X-Storage-U 是 TOS 的租户标识，有就带
	if uid := strings.TrimSpace(acct.BotID); uid != "" && strings.HasPrefix(uid, "u") {
		req.Header.Set("X-Storage-U", uid)
	}

	client := HTTPClient
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("图片上传至 TOS 失败: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("图片上传至 TOS 失败（HTTP %d）", resp.StatusCode)
	}
	return nil
}

// crc32Hex 返回大写的 8 位 CRC32 十六进制。
func crc32Hex(b []byte) string {
	return strings.ToUpper(fmt.Sprintf("%08x", crc32.ChecksumIEEE(b)))
}

// imagexCall 调 imagex API（带 AWS S3 V4 签名）。
func imagexCall(ctx context.Context, tok uploadToken, host, action string, extra map[string]string, body []byte, method string) ([]byte, error) {
	query := map[string]string{
		"Action":  action,
		"Version": imagexVersion,
	}
	for k, v := range extra {
		query[k] = v
	}

	headers := signS3V4(tok, method, host, "/", query, body, time.Now())

	// 拼查询串（key 排序，值百分号编码）
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var qs strings.Builder
	for i, k := range keys {
		if i > 0 {
			qs.WriteByte('&')
		}
		qs.WriteString(pctEncode(k))
		qs.WriteByte('=')
		qs.WriteString(pctEncode(query[k]))
	}

	u := "https://" + host + "/?" + qs.String()
	var reader io.Reader
	if method != http.MethodGet {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Connection", "close")
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
	}

	client := HTTPClient
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("imagex %s 失败（HTTP %d）: %s", action, resp.StatusCode, truncateStr(string(raw), 200))
	}
	// 检查 ResponseMetadata.Error
	var meta struct {
		ResponseMetadata struct {
			Error *struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error"`
		} `json:"ResponseMetadata"`
	}
	if json.Unmarshal(raw, &meta) == nil && meta.ResponseMetadata.Error != nil {
		return nil, fmt.Errorf("imagex %s 报错 %s: %s", action,
			meta.ResponseMetadata.Error.Code, meta.ResponseMetadata.Error.Message)
	}
	return raw, nil
}

// signS3V4 按 AWS Signature V4 算签名头。
func signS3V4(tok uploadToken, method, host, path string, query map[string]string, body []byte, now time.Time) map[string]string {
	amzDate := now.UTC().Format("20060102T150405Z")
	shortDate := amzDate[:8]
	payloadHash := sha256Hex(body)

	// 参与签名的基础头（必须排序）
	baseHeaders := map[string]string{
		"host":       host,
		"x-amz-date": amzDate,
	}
	if tok.SessionToken != "" {
		baseHeaders["x-amz-security-token"] = tok.SessionToken
	}
	hKeys := make([]string, 0, len(baseHeaders))
	for k := range baseHeaders {
		hKeys = append(hKeys, k)
	}
	sort.Strings(hKeys)

	var canonicalHeaders, signedHeaders strings.Builder
	for i, k := range hKeys {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(baseHeaders[k])
		canonicalHeaders.WriteByte('\n')
		if i > 0 {
			signedHeaders.WriteByte(';')
		}
		signedHeaders.WriteString(k)
	}

	// 查询串（排序 + 编码）
	qKeys := make([]string, 0, len(query))
	for k := range query {
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	var canonicalQuery strings.Builder
	for i, k := range qKeys {
		if i > 0 {
			canonicalQuery.WriteByte('&')
		}
		canonicalQuery.WriteString(pctEncode(k))
		canonicalQuery.WriteByte('=')
		canonicalQuery.WriteString(pctEncode(query[k]))
	}

	canonicalRequest := strings.ToUpper(method) + "\n" + path + "\n" + canonicalQuery.String() +
		"\n" + canonicalHeaders.String() + "\n" + signedHeaders.String() + "\n" + payloadHash

	scope := shortDate + "/" + imagexRegion + "/" + imagexServiceName + "/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonicalRequest))

	kDate := hmacSHA256([]byte("AWS4"+tok.SecretKey), shortDate)
	kRegion := hmacSHA256(kDate, imagexRegion)
	kService := hmacSHA256(kRegion, imagexServiceName)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	out := map[string]string{
		"x-amz-date":           amzDate,
		"x-amz-content-sha256": payloadHash,
		"Authorization": "AWS4-HMAC-SHA256 Credential=" + tok.AccessKey + "/" + scope +
			", SignedHeaders=" + signedHeaders.String() + ", Signature=" + signature,
	}
	if tok.SessionToken != "" {
		out["x-amz-security-token"] = tok.SessionToken
	}
	return out
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// pctEncode 按 RFC 3986 做百分号编码（AWS 签名要求，空格是 %20 不是 +）。
func pctEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~'
		if ok {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// apiJSON 带 cookie 调一个 JSON API。
//
// pathOrURL 可以是路径（会拼上公共查询参数）或完整 URL。
func apiJSON(ctx context.Context, acct *Account, pathOrURL string, body []byte) ([]byte, error) {
	url := pathOrURL
	if strings.HasPrefix(pathOrURL, "/") {
		url = buildURL(acct, pathOrURL, nil)
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, reader)
	if err != nil {
		return nil, err
	}
	for k, vs := range standardHeaders(acct, "application/json") {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")

	client := HTTPClient
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, mapUpstreamError(resp.StatusCode, raw)
	}
	// 拆 {"code":0,"data":{...}} 外壳
	var env struct {
		Code *float64        `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &env) == nil && env.Code != nil {
		if *env.Code != 0 {
			return nil, fmt.Errorf("豆包接口报错 code=%v", *env.Code)
		}
		if len(env.Data) > 0 && string(env.Data) != "null" {
			return env.Data, nil
		}
	}
	return raw, nil
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// 确保 net/url 被用到（保留 import 以便将来做更严格的 URL 校验）
var _ = url.Parse
