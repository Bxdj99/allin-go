---
name: allin-go
description: All In 网关（Go 版，Bxdj99/allin-go）的开发、构建、发布与排障全流程。含：发布三处版本号铁律、KernelSU 设备部署命令、20 类已踩坑及修法、上游 198 个 Java 文件全量移植工程（101 已移植 / 97 判定不移植，见第 7 节）、面板结构、代理与选号机制。改这个项目前先读这份。
compatibility: Android
---

# All In 网关（Go 版）

## 0. 项目坐标

| 项 | 值 |
|---|---|
| 仓库 | `https://github.com/Bxdj99/allin-go` |
| 源码 | `/workspace/allin-go`（Linux 环境） |
| 上游参照 | `/tmp/allin-upstream`（clone 自 `xunianooo/All-in`，Java 安卓版，**198 个类，已全部细读**） |
| 二进制 | `/workspace/allin-go/allin`（纯 Go 静态，无第三方依赖） |
| 模块包 | `/workspace/allin-go/AllIn-Go.zip` |
| 设备路径 | `/data/adb/modules/allin`（KernelSU 模块） |
| 运行目录 | `/data/local/tmp/allin-run`（shell 所有，网关从这里跑） |
| 面板 | `http://127.0.0.1:6868/` |

上游 Java 版**没有重新 clone 过就查不了**，需要时先：

```bash
cd /tmp && rm -rf allin-upstream && git clone --depth 1 https://github.com/xunianooo/All-in.git allin-upstream
```

---

## 0. 🔴🔴 发版铁律：每次改完必须「推送 + 打 Release」（用户明确要求）

用户原话：「以后你每次都弄」。

**只推代码不打 Release，面板会永远显示旧版本号**，看起来像版本对不上。
（实例：本机 v1.50.0，面板显示「已是最新版 (v1.34.2)」，因为 Release 停在 v1.34.2。）

完整发版流程：

```bash
cd /workspace/allin-go

# ① 版本号（三处必须一致，见 §1）
#    整段重写 module/module.prop，别用正则

# ② 构建
./build.sh

# ③ 三处核对
strings allin | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+-go' | head -1
unzip -p AllIn-Go.zip module.prop | grep '^version='
unzip -p AllIn-Go.zip bin/allin | strings | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+-go' | head -1

# ④ 提交
git add -A && git commit -F /tmp/msg.txt   # 消息用文件传，含 monkey/am start 会触发拦截

# ⑤ 逐个提交推送（大包一次性推会 HTTP 408，见 §3.1.0）
for C in $(git rev-list --reverse origin/main..main); do
  for try in 1 2 3 4 5 6; do
    OUT=$(timeout 400 git push origin "$C:refs/heads/main" 2>&1)
    echo "$OUT" | grep -qE '([0-9a-f]{7,}\.\.[0-9a-f]{7,}\s+main|up-to-date)' && break
    sleep 15
  done
done
git fetch origin main && git rev-list --count origin/main..main   # 必须是 0

# ⑥ 打 Release（关键，别漏）
./release.sh
```

`release.sh` 做的事：读 module.prop 版本 → 打 tag 推上去 → 创建/复用 Release →
删同名旧资产 → 限速上传 zip。

**踩过的坑（已内置到脚本里）**：

| 症状 | 原因 | 已修 |
|---|---|---|
| `already_exists` 直接退出 | 重跑时 Release 已存在 | 改为复用已有 Release |
| 上传 422 | 同名资产已存在 | 先删旧资产 |
| 上传 HTTP 000 / 断流 | 3.4MB 包不限速在移动网络下传不完 | `--limit-rate 300k --max-time 600` |
| 「以为传失败了其实成功了」 | 422 是重复上传，第一次可能已成功 | 先查 assets 再决定 |
| 面板「检查更新」永远拿不到下载地址 | 资产名传成 `AllIn-Go.zip`，而 `update.go` 只认 `AllIn-Go-v` 前缀 + `.zip`，等于看得见 Release、选中不了包 | 2026-11-30 已修：release.sh 用 `ASSET="AllIn-Go-$TAG.zip"` 上传 |

**验收口径**：

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/update/check
# 期望：current 与 latest 一致，latestSource=release，branchVersion 也对得上
# 且 url 必须是 .../AllIn-Go-vX.Y.Z.zip（不带版本号的资产名会让在线更新永远选不中）
```

---

## 1. 🔴 发布铁律（违反过多次，务必逐条执行）

**`build.sh` 会从 `module/module.prop` 读 `version` 注入二进制。没改进 module.prop 就等于发旧包。**

### 正确流程

```bash
cd /workspace/allin-go

# ① 整段重写 module.prop —— 别用 sed/python 正则替换
cat > module/module.prop <<'EOF'
id=allin
name=All In
version=vX.Y.Z-go
versionCode=XYZ00
author=M0SS
description=...
EOF

# ② 构建
./build.sh

# ③ 三处核对，缺一不可
strings allin | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+-go' | head -1
unzip -p AllIn-Go.zip module.prop | head -3
unzip -p AllIn-Go.zip bin/allin | strings | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+-go' | head -1
```

三处必须一致。**不一致就重来，别发。**

### 发布

```bash
# 代码 + tag + 二进制 + zip 分多次推（网络常断，每次重试 3-5 轮）
for i in 1 2 3 4; do R=$(timeout 280 git push origin main 2>&1|tail -2); echo "$R"; case "$R" in *main*) break;; esac; sleep 10; done

git tag -a vX.Y.Z -m "..."
git push origin vX.Y.Z

# Release
TOKEN=$(grep -o 'https://[^:]*:[^@]*@github.com' ~/.git-credentials | head -1 | sed 's|https://||;s|@github.com||' | cut -d: -f2)
curl -s -X POST -H "Authorization: token $TOKEN" -H "Accept: application/vnd.github+json" \
  https://api.github.com/repos/Bxdj99/allin-go/releases -d @/tmp/release.json

# 资产（上传常失败，重试）
curl -s -X POST -H "Authorization: token $TOKEN" -H "Content-Type: application/zip" \
  --data-binary @AllIn-Go-vX.Y.Z.zip \
  "https://uploads.github.com/repos/Bxdj99/allin-go/releases/<RELEASE_ID>/assets?name=AllIn-Go-vX.Y.Z.zip"
```

### 发布说明（Release body）

- **只写改了什么，不写“从哪个项目读到的源码”**（用户明确要求）
- 每次都要**汇总最近几版的重大更新**到这一版底下（累积表）
- 用中文，带实测数据

---

## 2. 设备部署（KernelSU）

网关以 **uid 2000 (shell)** 运行，不是 root。这一点决定了后面很多坑。

```bash
# 推送新二进制
cp -f /workspace/allin-go/allin /proc/1/root/data/adb/modules/allin/bin/allin.pending
chmod 755 /proc/1/root/data/adb/modules/allin/bin/allin.pending

# 重启（root 侧）
cd /data/adb/modules/allin
OLDPID=$(ss -tlnp 2>/dev/null | grep ':6868' | grep -oE 'pid=[0-9]+' | cut -d= -f2 | head -1)
[ -n "$OLDPID" ] && kill -9 "$OLDPID" 2>/dev/null
sleep 1
mv -f bin/allin.pending bin/allin
cp -f bin/allin /data/local/tmp/allin-run/allin
chown 2000:2000 /data/local/tmp/allin-run/allin
chmod 755 /data/local/tmp/allin-run/allin
setsid /data/adb/ksu/bin/busybox setuidgid 2000 /data/local/tmp/allin-run/allin \
  -config /data/local/tmp/allin-run/data/config.json \
  >> /data/adb/modules/allin/gateway.log 2>&1 < /dev/null &
```

**⚠️ 手动重启必须用 `data/config.json`，不能用 `allin-run/config.json`**（2026-11-30 踩过）：

根目录那个是「首次启动自动生成」的空配置（`providers: null`，371 字节）。
用它启动，网关不报错、端口照样 LISTEN、版本号也对，
但 `\/api\/accounts` 返回空数组 —— 表现成「账号全丢了」，极容易往上游找原因。
真实账号在 `allin-run/data/config.json`（实测 4 家 18 个）。
判据：`grep -c providers` 两个文件一比就知道。

另外这个空配置一旦生成，面板保存会写回它，与 data 的账号永久分离 —— 发现后直接 `mv` 掉。

**`setsid ... &` 会让 terminal 调用超时，这是正常的**（进程在后台）。用 `ps -A | grep allin-run/allin` 和 `ss -tln | grep 6868` 确认。

取 authKey：
```bash
python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])"
```

---

## 3. 踩过的坑（46 条，都有实测依据；3.14 是 2026-11-29 上游移植轮新增）

### 3.0 自动签到不执行（v1.35.1 修，三个根因叠在一起）

报「不会自动签到」时**按这个顺序查**，别一上来就怀疑上游：

**① 守护循环是不是还活着**（最常见，直接原因）

```bash
cat /data/adb/modules/allin/run/guard.pid     # 有值且 /proc/<pid> 在才算活
ps -A -o pid,etime,args | grep -E 'guard\.sh|watchdog\.sh'
grep -E 'workbuddy tasks|签到汇总' /data/adb/modules/allin/allin.log | tail
```

**网关进程活着 ≠ 签到会跑**。调度是独立的 guard.sh，两者互不影响。
v1.35.1 前它在 service.sh 的匿名子 shell 里，被系统回收就永久没了。
实测过：11-24 21:56 跑完最后一轮后消失，次日 9 点无人触发，13 小时没人发现。

**② 面板的开关是不是真的生效**

```bash
cat /data/local/tmp/allin-run/data/schedule.state   # 应为 autoCheckin=1/0
```

v1.35.1 前 shell 用 `sed 's/...\(true\|false\).../\1/p'` 抠多行 JSON，
**busybox sed 的 BRE 不支持 `\|`**，永远读到空 → 永远回退 true。
验证：同样表达式换成 `sed -nE '...(a|b)...'` 才有值，`\|` 返回空。

**③ 签到完有没有真的记下来**

```bash
python3 -c "
import json;c=json.load(open('/data/local/tmp/allin-run/data/config.json'))
for p in c['providers']:
    if p['id']!='workbuddy': continue
    for a in p['accounts']: print(a['id'], a.get('checkinDate'), a.get('checkinOutcome'))"
```

v1.35.1 前全套任务路径（自动签到走的正是它）不回写 CheckinDate：
签到闭包从 store.Snapshot() 取账号调 doCheckin，而 Snapshot 是**深拷贝**，
改完就丢。单账号路径一直是好的，所以只有自动签到出现症状。

**④ 日志取证（v1.35.2 起）**

签到路径现在会打 `[CHECKIN]` 日志，含账号 / HTTP 状态码 / 响应体（截断 400）：

```bash
grep CHECKIN /data/adb/modules/allin/gateway.log | tail -20
```

v1.35.2 之前 `doCheckin` 里**一条日志都没有**，11-20~11-23 连续四天失败
只留下 `checkin:failed`，根因至今查不出来。

**已知的上游怪癖**：签到成功/已签到都可能返回 **HTTP 400**，
响应体才是 `{"code":10001,"msg":"今天已签到，请明天再来"}`。
看到 400 先别判死刑，看 body 里的 code。

**日志立刻要看到**：签到跑完 guard.sh 会调 `flush_runlog` 立即搬运；
若你手动 curl 触发，最多等 60 秒下一轮。

**改完 guard.sh 必须重启 guard 进程**：`mv` 替换文件不影响已加载的进程，
旧代码会一直跑下去（实测踩过：flush_runlog 明明写进文件了却不生效）。

**端到端实测记录（2026-11-25，v1.35.2）**

完整跑通一次真实场景，含**系统重启**：

```
18:17:25  手机重启后自动拉起 网关 + guard + watchdog（无人干预）
21:02:11  workbuddy tasks slot=20261125-21 ok acc=12 已签=8 失败=4
21:30:36  签到汇总 20261125
```

- 8 个账号 `checkinDate` 全部由 11-17/11-24 回写为 `2026-11-25`
- 4 个失败账号日志显示 `http=401 body=<html>`（openresty 401 页）= token 过期，
  **与调度无关**，重登即可
- 重启没能打断调度（v1.35.1 前 11-24 21:56 之后直接停摆 13 小时）

**时区坑**：`gateway.log` 的 `[CHECKIN]` 是 **UTC**，`allin.log` 是本地时间，
同一轮分别显示 `13:00` 和 `21:02`，差 8 小时。对不上时先做这个换算再怀疑代码。

**自愈实测**：手动 `kill -9` guard 后，watchdog 在 300 秒周期内发现并重拉，
10 秒后确认恢复：

```
10:56:15 [watchdog] 守护循环不在，重新拉起 guard.sh
10:56:25 [watchdog] 守护循环已恢复
```

**④ 最后才看上游**：11128 之类看 §3.3；「凭据失效（HTTP 401）」是账号本身过期，与调度无关。

**架构（v1.35.1 起）**：service.sh 只负责起网关 → 拉起 guard.sh（独立、setsid、自写
run/guard.pid）→ 拉起 watchdog.sh（每 300 秒查 guard.pid，缺失就重拉）。
boot-completed.sh 开机补一次。改动调度逻辑时**不要**再塞回 service.sh 的匿名子 shell。

---

### 3.0.1 额度显示虚高、保底不触发（v1.36.0 修）

**症状**：面板显示账号还有 500+ 积分，实际一用就报额度用尽；
      保底设 50 却从不拦截；用户说「我自己查余额根本没有那么多」。

**根因**：上游每个资源包返回**两套**余量字段，含义完全不同：

| 字段 | 含义 |
|---|---|
| `CapacityRemain` | 资源包总余量，**含下个周期尚未释放的额度** |
| `CycleCapacityRemain` | **本周期**余量，才是当下能用的 |

`credits.go` 的 `precise()` 优先取 `CapacityRemain`，把下月额度算成现在可用。

实测数据（2026-11-25，8 个账号）：

```
账号            网关旧口径    本周期真实
1387356         500          0
1924845         500          0
9bbdb4a2        507          7
6ebe23d1        510          10
25372196        508          8
4980cbf7        506          6
aa8cc3fd        505          5
98f20bf4        507          7
```

典型资源包长这样（本月已用满）：

```
CapacitySize=500   CapacityUsed=0     CapacityRemain=500   ← 下周期额度
CycleCapacitySize=500  CycleCapacityUsed=500  CycleCapacityRemain=0  ← 真实可用
CycleStartTime=2026-11-01  CycleEndTime=2026-11-30
```

**修法**：优先用 `Cycle*` 字段，仅当本周期字段整体缺失时才退回 `Capacity*`。
单测 `credits_precise_test.go` 锁住；回退修复会精确复现 500→0、1500→7。

**排查命令**（看真实余额）：

```bash
# 直接从上游拉，注意域名是 www.codebuddy.cn，不是 copilot.tencent.com
curl -s -X POST 'https://www.codebuddy.cn/billing/meter/get-user-resource' \
  -H "Authorization: Bearer $TOK" -H 'Content-Type: application/json' \
  -H "X-User-Id: $UID" -H 'X-Domain: copilot.tencent.com' \
  -d '{"PageNumber":1,"PageSize":200,"ProductCode":"p_tcaca","Status":[0,3]}'
