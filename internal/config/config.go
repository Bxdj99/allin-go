// Package config 负责配置的加载、校验与落盘。
//
// 配置结构与 All In（Java 版）的 config.json 保持兼容，这样原来的配置可以直接搬过来：
//
//	{
//	  "server":    {"host":"127.0.0.1","port":6868,"authKey":"mp-..."},
//	  "providers": [{...}],
//	  "routing":   {"groupsEnabled":false,"bareModelFallback":false},
//	  "usage":     {...}
//	}
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Server 是监听与鉴权设置。
type Server struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	AuthKey string `json:"authKey"`
	// AuthKeyOrigin 记录口令来源：first-run-random 表示首次启动自动生成。
	AuthKeyOrigin string `json:"authKeyOrigin,omitempty"`
	// LogCapture 是总日志开关。默认开启。
	// 关闭后：不写 gateway.log（所有 log.Printf 静默），
	// 也不采集「日志」页的请求样本，内存里已有的样本一并清掉。
	LogCapture *bool `json:"logCapture,omitempty"`
	// HistoryCompress 是历史压缩开关。默认开启。
	//
	// 开启后会把较早的工具调用组摘要成一行，显著减小请求体。
	// 但它会改变 prompt 前缀，可能降低上游缓存命中率，
	// 极端情况下反而更费积分——所以留了开关让用户自己权衡。
	HistoryCompress *bool `json:"historyCompress,omitempty"`
	// CompressKeepRecent 是压缩时保留最近的工具调用组数，默认 6。
	CompressKeepRecent *int `json:"compressKeepRecent,omitempty"`

	// TrimBudget 是上下文裁剪的 token 预算，0 表示用默认阈值（95 万）。
	//
	// 为什么需要可调：默认 95 万是「上游硬上限留 10% 余量」，只在触顶时才裁。
	// 但线上常见的是「单次 20 万 token、一天几千次」，总量早就爆了却永远
	// 触发不到裁剪 —— 那时真正该降的是单次成本，而不是等触顶。
	//
	// 调低它的代价很实在：模型会「忘事」，因为被砍掉的是真实历史。
	// 所以这里只提供旋钮，默认值不动。
	TrimBudget *int `json:"trimBudget,omitempty"`

	// TrimEnabled 是上下文裁剪开关，默认开启。
	// 关掉后完全不做 token 裁剪（上游嫌大时仍会兜底重裁，否则请求必失败）。
	TrimEnabled *bool `json:"trimEnabled,omitempty"`

	// SwitchPolicy 是换号策略集合。零值等于「全部使用默认」。
	SwitchPolicy SwitchPolicy `json:"switchPolicy,omitempty"`
	// CreditReserve 是「切号保底」开关。默认关闭。
	//
	// 开启后，剩余积分低于 CreditReserveAmount 的账号不再被派活，
	// 相当于给每个号留一笔底仓，避免把号用到彻底枯竭。
	CreditReserve *bool `json:"creditReserve,omitempty"`
	// CreditReserveAmount 是保底保留的积分数，默认 20。
	CreditReserveAmount *float64 `json:"creditReserveAmount,omitempty"`
	// CreditReserveStrict 是保底严格模式。默认关闭。
	//
	// 关闭（默认）：所有账号都低于保底值时，仍会挑余额最高的那个用——
	// 「尽量留底仓」，不至于让用户看到「全部不可用」。
	// 打开：这种情况直接拒绝派活，宁可报错也不动底仓。
	CreditReserveStrict *bool `json:"creditReserveStrict,omitempty"`
	// CreditStats 是积分消耗统计的总开关。默认开启。
	//
	// 开启后每次调用都会按账号累加 token 与积分，并定期落盘。
	// 如果你更在意性能或不想在磁盘上留记录，可以关掉——
	// 关闭后不再累加新数据，已有数据保留不动。
	CreditStats *bool `json:"creditStats,omitempty"`
	// PricingOverride 是面板贴进去的价目覆盖 JSON（结构同 pricing.json），
	// 空串表示用内置官方价目。
	PricingOverride string `json:"pricingOverride,omitempty"`
	// MaxOutputTokens 是输出 token 上限。0 表示不改写客户端请求。
	// 设为正数时，请求里的 max_tokens / max_completion_tokens 会被封到这个值以内
	// （只在客户端传得更大时才下调，不会把小的改大）。
	MaxOutputTokens *int `json:"maxOutputTokens,omitempty"`
	// RequestBudgetMS 是整个请求的总时限（含换号重试），默认 15 分钟，最高 30 分钟。
	RequestBudgetMS Millis `json:"requestBudgetMs,omitempty"`
	// AttemptBudgetMS 是单次尝试的窗口，默认 5 分钟，最高 5 分钟。
	// 首字节仍有 20 秒硬上限；这个窗口主要防「拿到响应头后彻底卡住」。
	AttemptBudgetMS Millis `json:"attemptBudgetMs,omitempty"`
}

// Millis 是毫秒数；兼容旧配置里的十进制字符串（例如 "300000"）。
// 直接声明成 int64 会让含字符串的老配置在启动解码时失败，进程起不来。
type Millis int64

func (m *Millis) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" || s == "" {
		*m = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		*m = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("毫秒预算必须是整数或十进制字符串: %q", s)
	}
	*m = Millis(n)
	return nil
}

// BudgetMap 把两个预算字段交给 gateway 的 RequestBudget/AttemptBudget。
// 没有配置时返回空 map，由 request_timing.go 里的默认值兜底。
func (s *Server) BudgetMap() map[string]any {
	m := map[string]any{}
	if s != nil && s.RequestBudgetMS > 0 {
		m["requestBudgetMs"] = int64(s.RequestBudgetMS)
	}
	if s != nil && s.AttemptBudgetMS > 0 {
		m["attemptBudgetMs"] = int64(s.AttemptBudgetMS)
	}
	return m
}

