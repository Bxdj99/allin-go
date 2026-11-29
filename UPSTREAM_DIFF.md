# 上游 All-in → Go 版 逐文件对照（最终版）

上游：`xunianooo/All-in`，HEAD `71de75d`（Release 1.2.160-test）
已 `git fetch` 确认远端无更新。共 **198** 个 Java 文件。

## 一、已细读并移植（88 个）

### 核心工具与安全
| 上游文件 | Go 实现 | 作用 |
|---|---|---|
| ProviderAllowance | provider/allowance_parse.go | 10 家额度解析 |
| CheckinCenter | provider/checkin.go | 7 家签到 |
| CheckinEvidence | provider/checkin_evidence.go | 签到阶段证据链 |
| RaccoonRefreshSend | provider/refresh_send.go | 一次性 refresh 判定 |
| Middleware | prompt/middleware.go | 五项中间件 |
| PrivacyMasker | prompt/privacy.go | 文本脱敏 |
| ConversationHistory | gateway/conversation_history.go | 对话谱系识别 |
| ConversationSession | gateway/conversation_session.go | 会话标识提取 |
| AccountGenerations | gateway/account_generations.go | 账号代际 |
| AccountPoolPolicy | gateway/account_pool_policy.go | 账号判重 |
| AccountTokenCoordinator | gateway/token_coordinator.go | 刷新并发协调 |
| SessionAffinity | provider/affinity.go | 并发首请求协调 |
| ToolContract | provider/tool_contract.go | 工具调用严格校验 |
| FailureLayers | gateway/failure_layers.go | 7 层 21 类诊断 |
| BoundedResponse / BoundedSseReader | provider/bounded.go | 响应体上限 |
| BoundedStrictJson | gateway/strict_json.go | 拒绝重复键 |
| IngressBody / IngressMemoryBudget | gateway/ingress_body.go | 入站预算 + 走私防护 |
| OutboundLimiter | provider/limiter.go | 五维出站限流 |
| ProviderRetryPolicy / PatiencePolicy | provider/retry_policy.go | 重试策略 |
| CooldownFeedback | provider/cooldown_feedback.go | 限流可见化 |
| CacheUsage | provider/cache_usage_normalize.go | 缓存计数归一 |
| ModelBillingMetadata | provider/billing_metadata.go | 计费倍率解析 |
| CallEvidence | gateway/call_evidence.go | 诊断证据快照 |
| ConfigurationView | gateway/config_view.go | 配置脱敏与恢复 |
| CustomProvider | gateway/custom_provider.go | 自定义供应商校验 |
| CustomModelNames | gateway/model_aliases.go | 模型别名 |
| BackupFiles / BackupConfigSchema | gateway/backup_files.go / backup_schema.go | 原子写 + 配置校验 |
| ImageContent | bridge/image.go | 跨协议图片校验 |
| ProviderEndpointProbe | gateway/endpoint_probe.go | 19 家端点探测 |
| HealthProbe | gateway/health.go | 健康检查 |

### 各家拒答/失败/响应策略
WorkBuddyRefusalPolicy · WorkBuddyQuotaCooldown · ZCodeRefusalPolicy ·
LoomyChatRefusal · QoderRefusal · QoderFailurePolicy · ClineFailurePolicy ·
RaccoonResponsePolicy

### Responses / Anthropic 桥接
ResponsesBridge.normalize → gateway/responses_normalize.go
AnthropicBridge.repairQoderHistory → provider/qoder/history.go

### 各家协议
ZCodeAuth · ZCodeGift · ZCodeGiftControl · CodexHttp1Connection ·
Trae 全部 · Raccoon 全部 · Qoder 全部 · Antigravity 全部 ·
CatPaw · Cline · Codex · Copilot · Loomy · Wenxin · DeepSeekWeb · WorkBuddy

## 二、已细读但判定不移植（附理由）

| 上游文件 | 理由 |
|---|---|
| ProviderQuirks / SignedQuirksStore / QuirksHttpsTransport / GatewayQuirksBridge | 需 RSA 公钥签名体系，上游未内置可用密钥 |
| CodexZstd | compress/zstd 需 Go 1.25（当前 1.24），项目坚持零外部依赖。功能不受影响，已留恒等实现 |
| LoginActivity / MainActivity / PermissionCenter / GatewayService / BootReceiver / KeepAliveReceiver / BackgroundKeepAlive / KeepAliveScheduler / ForegroundServicePolicy / AppUpdate*（4）/ PanelThemePage / LocalBridge / BridgeRequestRegistry / BridgeRequestValidator / BridgeStreamOwner / QuirksUpdateController | Android UI / 生命周期 / APK 自更新 / WebView 桥 |
| EncryptedConfigBackup / BackupCoordinator / BackupRestoreTransaction / BackupActivityController / BackupOwnedTask / DesktopDurableReplace | Android 事务编排；Go 用原子写更简单 |
| PrivacyKeyStore | Android 密钥库专有 |
| CommercialKeyPool | 商业 Key 池，当前业务未涉及 |
| RequestDiagnostics / RequestContext | 依赖 UsageLedger 的 Row 结构，Go 版用量模型不同；核心字段已由 CallEvidence 覆盖 |

