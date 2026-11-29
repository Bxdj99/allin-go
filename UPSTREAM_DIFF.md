# 上游 All-in 1.2.160 → Go 版 逐文件对照表

上游 198 个 Java 文件，Go 版 120 个 .go 文件（44545 行）。

状态：✅已移植 / ⚠️有差异 / ❌缺失 / 🚫不适用（Android 专有）

## P0 — 影响能不能用（先修这些）

| 上游文件 | 行数 | 现状 | 要做什么 |
|---|---|---|---|
| ZCodeAnthropic.java | 670 | ❌ 缺 | ZCode 聊天转发（现在只有登录/额度/领取） |
| ZCodeRequestPolicy.java | ? | ❌ 缺 | 请求改写 |
| ZCodePlanGate.java | ? | ❌ 缺 | 计划闸门 |
| RaccoonRefreshSend.java | ? | ⚠️ 半 | 一次性 refresh 的阶段判定 |
| CheckinEvidence.java | ? | ❌ 缺 | 签到证据链（query/claim/confirm） |

## P1 — 影响稳不稳

| 上游文件 | 行数 | 现状 | 要做什么 |
|---|---|---|---|
| FailureLayers.java | 277 | ❌ 缺 | 分层失败诊断 |
| BoundedResponse.java | ? | ❌ 缺 | 响应体上限 |
| BoundedSseReader.java | ? | ❌ 缺 | SSE 读取上限 |
| BoundedStrictJson.java | ? | ❌ 缺 | |
| OutboundLimiter.java | ? | ❌ 缺 | 出站限流 |
| ConversationHistory.java | 188 | ❌ 缺 | 会话历史 |
| AccountGenerations.java | ? | ❌ 缺 | 账号代际（防并发覆盖） |
| ContextGuard.java | 671 | ⚠️ 半 | 上游 671 行，Go 的 trim 不全 |

## P2 — 影响全不全

- 各家 `*RefusalPolicy`（WorkBuddy/Qoder/ZCode/Loomy）
- `ToolContract.java` / `ChatToolCompletion.java` / `ImageContent.java` / `MediaBase64.java`
- 备份体系：BackupConfigSchema / BackupCoordinator / BackupFiles / BackupRestoreTransaction / BackupOwnedTask / BackupActivityController / EncryptedConfigBackup / DesktopDurableReplace
- `PrivacyKeyStore.java` / `PrivacyMasker.java` / `SignedQuirksStore.java`
- 各家 `*FailurePolicy` / `*RoutingPolicy`（Cline/Qoder/MiniMax）
- `ProviderQuirks.java` / `QuirksHttpsTransport.java` / `GatewayQuirksBridge.java`
- `CommercialKeyPool.java` / `CustomModelNames.java`
- `IngressBody.java` / `IngressMemoryBudget.java` / `HeldHttpConnection.java` / `NumericPeerSocket.java`
- `RequestContext.java` / `CallEvidence.java` / `RecoveryPolicy.java` / `UpstreamFailure.java` / `PatiencePolicy.java`
- `ModelBillingMetadata.java`
- ZCode 其余：ZCodeCatalogRefresh / ZCodePrompt / ZCodeProviderConfig / ZCodeToolSearchPolicy / ZhipuEnvelope / ZCodeGiftBusyPolicy
- WorkBuddy 其余：ChatPolicy / ChatGatewayAdapter / ChatResponsePolicy / Native*（4个）/ HarnessPolicy / RefusalPolicy / FilterRefusalStream
- Qoder 其余：FailurePolicy / ModelIdentity / Refusal / TextTools
- Codex 其余：ChatProjection / ClientCompatibility / Http1Connection / RequestPolicy / Zstd
- Trae 其余：Accounts / Control 半 / ResponseFormat 半
- MiniMax 其余：Lifecycle / Media / MediaInput / RefreshJournal
- Cline 其余：FailurePolicy / RoutingPolicy
- CatPaw：ToolBridge
- Antigravity：全部 ✅
- Loomy：ChatRefusal / ImagePolicy

## 🚫 明确不移植（Android 专有）

MainActivity / LoginActivity / PanelThemePage / GatewayService / BootReceiver /
KeepAliveReceiver / BackgroundKeepAlive / KeepAliveScheduler / ForegroundServicePolicy /
AppUpdate*（4个）/ PermissionCenter / LocalBridge / BridgeRequestRegistry /
BridgeRequestValidator / BridgeStreamOwner / QuirksUpdateController / json 子包

## 已对齐的（✅）

- ProviderAllowance 10 家解析
- CheckinCenter 7 家
- Middleware 五项
- Trae 全部（Auth/Device/Models/Protocol/Stream/HttpTransport）
- Raccoon（除 RefreshSend）
- Qoder Auth/Protocol/Stream/Credits/Usage/Catalog
- Antigravity 全部
- CatPaw Auth/Stream
- Cline Auth
- Codex Auth/Images
- Copilot Auth
- Loomy Auth
- Wenxin 全部
- DeepSeekWeb
- AnthropicBridge / ResponsesBridge
- AtomicConfigFile（原子写）