```

看 `CycleCapacityRemain`，别看 `CapacityRemain`。`Status != 0` 的包是已耗尽，不计入。

---

### 3.0.2 保底对「余额未知」静默放行（v1.36.0 修）

`accountBelowReserve` 原来把「快照过期 / 从未刷新」当成「余额够」：

```go
if st.creditsAt.IsZero() || now.Sub(st.creditsAt) > creditsStale {
    return false   // ← 不拦
}
```

`creditsStale = 30 分钟`。积分刷新一断（线上有 882 次 401 刷新失败），
保底就整体失效，**且日志面板都看不出来**。

修法：余额未知在严格模式下按不可用处理；非严格模式保持旧行为
（避免用户突然看到「全部不可用」）。判定统一收敛到 `shouldSwitchAway()`。

**连带变更**：会话已绑定的账号余额跌破门槛时会解绑换号
（v1.36.0 前只在选新号时过滤）。代价是长对话可能中途换号、
上游 prompt cache 失效一次，但上下文由网关侧维护，对话不断。

---

### 3.0.3 对齐上游（v1.37.x）：签名重试与 429 冷却

上游 `xunianooo/All-in` 已到 1.2.125-test（547 个 Java 文件 / 约 7.9 万行），
是本项目的功能参照。**只同步 Go 版实际用得到的部分**，
Android UI / WebView 登录 / APK 打包 / 4 种 ABI / zstd 原生库 一律不碰。

对照时先读上游这几个文件，它们和 Go 侧一一对应：

| 上游 | Go 侧 |
|---|---|
| `WorkBuddySignatureRetryPolicy.java` | `internal/provider/workbuddy/signature.go` |
| `WorkBuddyQuotaCooldown.java` | `internal/provider/cooldown.go` |
| `AccountRoutingPolicy.java` | `internal/provider/pool.go` |
| `WorkBuddyAllowance.java` | `internal/provider/workbuddy/credits.go` |
| `ContextGuard.java` | `internal/provider/workbuddy/trim.go` + `compress.go` |

**签名重试（v1.37.0）**
旧实现只要 4xx 且响应体像签名拒绝，就删掉所有 thinking 块重发。
上游只允许删「空且无签名、恰好两个字段」的 thinking：
遇到 `signature` / `redacted_thinking` 直接放弃（`protected_history`），
有正文或有额外字段也放弃（`retry_would_be_lossy`）；且只认 HTTP 400。

**写这块时踩到一个静默失败**：`msgs` 是从 `root["messages"]` 反序列化出的副本，
只改 `msgs` 再 `Marshal(root)` 等于什么都没做 ——
判定 retry=true 但请求体原封不动，白重发一次。
必须 `root["messages"] = Marshal(msgs)` 写回。单测锁住。

**429 冷却（v1.37.0）**
线上日志 429 共 451 次，**全部是 `code:14018 额度已用尽`**。
旧实现一律冷却 2 分钟 → 每 2 分钟拿一个没额度的号打一次上游。
现在分两类：

```bash
# 看 429 到底是什么
grep '\[UPSTREAM-BODY\] 429' /data/adb/modules/allin/gateway.log | tail -5
```

- `14018` / `credits_exhausted` / `11140` → 长期冷却（不会自愈）
- 文案带「将在 YYYY-MM-DD HH:MM:SS UTC+8 恢复」→ 冷却到那个时刻
  （上限 24h5m；解析出更远的时刻视为格式变化，退回短冷却，避免误冻账号）

**选号语义（v1.37.1）**
两个层次必须分开，别混成一条：

- **够不够用**：余额明确低于门槛就是不够，确定事实，与覆盖率无关 → 候选阶段剔除
- **谁更富余**：相对排序，只有**全部候选**都有新鲜读数时才可比

旧实现逐账号比 `creditsReady`，于是「A 有快照、B 过期」时 A 无条件压过 B，
等于把「未知」当成「不足」，积分刷新一断就把流量全压到少数几个号上。

另外 `pickRanked` 主循环原本**完全没有余额过滤**，
保底只靠函数末尾那道 strict 检查，非严格模式下余额不足的号照样被选中。

保留的既有设计：非严格模式全部低于门槛时仍返回一个账号
（不让用户看到「全部不可用」），严格模式才拒绝。

**测试时容易搞错的两点**：
- `rotate` 策略本来就不看余额（纯均摊），验证「按比例排」必须用 `balance`
- `balance` 比的是「**剩余比例低的先上**」（让消耗趋同），不是「选余额多的」

---

### 3.0.4 积分消耗异常快（v1.38.0 修，最重要的一条）

**症状**：用户说「积分消耗可快」，但没有报错、功能正常。

**先看数据再下结论**：

```bash
python3 -c "
import json;d=json.load(open('/data/local/tmp/allin-run/data/account-usage.json'))
ti=sum(r.get('inTokens',0) for r in d['rows']); to=sum(r.get('outTokens',0) for r in d['rows'])
print('in=%d out=%d 比值=%.0f:1' % (ti,to,ti/max(to,1)))"
```

实测（2026-11-26）：**输入 6.71 亿 token / 输出 66.8 万 = 1005:1**，
平均每次请求 20 万输入 token。输入基本都是重复的对话历史。

**根因：会话指纹不稳定 → prompt_cache_key 每轮都变**

`internal/gateway/session.go` 的 `sessionFingerprint()` 有**两个用途**：
会话绑定，以及作为 `prompt_cache_key` 的会话段（见 `cache_key.go`）。

旧实现只看「第一条 user 消息」。agent 类客户端把 system-reminder /
environment_details / cwd 这类**随环境变动**的内容塞进 user 角色，
用户换个目录、加个文件，指纹就整个变掉 → 缓存 key 每轮都是新的 →
上游无法复用前缀 → 每轮按全量 prompt 计费。

修法（对齐上游 `QoderProtocol.java:39` 的优先级）：

1. 客户端自带的会话标识最优先：`conversation_id` / `session_id` /
   `chat_id` / `thread_id` / `user` 等
2. 否则取第一条**非注入**的 user 消息（跳过 system-reminder 类）
3. 兜底才退回第一条 user 消息，保证不会算出空指纹

**改这个函数必须记住**：返回值有两个用途，「稳定」比「唯一」重要得多。
单测 `session_fingerprint_test.go` 锁住了「同对话换轮指纹不变」
和「注入内容变化不影响指纹」。

---

### 3.0.5 上游怎么省积分（v1.39.x 对齐）

用户问「上游为什么耗得少」。看完上游源码，机制有三层，**我们之前缺第三层**。

**第一层：缓存靠会话绑定，不靠 `prompt_cache_key`**

上游 WorkBuddy 路径**完全不注入 `prompt_cache_key`**（只有 Codex/Qoder/Responses 用）。
它靠 `AccountRoutingPolicy` 把同一段对话钉在同一账号上 —— 账号不变，上游 KV cache 自然命中。

> 教训：我们 v1.38.0 花力气修 `prompt_cache_key` 稳定性，方向不如上游。
> 会话绑定才是主路径，`prompt_cache_key` 只是辅助。

**第二层：余额新鲜期 120 秒**（我们原来是 30 分钟）

上游 `AccountRoutingPolicy.FRESH_MS = 120000`，活跃候选每 60 秒最多读一次。
用半小时前的余额选号 = 过期地图，容易选中已耗尽的号，白打一次上游。
线上 451 次 429 全是额度耗尽，与之直接相关。

**改新鲜期必须同步改刷新周期**，否则快照永久过期，保底与选号一起退化成未知。
现在：`creditsStale = 2min`，`creditsRefreshInterval = 90s`。

**第三层（核心）：按真实 token 负载调度**

`RecentUsageScheduler.java` 的做法，已复刻到 `internal/provider/scheduler.go`：

```java
load = score + inFlight * RESERVATION;      // 选 load 最小
score *= pow(0.5, elapsed / HALF_LIFE_MS);  // 半衰期 1 小时
weight(r) = r.in + r.out + cacheRead + cacheWrite;  // 按 token 加权
```

为什么必须按 token 而不是按次数：线上实测

```
202 次请求  → 7443 万输入 token
1028 次请求 → 2.39 亿输入 token
```

**次数差 5 倍，消耗却接近** —— 只按次数轮转会轻重大小不分，
重活被反复分给同一个号，多次小请求反复唤醒长上下文比少次重请求更费。

Go 侧要点：
- 记账点在 `usageCtx.record`，这是唯一能拿到真实 token 的地方
- lease 用 `sync.Once` 保证只释放一次；换号与函数退出都要归还
- **失败请求传 0**：只释放名额不加分。不释放的话名额泄漏，该号会被永久低估
- 负载差 < `loadTie`(2000) 视为持平，继续走原有轮转，避免调度器压制其它策略

**第四层（辅助）：积分刷新对死号退避**

401 账号直接打 `needRelogin` 标记让后续轮次跳过。
注意 `pool.Fail` 本身仍是「3 次才判死」（单个 401 可能是瞬时故障，
一次冻 7 天代价太大），只在积分刷新这条确定性路径上提前打标。
不做退避的话 90 秒一轮会持续刷屏 —— 线上曾累积 882 条 401 失败日志。

**排查命令**

```bash
# 看输入/输出比，判断是否异常
python3 -c "
import json;d=json.load(open('/data/local/tmp/allin-run/data/account-usage.json'))
ti=sum(r.get('inTokens',0) for r in d['rows']); to=sum(r.get('outTokens',0) for r in d['rows'])
print('in=%d out=%d 比值=%.0f:1' % (ti,to,ti/max(to,1)))"
```

---

### 3.0.6 缓存命中统计（v1.40.0 新增）

**之前完全没解析**：`cached_tokens` / `prompt_cache_hit_tokens` 只在注释里出现过，
代码里没有一行读取。改任何省积分逻辑都无法验证效果。

**看命中率**

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/accounts/usage \
  | python3 -c "
import sys,json
for r in json.load(sys.stdin)['rows']:
    hr=r.get('hitRate')
    print('%-42s hit=%s cached=%s' % (r['accountId'][:42], '—' if hr is None else '%.1f%%'%(hr*100), r.get('cacheRead',0)))"
```

**每请求一行日志**

```bash
grep '\[CACHE\]' /data/adb/modules/allin/gateway.log | tail -10
# [CACHE] acct=wb-xxx in=200000 cached=180000 write=0 hit=90.0%
```

**关键设计：缺失 ≠ 0**

| 情况 | 命中率显示 |
|---|---|
| 上游没报任何缓存字段 | `—`（未知） |
| 上游明确报 `cached_tokens: 0` | `0%`（真的没命中） |

把两者混为一谈，面板就会撒谎。`usageTokens` 用 `hasCacheRead` /
`hasCacheWrite` 标记区分，`accountUsage.CacheKnown` 记录有多少请求报过。

**认的字段**（对齐上游 `CacheUsage.java`，按优先级）：

```
prompt_tokens_details.cached_tokens
input_tokens_details.cached_tokens
prompt_cache_hit_tokens / cached_tokens / num_cached_tokens
cache_read_input_tokens / cacheReadInputTokens / cachedContentTokenCount
```

写缓存：`cache_write_tokens` / `cache_creation_input_tokens` / 驼峰变体。

规则：标准字段非 0 压过别名（明确为 0 才回退）；负数、小数、
**字符串形态 `"7808"`**、null 一律不算可信计数
（`json.Number` 会接受带引号的数字，必须额外判 `trimmed[0] == '"'`）。

**Anthropic 口径差异**：`input_tokens` 不含缓存，分母要把 read+write 加回去。
判据是 `缓存量 > prompt` 就按含缓存口径算。

---

### 3.0.7 请求质量统计（v1.41.0）

三个只读观测指标，不改请求行为。

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/quality | python3 -m json.tool
```

**错误分类**：以前只有一个 Errors 总数，451 次额度 429 和真故障混在一起，
判断不出严重程度。现在分九类，其中：

| 分类 | 含义 | 要不要管 |
|---|---|---|
| `quota` | 额度耗尽 | 不用（换号/充值） |
| `ratelimit` | 窗口限流 | 不用（等重置） |
| `auth` | 401/403 | 要（重新登录） |
| `context` | 上下文超限 | 看（该开新会话） |
| `upstream` | 5xx | 要 |
| 其余 | channel/network/toolpair/signature/other | 逐个看 |

接口里的 `realErrors` **已经剔除 quota 与 ratelimit**，那才是该关注的数字。

**裁剪收益**：`TrimResult.Before` 记录裁剪前估算，`trimSaved/trimBefore` 给出占比。
这是回答「积分为什么这么高」的关键依据 —— 之前只有裁剪后的数字，
省了多少无从得知。

日志也从 `丢弃 N 条，估算 X tokens` 改成 `N → M tokens`。

**重试次数**：`avgAttempts = attempts / requests`。
大于 1.5 说明换号频繁，该查选号或稳定性。

**注意**：这些是进程内计数，重启清零，不做持久化。

---

### 3.0.8 工具 token 占用与缓存前缀保护（v1.42.0）

**实测：工具是最大单项开销**

用户 182 个工具的真实请求样本（`/data/local/tmp/allin-last-request.json`）：

```
工具定义  141,115 字符 ≈ 42,152 token   占单次输入 35.3%
消息内容  258,685 字符 ≈ 86,000 token
```

工具排行前几名（合计 42k token）：
`issue_write` 935 / `subagent` 862 / `app_plugin_call` 746 / `terminal_job` 729。

**按分组看，砍 MCP 最有效**：

```bash
python3 - <<'EOF'
import json
from collections import Counter
d=json.load(open('/data/local/tmp/allin-last-request.json'))
g=Counter(); c=Counter()
for t in d.get('tools') or []:
    n=(t.get('function') or {}).get('name','?')
    s=json.dumps(t,ensure_ascii=False,separators=(',',':'))
    cjk=sum(1 for ch in s if ord(ch)>=0x2E80)
    est=cjk+(len(s)-cjk)//4
    k='MCP:'+n.split('_')[1] if n.startswith('mcp_') else '内置'
    g[k]+=est; c[k]+=1
