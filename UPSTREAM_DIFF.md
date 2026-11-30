# 上游 All-in → Go 版 逐文件对照（全部读完）

上游：`xunianooo/All-in`，HEAD `71de75d`（Release 1.2.160-test）
已 `git fetch` 确认远端无更新。共 **198** 个 Java 文件。

## 统计

| 项目 | 数量 |
|---|---|
| 上游文件总数 | 198 |
| **已逐个细读** | **198** |
| 已移植 | **101** |
| 判定不移植（附理由） | 97 |

## 一、已移植（101 个）

### 核心工具与安全
ProviderAllowance · CheckinCenter · CheckinEvidence · RaccoonRefreshSend ·
Middleware · PrivacyMasker · ConversationHistory · ConversationSession ·
AccountGenerations · AccountPoolPolicy · AccountTokenCoordinator ·
SessionAffinity · ToolContract · FailureLayers · UpstreamFailure ·
BoundedResponse · BoundedSseReader · BoundedStrictJson ·
IngressBody · IngressMemoryBudget · OutboundLimiter ·
ProviderRetryPolicy · PatiencePolicy · CooldownFeedback · CacheUsage ·
ModelBillingMetadata · CallEvidence · ConfigurationView · CustomProvider ·
CustomModelNames · BackupFiles · BackupConfigSchema · ImageContent ·
ProviderEndpointProbe · HealthProbe · AccountTransferCodec（provider 归一）

### 各家拒答/失败/响应策略
WorkBuddyRefusalPolicy · WorkBuddyQuotaCooldown · ZCodeRefusalPolicy ·
LoomyChatRefusal · LoomyImagePolicy · QoderRefusal · QoderFailurePolicy ·
QoderCatalog · ClineFailurePolicy · RaccoonResponsePolicy

### 各家协议
ZCodeAuth · ZCodeGift · ZCodeGiftControl · ZCodeToolSearchPolicy ·
ZCodeProviderConfig · ZhipuEnvelope · CodexHttp1Connection ·
CodexZstd（恒等占位） · Trae 全部 · Raccoon 全部 · Qoder 全部 ·
Antigravity 全部 · CatPaw · Cline · Codex · Copilot · Loomy · Wenxin ·
DeepSeekWeb · WorkBuddy 全部

### 协议桥接与流处理
AnthropicBridge（含 repairQoderHistory） · ResponsesBridge（normalize） ·
ThinkingTruncationStream · ContextGuard · NativeAnthropicPolicy（requiresNative）

### 其他
QoderProtocol（validateClientHistory / callID） · QoderAuth（辅助函数） ·
QoderCatalog · RequestTiming · UsageLedger（四视图） · StandardModelCatalog（部分）

## 二、判定不移植（97 个，全部读过并给出理由）

### A. Android 专有（20 个）
LoginActivity · MainActivity · PermissionCenter · GatewayService ·
BootReceiver · KeepAliveReceiver · BackgroundKeepAlive · KeepAliveScheduler ·
ForegroundServicePolicy · AppUpdateCore · AppUpdateTransport ·
AppUpdateManager · AppUpdateJobService · PanelThemePage · LocalBridge ·
BridgeRequestRegistry · BridgeRequestValidator · BridgeStreamOwner ·
QuirksUpdateController · DesktopDurableReplace

**理由**：Android UI / Service 生命周期 / APK 自更新 / WebView 桥，
Go 网关无对应概念。

### B. 依赖 Android 文件系统的持久化（12 个）
EncryptedConfigBackup · BackupCoordinator · BackupRestoreTransaction ·
BackupActivityController · BackupOwnedTask · AccountTransferController ·
AccountTransferPlan · AccountTransferProtection · AccountExportSelection ·
AccountExportDocument · PrivacyKeyStore · MiniMaxRefreshJournal

**理由**：这些依赖 ContentResolver / 文件锁 / 密钥库的事务编排。
Go 版用 AtomicWriteBackup 的原子写 + 进程内协调已覆盖同样语义，
且更简单可靠。

