# All In Go 版功能清单

版本：v1.165.0-go（对齐上游 All-in 1.3.0-test）

## v1.165.0 变更（2026-12-06）
- **浮条跟随到登录标签页**（用户核心痛点：跳到新登录标签页时那个标签没有浮条、看不到进度；上游登录页是别人域名塞不进浮条）：
  - 新增网关自有「登录状态页」`web/auth-status.html`，serve 在 `/auth-status`（不需口令打开，从 localStorage 读 key/flowId/url）。带与面板同款固定浮条、打开上游登录页按钮、复制登录链接、设备码显示、实时状态轮询（`/api/auth/<vendor>/poll?flowId=` 每 3 秒）、完成/失败明确提示。
  - 面板新增 `openAuthStatus(vendor,url,label,userCode)`，所有「前往登录」入口改为打开状态页：通用 8 家 btnAuthGo、WorkBuddy/Trae 的 btnAuthGo+btnLoginExt。状态页从 `allin.pendingLogin.v1` 接参数（localStorage 不可用时用 URL 参数兜底），workbuddy-ai 归一到 workbuddy poll 路径。
  - 回归 `auth_status_test.go` / `auth_callback_test.go`；panel_test 白名单加 URLSearchParams。
- 承接 v1.164.0：回调不挤掉面板 + onBackToPanel 兜底；v1.163.0：登录三处竞态 + StreamLoopGuard。

## v1.164.0 变更（2026-12-06）
- **登录不再挤掉网关面板**（用户实测痛点：授权回调跳回面板、或"在浏览器打开"同标签跳转，把网关页顶掉，浮条/轮询全没、感知不到登录完成）：
  - OAuth 回调页（provider_auth.go）去掉 `setTimeout(location.href=...6868)` 自动导航，改为静止页面 + `postMessage({type:'allin-auth-done'})` 通知 opener + 用户主动点的「切回网关面板」按钮。
  - `btnLoginExt`（在浏览器打开）从 `window.location.href=url` 同标签跳转改为 `window.open(url,'_blank')`，网关页留在原地（保留 opener 供 postMessage）。
  - 面板新增 `onBackToPanel()` 兜底：`visibilitychange` / `pageshow`(bfcache) / `focus` 三处触发，切回来无条件恢复浮条 + 即时 `pollOnce`，不依赖 opener/postMessage 是否成功；收到 `allin-auth-done` 消息也立即刷新。
  - 回归 `auth_callback_test.go`：锁住回调页无自动导航、有新标签打开、有 onBackToPanel 兜底。
- 承接 v1.163.0：登录三处竞态修复（双换票/failed 不删流/replaceID 竞态）、StreamLoopGuard 流式复读熔断。

## v1.163.0 变更（2026-12-06）
- **供应商登录三处真 bug**（`internal/gateway/provider_auth.go`，子智能体审查 + 逐行核对确认）：
  - 回调钩子 `armAuthWaiter` 与面板 `poll` 拿同一个一次性 authorization code 从两条路换票，第二次必 `invalid_grant` → 表现为「账号其实写入了，面板却报登录失败」。给 `authFlow` 加 `sync.Once + 结果缓存`（`exchangeOnce`），codex/raccoon/antigravity 三条路共享换票结果；回调成功后不再删 flow，改由面板 poll 读终态统一删，消除误报。
  - `failed` 态不删 flow → 面板继续 poll、code 已用过反复失败死循环。done/failed 都当终态清理。
  - `replaceID` 赋值晚于 `armAuthWaiter`（回调 goroutine 读）构成 data race，回调早到时读空 → 重登不摘旧号留 401 死号。赋值移到钩子装载前。
  - `authVendorNames()` 写死 8 家漏了 doubao-work/loomy/zcode → 改为从 `authVendors` map 动态生成。
  - 回归 `auth_flow_fix_test.go`：16 goroutine 并发换票只跑 1 次、失败结果共享、supported 列表完整。
- **StreamLoopGuard 流式复读熔断**（`internal/gateway/loop_guard.go`，对齐上游 1.3.0-test）：思考/正文陷入短句循环（256 窗口内一种单元占比过半）或无断句长复读（连续 2 个 4096 单元词表≤8）时，经 `flushCopyWithStop` 切断上游 SSE 停止烧额度，给客户端明确错误帧 `loop_guard`。防误杀：hasWord 要求纯字母词、单字符填充排除、占比门槛；正常代码/表格/十六进制/多样输出均不触发（单测覆盖）。`sseInspector` 兼容 OpenAI/Anthropic/Responses 三种 delta。
- 承接 v1.162.0：面板重构（总览重排 + 独立任务页）、自定义中转站 bug、PrefillCompat/AnthropicShapesPolicy 协议兼容重试。