for k,v in g.most_common(): print('%-16s %3d 个 %6d token'%(k,c[k],v))
EOF
```

实测结果：一个 GitHub MCP 的 46 个工具就占 **13,637 token**（工具总量的 32%）。
关掉一个不用的 MCP = 每轮省上万 token。

**「工具只发一次」在 HTTP 下做不到**

每次请求都是独立完整报文，上游不会记得上次发了什么。
上游 `All-in` 同样做不到 —— 它也是原样透传 tools。
能达成类似效果的只有**前缀缓存**：tools 在报文最前面，前缀不变就命中，按约 10% 计价。

**所以：绝对不要改写 tools**

我们全程原样透传。任何排序、去重、压缩都会打乱前缀，
让整段输入从 10% 计价变全价，得不偿失。

**缓存前缀保护（cache_prefix.go）**

历史压缩和上下文裁剪都会改写中段 → 前缀失效。压缩前先估算值不值：

- 节省比例 < 30% → 跳过并记日志说明原因（`cachePrefixRewriteWorthwhile`）
- 依据：命中价约全价 10%（省 90%），只减 r 比例却让前缀全失效则收益≈r、损失≈0.9×可命中比例
- 裁剪不做拦截（不裁请求会失败），但打 `[CACHE-RISK]` 提示代价

```bash
grep 'CACHE-RISK\|历史压缩：跳过' /data/adb/modules/allin/gateway.log | tail
```

**裁剪预算可配（v1.42.0）**

`trimBudget`（0=默认 95 万）+ `trimEnabled`，面板「设置」页可改。

> 注意默认值 95 万是「上游硬上限留 10% 余量」，只在触顶时才裁。
> 线上常见「单次 20 万 × 一天几千次」，总量早爆却永远触发不到。
> 嫌积分快就把预算调低 —— 代价是模型忘事，砍掉的是真实历史。

---

### 3.0.9 工具使用统计：找出纯成本的工具（v1.43.0）

**核心事实**：工具定义每轮都发，占单次输入 35%（实测 182 个 ≈ 42152 token），
但历史里真正用到的往往只有个位数 —— 剩下那批每轮都在白付 token。

**真实样本实测**

| 样本 | 工具总数 | 历史用过 | 比例 |
|---|---|---|---|
| allin-last-request.json | 182 | 9 | 4.9% |
| trimmed-test.json | 183 | 2 | 1.1% |

用过的只有：`terminal`、`terminal_job`、`observe_screen`、`launch_app`、
`tap_element`、`press_key`、`search_apps`、`get_device_state`、`release_gui`。

**怎么用**

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/tools/usage \
  | python3 -c "
import sys,json
d=json.load(sys.stdin); s=d['summary']
print('工具 %d 个，用过 %d，纯成本 %d' % (s['total'], s['usedEver'], s['idle']))
for r in d['rows'][:30]:
    print('%s %-42s 声明 %d 次 用了 %d 次' % ('[闲置]' if r.get('idle') else '      ', r['name'], r['declared'], r['used']))"
```

`idle=true` 就是**声明过但从没被调用**的工具 —— 每轮都在付 token，考虑在客户端关掉。

**按分组砍 MCP 最有效**（实测一个 GitHub MCP 的 46 个工具占 13637 token，工具总量 32%）：

```bash
python3 - <<'EOF'
import json
from collections import Counter
d=json.load(open('/data/local/tmp/allin-last-request.json'))
g=Counter(); c=Counter()
for t in d.get('tools') or []:
    n=(t.get('function') or {}).get('name','?')
    s=json.dumps(t,ensure_ascii=False,separators=(',',':'))
    cjk=sum(1 for ch in s if ord(ch)>=0x2E80); est=cjk+(len(s)-cjk)//4
    k='MCP:'+n.split('_')[1] if n.startswith('mcp_') else '内置'
    g[k]+=est; c[k]+=1
for k,v in g.most_common(): print('%-16s %3d 个 %6d token'%(k,c[k],v))
EOF
```

**重要：不要试图「少发工具」**

HTTP 每次请求都是独立完整报文，上游不记得上次发了什么。
不发工具 = 模型真的不会用（不是「省钱」，是「功能没了」）。
上游 All-in 同样做不到，它也是原样透传。

省钱的正道是**让前缀稳定、命中缓存**（按约 10% 计价），
而不是不发 —— 那等于把工具功能砍掉。

---

### 3.0.10 网关过滤工具：可行但有四个副作用（重要判断）

用户提出「只保留常用工具，其余从网关过滤掉」。**概念可行，但不能自动做。**

**收益**：182 个工具只用 9 个，砍掉 173 个约省 3.5~4 万 token/轮。

**四个真实副作用**：

1. **模型会「看不见」能力**。它不知道过滤掉了什么，让它用被砍的工具时
   会直接答「我没有这个能力」，而不是提醒你「网关过滤了」。你会以为模型变笨。
2. **改变前缀 → 缓存全失效**。tools 在报文最前面，过滤后缓存全丢，
   第一轮反而是全价，得重新积累。
3. **误判造成偶发故障**。「常用工具」按历史统计，而**第一次用某工具时它就不在历史里**。
   阈值太紧就会「昨天能用今天不行」，且极难排查。
4. **影响 agent 策略**。有些 agent 靠工具列表判断环境能力，少一个就改变整体工作流。

**结论**：
- ✅ 可以做「手动白名单」—— 用户明确勾选保留哪些，看着列表勾
- ✅ 默认必须全发，不改变任何默认行为
- ❌ **不要自动按统计过滤** ——「从没调用过」≠「不需要」

**真正的省钱路径**是让前缀稳定、命中缓存（按约 10% 计价），
以及减少客户端挂载的 MCP / 插件数量。这两条都不改变工具语义。

---

### 3.0.11 保底换号会丢缓存（v1.45.0 修，实测抓到）

**最有价值的一条实测证据**（2026-11-26，用户刚有余额时抓到的）：

```
18:47:54 acct=1387356  in=548262 cached=547968 hit=99.9%
18:48:36 [RESERVE] wb-workbuddy-1387356 余额 47 低于门槛 50，解绑换号
18:48:42 acct=9d16ac33 in=548869 cached=0      hit=0.0%
```

**换号后缓存直接归零**：54.9 万 token 从「按 10% 计价」变全价，
这一单吃掉 18.25 credit —— 相当于同账号 10 次请求。

为了保住 47 积分而多花 10 倍 token，取舍完全错了。

**根因**：保底逻辑只看余额，没把「换号会丢缓存」算进去。

**修法**：
- `cache_rate.go` 跟踪每个账号最近期的缓存命中率
- 余额跌破门槛时，若命中率 ≥ 50%，继续用该账号并打日志说明
- 命中率低或没有数据时，保底按原逻辑换号

50% 的依据：命中部分成本约未命中的 1/10，相对成本 ≈ h×0.1 + (1-h)：
`h=90%` 省 81%，`h=50%` 省 45%，`h=30%` 只省 27%。

**排查命令**

```bash
# 缓存命中率（正数才有意义）
grep '\[CACHE\]' /data/adb/modules/allin/gateway.log | tail -20

# 保底换号是否在破坏缓存
grep '\[RESERVE\]' /data/adb/modules/allin/gateway.log | tail -10
```

看到 `[RESERVE] ... 但缓存命中 XX%，继续用` 就是新逻辑在起作用。

**关键认知：缓存命中 = 前缀完全一致 + 同一账号。**
换号 = 缓存全失效。所以「余额保底」和「缓存命中」天然冲突，
判断换不换号时必须把两者一起算，不能只看余额。

---

### 3.0.12 换号策略面板（v1.46.0）

**六类会换账号的判断**，每类代价不同，全部可在面板「设置」页调：

| 项 | 默认 | 说明 | 风险 |
|---|---|---|---|
| 余额保底（积分） | **10** | 剩多少分才换号 | 需权衡 |
| 缓存保护 | 开 | 命中率高时不因保底换号 | 安全 |
| 缓存保护门槛 | 0.5 | 上面的命中率阈值 | 需权衡 |
| 严格模式 | 关 | 全部低于保底时拒绝还是挑最富的 | 需权衡 |
| 出错冷却 | 开 | 出错后暂时不派活 | 需权衡 |
| 负载均衡 | 开 | 按 token 负载摊开（**会打破会话绑定**） | **影响大** |
| 最大尝试账号数 | 3 | 一个请求最多换几个号 | 需权衡 |

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/switch-policy | python3 -m json.tool
# 改：POST 同名 JSON，如 {"reserveAmount":10,"loadBalance":false}
```

**最重要的取舍**：`loadBalance` 会打破会话绑定，每切一次号就丢一次缓存。
**长会话场景应该关掉它** —— 缓存稳定比负载分摊值钱得多（实测差 10 倍）。

**余额保底从 20 下调到 10 的依据**：账号剩 47 分就触发换号，
而那次换号让 54.9 万 token 从缓存价变全价。留 10 分足够防「余额刚好不够一次请求」。

**兼容**：旧的 `creditReserveAmount` / `creditReserveStrict` 仍生效，
`SwitchPolicyOf` 会继承；新字段优先，保存时两边同步写。

---

### 3.0.13 面板折叠式布局约定（v1.46.1）

用户明确要求：**重要的放前面、默认收起、标题简洁、点一下展开**。
后续加面板功能都按这个来，别再堆一整面展开的卡片。

**用 `details/summary` 实现**（不加 JS 依赖）：

```html
<details class="fold">
  <summary>
    <span class="fold-title">工具占用</span>
    <span class="fold-badge" id="tBadge">—</span>
    <span class="fold-hint">点开看谁在空耗 token</span>
  </summary>
  <div class="fold-body">…详细内容…</div>
</details>
```

样式已在 `index.html` 的 `<style>` 里定义（`.fold` / `.fold-badge` / `.fold-body`）。

**徽标规则**：折叠状态下必须能看出「要不要点开」。
- 请求质量 → 真错误数（0 绿，>0 红）
- 工具占用 → 闲置/总数
- 换号策略 → 保底值 + 负载均衡状态（开=橙色警示）

**踩过的坑：列表截断容易被当成「没显示完」**
工具列表原来 `maxShow=60`，182 个只显示前 60，用户直接反馈「没显示完」。
现在全量渲染 + 搜索框 + 过滤器（全部/闲置/用过），默认只看闲置。

---

### 3.0.14 统计持久化 + 推送踩坑（v1.47.x）

**统计落盘**：`quality-stats.json`（与 config.json 同目录）

存累计值：错误分类、裁剪次数/省下量、请求/尝试数、工具声明与调用。
启动时读回接着累加，不再重启归零。

**踩过的坑：kill -9 会丢最后一段**

实测重启后 `requests` 从 11 掉回 7 —— 磁盘上还是 2 分钟前的旧快照。
`kill -9` 收不到信号，`ctx.Done()` 不会触发，定期落盘救不了。

三重措施：
1. `markQualityDirty` 改 debounce：变更后 **5 秒**异步写，合并一轮请求
   （用 `qualityFlushPending` 去重，避免每个统计点起一个 goroutine）
2. 定期落盘 2 分钟 → **30 秒**兜底
3. 退出前 `gateway.FlushQuality()` 强制写（对 SIGTERM 有效，kill -9 无效）

**统计受日志总开关控制**（`statsEnabled()` 复用 `LogCaptureEnabled`）：
关掉开关就彻底停采集，不区分「日志输出」和「统计累计」。
关掉后已有数据仍在，只是不再增长。

> **保留不动的**：裁剪统计与缓存命中统计仍始终采集。
> 它们不是日志，是保底/换号判断的输入 —— 关掉会让「缓存保护」失效，反而更费积分。

---

### 3.1.0 🔴 git push 超时的真实原因（2026-11-26 踩坑）

**症状**：连续 15 个提交推不上去，报 `HTTP 408` / `Empty reply from server`。

**根因**：每次 `build.sh` 都把 `allin`(8.2M) + `AllIn-Go.zip`(3.4M) 提交进仓库，
15 个提交里 30 个二进制，单次推送包体过大。

**有效解法：逐个提交推**

```bash
for C in $(git rev-list --reverse origin/main..main); do
  for try in 1 2 3 4 5; do
    timeout 300 git push origin "$C:refs/heads/main" 2>&1 | grep -qE 'main|up-to-date' && break
    sleep 10
  done
  echo "$C done"
done
```

每个提交单独一次推送，命中率高（实测 15/15 全过）。
`git config http.postBuffer 1048576000` 配合使用。

**根治建议**：把 `allin` 与 `AllIn-Go.zip` 加进 `.gitignore`，
二进制只走 Release 资产，不进 Git 历史。否则仓库会越来越难推。

**验证远端是否真的推上去了**（不要相信"本地已提交"）：

```bash
git ls-remote origin refs/heads/main
git rev-list --count origin/main..main   # 0 才算推完
```

---

### 3.0.15 选号规则全貌（v1.48.0 加面板）

**选号优先级（从高到低）**

1. **优先账号**（`PreferredAccountID`）—— 指定后只要可用就一直用它
2. **会话绑定**（sticky 且已有绑定）—— 同一对话钉一个号
3. 按 `RouteMode` 排序：余额充足性 → 策略指标 → token 负载 → 成功次数

**五种策略**

| 策略 | 行为 | 缓存友好度 |
|---|---|---|
| 优先账号 | 钉死一个号 | ★★★ 最好 |
| sticky 会话绑定 | 一对话一号 | ★★☆ 好 |
| expiry 到期优先 | 用完早到期额度 | ★☆☆ 一般 |
| balance 用量均衡 | 用完比例最低的 | ★☆☆ 一般 |
| rotate 轮询 | 每请求换号 | ☆☆☆ **最差，缓存完全用不上** |

**为什么优先账号最省**：换号会让上游前缀缓存失效，整段输入从约 10% 计价变全价。
实测同一会话 54.9 万 token，换不换号差 10 倍。

**API**

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
# 读
curl -s -H "Authorization: Bearer $K" "http://127.0.0.1:6868/api/routing-rules?provider=workbuddy"
# 写（setPreferred 区分「没传」与「传空=清除」）
curl -s -X POST -H "Authorization: Bearer $K" -H 'Content-Type: application/json' \
  -d '{"provider":"workbuddy","preferred":"wb-xxx","setPreferred":true}' \
  http://127.0.0.1:6868/api/routing-rules
```