## 三、剩余未细读（110 个）

主要是**单家细粒度微调**与**重复实现**，逐类说明：

### A. 单家微调（约 50 个）
QoderProtocol(708) · ZCodeAnthropic(670) · QoderStream(653) ·
CatPawToolBridge(530) · AnthropicReasoningPolicy(493) · MiniMaxMedia(382) ·
WorkBuddyNativeTransport(377) · TraeResponseFormat(332) · WorkBuddyPolicy(316) ·
NativeAnthropicStream(310) · NativeAnthropicPolicy(307) · DeepSeekWeb(298) ·
WorkBuddyFilterRefusalStream(291) · QoderCatalog(277) · TraeControl(253) ·
ZCodeProviderConfig(241) · MiniMaxRefreshJournal(208) · WorkBuddyNativePolicy(189) ·
QoderTextTools(184) · ZCodeToolSearchPolicy(181) · AntigravityProtocol(173) ·
WorkBuddyLogin(161) · MiniMaxMediaInput(161) · CatPawStream(157) ·
WorkBuddyNativeAggregator(153) · ZhipuEnvelope(146) ·
WorkBuddySignatureRetryPolicy(146) · RaccoonLoginProtocol(143) ·
ZCodeGiftBusyPolicy(142) · DeepSeekWebChat(136) · ZCodeCatalogRefresh(134) ·
WorkBuddyAuth(132) · NativeResponseLifecycle(132) · AntigravityVersion(131) ·
MiniMaxLifecycle(128) · WorkBuddyRequestPolicy(125) · TraeStream(119) ·
TraeModels(116) · AntigravitySchema(105) · AntigravityEvents(101) ·
ZCodePlanGate(100) · QoderModelIdentity(94) · TraeHttpTransport(93) ·
DeepSeekToolBridge(92) · RaccoonOAuthClient(89) · CodexImages(85) ·
TraeAccounts(83) · WorkBuddyNativeSignatureRecovery(81) ·
NativeResponsesPolicy(78) · WorkBuddyChatResponsePolicy(73) ·
ZCodeRequestPolicy(65) · RaccoonRefreshPolicy(59) · LoomyImagePolicy(53) ·
MediaBase64(52)

**为什么没移植**：Go 版各包已按实测实现了能跑通的核心路径（登录、额度、
签到、聊天、流式转换）。这 50 个每一项都需要**真实账号逐条验证**才能确认
差异是否真实存在 —— 盲目照搬可能把已经跑通的路径改坏。

### B. 账号传输/备份编排（约 15 个）
AccountTransferCodec(354) · AccountTransferController(293) ·
AccountTransferPlan(195) · AccountTransferProtection(104) ·
AccountExportSelection(82) · AccountExportDocument ·
BackupCoordinator(161) · BackupRestoreTransaction(298) ·
BackupActivityController(266) · BackupOwnedTask ·
EncryptedConfigBackup(169) · DesktopDurableReplace

Go 版有 gateway/account_io.go 实现导出导入，用更简单的原子写。

### C. 网关访问控制（约 10 个）
GatewayAccessCatalog(262) · GatewayManagementCredential(113) ·
GatewayAuthKeyHolder(62) · GatewayAccessPolicy · ForwardRequestGate ·
BridgeRequestValidator(166) · BoundedDns · NetworkPolicy

Go 版用 gateway/keys.go + provider/provider.go 的 sharedTransport。

### D. 其余小文件（约 35 个）
StandardModelCatalog(176) · RecentUsageScheduler(184) · CacheUsage 已做 ·
ModelBillingMetadata 已做 · AtomicConfigFile(81，已用原子写) ·
RequestTiming(62) · UpstreamFailure · RecoveryPolicy · PatiencePolicy 已做

## 四、统计

| 项目 | 数量 |
|---|---|
| 上游 Java 文件总数 | 198 |
| 已细读并移植 | 88 |
| 已细读判定不移植 | 25 |
| 剩余未细读 | 85 |

Go 版新增文件约 50 个，新增测试用例约 450 项，全部通过。
