# 上游全量移植技术明细（2026-11-29）

主 SKILL 第 7 节是结论与判断标准；这里是逐项实现细节，按需查阅。

---

## 1. 签到阶段证据链（CheckinEvidence）

**问题**：签到失败有两种，处置完全相反：

- **查询失败** —— 什么都没发出去，可以放心重试
- **领取后未确认** —— 请求可能已被上游处理，绝不能重放

混成一句「签到失败」会让用户第二天重复领取，或白白放过一次本可成功的领取。

**实现**：阶段状态机 `credential → status → claim → confirmation`。

| 情况 | outcome | safeToRetry |
|---|---|---|
| 查询阶段失败 | `failed` | **true** |
| 领取之后失败 | `unknown` | **false** |
| 确认阶段读失败 | `unknown` | false |
| 401/403 或凭据失效 | `auth_required` | false |

核心标记是 `ClaimPossible`：一旦进入 claim 阶段就置 true，之后任何失败都不能当「没发过」。

接入点：`Checkin` 入口建证据链，三个领取点（raccoon/zcode/trae）都调 `ev.Claim()`。

---

## 2. 一次性 refresh 的发送阶段判定（RaccoonRefreshSend）

**问题**：refresh token 是一次性的，上游一处理完就可能轮换。POST 没拿到可用响应时，
必须分清两件事：

- **确定没发出** —— 连接都没建立，一个字节都没写。旧 token 仍有效，可以重发。
- **结果未知** —— 请求可能已执行。旧 token 可能已作废，**绝不能重放**。

**分类规则（刻意保守）**：

```
NOT_EXECUTED 当且仅当 stage ∈ {NOT_STARTED, NOT_CONNECTED} 且 written == 0
其它一律 UNKNOWN
```

保守到什么程度：`NOT_CONNECTED` 却写了字节（矛盾证据）→ UNKNOWN；
未声明的失败 → UNKNOWN。

**Go 补充**：`ClassifyRefreshTransportError` 按错误特征推断 ——
只有 DNS / 拨号失败才判 NOT_CONNECTED，**读超时一律 UNKNOWN**（请求可能已写出）。

**诊断信息只含阶段与字节数，不含凭据。**

---

## 3. 对话谱系识别（ConversationHistory）

**问题**：有些客户端每轮只发当前这一条消息，不带完整历史。
网关想做「同一对话固定绑一个账号」（保住上游前缀缓存），就必须推断出它属于哪个对话。

**做法**：把「消息前缀」做成 HMAC-SHA256 摘要当键。

- 客户端发来 `[m1, m2, m3]` 时逐条累加并算摘要
- 只要某个 assistant 位置的摘要命中过缓存，就说明这条链见过
- 命中且 identity 唯一 → 认出谱系
- 命中但 identity 为空 → 说明历史上出现过分叉，**判 ambiguous，不猜**

**三条硬规则**：

1. 摘要用 HMAC-SHA256，密钥进程内随机 —— 不落盘、不外泄、不怕被反推
2. 分叉时把 identity 置空，之后一律判 ambiguous。**宁可认不出，不能认错** ——
   认错会把 A 对话的历史串到 B 对话上
3. 预占（reserve）与放弃（abandon）：请求发出前先占位，失败则撤回

工具调用的 `arguments` 键序不同不影响识别（排序后再算摘要）。

---

## 4. 账号代际（AccountGenerations）

**问题**：配置里的账号会被各种流程改写。有些改动只是展示信息（名字、模型清单、签到日期），
有些是凭据真的换了。判断错会出事：

- 把展示改动当成凭据更换 → 无谓重新绑定会话、丢缓存
- 把凭据更换当成展示改动 → 继续用已失效的旧 token

**两个版本号**：

```
Revision     账号状态任何变化都 +1
Incarnation  只有「凭据相关字段」变化才 +1
```

凭据字段：access / refresh / expires / uid / domain / realm / type / deviceId /
machineId / publicKey / privateKey。

**重复 id 整个忽略**（宁可不认，也别认错）。

---

## 5. 账号判重（AccountPoolPolicy）

**原则**：账号身份是**供应商作用域**的，显示名永远不是身份。

判重顺序：