面板入口：设置 → 选号规则（折叠卡片，徽标显示当前优先账号或策略）。

**注意**：改规则会 `ResetSessions()` 清空会话绑定。
不清的话旧绑定会把请求继续钉在原来的账号上，新规则看起来「没生效」。

---

### 3.0.16 严格模式压过缓存保护（v1.49.0 修顺序）

**踩过的坑：判断顺序反了**

原实现先判缓存保护，命中率高就直接沿用 —— 严格模式根本轮不到，
等于「开了严格模式也不生效」。用户明确要求：低于门槛就强制换号，
不管缓存命中多少。

正确顺序：

```
余额跌破门槛
  ├─ 严格模式开 → 强制换号（忽略命中率）
  └─ 严格模式关 → 命中率 >= 门槛就沿用（保缓存）
```

日志能区分是哪种规则在起作用：

```
[RESERVE] xxx 余额 5 低于门槛 10，严格模式强制换号（忽略缓存保护）
[RESERVE] xxx 余额 47 低于门槛 50，但缓存命中 99%，继续用（换号会丢缓存）
```

**新增「新会话余额门槛」`sessionMinCredits`（默认 0 = 不限制）**

新会话没有缓存可保，此时挑余额厚的号比挑负载轻的号更值 ——
会话开头绑在低余额号上，中途换号就要重建缓存。
在 `pickLeastLoaded` 里生效。

> ⚠️ 门槛设太高（如 99）会把低余额账号全部排除。
> 一旦厚号耗尽可能无号可用 —— 面板里这一项的 cons 已写明。

**改动涉及两个测试的预期**
`TestCacheKeepsAccountBelowReserve` 原本用严格模式却期待保缓存，
那是旧错误行为，已改为非严格模式；另外补了两个对应用例。

---

### 3.0.17 面板重构误删函数（v1.50.0 修，必须防）

**症状**：点「开启日志」报 `renderLogToggle is not defined`。

**根因**：重构折叠布局时删掉了函数体，但调用点还留着。
一次踩了四个：`renderLogToggle` / `loadCompress` / `renderLogSummary` / `renderLogSamples`。

**防护**：`internal/gateway/panel_test.go` 里加了静态自检
`TestPanelNoUndefinedFunctions` —— 扫面板 HTML 里所有 `xxx(` 调用，
减去 `function xxx` / `const xxx=` 定义，剩下的就是漏网的。

> ⚠️ 该测试文件**不能叫 `*_js_test.go`**：`go list` 不把它当测试文件，
> 测试会静默不跑（`[no tests to run]`）。必须命名为 `panel_test.go`。

误报白名单已包含 CSS 值（`var/calc/env/gradient/repeat/media/translateX/rgba`）
和浏览器 API（`localStorage/execCommand/prompt/Blob/hash`）。

---

### 3.0.18 压缩与裁剪必须分开（v1.50.0）

原来塞在同一张卡、共用一个「保存设置」按钮，改一个连带覆盖另一个。
现在两个独立折叠卡片、各自按钮：

| 卡片 | 按钮 id | 保存字段 |
|---|---|---|
| 工具调用摘要 | `btnCompressSave` | keepRecent / maxOutput |
| 上下文裁剪预算 | `btnTrimSave` | trimBudget |

`TestCompressAndTrimHaveSeparateButtons` 防止再次合并。
API 仍是同一个 `/api/compress/set`，靠字段区分。

---

### 3.0.19 版本显示「对不上」不是 bug（v1.50.0 加说明）

面板显示「已是最新版 (v1.34.2)」而本机跑 v1.50.0 —— 因为：
- 检查更新读 **GitHub Release**，Release 停更在 v1.34.2
- 代码早已推到 v1.50.0，只是**没打 Release**

新增 `fetchBranchVersion()` 读 `raw.githubusercontent.com/.../main/module/module.prop`，
面板同时显示两个数：

```
最新 Release：v1.34.2（可一键下载的包）
仓库代码版本：v1.50.0（已推送，但还没打 Release）
```

**要消掉这个差异，得去 GitHub 打 Release 并把 AllIn-Go.zip 传上去。**

---

### 3.0.20 排除账号不消耗积分（回答过，别再查）

被门槛排除的账号**不发任何请求**。判断只是本地读内存里的余额数字
（`st.remaining < minC`），不触达上游，不扣积分。

---

### 3.0.21 余额门槛用 ≤ 不用 <（v1.51.0）

用户原话：「一旦绑定了，就非得烧到 0 吗，到 5 级以下就直接换号呀」。

`remaining < creditFloor` 意味着余额正好 5 时不换，要等 4 才动 ——
那一分往往就是最后一次请求的额度，打完刚好报错。
改成 `<=`：到门槛就换，留一次请求的余量。

**三处判断必须同步改**（之前分散，容易漏）：

| 函数 | 作用 |
|---|---|
| `shouldSwitchAway` | 选号时是否跳过 |
| `accountBelowReserve` | 严格模式最终拦截 |
| `pickRanked` 的过滤 | 候选阶段剔除 |

漏改任意一处，都会出现「某个路径还在用枯号」。

**排查「严格模式好像不生效」的三步**

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")

# ① 确认三个门槛各自的值 —— 最常见的是填错格子
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/switch-policy

# ② 确认日志开关是开的，否则看不到判断过程
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/logs

# ③ 看实际换号记录
grep -E 'RESERVE|STICKY|PREFER' /data/local/tmp/allin-run/gateway.log | tail -20
```

**三个门槛容易搞混**：

| 配置项 | 作用范围 |
|---|---|
| 余额保底 | **换号判断**（低于它就换） |
| 新会话余额门槛 | 只在**新会话首次绑定**时检查 |
| 缓存保护门槛 | 命中率达到就不换（严格模式压过它） |

实测案例：用户把 50 填进「新会话余额门槛」，保底留 5，
以为「低于 50 就换」——实际低于 5 才换，5~50 的号照常用。
**这两个不是一回事。**

---

### 3.0.22 Token 续期与保活（v1.54.0）

**WorkBuddy 续期接口**：`POST /v2/plugin/auth/token/refresh`，
凭证放**请求头 `X-Refresh-Token`**（不是 body）。

**手动保活**

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
curl -s -X POST -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/tokens/keepalive
```

返回 成功/跳过/失败 三分类。面板「Token 保活」卡片同款能力。
与自动续期的区别：自动只在快到期时才动手，这个是「想刷就刷」。

**401 必须累计 3 次才判死**

`credits_refresh` 原来首次 401 就打 `needRelogin` —— 等于一条 401 废掉账号。
401 也可能来自瞬时故障（网络中间层、上游抖动），一刀切会误杀。
`pool.Fail` 自己会在连续 3 次后标 needRelogin，够了。

这条对齐 wb2api 的做法，它日志里明确写着
「连续 3 次 12153 session dead — 禁用」。

**refresh token 被吊销是终局**

```
{"code":12153,"msg":"...invalid_grant: refresh token revoked (http 401)"}
```

token 本身没过期（JWT 里 exp 还剩 13~320 天），是上游主动吊销。
常见触发：同账号在别处重新登录、多设备互踢。
**本地任何手段都救不回，只能重新登录。**

实测 2026-11-28：14 个账号里 3 个属此类，保活后依然 401。

**wb2api 模块可作凭据源**

`/data/adb/modules/wb2api/auths/*.json`，格式 `{account:{...}, auth:{accessToken,refreshToken}}`，
与 App 内数据库同构。它每晚 22:00 自己做 keepalive 并把新 token 写回，
所以偶尔比网关新 —— 可以拿它当「更新鲜凭据」的来源直接导入。

`/data/adb/modules/wbcheckin/accounts/` 是同一批账号的旧快照，不必重复导。

---

### 3.0.23 两条线并存的 Token 保活（v1.55.0）

**架构（不要合成一条，两者互补）**

| 线 | 频率 | 做什么 |
|---|---|---|
| 每日全量保活 | 每天 `keepaliveHours`（默认 22 点） | 把所有带 refresh 的账号续一遍，token 始终新鲜 |
| 快到期巡检 | 每 10 分钟 | 只刷「30 分钟内到期」的，兜底 |

**为什么要每日全量**：只在快到期时续，token 可能刚好在请求边界过期。
每天固定续一遍就绕开了这个窗口。对齐 wb2api 的 22:00 做法。

**幂等键必须是「年月日-小时」**

ticker 是 10 分钟一轮，一小时内会命中 6 次。
不用 slot 去重就会在 22:00~22:59 期间全量刷 6 遍。

```bash
# 改时间（留空 = 关闭）
curl -s -X POST -H "Authorization: Bearer $K" -H 'Content-Type: application/json' \
  -d '{"keepaliveHours":[22]}' http://127.0.0.1:6868/api/schedule
```

**needRelogin 的账号不该在巡检里重试**

旧逻辑：已标 needRelogin 的号即使没到刷新窗口也照样试 →
被吊销的号每 10 分钟被打一次，一天 144 次全是白打。
现在这类账号交给每日保活（一天一次），既不漏「万一恢复」，也不刷屏。

**手动保活**

```bash
curl -s -X POST -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/tokens/keepalive
# 成功 7 / 跳过 6 / 失败 3（实测 2026-11-28，14 个账号）
```

**keepaliveHours 的三个语义（容易踩）**

- 未配置（nil）→ 默认 `[22]`
- 空数组 `[]` → **关闭**每日保活（不是回落默认）
- 全越界值 → 等同关闭

面板入口：设置 → Token 保活（折叠卡片），输入框留空即关闭。

---

### 3.0.24 🔴 缓存与「账号分散」的真正关系（口径纠正，别再自相矛盾）

我曾说过「新会话都挤在 2 个账号上，缓存无法分散建立」——**这句话是错的**。
之后又说「换号会消耗大量积分」，两句话看起来打架。正确的是：

**缓存不需要「分散」，只需要「同一个会话别换号」。**

- 每个会话的 prompt 前缀各不相同，缓存是**在该会话绑定的那个账号上**建立的
- 只要会话期间不换号，缓存就能持续命中
- 换号才会丢缓存（整段从约 10% 计价变全价）

所以：

| 说法 | 对错 |
|---|---|
| 换号丢缓存，能不换就不换 | ✅ 唯一正确的核心结论 |
| 让请求分散到多个账号，能提升缓存 | ❌ 错，毫无关系 |
| 新会话集中到少数账号会导致缓存无法建立 | ❌ 错，只要不换号就成立 |

**「新会话余额门槛」真正解决的问题不是缓存**，而是：
厚号太少时，少数账号要承担所有新会话的消耗，**余额消耗过于集中**。

设太高（如 500）的实际代价是：可用账号从 10 个降到 2 个，
一旦这 2 个耗尽就无号可用。**与缓存无关。**

**排查平均尝试次数偏高时，先分清来源**：

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/quality
```

`avgAttempts > 1.5` 有三种可能，别一口咬定是 429：
1. 换号重试（候选账号额度不足，打一次就 429）
2. 11148 瞬态重发
3. 上下文重裁后重发

看 `errors` 分布：只有 `quota/ratelimit` 占大头才是额度问题；
`realErrors` 很小说明不是故障，是重试机制在计数。

---

### 3.0.25 保活会覆盖用户改动（v1.56.1 修）

**这是一个容易复现、但很难想到的覆盖 bug。**

所有 handler 都是 `Snapshot() → 改 → Save(整份 cfg)`。
保活要跑几十秒到几分钟（每账号节流 600ms × 账号数），
期间用户完全可能在面板改了保底、路由、裁剪 ——
最后一次 `Save` 会把它们全部覆盖回旧值。**用户会觉得「改了个寂寞」。**

**修法**：保活只收集凭据变化（access/refresh/expires），
落盘时用 `mergeCredentials` 合并进**最新**配置，其它字段以最新为准。

**端到端验证方法**（真机，改配置不影响线上）：

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")

# 1. 后台起保活
curl -s -X POST -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/tokens/keepalive &

# 2. 保活进行中改一个无关配置（比如保底 50 → 51）
sleep 3
curl -s -X POST -H "Authorization: Bearer $K" -H 'Content-Type: application/json' \
  -d '{"reserveAmount":51}' http://127.0.0.1:6868/api/switch-policy

# 3. 保活跑完后再读，必须仍是 51
curl -s -H "Authorization: Bearer $K" http://127.0.0.1:6868/api/switch-policy
```

实测 2026-11-28：改成 51 后保活结束仍是 51，未被覆盖。

**通用教训**：任何「先读整份配置、耗时操作、再整份存回」的路径
都有这个覆盖风险。新增类似逻辑时，优先做「只合并自己改的字段」。

---

### 3.0.25b trae 4011 真因：TLS 指纹（v1.62.0，含排查弯路清单）

**症状**：trae 全部模型返回
`{code:4011, "your requests have exceeded the rate limit"}`，
上游 All In 用同一个账号却能跑。重启、换号、换 IP 都无效。

**真因：TLS ClientHello 指纹白名单。** 三个条件必须同时满足：

| 条件 | 说明 |
|---|---|
| **GREASE + 16 个 cipher** | 上游是 Android 系统 TLS 栈；OpenSSL/Go 默认 15 个无 GREASE，被判死 |
| **model_name** | 请求体要 `"model_name":"qwen3.8-flash__dev"`（Trae 模型目录 modelMeta[].modelName） |
| **User-Agent + 固定 Content-Length** | 不能发 `Go-http-client/1.1`，不能用 chunked（BuildRequest 没设 ContentLength 就会 chunked） |

**修法**：`internal/provider/trae/fingerprint.go` 用
`github.com/refraction-networking/utls` 起独立 Transport，
按 Chrome-120 → Android-11 → Chrome-106 顺序尝试；
CA 用 provider 内嵌 bundle（`trae.SetRootCertPool`），
静态二进制在 Android 找不到系统根证书。

**已实测证伪的弯路（别再走）：**

- 补 `x-uid`（JWT 里 `data.id`）→ 仍 4011
- IPv4 / IPv6 / 指定节点 IP → 都一样
- 5 个 function 全试（chat_v3 / solo_work_lite / solo_agent / solo_agent_lite / solo_coder）→ 都一样
- HTTP/2 vs HTTP/1.1 → 一样
- system prompt 注入（发纯净无 system 请求）→ 照样 4011
- 网络策略 proxy（上游是 default 直连）
- 换账号（同 uid 同 token md5 完全相同）

