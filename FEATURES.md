# All In Go 版功能清单

版本：v1.168.0-go（对齐上游 All-in 1.3.0-test）

## v1.168.0 UI与Token优化（2026-12-18）
- UI loader：总览、任务、供应商、用量、日志、设置页将互相独立的只读 GET 并行加载，减少弱网串行等待。
- 面板 `api()` 增加同 URL + 同口令的 GET in-flight 合并；写请求不合并，口令变更不会复用旧身份请求。重复点击当前标签不再重复启动整页 loader；reload 可强制刷新。
- 日志页移除 loadLogs 内部重复拉质量/工具统计；用量细分不再自动附带请求日志请求，逐请求记录仍可由专用按钮按需加载。
- 页面回前台只刷新当前页；取消独立额外的 status/models/health 请求风暴。GET 合并吸收 focus 与 visibility 事件重叠。
- 账号用量表新增缓存命中率及有效观测数；未上报缓存信息显示「—」，不误显示为 0%。
- 工具统计改为每请求按工具名去重计一次声明，避免同一请求内重复定义让声明量虚高。
- 保留产品默认：不自动删工具、不改写用户消息/工具 schema、不通过模型代理读取 UI 状态接口。
- 设备样本证据：最近请求体 1,103,219 bytes，175 个工具、424 条消息；按粗估工具定义约 40.4k tokens、messages 约 252.2k tokens。历史 account usage 快照约 2.09B 输入 / 2.74M 输出（约 763:1）；quality 快照显示裁剪估算节省约 966M tokens。两个快照保存时间相差约 2.3 天，不能当成同一时间窗，也不能把裁剪估算等同实际账单节省。
- 验收：内嵌 JS `node --check`、面板静态回归测试、全量 Go tests / vet、arm64 构建及版本三处核对。

## v1.167.0 全面审计修复（2026-12-18）
- 统一 `Responses`、`Images`、`Images Edits` 的入站请求体读取：framing、大小限制、内存预算均在进入专用逻辑前执行；图片采用二进制安全读取；带 `Content-Length` 的请求若实际 body 超声明长度也拒绝。
- 豆包 SSE 空事件/心跳从递归跳过改成循环，避免长连接大量注释帧累积调用栈；新增 10,000 个心跳帧回归测试。
- WorkBuddy token 刷新不再忽略响应体读取错误，防止截断 JSON 中已出现 access 字段时误判刷新成功；新增错误注入测试。
- 流式 loop guard 或工具结构异常中断时，不再按上游 HTTP 200 计作成功。
- 在线更新先校验 ZIP：限定允许的文件清单、拒绝绝对/穿越路径、反斜杠路径、符号链接、重复条目、未知条目和超大解压体积；新增恶意路径回归用例。
- service/guard 应用配置 staging 后不再用可能较旧的运行副本覆盖刚写入的配置。
- 网关找不到 `setuidgid` 时拒绝以 root 启动，保留 shell UID 隔离边界。
- `Store.Save` 落盘失败时恢复旧内存配置；临时文件使用同目录随机唯一文件名，写入 fsync 后原子替换，并尽力同步父目录。
- 承接 v1.166.0：OAuth IPv6 回环绑定失败显式报错并关闭已成功创建的 IPv4 listener。

## v1.166.0 变更（2026-12-18）
- 修复 OAuth 本机回调在 IPv6 `::1` 监听失败时被静默当作成功的问题。`localhost` 可能解析到 IPv6；旧逻辑只保留 IPv4 listener 并返回已就绪，浏览器回调将无法到达。现在双栈任一绑定失败都会关闭已成功创建的 listener 并返回带端口上下文的错误，现有登录流程会提示用户粘贴完整回调 URL。
- 新增 `TestStartCodeWaiterClosesIPv4WhenIPv6BindFails`，模拟 IPv6 bind 失败，验证返回错误、无半成品 waiter 且 IPv4 listener 被关闭。
- 验收：`go test ./...`、`go vet ./...`、Linux/arm64 静态构建及模块 ZIP 版本一致性检查通过。竞态检测因当前 chroot 的 ThreadSanitizer 地址空间不支持而无法运行。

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

