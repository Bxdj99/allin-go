package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"allin/internal/config"
	"allin/internal/provider/workbuddy"
)

var (
	wbFlowsMu sync.Mutex
	wbFlows   = map[string]*workbuddy.LoginFlow{}
)

// handleWorkBuddyStart 申请一个 WorkBuddy 登录态，返回授权地址。
//
//	POST /api/auth/workbuddy/start  {"provider":"workbuddy"}
func (s *Server) handleWorkBuddyStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 POST"})
		return
	}
	var body struct {
		Provider string `json:"provider"`
	}
	_ = decodeJSON(r, &body)
	pid := body.Provider
	if pid == "" {
		pid = "workbuddy"
	}
	if pid != "workbuddy" && pid != "workbuddy-ai" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "provider 只能是 workbuddy 或 workbuddy-ai"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	flow, err := workbuddy.StartLogin(ctx, pid)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	wbFlowsMu.Lock()
	wbFlows[flow.State] = flow
	wbFlowsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"flowId":   flow.State,
		"url":      flow.AuthURL,
		"provider": pid,
		"deadline": flow.Deadline.Unix(),
		"hint":     "在浏览器打开 url 用手机号登录 WorkBuddy，然后轮询 poll",
	})
}

// handleWorkBuddyPoll 轮询登录结果，成功后把账号写入配置。
//
//	GET /api/auth/workbuddy/poll?flowId=<state>
func (s *Server) handleWorkBuddyPoll(w http.ResponseWriter, r *http.Request) {
	flowID := r.URL.Query().Get("flowId")
	if flowID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 flowId"})
		return
	}
	wbFlowsMu.Lock()
	flow := wbFlows[flowID]
	wbFlowsMu.Unlock()
	if flow == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "登录流不存在或已过期"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	acc, err := workbuddy.PollLogin(ctx, flow)
	if err != nil {
		if err == workbuddy.ErrPending {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "pending"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "failed", "error": err.Error()})
		return
	}

	wbFlowsMu.Lock()
	delete(wbFlows, flowID)
	wbFlowsMu.Unlock()

	// 写入配置
	cfg := s.store.Snapshot()
	prov := cfg.FindProvider(flow.Provider)
	if prov == nil {
		// 新建供应商时不要预填模型名。
		//
		// 2026-12-02 修：原来给国际版也塞了国内站的 {"glm-5.3","deepseek-v4.1-flash","hy3"}，
		// 于是面板上看着「有 3 个模型」，实际全是猜的 —— 国际站的目录端点与国内站
		// 不同（/v3/config、/console/enterprises/... 都回 404 Route Not Found），
		// 这几个名字从来没被国际站确认过。预填假模型比空列表更糟：
		// 用户以为能选，一调就 11128，排查方向全错。
		//
		// 正确做法是留空，让用户点「同步模型目录」去拉真实清单；
		// 拉不到就是拉不到，面板会显示 0 个，一眼看得见。
		prov = &config.Provider{
			ID: flow.Provider, Name: "WorkBuddy", Kind: "workbuddy",
			BaseURL: "https://copilot.tencent.com/v1",
		}
		if flow.Provider == "workbuddy-ai" {
			prov.Name = "WorkBuddy 国际版"
			prov.BaseURL = "https://www.workbuddy.ai/v1"
		}
		cfg.Providers = append(cfg.Providers, prov)
	}
	var replaced bool
	for i, a := range prov.Accounts {
		if a != nil && a.UID == acc.UID {
			prov.Accounts[i] = wbToConfig(acc, flow.Provider)
			replaced = true
			break
		}
	}
	if !replaced {
		prov.Accounts = append(prov.Accounts, wbToConfig(acc, flow.Provider))
	}
	if err := s.store.Save(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "登录成功但保存失败: " + err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"status":   "done",
		"account":  acc.Name,
		"provider": flow.Provider,
		"hint":     "已写入配置，模型名可用 " + flow.Provider + "/glm-5.3",
	})
}

// wbToConfig 把登录结果转成配置账号。
//
// realm 必须显式写：国际号只能靠它（或 domain 里的 workbuddy.ai）被认出来。
//
// 2026-12-02 修：原来只写 Domain，realm 留空。域名恰好对上时能凑合，
// 但目录同步拿的 origin 来自 provider 的 baseUrl（优先级高于账号 realm），
// 一旦国际号落在 baseUrl 是 copilot.tencent.com 的 provider 下，
// 就会拿国际号去打国内站的目录接口 —— 一个模型都拉不到，表现成「刷不出模型」。
// 现在两个都写，IsGlobal() 任一路径都能命中。
func wbToConfig(a *workbuddy.LoginAccount, providerID string) *config.Account {
	enabled := true
	realm := "cn"
	if providerID == "workbuddy-ai" || strings.Contains(strings.ToLower(a.Domain), "workbuddy.ai") {
		realm = "global"
	}
	domain := a.Domain
	if domain == "" {
		if realm == "global" {
			domain = "www.workbuddy.ai"
		} else {
			domain = "copilot.tencent.com"
		}
	}
	return &config.Account{
		ID:      "wb-" + a.UID,
		Name:    a.Name,
		Type:    "token",
		Enabled: &enabled,
		Access:  a.Access,
		Refresh: a.Refresh,
		UID:     a.UID,
		Domain:  domain,
		Realm:   realm,
	}
}
