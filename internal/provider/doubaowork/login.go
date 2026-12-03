package doubaowork

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// 豆包工作登录（贴 Cookie）。
//
// 与其它供应商不同：豆包没有 OAuth / 扫码 / 设备码流程，
// 只能让用户在浏览器登录后把 Cookie 整段复制过来。
// 所以「登录」= 校验 Cookie → 拉用户信息 → 建账号。
//
// 校验两道（缺一不可）：
//   1. /passport/account/info/v2/  确认登录态有效、不是游客
//   2. /alice/user/launch          拿 botId、country、campaignGroup
// 第 2 步的 campaignGroup 决定签到活动，拿不到就退回默认场景。

// LoginInfo 是校验通过后得到的账号信息。
type LoginInfo struct {
	UID           string
	Name          string
	BotID         string
	Country       string
	CampaignGroup string
	// Cookie 是规范化后的完整 cookie 串。
	Cookie string
	// ClientInfo 是设备标识（deviceId/webId/teaUuid/fingerprint/ttwid）。
	ClientInfo map[string]string
	// Ttwid 是上游签发的 ttwid（launch 里可能比 Cookie 里的新）。
	Ttwid string
}

// LoginWithCookie 校验 Cookie 并返回账号信息。
func LoginWithCookie(ctx context.Context, rawCookie, preferredName string) (*LoginInfo, error) {
	cookie, err := normalizeCookie(rawCookie)
	if err != nil {
		return nil, err
	}
	acct := &Account{Cookie: cookie}
	origin := acct.origin()

	// ① 校验登录态
	var infoParams = "?account_sdk_source=web&sdk_version=2.2.5"
	raw, err := apiJSON(ctx, acct, origin+"/passport/account/info/v2/"+infoParams, []byte("{}"))
	if err != nil {
		return nil, fmt.Errorf("Cookie 校验失败: %w", err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("账号信息格式无效: %w", err)
	}
	// 上游多套了一层 data：{"data":{"user_id":...,"screen_name":...},"message":"success"}
	// 直接在顶层找 user_id 会永远拿不到（2026-12-03 实测踩到）。
	identity := envelope
	if d, ok := envelope["data"].(map[string]any); ok {
		identity = d
	}

	uid := strOr(identity["user_id_str"], "")
	if uid == "" {
		if v, ok := numOf(identity["user_id"]); ok && v > 0 {
			uid = fmt.Sprintf("%d", int64(v))
		}
	}
	if visitor, _ := identity["is_visitor_account"].(bool); visitor {
		return nil, fmt.Errorf("这是游客账号，请先在浏览器登录豆包再复制 Cookie")
	}
	if uid == "" || uid == "0" {
		return nil, fmt.Errorf("豆包登录态无效（没拿到 user_id），请重新登录后复制完整 Cookie")
	}

	// ② 拉 launch 信息
	//
	// 关键：设备标识（web_id / ttwid）经常**只在 launch 返回里**，Cookie 里没有。
	// 上游 Java 版登录时会从这里补齐并回填到账号，之后每次请求都带上。
	// 不补的话，豆包会把请求判成「缺少有效设备标识」，
	// 返回 710022004 rate limited + decision.type=verify（滑块验证），
	// 看起来像反爬，实际是自己没带设备标识（2026-12-03 实测）。
	botID := FallbackBot
	country := ""
	campaignGroup := ""
	launchWebID := ""
	launchTtwid := ""
	if raw, err := apiJSON(ctx, acct, origin+"/alice/user/launch", []byte("{}")); err == nil {
		var launch map[string]any
		if json.Unmarshal(raw, &launch) == nil {
			if b := strOr(launch["assistant_bot_id"], ""); b != "" && isNumeric(b) {
				botID = b
			}
			country = strOr(launch["country"], "")
			if ug, ok := launch["ug_campaign_info"].(map[string]any); ok {
				campaignGroup = strOr(ug["campaign_group_code"], "")
			}
			// web_id / ttwid 可能在顶层，也可能在 config 里
			launchWebID = strOr(launch["web_id"], "")
			launchTtwid = strOr(launch["ttwid"], "")
			if lcfg, ok := launch["config"].(map[string]any); ok {
				if launchWebID == "" {
					launchWebID = strOr(lcfg["web_id"], "")
				}
				if launchTtwid == "" {
					launchTtwid = strOr(lcfg["ttwid"], "")
				}
			}
		}
	}

	// 把从 launch 拿到的设备标识合并进 ClientInfo，并写回 Cookie。
	ci := clientInfoFromCookie(cookie)
	if launchWebID != "" && isNumeric(launchWebID) {
		if ci["webId"] == "" {
			ci["webId"] = launchWebID
		}
		if ci["deviceId"] == "" {
			ci["deviceId"] = launchWebID
		}
		if ci["teaUuid"] == "" {
			ci["teaUuid"] = launchWebID
		}
	}
	if launchTtwid != "" && ci["ttwid"] == "" {
		ci["ttwid"] = launchTtwid
	}
	// 设备标识同时追加到 Cookie 里，这样 buildURL 从 Cookie 也能取到。
	cookie = mergeCookie(cookie, map[string]string{
		"web_id":    ci["webId"],
		"device_id": ci["deviceId"],
		"tea_uuid":  ci["teaUuid"],
		"ttwid":     ci["ttwid"],
	})

	// ③ 名字
	name := strOr(identity["screen_name"], "")
	if name == "" {
		name = strOr(identity["name"], "")
	}
	if name == "" {
		name = strings.TrimSpace(preferredName)
	}
	if name == "" {
		tail := uid
		if len(tail) > 4 {
			tail = tail[len(tail)-4:]
		}
		name = "豆包-" + tail
	}

	return &LoginInfo{
		UID: uid, Name: name, BotID: botID,
		Country: country, CampaignGroup: campaignGroup,
		Cookie:     cookie,
		ClientInfo: ci,
		Ttwid:      ci["ttwid"],
	}, nil
}

// normalizeCookie 规范化 Cookie 串并校验必填项。
func normalizeCookie(raw string) (string, error) {
	m := parseCookieHeader(raw)
	if len(m) == 0 {
		return "", fmt.Errorf("Cookie 为空或格式不对（应为 a=1; b=2 或整段 Cookie: 头）")
	}
	// 必须有 sessionid 或 sessionid_ss，否则一定没登录
	if m["sessionid"] == "" && m["sessionid_ss"] == "" {
		return "", fmt.Errorf("Cookie 里缺少 sessionid 或 sessionid_ss，请登录后复制完整 Cookie（不要只复制部分）")
	}
	// 重组（顺序稳定，便于日志比对）
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// 简单排序，不引 sort 包
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[i] > keys[j] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	var b strings.Builder
	for _, k := range keys {
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(k)
		b.WriteString("=")
		b.WriteString(m[k])
	}
	return b.String(), nil
}

// parseCookieHeader 把 "a=1; b=2" 或 "Cookie: a=1; b=2" 解析成 map。
//
// 含换行的键值对直接丢弃（防止 header 注入）。
func parseCookieHeader(raw string) map[string]string {
	out := map[string]string{}
	if raw == "" {
		return out
	}
	s := strings.TrimSpace(raw)
	// 去掉可能带的 "Cookie:" 前缀
	if len(s) >= 7 && strings.EqualFold(s[:7], "cookie:") {
		s = strings.TrimSpace(s[7:])
	}
	for _, part := range strings.Split(s, ";") {
		eq := strings.Index(part, "=")
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(part[:eq])
		val := strings.TrimSpace(part[eq+1:])
		if name == "" {
			continue
		}
		if strings.ContainsAny(name, "\r\n") || strings.ContainsAny(val, "\r\n") {
			continue
		}
		out[name] = val
	}
	return out
}

// clientInfoFromCookie 从 Cookie 里抽设备标识。
func clientInfoFromCookie(cookie string) map[string]string {
	m := parseCookieHeader(cookie)
	out := map[string]string{}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v := m[k]; v != "" && isNumeric(v) {
				return v
			}
		}
		return ""
	}
	deviceID := pick("device_id", "deviceid", "s_v_web_id_number")
	webID := pick("web_id", "webid")
	if webID == "" {
		webID = deviceID
	}
	if deviceID == "" {
		deviceID = webID
	}
	teaUUID := pick("tea_uuid", "user_unique_id", "uuid")
	if teaUUID == "" {
		teaUUID = deviceID
	}
	if deviceID != "" {
		out["deviceId"] = deviceID
	}
	if webID != "" {
		out["webId"] = webID
	}
	if teaUUID != "" {
		out["teaUuid"] = teaUUID
	}
	if fp := m["s_v_web_id"]; fp != "" {
		out["fingerprint"] = fp
	} else if fp := m["fp"]; fp != "" {
		out["fingerprint"] = fp
	}
	if tw := m["ttwid"]; tw != "" {
		out["ttwid"] = tw
	}
	return out
}

// isNumeric 判断是否全数字且非 0 开头。
func isNumeric(s string) bool {
	if s == "" || s[0] == '0' {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// 确保 http 包被用到（apiJSON 内部用）
var _ = http.MethodPost

// mergeCookie 把若干键值合并进 Cookie 串（已存在的不覆盖，空的跳过）。
//
// 用途：把从 launch 拿到的设备标识补进 Cookie，这样 buildURL 统一从
// Cookie 取即可，不必再单独传一遍。
func mergeCookie(cookie string, add map[string]string) string {
	m := parseCookieHeader(cookie)
	changed := false
	for k, v := range add {
		if v == "" {
			continue
		}
		if _, has := m[k]; has {
			continue
		}
		m[k] = v
		changed = true
	}
	if !changed {
		return cookie
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[i] > keys[j] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	var b strings.Builder
	for _, k := range keys {
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(k)
		b.WriteString("=")
		b.WriteString(m[k])
	}
	return b.String()
}
