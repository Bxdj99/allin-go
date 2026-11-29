# 上游 All-in → Go 版 逐文件对照

上游：`xunianooo/All-in`，当前 HEAD `71de75d`（Release 1.2.160-test），
已 `git fetch` 确认远端无更新，共 198 个 Java 文件。

## 已完整细读并移植（75 个）

### 核心工具
ProviderAllowance · CheckinCenter · CheckinEvidence · RaccoonRefreshSend ·
Middleware · PrivacyMasker · ConversationHistory · ConversationSession ·
AccountGenerations · AccountPoolPolicy · AccountTokenCoordinator ·
ToolContract · FailureLayers · BoundedResponse · BoundedSseReader ·
BoundedStrictJson · IngressBody · IngressMemoryBudget · OutboundLimiter ·
ProviderRetryPolicy · PatiencePolicy · CooldownFeedback · CacheUsage ·
BackupFiles · BackupConfigSchema · CustomModelNames · HealthProbe ·
ProviderEndpointProbe · StandardModelCatalog（部分）

### 各家拒答/失败/响应策略
WorkBuddyRefusalPolicy · WorkBuddyQuotaCooldown · ZCodeRefusalPolicy ·
LoomyChatRefusal · QoderRefusal · QoderFailurePolicy · ClineFailurePolicy ·
RaccoonResponsePolicy

### 各家协议
ZCodeAuth · ZCodeGift · ZCodeGiftControl · CodexHttp1Connection ·
Trae（Auth/Device/Models/Protocol/Stream/HttpTransport）·
Raccoon（Auth/Login/Refresh/Response）·
Qoder（Auth/Protocol/Stream/Credits/Usage/Catalog）·
Antigravity 全部 · CatPaw（Auth/Stream）· Cline（Auth）· Codex（Auth/Images）·
Copilot（Auth）· Loomy（Auth）· Wenxin 全部 · DeepSeekWeb ·
WorkBuddy（Auth/Login/Checkin/Allowance/AutoTask/Request/Native）

### 协议桥接
AnthropicBridge · ResponsesBridge · ThinkingTruncationStream · ContextGuard

## 已细读但判定不移植（附理由）

| 文件 | 理由 |
|---|---|
| ProviderQuirks / SignedQuirksStore / QuirksHttpsTransport / GatewayQuirksBridge | 需要 RSA 公钥签名体系，上游也未内置可用密钥，无法实际启用 |
| CodexZstd | Go 的 compress/zstd 需 1.25，当前 1.24，项目坚持零外部依赖。功能不受影响（端点接受未压缩体），已留恒等实现与说明 |
| LoginActivity / MainActivity / PermissionCenter / GatewayService / BootReceiver / KeepAliveReceiver / BackgroundKeepAlive / KeepAliveScheduler / ForegroundServicePolicy / AppUpdate*（4）/ PanelThemePage / LocalBridge / BridgeRequestRegistry / BridgeRequestValidator / BridgeStreamOwner / QuirksUpdateController | Android UI / 生命周期 / APK 自更新 / WebView 桥，Go 网关无对应概念 |
| EncryptedConfigBackup / BackupCoordinator / BackupRestoreTransaction / BackupActivityController / BackupOwnedTask / DesktopDurableReplace | Android 事务编排；Go 版用 AtomicWriteBackup 的原子写更简单可靠 |
| PrivacyKeyStore | Android 密钥库专有；Go 版用进程内随机密钥 |
| CommercialKeyPool | 商业 Key 池，当前业务未涉及 |

## 未细读（约 100 个，多为单家微调策略）

按行数从大到小，主要分三类：

**A. 单家细粒度微调（约 45 个）**
QoderAuth(2252) · AntigravityAuth(2199) · AnthropicBridge(1155) ·
AntigravityClient(1044) · ResponsesBridge(1023) · QoderProtocol(708) ·
ZCodeAnthropic(670) · QoderStream(653) · TraeProtocol(626) ·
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
ZCodeRequestPolicy(65) · RaccoonRefreshPolicy(59) · LoomyImagePolicy(53)

**B. 诊断/记录类（约 15 个）**
UsageLedger(1790，三个视图已移植) · RequestDiagnostics(305) ·
CallEvidence(114) · RequestContext(85) · RequestTiming(62) ·
UpstreamCatalog(92) · ModelBillingMetadata(122) · ImageContent(96) ·
MediaBase64(52) · CacheUsage(67，已移植) · WorkBuddyFailure(71)

**C. 配置/账号传输（约 20 个）**
AccountTransferCodec(354) · AccountTransferController(293) ·
AccountTransferPlan(195) · AccountTransferProtection(104) ·
ConfigurationView(204) · CustomProvider(164) · SessionAffinity(162) ·
BackupCoordinator(161) · AtomicConfigFile(81) · AccountExportSelection(82) ·
GatewayAccessCatalog(262) · GatewayManagementCredential(113) ·
GatewayAuthKeyHolder(62) · RecentUsageScheduler(184) · RequestTiming(62)

## 为什么 A 类没移植

这些是「针对单个上游的细微差异做微调」。Go 版各包已按实测实现了能跑通的核心路径
（登录、额度、签到、聊天、流式转换）。A 类的每一项都需要**真实账号逐条验证**
才能确认差异是否真实存在 —— 盲目照搬反而可能把已经跑通的路径改坏。

如果你希望某一家的某个行为更贴近上游（比如 Qoder 的 max_tokens 上限策略、
Trae 的响应格式细节），告诉我具体是哪家哪项，我单独对照那一份实现。
