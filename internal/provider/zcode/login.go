package zcode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ZCode 登录：标准 CLI OAuth 设备码流程。
//
// 上游设计要点（照抄）：
//   - 整个登录只需 WebView 负责「让人登录」，其余全在原生侧完成，
//     不需要抓 cookie、不需要本地监听端口。
//   - init 返回 flow_id + authorize_url，然后轮询 poll/{flow_id}。
//   - 回跳地址要**替换**原 authorize_url 里的同名参数，不能追加：
//     原 URL 已带 redirect_uri（指向 cli/callback/zai），
//     追加会变成两个 redirect_uri，页面通常只认第一个。

const (
	pathOAuthInit = "/api/v1/oauth/cli/init"
	pathOAuthPoll = "/api/v1/oauth/cli/poll/"
)

// Flow 是一个进行中的登录流程。
type Flow struct {
	Site         string
	FlowID       string
	Device       string
	PollAuth     string
	Interval     time.Duration
	Deadline     time.Time
	AuthorizeURL string
}

// PollResult 是轮询结果。
type PollResult struct {
	// Status: pending / ready / failed
	Status string
	Error  string
	SignIn *Account
	// Account 是展示用的账号标识（email / name / id）。
	Account string
	// Access 是成功时的 access（key 或 jwt），供展示与兜底。
	Access string
}

var (
	flowsMu sync.Mutex
	flows   = map[string]*Flow{}
)

// Start 发起一个登录流程。
//
// site 传 "zai" 或 "bigmodel"，其它值按 zai 处理。
func Start(ctx context.Context, site string) (*Flow, error) {
	s := "zai"
	if site == "bigmodel" {
		s = "bigmodel"
	}
	f := &Flow{
		Site:     s,
		Device:   newUUID(),
		PollAuth: "Bearer " + randomHex(32),
	}

	env, err := doCall(ctx, "POST", ZCode+pathOAuthInit, f.PollAuth,
		map[string]any{"provider": s}, f.Device, nil)
	if err != nil {
		return nil, fmt.Errorf("ZCode 登录初始化失败: %w", err)
	}
	data, _ := env["data"].(map[string]any)
	if data == nil {
		data = env
	}
	f.FlowID = str(data, "flow_id")
	authorizeURL := str(data, "authorize_url")
	if f.FlowID == "" || authorizeURL == "" {
		return nil, fmt.Errorf("ZCode 没有返回登录页")
	}
	if !strings.HasPrefix(authorizeURL, "https://") {
		return nil, fmt.Errorf("ZCode 返回的登录页地址不合法")
	}

	// 补上回跳地址。
	//
	// 必须替换同名参数而不是追加：原 authorize_url 里已经带了 redirect_uri
	// （指向 cli/callback/zai），追加会变成两个 redirect_uri，页面只认第一个。
	back := ZCode + "/app/oauth/login?redirect=" +
		url.QueryEscape("zcode://oauth/callback") +
		"&app_version=" + AppVersion
	param := "redirect_uri"
	if s == "bigmodel" {
		param = "redirect"
	}
	f.AuthorizeURL = setQueryParam(authorizeURL, param, url.QueryEscape(back))

	intervalSec := 1
	if v, ok := num(data, "poll_interval_sec"); ok && int(v) > 0 {
		intervalSec = int(v)
	}
	f.Interval = time.Duration(intervalSec) * time.Second

	if v, ok := num(data, "expires_at"); ok && v > 0 {
		f.Deadline = time.Unix(int64(v), 0)
	} else {
		f.Deadline = time.Now().Add(5 * time.Minute)
	}

	flowsMu.Lock()
	flows[f.FlowID] = f
	flowsMu.Unlock()
	return f, nil
}

