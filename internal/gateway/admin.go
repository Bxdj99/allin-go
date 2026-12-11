package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"allin/internal/config"
	"allin/internal/provider"
	"allin/internal/provider/workbuddy"
)

// handleStatus 返回网关运行状态。
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()
	providers := 0
	accounts := 0
	for _, p := range cfg.Providers {
		if p != nil && p.IsEnabled() {
			providers++
			accounts += len(p.Accounts)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"uptimeSec":  int64(time.Since(s.started).Seconds()),
		"requests":   s.requests.Load(),
		"errors":     s.errors.Load(),
		"switches":   s.switches.Load(),
		"providers":  providers,
		"accounts":   accounts,
		"models":     len(provider.ModelList(cfg)),
		"configPath": s.store.Path(),
		// listen 是配置文件里的监听地址；面板拿它拼客户端连接信息（不写死 3425）
		"listen": net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port)),
		"host":   cfg.Server.Host,
		"port":   cfg.Server.Port,
	})
}

// handleConfig 读/写配置。GET 返回脱敏视图，POST 落盘。
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.store.Snapshot().Redacted())
	case http.MethodPost, http.MethodPut:
		pricingCfgMu.Lock()
		defer pricingCfgMu.Unlock()
		// 全量配置写入也走统一的有界读取：裸 LimitReader 会把「超过 8 MiB」
		// 静默截断，随后报成 JSON 语法错误，且不参与进程内存预算。
		ing := ReadIngressBody(r, maxBodyBytes)
		if !ing.OK() {
			msg := ing.Message
			if msg == "" {
				msg = "读取失败"
			}
			s.fail(w, ing.Status, msg)
			return
		}
		raw := append([]byte(nil), ing.Body...)
		ing.Close()
		_ = r.Body.Close()
		cur := s.store.Snapshot()
		// 严格 JSON 校验（strict_json.go）。
		//
		// 2026-11-30 补：这个文件之前是死代码 —— Go 的 json.Unmarshal
		// 会静默接受重复键（只留最后一个值），
		// 于是 {"authKey":"safe","authKey":"attacker"} 这种包在不同解析器
		// 上能读出不同结果（JSON 走私）。上游明确拒绝，这里对齐。
		if serr := ValidateStrictJSON(string(raw)); serr != nil {
			s.fail(w, http.StatusBadRequest,
				"配置 JSON 不合法（重复键 / 前导零 / 未转义控制字符 / 嵌套过深）: "+serr.Error())
			return
		}
		// 先看顶层键是否存在：整份替换时，漏掉 providers 与「显式清空」
		// 在 Go 解码后长得一模一样（都是 nil）。前者必须拒绝，后者要允许。
		// groups / apiKeys 是 omitempty，面板回传时可能整个缺失，
		// 缺了应保留原值，而不是悄悄清空。
		var top map[string]json.RawMessage
		if err := json.Unmarshal(raw, &top); err != nil {
			s.fail(w, http.StatusBadRequest, "配置不是合法 JSON: "+err.Error())
			return
		}
		if _, ok := top["providers"]; !ok {
			s.fail(w, http.StatusBadRequest,
				"配置缺少 providers 字段；如果确实要清空供应商，请显式提交 \"providers\": []")
			return
		}
		var incoming config.Config
		if err := json.Unmarshal(raw, &incoming); err != nil {
			s.fail(w, http.StatusBadRequest, "配置不是合法 JSON: "+err.Error())
			return
		}
		// 缺失的可选顶层字段保留原值（面板 GET 回来的脱敏视图本来就会省略空数组）。
		if _, ok := top["groups"]; !ok {
			incoming.Groups = cur.Groups
		}
		if _, ok := top["apiKeys"]; !ok {
			incoming.APIKeys = cur.APIKeys
		}
		if _, ok := top["routing"]; !ok {
			incoming.Routing = cur.Routing
		}
		if _, ok := top["setup"]; !ok {
			incoming.Setup = cur.Setup
		}
		if _, ok := top["middleware"]; !ok {
			incoming.Middleware = cur.Middleware
		}
		if _, ok := top["privacy"]; !ok {
			incoming.Privacy = cur.Privacy
		}
		// 口令留空表示不修改（脱敏视图里是掩码，原样回传不该把口令写坏）
		if incoming.Server.AuthKey == "" || strings.Contains(incoming.Server.AuthKey, "...") {
			incoming.Server.AuthKey = cur.Server.AuthKey
			incoming.Server.AuthKeyOrigin = cur.Server.AuthKeyOrigin
		}
		if incoming.Server.Port == 0 {
			incoming.Server.Port = cur.Server.Port
		}
		if incoming.Server.Host == "" {
			incoming.Server.Host = cur.Server.Host
		}
		// 供应商/账号的密钥同样要防"掩码写回"：面板拿到的是脱敏视图，
		// 用户只改端口时会把整份视图原样回传，这里把掩码值还原成真实值。
		mergeMaskedSecrets(cur, &incoming)
		// 价目覆盖只由 /api/pricing/set 维护。旧设置页回传的整份配置通常
		// 没有这个字段，不能因此把已经保存的价目清空。
		if incoming.Server.PricingOverride == "" {
			incoming.Server.PricingOverride = cur.Server.PricingOverride
		}
		if err := s.store.Save(&incoming); err != nil {
			s.fail(w, http.StatusInternalServerError, "保存失败: "+err.Error())
			return
		}
		// 配置落盘后同步发布价目，避免内存估价器和磁盘配置长期不一致。
		setPricingOverride(incoming.Server.PricingOverride)
		resp := map[string]any{"ok": true, "restartNeeded": incoming.Server.Port != cur.Server.Port}
		// 主文件写成功但模块副本没同步时明确告知：重启后可能回退。
		if merr := s.store.MirrorError(); merr != "" {
			resp["mirrorWarning"] = "配置已写入运行目录，但模块副本同步失败：" + merr
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 GET/POST"})
	}
}

