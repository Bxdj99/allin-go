package gateway

import (
	"os"
	"strings"
	"testing"
)

// 登录状态页必须存在，且带浮条 + 轮询 + 打开上游按钮。
// 这是「浮条跟随到登录标签页」的载体。
func TestAuthStatusPageExists(t *testing.T) {
	raw, err := os.ReadFile("web/auth-status.html")
	if err != nil {
		t.Fatalf("缺少登录状态页 web/auth-status.html: %v", err)
	}
	s := string(raw)
	for _, need := range []string{
		`id="bar"`, `id="lfText"`, `lf-dot`,           // 浮条
		`id="btnOpen"`, `window.open(loginUrl`,        // 打开上游登录页
		`/api/auth/`, `/poll?flowId=`,                 // 轮询状态
		`allin.pendingLogin.v1`, `allin_key`,          // 从面板接参数
		`setInterval(check, 3000)`,                    // 定时刷新
	} {
		if !strings.Contains(s, need) {
			t.Errorf("登录状态页缺少 %q", need)
		}
	}
}

// panel.go 应 embed 并提供 /auth-status 路由。
func TestAuthStatusRoute(t *testing.T) {
	panel, _ := os.ReadFile("panel.go")
	if !strings.Contains(string(panel), "web/auth-status.html") {
		t.Error("panel.go 未 embed web/auth-status.html")
	}
	if !strings.Contains(string(panel), "handleAuthStatus") {
		t.Error("panel.go 缺 handleAuthStatus")
	}
	srv, _ := os.ReadFile("server.go")
	if !strings.Contains(string(srv), `HandleFunc("/auth-status"`) {
		t.Error("server.go 未注册 /auth-status 路由")
	}
}