1. 先比作用域：site / domain / enterpriseId 必须一致；authMode / type 两边都有值时也必须一致
2. Codex 的 API Key 账号没有可验证的 OAuth 所有者，只能比完整凭据材料
3. 其余按身份字段优先级：uid > userId > subject > accountId > githubLogin > login > email。
   **第一个两边都非空的字段说了算** —— 绝不用 email 去匹配一个 uid 冲突的账号
4. 没有任何身份字段时，只有完整凭据材料相同才算重导入

身份有歧义（多条记录都匹配）时报错，**不猜哪条是对的**。

---

## 6. Token 刷新并发协调（AccountTokenCoordinator）

**问题**：多个请求同时发现 token 快过期会同时发起刷新。
对一次性 refresh token 的供应商（小浣熊、MiniMax），等于把同一个 refresh token 用了 N 次 ——
第一个成功后其余全废，还可能被上游判为异常。

**做法**：

1. 按 `(provider, accountID)` 哈希到 64 个分段锁之一，同账号串行
2. 进锁后**重读**当前状态：可能前一个 goroutine 已刷好
3. token 仍可用（未过期且离过期还有 margin）就直接返回，不刷
4. 只有确实要刷才调 refresher
5. 提交用 CAS 语义：期望值与实际不符就报冲突，不覆盖别人的更新

实测：10 个 goroutine 并发只触发 **1 次**刷新。

---

## 7. 会话亲和性（SessionAffinity）

**与 session.go 的区别**：session.go 是简单 key→accountID 映射；
这里解决的是**并发首请求**：同一会话第一个请求还在跑时，第二个请求到达，
应该等第一个选完号再跟随，而不是自己另选一个。否则两个请求分到不同账号，上游缓存全废。

**状态机**：

```
BYPASS  没有会话标识或功能关闭 → 自己选号
OWNER   我是第一个 → 去选号，选完 Bind
WAIT    别人正在选 → 等它选完，用它的结果
BOUND   已有绑定 → 直接用
```

**键的构造要注意**：每个部分加长度前缀，防止拼接歧义
（`"ab"+"c"` 与 `"a"+"bc"` 不该得到同一个键）。

容量满时**只淘汰已绑定的** —— 正在选号的不能踢，否则它的等待者会永远等下去。

---

## 8. 分层失败诊断（FailureLayers）

**分工**：路由层（`UpstreamFailure`）回答「要不要换账号、能不能重放」；
本模块只回答「哪一层坏了、还影不影响推理、该怎么办」，喂给面板和诊断接口。
两者之间只有单向映射，避免两套互相漂移的词表。

**7 层**：login / activity / balance / catalog / inference / network / none

**21 个失败类**，其中传输层四类（DNS/TLS/超时/拒绝）统一归 `network` 层 ——
**不算供应商的账**，单独列出来正是为了不把本机网络问题算到账号头上。

**铁律**：`affectsInference` 与 `canTryOtherModel` 恒为 `null`。
从单个失败无法断定「是否影响推理」或「换模型是否可行」，编个布尔值就是骗人。

**未知错误不给伪确定结论** —— 不能写成「连接超时或未配置有效 Key」，
那会让用户去换本来没坏的密钥。

---

## 9. 上游失败分类（UpstreamFailure，路由层）

**核心区分**：**「被拒绝」与「发出后结果未知」是两件事。**

| 分类 | fallback（换号） | 说明 |
|---|---|---|
| 407 | ✗ | 代理认证失败 |
| raccoon 的 user_model_rate_limited | ✓ | 账号级吞吐 |
| 含 quota/balance/credit 或 402 | ✓ | 额度耗尽 |
| 401 / 403 | ✓ | 凭据失效 |
| 400 / 413 / 422 | **✗** | 请求问题，换号也没用 |
| 429 | ✓ | 限流 |
| 502 / 503 | **✗** | 上游过载，换号也是同一个上游 |
| 其余 | ✗ | other |

`status <= 0` 时按「是否已发出」区分 `network` 与 `unknown_execution`，
且 `unknown_execution` 的 `SameCredentialReplay` 恒为 false。

---

## 10. 有界读取（BoundedResponse / BoundedSseReader）

**为什么要做**：上游返回超大响应（异常放大、被劫持、恶意 302 到巨型文件）时，
`io.ReadAll` 会把进程内存吃光，网关直接被 OOM kill。
SSE 更危险：一条畸形事件可能没有换行符，缓冲会无限增长。