// handleWorkBuddyCheckin 对 WorkBuddy 供应商下的所有账号做一次每日签到。
//
// 上游协议（实测）：
//
//	POST {origin}/v2/billing/meter/daily-checkin   body {}
//	→ {"code":0,"data":{"credit":100,"streak_days":35,"is_streak_day":false}}
//	→ {"code":10001,"msg":"今天已签到，请明天再来"}
//
// origin：国内 workbuddy → https://copilot.tencent.com，国际 → https://www.workbuddy.ai
func (s *Server) handleWorkBuddyCheckin(w http.ResponseWriter, r *http.Request) {
	dry := r.Method == http.MethodGet
	if !dry && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST 签到 / GET 查状态"})
		return
	}

	cfg := s.store.Snapshot()
	// 允许 body 里指定 provider / accountId
	var opt struct {
		Provider  string `json:"provider"`
		AccountID string `json:"accountId"`
	}
	if !dry && r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&opt)
	}
	pid := strings.TrimSpace(opt.Provider)
	if pid == "" {
		pid = r.URL.Query().Get("provider")
	}

	targets := []string{}
	if pid != "" {
		targets = append(targets, pid)
	} else {
		for _, p := range cfg.Providers {
			if p != nil && (p.ID == "workbuddy" || p.ID == "workbuddy-ai") {
				targets = append(targets, p.ID)
			}
		}
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "total": 0, "succeeded": 0, "already": 0, "failed": 0,
			"results": []any{},
			"note":    "配置里没有 workbuddy / workbuddy-ai 供应商",
		})
		return
	}

	var results []map[string]any
	var ok, already, failed, skipped, staleFlag int
	// 签到结果先记下来，最后按「账号代次」条件合并。
	// 不能直接改发起时的快照再整份保存：签到要跨网络几十秒，
	// 期间用户可能删号或重新登录，整份回写会把新凭据覆盖掉。
	type pendingCheckin struct {
		providerID string
		accountID  string
		rev        int64
		date       string
		outcome    string
		credit     int
		streak     int
	}
	var pending []pendingCheckin
	changed := false

	for _, target := range targets {
		p := cfg.FindProvider(target)
		if p == nil {
			results = append(results, map[string]any{"provider": target, "ok": false, "error": "供应商不存在"})
			failed++
			continue
		}
		origin := "https://copilot.tencent.com"
		if p.ID == "workbuddy-ai" {
			origin = "https://www.workbuddy.ai"
		}
		if p.BaseURL != "" {
			// baseUrl 一般带 /v1，签到路径在根上
			origin = strings.TrimSuffix(strings.TrimSuffix(p.BaseURL, "/v1"), "/")
		}

		for _, a := range p.Accounts {
			if a == nil {
				continue
			}
			row := map[string]any{"provider": p.ID, "accountId": a.ID, "name": a.Name}
			if !a.IsEnabled() {
				row["ok"] = false
				row["skipped"] = "disabled"
				results = append(results, row)
				skipped++
				continue
			}
			if a.UID == "" || a.Key() == "" {
				row["ok"] = false
				row["skipped"] = "no_credential"
				results = append(results, row)
				skipped++
				continue
			}
			if opt.AccountID != "" && a.ID != opt.AccountID {
				continue
			}
			if dry {
				row["ok"] = true
				row["checkinDate"] = a.CheckinDate
				row["checkinOutcome"] = a.CheckinOutcome
				results = append(results, row)
				continue
			}

			credit, streak, outcome, err := s.doCheckin(origin, a)
			row["outcome"] = outcome
			if err != nil {
				row["ok"] = false
				row["error"] = err.Error()
				if outcome == "stale_flag" {
					staleFlag++
				}
				failed++
			} else {
				row["ok"] = true
				row["credit"] = credit
				row["streakDays"] = streak
				if outcome == "already" {
					already++
				} else {
					ok++
				}
				// 回填签到记录（已签到也记，避免下次白打一次上游）
				pending = append(pending, pendingCheckin{
					providerID: p.ID,
					accountID:  a.ID,
					rev:        a.Rev,
					date:       today(),
					outcome:    outcome,
					credit:     credit,
					streak:     streak,
				})
				changed = true
			}
			results = append(results, row)
			time.Sleep(1200 * time.Millisecond) // 节流，避免连续请求被风控
		}
	}

	if changed {
		err := s.store.Update(func(fresh *config.Config) error {
			for _, r := range pending {
				p := fresh.FindProvider(r.providerID)
				if p == nil {
					continue
				}
				for _, a := range p.Accounts {
					if a == nil || a.ID != r.accountID {
						continue
					}
					// 同 ID 已换代（重新登录/替换凭据）：这份签到结果不属于它。
					// rev=0 表示旧配置尚无代次，按兼容语义接受。
					if r.rev != 0 && a.Rev != r.rev {
						continue
					}
					a.CheckinDate = r.date
					a.CheckinOutcome = r.outcome
					a.CheckinCredit = r.credit
					a.CheckinStreak = r.streak
				}
			}
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"ok": false, "error": "签到已完成但配置落盘失败: " + err.Error(), "results": results,
			})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        failed == 0,
		"dryRun":    dry,
		"total":     len(results),
		"succeeded": ok,
		"already":   already,
		"failed":    failed,
		"skipped":   skipped,
		"staleFlag": staleFlag,
		"results":   results,
	})
}