**其他供应商要不要也套 utls？** 实测不需要。
workbuddy / raccoon 走标准 TLS 就能通，指纹白名单是 trae 独有。
套了只增加握手开销和 CA 风险。

**抓包定位法**（复现这套排查的关键）：
`tcpdump -i any -s 0 -n 'tcp port 443' -w x.pcap` 抓 ClientHello，
比对 cipher 数量与有无 GREASE（0x4a4a）。上游有、自己没有 → 就是指纹问题。

---

### 3.0.25c 401 要分真假：假限流不能冻结账号（v1.63.0）

**症状**：小浣熊很快进入冷却。

**实测复现**（旧实现）：第 1 次 401 → 冷却 30 分钟；
第 2 次 60 分钟；第 3 次 7 天 + 标记需重登。

小浣熊是 cookie 换 JWT、**没有 refresh**，冻住就得重新登录。

**根因**：并非所有 401 都是凭据失效。trae 就把「客户端指纹不对」
说成 rate limit（状态码给 401/200）。这类假 401 冻半小时纯属误伤。

**修法两层**：
1. `coolAuth` 30 分钟 → 2 分钟（真失效仍会在 3 次内升到 7 天）
2. 新增 `authFailureIsActuallyRateLimit`：401/403 响应体里若明确写
   rate limit / too many requests / 频率 / 请求过于频繁，
   且**没有**同时出现鉴权失败措辞（not able to authenticate /
   invalid token / unauthorized / 登录已失效），按限流冷却，
   且不参与「连续 3 次判死」计数。

实测四种组合：真失效→7天、假限流→6分钟、限流含鉴权失败→7天、
中文「请求过于频繁」→6分钟。

---

### 3.0.25d 提示词模式五档 + 切换不丢正文（v1.64–v1.66）

| mode | 行为 | 需要正文 |
|---|---|---|
| passthrough | 原样转发 | 否 |
| inject | 前置注入自己的提示词 | **是** |
| replace | 丢掉客户端的，只用自己的 | **是** |
| **scrub** | 保留客户端的，只剥掉身份痕迹 | 否 |
| **inject+scrub** | 先剥身份，再前置注入自己的 | **是** |

**scrub 剥什么**（修 dshgo / dshmobile 被上游拒）：
- 身份声明行：`You are an AI agent powered by DeepSeek Harness` 等
- 产品标记段：`<dsh-file-reference>`、`<dsh-harness-dev-context>`、
  `# dsh-file-reference` 小标题到下一个标题之间
- `DeepSeek Harness Web GUI` 说明行

**只动 system / developer，用户消息一个字不改**（用户可能在讨论这些词）。
支持 OpenAI 和 Anthropic 两种形态。无痕迹时原样返回。

**为什么剥而不是改中性词**：风控按关键词匹配，换词特征还在。
要么整段去掉，要么插 U+200B 打散。剥行语义损失最小。

**inject+scrub 顺序不能反**：先 scrub 再 inject。
反了的话 scrub 会把自己的提示词也过一遍，客户端身份行还留在后面。

**Go regexp 不支持前瞻**：`# 标题到下一个标题` 那段用按行扫描的
状态机 `stripTaggedHeadings` 实现，不是正则。

**切换模式曾丢正文（v1.66 修）**：`/api/prompt` 原来整个替换 cfg.Prompt，
从 inject 切到 scrub（不带 inline）时正文被清空，再切回来人设就没了。
现在 `prompt.MergeConfig` 只覆盖非空字段，没传的保留。

---

### 3.0.25e 构建产物不要进仓库（v1.67 修，git push 408 根治）

`module/bin/allin`（10M）+ `AllIn-Go.zip`（4.1M）每次提交都入库，
累计后 `git push` 必报 **HTTP 408**。

已加 `.gitignore` 并 `git rm --cached` 解除跟踪。
**二进制只走 GitHub Release 资产**，源码仓库保持纯文本。

同理 `internal/gateway/quality-stats.json` 这类运行时统计也会被改动，
提交前留意别把它带进去（不是致命的，但会让 diff 变脏）。

---

### 3.0.26 严格模式：统一准入，放最上面，无兜底（v1.67.0）

用户明确要求：「严格模式就应该控制所有，放最上面，只要开了严格模式，
不符合要求全部排除，没有兜底。」

**旧实现的三个漏洞（都能复现「开了严格模式还能烧到 0」）：**

1. 判据散落三处各判各的：pickRanked 只看保底、pickLeastLoaded 只看
   sessionMinCredits、accountUsable 又一套
2. **fallback 兜底绕过 sessionMinCredits**：pickLeastLoaded 尾部直接
   `return fallback`，余额 300（高于保底 250、低于会话门槛 500）的号照样被派
3. pickRanked 的非严格判断漏了 reserveActive()

**修法：`(*Pool).strictAdmit` 是唯一判据，三条路径全过它，无兜底。**

判定顺序（命中即拒）：
  1. 余额未知且供应商支持查余额 → 拒（trae 这类不支持查余额的放行）
  2. 余额 ≤ 保底值 → 拒
  3. 余额 < sessionMinCredits → 拒

**日志**：每次排除打 `[STRICT]`，带账号、余额、保底值、会话门槛。
排查时直接 `grep '\[STRICT\]'`，一眼看出每个号被拒的理由。

**被拦下不消耗积分**：选号在内存完成，`acct == nil` 直接 break，
不发上游请求。真机实测 13 个账号全被拒、返回 502，零积分消耗。

**三档门槛的关系（排查必看）：**

| 配置 | 判据 | 来源 |
|---|---|---|
| sessionMinCredits | `余额 < 值` 即拒 | switchPolicy.sessionMinCredits |
| creditReserveAmount | `余额 ≤ 值` 即拒 | switchPolicy.reserveAmount（server.creditReserveAmount 同步） |
| 未知余额 | 拒（支持查余额的） | creditsSupported 标记 |

sessionMinCredits 通常最高（如 500），是隐形天花板。
**面板改保底时记得同步看 sessionMinCredits**，它比保底高时先触发。

---

### 3.1 版本号没进包（最严重，犯过多次）

### 3.1 版本号没进包（最严重，犯过多次）

**症状**：点「立即更新」提示成功，重启后版本没变。
**根因**：`module.prop` 没改 → `build.sh` 注入旧版本号 → 包里就是旧版。
**排查**：`unzip -p AllIn-Go.zip bin/allin | strings | grep -oE 'v[0-9.]+-go'`
**修法**：见 §1 铁律。

### 3.2 在线更新 permission denied

**症状**：`open /data/user/0/io.github.mangi.eta/cache/allin-update.zip: permission denied`
**根因**：两层——`os.TempDir()` 读 `TMPDIR`，指向 Eta 私有缓存；即使下载成功，网关也写不了 root 所有的 `/data/adb/modules/allin`。
**修法**：
- `updateTempDir()` 逐个探测可写目录（运行目录 → 模块 tmp → `/data/local/tmp` → `/tmp`）
- 改成**交接式**：网关只放到 `allin-run/stage`，`service.sh` 以 root 应用
- **不要直接覆盖正在执行的 `service.sh`**，写成 `.pending` 下次启动替换

### 3.3 渠道拦截 11128（unapproved channel）

**症状**：`{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`
**根因**：**网关没发官方客户端指纹头**。上游据此判定非官方客户端。
**修法**：`workbuddy/tasks.go` 的 `setHeaders` 补齐：

```
X-Product: SaaS          X-IDE-Type/Name: WorkBuddy
X-IDE-Version: 5.9.3     X-Agent-Intent: craft
X-Agent-Purpose: conversation   X-Agent-Type: main
X-Agent-Runtime: local-agent    X-Auth-Refresh-Source: workbuddy
X-Stainless-Lang: js     X-Stainless-Package-Version: 6.25.0
X-Stainless-OS: Linux    X-Stainless-Arch: arm64
X-Stainless-Runtime: node   X-Stainless-Runtime-Version: v22.21.1
X-Stainless-Retry-Count: 0  X-Stainless-Timeout: 1200
```

UA 里的版本号也必须对齐（曾用 5.5.4，App 已是 5.9.3）。

**教训**：我最初判断“11128 是内容触发的硬拒绝、无法绕过”——**错的**。用户反馈“App 版能用”才逼出正确答案。**主观归因前先读上游源码。**

### 3.4 thinking 签名失效（11159 / 11133）

**症状**：`thinking_signature_invalid` / `{"internal_code":"11159"}`
**根因**：上游对 assistant 历史里的 thinking 块做签名校验，别处签发的一律不认。
**修法**：`workbuddy/signature.go`，去掉 thinking 块重发一次：
- 只对 **4xx** 生效（5xx 去掉了也没用）
- 只删 `thinking`，保留 text / tool_calls / tool 结果 / `redacted_thinking`
- 删空补一个空 text 块
- 本来没 thinking 就返回 nil，**不重发同样请求**
- **判断要放在 `RetryForbidden` 之前**（这类也带 `retry:false`，但它是“换请求体能过”）

### 3.5 WorkBuddy 无法自动续期（账号集体失效）

**症状**：一批号突然 401，token 没过期（JWT exp 还很远）。
**根因**：**登录时把 refresh token 丢了**——`PollLogin` 只提取 access，`LoginAccount.Refresh` 从没赋值；`refreshWorkBuddy` 直接 `return errSkipRefresh`。
**修法**：
- `PollLogin` 解析并保存 `refreshToken` / `refresh_token`
- 从 JWT 的 `exp` 解到期时间
- 实现续期：`POST /v2/plugin/auth/token/refresh`，**凭证放在请求头 `X-Refresh-Token`，不是 body**
- 支持上游轮换 refresh

**排查要点**：`/v2/plugin/auth/refresh` 等路径全是 404 —— 真实路径带 `/token/`，看 `WorkBuddyAuth.java:98`。

### 3.6 tool_choice="auto" 被误删（模型“变笨”）

**症状**：模型该调工具时不调，新开会话也一样。
**根因**：`normalizeToolChoice` 的字符串分支只有 `case "none"`，`"auto"` 落进 `default` 被当未知值删掉。
**修法**：`auto` / `required` 原样保留；具体工具名转成 `{"type":"function",...}`。

### 3.7 tool 配对断裂（11148）

**症状**：`tool calls and tool results do not match`
**根因**：裁剪/压缩把 `assistant(tool_calls)` 与 `tool` 结果切开了。
**修法**：
- 按「工具组」整组处理，绝不拆开
- 压缩/裁剪后必须跑 `sanitizeToolPairs` 做最终校验
- 最近 N 组永远保留原文

### 3.8 上下文裁剪过度 / 不足

**症状 A**：裁剪后仍 400（估算偏低）。
**症状 B**：明明没超却被裁，模型忘事。
**修法**：
- token 估算改成**中日韩 1 字符 1 token、其余 4 字符 1 token**（上游 `ContextGuard.estimateTokens` 口径）。旧的统一 `char/2` 让中文低估一半、英文高估一倍。
- 阈值 950k（上游硬上限 1048576，留 10% 余量）
- **强制保留**最新 user 消息与含图片消息
- 三级渐进：先截断最长的可截断消息（最多 30 轮），再丢整条

### 3.9 积分消耗大

**根因 A**：没注入 `prompt_cache_key` → 缓存命中率低。
**修法**：`workbuddy/cache_key.go`，key 格式 `allin-<uid前8位>-<会话哈希>`，**账号隔离是硬要求**（否则会命中别人的缓存）。

实测缓存命中 70% → 81%。

**根因 B**：agent 类客户端平均每次带 11 万 token 上下文，输入是输出的 340 倍——这是使用方式的固有成本，不是网关 bug。建议用户定期开新会话、减少工具数量。

### 3.10 自动任务开关不生效

**根因**：`service.sh` 读顶层 `autoCheckin`，实际配置在 `schedule.autoCheckin`，永远读不到 → 默认 true。
**修法**：从 `schedule` 读 `autoCheckin` 与 `checkinHours`。

### 3.11 busybox 找不到，网关起不来

**症状**：`setsid: can't execute 'busybox': No such file or directory`
**根因**：`service.sh` 硬编码 `busybox`，不同 root 方案路径不同。
**修法**：`find_busybox()` 按序探测 `/data/adb/magisk`、`/data/adb/ksu/bin`、`/data/adb/ap/bin`、`/system/xbin`、`/system/bin`，最后回退 PATH。找不到就降级 root 启动 + 告警。

同时给 `setsid` / `md5sum` / `getprop` 都加缺失兜底。

### 3.12 流式取消不生效 + goroutine 泄漏

**根因**：`ctx, cancel := context.WithCancel(...)` 然后 `_ = ctx` 把 ctx 丢了，取消的是个没人用的 ctx。
**修法**：cancel 必须派生自客户端 ctx。`flushCopy` 改用固定 channel + quitCh。

### 3.13 小浣熊登录「授权链接无效」

**根因有两层**：
1. **appname 必须是「办公小浣熊客户端」**——授权页**标题**显示「商汤小浣熊客户端」，但**参数值**要用「办公」，两者不是一回事。我曾按页面标题改，改错了。
2. 上游的 `state` 只认官方客户端签发的，**外部拼接的一律无效**。实测登录后打开仍是无效。

**结论：授权码流程走不通。** 正确路径是：

- **粘贴 Cookie / Token 建账号**：整段 cookie 自动提取 `xhx_token`
- 格式：`{"providerId":"raccoon","id":"...","access":"<JWT>","refresh":"","uid":"..."}`
- Cookie 形态账号标记 `Desktop=true`，无续期能力

**另**：`raccoon` 原本不支持模型目录同步（`syncProviderModels` 只认 openai/workbuddy），已补。

---

### 3.14 上游移植轮新踩的坑（2026-11-29，都是自己写出来的）

**① 业务分支提前 return 吞掉 code**

`ChatToolCompletion` 的 business 分支在提取错误码之前就 `return`，导致 `code` 恒为空。
**铁律：code 提取必须放在所有分支判断之前。**

```go
// 错误写法
if business { return &Info{Kind: CatUnknownExecution} }  // code 还是空
// 正确写法
code := extractCode(body)   // 先提取
if business { return &Info{Kind: CatUnknownExecution, Code: code} }
```

**② 前缀只剥一轮导致归一失败**

`canonicalProvider` 剥 `plugin:` / `@magpie-community/` / `opencode-` 必须**循环剥**：

