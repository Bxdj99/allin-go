package gateway

import (
	"net/http"
	"strings"
	"time"

	"allin/internal/config"
)

// 账号 JSON 导入/导出。
//
// 对齐上游 1.2.41 的「账号 JSON 文件」功能：一个文件装多个供应商的多个账号，
// 方便换机迁移、朋友之间分享账号池（文件本身含凭据，别外传）。
//
// 格式（与 config.json 里的 providers.accounts 同构）：
//
//	{
//	  "exportedAt": 1794690000,
//	  "version": 1,
//	  "accounts": [
//	    {"providerId": "workbuddy", "id": "...", "name": "...", "access": "...", "uid": "..."}
//	  ]
//	}

// handleAccountsExport 导出全部账号（或指定供应商的）。
//
//	GET /api/accounts/export?providerId=可选
func (s *Server) handleAccountsExport(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()
	want := strings.TrimSpace(r.URL.Query().Get("providerId"))

	type row struct {
		ProviderID string `json:"providerId"`
		ID         string `json:"id"`
		Name       string `json:"name,omitempty"`
		Type       string `json:"type,omitempty"`
		Access     string `json:"access,omitempty"`
		Refresh    string `json:"refresh,omitempty"`
		UID        string `json:"uid,omitempty"`
		Domain     string `json:"domain,omitempty"`
		Realm      string `json:"realm,omitempty"`
		DeviceID   string `json:"deviceId,omitempty"`
		MachineID  string `json:"machineId,omitempty"`
		PublicKey  string `json:"publicKey,omitempty"`
		PrivateKey string `json:"privateKey,omitempty"`
		// Expires 是 access token 到期毫秒。带上它，导入后自动续期巡检
		// 才能知道什么时候该刷。
		Expires int64 `json:"expires,omitempty"`
		Enabled *bool `json:"enabled,omitempty"`
	}
	var rows []row
	for _, p := range cfg.Providers {
		if p == nil {
			continue
		}
		if want != "" && p.ID != want {
			continue
		}
		for _, a := range p.Accounts {
			if a == nil {
				continue
			}
			rows = append(rows, row{
				ProviderID: p.ID, ID: a.ID, Name: a.Name, Type: a.Type,
				Access: a.Access, Refresh: a.Refresh, UID: a.UID,
				Domain: a.Domain, Realm: a.Realm,
				DeviceID: a.DeviceID, MachineID: a.MachineID,
				PublicKey: a.PublicKey, PrivateKey: a.PrivateKey,
				Expires: a.Expires,
				Enabled: a.Enabled,
			})
		}
	}
	// 没有 accounts 字段时也导出 provider 级别的 apiKey
	type providerKeys struct {
		ProviderID string `json:"providerId"`
		APIKey     string `json:"apiKey,omitempty"`
	}
	var keys []providerKeys
	for _, p := range cfg.Providers {
		if p == nil || p.APIKey == "" {
			continue
		}
		if want != "" && p.ID != want {
			continue
		}
		keys = append(keys, providerKeys{ProviderID: p.ID, APIKey: p.APIKey})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"version":      1,
		"exportedAt":   time.Now().Unix(),
		"accounts":     rows,
		"providerKeys": keys,
		"note":         "文件包含凭据，不要外传",
	})
}