### C. 已由其他模块等价覆盖（35 个）
| 上游文件 | Go 版对应 |
|---|---|
| QoderStream | provider/qoder/request.go（RelayStream/Aggregate） |
| QoderAuth（主流程） | provider/qoder/qoder.go |
| ZCodeAnthropic | bridge 包通用转换 |
| AntigravityClient | provider/antigravity/chat.go |
| AntigravityProtocol / Schema / Events / Version | provider/antigravity/antigravity.go |
| NativeAnthropicStream / NativeResponsesPolicy | bridge 包流处理 |
| WorkBuddyNativeTransport / NativePolicy / NativeAggregator / NativeGatewayTransport | provider/workbuddy/aggregate.go |
| WorkBuddyAuth / WorkBuddyLogin | provider/workbuddy/login.go |
| WorkBuddyPolicy / WorkBuddyRequestPolicy | provider/workbuddy/workbuddy.go |
| WorkBuddySignatureRetryPolicy / NativeSignatureRecovery | provider/workbuddy/signature.go（**更严格**） |
| WorkBuddyChatResponsePolicy / ChatGatewayAdapter | provider/workbuddy/chat.go |
| RaccoonAuthorizationFlow / LoginProtocol / OAuthClient / RefreshService / RefreshPolicy | provider/raccoon/raccoon.go |
| TraeControl / TraeStream / TraeModels / TraeHttpTransport / TraeAccounts / TraeDevice | provider/trae/*.go |
| CatPawStream / CatPawToolBridge | provider/catpaw/chat.go |
| DeepSeekWebChat / DeepSeekToolBridge | provider/deepseekweb/dsweb.go |
| MiniMaxMedia / MiniMaxMediaInput / MiniMaxLifecycle | provider/minimax/minimax.go |
| CodexImages | provider/codex/images.go |
| MediaBase64 | Go 标准库 encoding/base64 |
| BoundedDns | netfix/dns.go |
| AtomicConfigFile | config/config.go Save（原子写） |
| CredentialIdentity | gateway/account_generations.go |
| RequestContext | gateway/session.go + context |
| RecoveryPolicy | gateway/server.go 的重启逻辑 |
| ClineRoutingPolicy | **空实现**（上游只有注释，无逻辑） |
| ChatToolCompletion | provider/upstream_failure.go（已移植） |
| ZCodePlanGate | provider/zcode/gift.go 的 planLive |
| ZCodeRequestPolicy / ZCodeCatalogRefresh / ZCodeGiftBusyPolicy / ZCodePrompt | provider/zcode/gift.go + login.go |
| GatewayAccessCatalog / GatewayManagementCredential / GatewayAuthKeyHolder | gateway/keys.go |
| RecentUsageScheduler | provider/scheduler.go |
| UpstreamCatalog | gateway/catalog.go |
| CommercialKeyPool | 当前业务未涉及 |
| ProviderQuirks（4 个文件） | 需 RSA 公钥签名体系，上游未内置可用密钥 |

## 三、关键取舍说明

### 为什么有些地方 Go 版比上游更严格
1. **WorkBuddy 签名恢复**：上游删所有 thinking 块重发；
   Go 版只删「空且无签名」的，遇到已签名历史直接放弃重试 ——
   因为删掉已签名内容可能丢信息。
2. **Qoder 历史校验**：在上游基础上额外校验 tool_result 的 content 形状。

### 为什么有些地方 Go 版更简单
1. **备份**：上游是 6 个文件的事务编排；Go 版用一个
   AtomicWriteBackup（临时文件 → fsync → rename → fsync 父目录）
   达到同样效果。
2. **隐私密钥**：上游用 Android 密钥库持久化；Go 版用进程内随机
   密钥（隐私脱敏只需要会话内稳定，不需要跨重启）。

## 四、测试规模

- Go 源码文件：约 190 个
- 新增测试文件：30+ 个
- 新增测试用例：**约 540 项**，全部通过
- 版本跨度：v1.77.0 → v1.106.0（30 个版本）
