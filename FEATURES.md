# All In Go 版功能清单

版本：v1.69.0-go（对齐上游 All-in 1.2.160）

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
