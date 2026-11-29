# 上游 All-in 1.2.160 → Go 版 逐文件对照表

上游 198 个 Java 文件。本表按功能域列出移植状态。

状态：✅已移植 / ⚠️部分移植 / ❌缺失 / 🚫不适用（Android 专有）

## 已完成（本轮全部移植）

### 核心工具
| 上游文件 | Go 对应 |
|---|---|
| ProviderAllowance.java | provider/allowance_parse.go ✅ |
| CheckinCenter.java | provider/checkin.go ✅ |
| CheckinEvidence.java | provider/checkin_evidence.go ✅ |
| RaccoonRefreshSend.java | provider/refresh_send.go ✅ |
| Middleware.java | prompt/middleware.go ✅ |
| PrivacyMasker.java | prompt/privacy.go ✅ |
| ConversationHistory.java | gateway/conversation_history.go ✅ |
| AccountGenerations.java | gateway/account_generations.go ✅ |
| ToolContract.java | provider/tool_contract.go ✅ |
| FailureLayers.java | gateway/failure_layers.go ✅ |
| BoundedResponse.java | provider/bounded.go ✅ |
| BoundedSseReader.java | provider/bounded.go ✅ |
| IngressBody.java | gateway/ingress_body.go ✅ |
| IngressMemoryBudget.java | gateway/ingress_body.go ✅ |
| OutboundLimiter.java | provider/limiter.go ✅ |
| ProviderRetryPolicy.java | provider/retry_policy.go ✅ |
| PatiencePolicy.java | provider/retry_policy.go ✅ |
| BackupFiles.java | gateway/backup_files.go ✅ |
| BackupConfigSchema.java | gateway/backup_schema.go ✅ |
| CustomModelNames.java | gateway/model_aliases.go ✅ |
| HealthProbe.java | gateway/health.go ✅ |

### 各家拒答与失败策略
| 上游文件 | Go 对应 |
|---|---|
| WorkBuddyRefusalPolicy.java | provider/workbuddy/refusal.go ✅ |
| WorkBuddyQuotaCooldown.java | provider/workbuddy/quota_cooldown.go ✅ |
| ZCodeRefusalPolicy.java | provider/zcode/refusal.go ✅ |
| LoomyChatRefusal.java | provider/loomy/refusal.go ✅ |
| QoderRefusal.java | provider/qoder/refusal.go ✅ |
| QoderFailurePolicy.java | provider/qoder/failure.go ✅ |
| ClineFailurePolicy.java | provider/cline/failure.go ✅ |
| RaccoonResponsePolicy.java | provider/raccoon/response_policy.go ✅ |