```go
for {
    before := p
    p = strings.TrimPrefix(p, "plugin:")
    p = strings.TrimPrefix(p, "@magpie-community/")
    p = strings.TrimPrefix(p, "opencode-")
    if p == before { break }
}
```

不循环的话 `@magpie-community/plugin:minimax-auth` 剥完还剩 `plugin:`，归一返回空。

**③ 「只生效一次」不能复用 frozen 标记**

`CallEvidence.Shape` 需要独立的 `shaped bool`。复用 `frozen` 会让第一次调用后
后续判断全错（因为 `frozen` 只在 `Freeze()` 时才置位）。

**④ 新函数与包内已有函数撞车**

新写 `stringField` / `randomUUID` / `itoa64` 时，包里往往已经有了同名助手。
**改前先查**：

```bash
grep -rn "func 目标名" internal/provider/目标包/
```

撞了会 `redeclared in this block` 编译失败，删掉自己那份、复用已有的即可。


## 4. 核心机制

### 4.1 账号选路

四种策略（`provider.RouteMode`）：`sticky`（默认，会话绑定）/ `rotate` / `balance` / `expiry`。

会话指纹 = 第一条 user 消息的哈希，不依赖客户端配合。绑定在余额不足/冷却/30 分钟无活动时解除。

**切号保底**（`v1.32+`）：
- `creditReserve` 开关 + `creditReserveAmount`（默认 20）
- `creditReserveStrict` 严格模式：全部低于保底就拒绝（503 并说明原因）
- 实际门槛 = `max(CreditsFloor, 保底值)`，**只抬高不降低**
- 三条路径都生效：`pickLeastLoaded` / `pickRanked` / `accountUsable`
- **没有积分快照的账号不受影响**（判断不了就不该拦）

### 4.2 请求改写管线（WorkBuddy）

顺序很重要：

```
Prepare(工具名规范化 / tool_choice / reasoning_effort)
  → 历史压缩（按工具组）
  → 上下文裁剪（三级渐进）
  → ForceStream（上游只吃流式）
  → [发请求前] 注入 prompt_cache_key
  → [失败后] thinking 签名恢复 / 上下文重裁 / 遵守 retry:false
```

### 4.3 错误处理优先级

判断顺序不能乱：

```
1. thinking 签名失效（11159/11133）→ 去 thinking 重发
2. retry:false → 立即停止（但 1 优先）
3. 渠道拦截 11128 → 立即失败 + 可读提示
4. 上下文过大 → 缩小预算重裁
```

### 4.4 面板结构（6 页）

| 页 | 卡片 |
|---|---|
| 总览 | 连接信息 / 口令 / 运行状态 / WB 任务 / WB 积分 / 手动执行 / 思考强度 / 可用模型 |
| 供应商 | 供应商列表 |
| 账号 | 账号列表 / 账号体检 / 池健康 / 批量导入导出 / 登录流程（含手动添加、粘贴 Token-Cookie） |
| 用量 | 积分消耗（含统计开关）/ 切号保底（含严格模式）/ 请求计数 |
| 日志 | 日志开关 / 首字延迟 / 最近请求 |
| 设置 | 版本更新 / 基本信息 / 历史压缩 / 提示词 / API Key / 口令 / 监听地址 |

**布局原则**：先看状态（体检）再做操作（登录）；配置项归设置页；ID 不能重复（曾出现 `btnUsageRefresh` 在两页重复、事件绑定两次）。

---

## 5. 下次改这个项目时怎么做

### 5.1 开工顺序

1. **读本文档**（尤其 §3 踩坑清单）
2. `git log --oneline -20` 看最近改动
3. 改 Go 代码：先 `grep` 现有实现，**不要凭记忆写**
4. 涉及上游协议：**去 `/tmp/allin-upstream` 读 Java 源码**，别猜

### 5.2 改代码的规矩

- **最小改动**，不顺手重构
- **改完必须 `go build ./...` + `go test ./...`**
- 新增逻辑**必须配单测**，覆盖边界（空值、全部低于阈值、配对完整性）
- 改共享函数前先 `grep` 谁在调用
- 前端改完用 `node --check` 验 JS 语法

### 5.3 排查方法论（这几条是血泪）

1. **主观归因前先做对照实验**。我曾把 11128 判成“内容触发无法绕过”，实际是指纹缺失。
2. **用户说“别的工具能用”时，立刻去读那个工具的源码**，差异就在里面。
3. **日志要留证**。4xx 响应体必须打进日志（`[UPSTREAM-BODY]`），否则只能猜。
4. **区分“缓存/旧数据”与“真实状态”**。billing 接口能查不代表 chat 可用，要用真实链路验证。
5. **别信估算，要实测**。token 估算、内存占用、缓存命中率，全部取真实数字。

### 5.4 常见验证命令

```bash
# 账号体检
curl -s -X POST -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
  -d '{}' http://127.0.0.1:6868/api/accounts/probe

# 真实调用
curl -s -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
  -d '{"model":"workbuddy/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"max_tokens":5,"stream":true}' \
  http://127.0.0.1:6868/v1/chat/completions

# 看缓存命中与 credit
curl -s ... | python3 -c "import sys,json
for line in sys.stdin:
    if 'prompt_cache_hit_tokens' in line:
        u=json.loads(line.replace('data: ','').strip())['usage']
        print('hit',u.get('prompt_cache_hit_tokens'),'/',u.get('prompt_tokens')); break"
```

### 5.5 不要做的事

- ❌ 用正则改 `module.prop` 的版本号（匹配不上会静默失败）
- ❌ 在网关进程里直接写 `/data/adb/modules/allin`（uid 2000 写不了）
- ❌ 覆盖正在执行的 `service.sh`
- ❌ 假设“上游返回 200 就等于链路可用”（billing ≠ chat）
- ❌ 把 `retry:false` 当成“绝对不能重发”（thinking 签名场景要重发，但换了请求体）
- ❌ 往 Release 说明里写“参考了某某项目源码”
- ❌ 凭猜测改上游协议参数（先读源码或实测）

---

## 6. 功能演进速查

| 版本 | 要点 |
|---|---|
| v1.20 | 日志面板 |
| v1.21 | tool_choice 修复、裁剪保留开头锚点 |
| v1.22 | 会话绑定 + 四种路由策略 |
| v1.23 | 遵守 retry:false、自动任务开关、流式取消、goroutine 泄漏 |
| v1.24 | `prompt_cache_key`（命中 70%→81%） |
| v1.25 | 历史压缩（按工具组，面板可开关） |
| v1.26 | token 估算修正、保护最新消息与图片、三级裁剪、输出封顶 |
| v1.27 | 小浣熊 Cookie 登录 + 模型目录同步 |
| v1.28 | 账号体检（可用/额度尽/需重登） |
| v1.29 | WorkBuddy 自动续期、重新登录、在线更新修复 |
| v1.30 | 积分消耗统计（余额差推算）、面板布局重排 |
| v1.31 | **官方客户端指纹 + thinking 签名恢复**（修复被渠道拦截） |
| v1.32 | 切号保底 + 严格模式；版本号修复 |
| **v1.77** | 响应体/SSE 有界读取、出站限流、分层失败诊断 |
| **v1.78** | 签到阶段证据链、一次性 refresh 判定、对话谱系、账号代际、工具调用校验 |
| **v1.79** | 入站内存预算、各家拒答策略（WorkBuddy/ZCode/Loomy/Qoder）、文本隐私脱敏 |
| **v1.80** | 备份原子写、配置校验、自定义模型别名 |
| **v1.81** | Codex 强制 HTTP/1.1（h2 会被 reset） |
| **v1.82** | WorkBuddy 窗口限流精确冷却（解析「将在 ... 恢复」） |
| **v1.83** | Retry-After 解析 + 只对显式拒绝重试 |
| **v1.84** | Cline 失败分类（403 不等于登录失效） |
| **v1.85** | Qoder 失败分类（队列码优先于所有 code） |
| **v1.86** | Raccoon 响应侧（模型名回显 + 登录状态走头） |
| **v1.87** | 端点匿名探测、账号判重、用量多视图 |
| **v1.88** | 限流可见化、严格 JSON 校验（拒绝重复键）、会话标识提取 |
| **v1.89** | token 刷新并发协调、缓存用量归一 |
| **v1.90** | Qoder 历史修复、Responses 协议校验 |
| **v1.91** | Qoder 辅助函数（sessionIdFor/textOf/sanitizeReason） |
| **v1.92** | 跨协议图片校验（只扫描不解码） |
| **v1.93** | 会话亲和性（并发首请求协调） |
| **v1.94** | 请求诊断证据快照 |
| **v1.95** | 7 家计费倍率解析 |
| **v1.96** | 自定义供应商校验（防路径穿越/header 注入） |
| **v1.97** | 配置脱敏（HMAC 引用绑定路径） |
| **v1.98** | Qoder 历史校验、输出上限计算、智谱信封 |
| **v1.99** | Qoder 目录下线记录、请求超时预算 |
| **v1.100** | 上游失败分类（被拒绝 vs 结果未知）、流式工具完整性 |
| **v1.101** | WorkBuddy 成长输入计算、Loomy 老 DeepSeek 图片兼容 |
| **v1.102** | ZCode ToolSearch 撞名改名 |
| **v1.103** | ZCode 模型能力解析、用量总计 |
| **v1.104** | 思考截断的客户端提示 |
| **v1.105** | 供应商 ID 别名归一（plugin:/@magpie-community/-auth/#slot） |
| **v1.106** | 原生通道判定（requiresNative，宁可保守） |

## 7. 🔴 上游全量移植工程（2026-11-29 完成，198 文件全部细读）

### 7.1 结论先行

上游 `xunianooo/All-in` HEAD `71de75d`（1.2.160-test）**198 个 Java 文件已全部逐个读完**：

- **移植 101 个**
- **判定不移植 97 个**（全部附理由）

完整对照表在仓库根 `UPSTREAM_DIFF.md`，改这个项目前先看它。

### ⚠️ 2026-11-30 补记：这一轮 30 个版本全漏了 Release

v1.77.0 → v1.106.0 共 30 个版本，我**只 push 了代码，一次 Release 都没打**。
结果面板显示「当前 v1.106.0-go / 最新发布 v1.67.0」，看起来像版本对不上。

**根因**：把「推送」当成了发版完成的标志。**推送 ≠ 发版**。
面板的「最新发布版」读的是 GitHub Release 的 `tag_name`，不是分支 HEAD。

**以后每轮收尾必须检查这 5 项**（少一项都算没做完）：

```bash
cd /workspace/allin-go

# ① 代码已推
git log origin/main..HEAD --oneline      # 必须为空

# ② 三处版本一致
strings allin | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+-go' | head -1
unzip -p AllIn-Go.zip module.prop | grep '^version='
grep '^version=' module/module.prop

# ③ tag 已建并推
git tag -a vX.Y.Z -m "..." && git push origin vX.Y.Z

# ④ Release 已建（tag_name 必须是新版本号）
curl -s https://api.github.com/repos/Bxdj99/allin-go/releases/latest \
  | python3 -c "import json,sys; print(json.load(sys.stdin)['tag_name'])"

# ⑤ 资产已上传（大小要对不对）
curl -s https://api.github.com/repos/Bxdj99/allin-go/releases/latest \
  | python3 -c "import json,sys; [print(a['name'],a['size']) for a in json.load(sys.stdin)['assets']]"
```

**验收判据**：`/api/update/check` 返回的 `current` 与 `latest` 去掉 `-go` 后缀后必须相等。
不等就是 Release 没打。

**建 Release 的坑**：

- dash 不支持 `${TOKEN:0:8}` 这种子串语法，会报 `Bad substitution`
- 用 Python + urllib 走 GitHub API，别用 curl 拼 JSON（引号地狱）
- token 在 `~/.git-credentials`，用 `grep -oE 'gh[pousr]_[A-Za-z0-9]+'` 提取
- 资产上传走 `uploads.github.com`，不是 `api.github.com`

**每个模块的实现细节在 `references/upstream-port-2026-11-29.md`（40 章，829 行）**，
按需查阅，不要凭印象改：

```
§1  签到阶段证据链          §21 输出上限计算
§2  一次性 refresh 判定      §22 智谱拒答信封
§3  对话谱系识别            §23 Qoder 三个关键细节（分类顺序/下线记录/历史修复）
§4  账号代际                §24 缓存计数归一
§5  账号判重                §25 计费倍率解析
§6  Token 刷新并发协调       §26 诊断证据快照
§7  会话亲和性              §27 自定义供应商校验
§8  分层失败诊断            §28 模型别名系统
§9  上游失败分类            §29 供应商 ID 别名归一
§10 有界读取                §30 Responses 协议校验
§11 入站内存预算            §31 请求超时预算
§12 出站限流                §32 聊天工具调用完整性
§13 重试与耐心策略          §33 WorkBuddy 成长输入长度
§14 限流可见化              §34 Loomy 老 DeepSeek 图片兼容
§15 严格 JSON 校验          §35 ZCode ToolSearch 撞名
§16 文本隐私脱敏            §36 ZCode 模型能力解析
§17 配置脱敏与恢复          §37 模型探测端点
§18 跨协议图片校验          §38 备份文件读写
§19 原生通道判定            §39 备份配置校验
§20 思考截断提示            §40 会话标识提取
```

### 7.2 版本跨度

v1.77.0 → v1.106.0，共 **30 个版本**，全部已 push（远端 `c422dca`）。
新增 Go 源码文件 179 个 / 57,936 行，测试 143 个文件 / **1,097 项**全绿。

### 7.3 已移植的核心模块（按功能域）

**核心工具与安全**

