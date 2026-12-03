# 上游 All-in 1.2.160 → 1.2.190 变更通读清单

上游仓库 `xunianooo/All-in`，`71de75d`(1.2.160/168) → `c8e07dd`(1.2.190/198)。
三次发布提交：a9d7578(1.2.161/169)、cbd4c32(1.2.174/182)、c8e07dd(1.2.190/198)。
117 个文件、+15068/−934 行。

## A. 新供应商：豆包工作（doubao-work）

6 个新文件，共约 3000 行。

| 文件 | 行数 | 职责 |
|---|---|---|
| DoubaoWorkAuth.java | 787 | 网页 session、cookie 校验、模型目录、额度/只读签到、冷却 |
| DoubaoWorkProtocol.java | 712 | 请求拼装、prompt 压缩、工具调用桥接、用量估算 |
| DoubaoWorkModels.java | 463 | office 模式模型目录、倍率、effort 映射 |
| DoubaoWorkStream.java | 530 | patch 式 SSE → OpenAI chat.completion.chunk |
| DoubaoWorkImage.java | 397 | 四步图片上传（AWS S3 V4 签名 imagex + TOS 直传） |
| DoubaoWorkImageSource.java | 136 | 只允许公网地址的图片下载（DNS 校验、禁重定向） |

关键常量：
- `BASE = https://www.doubao.com`，`LOGIN_URL = /chat/`
- `FALLBACK_BOT = 7338286299411103781`，`CAMPAIGN_SCENE = pc_incentive_task_mvp_v3`
- `MAX_CHARS = 262144`，`SAFE_CHARS = 240000`（prompt 上限）
- effort 映射：3=low 4=medium 5=high 6=xhigh 7=max 8=auto
- 图片上限 20MB；imagex service `a9rns2rl98`，region `cn-north-1`
- 工具协议用「单 JSON 对象」约定，不用原生 tool_calls

## B. WorkBuddy 增强

### B1. 生图/改图（WorkBuddyImages.java，689 行，新增）
- 端点：`GENERATIONS_PATH` / `EDITS_PATH`（`/v1/images/generations`、`/v1/images/edits`）
- 国区默认：`hunyuan-image-alpha`、`hunyuan-image-alpha-edit`
- 国际版默认：`hy-image-3.5`
- 死模型：`gpt-image-2.5-sunburst`
- 视频模型：`kling-video-v3`、`minimax-video-h3`、`seedance-2.5`
- 标签识别：`text-to-image`/`image-to-image`（图片）、`text-to-video`/`image-to-video`（视频）
- 图片/视频模型必须从文本 chat 目录里排除

### B2. Chat 工具签名恢复（WorkBuddyChatSignatures.java，110 行，新增）
- 同 scope + 同 tool_call id 集合 → 恢复 `extra_fields`（签名）
- TTL 20 分钟，最多 64 轮，单轮 65536 字符
- 解决：续轮工具调用签名丢失 → 上游 11148/配对失败

### B3. WorkBuddyPolicy 变更
- 新增 `imageHeaders()`：图片路由的鉴权限定在固定端点
- `endpointHeaders()` 增加 `imageRoute` 参数，路径白名单按路由类型分支
- 图片路由缺 domain 时 `X-Domain` 兜底为 `expectedHost`

### B4. WorkBuddyAutoTask 变更
- 域名白名单收窄：去掉 `www.codebuddy.cn`
- 新增桌面端头：`X-Client-Version`/`X-Client-Platform: windows`/`X-Client-Product: WorkBuddy`
- 下线任务：`Sequential_Tasks_[4-7]`、`Expert_Philanthropy`、`WorkBuddy_Valorant`
- MP 任务间隔调整：动作 2s、对话 45s + 10s 抖动
- 报表 origin 从 `codebuddy.cn` 改为 `ORIGIN_WEB`

### B5. 额度/路由（AccountRoutingPolicy）
- 新增 `outlasts` 概念：套餐重置后仍有效的额外积分
- `resetShare` 按 `(left - outlasts) / total` 修正，避免把过期积分算成可用

## C. Trae 增强

### C1. TraeSettlement.java（142 行，新增）
- 用「会话累计账单」反推单轮真实用量
- 逻辑：读会话账单 → 减 baseline → 与流内 usage 精确比对
- 对不上就标记 `unsafe`，后续轮次不再尝试（防止错账传染）
- 用途：补齐缓存命中（cache hit）与已结算积分

### C2. TraeProtocol 兼容性
- `refusal` / `annotations` 字段：允许 assistant 角色携带，但必须是空值
- `tool_calls[].index` 字段：允许，但必须是非负整数
- `arguments` 允许空 → 归一化为 `{}`
- 文本工具调用识别新增 DSML 标记：`<｜DSML｜...>`、`<|DSML|...>`
  （DeepSeek 的 XML 风格工具调用）
- `PARAM_OPEN` 正则放宽，支持无 name 属性的参数标签
- 代码示例/普通文本不再被误判为工具调用（要求 `{` 开头或含 `<arg_key>`）

### C3. TraeStream
- 新增 `settleWith()` 钩子：终止帧时用 TraeSettlement 补算 usage
- 错误信息脱敏：`Trae protocol:` 前缀的消息只保留 ASCII 安全字符，截 120 字
- 聚合响应读取加 `finally { r.releaseBudget(); }`

## D. 其他供应商