// Poll 轮询一次登录结果。
func Poll(ctx context.Context, flowID string) (*PollResult, error) {
	flowsMu.Lock()
	f := flows[flowID]
	flowsMu.Unlock()
	if f == nil {
		return nil, fmt.Errorf("登录流程不存在或已结束，请重新发起")
	}

	out := &PollResult{}
	if time.Now().After(f.Deadline) {
		dropFlow(flowID)
		out.Status = "failed"
		out.Error = "登录已超时，请重新发起"
		return out, nil
	}

	env, err := doCall(ctx, "GET", ZCode+pathOAuthPoll+escape(f.FlowID),
		f.PollAuth, nil, f.Device, nil)
	if err != nil {
		// 4xx（除 408/429）说明流程废了，其余当网络抖动继续问
		msg := err.Error()
		if strings.Contains(msg, "HTTP 4") &&
			!strings.Contains(msg, "HTTP 408") && !strings.Contains(msg, "HTTP 429") {
			dropFlow(flowID)
			out.Status = "failed"
			out.Error = "ZCode 登录: " + msg
			return out, nil
		}
		out.Status = "pending"
		return out, nil
	}
	data, _ := env["data"].(map[string]any)
	if data == nil {
		data = env
	}

	status := str(data, "status")
	if user, ok := data["user"].(map[string]any); ok {
		out.Account = firstNonEmpty(str(user, "email"), str(user, "name"), str(user, "id"))
	}

	if status == "" || status == "pending" {
		out.Status = "pending"
		return out, nil
	}
	if status == "failed" {
		dropFlow(flowID)
		out.Status = "failed"
		out.Error = "登录被拒绝"
		return out, nil
	}
	if status != "ready" {
		dropFlow(flowID)
		out.Status = "failed"
		out.Error = "未知状态: " + status
		return out, nil
	}

	// ready：取站点 token
	var token string
	if f.Site == "bigmodel" {
		if bm, ok := data["bigmodel"].(map[string]any); ok {
			token = firstNonEmpty(str(bm, "access_token"), str(bm, "accessToken"))
		}
	} else {
		if zai, ok := data["zai"].(map[string]any); ok {
			token = firstNonEmpty(str(zai, "access_token"), str(zai, "accessToken"))
		}
	}
	jwt := str(data, "token")
	if token == "" {
		dropFlow(flowID)
		out.Status = "failed"
		out.Error = "ZCode 没有返回访问令牌"
		return out, nil
	}

	si, err := signedIn(ctx, f.Site, token, jwt, f.Device)
	if err != nil {
		dropFlow(flowID)
		out.Status = "failed"
		out.Error = err.Error()
		return out, nil
	}
	out.SignIn = si
	out.Status = "ready"
	out.Access = firstNonEmpty(si.Key, si.JWT)
	dropFlow(flowID)
	return out, nil
}

// signedIn 把站点 token 换成 API Key。
//
// 流程（对齐上游）：
//  1. Z.ai 的 token 要先换业务令牌（POST /api/auth/z/login）；
//     BigModel 的 token 直接当 Bearer 用。
//  2. GET /api/biz/customer/getCustomerInfo 拿机构与项目。
//  3. 在「默认机构/默认项目」里找或建名为 zcode-api-key 的 Key。
//  4. 读套餐名（失败不影响登录）。
func signedIn(ctx context.Context, site, token, jwt, device string) (*Account, error) {
	apiRoot := ZAIApi
	name := "Z.ai"
	if site == "bigmodel" {
		apiRoot = BigModelApi
		name = "BigModel"
	}

	auth, err := bizAuth(ctx, site, token)
	if err != nil {
		return nil, err
	}

	info, err := doData(ctx, "GET", apiRoot+"/api/biz/customer/getCustomerInfo", auth, nil, "", nil)
	if err != nil {
		return nil, fmt.Errorf("%s 账号: %w", name, err)
	}
	org, project := personalProject(info)
	if org == "" || project == "" {
		return nil, ErrNoProject
	}

	out := &Account{
		Site:   site,
		JWT:    jwt,
		Device: device,
		Base:   (&Account{Site: site}).baseURL(),
	}
	keysURL := apiRoot + "/api/biz/v1/organization/" + escape(org) +
		"/projects/" + escape(project) + "/api_keys"
	key, err := projectKey(ctx, site, keysURL, auth, "zcode-api-key")
	if err != nil {
		return nil, err
	}
	out.Key = key

	// 读套餐名（失败不影响登录）
	if key != "" {
		if subs, err := fetchArray(ctx, apiRoot+"/api/biz/subscription/list", "Bearer "+key); err == nil {
			for _, it := range subs {
				s, ok := it.(map[string]any)
				if !ok {
					continue
				}
				if strings.EqualFold(str(s, "status"), "VALID") {
					out.Plan = str(s, "productName")
					break
				}
			}
		}
	}
	out.Name = firstNonEmpty(out.Plan, name)
	return out, nil
}

// bizAuth 把站点 token 换成业务令牌。
//
// BigModel 的 token 直接当 Bearer；Z.ai 要先 POST /api/auth/z/login。
func bizAuth(ctx context.Context, site, token string) (string, error) {
	if site == "bigmodel" {
		return token, nil
	}
	data, err := doData(ctx, "POST", ZAIApi+"/api/auth/z/login", "",
		map[string]any{"token": token}, "", nil)
	if err != nil {
		return "", fmt.Errorf("Z.ai 登录: %w", err)
	}
	at := str(data, "access_token")
	if at == "" {
		return "", fmt.Errorf("Z.ai 登录: 没有返回业务令牌")
	}
	return "Bearer " + at, nil
}

// personalProject 从 customerInfo 里挑「默认机构 + 默认项目」。
//
// 优先级：
//  1. organizationName 含「默认机构」的，取其中 projectName 含「默认项目」的
//  2. 都没有就取第一个候选作兜底
//
// projectType == "2" 的项目要跳过（上游明确排除）。
func personalProject(info map[string]any) (org, project string) {
	if info == nil {
		return "", ""
	}
	orgs, _ := info["organizations"].([]any)
	if orgs == nil {
		return "", ""
	}
	var fbOrg, fbProject string
	for _, it := range orgs {
		o, ok := it.(map[string]any)
		if !ok {
			continue
		}
		orgID := str(o, "organizationId")
		projects, _ := o["projects"].([]any)
		if orgID == "" || projects == nil {
			continue
		}
		selected := ""
		for _, pit := range projects {
			p, ok := pit.(map[string]any)
			if !ok {
				continue
			}
			id := str(p, "projectId")
			if id == "" || str(p, "projectType") == "2" {
				continue
			}
			if strings.Contains(str(p, "projectName"), "默认项目") {
				selected = id
				break
			}
			if selected == "" {
				selected = id
			}
		}
		if selected == "" {
			continue
		}
		if strings.Contains(str(o, "organizationName"), "默认机构") {
			return orgID, selected
		}
		if fbOrg == "" {
			fbOrg, fbProject = orgID, selected
		}
	}
	return fbOrg, fbProject
}