**上限（照抄上游）**：

| 项 | 值 |
|---|---|
| 普通响应总字节 | 8 MB |
| SSE 单行 | 256 KB |
| SSE 单事件 | 512 KB |
| 全局活跃 SSE 内存 | 16 MB |

**关键取舍**：超了**报错，不截断**。截断的 JSON 解析必然失败，报错更诚实。
SSE 有全局活跃内存池，超出 fail-closed（立即报错，不等待）。

---

## 11. 入站内存预算与请求走私防护（IngressBody）

**两道闸**：

1. 单个请求体上限（默认 8MB，可配到 64MB 封顶）
2. 进程级总分配预算：最多 4 个并发读者 + 64MB 总量，超了立即拒绝不排队

**内存估算系数**：请求体字节数 × 6 + 8192。
乘 6 是因为除了原始字节，还要留 UTF-8 解码缓冲和最终字符串副本。

**framing 校验**（这些是请求走私的经典手法，必须直接拒绝）：

- 重复的 Content-Length
- Content-Length 与 Transfer-Encoding 同时存在
- 非 chunked 的 Transfer-Encoding
- 非 identity 的 Content-Encoding

---

## 12. 出站限流（OutboundLimiter）

**解决**：并发一高就把上游打到 429，然后所有账号一起进冷却，用户看到「突然全挂」。

**五维参数**：

| 项 | 含义 |
|---|---|
| minInterval | 两次发送之间的最小间隔 |
| rpm | 每分钟最多发送次数 |
| maxInFlight | 最大并发数 |
| maxQueue | 最大排队数 |
| maxWait | 排队最长等待 |

**上游实测参数**：

```
trae-cn     minInterval=0 rpm=0 inFlight=8 queue=32 maxWait=20s
zcode-gift  minInterval=0 rpm=0 inFlight=8 queue=16 maxWait=30s
默认        minInterval=0 rpm=0 inFlight=0 queue=32 maxWait=10s（0=不限）
```

**踩过的坑**：`MaxQueue=0` 曾被当成「无上限」，实际语义是「一个都不许排」，
应立即 queue_full。

---

## 13. 重试与耐心策略（ProviderRetryPolicy / PatiencePolicy）

**Retry-After 解析**：上游可能给秒数，也可能给 HTTP 日期（三种格式）。
必须夹到 **6 小时上限** —— 不夹的话上游一个 86400 就能把网关挂一天。

**只对显式拒绝重试**：

条件（全部必须满足）：
1. 状态码是 429 或 503
2. 正文是 JSON 且含 error 对象
3. error.code / error.type 与拒绝家族一致
4. **code 与 type 至少要有一个非空** —— 两个都空说明上游没给依据

矛盾字段（429 配 overloaded_error、503 配 rate_limit）一律不重试。

**重试延迟阶梯**：2s / 4s / 8s + 上游 Retry-After 剩余时间（取较大者）+ 0~250ms 抖动。
抖动的作用是多账号同时重试时错开，避免形成新尖峰。

---

## 14. 限流可见化（CooldownFeedback）

**解决**：网关内部把账号冷却了，但只回裸 429 客户端不知道要等多久、
也不知道这等待是上游说的还是网关自己定的。

**返回字段**：

```
retry_after      建议等待秒数
cooldown_until   冷却截止时间戳
cooldown_source  upstream_hint（上游明确说了）/ gateway（网关保护性冷却）
```

**铁律**：**只有真的收到限流响应才算，不能从断掉的 socket 猜**。
把网络错误当限流会让客户端白等。

**额度不足 / 鉴权失败明确排除**（等到时间也不会恢复）。

---

## 15. 严格 JSON 校验（BoundedStrictJson）

**为什么不能直接用 encoding/json**：

1. **Go 的 json.Unmarshal 会静默接受重复键**，只保留最后一个值。
   攻击者可构造 `{"authKey":"safe","authKey":"attacker"}`，
   不同解析器可能读到不同值（JSON 走私）。
2. **深度与节点数必须有上限**，否则恶意深嵌套能把栈打爆。
3. Go 的 json 对某些畸形数字（前导零、裸小数点）比标准宽松。

**拒绝清单**：重复键、前导零、裸小数点、`+` 号、未转义控制字符、尾随垃圾、
深度 > 48、节点 > 100000。

---