// doCheckin 对单个账号执行签到。
func (s *Server) doCheckin(origin string, a *config.Account) (credit, streak int, outcome string, err error) {
	url := strings.TrimRight(origin, "/") + "/v2/billing/meter/daily-checkin"
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader("{}"))
	if err != nil {
		return 0, 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+a.Key())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-CodeBuddy-Request", "1")
	req.Header.Set("X-User-Id", a.UID)
	domain := a.Domain
	if domain == "" {
		domain = "copilot.tencent.com"
	}
	req.Header.Set("X-Domain", domain)
	req.Header.Set("Accept-Language", "zh-CN")

	client := &http.Client{Timeout: 40 * time.Second, Transport: provider.HTTPClient.Transport}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[CHECKIN] %s 网络错误: %v", a.ID, err)
		return 0, 0, "network", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	// 签到是自动任务的核心，失败时必须留下上游原话，否则只能猜。
	// 线上踩过：连续 4 天日志里只有 checkin:failed，没有任何响应体，
	// 根因完全无从判断。这里把状态码与响应体（截断）打进日志。
	// 响应体里可能含账号标识，但不含 token —— token 只在请求头里。
	log.Printf("[CHECKIN] %s http=%d body=%s", a.ID, resp.StatusCode, truncate(string(raw), 400))

	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Credit     int  `json:"credit"`
			StreakDays int  `json:"streak_days"`
			IsStreak   bool `json:"is_streak_day"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			log.Printf("[CHECKIN] %s 凭据失效 http=%d", a.ID, resp.StatusCode)
			return 0, 0, "sign_in_required", fmt.Errorf("凭据失效（HTTP %d）", resp.StatusCode)
		}
		log.Printf("[CHECKIN] %s 响应非 JSON http=%d", a.ID, resp.StatusCode)
		return 0, 0, "bad_response", fmt.Errorf("上游返回非 JSON（HTTP %d）", resp.StatusCode)
	}
	if env.Code == 0 {
		log.Printf("[CHECKIN] %s ok credit=%d streak=%d", a.ID, env.Data.Credit, env.Data.StreakDays)
		return env.Data.Credit, env.Data.StreakDays, "ok", nil
	}
	// 10001「签到活动未开启或已过期」= 这个号根本没有签到活动，不是故障。
	//
	// 2026-12-02 实测（国际号 wb-51f7de3a）：
	//   POST /v2/billing/meter/daily-checkin      → {"code":10001,"msg":"签到活动未开启或已过期"}
	//   POST /v2/billing/meter/checkin-status     → {"active":false,"start_time":"","end_time":"",
	//                                               "activity_name":"","daily_credit":0,...}
	// 两个接口互相印证：活动本身没开。
	//
	// 这种要报 inactive（不是 failed，也不是 unknown）——
	// 报 failed 会让面板显示红色错误、还会让调度反复重试；
	// 报 unknown 会让它一直「结果未确认」。事实是「没得签」，一天一次就够。
	if strings.Contains(env.Msg, "活动未开启") || strings.Contains(env.Msg, "已过期") {
		log.Printf("[CHECKIN] %s 无签到活动 code=%d msg=%q", a.ID, env.Code, env.Msg)
		return 0, 0, "inactive", fmt.Errorf("%s", env.Msg)
	}
	if strings.Contains(env.Msg, "已签到") || strings.Contains(strings.ToLower(env.Msg), "already") {
		// 10001「今天已签到，请明天再来」不能直接当成功：
		// 上游对「今天压根没签过、但状态位已被占」也回这句（实测同一时刻
		// 一个新号返回 code:0 +100，一个旧号返回 10001 且 heatmap 当天 score=0）。
		// 直接判 already 会把「没签到」写进 checkinDate，面板显示「今日已签」
		// 而积分并未到账，且当天不会再重试。
		// 这里用 heatmap 当日 score 交叉验证：有分才算真已签，无分说明状态位
		// 与事实不符，降级为 failed（不写 checkinDate，允许下一轮重试）。
		if scored, known := heatmapTodayScored(origin, a); known && !scored {
			log.Printf("[CHECKIN] %s stale_flag（上游说已签但 heatmap score=0）code=%d msg=%q", a.ID, env.Code, env.Msg)
			return 0, 0, "stale_flag", fmt.Errorf("上游返回「已签到」但当天无签到记录（heatmap score=0），已视为未签到")
		}
		// 10001 的 data 是空的，credit/streak 全是零值。streak 这里补查一次，
		// 否则「连登 0 天」会写进配置，面板看起来像连登断了。
		if env.Data.StreakDays == 0 {
			if days := streakDays(origin, a); days > 0 {
				env.Data.StreakDays = days
			}
		}
		return env.Data.Credit, env.Data.StreakDays, "already", nil
	}
	log.Printf("[CHECKIN] %s rejected code=%d msg=%q", a.ID, env.Code, env.Msg)
	return 0, 0, "rejected", fmt.Errorf("%s", env.Msg)
}

// heatmapTodayScored 查 heatmap 当天是否已有签到得分（score > 0）。
//
// known=false 表示查询失败或当天没有 cell —— 调用方拿不到结论时应保持原有
// 判断，不能因为查不到就推翻上游的「已签到」。
func heatmapTodayScored(origin string, a *config.Account) (scored, known bool) {
	url := strings.TrimRight(origin, "/") + "/activity/growth/heatmap"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return false, false
	}
	req.Header.Set("Authorization", "Bearer "+a.Key())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-CodeBuddy-Request", "1")
	req.Header.Set("X-User-Id", a.UID)
	domain := a.Domain
	if domain == "" {
		domain = "copilot.tencent.com"
	}
	req.Header.Set("X-Domain", domain)
	client := &http.Client{Timeout: 20 * time.Second, Transport: provider.HTTPClient.Transport}
	resp, err := client.Do(req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var env struct {
		Data struct {
			Cells []struct {
				Date  string `json:"date"`
				Score int    `json:"score"`
			} `json:"cells"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false, false
	}
	todayStr := time.Now().In(workbuddy.CSTZone()).Format("2006-01-02")
	for _, cell := range env.Data.Cells {
		if len(cell.Date) >= 10 && cell.Date[:10] == todayStr {
			return cell.Score > 0, true
		}
	}
	return false, false
}

