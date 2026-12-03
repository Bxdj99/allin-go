package doubaowork

import (
	"net/url"
	"strings"
	"time"
)

// 豆包所有 /alice/* 接口都必须带的一整套查询参数。
//
// 2026-12-03 实测：不带这些参数，任何接口都回
//
//	{"code":1,"message":"invalid param"}  或
//	{"code":710010202,"message":"common invalid param"}
//
// 看起来像「参数写错了」，其实是「缺了公共查询参数」。
// 上游 Java 版把这些写在 buildUrl 里，每个请求都拼上去。
const (
	doubaoAID       = "497858" // 豆包 Web 的应用 id
	doubaoVersion   = "20800"
	doubaoPkgType   = "release_version"
	doubaoWebPlatfm = "browser"
)

// buildURL 拼出带完整查询参数的接口地址。
//
// extra 是接口自己的额外参数（如 campaign detail 的 campaign_group_code）。
func buildURL(acct *Account, path string, extra map[string]string) string {
	origin := acct.origin()
	base := strings.TrimRight(origin, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	q := url.Values{}
	// —— 公共参数（缺一不可） ——
	q.Set("aid", doubaoAID)
	q.Set("real_aid", doubaoAID)
	q.Set("device_platform", "web")
	q.Set("doubao_device_platform", "web")
	q.Set("version_code", doubaoVersion)
	q.Set("language", "zh")
	q.Set("samantha_web", "1")
	q.Set("use-olympus-account", "1")
	q.Set("pkg_type", doubaoPkgType)
	q.Set("web_platform", doubaoWebPlatfm)

	// —— 设备标识（从 Cookie 里来，有就带） ——
	if acct != nil {
		ci := clientInfoFromCookie(acct.Cookie)
		if v := ci["webId"]; v != "" {
			q.Set("web_id", v)
		}
		if v := ci["deviceId"]; v != "" {
			q.Set("device_id", v)
		}
		if v := ci["teaUuid"]; v != "" {
			q.Set("tea_uuid", v)
		}
		if v := ci["fingerprint"]; v != "" {
			q.Set("fp", v)
		}
		if v := ci["ttwid"]; v != "" {
			q.Set("ttwid", v)
		}
		q.Set("tz_name", time.Local.String())
		if c := acct.Country; c != "" {
			q.Set("region", c)
			q.Set("sys_region", c)
		}
	}

	// —— 接口自己的参数 ——
	for k, v := range extra {
		if v != "" {
			q.Set(k, v)
		}
	}

	return base + path + "?" + q.Encode()
}
