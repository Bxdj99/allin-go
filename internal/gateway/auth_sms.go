package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"allin/internal/config"
	"allin/internal/provider/loomy"
)

// 短信验证码登录（目前只有 Loomy 讯飞这一家）。
//
// 流程是两步，和浏览器 OAuth 的「start → poll」不同：
//
//	POST /api/auth/loomy/sendcode  {"phone":"13827377032"}
//	  → {ok, msgid, expire}
//	POST /api/auth/loomy/code      {"phone":"...","code":"123456","msgid":"..."}
//	  → {ok, account, expires}
//
// msgid 必须原样带回来：上游用它把「这条短信」和「这个验证码」绑在一起。
// 服务端也缓存一份，客户端漏传时兜底。

// smsFlowTTL 是验证码流程的存活时间。
//
// 上游 SendCodeExpire 是 300 秒，这里稍长一点，避免用户输码时刚好过期。
const smsFlowTTL = 10 * time.Minute

type smsFlow struct {
	phone   string
	msgid   string
	created time.Time
}

var (
	smsFlowsMu sync.Mutex
	smsFlows   = map[string]*smsFlow{}
)

// handleAuthSendCode 发短信验证码。
func (s *Server) handleAuthSendCode(w http.ResponseWriter, r *http.Request, vendor string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	if vendor != "loomy" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "该供应商不支持短信登录，请走 " + vendor + "/start",
		})
		return
	}

	var in struct {
		Phone string `json:"phone"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + err.Error()})
		return
	}
	phone := strings.TrimSpace(in.Phone)
	if phone == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少手机号"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	msgid, err := loomy.SendCode(ctx, phone)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	norm, _ := loomy.NormalizePhone(phone)
	smsFlowsMu.Lock()
	pruneSMSFlowsLocked()
	smsFlows[norm] = &smsFlow{phone: norm, msgid: msgid, created: time.Now()}
	smsFlowsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"phone":  norm,
		"msgid":  msgid,
		"expire": 300,
		"hint":   "短信已发出。把收到的 6 位验证码连同 msgid 一起 POST 到 /api/auth/loomy/code。",
	})
}

// handleAuthSMSLogin 用验证码换 session 并写入账号。
func (s *Server) handleAuthSMSLogin(w http.ResponseWriter, r *http.Request, vendor string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	if vendor != "loomy" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "该供应商不支持短信登录",
		})
		return
	}

	var in struct {
		Phone string `json:"phone"`
		Code  string `json:"code"`
		MsgID string `json:"msgid"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + err.Error()})
		return
	}
	phone := strings.TrimSpace(in.Phone)
	code := strings.TrimSpace(in.Code)
	msgid := strings.TrimSpace(in.MsgID)

	// 客户端没带 msgid 时用缓存兜底
	if msgid == "" {
		norm, _ := loomy.NormalizePhone(phone)
		smsFlowsMu.Lock()
		if f, ok := smsFlows[norm]; ok && time.Since(f.created) < smsFlowTTL {
			msgid = f.msgid
		}
		smsFlowsMu.Unlock()
	}
	if msgid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "缺少 msgid，请先调 /api/auth/loomy/sendcode",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()

	session, err := loomy.CheckCode(ctx, phone, code, msgid)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	norm, err := loomy.NormalizePhone(phone)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	now := time.Now()
	acc := &loomy.Account{
		ID:        norm,
		Name:      norm,
		Phone:     norm,
		Token:     session,
		ExpiresAt: now.Add(loomy.SessionExpire * time.Second).UnixMilli(),
		AddedAt:   now.UnixMilli(),
	}

	// 立刻用一次真实请求验证 session 可用。
	// Usage 是只读接口（读积分余额），顺便也能确认 session 有效。
	verified := false
	if _, err := loomy.Usage(ctx, acc); err == nil {
		verified = true
	}

	if err := s.saveLoomyAccount(acc); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败: " + err.Error()})
		return
	}

	// 清掉用过的流程
	smsFlowsMu.Lock()
	delete(smsFlows, norm)
	smsFlowsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"account":  acc.ID,
		"name":     acc.Name,
		"phone":    norm,
		"expires":  acc.ExpiresAt,
		"verified": verified,
	})
}

// pruneSMSFlowsLocked 清掉过期流程。调用方必须持有锁。
func pruneSMSFlowsLocked() {
	now := time.Now()
	for k, f := range smsFlows {
		if now.Sub(f.created) > smsFlowTTL {
			delete(smsFlows, k)
		}
	}
}

// saveLoomyAccount 把 Loomy 账号写入配置。
func (s *Server) saveLoomyAccount(acc *loomy.Account) error {
	cfg := s.store.Snapshot()

	var prov *config.Provider
	for _, p := range cfg.Providers {
		if p != nil && p.ID == loomy.ProviderID {
			prov = p
			break
		}
	}
	if prov == nil {
		enabled := true
		prov = &config.Provider{
			ID:      loomy.ProviderID,
			Name:    "讯飞 Loomy",
			Kind:    loomy.ProviderID,
			Enabled: &enabled,
			BaseURL: loomy.GatewayBase,
		}
		cfg.Providers = append(cfg.Providers, prov)
	}

	enabled := true
	replaced := false
	for _, a := range prov.Accounts {
		if a != nil && (a.ID == acc.ID || (acc.Phone != "" && a.UID == acc.Phone)) {
			a.Access = acc.Token
			a.Name = acc.Name
			a.UID = acc.Phone
			a.Expires = acc.ExpiresAt
			a.Enabled = &enabled
			replaced = true
			break
		}
	}
	if !replaced {
		prov.Accounts = append(prov.Accounts, &config.Account{
			ID:      acc.ID,
			Name:    acc.Name,
			Type:    "phone",
			Enabled: &enabled,
			Access:  acc.Token,
			UID:     acc.Phone,
			Expires: acc.ExpiresAt,
			AddedAt: acc.AddedAt,
		})
	}
	return s.store.Save(cfg)
}