## 16. 文本隐私脱敏（PrivacyMasker）

**用途**：把请求/响应里的敏感信息替换成 `{{MASK_TYPE_xxxx}}` 占位符，
响应回来时再还原。这样日志、面板、诊断接口都能安全展示。

**上游点名的坑**：

> 这里刻意不用 `\b`。Java 的 `\b` 按 Unicode 的 isLetterOrDigit 判边界，
> 汉字也算 word 字符，导致「我的手机号是13812345678」这类中文紧邻
> 敏感信息时 `\b` 判定失败、整条规则静默失效。

Go 的 regexp 不支持 lookbehind，改用「手工 ASCII 边界判定」，效果等价。

**fail-closed**：用户文本里出现与已有映射同名的占位符时报错，不猜。

---

## 17. 配置脱敏与恢复（ConfigurationView）

**用途**：面板要把配置发给浏览器展示，但配置里有大量凭据。

**做法**：把敏感字段替换成 HMAC 引用（`allin-secret-ref:<hex>`），
用户改完提交回来时再用引用反查原值。

**三条关键设计**：

1. **引用绑定路径**：HMAC 输入包含字段路径。
   A 账号的 token 引用不能拿去冒充 B 账号的 ——
   否则攻击者可把低权限账号的引用粘到高权限账号上
2. **恢复时校验引用有效性**：把提交回来的引用与当前配置里该路径真实值
   重新算一遍 HMAC，不一致说明引用伪造或已过期
3. **敏感字段名精确白名单**：不用「名字含 key」这种模糊规则，
   否则会把公钥、key id、providers 的 keys 池也脱敏掉

**数组按 id 对齐而不是下标** —— 顺序变化时下标会错位，把 A 的凭据套到 B 上。

---

## 18. 跨协议图片校验（ImageContent）

**用途**：OpenAI（image_url）和 Anthropic（image/source）两种图片语法之间转换。

**安全边界（每条都必要）**：

1. **只扫描编码数据，不解码** —— 不解码就不可能因恶意图片触发解码器漏洞
2. data URI 必须是 `image/*` + base64，且**长度和填充必须规范**
   （还校验填充位的未用比特，拒绝非规范编码）
3. HTTP URL 拒绝 `%0d` / `%0a`（防 header 注入）、拒绝 userinfo、拒绝 fragment
4. 字段白名单：出现不认识的字段就报错，不静默忽略
5. Anthropic 只能表达 `detail=auto`，其它值明确拒绝

---

## 19. 原生通道判定（requiresNative）

**用途**：判断一个 Anthropic 请求能否**安全**投影成 Chat 格式。
投影会丢信息，所以必须先判断。

**不能投影的情况**：

- content 里出现不认识的块类型（可能是新版协议）
- 图片块含无法投影的元数据
- `tool_result` 里含图片（Chat 的 tool 消息不能带图）
- `tool_result` 的 content 里又有保护性内容（递归）
- assistant 消息里含图片（Anthropic 允许，Chat 不允许）
- 块不是对象（形状异常）

**关键取舍：宁可保守。**
误判成「需要原生」只是多走一条通道；误判成「可以投影」会静默丢内容。

---

## 20. 思考截断提示（ThinkingTruncationStream）

**问题**：max_tokens 太小（或思考吃掉全部额度）时，上游返回
「只有 reasoning_content、没有 content」的流，`finish_reason` 是 `length`。
客户端看到空回复，用户以为模型坏了。

**处理**：插入「（思考输出已达到上限，未生成正文）」，
并把 `finish_reason` 从 `length` 改成 `stop` 让客户端正常收尾。

**触发条件必须同时满足**：

1. `finish_reason` 是 `length`
2. 流里出现过非空 `reasoning_content`
3. 从未出现过非空 `content`
4. 没有工具调用 / function_call / refusal / error

第 4 条尤其重要：有工具调用或错误的流本来就有实际内容，再插提示是画蛇添足。

**其它保守设计**：多 choice 不干预、解析不了的内容视为异常后续不干预、只注入一次。

---

## 21. 输出上限计算（AnthropicReasoningPolicy）

**核心规则**：**绝不提高客户端给的上限**；已知的模型上限和 Guard 上限只能把它降低。

**优先级**：客户端显式值 > 供应商实测 > 目录声明 > 内置表

