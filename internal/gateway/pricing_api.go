package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// 价目配置接口：与 Manager 的 GET/PUT /api/settings/pricing 对齐。
// 模块里价目覆盖存在配置文件的 server.pricingOverride（JSON 字符串），
// 这样能跟着配置文件走 guard.sh 的落盘流程，不另开写盘路径。

func (s *Server) currentPricingOverride() string {
	if cfg := s.store.Snapshot(); cfg != nil {
		return cfg.Server.PricingOverride
	}
	return pricingOverrideRaw()
}

func (s *Server) handlePricing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.fail(w, http.StatusMethodNotAllowed, "只支持 GET")
		return
	}
	out := pricingDescribe(time.Now())
	out["override"] = s.currentPricingOverride()
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePricingSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		s.fail(w, http.StatusMethodNotAllowed, "只支持 POST")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		s.fail(w, http.StatusBadRequest, "读取请求体失败")
		return
	}
	var in struct {
		Override string `json:"override"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		s.fail(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	raw := strings.TrimSpace(in.Override)
	if raw != "" {
		// 保存前先试解析一次：坏 JSON 直接拒绝，免得面板显示「已保存」
		// 但下次读取时又悄悄退回内置价目。
		if err := json.Unmarshal([]byte(raw), &pricingTable{}); err != nil {
			s.fail(w, http.StatusBadRequest, "自定义价目不是合法 JSON："+err.Error())
			return
		}
	}
	cfg := s.store.Snapshot()
	if cfg == nil {
		s.fail(w, http.StatusInternalServerError, "配置未加载")
		return
	}
	cfg.Server.PricingOverride = raw
	if err := s.store.Save(cfg); err != nil {
		s.fail(w, http.StatusInternalServerError, "保存配置失败："+err.Error())
		return
	}
	setPricingOverride(raw)
	out := pricingDescribe(time.Now())
	out["override"] = raw
	writeJSON(w, http.StatusOK, out)
}
