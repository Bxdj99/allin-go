package doubaowork

import (
	"strings"
	"testing"
)

// PNG 头嗅探
func TestSniffPNG(t *testing.T) {
	// 最小 PNG 头：签名 + IHDR 宽高
	b := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 13,
		0x49, 0x48, 0x44, 0x52, 0, 0, 1, 0, 0, 0, 0, 200}
	info := sniffImage(b)
	if info == nil {
		t.Fatal("应识别为 png")
	}
	if info.Format != "png" || info.Mime != "image/png" {
		t.Errorf("格式不对: %+v", info)
	}
	if info.Width != 256 || info.Height != 200 {
		t.Errorf("尺寸不对: %dx%d", info.Width, info.Height)
	}
}

// JPEG 头嗅探（含 SOF0）
func TestSniffJPEG(t *testing.T) {
	b := []byte{0xFF, 0xD8, // SOI
		0xFF, 0xE0, 0x00, 0x10, // APP0 len 16
		0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0xFF, 0xC0, 0x00, 0x11, 0x08, // SOF0, len, precision
		0x01, 0x90, // height 400
		0x02, 0x58, // width 600
		0x03, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	info := sniffImage(b)
	if info == nil {
		t.Fatal("应识别为 jpeg")
	}
	if info.Format != "jpeg" {
		t.Errorf("format=%v", info.Format)
	}
	if info.Width != 600 || info.Height != 400 {
		t.Errorf("尺寸不对: %dx%d", info.Width, info.Height)
	}
}

// GIF 头嗅探
func TestSniffGIF(t *testing.T) {
	b := []byte("GIF89a" + string([]byte{0x40, 0x01, 0xF0, 0x00}) + "rest")
	info := sniffImage(b)
	if info == nil || info.Format != "gif" {
		t.Fatalf("应识别为 gif: %+v", info)
	}
	if info.Width != 320 || info.Height != 240 {
		t.Errorf("尺寸不对: %dx%d", info.Width, info.Height)
	}
}

// WebP 头嗅探
func TestSniffWebP(t *testing.T) {
	b := []byte("RIFF" + string([]byte{0, 0, 0, 0}) + "WEBP" + "VP8 ")
	info := sniffImage(b)
	if info == nil || info.Format != "webp" {
		t.Fatalf("应识别为 webp: %+v", info)
	}
}

// 不认识的格式返回 nil
func TestSniffUnknown(t *testing.T) {
	if info := sniffImage([]byte("this is not an image at all")); info != nil {
		t.Errorf("不该识别: %+v", info)
	}
	if info := sniffImage([]byte{1, 2, 3}); info != nil {
		t.Error("太短不该识别")
	}
}

// 路径安全校验
func TestSafeStoreURI(t *testing.T) {
	ok := []string{"abc/def.jpg", "a_b-c.d~e/1.png"}
	for _, s := range ok {
		if !safeStoreURI(s) {
			t.Errorf("%q 应被接受", s)
		}
	}
	bad := []string{"abc/../etc/passwd", "a b.jpg", "a\\b", "a;b", "a|b"}
	for _, s := range bad {
		if safeStoreURI(s) {
			t.Errorf("%q 应被拒绝", s)
		}
	}
}

// S3 V4 签名：结构与关键字段
func TestSignS3V4(t *testing.T) {
	tok := uploadToken{AccessKey: "AKIDTEST", SecretKey: "SECRET", SessionToken: "SESSTOK"}
	q := map[string]string{"Action": "ApplyImageUpload", "Version": imagexVersion}
	h := signS3V4(tok, "GET", "example.com", "/", q, nil, mustTime("2026-12-03T10:00:00Z"))

	if h["x-amz-date"] != "20261203T100000Z" {
		t.Errorf("x-amz-date=%v", h["x-amz-date"])
	}
	if h["x-amz-security-token"] != "SESSTOK" {
		t.Errorf("session token 没带上")
	}
	auth := h["Authorization"]
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDTEST/20261203/cn-north-1/imagex/aws4_request") {
		t.Errorf("Credential 段不对: %s", auth)
	}
	if !strings.Contains(auth, "SignedHeaders=host;x-amz-date;x-amz-security-token") {
		t.Errorf("SignedHeaders 不对: %s", auth)
	}
	if !strings.Contains(auth, "Signature=") {
		t.Errorf("缺 Signature: %s", auth)
	}
	// payload hash 应是空体的 sha256
	if h["x-amz-content-sha256"] != sha256Hex(nil) {
		t.Error("payload hash 不对")
	}
}

// 无 session token 时不该带那个头
func TestSignS3V4NoSessionToken(t *testing.T) {
	tok := uploadToken{AccessKey: "AK", SecretKey: "SK"}
	h := signS3V4(tok, "GET", "h", "/", nil, nil, mustTime("2026-12-03T10:00:00Z"))
	if _, has := h["x-amz-security-token"]; has {
		t.Error("不该带 session token")
	}
	if strings.Contains(h["Authorization"], "x-amz-security-token") {
		t.Error("SignedHeaders 不该含 session token")
	}
}

// 签名对同样输入是确定性的
func TestSignS3V4Deterministic(t *testing.T) {
	tok := uploadToken{AccessKey: "AK", SecretKey: "SK"}
	now := mustTime("2026-12-03T10:00:00Z")
	a := signS3V4(tok, "GET", "h", "/", map[string]string{"A": "1"}, nil, now)
	b := signS3V4(tok, "GET", "h", "/", map[string]string{"A": "1"}, nil, now)
	if a["Authorization"] != b["Authorization"] {
		t.Error("同样输入签名应一致")
	}
}

// CRC32 格式
func TestCRC32Hex(t *testing.T) {
	got := crc32Hex([]byte("hello"))
	if len(got) != 8 {
		t.Errorf("应是 8 位，实际 %q", got)
	}
	if strings.ToUpper(got) != got {
		t.Errorf("应大写，实际 %q", got)
	}
}

// 百分号编码：空格是 %20 不是 +
func TestPctEncode(t *testing.T) {
	cases := map[string]string{
		"abc":       "abc",
		"a b":       "a%20b",
		"a+b":       "a%2Bb",
		"a/b":       "a%2Fb",
		"中文":        "%E4%B8%AD%E6%96%87",
		"a~b_c-d.e": "a~b_c-d.e",
	}
	for in, want := range cases {
		if got := pctEncode(in); got != want {
			t.Errorf("pctEncode(%q)=%q，期望 %q", in, got, want)
		}
	}
}