**唯一例外**：当 max_tokens 只是「翻译兜底值」（客户端没给、目录没有、Guard 也没设），
推理预算可以抬高输出上限 —— 否则思考过程会把输出额度吃光。

**内置表**：

```
zcode:     glm-5.3 / glm-5.3-flash / glm-5.3-flashx / glm-5.2 → 128000
           glm-5-turbo → 64000
minimax:   minimax-m2.7 / minimax-m2.7-highspeed → 128000
```

**推理预算**：minimal 1024 / low 4096 / medium 8192 / high 16384 /
xhigh 32768 / max 65536，且**不超过输出上限的一半**（留一半给正文）。

---

## 22. 智谱拒答信封（ZhipuEnvelope）

**坑**：智谱的 coding 端点会返回 **HTTP 200 但正文是拒答信封**，
真正的错误码在 body 的 `code` 字段里。

不识别的话网关会把这段 JSON 当正文吐给客户端，
而且账号池永远不知道要换号。

**业务码映射**：

| 码段 | HTTP |
|---|---|
| 1000-1005 | 401（凭据失效） |
| 1113 / 1302-1399 | 429（限流） |
| 1220 | 403 |
| 3012 | 405 |
| 1210-1229 / 1261 / 1301 | 400 |
| 其它 | 502 |

**判据严格**：只认 `open.bigmodel.cn` 和 `api.z.ai` 的 6 个 coding 路径、
只处理 2xx、只处理非 SSE、只处理 identity 编码。

---

## 23. Qoder 三个关键细节

### 23.1 失败分类顺序（QoderFailurePolicy）

顺序错了诊断就错：

1. 状态码不在 400~599 → 502
2. **队列状态最先读**（code 10605 或 isQueued / serviceAvailable=false）→ 503 + 队列等待。
   队列排在所有 code 之前：一个带 quota 码的 403 如果其实是队列，
   就该「稍后重试」而不是「休掉账号」
3. 配额码（110/112~119/122）→ 429
4. 请求码（406/416/430/80411/80412/100400~100403）→ 400
5. max_tokens 范围拒绝 → 400
6. 上游厂商失败标记 → 502
7. **只有到这一步，401/403 才算登录失效**
8. 429 或正文含 quota → 429
9. 其余保持原状态码

**`lapsed`（登录失效）只由第 7 步置位** —— 别的分支即使看到 105 这类码，
只要状态不是 401/403 就不能置 lapsed，否则会白白花掉一个 refresh token。

### 23.2 目录下线记录（QoderCatalog）

「模型被下线」有两个来源，处置完全不同：

| 来源 | 能否作为拒绝依据 |
|---|---|
| 请求时读到的列表（statedOff） | ✓ 可以 |
| 上次同步留下的记录（storedOff） | **✗ 只能提示** |

上游原话：

> Never authorizes a refusal. It is a statement about the moment that sync ran,
> and Qoder turns a model back on when its credits refresh.

拿过时记录拒绝，会把本来能用的模型判成不可用。

### 23.3 历史修复（repairQoderHistory）

网关对所有上游共用的严格规范化会把丢 id 的 tool 调用直接判错。
但 Qoder 插件自己能修这类历史 —— 按「消息下标 + 调用下标 + 名称 + 参数」
算出每次请求都稳定的 id。

如果网关在它之前就判错，Qoder 永远收不到自己能修的历史，请求直接 400。

**实现**：独立入口，只补 id，顺序/配对/文字/图片/reasoning_content 一律原样不动，
绝不补「不存在的结果」。

---

## 24. 缓存计数归一（CacheUsage）

**各家字段名完全不同**：

| 来源 | 字段 |
|---|---|
| OpenAI | `prompt_tokens_details.cached_tokens` |
| Anthropic | `cache_read_input_tokens` / `cache_creation_input_tokens` |
| Google | `cachedContentTokenCount` |
| 部分中转 | `prompt_cache_hit_tokens` / `num_cached_tokens` |
| 驼峰变体 | `cacheReadInputTokens` / `cacheCreationInputTokens` |

不归一，面板的缓存命中率对某些家永远是 0。

**两条铁律**：

1. **缺失的计数器保持缺失**（返回 nil），不能当 0 ——
   当 0 会让命中率看起来是「完全没命中」
2. **已填充的规范字段优先，但显式的 0 允许回退到别名** ——
   有些上游同时给一个 0 的规范字段和一个有值的别名