```
CheckinEvidence          签到阶段证据链（区分查询失败 / 领取未确认）
RaccoonRefreshSend       一次性 refresh 发送阶段判定（fail-closed）
ConversationHistory      对话谱系识别（HMAC 前缀缓存 + 预占撤回）
ConversationSession      会话标识提取（9 种头，只认显式标识）
AccountGenerations       账号代际（凭据变化才推进）
AccountPoolPolicy        账号判重（uid 冲突时绝不用 email 匹配）
AccountTokenCoordinator  刷新并发协调（分段锁，实测并发只刷 1 次）
SessionAffinity          并发首请求协调（OWNER/WAIT/BOUND 状态机）
ToolContract             工具调用严格校验（只校验不改写）
FailureLayers            7 层 21 类失败诊断
UpstreamFailure          路由层失败分类（被拒绝 vs 结果未知）
BoundedResponse          响应体 8MB / SSE 单行 256KB / 全局 16MB
BoundedStrictJson        拒绝重复键（Go json 会静默接受，走私入口）
IngressBody              入站内存预算 + 请求走私防护
OutboundLimiter          五维出站限流
ProviderRetryPolicy      Retry-After 解析 + 显式拒绝才重试
CooldownFeedback         限流可见化（upstream_hint vs gateway）
CacheUsage               缓存计数归一（各家字段名不同）
ModelBillingMetadata     7 家计费倍率解析
CallEvidence             诊断证据快照（拒绝把凭据当模型名）
ConfigurationView        配置脱敏（HMAC 引用绑定路径）
CustomProvider           自定义供应商校验（防路径穿越 / header 注入）
CustomModelNames         模型别名系统
BackupFiles              原子写（临时文件→fsync→rename→fsync 父目录）
BackupConfigSchema       配置结构校验（保留遗留字段）
ImageContent             跨协议图片校验（只扫描不解码）
ProviderEndpointProbe    19 家端点匿名探测
AccountTransferCodec     供应商 ID 别名归一
```

**各家拒答/失败策略**

```
WorkBuddyRefusalPolicy   身份声明补逗号 / system 转 user
WorkBuddyQuotaCooldown   精确解析「将在 ... 恢复」
ZCodeRefusalPolicy       本地冷却闸门（3012 账号级 / HTML 边缘级）
LoomyChatRefusal         业务码 020002/100002 判过期
LoomyImagePolicy         老 DeepSeek 只认 <image_base64> 标签
QoderRefusal             模型下线 + 额度用尽才判 429
QoderFailurePolicy       队列码优先于所有 code 的分类顺序
QoderCatalog             下线记录只能提示，绝不据此拒绝
ClineFailurePolicy       403 不等于登录失效（只认整句）
RaccoonResponsePolicy    模型名回显 + 登录状态走头
ZhipuEnvelope            智谱 200 里藏拒答信封（code 1113=限流）
```

**协议桥接**

```
AnthropicBridge.repairQoderHistory    Qoder 只补 tool id
ResponsesBridge.normalize             /v1/responses 字段校验
ThinkingTruncationStream              思考吃完额度时补提示
NativeAnthropicPolicy.requiresNative  判断能否安全投影成 Chat
```

**ZCode 专项**

```
ZCodeAuth / ZCodeGift / ZCodeGiftControl
ZCodeToolSearchPolicy   ToolSearch 撞名改名（三处都要改）
ZCodeProviderConfig     读上游声明的模型能力
```


### ⚠️ 2026-11-30 重大补记：「移植」不等于「接线」（用户当场质疑后复核）

用户问「不是说全部同步上游了吗，积分功能怎么之前没有」。复核结论：**他是对的，而且问题比面板缺功能更严重。**

**当时的「101 个已移植」是按文件逐个读、逐个写代码统计的，但没有验证这些代码是否真的被请求路径调用。**
静态扫描结果（生产代码，已剔除注释）：

```
导出符号 677 个
其中生产代码零引用 174 个（26%）
整文件无人引用的源文件 37 个（同包不用 + 包外不 import）
```

**必须区分两类死代码**（不能一概说"没做"）：

| 类型 | 例子 | 实际情况 |
|---|---|---|
| 有等价实现（另写了内联版） | `sanitizeToolPairs`（trim.go 内）替代 ToolContract；`pool.go` 自己实现 sticky 替代 SessionAffinity；`server.go` 的 softRetries/backoff 替代 ProviderRetryPolicy | 功能在，只是移植的那份没用上 |
| **真的没接线（功能缺失）** | `privacy.go` 8 个导出全死；`custom_provider.go` 4 个校验函数全死；`ingress_body.go` 请求走私防护 4 个全死；`output_limit.go` 5 个全死 | **上游有、我们写了、但没生效** |

**已确认的安全缺口（不是理论风险）**：

```go
// internal/gateway/manage.go:558  —— 自定义供应商保存路径
if in.BaseURL != "" {
    p.BaseURL = in.BaseURL        // 直接赋值，没走 ValidateCustomProvider
}
```

`custom_provider.go` 里防路径穿越、防 header 注入、防 userinfo 写凭据的那套校验**一行都没被调用**。

**扫描脚本**（可复用，`/tmp/deadscan2.py` 思路）：

```bash
# 判定标准：符号在所有生产 .go（剔除注释、剔除声明行）里出现 0 次
# 注意必须先剥注释，否则文档注释里的 @see 会把死代码算成活的
```

**以后的验收口径（改这条规矩）**：
1. 说「已移植」必须附**调用点**（`file:line`），没有调用点只能说「代码已写，未接线」
2. 每轮移植后跑一次死代码扫描，零引用数量不能上涨
3. 面板功能同理：后端有路由 ≠ 面板有入口，必须两端都查

### 7.4 判定不移植的 97 个（五类）

| 类别 | 数量 | 代表文件 |
|---|---|---|
| Android 专有 | 20 | LoginActivity / MainActivity / GatewayService / AppUpdate* / LocalBridge |
| 依赖 Android 文件系统 | 12 | EncryptedConfigBackup / BackupCoordinator / PrivacyKeyStore |
| 已被其他模块等价覆盖 | 35 | QoderStream / ZCodeAnthropic / AntigravityClient / WorkBuddyNative* |
| 需不存在的依赖 | 5 | ProviderQuirks 系列（需 RSA 签名，上游无内置密钥） |
| 空实现 / 业务未涉及 | 25 | ClineRoutingPolicy（**上游只有注释无逻辑**）/ CommercialKeyPool |

### 7.5 两处 Go 版故意比上游更严格

1. **WorkBuddy 签名恢复**：上游删所有 thinking 块重发；Go 版只删「空且无签名」的，
   遇到已签名历史直接放弃 —— 删掉已签名内容会丢信息。
2. **Qoder 历史校验**：上游基础上额外校验 `tool_result` 的 content 形状。

### 7.6 本轮新踩的坑（4 个，都是自己写出来的）

1. **业务分支提前 return 吞掉 code**：`ChatToolCompletion` 的 business 分支
   在提取 code 之前就返回，导致 code 恒为空。**改法：code 提取必须在所有分支之前**。
2. **前缀只剥一轮**：`canonicalProvider` 剥 `plugin:` / `@magpie-community/` 必须**循环剥**，
   否则 `@magpie-community/plugin:minimax-auth` 归一失败。
3. **Shape 只生效一次没设标记**：`CallEvidence.Shape` 需要独立的 `shaped` bool，
   不能复用 `frozen`。
4. **重复声明**：新写的 `stringField` / `randomUUID` / `itoa64` 与包内已有函数撞车。
   **改前先 `grep -n "func 目标名" 包目录`**。

### 7.7 关键教训（写给未来的我）

**「全读」不是口号，是逐个 `grep` + `sed` 看实现。**

用户第一次问「你确定全部仔细看了吗」时，实际只读了 65/198 —— 抽查式对比，
只挑想得到的看。被点出来后补到 88，再问再补到 116，最后才 198 全读完。

**判断「这个文件值不值得移植」的正确顺序**：

1. 先看它导出了什么：`grep -nE "^\s+(public |static ).*[a-zA-Z]+\(" 文件`
2. 再看 Go 版对应包有没有等价实现：`grep -nE "^func [A-Z]" 包路径`
3. 已有且更严格 → **保留 Go 版**，不重复移植（如 signature.go）
4. 已有但不完整 → 只补缺的部分
5. 完全没有 → 完整移植

**绝不做的三件事**：

- 不因为「上游有」就硬搬（ProviderQuirks 没有可用密钥，搬了就是死代码）
- 不因为「看起来重复」就跳过（要先 diff 语义，不是 diff 文件名）
- 不在没跑通 `go test ./...` 的情况下说「完成了」

### 7.8 本轮新增文件清单（按包）

| 包 | 新增文件 |
|---|---|
| gateway | failure_layers / strict_json / ingress_body / conversation_history / conversation_session / account_generations / account_pool_policy / token_coordinator / backup_files / backup_schema / model_aliases / endpoint_probe / call_evidence / config_view / custom_provider / model_aliases / usage_stats / request_timing / output_limit / provider_canonical / token_expiry_watch |
| provider | bounded / limiter / retry_policy / refresh_send / checkin_evidence / upstream_failure / cooldown_feedback / cache_usage_normalize / billing_metadata / tool_contract / affinity |
| provider/workbuddy | refusal / quota_cooldown / growth |
| provider/zcode | refusal / zhipu_envelope / tool_search / provider_config |
| provider/qoder | failure / refusal / history / helpers / catalog / validate_history / strictjson |
| provider/loomy | refusal / image |
| provider/cline | failure |
| provider/raccoon | response_policy |
| provider/codex | transport |
| bridge | image (含 requiresNative) / thinking_truncation |

---

## 8. v1.109.0（2026-12-01）：全供应商签到 + 登录态跨页面恢复

### 8.1 自动签到只有 WorkBuddy —— 根因是没人调用

`internal/provider/checkin.go` 早就实现了 7 家（workbuddy / minimax-code / raccoon / loomy /
trae-cn / zcode / qoder_cn），`/api/checkin/run-all` 也写好了，但 **guard.sh 只调
`/api/workbuddy/tasks`**，其它 6 家永远只有手动点按钮才会跑。

修法：guard.sh 在 workbuddy tasks 之后追加一次

```sh
CKAPI="http://127.0.0.1:$PORT/api/checkin/run-all"
CKRESP=$(curl -s -m 240 -X POST "$CKAPI" -H "Authorization: Bearer $K" \
    -H 'Content-Type: application/json' -d '{}')
log "checkin run-all slot=$slot $(summarize_checkin "$CKRESP")"
```

`summarize_checkin` 用 `grep -o '"outcome":"[a-z_]*"' + sort + uniq -c`，不引入 jq 依赖。
run-all 本身会跳过「今日已签（本地记录）」，`unknown` 当天不重放，多跑几轮安全。

**实测（2026-12-01 21:07，当前代码）**：

```
2026-12-01 21:07:19 workbuddy tasks slot=20261201-21 ok acc=10 已签=10
2026-12-01 21:07:20 checkin run-all slot=20261201-21 done=12 unknown=1
```

### 8.2 「重新登录的家没有签到条目」—— /api/checkin/status 重写

旧实现把 `/api/checkin/status` 直接映射到单账号 `handleCheckin`，不带 provider/accountId 就 400。
面板只能从「额度」卡片顺带看签到，于是「不支持额度接口」或「还没登录」的家在任务页里根本不出现。

现在固定按 `provider.CheckinKinds()` 出 7 家清单，配置里没有的也列（`configured=false`），
面板显示「未登录」；登录完点「刷新签到状态」就能看到它并直接签。

新增导出（`internal/provider/checkin.go`）：
- `CheckinKindOf(kind) string`：别名 → canonical 键，`SupportsCheckin` 现在基于它
- `CheckinKinds() []string`：排序后的全部键

面板任务页新增卡片「全供应商签到」：`立即签到（全部供应商）` + `刷新签到状态`，
顶部徽标显示 `今日已签 X/Y`。登录成功回调里也会自动刷一次。

### 8.3 登录点授权链接跳浏览器，回来浮条没了

`S.poll` 是纯内存态，页面一重载（手机浏览器跳走再回来常常是新实例）就全丢，
右上角「登录中」浮条消失、flowBox 空白，但服务端 flowId 还有效。

修法：`allin.pendingLogin.v1` 存 localStorage（kind / start / deadlineAt / boxId / label）：

- 每个 `startXxxFlow` 成功后 `savePendingLogin(...)`（workbuddy / trae / copilot / 8 家两段式都加）
- 启动时 `restorePendingLogin()`：未过期就恢复浮条（文案带剩余秒数）并续轮询
- `visibilitychange` 回前台：浮条丢了就接回，还在就立刻 `pollOnce` 一次
- 登录成功 / 点「取消」时 `clearPendingLogin()`

### 8.4 pid 复用把「守护进程已死」判成「活着」（11-30 真实停摆）

11-30 现场：`run/guard.pid=9223`，`/proc/9223` 存在 → watchdog 认为 guard 活着，
实际 9223 是 `com.coloros.smartsidebar:edgepanel`。guard 与 watchdog 双双不在，
自动签到从 11-30 21:02 之后就没再跑，**13 小时无人发现**。

铁律：**判断自己的脚本是否存活，必须核对 cmdline，不能只看 `/proc/<pid>` 在不在。**

```sh
pid_is_script() {
    _pid="$1"; _name="$2"
    [ -n "$_pid" ] || return 1
    [ -r "/proc/$_pid/cmdline" ] || return 1
    tr '\0' ' ' < "/proc/$_pid/cmdline" 2>/dev/null | grep -q "$_name"
}
```

已改：`guard.sh` 单实例、`watchdog.sh` 自身单实例 + `guard_alive()`、
`boot-completed.sh` 的 `alive()`（多传一个脚本名参数）。

部署后务必用 cmdline 验收：

```bash
for f in guard watchdog; do p=$(cat /data/adb/modules/allin/run/$f.pid); \
  echo "$f: $(tr '\0' ' ' </proc/$p/cmdline)"; done
```

### 8.5 发版注意：Release 刚建好时 /api/update/check 可能仍是旧版

实测 v1.109.0 建完 Release 立刻查，接口还返回 `latest=v1.108.1`；
约 1 分钟后同一接口正确返回 `latest=v1.109.0` 且 url 带版本号。
**不是代码问题，是 GitHub/CDN 传播延迟**，别为这个去改 update.go。

---

## 9. Trae CN 整批「请求失败」：exposedModels 收窄 + 上游下架模型（2026-12-02 实测闭环）

**症状**：APP 面板里 Trae CN 91 个模型全部「请求失败」，但同样的模型在网关
`/v1/chat/completions` 能用。**这不是 TLS 指纹、也不是 4011 假限流**，别一上来怀疑那两样。

**根因①（主因，88/91）：`exposedModels` 被收窄成 11 项**

`config.json` 里 trae-cn 的 `exposedModels` 只剩 qwen 系 + sagitta + summary 等 11 个，
其余模型在解析阶段就被判「存在但没勾选暴露」，直接 400，**根本不打上游**：

```
[400 模型解析失败] model="trae-cn/xxx" err=模型 trae-cn/xxx 存在但没勾选暴露
（到面板「供应商 → Trae CN → 模型筛选」勾上并保存）
```

修法（走 API，别手改 config.json —— 手改不同步内存快照）：