// CreditReserveEnabled 返回切号保底是否开启（未配置视为关闭）。
func (s *Server) CreditReserveEnabled() bool {
	return s.CreditReserve != nil && *s.CreditReserve
}

// CreditReserveValue 返回保底保留的积分数，默认 20。
// CreditReserveValue 返回保底值，默认 10。
//
// v1.46.0 从 20 下调到 10：实测账号剩 47 分就触发换号，
// 而那次换号让 54.9 万 token 从缓存价变全价，多花约 10 倍。
// 留 10 分足够防「余额刚好不够一次请求」，不必为了守大额底仓频繁牺牲缓存。
func (s *Server) CreditReserveValue() float64 {
	if s.CreditReserveAmount == nil || *s.CreditReserveAmount < 0 {
		return 10
	}
	return *s.CreditReserveAmount
}

// CreditReserveStrictEnabled 返回保底严格模式是否开启（未配置视为关闭）。
func (s *Server) CreditReserveStrictEnabled() bool {
	return s.CreditReserveStrict != nil && *s.CreditReserveStrict
}

// CreditStatsEnabled 返回积分消耗统计是否开启（未配置视为开启）。
func (s *Server) CreditStatsEnabled() bool {
	return s.CreditStats == nil || *s.CreditStats
}

// MaxOutputCap 返回输出 token 上限，0 表示不限制。
func (s *Server) MaxOutputCap() int {
	if s.MaxOutputTokens == nil || *s.MaxOutputTokens <= 0 {
		return 0
	}
	return *s.MaxOutputTokens
}

// HistoryCompressEnabled 返回历史压缩是否开启（未设置视为开启）。
func (s *Server) HistoryCompressEnabled() bool {
	return s.HistoryCompress == nil || *s.HistoryCompress
}

// CompressKeepRecentGroups 返回保留的近期工具组数，默认 6。
func (s *Server) CompressKeepRecentGroups() int {
	if s.CompressKeepRecent == nil || *s.CompressKeepRecent <= 0 {
		return 6
	}
	return *s.CompressKeepRecent
}

// LogCaptureEnabled 返回日志采样是否开启（未设置视为开启）。
func (s *Server) LogCaptureEnabled() bool {
	return s.LogCapture == nil || *s.LogCapture
}

// Account 是某个供应商下的一个账号（可能是 API Key，也可能是登录态）。
type Account struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Type    string `json:"type,omitempty"` // token / api / oauth
	Enabled *bool  `json:"enabled,omitempty"`
	Access  string `json:"access,omitempty"`  // 访问令牌 / API Key
	Refresh string `json:"refresh,omitempty"` // 刷新令牌
	UID     string `json:"uid,omitempty"`
	Domain  string `json:"domain,omitempty"`
	Realm   string `json:"realm,omitempty"` // cn / global
	// Email 是账号邮箱：Qoder 的 COSY 信封里要带一份（展示用，可留空）。
	Email   string `json:"email,omitempty"`
	Expires int64  `json:"expires,omitempty"`
	AddedAt int64  `json:"addedAt,omitempty"`
	// 签到记录（WorkBuddy 等支持签到的供应商使用）
	CheckinDate    string `json:"checkinDate,omitempty"`
	CheckinOutcome string `json:"checkinOutcome,omitempty"`
	CheckinCredit  int    `json:"checkinCredit,omitempty"`
	CheckinStreak  int    `json:"checkinStreak,omitempty"`
	// 任务中心记录（WorkBuddy 任务自动化使用）。
	// LastTaskRun 是最近一次跑全套的时间（Unix 秒）；TasksRun 是那次的全套结果，
	// 键为任务名（report/checkin/streak/claim-gift/compensation/makeup/buddy/
	// travel-depart/travel-claim/lottery），值为 ok/already/skipped/locked/failed。
	LastTaskRun int64             `json:"lastTaskRun,omitempty"`
	TasksRun    map[string]string `json:"tasksRun,omitempty"`
	// TaskOutcomeDetail 保存每项任务最近一次的说明文字（上游 msg 或本地判定）。
	TaskOutcomeDetail map[string]string `json:"taskOutcomeDetail,omitempty"`
	// 设备身份（Trae 这类要求设备证明的供应商使用）
	DeviceID   string `json:"deviceId,omitempty"`
	MachineID  string `json:"machineId,omitempty"`
	PublicKey  string `json:"publicKey,omitempty"`
	PrivateKey string `json:"privateKey,omitempty"` // 敏感：不要外发

	// Rev 是账号代次，每次凭据/身份字段变化时由 Store 自动 +1。
	//
	// 用途：续期、保活、签到这类异步任务在发起时记下 Rev，
	// 回写时只在 Rev 仍相同的情况下合并结果。否则同 ID 重新登录
	// 后，旧任务的结果会覆盖新凭据。
	Rev int64 `json:"rev,omitempty"`
}

// IsEnabled 默认启用。
func (a *Account) IsEnabled() bool {
	return a == nil || a.Enabled == nil || *a.Enabled
}

// Key 返回可用的凭据：优先 access，其次 refresh。
func (a *Account) Key() string {
	if a == nil {
		return ""
	}
	if a.Access != "" {
		return a.Access
	}
	return a.Refresh
}

