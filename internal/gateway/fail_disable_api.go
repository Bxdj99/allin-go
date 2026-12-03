package gateway

import (
	"net/http"
	"time"

)

// 失败自动禁用的配置与查看接口。
//
//	GET  /api/fail-disable              当前开关、时长、生效中的禁用列表
//	POST /api/fail-disable {action:...}  set / clear / clearAll
//
// 面板「路由」页底部用一个卡片展示，用户能：
//   - 开关自动禁用
//   - 调禁用时长（分钟）
//   - 看到哪些目标正在被禁、还剩多久、什么原因
//   - 手动解除某一条，或一键清空
func (s *Server) handleFailDisable(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.failDisableList(w)
	case http.MethodPost:
		var in struct {
			Action  string `json:"action"`
			Enabled *bool  `json:"enabled"`
			Minutes *int   `json:"minutes"`
			Key     string `json:"key"`
		}
		if err := decodeJSON(r, &in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "JSON 解析失败"})
			return
		}
		switch in.Action {
		case "set":
			s.failDisableSet(w, in.Enabled, in.Minutes)
		case "clear":
			ok := failDisable.clear(in.Key)
			writeJSON(w, http.StatusOK, map[string]any{"ok": ok})
		case "clearAll":
			failDisable.clearAll()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未知 action: " + in.Action})
		}
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "不支持的方法"})
	}
}

// failDisableList 返回开关状态、时长与生效中的禁用记录。
func (s *Server) failDisableList(w http.ResponseWriter) {
	cfg := s.store.Snapshot()
	sp := cfg.Server.SwitchPolicyOf()
	now := time.Now()

	entries := failDisable.list()
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		left := int(time.Until(e.Until) / time.Second)
		if left < 0 {
			left = 0
		}
		out = append(out, map[string]any{
			"key":           e.Key,
			"providerId":    e.ProviderID,
			"model":         e.Model,
			"groupId":       e.GroupID,
			"until":         e.Until.Format(time.RFC3339),
			"since":         e.Since.Format(time.RFC3339),
			"untilLocal":    e.Until.Local().Format("2006-01-02 15:04:05"),
			"sinceLocal":    e.Since.Local().Format("2006-01-02 15:04:05"),
			"remainSeconds": left,
			"remainHuman":   humanRemain(left),
			"status":        e.Status,
			"hits":          e.Hits,
			"reason":        e.Reason,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"enabled": sp.FailDisableOnFailureOn(),
		"minutes": sp.FailDisableMinutesValue(),
		"count":   len(out),
		"entries": out,
		"now":     now.Format(time.RFC3339),
	})
}

// failDisableSet 改开关与时长。
func (s *Server) failDisableSet(w http.ResponseWriter, enabled *bool, minutes *int) {
	cfg := s.store.Snapshot()
	sp := cfg.Server.SwitchPolicy
	if enabled != nil {
		v := *enabled
		sp.FailDisableOnFailure = &v
	}
	if minutes != nil {
		m := *minutes
		if m < 1 {
			m = 1
		}
		if m > 24*60 {
			m = 24 * 60
		}
		sp.FailDisableMinutes = &m
	}
	cfg.Server.SwitchPolicy = sp
	if err := s.store.Save(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存失败: " + err.Error()})
		return
	}
	// 关掉开关时顺手清空禁用表：留着也没用，还会在面板上显示一堆
	// 实际已不生效的记录，让人误以为渠道还被禁着。
	if enabled != nil && !*enabled {
		failDisable.clearAll()
	}
	cur := s.store.Snapshot().Server.SwitchPolicyOf()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"enabled": cur.FailDisableOnFailureOn(),
		"minutes": cur.FailDisableMinutesValue(),
	})
}

// humanRemain 把剩余秒数写成「1 小时 3 分」这种。
func humanRemain(sec int) string {
	if sec <= 0 {
		return "已到期"
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	ss := sec % 60
	switch {
	case h > 0 && m > 0:
		return itoa(h) + " 小时 " + itoa(m) + " 分"
	case h > 0:
		return itoa(h) + " 小时"
	case m > 0:
		return itoa(m) + " 分 " + itoa(ss) + " 秒"
	default:
		return itoa(ss) + " 秒"
	}
}