### D1. CatPawUsage.java（70 行，新增）
- 从 `contextInfo.usage` 读实际用量
- 字段兼容：`prompt_tokens`/`promptTokens`、`cache_read_tokens`/`cacheReadTokens` 等
- `prompt_tokens` 修正为**含缓存**：`input + read + write`，
  若 total 更可信则用 `total - output`
- 一次工具调用涉及两轮推理时，两轮用量合计

### D2. RaccoonThinking.java（44 行，新增）
- 按模型目录的 `raccoon_thinking.display_levels` 转换档位
- `reasoning_effort` → `raccoon_thinking_level`
- 映射：minimal=1 low=2 medium=3 high=4
- `none`/`off`/`disabled` → 移除该字段
- 目录未提供档位时保持原请求格式

## E. 网关基础设施

### E1. GatewayPort.java（新增）
- 默认端口 `3425`（与 Go 版的 6868 不同，按需保留）
- 范围 1024–65535，持久化在 SharedPreferences（与配置备份解耦）
- 端口占用探测超时 220ms，可重试或切备用端口

### E2. 保活三件套（新增）
| 文件 | 行数 | 职责 |
|---|---|---|
| GatewayKeepAlivePolicy.java | 299 | 冻结检测策略（纯逻辑，可单测） |
| KeepAliveAccessibilityService.java | 76 | 可选无障碍防冻结，不读屏幕内容 |
| GatewayTileService.java | 92 | 快捷设置磁贴，唤醒/修复/开关 |

关键常量：稳态探活 45s、锁屏宽限 10s、锁屏安全超时 10min、
冻结判定间隔 180s、提示冷却 24h。

### E3. AudioRetryPolicy.java（47 行，新增）
- 静音音频保活重试：2s→4s→8s→16s→32s，最多 5 次
- 通话恢复 15s、扩展恢复 60s

### E4. BridgeRequestExecutor.java（76 行，新增）
- 双通道线程池：快通道（本地 API）/ 慢通道（出站供应商）
- 快通道 12/16/64，慢通道 8/12
- 目的：慢的出站请求不能饿死 `/api/status` 等本地接口

### E5. BridgeSocketIdentity.java（48 行，新增）
- 出站 socket 与本地 listener accept 的 socket 配对
- accept 超时 1200ms

### E6. UsageLedger 大改（+1032 行）
- 新增行数上限：保留 2048 行、待处理 512 行、补丁缓存 65536
- 摘要/热力图查询缓存（`cachedSummaryKey`/`cachedHeatmapKey`）
- `DayKeyCache` 日期格式化缓存
- 文件热力摘要缓存（按 length+modified 判失效）
- 有界行读取 `forEachBoundedLine`，单行上限 512KB
- `settledCredits` 字段校验（`validSettledCredits`）

### E7. 新增 API 路由
- `POST /api/keepalive/repair`
- `POST /api/permissions/prompt-dismiss`
- `POST /api/auth/doubao-work/add`
- `POST /api/auth/workbuddy/poll-login`
- `/api/providers/account-routing`、`/api/providers/billing`
- `POST /v1/images/edits`（新增，原来只有 generations）

## F. 与 Go 版的关系（实施优先级）

### 已确认与 Go 版一致的
- **上下文裁剪**：上游 `ContextGuard.java` 是**全局调用**（GatewayServer:10004，
  在所有供应商之前），与 Go 版 v1.136.0 的 `applyContextTrim` 方向一致。
  上游 `maxBodyBytes` 默认 **0（不限制）**，需用户手动设；
  Go 版默认带 4MiB 硬闸（实测 Trae 上游 4.18MB 能收、6.29MB 必挂）。
  上游多出的能力：`keepRecent`(默认12)、`reserveTokens`(4096)、
  `X-Magpie-Context-*` 响应头回传、图片 token 统计、超预算返回 413。

### 优先级 P0（影响正确性，建议尽快移植）
1. **TraeProtocol 的 DSML 工具调用识别**：DeepSeek 风格 XML 工具调用当前识别不了，
   会当成普通文本 → 工具不执行
2. **TraeProtocol 的 refusal/annotations/index 兼容**：当前会直接 400
3. **TraeSettlement**：Trae 缓存命中与积分结算不准
4. **WorkBuddyChatSignatures**：续轮工具调用签名丢失导致失败
5. **CatPawUsage**：用量少算缓存部分

### 优先级 P1（新功能）
6. **豆包工作供应商**（整家新增，3000 行）
7. **WorkBuddy 生图/改图**（689 行 + `/v1/images/edits` 路由）
8. **RaccoonThinking**（档位映射，44 行，成本低）

### 优先级 P2（Go 版不适用或需另做设计）
9. GatewayPort：Go 版已有端口配置，无 SharedPreferences 概念
10. 保活三件套 / AudioRetryPolicy / BridgeSocketIdentity：
    都是 Android App 前台服务的概念，Go 版是独立二进制，由 KernelSU 模块
    guard.sh 守护，机制不同
11. BridgeRequestExecutor：Go 版天然并发，无 WebView JavaBridge 阻塞问题
12. UsageLedger 性能优化：Go 版是内存统计，无 JSONL 账本文件

## G. 通读方法备忘

```bash
cd /workspace/allin-upstream
git fetch origin
git log --oneline 71de75d..c8e07dd
git diff --name-status 71de75d..c8e07dd
git diff --stat 71de75d..c8e07dd
# 逐个看新文件
git show c8e07dd:app/src/main/java/com/gaeul/allin/<File>.java
# 看某个模块的变更
git diff 71de75d..c8e07dd -- app/src/main/java/com/gaeul/allin/<File>.java
```