// Provider 是一个上游供应商。
type Provider struct {
	ID       string     `json:"id"`
	Name     string     `json:"name,omitempty"`
	Enabled  *bool      `json:"enabled,omitempty"`
	BaseURL  string     `json:"baseUrl,omitempty"`
	Kind     string     `json:"kind,omitempty"` // openai / anthropic / workbuddy / deepseek-web ...
	APIKey   string     `json:"apiKey,omitempty"`
	Accounts []*Account `json:"accounts,omitempty"`
	Models   []string   `json:"models,omitempty"`
	// ExposedModels 是「对外暴露」的模型子集（面板勾选结果）。
	// 为空表示全部暴露（兼容老配置）；非空时只暴露这些，且必须同时出现在 Models 里。
	// 它只影响 /v1/models 与裸模型名解析，不影响 Models 本身（目录同步照常追加）。
	ExposedModels []string `json:"exposedModels,omitempty"`
	// ModelMeta 是模型目录里每个模型的原始条目（模型名 → 条目对象）。
	//
	// 为什么要存整份而不是只存模型名：有些供应商的请求参数取值由目录决定，
	// 例如 Raccoon 的推理档位可选值来自 params.raccoon_thinking.display_levels，
	// 不同模型能开的档位不一样。只留模型名的话，网关无从知道该写哪个档位，
	// 只能把 reasoning_effort 原样透传 —— 上游不认，档位静默失效。
	//
	// 由目录同步（POST /api/providers/sync）写入；为空表示该供应商没有元数据。
	ModelMeta map[string]any `json:"modelMeta,omitempty"`
	// AutoSyncModels 为真时，网关启动后在后台同步一次模型目录（只追加不覆盖，
	// 口径同 POST /api/providers/sync）。默认 false：目录同步要打上游，不该默认消耗。
	AutoSyncModels bool `json:"autoSyncModels,omitempty"`
	// Headers 是发往上游时附加的固定头（个别供应商需要 X-Domain 之类）。
	Headers map[string]string `json:"headers,omitempty"`
	// HeaderPrefix 供特殊供应商在运行时用账号信息拼头。
	Notes string `json:"notes,omitempty"`

	// RouteMode 是账号路由策略：
	//   ""/"sticky"  会话绑定（默认）：同一窗口钉在一个账号上，避免频繁换号触发风控
	//   "rotate"     轮询：每个请求换一个账号
	//   "balance"    用量均衡：优先用完额度比例最低的账号
	//   "expiry"     到期优先：优先用完最早过期的额度
	RouteMode string `json:"routeMode,omitempty"`

	// Type 是供应商类型标识。custom-api 表示用户自定义的中转站。
	Type string `json:"type,omitempty"`
	// Protocol 是上游协议（openai / responses / anthropic）。
	// 只有自定义供应商需要显式指定；内置供应商用 Kind 推导。
	Protocol string `json:"protocol,omitempty"`
	// AuthMode 是自定义供应商的认证方式：auto / headers / none。
	AuthMode string `json:"authMode,omitempty"`
	// Keys 是自定义供应商的 API Key 列表。
	Keys []string `json:"keys,omitempty"`

	// Custom 表示这是用户自定义的供应商（中转站等）。
	// 自定义供应商的模型名要生成公开别名，避免与路由语法撞车。
	Custom bool `json:"custom,omitempty"`
	// ModelAliases 是「真实模型名 → 公开别名」的映射。
	// 由别名系统生成后写回，保证重启后别名不变。
	ModelAliases map[string]string `json:"modelAliases,omitempty"`
	// CatalogModels 是探测到的模型目录（可能含未选中的）。
	// 别名系统会用它给未选中的模型也留一个解析入口。
	CatalogModels []string `json:"catalogModels,omitempty"`

	// PreferredAccountID 是「优先账号」：只要它可用就一直优先用它。
	//
	// 为什么需要：换号会让上游前缀缓存失效（整段输入从约 10% 计价变全价）。
	// 把主力账号钉死，缓存能长期命中，比多账号分摊更省。
	// 留空表示不指定，走 RouteMode 的规则。
	PreferredAccountID string `json:"preferredAccountId,omitempty"`
}

// 路由策略常量。
const (
	RouteSticky  = "sticky"
	RouteRotate  = "rotate"
	RouteBalance = "balance"
	RouteExpiry  = "expiry"
)

// RouteModeOrDefault 返回规范化后的路由策略。
func (p *Provider) RouteModeOrDefault() string {
	if p == nil || p.RouteMode == "" {
		return RouteSticky
	}
	return p.RouteMode
}

// IsEnabled 默认启用。
func (p *Provider) IsEnabled() bool {
	return p == nil || p.Enabled == nil || *p.Enabled
}

// Exposed 返回真正对外暴露的模型（始终按 provider.Models 的顺序）。
//
// ExposedModels 为空 = 全部暴露（老配置兼容）；非空时只返回其中的，
// 且必须同时存在于 Models —— 面板勾选过的模型被目录同步漏掉/手动删掉时，不留幽灵条目。
func (p *Provider) Exposed() []string {
	if p == nil {
		return nil
	}
	if len(p.ExposedModels) == 0 {
		return p.Models
	}
	want := make(map[string]bool, len(p.ExposedModels))
	for _, m := range p.ExposedModels {
		want[m] = true
	}
	out := make([]string, 0, len(p.ExposedModels))
	for _, m := range p.Models {
		if want[m] {
			out = append(out, m)
		}
	}
	return out
}

// IsModelExposed 判断某个模型名是否对外暴露（口径同 Exposed）。
func (p *Provider) IsModelExposed(model string) bool {
	if p == nil {
		return false
	}
	for _, m := range p.Exposed() {
		if m == model {
			return true
		}
	}
	return false
}