**另需判断 `excludesCache`**：OpenAI 的 `prompt_tokens` 含缓存，Anthropic 的不含。
归一成 Chat 格式时必须知道是哪种，否则总 token 会算错。

---

## 25. 计费倍率解析（ModelBillingMetadata）

**各家字段位置**：

| 供应商 | 字段 |
|---|---|
| qoder | `price_factor` / `priceFactor`（含促销折扣） |
| trae | `display_contact_config.consumption_rate.data.rate` |
| workbuddy | `credits` 字段里的 `"x1.5"` 文本 |
| raccoon | `billing_effective_multiplier` / `billing_multiplier` |
| catpaw | `extendedInfo.rateMultiplier` |
| loomy | 模型名末尾的 `"(x2)"` |
| copilot | `pricing.premium_requests.multiplier` |

**核心原则**：只提取供应商文档明确给出的倍率，**绝不猜测 token 价格**。

**关键取舍**：

- 读不到就是 nil，**不能当 1 倍** —— 1 倍是「确定不花钱」，与「不知道」完全不同
- 非法值不隐含免费（`is_free` 单独存在不算数字倍率）
- 促销场景保留原价，让面板能显示「原价 x2 → 现价 x1」
- 有活动时间表时**只保留时间表，不冻结观察到的倍率**
  （否则活动结束后面板还显示活动价）

---

## 26. 诊断证据快照（CallEvidence）

**核心原则**：只放有界的事实，**绝不放请求内容、请求头、工具名、凭据或重试决策**。

**实现方式**：白名单 + 逐字段校验，不合格一律置 null 而不是原样透传：

- 路径白名单：只有 5 个模型接口路径允许记录
- 方法必须 POST
- `requestId` 必须是合法 UUID 格式
- `accountRef` 必须是 `acct-<24位十六进制>`，不能是真邮箱
- **`sentModel` 拒绝以 `eyJ`（JWT 前缀）或 `sk-`（API Key 前缀）开头** ——
  防止有人把凭据当模型名塞进来
- 数值字段全部有上限（physicalSends ≤ 8、messageCount ≤ 1000000 等）
- HTTP 状态码必须 ≥ 100
- effort / source / googleStatus / googleReason 全部走枚举校验

**冻结语义**：`Shape` 只生效一次（独立的 `shaped` 标记，不能复用 `frozen`），
`Freeze` 后不再接受修改。

---

## 27. 自定义供应商校验（CustomProvider）

这类供应商是用户手填的地址 + Key，校验必须严格：

1. **地址只接受 HTTP(S) 根地址**：拒绝 userinfo（会把凭据写进 URL）、
   拒绝 query / fragment、拒绝路径穿越（`/../`、`/./`）。
   末尾的 `/chat/completions` 等端点后缀自动剥掉，规范成根地址
2. **请求头白名单**：禁止传输层头（Host / Content-Length / Transfer-Encoding 等）
   和网关安全头（X-All-In-* / Access-Control-* / Sec-* / Proxy-*）
3. **头值必须是单行 ASCII，且在 trim 之前校验** ——
   粘贴进来的 CR/LF 绝不能被 trim 掉后当成合法头（header 注入）
4. **认证头只在 `authMode=headers` 时允许** ——
   否则用户可能用 Authorization 覆盖掉账号凭据

---

## 28. 模型别名系统（CustomModelNames）

**解决**：自定义供应商的模型名往往带斜杠（如 `anthropic/claude-sonnet-4.5`），
而网关的 `供应商/模型` 路由也用斜杠分隔。

**规则**：

1. **已存在的别名优先保留** —— 老客户端配过的模型名不能因新供应商加入被抢走
2. 别名不能与既有调用地址冲突（`供应商/模型` 和 `group/xxx` 都是保留的）
3. 撞名时依次尝试：原名 → 原名@供应商简称 → 原名@简称-哈希 → 原名@简称-哈希-N
4. 带保留命名空间的模型名把斜杠换成 `~`，避免被当成路由语法

**生成必须确定性**：按供应商 id 与模型名排序后处理 ——
map 遍历顺序随机会导致别名漂移，老客户端配过的名字就失效了。

---

## 29. 供应商 ID 别名归一（canonicalProvider）

**问题**：从别的插件导出的账号文件里，供应商 ID 写法五花八门：