// streakDays 查当前连登天数，用于 10001 响应缺 data 时补值。
// 查不到返回 0，调用方按「未知」处理。
func streakDays(origin string, a *config.Account) int {
	url := strings.TrimRight(origin, "/") + "/activity/growth/streak"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+a.Key())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-CodeBuddy-Request", "1")
	req.Header.Set("X-User-Id", a.UID)
	domain := a.Domain
	if domain == "" {
		domain = "copilot.tencent.com"
	}
	req.Header.Set("X-Domain", domain)
	client := &http.Client{Timeout: 20 * time.Second, Transport: provider.HTTPClient.Transport}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var env struct {
		Data struct {
			Streak struct {
				Days int `json:"days"`
			} `json:"streak"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0
	}
	return env.Data.Streak.Days
}

func today() string {
	return time.Now().In(workbuddy.CSTZone()).Format("2006-01-02")
}

// mergeMaskedSecrets 把 incoming 中被掩码（或留空）的敏感字段还原成 cur 里的真实值。
//
// 背景：GET /api/config 返回的是脱敏视图（apiKey / access / refresh 变成 "abc123...wxyz"），
// 而 Store.Save 是整份替换。面板在「设置」里只改端口/口令时会把整份视图回传，
// 若不还原，密钥就会被写成掩码串，等于把凭据弄坏。留空同样按"不修改"处理，
// 与 Server.AuthKey 的既有语义保持一致。
func mergeMaskedSecrets(cur, incoming *config.Config) {
	if incoming == nil || cur == nil {
		return
	}
	for _, p := range incoming.Providers {
		if p == nil {
			continue
		}
		old := cur.FindProvider(p.ID)
		if old == nil {
			continue
		}
		if maskedOrEmpty(p.APIKey) {
			p.APIKey = old.APIKey
		}
		for _, a := range p.Accounts {
			if a == nil {
				continue
			}
			var oa *config.Account
			for _, x := range old.Accounts {
				if x != nil && x.ID == a.ID {
					oa = x
					break
				}
			}
			if oa == nil {
				continue
			}
			if maskedOrEmpty(a.Access) {
				a.Access = oa.Access
			}
			if maskedOrEmpty(a.Refresh) {
				a.Refresh = oa.Refresh
			}
		}
	}
}

// maskedOrEmpty 判断一个字段值是不是"脱敏串或空"，这两种都表示调用方没打算改它。
func maskedOrEmpty(v string) bool {
	return v == "" || strings.Contains(v, "...")
}

// handleAccounts 导出账号池的健康状态（成功数、失败数、冷却剩余）。
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"accounts": s.pool.Snapshot(),
	})
}