// Group 是路由组：按策略从 targets 里挑一个真正干活的模型。
//
//	策略 order        顺序主备，取第一个能解析的
//	策略 round-robin  轮询均摊，每次请求顺延
//	策略 manual       固定用 Pick 指定的那个
//
// 对齐上游 Java 版的同名概念：客户端用 "group/<id>" 调，网关内部展开成真实
// 的 provider/model 再转发，所以对客户端而言它就是一个普通模型名。
type Group struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	Strategy string   `json:"strategy,omitempty"` // order / round-robin / manual
	Pick     string   `json:"pick,omitempty"`     // manual 策略下固定的目标
	Targets  []string `json:"targets,omitempty"`  // provider/model
}

// Routing 路由开关。
type Routing struct {
	GroupsEnabled     bool `json:"groupsEnabled"`
	BareModelFallback bool `json:"bareModelFallback"`
}

// PromptConfig 是系统提示词注入配置。
//
//	mode=passthrough  原样转发（默认）
//	mode=inject       在客户端提示词前面插一段（压过它）
//	mode=replace      丢掉客户端自带的，只用自己的
type PromptConfig struct {
	Mode   string `json:"mode,omitempty"`
	File   string `json:"file,omitempty"`
	Inline string `json:"inline,omitempty"`

	// FoldSystemToUser 把 messages[] 里的 system / developer 角色折叠成 user 再转发。
	//
	// 为什么需要（2026-12-02 实测）：WorkBuddy 上游对「system / developer 角色 +
	// agent 类提示词」做第三方客户端指纹识别，直接回
	//   400 {"code":11-128,"msg":"Illegal API invocation from an unapproved channel"}
	// 同一段文本只把 role 改成 user 就立刻 200。判定矩阵证实唯一变量就是这个角色，
	// 与账号、token、配额、限流、并发、请求头、请求大小全部无关（逐项实测排除）。
	//
	// 默认关闭：折叠会丢掉「这是行为指令、不是用户发言」的语义，模型对 system 的
	// 遵循度通常高于 user。只在确实被上游风控挡住时才该开。关掉时行为不变。
	FoldSystemToUser *bool `json:"foldSystemToUser,omitempty"`

	// FoldTag 折叠时在内容前加 "[system] " 标记，帮模型区分「这段本来是系统设定」。
	// 实测加前缀同样 200 通过。默认开启（仅在 FoldSystemToUser 打开时才有意义）。
	FoldTag *bool `json:"foldTag,omitempty"`
}

// FoldSystemToUserOn 返回 system 角色折叠开关，未配置视为关闭。
func (c PromptConfig) FoldSystemToUserOn() bool {
	return c.FoldSystemToUser != nil && *c.FoldSystemToUser
}

// FoldTagOn 返回折叠时是否加 "[system] " 标记，默认开启。
func (c PromptConfig) FoldTagOn() bool {
	return c.FoldTag == nil || *c.FoldTag
}