```
plugin:qoder
@magpie-community/opencode-qoder-auth
opencode-trae-cn-auth#some-slot
qoder-cn
chatgpt
```

**归一化步骤**：

1. 小写、去空白
2. 截掉 `#` 及之后（slot 后缀）
3. **循环**剥前缀 `plugin:` / `@magpie-community/` / `opencode-`
4. 剥后缀 `-auth`
5. 按别名表映射（`qoder`→`qoder_cn`、`chatgpt`→`codex` 等 13 条）
6. 不在 20 家白名单里的返回空串

**踩过的坑**：前缀只剥一轮，`@magpie-community/plugin:minimax-auth` 归一失败。

---

## 30. Responses 协议校验（ResponsesBridge.normalize）

`/v1/responses` 字段比 Chat 多得多，直接透传遇到不认识的字段上游会 400，
但错误信息含糊（invalid request），用户不知道是哪个字段。

**做法**：

- 未知字段**剔除**而不是报错（新客户端可能带新字段，剔除更宽容）
- 显式 null 视为「未提供」，直接删掉
- 有值的字段必须类型正确，否则明确报错（告诉用户哪个字段错了）
- `background=true` / `previous_response_id` / `conversation` / `prompt`
  明确不支持（网关没有完整上下文，硬传会得到错误结果）
- 枚举校验：`top_logprobs` 0-20、`prompt_cache_retention` ∈ {in_memory, 24h}、
  `text.verbosity` ∈ {low, medium, high}、
  `reasoning.summary` ∈ {auto, concise, detailed}、
  `stream_options` 字段白名单

规范化失败直接回 400，不白跑上游。

---

## 31. 请求超时预算（RequestTiming）

**两个时间必须分开**：

| 字段 | 含义 | 默认 | 上限 |
|---|---|---|---|
| requestBudgetMs | 整个请求生命周期（含所有换号重试） | 15 分钟 | 30 分钟 |
| attemptBudgetMs | 单次尝试窗口 | 60 秒 | 5 分钟 |

**为什么分开**：

- 只有总预算：单次尝试可以吃掉全部时间，第一个号卡住就没机会换号
- 只有单次预算：换号可以无限重试，客户端永远等不到响应

**兼容细节**：老配置只有 `attemptBudgetMs`（当时它同时管两个期限），
没显式给 `requestBudgetMs` 时要**沿用老值**，
否则升级后请求总时长会从用户设的值跳回 15 分钟。

---

## 32. 聊天工具调用完整性（ChatToolCompletion）

**问题**：上游流式返回工具调用时，`name` 可能分片到达、也可能压根没给。
如果 `finish_reason` 是 `tool_calls` 但某个调用没有 name，
客户端会拿到一个无法执行的工具调用。

**实现**：按 index 累积「是否见过非空 name」，
一旦见过，后续分片缺 name 也算完整。

**校验**：`finish=tool_calls` 时至少要有一次调用，且所有索引都必须有 name。

---

## 33. WorkBuddy 成长输入长度（WorkBuddyGrowth）

**问题**：成长任务按「用户输入长度」计数。
但把工具结果也算进去，一次工具调用就能刷满额度。

**规则**：

1. 从后往前找最后一条「真正的」user 消息：
   跳过 role=user 但内容是 `tool_result` 的（工具结果伪装成 user）
2. 看它前面一条（跳过连续 system）：
   如果前面是 tool 消息、或含 tool_result、或是带 tool_calls 的 assistant，
   说明这条 user 消息是工具链的一部分，跳过
3. 找到后算长度：content 是字符串取长度；是多模态块只累加 `type=text` 的

---

## 34. Loomy 老 DeepSeek 图片兼容（LoomyImagePolicy）

**问题**：Loomy 上跑的老 DeepSeek（v4.1 之前）**不支持 OpenAI 图片块**，
只认自定义标签形式：

```
<image_base64>data:image/png;base64,...</image_base64>
```

v4.1 及之后原生支持，不要动。

**关键取舍**：**只转 data URI**，HTTP 图片 URL 不转 ——
远程 URL 老模型也读不到，硬转成标签反而让模型看到一串无意义 URL。

**拼接优先级**：前一个文本块 → 后一个文本块 → 插入新块。

---

## 35. ZCode ToolSearch 撞名（ZCodeToolSearchPolicy）

