package trae

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

// uid 必须能从 Cloud-IDE-JWT 的 data.id 解出来。
//
// 背景：调用 Trae 接口要带 x-uid 头，上游靠它认账号。
// 缺了它，上游不报「缺参数」，而是回
//
//	{"code":4011,"message":"your requests have exceeded the rate limit"}
//
// 一个极具误导性的假限流 —— 会让人以为是出口 IP 或账号被限流，
// 白花几个小时换号换 IP（实测过）。
//
// token 的载荷长这样，uid 嵌在 data.id 里：
//
//	{"data":{"id":"1395729147112923","type":"user"},"exp":..,"iat":..}
func makeToken(claims map[string]any) string {
	payload, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding.EncodeToString(payload)
	return "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9." + enc + ".sig"
}

func TestUIDFromTokenDataID(t *testing.T) {
	tok := makeToken(map[string]any{
		"data": map[string]any{"id": "1395729147112923", "type": "user"},
		"exp":  1797078901,
	})
	if got := UIDFromToken(tok); got != "1395729147112923" {
		t.Errorf("应从 data.id 取到 uid，实际 %q", got)
	}
}

// 顶层字段也要兼容（不同版本/不同来源的 token 形态可能不同）
func TestUIDFromTokenTopLevel(t *testing.T) {
	tok := makeToken(map[string]any{"UID": "top-uid"})
	if got := UIDFromToken(tok); got != "top-uid" {
		t.Errorf("顶层 UID 应可用，实际 %q", got)
	}
	// 顶层优先于 data.id
	tok2 := makeToken(map[string]any{
		"uid":  "top-uid",
		"data": map[string]any{"id": "nested-id"},
	})
	if got := UIDFromToken(tok2); got != "top-uid" {
		t.Errorf("顶层应优先，实际 %q", got)
	}
}

// 异常输入一律返回空串，不能 panic。
func TestUIDFromTokenGarbage(t *testing.T) {
	cases := []string{
		"",
		"nodots",
		"a.b",
		"a.!!!invalid!!!.c",
		makeToken(map[string]any{"data": "不是对象"}),
		makeToken(map[string]any{}),
	}
	for _, tok := range cases {
		if got := UIDFromToken(tok); got != "" {
			t.Errorf("输入 %q 应返回空串，实际 %q", tok, got)
		}
	}
}

// 带 padding 的 base64 也要能解（有些实现会补 =）
func TestUIDFromTokenPadded(t *testing.T) {
	payload, _ := json.Marshal(map[string]any{
		"data": map[string]any{"id": "abc123"},
	})
	enc := base64.URLEncoding.EncodeToString(payload) // 带 padding
	tok := "h." + enc + ".s"
	if got := UIDFromToken(tok); got != "abc123" {
		t.Errorf("带 padding 的 token 应能解，实际 %q", got)
	}
}