// ReasoningConfig 是思考强度（reasoning effort）配置。
//
//	mode=auto   客户端带了就用客户端的，没带用 effort
//	mode=force  无条件用 effort，覆盖客户端
type ReasoningConfig struct {
	Mode   string `json:"mode,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// ScheduleConfig 是自动任务的开关。
//
// 这些开关由模块的 service.sh 定时读取执行，改完即时生效（脚本每 30 秒检查一次）。
type ScheduleConfig struct {
	// AutoCheckin 是否自动跑 WorkBuddy 全套任务（签到/连登/出行/抽奖等）。
	// 用指针是为了区分「未配置」与「显式关闭」——未配置时默认开启。
	AutoCheckin *bool `json:"autoCheckin,omitempty"`
	// CheckinHours 是每天执行的小时（默认 9 点与 21 点）。
	// 传空数组 = 关闭自动签到（面板上留空即可）。
	CheckinHours []int `json:"checkinHours,omitempty"`
	// CheckinIntervalMin 是自动签到的检查间隔（分钟），默认 10。
	//
	// 这个值只影响「多久看一眼时钟」，不影响实际签到次数 ——
	// 小时槽去重保证同一小时只签一次。调小只是更准点触发，
	// 调大更省电。允许 1~60。
	CheckinIntervalMin *int `json:"checkinIntervalMin,omitempty"`

	// KeepaliveHours 是每天做 Token 全量保活的小时，默认 [22]（对齐 wb2api）。
	//
	// 为什么需要它：自动续期只在「快到期」时才动手，token 可能刚好在
	// 某个请求边界过期。每天固定时刻全量续一遍，token 始终新鲜。
	// 传空数组表示关闭每日保活（只保留 10 分钟巡检兜底）。
	// 注意：不能加 omitempty。空数组是「关闭每日保活」的有效表达，
	// 加了 omitempty 会把空数组整个丢掉，写盘后字段消失，
	// 下次读回来是 nil，又回落成默认 [22] —— 用户关不掉（2026-12-03 实测）。
	KeepaliveHours *[]int `json:"keepaliveHours"`
}

// CheckinIntervalValue 返回自动签到的检查间隔，默认 30 分钟，限制 1~180。
//
// 为什么是 30 而不是 10：签到一天只要跑一两次（checkinHours 里配的小时），
// 10 分钟看一眼时钟纯属空转。30 分钟足够在目标小时内触发，
// 又不会一小时白转 6 次。想更准点可以调到 5。
//
// 注意这个值只影响「多久看一眼」，不影响签到次数 ——
// 小时槽去重保证同一小时只签一次。
func (sc ScheduleConfig) CheckinIntervalValue() int {
	if sc.CheckinIntervalMin == nil {
		return 30
	}
	v := *sc.CheckinIntervalMin
	if v < 1 {
		return 1
	}
	if v > 180 {
		return 180
	}
	return v
}

// KeepaliveHoursValue 返回每日保活小时，默认 [22]。
func (sc ScheduleConfig) KeepaliveHoursValue() []int {
	if sc.KeepaliveHours == nil {
		return []int{22}
	}
	out := make([]int, 0, len(*sc.KeepaliveHours))
	for _, h := range *sc.KeepaliveHours {
		if h >= 0 && h <= 23 {
			out = append(out, h)
		}
	}
	return out // 空切片 = 关闭
}

// AutoCheckinEnabled 返回开关状态，未配置时默认 true。
func (sc ScheduleConfig) AutoCheckinEnabled() bool {
	return sc.AutoCheckin == nil || *sc.AutoCheckin
}

// Hours 返回执行小时，默认 [9, 21]。
func (sc ScheduleConfig) Hours() []int {
	if len(sc.CheckinHours) == 0 {
		return []int{9, 21}
	}
	return sc.CheckinHours
}

// APIKey 是发给客户端的调用凭据（可与主网关口令并存）。
//
// 限额字段（2026-12 从 38 服务器 keysvc 移植）：
//   - ExpiresAt 毫秒时间戳；0 表示永不过期；
//   - QuotaTokens 累计 token 上限；0 表示不限；
//   - DailyQuota 每日 token 上限；0 表示不限；
//   - IPAllowlist 允许的 IP/CIDR；空表示不限制；
//   - Models 允许的模型白名单；空表示不限制，支持 `*` 后缀通配。
//
// 实际用量不写进配置文件：每次请求都回写整份 config 既慢又容易和面板编辑
// 互相覆盖，单独落在 key-usage.json（见 gateway/key_usage.go）。
type APIKey struct {
	ID          string   `json:"id"`
	Note        string   `json:"note,omitempty"`
	Key         string   `json:"key"`
	Enabled     *bool    `json:"enabled,omitempty"`
	CreatedAt   int64    `json:"createdAt,omitempty"`
	ExpiresAt   int64    `json:"expiresAt,omitempty"`
	QuotaTokens int64    `json:"quotaTokens,omitempty"`
	DailyQuota  int64    `json:"dailyQuota,omitempty"`
	IPAllowlist []string `json:"ipAllowlist,omitempty"`
	Models      []string `json:"models,omitempty"`
}

// IsEnabled 默认启用。
func (k *APIKey) IsEnabled() bool {
	return k == nil || k.Enabled == nil || *k.Enabled
}

// Config 是完整配置。
type Config struct {
	Server    Server      `json:"server"`
	Providers []*Provider `json:"providers"`
	Groups    []*Group    `json:"groups,omitempty"`
	APIKeys   []*APIKey   `json:"apiKeys,omitempty"`
	Routing   Routing     `json:"routing"`
	// Prompt 是网关级系统提示词注入配置（压过客户端自带的 system）
	Prompt PromptConfig `json:"prompt,omitempty"`
	// Reasoning 是思考强度默认值
	Reasoning ReasoningConfig `json:"reasoning,omitempty"`
	// Schedule 是自动任务开关（由 service.sh 读取执行）
	Schedule ScheduleConfig `json:"schedule,omitempty"`
	// Setup 记录是否完成首次向导，供面板判断。
	Setup struct {
		Done   bool  `json:"done"`
		DoneAt int64 `json:"doneAt,omitempty"`
	} `json:"setup"`
	// Middleware 是网关中间件：模型映射、参数覆盖、system 注入、
	// 思维链标签转换、敏感词处理。对齐上游 All-in 的 Middleware.java。
	//
	// 存成 json.RawMessage 而不是具体结构：config 包不该认识 prompt 包
	// （会形成循环依赖），由 gateway 侧解析。
	Middleware json.RawMessage `json:"middleware,omitempty"`

	// Privacy 是文本隐私脱敏配置（对齐上游 PrivacyMasker）。
	// 同样存原始 JSON，由 gateway 侧用 prompt.ParsePrivacyConfig 解析。
	// 为空表示用默认配置；默认 enabled=true ——
	// 脱敏只影响发往上游的请求文本，关掉等于把手机号/邮箱/Key 明文发给第三方。
	Privacy json.RawMessage `json:"privacy,omitempty"`
}

// Store 管理配置文件的读写，所有写操作串行化。
type Store struct {
	mu   sync.RWMutex
	path string
	// mirror 是「影子配置路径」：每次保存时同步再写一份到这里。
	//
	// 为什么需要：模块化部署下配置有两份 ——
	//   运行目录 /data/local/tmp/allin-run/data/config.json（网关读写的就是它）
	//   模块目录 /data/adb/modules/allin/data/config.json（权威盘，重启时覆盖运行目录）
	// 以前只有 guard.sh 每 10 分钟把运行目录回写到权威盘。
	// 于是在这 10 分钟窗口里重启网关，service.sh 会拿「还没更新」的权威盘
	// 反向覆盖运行目录 —— 面板上刚改的模型列表、账号、开关全部回退。
	// 2026-12-03 实测踩到：Trae 重新登录后同步到 94 个模型，
	// 重启一次就只剩 2 个默认占位值。
	//
	// 现在面板每次保存都同时写两份，两边永远一致，反向覆盖也就无从发生。
	// 空表示没有影子路径（普通单文件部署）。
	mirror string
	cfg    *Config
	// gen 是配置代次：每次成功落盘后 +1。异步任务可用它判断
	// 「我拿到快照之后，配置是否已经被别人改过」。
	gen uint64
	// mirrorErr 记录最近一次影子配置写失败的原因（空表示正常）。
	// 主文件已成功、但模块副本没同步时，接口应把这件事告诉用户，
	// 否则重启后可能出现「设置回退」而无人知情。
	mirrorErr string
}

// MirrorError 返回影子配置最近一次写失败的原因（空表示正常）。
func (s *Store) MirrorError() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mirrorErr
}

// ErrConfigConflict 表示条件更新所依赖的代次已经过期。
var ErrConfigConflict = errors.New("配置已被其他操作更新")

// NewStore 打开（必要时创建）配置文件。
func NewStore(path string) (*Store, error) {
	s := &Store{path: path}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// NewStoreWithMirror 打开配置文件，并指定一个「影子路径」。
//
// 每次 Save 都会同步写一份到 mirror，保证两份永远一致。
// mirror 为空时等价于 NewStore。
func NewStoreWithMirror(path, mirror string) (*Store, error) {
	s := &Store{path: path, mirror: mirror}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cfg := &Config{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, cfg); err != nil {
			return fmt.Errorf("配置解析失败: %w", err)
		}
	}
	if cfg.Server.Port == 0 {
		// 首次安装：从 6868 往上找一个没人占的端口。
		//
		// 为什么不是 3425：Magpie 等同类网关默认占用它，装一起必冲突。
		// 为什么不是 6667：Chromium 内核有一份「受限端口」列表，6665-6669（IRC 段）
		// 在里面，浏览器访问会直接报 ERROR_PORT_BLOCKED —— 网关自己正常，
		// 但用户点「运行」跳浏览器就是一片错误页。6868 不在任何受限列表里。
		cfg.Server.Port = pickFreePort(6868)
	}
	if cfg.Server.Host == "" {
		// 默认只监听回环：这个服务能代理到付费账号，绝不该默认暴露到局域网
		cfg.Server.Host = "127.0.0.1"
	}
	firstRun := cfg.Server.AuthKey == ""
	if firstRun {
		cfg.Server.AuthKey = generateKey()
		cfg.Server.AuthKeyOrigin = "first-run-random"
	}
	s.cfg = cfg
	if len(raw) == 0 || firstRun {
		if err := s.saveConfigLocked(cfg); err != nil {
			return err
		}
	}
	// 已有配置升级上来时走不到上面的 saveConfigLocked，哨兵文件可能不存在。
	// shell 侧读不到哨兵会回退成默认值（把用户手动关掉的自动任务又打开），
	// 所以加载后无条件重写一次；幂等且很便宜。
	_ = s.writeScheduleStateLocked()
	return nil
}

// pickFreePort 从 prefer 开始往上找空闲端口，最多试 50 个。
// 找不到就返回 prefer（宁可冲突也让用户看到明确报错，而不是悄悄换个奇怪端口）。
// browserBlockedPorts 是 Chromium 内核拒绝访问的端口。
// 网关自己监听这些端口完全正常，但用户点「运行」用浏览器打开时会直接
// 报 ERROR_PORT_BLOCKED —— 表现就是「拉起来了但面板打不开」。
// 完整列表见 Chromium net/base/port_util.cc。
var browserBlockedPorts = map[int]bool{
	1: true, 7: true, 9: true, 11: true, 13: true, 15: true, 17: true, 19: true,
	20: true, 21: true, 22: true, 23: true, 25: true, 37: true, 42: true, 43: true,
	53: true, 69: true, 77: true, 79: true, 87: true, 95: true, 101: true, 102: true,
	103: true, 104: true, 109: true, 110: true, 111: true, 113: true, 115: true,
	117: true, 119: true, 123: true, 135: true, 137: true, 139: true, 143: true,
	161: true, 179: true, 389: true, 427: true, 465: true, 512: true, 513: true,
	514: true, 515: true, 526: true, 530: true, 531: true, 532: true, 540: true,
	548: true, 554: true, 556: true, 563: true, 587: true, 601: true, 636: true,
	989: true, 990: true, 993: true, 995: true, 1719: true, 1720: true, 1723: true,
	2049: true, 3659: true, 4045: true, 5060: true, 5061: true, 6000: true,
	6566: true, 6665: true, 6666: true, 6667: true, 6668: true, 6669: true,
	6679: true, 6697: true, 10080: true,
}

// IsBrowserBlockedPort 判断端口是否会被浏览器拒绝。
func IsBrowserBlockedPort(p int) bool { return browserBlockedPorts[p] }

// pickFreePort 从 prefer 开始找一个「既没被占用、浏览器也不拦」的端口。
//
// 找的时候向上扫 200 个，足够避开常见的连续占用段（比如同时装了两三个网关）。
// 每个候选都真去 bind 一次，确保不是「看起来空闲但被别的进程独占」。
func pickFreePort(prefer int) int {
	for port := prefer; port < prefer+200 && port < 65536; port++ {
		if browserBlockedPorts[port] {
			continue // 浏览器受限端口，用户打不开面板
		}
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err == nil {
			ln.Close()
			return port
		}
	}
	return prefer
}

// generateKey 生成 mp- 前缀的 32 字节随机口令。
func generateKey() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic("crypto/rand 不可用: " + err.Error())
	}
	return "mp-" + hex.EncodeToString(buf)
}

// cloneConfig 深拷贝一份配置；失败返回 nil。
func cloneConfig(cfg *Config) *Config {
	if cfg == nil {
		return nil
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil
	}
	out := &Config{}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil
	}
	return out
}

// Snapshot 返回一份深拷贝，调用方可以随便改。
func (s *Store) Snapshot() *Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.cfg)
}

// SnapshotWithGen 返回深拷贝和当前代次，供「读-改-条件写」使用。
func (s *Store) SnapshotWithGen() (*Config, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.cfg), s.gen
}

// Generation 返回当前配置代次。
func (s *Store) Generation() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gen
}

// Path 返回配置文件路径。
func (s *Store) Path() string { return s.path }

// Save 落盘（先写临时文件再 rename，避免半截文件）。
//
// 关键顺序：只有主文件写成功后才替换内存里的 s.cfg。
// 旧实现先发布内存指针再写盘，写失败时调用方收到错误，
// 但后续读取已经能看到被拒绝的配置，重启又回退 —— 状态自相矛盾。
func (s *Store) Save(cfg *Config) error {
	if cfg == nil {
		return errors.New("配置为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveCandidateLocked(cfg)
}

// SaveIfGen 只在配置代次仍等于 gen 时保存，否则返回 ErrConfigConflict。
func (s *Store) SaveIfGen(cfg *Config, gen uint64) error {
	if cfg == nil {
		return errors.New("配置为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		return ErrConfigConflict
	}
	return s.saveCandidateLocked(cfg)
}

// Update 在锁内对当前配置做字段级修改，成功落盘后才发布。
//
// 异步任务回写结果时应使用它：fn 拿到的是「此刻」的配置，
// 只合并自己负责的字段，不会用发起任务时的旧快照覆盖别人的编辑。
func (s *Store) Update(fn func(*Config) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	candidate := cloneConfig(s.cfg)
	if candidate == nil {
		candidate = &Config{}
	}
	if err := fn(candidate); err != nil {
		return err
	}
	return s.saveCandidateLocked(candidate)
}

// saveCandidateLocked 先把候选配置写盘，成功后才替换内存指针。
func (s *Store) saveCandidateLocked(candidate *Config) error {
	published := cloneConfig(candidate)
	if published == nil {
		return errors.New("配置序列化失败")
	}
	normalizeAccountRevs(s.cfg, published)
	if err := s.saveConfigLocked(published); err != nil {
		return err
	}
	s.cfg = published
	s.gen++
	return nil
}

// normalizeAccountRevs 在保存前维护账号代次。
//
// 只有凭据/身份字段变化才 +1；改名、启停、签到结果等不影响代次。
// 这样异步任务可以用 Rev 判断「还是不是发起时那个账号」。
func normalizeAccountRevs(prev, next *Config) {
	if next == nil {
		return
	}
	prevByKey := map[string]*Account{}
	if prev != nil {
		for _, p := range prev.Providers {
			if p == nil {
				continue
			}
			for _, a := range p.Accounts {
				if a != nil {
					prevByKey[p.ID+"\x00"+a.ID] = a
				}
			}
		}
	}
	for _, p := range next.Providers {
		if p == nil {
			continue
		}
		for _, a := range p.Accounts {
			if a == nil {
				continue
			}
			old := prevByKey[p.ID+"\x00"+a.ID]
			if old == nil {
				if a.Rev <= 0 {
					a.Rev = 1
				}
				continue
			}
			if accountIdentityChanged(old, a) {
				if a.Rev < old.Rev+1 {
					a.Rev = old.Rev + 1
				}
			} else if a.Rev < old.Rev {
				a.Rev = old.Rev
			}
		}
	}
}

// accountIdentityChanged 判断两个同 ID 账号是否已经不是同一代。
func accountIdentityChanged(a, b *Account) bool {
	return a.Access != b.Access ||
		a.Refresh != b.Refresh ||
		a.Type != b.Type ||
		a.UID != b.UID ||
		a.Domain != b.Domain ||
		a.Realm != b.Realm ||
		a.Email != b.Email ||
		a.Expires != b.Expires ||
		a.DeviceID != b.DeviceID ||
		a.MachineID != b.MachineID ||
		a.PublicKey != b.PublicKey ||
		a.PrivateKey != b.PrivateKey
}

// saveConfigLocked 把指定配置写盘（调用方已持有锁）。
func (s *Store) saveConfigLocked(cfg *Config) error {
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	// 同步写影子路径：失败不阻塞主保存（主文件已经落盘），
	// 但要留痕 —— 两份不一致时，下一次重启就会回退，属于必须能排查的问题。
	//
	// 注意权限现实：网关以 uid 2000 运行，而 /data/adb/modules/allin/data 的
	// SELinux 上下文是 system_file —— 目录权限看着是 777，实际 uid 2000
	// 连在里面新建文件都被拒（实测 Permission denied）。
	// 所以中转文件写在 /data/local/tmp 下（uid 2000 完全可写），
	// 由 guard.sh / service.sh 以 root 身份搬进模块目录。
	if s.mirror != "" && s.mirror != s.path {
		pending := mirrorStagingPath(s.mirror)
		if err := writeFileAtomic(pending, raw, 0o644); err != nil {
			s.mirrorErr = err.Error()
			log.Printf("配置中转文件写入失败（%s）: %v；权威盘可能落后，下次重启会回退", pending, err)
		} else {
			s.mirrorErr = ""
		}
	}
	// 哨兵文件不是主配置，写失败不能影响保存结果（旧版脚本还能靠回退跑）。
	_ = s.writeScheduleStateForLocked(cfg)
	return nil
}

// ConfigStagingPath 是配置中转文件的固定路径。
//
// 为什么不用模块目录：见 saveLocked 里的说明，SELinux 挡住 uid 2000。
// /data/local/tmp 两边都能写，guard.sh 以 root 搬过去。
const ConfigStagingPath = "/data/local/tmp/allin-config.pending"

// configStagingOverride 允许测试改写中转路径。
//
// 为什么必须有：测试如果直接写真实的 ConfigStagingPath，
// guard.sh 会把它当成「面板刚写的配置」搬进权威盘 ——
// 一次 go test 就能把生产配置覆盖成测试数据（2026-12-03 实际发生过：
// 权威盘被写成 port=6869、providers=[pa,pb,pc]）。
var configStagingOverride atomic.Value

// SetConfigStagingPathForTest 只给测试用：把中转路径指到临时目录。
// 传空字符串恢复默认。
func SetConfigStagingPathForTest(p string) {
	configStagingOverride.Store(p)
}

// stagingPath 返回当前生效的中转路径。
func stagingPath() string {
	if v, ok := configStagingOverride.Load().(string); ok && v != "" {
		return v
	}
	return ConfigStagingPath
}

// mirrorStagingPath 返回影子路径对应的中转文件路径。
//
// 当前只有模块化部署会设 mirror，统一用固定中转路径；
// 其它场景（单文件部署）mirror 为空，走不到这里。
func mirrorStagingPath(mirror string) string {
	_ = mirror
	return stagingPath()
}

// writeFileAtomic 原子写一个文件（先写 .tmp 再 rename），必要时建父目录。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ScheduleStateName 是自动任务哨兵文件名，与 config.json 同目录。
//
// 为什么要有这个文件：service.sh 是 busybox ash + busybox sed，
// 而 config.json 是 MarshalIndent 出来的多行缩进 JSON。
// 用 sed 逐行正则去抠多行 JSON 里的字段既脆弱又踩过坑——
// 早期写给 autoCheckin 的正则用了 BRE 的 `\|` 分支，
// 而 busybox sed 不支持 `\|`，于是开关永远读不到、永远回退成 true，
// 面板上「关闭自动任务」从来不起作用。
//
// 所以由 Go 侧在每次保存时顺手写一个单行、无空格、键序固定的哨兵文件，
// 让 shell 只需要最朴素的 `key=value` 切分即可，彻底避开 JSON 解析。
//
// 格式（每行一个，顺序固定）：
//
//	autoCheckin=1
//	checkinHours=9,21
const ScheduleStateName = "schedule.state"

// writeScheduleStateLocked 写当前内存配置对应的哨兵文件（调用方已持有锁）。
func (s *Store) writeScheduleStateLocked() error {
	return s.writeScheduleStateForLocked(s.cfg)
}

// writeScheduleStateForLocked 写指定配置对应的哨兵文件。
//
// 保存时必须传「即将落盘的候选配置」：saveCandidateLocked 在写盘成功前
// 不会替换 s.cfg，若这里读 s.cfg 会把上一版开关写进哨兵。
func (s *Store) writeScheduleStateForLocked(cfg *Config) error {
	auto := 0
	if cfg != nil && cfg.Schedule.AutoCheckinEnabled() {
		auto = 1
	}
	var hours []int
	if cfg != nil {
		hours = cfg.Schedule.Hours()
	} else {
		hours = []int{9, 21}
	}
	parts := make([]string, 0, len(hours))
	for _, h := range hours {
		if h < 0 || h > 23 {
			continue
		}
		parts = append(parts, strconv.Itoa(h))
	}
	if len(parts) == 0 {
		parts = []string{"9", "21"}
	}

	body := "autoCheckin=" + strconv.Itoa(auto) + "\n" +
		"checkinHours=" + strings.Join(parts, ",") + "\n"

	path := filepath.Join(filepath.Dir(s.path), ScheduleStateName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// FindProvider 按 id 找供应商。
func (c *Config) FindProvider(id string) *Provider {
	for _, p := range c.Providers {
		if p != nil && p.ID == id {
			return p
		}
	}
	return nil
}

// FindGroup 按 id 找路由组。
func (c *Config) FindGroup(id string) *Group {
	for _, g := range c.Groups {
		if g != nil && g.ID == id {
			return g
		}
	}
	return nil
}

// SplitModel 把 "provider/model" 拆开。
func SplitModel(model string) (providerID, modelName string, ok bool) {
	i := strings.IndexByte(model, '/')
	if i <= 0 || i == len(model)-1 {
		return "", "", false
	}
	return model[:i], model[i+1:], true
}

// Redacted 返回脱敏副本，供管理接口展示。
func (c *Config) Redacted() *Config {
	clone := c
	out := *clone
	out.Server = clone.Server
	if out.Server.AuthKey != "" {
		out.Server.AuthKey = mask(out.Server.AuthKey)
	}
	out.Providers = make([]*Provider, 0, len(clone.Providers))
	for _, p := range clone.Providers {
		if p == nil {
			continue
		}
		cp := *p
		cp.APIKey = mask(cp.APIKey)
		cp.Accounts = make([]*Account, 0, len(p.Accounts))
		for _, a := range p.Accounts {
			if a == nil {
				continue
			}
			ca := *a
			ca.Access = mask(ca.Access)
			ca.Refresh = mask(ca.Refresh)
			cp.Accounts = append(cp.Accounts, &ca)
		}
		out.Providers = append(out.Providers, &cp)
	}
	return &out
}

func mask(v string) string {
	if v == "" {
		return ""
	}
	if len(v) <= 10 {
		return "***"
	}
	return v[:6] + "..." + v[len(v)-4:]
}

// TrimBudgetValue 返回裁剪预算；0 或未配置表示用默认阈值。
func (s *Server) TrimBudgetValue() int {
	if s.TrimBudget == nil || *s.TrimBudget <= 0 {
		return 0
	}
	return *s.TrimBudget
}

// TrimEnabledOn 返回裁剪开关状态，默认开启。
func (s *Server) TrimEnabledOn() bool {
	return s.TrimEnabled == nil || *s.TrimEnabled
}
