package gateway

import (
	"os"
	"strings"
	"testing"
)

// 登录回调页不能自动导航回面板 —— 那会把承载网关页的标签顶掉
// （2026-12-06 用户实测：网关页被挤掉、浮条消失、感知不到登录完成）。
func TestAuthCallbackDoesNotNavigatePanel(t *testing.T) {
	raw, err := os.ReadFile("provider_auth.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)

	// 主犯：setTimeout + location.href='...6868' 自动跳转必须消失
	if strings.Contains(s, "setTimeout(function(){location.href") {
		t.Error("回调页仍有自动 location.href 跳回面板，会挤掉网关页")
	}
	// 增强：用 postMessage 通知 opener
	if !strings.Contains(s, "postMessage({type:'allin-auth-done'}") {
		t.Error("回调页应 postMessage 通知面板登录完成")
	}
	// 用户主动切回的按钮要在
	if !strings.Contains(s, "切回网关面板") {
		t.Error("回调页应提供用户主动点的「切回网关面板」按钮")
	}
}

// 面板不能在「在浏览器打开」时用同标签 window.location.href 顶掉自己。
func TestPanelLoginOpensNewTab(t *testing.T) {
	s := readPanel(t)
	// btnLoginExt 应走 window.open(_blank)，不再是 window.location.href=url
	if strings.Contains(s, "window.location.href = url;") {
		t.Error("btnLoginExt 还在用同标签跳转，会顶掉网关面板")
	}
	if !strings.Contains(s, "function openAuthStatus(") {
		t.Error("面板应有 openAuthStatus 统一打开登录状态页")
	}
	if !strings.Contains(s, "openAuthStatus(vd, url, lb)") && !strings.Contains(s, "openAuthStatus(vendor") {
		t.Error("登录按钮应走 openAuthStatus 打开带浮条的状态页")
	}
	// 切回面板的即时刷新兜底要在
	if !strings.Contains(s, "function onBackToPanel()") {
		t.Error("面板缺 onBackToPanel 兜底，切回来不会即时查登录态")
	}
	if !strings.Contains(s, "allin-auth-done") {
		t.Error("面板应监听回调页的 postMessage")
	}
}