```bash
K=$(python3 -c "import json;print(json.load(open('/data/local/tmp/allin-run/data/config.json'))['server']['authKey'])")
python3 - <<'PY' > /tmp/expose.json
import json
c=json.load(open('/data/local/tmp/allin-run/data/config.json'))
p=[x for x in c['providers'] if x['id']=='trae-cn'][0]
print(json.dumps({"providerId":"trae-cn","models":p['models']}, ensure_ascii=False))
PY
curl -s -X POST http://127.0.0.1:6868/api/providers/models/expose \
  -H "Authorization: Bearer $K" -H 'Content-Type: application/json' --data-binary @/tmp/expose.json
# 期望 {"ok":true,"exposedModels":null,"note":"已全选，之后同步进来的新模型会自动暴露"}
```

全选后服务端把 `exposedModels` 置 **null** = 不限制，以后目录同步进来的新模型自动可用。

**根因②：3 个上游已下架的死模型名**

`deepseek-v3` / `Doubao-Seed-1.6` / `doubao-seed-1-6` 在当前上游目录里**根本不存在**，
任何 function / model_name 组合都回 `code:4001`（HTTP 200 + SSE error 事件）。
上游原话是 `the param is invalid`；网关翻译成「Trae 不支持请求的功能」是**误导**，
查的时候别被这句带偏。

**判据：拉在线目录对比**。在线目录接口不校验 TLS 指纹，Python 直连即可：

```python
# body: {"function":"chat_v3","config_names":None,"need_prompt":False,
#        "current_config_info":None,"poly_prompt":True,"mode_type":None,"agent_type":None}
# POST https://trae-api-cn.mchost.guru/api/ide/v1/get_detail_param
# 回 config_info_list[].config_name 就是当前真实可用模型名
# 六个 function 都查一遍：chat_v3 / solo_agent / solo_agent_lite / solo_work_lite / solo_coder / chat
# （batch_get_detail_param 对免费账号只回 2001 not found，别用它）
```

不在任何目录里的模型名，从 `providers[].models` 里删掉（POST `/api/providers` 带 `{"id":"trae-cn","models":[...]}`）。

**修完实测**：DeepSeek-V4-Pro / V4-Flash / 两个 -Official / deepseek-v4.1-flash /
kimi-k2 / glm-4.6 / qwen-3.6-plus / Doubao-Seed-2.1-Turbo / step-5-preview
全部 200 正常出流（含流式 SSE `reasoning_content`）。

**剩下确实不行，属正常不是 bug**

| 模型 | 现象 | 定性 |
|---|---|---|
| `browser_use_subagent` `computer_use_subagent` `aquila` `explore_sub_agent_v2` `file_search_agent` `sagitta` | 4001 | 目录里有但是 IDE 内部子代理，不是聊天模型 |
| `kimi-k3.1-pro` 等 | `code:1005` → 429 | 账号额度/频率限制，等或换号 |
| `custom_model_deepseek_*` `custom_model_gpt-*` | 4023 / 3003 | 自定义模型占位，没填真实端点 |

**探针写法**：Go 侧必须走 `trae.DoFingerprinted`（utls 指纹 + 固定 Content-Length），
裸 curl / Python 打 chat 一律 4011 假限流；但**目录接口不校验指纹**，Python 用
`ssl._create_unverified_context()` 直连更快。

---

## 10. 同样的「整批请求失败」在别的供应商上：一次全量体检结论（2026-12-02）

用户问「其他家会不会也有这问题」。实测 7 家全过一遍，**分三类，只有第一类是真 bug**。

### 10.1 真 bug：GitHub Copilot baseUrl 多了 `/v1`（v1.112.0 修）

**症状**：10 个模型全部 `404 page not found`，且**换任何模型名都一样**。

**判据（一眼定性）**：报的是 `404 page not found`（纯文本、非 JSON），不是
`model_not_supported`。前者是**路径打错**，后者才是模型名不对。这条区分很关键，
否则会一直去换模型名。

**根因**：面板预设把 baseUrl 写成 `https://api.githubcopilot.com/v1`，
拼上 `/chat/completions` 就成了 `/v1/chat/completions`。
实测同一 token：`/chat/completions` → 200，`/v1/chat/completions` → 404。

**修法**（`internal/provider/provider.go` BuildRequest，与 WorkBuddy 同款处理）：

```go
if kind == KindCopilot {
    baseURL = strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
}
```

单测 `provider_copilot_url_test.go` 锁住四种 baseUrl 写法，并保证自建反代的
路径前缀（`https://proxy.example.com/copilot/v1`）不被误削。

**修完还要换模型名**：路径通了之后原来的 `gpt-5` / `claude-sonnet-4.5` / `o3`
等全变成 `model_not_supported`。该账号真实可用的只有：

```
gpt-4o gpt-4o-mini gpt-4.1 gpt-4.1-2025-04-14
gpt-4o-2024-05-13 gpt-4o-2024-08-06 gpt-4o-2024-11-20 gpt-4o-mini-2024-07-18
gpt-4-o-preview gpt-3.5-turbo-0613
```

（`/models` 里 43 个 chat 类型模型，逐个打 `/chat/completions` 只有这 10 个 200，
其余 claude-* / gemini-* / kimi-* / mai-code-* 全部 `model_not_supported`；
`copilot-search-a/b` 也 200 但属检索模型，别当聊天模型列。）

**注意**：`/models` 的 `model_picker_enabled` 在这个账号上**全是 false**，
拿它过滤会一个都不剩。必须靠「真打一次」定可用性。

### 10.2 上游下架 / 内部子代理：不是 bug

| 供应商 | 现象 | 定性 |
|---|---|---|
| trae-cn | `deepseek-v3` `Doubao-Seed-1.6` `doubao-seed-1-6` → 4001 | 上游目录已无此名（见 §9） |
| trae-cn | `browser_use_subagent` `computer_use_subagent` `aquila` `explore_sub_agent_v2` `file_search_agent` `sagitta` | IDE 内部子代理，不是聊天模型 |
| trae-cn | `custom_model_*` → 4023 / 3003 | 自定义模型占位，没填真实端点 |
| workbuddy | `hy4free` `hy4-preview-f` `hy4-preview-exp` `hy4preview-exp1/2` → `not_found` | 目录里挂着但账号无权限 |
| trae-cn | `kimi-k3.1-pro` → 1005 / 429 | 额度或频率限制 |

### 10.3 严格模式「所有账号余额低于保底」：配置不是 bug

`loomy` 的 `spark-x2.6`、`deepseek-v4-flash-1017`，`cline` 的唯一模型，都报：

```
所有账号的剩余积分都已低于保底值 50.0，严格模式拒绝派活
```

这是 v1.36 起的设计，改「用量」页保底值或关严格模式即可，别当故障查。

### 10.4 全量体检的脚本骨架（可复用）

网关侧并发探容易撞「网关正在处理其他大请求」的入站限流，**必须串行 + sleep**：

```python
import json, urllib.request, time
K = '<authKey>'
def probe(prov, m):
    body = json.dumps({"model": f"{prov}/{m}",
                       "messages": [{"role": "user", "content": "hi"}],
                       "max_tokens": 8}).encode()
    rq = urllib.request.Request('http://127.0.0.1:6868/v1/chat/completions',
        data=body, headers={'Authorization': 'Bearer ' + K,
                            'Content-Type': 'application/json'}, method='POST')
    try:
        with urllib.request.urlopen(rq, timeout=40) as r: t = r.read(3000).decode()
    except urllib.error.HTTPError as e: t = e.read(3000).decode()
    if '"choices"' in t: return 'OK'
    return t[:100].replace('\n', ' ')   # 原文比猜测值钱
for m in models:
    print(m, probe(prov, m)); time.sleep(0.6)
```

> **别用 `curl` 做这个**：这台机器上 `/system/bin/curl` 是坏的，
> 报 `CANNOT LINK EXECUTABLE "curl": cannot locate symbol "EVP_MD_CTX_create"`，
> 而且 `subprocess` 里它**返回空字符串而不是报错**，会把所有模型误判成失败。
> 用 Python `urllib` 或 busybox 之外的方式。

### 10.5 拉上游真实目录（各 kind 的入口）

| kind | 目录接口 | 备注 |
|---|---|---|
| trae | `POST /api/ide/v1/get_detail_param`，body 带 `function` | 六个 function 各查一遍；不校验 TLS 指纹，Python 直连即可 |
| workbuddy | 网关 `GET /api/providers/catalog?providerId=x`（dryRun） | 或故意打一个死模型，错误里带 `available_models` |
| copilot | `GET https://api.githubcopilot.com/models` | 需 `Copilot-Integration-Id: vscode-chat` 等头；**列表 ≠ 可用**，要真打 |
| 其它 | 网关 `/api/providers/catalog` | 只支持 openai / workbuddy，其余回「该 kind 暂不支持目录同步」 |

---

## 11. 🔴 探测「模型能不能用」的两个陷阱（2026-12-02 实测，踩了两次）

给一堆模型做连通性体检时，**「返回 200」不等于「这个模型能用」**。
本机两种机制会让死模型伪装成活的，两次都把我骗过去。

### 11.1 陷阱一：降级链把请求悄悄换成别的模型

`server.go` 有三层降级：同模型换号 → 同供应商换模型 → 下一个供应商（group）。
`fallback.Chain(cfg, p, realModel)` 会把该供应商的**其它模型**排进候选。

所以请求 `workbuddy/deepseek-v3-1-lkeap`（上游 500）时，网关自动换成
`glm-5.3` 并返回 200，**看起来这个死模型是活的**：

```
[UPSTREAM] 500 ... model=deepseek-v3-1-lkeap
模型降级生效: deepseek-v3-1-lkeap → glm-5.3（workbuddy/wb-xxx）
```

**判据：响应体里的 `model` 字段是实际出流模型，必须与请求的一致。**
不一致 = 被降级了，原模型不可用。

```python
ms = re.findall(r'"model"\s*:\s*"([^"]+)"', t)
real = ms[0] if ms else '?'
verdict = 'OK' if real == m else f'降级->{real}'
```

日志侧对应 `grep '模型降级生效' gateway.log`。

### 11.2 陷阱二：workbuddy 强制 SSE，`json.loads` 会崩

workbuddy 即使 `stream=false` 也回 SSE（`: heartbeat` + `data: {...}`），
`json.loads(整个响应)` 必然抛异常。若把异常当成失败，会得出「全部模型都挂了」的荒谬结论。

**必须从 SSE 帧里提字段，不能整体 parse。**

### 11.3 三类「返回 200 但其实不是它」的合法别名

workbuddy 有一批模型名是**别名**，上游会重定向到别的模型，这是设计如此，不是故障：

| 请求 | 实际出流 |
|---|---|
| `auto` | `glm-5.3-flash` |
| `hy4std` / `balanced-model` / `deep-model` | `hy4` |
| `fast-model` | `hy4-flash-free` |
| `hy4-preview-ctrl` | `hy4-preview` |

**别把这些当死名删掉。** 判断「该不该删」只看上游错误码：

| 错误码 | 含义 | 处置 |
|---|---|---|
| `11102` `service info not found` | 模型确实没接入 | **删** |
| `11158` `not allowed for user type [personal_free_user]` | 免费号不支持，付费号可以 | **留** |
| `11150` `reasoning effort not supported` | 思考档位不匹配 | 换档位可解，留 |
| `404 page not found` | **路径错**（不是模型问题） | 查 baseUrl，见 §10.1 |

### 11.4 大供应商探测要后台跑

trae-cn 88 个模型串行 + sleep 0.3 约需 6~8 分钟，超过单次 terminal 30s 上限。
用 `terminal_job` 起后台任务，或分批：

```bash
python3 /data/local/tmp/probe_prov.py trae-cn   # 每 10 个打一次进度
```

### 11.5 2026-12-02 全量清理结果（可作为下次的基线）

清理前 198 个模型，清理后 **119 个**，每个都实测过或确认是合法别名。

| 供应商 | 前 | 后 | 删的依据 |
|---|---|---|---|
| trae-cn | 88 | 42 | 4001 / 4023 / 3003 |
| workbuddy | 65 | 32 | 仅 11102（`service info not found`） |
| github-copilot | 10 | 10 | 已换成本账号真实可用的 10 个 |
| raccoon / loomy / cline / catpaw | 34 | 34 | 本来就干净 |

**trae-cn 删掉的 46 个，按错误码分三类**（都是「看起来有、实际不能当聊天用」）：

- **4001（23 个）**：`*-auto` 变体、IDE 内部子代理（`browser_use_subagent`
  `computer_use_subagent` `aquila` `explore_sub_agent_v2` `file_search_agent`
  `sagitta` `search_agent_qwen_fast*`）、`*_advisor*`、`input_optimization`、
  `kimi-k2-0905` `kimi-k3-auto` `kimi-k3.1-pro-auto` `minimax-m2-auto`
  `minimax-m2.1-auto` `glm-4.6-auto` `glm-5-turbo` `seed-code-pro-0430`
  `Doubao-Seed-*-auto`
- **4023（12 个）**：`custom_model_*`、`fast_apply*`、`summary`、`title_generation`、`qwen3-coder`
- **3003（11 个）**：其余 `custom_model_*` 占位

**workbuddy 只删 11102**，其余保留：

- 8 个 `11158 not allowed for user type [personal_free_user]`（`hy3` `gpt-6-*`
  `gemini-4-*` `kimi-k3.1-pro-highspeed`）**故意保留** —— 换成付费号就能用，
  删了就再也想不起来配。
- 6 个别名（`auto`→`glm-5.3-flash`、`hy4std`/`balanced-model`/`deep-model`→`hy4`、
  `fast-model`→`hy4-flash-free`、`hy4-preview-ctrl`→`hy4-preview`）保留。

**两个超时的**（`Doubao_1_6`、`doubao-for-auto`）单测 60s 也超时，
不是拒绝也不是不存在，按「待观察」保留。

### 11.6 清理配置的正确姿势

```bash
# 只传 models 会整体覆盖；exposedModels 会自动跟随（删掉的不会残留）
curl -s -X POST http://127.0.0.1:6868/api/providers \
  -H "Authorization: Bearer $K" -H 'Content-Type: application/json' \
  -d '{"id":"trae-cn","models":["..."]}'
```

> 删完要复查 `exposedModels` 里有没有指向已删模型的悬空项 ——
> 实测 `models` 被替换后 `exposedModels` 会变成 null（全暴露），不会留悬空。