**问题**：客户端工具列表里有叫 `ToolSearch` 的，但 ZCode 上游自己的工具列表里也有同名的 ——
撞名后上游判成「重复定义」直接拒绝。

**解决**：发给上游前改名成 `ToolSearchTool`，收到响应再改回来。

**触发条件**：工具列表里确实有 `ToolSearch`，**且**没有已经叫 `ToolSearchTool` 的
（否则改名会撞车，宁可不改）。

**顺带清理**：`DeferredToolPlaceholder` 占位工具剔除、`defer_loading` 字段删掉。

**改名位置覆盖三处**（少一处就有一致性问题）：
1. `tools[]` 里的定义
2. 历史 assistant 消息里的 `tool_use` 块
3. `tool_choice` 里指名的工具

---

## 36. ZCode 模型能力解析（ZCodeProviderConfig）

**数据源**：`/api/v1/client/configs` 的 `configs.builtin_provider_config_json`
指向的文档，按 plan 列出每个模型的能力：

```
properties.contextWindow              上下文窗口
optionSpecs.maxOutputTokens.max       输出上限
properties.inputFormat.supportsImage  是否支持视觉
optionSpecs.reasoningLevel.values     思考档位（disabled→none、enabled→high）
```

**安全边界**：文档是不可信输入，所有遍历有限（模型 200、规则 200）；
文档没声明的字段留空（0/nil）**不猜**；正则编译失败或匹配异常时跳过该规则。

**planId 推导**：含 `/zcode-plan/` → START，含 `bigmodel.cn` → BIGMODEL，否则 ZAI。

---

## 37. 模型探测端点（ProviderEndpointProbe）

**用途**：登录前先确认「这台机器能不能连上这家」。
不发认证头、不带凭据，只发 GET / OPTIONS 看有没有 HTTP 响应。

**为什么有用**：aTrust / 企业代理 / DNS 污染 / 地域限制的表现都是「登录失败」，
但根因完全不同。先探测能快速定位是网络问题还是账号问题。

**安全边界**：

- 只探测**官方固定入口**（19 家全清单在代码里），
  不代表自定义地址 / 地区 / 动态项目的可用性
- 匿名请求，绝不带 token
- 全局只允许一个探测在跑
- 总预算 10 秒

**判据**：只要有 HTTP 响应（任何状态码）就算可达 —— 401 也说明网络通。

---

## 38. 备份文件读写（BackupFiles）

**两条硬要求**：

1. **读取必须有上限** —— 备份是从外部导入的，可能是任意大小文件。
   不设限就等于给了「发个大文件把网关撑死」的入口
2. **写入必须原子** —— 先写同目录临时文件，fsync 后 rename，再 fsync 父目录。
   直接写目标文件的话，写到一半被杀会留下损坏的备份 ——
   而备份恰恰是「出事时要用的东西」，不能自己先坏掉

---

## 39. 备份配置校验（BackupConfigSchema）

**原则**：

- **只校验消费的字段**，遗留未知字段原样保留 ——
  旧版本导出的配置里有我们不认识的字段，不能因为不认识就拒绝
- 校验失败统一报同一个错误，不回显细节（细节可能含凭据片段）

**校验项**：server 类型 / 端口范围、providers 唯一 id、已知协议、
models / accounts / keys 类型、key 长度上限、trae-cn 账号 generation、
affinity 只允许 enabled、outbound 限流策略字段白名单与非负整数。

---

## 40. 会话标识提取（ConversationSession）

**核心原则**：**只认显式标识，绝不从用户 / IP / 提示词推断对话。**

推断出来的标识一旦出错，会把两个不同对话绑到同一账号，
或者把同一对话拆到多个账号 —— 两种都破坏缓存。

**支持的会话头**（按优先级）：

```
x-magpie-session, x-claude-code-session-id, x-session-id,
session_id, x-conversation-id, x-opencode-session-id,
x-opencode-session, x-session-affinity, session-id
```

**另外**：thread 类头（thread-id / thread_id / x-thread-id）和 x-claude-code-agent-id。
有 thread 或 agent 时，返回值是三者拼成的 JSON 数组，保证「同 session 不同 thread」也能区分。

**请求体**：conversation_id / session_id / metadata.* /
Claude Code 的 `user_xxx_session_<uuid>` 形态。
