package gateway

import (
	"embed"
	"net/http"
)

//go:embed web/index.html web/auth-status.html
var webFS embed.FS

// handleIndex 返回内置面板。
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		// 其余路径交给 404，避免误把 API 路径吃掉
		http.NotFound(w, r)
		return
	}
	page, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "面板资源缺失", http.StatusInternalServerError)
		return
	}
	writeHTML(w, page)
}

// handleAuthStatus 返回「登录状态页」：带与面板同款浮条，跟随到登录标签页。
// 它自己开上游登录 URL、轮询 /api/auth/<vendor>/poll 显示实时状态。
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	page, err := webFS.ReadFile("web/auth-status.html")
	if err != nil {
		http.Error(w, "登录状态页资源缺失", http.StatusInternalServerError)
		return
	}
	writeHTML(w, page)
}

func writeHTML(w http.ResponseWriter, page []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(page)
}