// projectKey 找到或创建项目里名为 wantName 的 Key，返回 <id>.<secret>。
func projectKey(ctx context.Context, site, keysURL, auth, wantName string) (string, error) {
	name := "Z.ai"
	if site == "bigmodel" {
		name = "BigModel"
	}
	arr, err := fetchArray(ctx, keysURL, auth)
	if err != nil {
		return "", fmt.Errorf("%s API keys: %w", name, err)
	}
	for _, it := range arr {
		k, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if str(k, "name") == wantName {
			if v := str(k, "apiKey"); v != "" {
				return v, nil
			}
		}
	}
	// 没有就创建
	created, err := doData(ctx, "POST", keysURL, auth, map[string]any{"name": wantName}, "", nil)
	if err != nil {
		return "", fmt.Errorf("%s API key: %w", name, err)
	}
	return str(created, "apiKey"), nil
}

// fetchArray 读一个 data 是数组的接口。
func fetchArray(ctx context.Context, rawURL, auth string) ([]any, error) {
	env, err := doCall(ctx, "GET", rawURL, auth, nil, "", nil)
	if err != nil {
		return nil, err
	}
	if arr, ok := env["data"].([]any); ok {
		return arr, nil
	}
	if env["data"] == nil {
		// 有些接口直接返回数组在顶层
		if arr, ok := env["items"].([]any); ok {
			return arr, nil
		}
	}
	return nil, nil
}

// setQueryParam 替换 URL 里的同名查询参数。
//
// 必须替换而不是追加：上游踩过的坑 —— 原 authorize_url 已带 redirect_uri，
// 追加会变成两个同名参数，页面只认第一个。
// setQueryParam 替换 URL 里的同名查询参数。
//
// 注意：value 必须**已经做了一次 URL 编码**（调用方用 url.QueryEscape 编过）；
// 这里直接拼进 query，绝不能再转义一次。
//
// 之前的实现用 url.Values.Encode()，会把 value 里的 % 再编成 %25，
// 于是 redirect_uri 变成双重编码：Z.ai 解码一次后得到的是
// "https%3A%2F%2Fzcode.z.ai%2F..." 而不是注册表里的
// "https://zcode.z.ai/..."，直接报 Redirect URI not registered。
//
// 上游（ZCodeAuth.setQueryParam）是手工 split("&") 后拼接：
// 找到同名参数就替换（只替换第一个），没找到就追加。照抄。
func setQueryParam(rawURL, name, value string) string {
	q := strings.IndexByte(rawURL, '?')
	head := rawURL
	query := ""
	if q >= 0 {
		head = rawURL[:q]
		query = rawURL[q+1:]
	}
	var sb strings.Builder
	done := false
	if query != "" {
		for _, kv := range strings.Split(query, "&") {
			if kv == "" {
				continue
			}
			eq := strings.IndexByte(kv, '=')
			k := kv
			if eq >= 0 {
				k = kv[:eq]
			}
			if k == name {
				if !done {
					if sb.Len() > 0 {
						sb.WriteByte('&')
					}
					sb.WriteString(k) // 原名，可能带编码
					sb.WriteByte('=')
					sb.WriteString(value) // 已编码，原样写入
					done = true
				}
				// 同名参数只保留一个：出现第二次的旧值直接丢弃
			} else {
				if sb.Len() > 0 {
					sb.WriteByte('&')
				}
				sb.WriteString(kv) // 原样保留（含 = 和值）
			}
		}
	}
	if !done {
		if sb.Len() > 0 {
			sb.WriteByte('&')
		}
		sb.WriteString(name)
		sb.WriteByte('=')
		sb.WriteString(value)
	}
	return head + "?" + sb.String()
}

// dropFlow 删除一个流程。
func dropFlow(id string) {
	flowsMu.Lock()
	delete(flows, id)
	flowsMu.Unlock()
}

// randomHex 生成 n 字节的十六进制串。
func randomHex(n int) string {
	var b [32]byte
	seed := uint64(time.Now().UnixNano())
	for i := 0; i < n && i < len(b); i++ {
		seed = seed*6364136223846793005 + 1442695040888963407
		b[i] = byte(seed >> 56)
	}
	const hexd = "0123456789abcdef"
	out := make([]byte, 0, n*2)
	for i := 0; i < n && i < len(b); i++ {
		out = append(out, hexd[b[i]>>4], hexd[b[i]&0x0f])
	}
	return string(out)
}

var _ = json.Marshal