// handleAccountsImport 导入账号。
//
//	POST /api/accounts/import  {"accounts":[...], "providerKeys":[...], "mode":"merge"}
//
// mode:
//
//	merge  与现有账号合并（同 ID 覆盖，无则追加）——默认
//	skip   同 ID 已存在就跳过
func (s *Server) handleAccountsImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "只支持 POST"})
		return
	}
	var in struct {
		Mode     string `json:"mode"`
		Accounts []struct {
			ProviderID  string `json:"providerId"`
			ID          string `json:"id"`
			Name        string `json:"name"`
			Type        string `json:"type"`
			Access      string `json:"access"`
			AccessToken string `json:"accessToken"`
			AccessSnake string `json:"access_token"`
			Refresh     string `json:"refresh"`
			RefreshAlt  string `json:"refreshToken"`
			RefreshSnk  string `json:"refresh_token"`
			UID         string `json:"uid"`
			Domain      string `json:"domain"`
			Realm       string `json:"realm"`
			DeviceID    string `json:"deviceId"`
			MachineID   string `json:"machineId"`
			PublicKey   string `json:"publicKey"`
			PrivateKey  string `json:"privateKey"`
			Expires     int64  `json:"expires"`
			Enabled     *bool  `json:"enabled"`
		} `json:"accounts"`
		ProviderKeys []struct {
			ProviderID string `json:"providerId"`
			APIKey     string `json:"apiKey"`
		} `json:"providerKeys"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败: " + err.Error()})
		return
	}
	mode := strings.TrimSpace(in.Mode)
	if mode == "" {
		mode = "merge"
	}
	if mode != "merge" && mode != "skip" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "mode 只能是 merge / skip"})
		return
	}

	cfg := s.store.Snapshot()
	added, updated, skipped := 0, 0, 0

	for _, na := range in.Accounts {
		if strings.TrimSpace(na.ProviderID) == "" || strings.TrimSpace(na.Access) == "" {
			skipped++
			continue
		}
		p := cfg.FindProvider(na.ProviderID)
		if p == nil {
			// 供应商不存在就建一个（kind 按 id 猜一个合理值）
			p = &config.Provider{
				ID: na.ProviderID, Name: na.ProviderID,
				Kind: guessKind(na.ProviderID),
			}
			cfg.Providers = append(cfg.Providers, p)
		}
		id := strings.TrimSpace(na.ID)
		if id == "" {
			id = p.ID + "-" + shortID()
		}
		// 找现有
		var target *config.Account
		for _, a := range p.Accounts {
			if a != nil && a.ID == id {
				target = a
				break
			}
		}
		if target != nil {
			if mode == "skip" {
				skipped++
				continue
			}
			updated++
		} else {
			// 同 ID 没找到，再按身份字段判一次重（account_pool_policy.go）。
			//
			// 2026-11-30 补：这个文件之前是死代码。问题很实际 ——
			// 同一个账号换手机重新登录、从备份恢复、或从另一台设备导出，
			// ID 会变，但 uid / email / 凭据材料是同一份。
			// 只按 ID 判重会把它导成第二条记录：选号时以为有两个号，
			// 余额也重复计算，实际只有一个。
			candidate := &config.Account{
				ID: id, Name: na.Name, Type: na.Type, AddedAt: time.Now().UnixMilli(),
				UID: na.UID, Domain: na.Domain, Realm: na.Realm, DeviceID: na.DeviceID,
				Access:  firstNonEmptyStr(na.Access, na.AccessToken, na.AccessSnake),
				Refresh: firstNonEmptyStr(na.Refresh, na.RefreshAlt, na.RefreshSnk),
			}
			if merged, isNew, aerr := AddOrUpdateAccount(p.Accounts, candidate, p.ID); aerr == nil && !isNew {
				target = merged
				updated++
			} else if aerr != nil {
				// 身份有歧义：不猜，按新账号处理但记日志
				p.Accounts = append(p.Accounts, candidate)
				target = candidate
				added++
			} else {
				// AddOrUpdateAccount 的 append 只作用在它收到的 slice 副本上，
				// 不会写回 p.Accounts。这里必须由持有 slice 的调用方插入，
				// 否则接口报 added，账号其实没进配置。
				p.Accounts = append(p.Accounts, candidate)
				target = candidate
				added++
			}
		}
		// 覆盖字段（空值不动原有）
		if na.Name != "" {
			target.Name = na.Name
		}
		if na.Type != "" {
			target.Type = na.Type
		}
		// 兼容 App 导出的几种别名写法
		access := firstNonEmptyStr(na.Access, na.AccessToken, na.AccessSnake)
		if access != "" {
			target.Access = access
		}
		refresh := firstNonEmptyStr(na.Refresh, na.RefreshAlt, na.RefreshSnk)
		if refresh != "" {
			target.Refresh = refresh
		}
		if na.UID != "" {
			target.UID = na.UID
		}
		if na.Domain != "" {
			target.Domain = na.Domain
		}
		if na.Realm != "" {
			target.Realm = na.Realm
		}
		if na.DeviceID != "" {
			target.DeviceID = na.DeviceID
		}
		if na.MachineID != "" {
			target.MachineID = na.MachineID
		}
		if na.PublicKey != "" {
			target.PublicKey = na.PublicKey
		}
		if na.PrivateKey != "" {
			target.PrivateKey = na.PrivateKey
		}
		if na.Expires != 0 {
			target.Expires = na.Expires
		}
		if na.Enabled != nil {
			target.Enabled = na.Enabled
		}
	}

	// provider 级 key
	for _, nk := range in.ProviderKeys {
		if strings.TrimSpace(nk.ProviderID) == "" || strings.TrimSpace(nk.APIKey) == "" {
			continue
		}
		p := cfg.FindProvider(nk.ProviderID)
		if p == nil {
			p = &config.Provider{ID: nk.ProviderID, Name: nk.ProviderID, Kind: guessKind(nk.ProviderID)}
			cfg.Providers = append(cfg.Providers, p)
		}
		p.APIKey = nk.APIKey
	}

	if err := s.store.Save(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败: " + err.Error()})
		return
	}
	// 导入进来的账号是新的凭据，之前基于旧凭据的冷却/需重登标记必须清掉，
	// 否则换了好 token 也选不中。
	for _, na := range in.Accounts {
		pid := strings.TrimSpace(na.ProviderID)
		id := strings.TrimSpace(na.ID)
		if pid == "" || id == "" {
			continue
		}
		s.pool.MarkNeedRelogin(pid, id, false)
		s.pool.Reset(pid, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "added": added, "updated": updated, "skipped": skipped,
		"hint": "已写入配置，立即生效",
	})
}

// guessKind 按供应商 id 猜协议类型（导入时遇到未注册的供应商用）。
func guessKind(id string) string {
	switch {
	case strings.Contains(id, "workbuddy"):
		return "workbuddy"
	case strings.Contains(id, "trae"):
		return "trae"
	case strings.Contains(id, "copilot"):
		return "copilot"
	case strings.Contains(id, "codex"):
		return "codex"
	case strings.Contains(id, "deepseek") && strings.Contains(id, "web"):
		return "deepseek-web"
	case strings.Contains(id, "qoder"):
		return "qoder"
	case strings.Contains(id, "raccoon"):
		return "raccoon"
	case strings.Contains(id, "loomy"):
		return "loomy"
	case strings.Contains(id, "cline"):
		return "cline"
	case strings.Contains(id, "minimax"):
		return "minimax"
	case strings.Contains(id, "catpaw"):
		return "catpaw"
	case strings.Contains(id, "wenxin"):
		return "wenxin"
	case strings.Contains(id, "antigravity"):
		return "antigravity"
	case strings.Contains(id, "anthropic"):
		return "anthropic"
	default:
		return "openai"
	}
}

// firstNonEmptyStr 返回第一个非空字符串。
func firstNonEmptyStr(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