## v1.162.0 变更（2026-12-06）
- **面板重构**：总览页顺序改为 接入配置 → 接入模型（同步上游模型 + 检测可用性 + 勾选）→ 运行概览；自动任务、签到、额度、积分、手动跑批、思考强度移到独立「任务」页。回归测试 `panel_layout_test.go` 锁住布局。
- **修自定义中转站 bug**：编辑已有 custom 供应商再保存不再报「不支持的上游协议」——加显式「按自定义中转站保存」开关、编辑时回填协议/认证/请求头、后端对显式 `type=custom-api` 做协议/认证默认值兜底；`/api/providers` 回传 type/protocol/authMode/headers 供前端回填。
- **对齐上游 1.3.0-test 协议兼容机制**（`internal/gateway/compat_retry.go`）：
  - PrefillCompat：非原生 Anthropic 客户端以纯 assistant 消息结尾、上游拒 assistant prefill 时，补一条最小 user 轮（`Continue.` / compact 场景写摘要）单次重发；原生 `/v1/messages` 不代猜。
  - AnthropicShapesPolicy：`messages[i].role == "system"` 被拒时，把内联 system 折叠到顶层 `system` 字段单次重发。
  - 只认 400/422，畸形错误体视为证据不足放弃，同账号同 attempt 重发不消耗换号次数，`[COMPAT]` 日志可追踪。
- 承接 v1.161.0：WorkBuddy 首字节超时 6s→20s、网络类失败禁用封顶 2 分钟、签到状态文案澄清。

## 协议入口
- OpenAI：`/v1/chat/completions`、`/v1/models`、`/v1/responses`、`/v1/images/generations`
- Anthropic：`/v1/messages`
- 跨协议桥接（OpenAI ↔ Anthropic，非流式）

## 供应商（10 家接了额度查询）
| 供应商 | 额度查询 | 签到 | 端点 |
|---|---|---|---|
| workbuddy | ✅ | ✅ | `/v2/billing/meter/get-user-resource`、`/v2/billing/meter/daily-checkin` |
| codex | ✅ | — | `chatgpt.com/backend-api/wham/usage` |
| cline | ✅ | — | `api.cline.bot/api/v1/users/me`、`/users/me/plan/usage-limits` |
| github-copilot | ✅ | — | `api.github.com/copilot_internal/user` |
| catpaw | ✅ | — | `catx.nocode.cn/api/gateway/credit/balance` |
| qoder_cn | ✅ | ✅(手动) | `gateway.qoder.com.cn/sash/api/v2/me/usage` |
| raccoon | ✅ | ✅ | `xiaohuanxiong.com/api/web/points/v1/balance`、账单核对签到 |
| minimax-code | ✅ | ✅ | `www.minimaxi.com/backend/account/token_plan/remains_percent` |
| loomy | ✅ | ✅ | `/api/v2/points/records` |
| trae-cn | ✅ | ✅ | `api.trae.cn/trae/api/v2/pay/ide_user_ent_usage`、`/v2/ug/checkin_credits/*` |
| zcode | — | ✅ | `zcode.z.ai/api/v1/zcode-plan/gift/claim` |

## 额度语义（对齐上游 ProviderAllowance）
- `nil` = 读不到，**绝不等于已用尽**
- 单位区分：`percent` / `credits` / `requests` / `USD` / `count`
- Copilot：`unlimited + has_quota=false` 记为 0（不是无限）
- Qoder：三个顺序池任一读不全就整份作废
- MiniMax：`status=2` 强制剩余 0；非 general 模型单独成池
- Trae：`credits_limit=-1` 为无限

## 签到语义（对齐上游 CheckinCenter）
- 意图先落盘、再领取，`unknown` 当天不重放
- 「成功」必须有上游明确回执，余额变动不算证据
- Raccoon 走账单核对：只有 `daily_grant` 记录才算领到
- Trae 业务码：9074/9095 → ineligible，其它非 0 → rejected

## system 角色折叠（v1.113.0 新增，默认关闭）

转发前把 `messages[]` 里的 `role=system` / `role=developer` 改成 `role=user`，内容不动。

**为什么需要**：WorkBuddy 对「system / developer 角色」的请求会回
`400 {"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`。

**实测（真机、真实上游，同一份 32KB 请求：8121 字 developer 提示词 + 64 tools + stream=true + reasoning_effort=high）**

