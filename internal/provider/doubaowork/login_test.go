package doubaowork

import (
	"strings"
	"testing"
)

// Cookie 解析：带不带 "Cookie:" 前缀都认
func TestParseCookieHeader(t *testing.T) {
	m := parseCookieHeader("sessionid=abc; ttwid=xyz; other=1")
	if m["sessionid"] != "abc" || m["ttwid"] != "xyz" || m["other"] != "1" {
		t.Errorf("解析不对: %v", m)
	}
	// 带前缀
	m2 := parseCookieHeader("Cookie: sessionid=abc; ttwid=xyz")
	if m2["sessionid"] != "abc" {
		t.Errorf("带 Cookie: 前缀应能解析，实际 %v", m2)
	}
	// 大小写
	m3 := parseCookieHeader("cookie: sessionid=abc")
	if m3["sessionid"] != "abc" {
		t.Errorf("小写前缀应能解析，实际 %v", m3)
	}
}

// 含换行的键值对必须丢弃（防 header 注入）
func TestParseCookieHeaderRejectsNewline(t *testing.T) {
	m := parseCookieHeader("good=1; bad=va\r\nlue; good2=2")
	if _, has := m["bad"]; has {
		t.Error("含换行的键值对应被丢弃")
	}
	if m["good"] != "1" || m["good2"] != "2" {
		t.Errorf("正常项应保留: %v", m)
	}
}

// 规范化：必须有 sessionid 或 sessionid_ss
func TestNormalizeCookie(t *testing.T) {
	// 有 sessionid
	if _, err := normalizeCookie("sessionid=abc; ttwid=1"); err != nil {
		t.Errorf("有 sessionid 应通过: %v", err)
	}
	// 有 sessionid_ss
	if _, err := normalizeCookie("sessionid_ss=abc"); err != nil {
		t.Errorf("有 sessionid_ss 应通过: %v", err)
	}
	// 都没有
	_, err := normalizeCookie("ttwid=1; other=2")
	if err == nil {
		t.Fatal("没有 sessionid 应报错")
	}
	if !strings.Contains(err.Error(), "sessionid") {
		t.Errorf("错误信息应提到 sessionid，实际 %v", err)
	}
	// 空
	if _, err := normalizeCookie(""); err == nil {
		t.Error("空 Cookie 应报错")
	}
}

// 规范化后的串要稳定（同样输入同样输出）
func TestNormalizeCookieStable(t *testing.T) {
	a, _ := normalizeCookie("b=2; a=1; sessionid=x")
	b, _ := normalizeCookie("sessionid=x; a=1; b=2")
	if a != b {
		t.Errorf("顺序不同但内容相同，应得到一样的结果:\n  %q\n  %q", a, b)
	}
}

// 设备标识抽取
func TestClientInfoFromCookie(t *testing.T) {
	cookie := "sessionid=s; device_id=123; web_id=456; tea_uuid=789; s_v_web_id=fp1; ttwid=tw1"
	info := clientInfoFromCookie(cookie)
	if info["deviceId"] != "123" {
		t.Errorf("deviceId=%v", info["deviceId"])
	}
	if info["webId"] != "456" {
		t.Errorf("webId=%v", info["webId"])
	}
	if info["teaUuid"] != "789" {
		t.Errorf("teaUuid=%v", info["teaUuid"])
	}
	if info["fingerprint"] != "fp1" {
		t.Errorf("fingerprint=%v", info["fingerprint"])
	}
	if info["ttwid"] != "tw1" {
		t.Errorf("ttwid=%v", info["ttwid"])
	}
}

// 缺 web_id 时退回 device_id
func TestClientInfoFallback(t *testing.T) {
	info := clientInfoFromCookie("device_id=123")
	if info["webId"] != "123" {
		t.Errorf("缺 web_id 应退回 device_id，实际 %v", info["webId"])
	}
	if info["teaUuid"] != "123" {
		t.Errorf("缺 tea_uuid 应退回 device_id，实际 %v", info["teaUuid"])
	}
}

// isNumeric：全数字且不以 0 开头
func TestIsNumeric(t *testing.T) {
	ok := []string{"1", "123", "9999999"}
	for _, s := range ok {
		if !isNumeric(s) {
			t.Errorf("%q 应判为数字", s)
		}
	}
	bad := []string{"", "0", "0123", "12a", "a12", "-1", "1.5"}
	for _, s := range bad {
		if isNumeric(s) {
			t.Errorf("%q 不该判为数字", s)
		}
	}
}
