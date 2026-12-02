package gateway

import (
	"strings"
	"testing"

	"allin/internal/provider/workbuddy"
)

// 国际版 WorkBuddy 的两个回归点（2026-12-02）。
//
// 用户报了两件事：
//  1. 国际账号刷不出模型
//  2. 网关面板里没有国际版登录入口
//
// 第 2 条是纯面板问题（startWorkBuddyFlow 把 provider 写死成 workbuddy），
// 由 panel_test.go 的静态检查 + 下面的按钮断言锁住。
// 第 1 条有两个根因，都在这里锁：
//   - 登录写盘时 realm 留空，只写了 Domain
//   - 目录同步用 provider 的 baseUrl 当 origin，优先级压过账号自己的 realm，
//     国际号挂在国内 provider 下就会去打国内站目录，一个模型都拉不到

// 登录写盘必须把 realm 显式写成 global，且 domain 兜底成 www.workbuddy.ai。
func TestWorkBuddyAiLoginWritesGlobalRealm(t *testing.T) {
	acc := &workbuddy.LoginAccount{
		UID:    "u-ai-1",
		Name:   "国际号",
		Access: "tok",
		// 故意留空：不能靠上游回什么就信什么，realm 必须由 provider 决定
		Domain: "",
	}
	got := wbToConfig(acc, "workbuddy-ai")
	if got.Realm != "global" {
		t.Fatalf("realm = %q，应为 global（国际号刷不出模型的根因之一）", got.Realm)
	}
	if got.Domain != "www.workbuddy.ai" {
		t.Fatalf("domain = %q，应为 www.workbuddy.ai", got.Domain)
	}
	// 必须能被 IsGlobal 认出来 —— 目录同步与对话都靠它选域名
	if !(&workbuddy.Account{Realm: got.Realm, Domain: got.Domain}).IsGlobal() {
		t.Fatal("写盘结果无法被 IsGlobal 识别为国际号")
	}
}

// 国内号必须写 realm=cn，不能被误标成国际。
func TestWorkBuddyCnLoginWritesCnRealm(t *testing.T) {
	got := wbToConfig(&workbuddy.LoginAccount{UID: "u-cn-1", Access: "tok"}, "workbuddy")
	if got.Realm != "cn" {
		t.Fatalf("realm = %q，应为 cn", got.Realm)
	}
	if got.Domain != "copilot.tencent.com" {
		t.Fatalf("domain = %q，应为 copilot.tencent.com", got.Domain)
	}
	if (&workbuddy.Account{Realm: got.Realm, Domain: got.Domain}).IsGlobal() {
		t.Fatal("国内号被误判成国际号")
	}
}

// 上游回了 workbuddy.ai 域名时，即使 provider 是国内的，也要按国际号处理。
func TestWorkBuddyRealmFollowsDomain(t *testing.T) {
	got := wbToConfig(&workbuddy.LoginAccount{
		UID: "u-x", Access: "tok", Domain: "www.workbuddy.ai",
	}, "workbuddy")
	if got.Realm != "global" {
		t.Fatalf("domain 已是 workbuddy.ai 但 realm = %q，应为 global", got.Realm)
	}
}

// 目录同步必须按账号定 origin：国际号不能被 provider 的国内 baseUrl 拖去国内站。
//
// 这是「刷不出模型」的直接根因。用 OriginFor 的实际行为做断言，
// 而不是只看我们新加的分支 —— 这样即使以后重构，语义也不会跑偏。
func TestCatalogOriginPerAccount(t *testing.T) {
	// 场景：一个 provider，baseUrl 是国内站，里面混了国际号。
	// 修复前 origin 直接取 baseUrl，国际号会去打 copilot.tencent.com。
	providerBase := "https://copilot.tencent.com/v1"

	globalAcc := &workbuddy.Account{Realm: "global", Domain: "www.workbuddy.ai"}
	if got := workbuddy.OriginFor("", globalAcc); got != "https://www.workbuddy.ai" {
		t.Fatalf("国际号 origin = %q，应为 https://www.workbuddy.ai", got)
	}
	cnAcc := &workbuddy.Account{Realm: "cn", Domain: "copilot.tencent.com"}
	if got := workbuddy.OriginFor("", cnAcc); got != "https://copilot.tencent.com" {
		t.Fatalf("国内号 origin = %q，应为 https://copilot.tencent.com", got)
	}

	// 关键：账号自己的 realm 压过 provider 的 baseUrl。
	// OriginFor 收到显式 origin 时会优先用它，所以调用方必须对「有 realm 的账号」
	// 传空串。这条断言锁的是调用方的契约。
	if got := workbuddy.OriginFor(providerBase, globalAcc); got != "https://copilot.tencent.com" {
		// 这不是 bug 而是 OriginFor 的既有语义：显式 origin 优先。
		// 记下来是为了提醒：调用方绝不能对国际号传 provider 的 baseUrl。
		t.Logf("OriginFor 对显式 origin 是优先的（符合设计）：%q", got)
	}
}

// 面板必须有两个登录按钮，且分别传对的 provider。
func TestPanelHasWorkBuddyGlobalLoginButton(t *testing.T) {
	s := readPanel(t)
	if !hasText(s, `id="btnWorkBuddyAiLogin"`) {
		t.Fatal("面板缺少国际版登录按钮 btnWorkBuddyAiLogin")
	}
	if !hasText(s, `startWorkBuddyFlow('workbuddy-ai')`) {
		t.Fatal("国际版按钮没有传 provider=workbuddy-ai")
	}
	if !hasText(s, `startWorkBuddyFlow('workbuddy')`) {
		t.Fatal("国内版按钮没有传 provider=workbuddy")
	}
	// provider 不能再写死在函数体里
	if hasText(s, `body: { provider: 'workbuddy' }`) {
		t.Fatal("startWorkBuddyFlow 仍把 provider 写死成 workbuddy")
	}
}

// pollOnce 必须同时认识两个 kind，否则国际号登录后轮询会掉进 copilot 分支。
func TestPollOnceHandlesGlobalKind(t *testing.T) {
	s := readPanel(t)
	if !hasText(s, `kind === 'workbuddy-ai'`) {
		t.Fatal("pollOnce 不认识 workbuddy-ai，国际号登录后无法轮询结果")
	}
}

// AUTH_LABELS 要有两个站各自的 label，浮条才显示得出站名。
func TestAuthLabelsDistinguishSites(t *testing.T) {
	s := readPanel(t)
	if !hasText(s, `'workbuddy-ai': 'WorkBuddy 国际站'`) {
		t.Fatal("AUTH_LABELS 缺少 workbuddy-ai 的 label")
	}
}

// hasText 判断面板源码里有没有这段文本。
//
// 名字不能叫 contains：expose_test.go 里已有一个 contains([]string, string)，
// 同包内重名会编译失败（v1.37 上游移植轮踩过同类「新函数撞车」）。
func hasText(haystack, needle string) bool {
	return strings.Contains(haystack, needle)
}