| 配置 | 结果 |
|---|---|
| 开关关闭 | 400 `code:11128` |
| 开关开启 | 200 正常出流 |

**角色判定矩阵（同一账号、同一内容，各打 10 次）**

| role | 通过率 |
|---|---|
| developer | 0/10（全 400） |
| system | 10/10 |
| assistant | 400（`11151 a message has empty content`） |
| user | 10/10 |

换第二个账号复测结论一致。

**边界（都有单测锁住）**

- 只改 `role`，内容一字不动；`tag` 可选加 `[system] ` 前缀帮模型区分
- `user` / `assistant` / `tool` 一个都不碰（动了会断工具配对 11148）
- `tools` 原样透传（改写会打乱前缀缓存，整段从约 10% 计价变全价）
- 接线在 scrub 之后、提示词注入之后、构造上游请求体之前 ——
  放注入之前的话，注入新塞的那条 system 又会被上游拒
- Anthropic 形态不动（system 是顶层字段，折进 messages 会改变整个结构）
- 与 `refusal.go` 的 `SystemAsUserCandidate` 分工：那个是被动（撞到 400 才改、
  只认 system、要求只有 role+content 两个键），这个是主动（转发前按配置折）

**面板**：设置 → 系统提示词注入 → 「system 角色折叠」折叠区，两个开关独立保存。

## 网关中间件（v1.69.0 新增，五项全部生效）
- **模型映射** `modelMap` / `modelMapByProvider`（在 provider.Resolve 之前生效）
- **参数覆盖** `paramOverride.set` / `.delete`（可按供应商覆盖）
- **system 注入** `systemPrompt` + `prepend`/`replace` + 跳过列表
- **思维链标签** `thinkTags`：`strip` / `toContent`
- **敏感词** `wordGuard`：`mask` / `reject`，作用于输入与回复
- 铁律：钩子出错一律原样放行

## 用量统计
- `/api/usage` 明细 + 按天
- `/api/usage/summary` 汇总
- `/api/usage/heatmap` 按天热度（小时维未采样，如实返回 0）
- `/api/usage/csv` 导出（带 BOM，Excel 直接打开）
- `/api/accounts/usage` 按账号积分消耗

## 账号路由（四种）
- `sticky` 会话绑定（默认，缓存最省）
- `rotate` 轮转
- `balance` 按余额比例均摊
- `expiry` 按到期时间（**跳过吞吐窗口**，只优先真正会作废的积分）

## 换号策略
- 余额保底 `reserveAmount` + 严格模式 `reserveStrict`
- 新会话门槛 `sessionMinCredits`
- 缓存保护 `protectCache` + `cacheKeepRate`
- 出错冷却 `cooldownOnError`
- 最大尝试 `maxAttempts`
- 全部可在面板 `/api/switch-policy` 即时调整

## 健康与身份
- `/api/health` 返回 `ok` / `service` / `instance` / `version` / `providers`
- `instance` 每次启动重新生成，供探活方识别「网关重启过」

## 凭据失效处理（v1.69.0 修复）
- 401/403 连续 3 次 → `needRelogin`，冷却 7 天
- `needRelogin` 的账号：不参与选号、不进冷却兜底、不解绑后复用、不刷额度
- 这是「网关一直失败」的根因修复

## v1.160.0 失败自动禁用 + 修模型检测假通过

### 失败自动禁用
- 配置：`server.switchPolicy.failDisableOnFailure`（默认 true）、`failDisableMinutes`（默认 60，1-1440）
- 接口：`GET/POST /api/fail-disable`，action = set / clear / clearAll
- 面板：路由页「失败自动禁用」卡片，可开关、调时长、看剩余时间与原因、单条或全部解除
- 键：`groupID|provider/model`，裸调用用 `*` 通配
- 只排到链尾，不删除：全部候选被禁时仍按原顺序照打
- 实测：降级链 6 步 → 4 步，耗时 7.3s → 1.3s

### 修模型检测假通过（两个 bug 叠加）
1. `probeBusinessCode` 对整段 SSE 做 json.Unmarshal 必失败（invalid character 'd'），
   流里的 14018/11158 读不到 → 新增 `probeSSEBusinessCode` 逐帧扫描
2. `streamHasContent` 把「只有 role 空帧」当通过 → 改为必须有
   content/reasoning/tool_calls 或 finish_reason

实测：workbuddy-ai 三模型准确报 14018 / 11128；trae-cn 正常模型照常可用。
测试：`model_probe_sse_test.go`（9 个）+ `fail_disable_test.go`（5 个）