### 各家协议
| 上游文件 | Go 对应 |
|---|---|
| ZCodeAuth.java | provider/zcode/login.go ✅ |
| ZCodeGift.java | provider/zcode/gift.go ✅ |
| ZCodeGiftControl.java | provider/zcode/gift.go ✅ |
| CodexHttp1Connection.java | provider/codex/transport.go ✅ |
| CodexZstd.java | provider/codex/transport.go ⚠️（见下） |
| TraeAuth/Device/Models/Protocol/Stream/HttpTransport | provider/trae/*.go ✅ |
| Raccoon（Auth/Login/Refresh/Response） | provider/raccoon/*.go ✅ |
| Qoder（Auth/Protocol/Stream/Credits/Usage/Catalog） | provider/qoder/*.go ✅ |
| Antigravity 全部 | provider/antigravity/*.go ✅ |
| CatPaw（Auth/Stream） | provider/catpaw/*.go ✅ |
| Cline（Auth） | provider/cline/*.go ✅ |
| Codex（Auth/Images） | provider/codex/*.go ✅ |
| Copilot（Auth） | provider/copilot/*.go ✅ |
| Loomy（Auth） | provider/loomy/*.go ✅ |
| Wenxin 全部 | provider/wenxin/*.go ✅ |
| DeepSeekWeb | provider/deepseekweb/*.go ✅ |
| WorkBuddy（Auth/Login/Checkin/Allowance/AutoTask/Request/Native） | provider/workbuddy/*.go ✅ |

### 协议桥接
| 上游文件 | Go 对应 |
|---|---|
| AnthropicBridge.java | bridge/bridge.go ✅ |
| ResponsesBridge.java | bridge/bridge.go ✅ |
| ThinkingTruncationStream.java | bridge/thinking.go ✅ |
| ContextGuard.java | provider/workbuddy/trim.go ⚠️（核心已覆盖） |

## 已知差距（已说明原因）

### CodexZstd — 未实现
Go 的 compress/zstd 需要 1.25，当前 1.24，且项目坚持零外部依赖。
影响：请求体不压缩，上行流量偏大，**功能完全正常**。
CompressBody/DecompressBody 保留恒等实现并写明原因。

### 其余未移植项
| 类别 | 文件 | 原因 |
|---|---|---|
| 备份事务 | BackupCoordinator / BackupRestoreTransaction / BackupOwnedTask / BackupActivityController / EncryptedConfigBackup / DesktopDurableReplace | Go 版有更简单的原子写；这些是 Android 事务编排 |
| 隐私密钥 | PrivacyKeyStore | Android 密钥库专有；Go 版用进程内随机密钥 |
| 签名规则 | SignedQuirksStore | 需要 RSA 公钥签名体系，上游也没有内置密钥 |
| quirks | ProviderQuirks / QuirksHttpsTransport / GatewayQuirksBridge | 上游的「按供应商微调」体系，Go 版用各包独立处理 |
| 商业池 | CommercialKeyPool | 商业 Key 池，Go 版未涉及该业务 |
| 各家细粒度策略 | WorkBuddyChatPolicy / WorkBuddyHarnessPolicy / WorkBuddyChatResponsePolicy / WorkBuddyNative* / WorkBuddyFailure / ClineRoutingPolicy / QoderModelIdentity / QoderTextTools / LoomyImagePolicy / CatPawToolBridge / CodexChatProjection / CodexClientCompatibility / CodexRequestPolicy / TraeAccounts / TraeControl / TraeResponseFormat / MiniMaxLifecycle / MiniMaxMedia / MiniMaxMediaInput / MiniMaxRefreshJournal / ZCodeAnthropic / ZCodeCatalogRefresh / ZCodePlanGate / ZCodePrompt / ZCodeProviderConfig / ZCodeToolSearchPolicy / ZhipuEnvelope / ZCodeGiftBusyPolicy | 这些是「针对单个上游的细微差异做微调」。Go 版各包已按实测实现了能跑通的核心路径；这些微调项需要真实账号逐条验证，盲目照搬反而可能引入 bug |
| 传输细节 | HeldHttpConnection / NumericPeerSocket / BoundedDns(已做) / BoundedStrictJson | Java 专有的 socket 层控制 |
| 会话 | ConversationSession / SessionAffinity(已做) | Go 版用 provider/session.go |
| 诊断 | RequestContext / CallEvidence / RequestDiagnostics / RequestTiming(已做) / UpstreamFailure / RecoveryPolicy | Go 版用 gateway/logs.go + ttft.go |
| 配置 | ConfigurationView / AtomicConfigFile(已做) / AccountTransfer*(已做) / AccountExport*(已做) | — |

## 🚫 明确不移植（Android 专有）

MainActivity / LoginActivity / PanelThemePage / GatewayService / BootReceiver /
KeepAliveReceiver / BackgroundKeepAlive / KeepAliveScheduler / ForegroundServicePolicy /
AppUpdate*（4个）/ PermissionCenter / LocalBridge / BridgeRequestRegistry /
BridgeRequestValidator / BridgeStreamOwner / QuirksUpdateController / json 子包 /
NetworkPolicy（Go 用 sharedTransport）/ BoundedDns（已用 netfix 实现）

## 测试规模

新增测试文件 20+ 个，累计新增测试用例 200+ 项，全部通过。
