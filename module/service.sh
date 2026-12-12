#!/system/bin/sh
# shellcheck shell=ash
# All In（Go 版）模块启动脚本
#
# 关键设计：网关进程**不以 root 运行**。
#   - 模块目录（/data/adb/modules/allin）只有 root 能访问，用来存放权威配置与二进制
#   - 运行时把二进制和配置同步到 /data/local/tmp/allin-run，chown 给 shell(2000)
#   - 用 setuidgid 2000 启动，网关只有 shell 权限
# 这样即使网关被攻破，拿到的也只是 shell uid，拿不到 root；
# 同时它读不到 /data/adb，看不到模块与 KernelSU 的任何痕迹。
#
# 注意：模块目录里改完配置后需要重启模块（或运行一次本脚本）才会同步到运行目录。

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)

# 运行模式：
#   ensure（默认）  确保网关在线（开机 / 管理器「运行」）
#   restart         强制重启网关（面板「重启网关」用）
# 旧实现没有 restart 模式，面板重启只会走到「已在运行」分支 —— 手动重启
# 永远是空操作，待应用的变更也不会生效。
MODE=${1:-ensure}

# 单实例保护：service.sh 每次执行都会起一个常驻守护循环，
# 反复执行（或管理器重复触发）会堆出多个循环互相重启网关。
# 用 pid 文件 + 存活检查挡住。
LOCK="$MODDIR/run/service.pid"
mkdir -p "$MODDIR/run" 2>/dev/null
# 原子抢占（临时文件 + ln，目标存在即失败），避免两个 service.sh 同时
# 启动都通过检查，也避免读到写了一半的锁。
acquire_lock() {
    _tmp="$LOCK.$$"
    echo $$ > "$_tmp" 2>/dev/null || return 1
    if ln "$_tmp" "$LOCK" 2>/dev/null; then
        rm -f "$_tmp"
        return 0
    fi
    rm -f "$_tmp"
    return 1
}
if ! acquire_lock; then
    OLD=$(cat "$LOCK" 2>/dev/null)
    # pid 会复用：重启后 /proc/<旧 pid> 可能是别的进程，光看目录存在会
    # 误判「已有实例」而直接退出，导致开机不拉起网关。必须核对 cmdline。
    if [ -n "$OLD" ] && [ -r "/proc/$OLD/cmdline" ] &&
        tr '\0' ' ' < "/proc/$OLD/cmdline" 2>/dev/null | grep -q "service.sh"; then
        # 已有实例在跑，直接退出
        exit 0
    fi
    # 只有锁仍是那个死实例时才清，避免删掉别人刚抢到的锁。
    [ "$(cat "$LOCK" 2>/dev/null)" = "$OLD" ] && rm -f "$LOCK"
    acquire_lock || exit 0
fi
# 退出时只删自己写的锁，避免交错启动时删掉别人的锁
release_lock() { [ "$(cat "$LOCK" 2>/dev/null)" = "$$" ] && rm -f "$LOCK"; }
trap release_lock EXIT INT TERM
RUNDIR=/data/local/tmp/allin-run
# STAGE 是「网关 → root」的交接目录：网关往里放 zip，本脚本以 root 消费。
STAGE="$RUNDIR/stage"
MODDATA="$MODDIR/data"
# 网关写下的配置中转文件（uid 2000 可写；模块目录被 SELinux 挡住）
CFG_STAGING=/data/local/tmp/allin-config.pending
RUNDATA="$RUNDIR/data"
LOG="$MODDIR/allin.log"
GWLOG="$MODDIR/gateway.log"
RUNLOG="$RUNDIR/gateway.log"
# 自动任务哨兵：网关每次保存配置时写的单行 key=value，供下面的守护循环读取。
SCHED_STATE="$RUNDATA/schedule.state"
# 端口从配置读（首次安装会自动选一个空闲端口，避开 Magpie 等占用的 3425）
PORT=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9]*\).*/\1/p' /data/local/tmp/allin-run/data/config.json 2>/dev/null | head -1)
[ -z "$PORT" ] && PORT=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9]*\).*/\1/p' "$MODDIR/data/config.json" 2>/dev/null | head -1)
[ -z "$PORT" ] && PORT=6868
# 任务中心接口：POST 跑全套（活跃上报→签到→连登兑换→领礼包→领补偿→补签→
# 猫猫旅行→抽奖）；只读汇总在 $API_STATUS，出问题时先打它看现场。
API="http://127.0.0.1:$PORT/api/workbuddy/tasks"
API_STATUS="http://127.0.0.1:$PORT/api/workbuddy/tasks/status"
RUNAS=2000
# busybox 路径在探测函数里定，这里先占位
BUSYBOX=""

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') $*" >> "$LOG"; }

# 可信、原子的在线更新安装器（与 guard.sh 共用）。
if [ -f "$MODDIR/update.sh" ]; then
    . "$MODDIR/update.sh"
else
    apply_staged_update() { log "缺少 update.sh，拒绝自动应用在线更新"; return 1; }
    rollback_staged_update() { return 0; }
    finalize_staged_update() { return 0; }
fi

# 精确匹配监听端口：旧写法 grep ":$PORT" 会把 3425 当成 34250 的前缀，
# 导致「别的程序占了包含该数字的端口」也被判成网关已运行。
port_up() {
    ss -tln 2>/dev/null | grep -Eq "[:.]$PORT[[:space:]]" && return 0
    netstat -tln 2>/dev/null | grep -Eq "[:.]$PORT[[:space:]]" && return 0
    return 1
}

# gateway_pid 返回「精确监听本端口、且 cmdline 确实是 allin」的 PID。
# 不从端口猜所有者，也不终止未核验的进程。
gateway_pid() {
    for pid in $(ss -tlnp 2>/dev/null | grep -E "[:.]$PORT[[:space:]]" \
        | grep -oE 'pid=[0-9]+' | cut -d= -f2 | sort -u); do
        [ -r "/proc/$pid/cmdline" ] || continue
        tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | grep -q -e "$RUNDIR/allin" -e "$MODDIR/bin/allin" && {
            echo "$pid"
            return 0
        }
    done
    return 1
}

# gateway_healthy 同时校验：端口有监听、PID 身份对、健康接口回 service=allin-go。
gateway_healthy() {
    gateway_pid >/dev/null 2>&1 || return 1
    if ! command -v curl >/dev/null 2>&1; then
        return 0
    fi
    _key=$(sed -n 's/.*"authKey"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$RUNDATA/config.json" 2>/dev/null | head -1)
    [ -n "$_key" ] || return 1
    curl -s -m 3 -H "Authorization: Bearer $_key" \
        "http://127.0.0.1:$PORT/api/health" 2>/dev/null | grep -q '"service":"allin-go"'
}

prepare() {
    mkdir -p "$RUNDIR" "$RUNDATA" 2>/dev/null
    # 自检：模块里的脚本与二进制版本是否对得上。
    # 之前踩过：改了 action.sh 的端口读取逻辑但忘了复制到模块目录，
    # 结果「运行」键一直去连旧端口。
    VER_FROM_BIN=$(strings "$MODDIR/bin/allin" 2>/dev/null | grep -oE 'v[0-9]+\.[0-9]+\.[0-9]+-go' | head -1)
    VER_FROM_PROP=$(sed -n 's/^version=//p' "$MODDIR/module.prop" 2>/dev/null | tr -d ' ')
    if [ -n "$VER_FROM_BIN" ] && [ -n "$VER_FROM_PROP" ] && [ "$VER_FROM_BIN" != "$VER_FROM_PROP" ]; then
        log "警告：二进制版本($VER_FROM_BIN) 与 module.prop($VER_FROM_PROP) 不一致，可能是升级没刷全"
    fi
    if [ ! -f "$MODDIR/bin/allin" ]; then
        log "缺少二进制：$MODDIR/bin/allin"
        return 1
    fi
    # 上次在线更新留下的脚本，先落地（不能在运行中覆盖自己）
    if [ -f "$MODDIR/service.sh.pending" ]; then
        cp -f "$MODDIR/service.sh.pending" "$MODDIR/service.sh" 2>/dev/null &&
            chmod 755 "$MODDIR/service.sh" 2>/dev/null &&
            rm -f "$MODDIR/service.sh.pending" 2>/dev/null &&
            log "已应用新的 service.sh"
    fi

    # 在线更新：网关以 shell(2000) 运行，写不了 $MODDIR（root 所有）。
    # 它把更新包放到 $STAGE（shell 可写），由这里以 root 身份应用。
    apply_staged_update

    # 在线更新留下的 allin.pending → 替换正式二进制（网关不能覆盖正在运行的自己）
    if [ -f "$MODDIR/bin/allin.pending" ]; then
        log "发现待应用的更新 allin.pending"
        OLDPID=$(gateway_pid)
        [ -n "$OLDPID" ] && kill -9 "$OLDPID" 2>/dev/null && sleep 1
        mv -f "$MODDIR/bin/allin.pending" "$MODDIR/bin/allin" 2>/dev/null
        log "已应用更新"
    fi
    # 二进制有更新（md5 不同）才复制；复制前杀旧进程避免 Text file busy
    NEWMD5=$(file_sum "$MODDIR/bin/allin")
    OLDMD5=$(file_sum "$RUNDIR/allin")
    if [ "$NEWMD5" != "$OLDMD5" ]; then
        log "检测到二进制更新，同步"
        OLDPID=$(gateway_pid)
        [ -n "$OLDPID" ] && kill -9 "$OLDPID" 2>/dev/null && sleep 1
        cp -f "$MODDIR/bin/allin" "$RUNDIR/allin" 2>/dev/null
        chown "$RUNAS:$RUNAS" "$RUNDIR/allin" 2>/dev/null
    fi
    chmod 755 "$RUNDIR/allin"

    mkdir -p "$MODDATA" 2>/dev/null

    # 先应用网关写下的「待落地」配置（见 guard.sh 的 sync_back 说明）。
    # 必须在下面的「权威盘 → 运行目录」覆盖之前做，否则会用旧配置盖掉新的。
    if [ -f "$CFG_STAGING" ]; then
        if cp -f "$CFG_STAGING" "$MODDATA/config.json" 2>/dev/null; then
            chmod 600 "$MODDATA/config.json" 2>/dev/null
            rm -f "$CFG_STAGING" 2>/dev/null
            log "已应用面板写入的配置（staging → 权威盘）"
        fi
    fi

    if [ -f "$MODDATA/config.json" ] && { [ ! -f "$RUNDATA/config.json" ] || [ "$MODDATA/config.json" -nt "$RUNDATA/config.json" ]; }; then
        # 覆盖前先比一下「信息量」：权威盘明显更少就不覆盖。
        #
        # 为什么需要这道保险：文件修改时间只反映「谁最后写过」，
        # 不反映内容新旧。guard.sh 每 10 分钟才回写权威盘，这 10 分钟窗口里
        # 面板改了模型列表/账号，运行目录已经是最新的、但修改时间更早，
        # 于是这里会拿落后的权威盘反向覆盖，用户看到「模型突然只剩两个」。
        # 2026-12-03 实测踩到：Trae 重新登录同步到 94 个模型，
        # 重启一次就退回 2 个默认占位值。
        #
        # 判据用「模型总数 + 账号总数」，两者任一明显变少都拒绝覆盖。
        # 比数失败（缺 python3）就退回原行为，不阻塞启动。
        _mod_counts=$(python3 -c '
import json,sys
try:
    c=json.load(open(sys.argv[1]))
    m=a=0
    for p in c.get("providers") or []:
        m+=len(p.get("models") or [])
        a+=len(p.get("accounts") or [])
    print(m,a)
except Exception:
    print("")
' "$MODDATA/config.json" 2>/dev/null)
        _run_counts=$(python3 -c '
import json,sys
try:
    c=json.load(open(sys.argv[1]))
    m=a=0
    for p in c.get("providers") or []:
        m+=len(p.get("models") or [])
        a+=len(p.get("accounts") or [])
    print(m,a)
except Exception:
    print("")
' "$RUNDATA/config.json" 2>/dev/null)

        _skip=0
        if [ -n "$_mod_counts" ] && [ -n "$_run_counts" ]; then
            _mod_models=$(echo "$_mod_counts" | cut -d' ' -f1)
            _mod_accts=$(echo "$_mod_counts" | cut -d' ' -f2)
            _run_models=$(echo "$_run_counts" | cut -d' ' -f1)
            _run_accts=$(echo "$_run_counts" | cut -d' ' -f2)
            if [ "$_mod_models" -lt "$_run_models" ] || [ "$_mod_accts" -lt "$_run_accts" ]; then
                _skip=1
                log "权威盘更少（模型 $_mod_models/$_run_models 账号 $_mod_accts/$_run_accts），拒绝覆盖，反向回写"
                cp -f "$RUNDATA/config.json" "$MODDATA/config.json" 2>/dev/null
            fi
        fi

        if [ "$_skip" = "0" ]; then
            cp -f "$MODDATA/config.json" "$RUNDATA/config.json" 2>/dev/null
            log "配置已同步到运行目录"
        fi
    fi
    # 运行目录里没有哨兵（首次升级 / 被清掉）但模块目录有 → 补回去
    if [ ! -f "$SCHED_STATE" ] && [ -f "$MODDATA/schedule.state" ]; then
        cp -f "$MODDATA/schedule.state" "$SCHED_STATE" 2>/dev/null &&
            chown "$RUNAS:$RUNAS" "$SCHED_STATE" 2>/dev/null
    fi
    # 首次刷入时两边都没配置：网关启动时会自己生成（随机口令），
    # 启动成功后由下面的 sync_back 立刻回写到模块目录，保证「运行」键能读到。

    chown -R "$RUNAS:$RUNAS" "$RUNDIR" 2>/dev/null
    return 0
}

# 计算文件校验值。优先 md5sum，其次 busybox md5sum，都没有就退回大小+时间戳。
# 目的只是判断「二进制有没有变」，不需要密码学强度。
file_sum() {
    if [ ! -f "$1" ]; then
        echo "missing"
        return
    fi
    if command -v md5sum >/dev/null 2>&1; then
        md5sum "$1" 2>/dev/null | cut -d' ' -f1
        return
    fi
    if [ -n "$BUSYBOX" ]; then
        "$BUSYBOX" md5sum "$1" 2>/dev/null | cut -d' ' -f1
        return
    fi
    # 兜底：大小 + 修改时间
    set -- $(wc -c < "$1") $(date -r "$1" +%s 2>/dev/null || echo 0)
    echo "$1-$2"
}

# 定位 busybox。
#
# 不能直接写 `busybox`：不同 root 方案装的路径不同，PATH 里也未必有。
# 见过 Magisk / KernelSU / APatch 各自的目录，也见过系统自带 /system/bin 的。
find_busybox() {
    for c in \
        /data/adb/magisk/busybox \
        /data/adb/ksu/bin/busybox \
        /data/adb/ap/bin/busybox \
        /data/adb/modules/busybox-ndk/system/bin/busybox \
        /system/xbin/busybox \
        /system/bin/busybox \
        /vendor/bin/busybox
    do
        [ -x "$c" ] && { echo "$c"; return 0; }
    done
    # 最后退回 PATH 查找
    if command -v busybox >/dev/null 2>&1; then
        command -v busybox
        return 0
    fi
    return 1
}

# 以指定 uid 启动网关，并核验子进程真实 UID。
#
# 2026-12-10 修：找不到 busybox/setuidgid 时不再回退到 root 启动。
# 文档承诺「网关不以 root 运行」，回退等于把整个上游凭据交给 root 进程，
# 与承诺不符。缺少降权条件时拒绝启动并写明确日志。
start_as_uid() {
    uid="$1"; shift
    launcher=""
    command -v setsid >/dev/null 2>&1 && launcher="setsid"

    if [ -z "$BUSYBOX" ]; then
        log "找不到 busybox/setuidgid，拒绝以 root 启动网关（权限隔离不可用）"
        return 1
    fi
    $launcher "$BUSYBOX" setuidgid "$uid" "$@" >> "$RUNLOG" 2>&1 < /dev/null &

    # 等端口就绪后核对真实 UID：降权失败、setsid 包装错、PID 复用都要拦住。
    n=0
    pid=""
    while [ $n -lt 20 ]; do
        sleep 1
        pid=$(gateway_pid) && break
        pid=""
        n=$((n+1))
    done
    if [ -z "$pid" ]; then
        log "网关启动后 20 秒内未监听端口 $PORT"
        return 1
    fi
    real_uid=$(awk '/^Uid:/{print $2}' "/proc/$pid/status" 2>/dev/null)
    if [ "$real_uid" != "$uid" ]; then
        log "网关实际 UID=$real_uid，不是 $uid，拒绝继续（停止 pid $pid）"
        kill -9 "$pid" 2>/dev/null
        return 1
    fi
    log "网关已以 uid=$uid 启动（pid $pid）"
    return 0
}

start_gateway() {
    prepare || return 1
    log "启动网关（uid=$RUNAS）"
    start_as_uid "$RUNAS" "$RUNDIR/allin" -config "$RUNDATA/config.json" || return 1

    # 健康检查：端口、PID 身份、/api/health 三者都对才算成功。
    # 在线更新后新版本起不来时，从备份回滚并重启旧版本。
    n=0
    while [ $n -lt 20 ]; do
        gateway_healthy && {
            finalize_staged_update
            return 0
        }
        sleep 2
        n=$((n+1))
    done
    if [ -d "$STAGE/rollback" ]; then
        log "新版本未通过健康检查，回滚到更新前版本"
        rollback_staged_update
        start_as_uid "$RUNAS" "$RUNDIR/allin" -config "$RUNDATA/config.json"
    fi
    return 1
}

# 把运行目录里的配置回写到模块（保存签到记录等）
sync_back() {
    if [ -f "$RUNDATA/config.json" ]; then
        cp -f "$RUNDATA/config.json" "$MODDATA/config.json" 2>/dev/null
    fi
    # 哨兵也回写一份到模块目录，便于重启后即使运行目录被清掉也能恢复
    if [ -f "$SCHED_STATE" ]; then
        cp -f "$SCHED_STATE" "$MODDATA/schedule.state" 2>/dev/null
    fi
    if [ -s "$RUNLOG" ]; then
        tail -n 500 "$RUNLOG" >> "$GWLOG" 2>/dev/null
        : > "$RUNLOG" 2>/dev/null
    fi
}

# 从 /api/workbuddy/tasks 的返回里提炼「跑了哪些任务」的摘要。
#
# 不用 jq（很多设备没有），用 sed 粗暴提取任务名，够日志核对用。
# 输出形如：acc=11 report:ok checkin:already streak:locked ...
summarize_tasks() {
    RESP="$1"
    # 按账号统计签到结果。
    #
    # 之前把所有账号的任务状态混成一行，结果只剩最后一个账号的，
    # 7 个成功 4 个失败会显示成「全是 failed」，看着像没签到。
    # 现在分开数：新签=本次签到成功 已签=今天已签过 失败=失败
    #
    # 注意：上游返回的 JSON 带空格（"name": "report"），
    # 正则必须允许冒号后有空格，否则一条都匹配不到。
    count_status() {
        echo "$RESP" | grep -o "\"name\": *\"checkin\", *\"outcome\": *{[^}]*\"status\": *\"$1\"" 2>/dev/null | wc -l
    }
    n=$(echo "$RESP" | grep -o "\"name\": *\"checkin\"" 2>/dev/null | wc -l)
    ok=$(count_status ok)
    done_n=$(count_status already)
    fail=$(count_status failed)
    skip=$(count_status skipped)

    SUMMARY="acc=$n"
    [ "$ok" -gt 0 ] && SUMMARY="$SUMMARY 新签=$ok"
    [ "$done_n" -gt 0 ] && SUMMARY="$SUMMARY 已签=$done_n"
    [ "$fail" -gt 0 ] && SUMMARY="$SUMMARY 失败=$fail"
    [ "$skip" -gt 0 ] && SUMMARY="$SUMMARY 跳过=$skip"
    echo "$SUMMARY"
}

# 探测 busybox（找不到也不致命，会退化为 root 启动）
BUSYBOX=$(find_busybox)
if [ -n "$BUSYBOX" ]; then
    log "使用 busybox: $BUSYBOX"
else
    log "未找到 busybox，将以 root 身份启动网关"
fi

# ---- 等系统起来 ----
i=0
# getprop 也可能不存在：拿不到就别死等，直接往下走
if command -v getprop >/dev/null 2>&1; then
    while [ "$(getprop sys.boot_completed)" != "1" ] && [ $i -lt 150 ]; do
        sleep 2
        i=$((i+1))
    done
else
    log "未找到 getprop，跳过开机等待"
fi
sleep 5

if [ "$MODE" = "restart" ]; then
    log "收到重启请求，停止当前网关实例"
    OLDPID=$(gateway_pid)
    if [ -n "$OLDPID" ]; then
        kill -TERM "$OLDPID" 2>/dev/null
        n=0
        while [ $n -lt 10 ]; do
            kill -0 "$OLDPID" 2>/dev/null || break
            sleep 1
            n=$((n+1))
        done
        # 优雅退出超时再强杀（只杀已核验身份的 PID）。
        kill -0 "$OLDPID" 2>/dev/null && kill -9 "$OLDPID" 2>/dev/null
        log "旧实例已停止（pid $OLDPID）"
    else
        log "没有找到已核验身份的网关进程，直接启动"
    fi
    start_gateway
    n=0
    while [ $n -lt 20 ]; do
        gateway_healthy && { log "网关已重启 $PORT"; break; }
        sleep 2
        n=$((n+1))
    done
    [ $n -ge 20 ] && log "重启后 40 秒内未通过健康检查，看 $RUNLOG"
    gateway_healthy && sync_back
elif gateway_healthy; then
    log "网关已在运行（身份与健康检查通过）"
    sync_back
else
    start_gateway
    n=0
    while [ $n -lt 20 ]; do
        gateway_healthy && { log "网关就绪 $PORT（非 root 运行）"; break; }
        sleep 2
        n=$((n+1))
    done
    [ $n -ge 20 ] && log "40 秒内未通过健康检查，看 $RUNLOG"
    # 网关起来后立刻把生成的 config.json 回写到模块目录，
    # 否则「运行」键读不到口令（首次刷入的常见困惑）
    gateway_healthy && sync_back
fi

# ---- 常驻守护 + 每日签到 + 配置回写 ----
#
# 逻辑全部搬到了同目录的 guard.sh，原因见该文件头部注释：
# 原来这里是一个匿名后台子 shell，父脚本 exit 之后靠 init 收养，
# 没有会话保护，被系统回收时会静默消失 —— 而网关进程还在跑，
# 于是「网关看起来正常、自动签到就是不执行」。
# 线上真实发生过：守护循环消失后，第二天 9 点的签到窗口没人触发。
#
# 现在 guard.sh 独立运行、自己写 pid 文件、由 watchdog.sh 兜底重启。
if [ -f "$MODDIR/guard.sh" ]; then
    setsid sh "$MODDIR/guard.sh" > /dev/null 2>&1 < /dev/null &
else
    log "缺少 guard.sh，自动任务不会执行（请重刷模块）"
fi

# 看门狗：守护循环万一还是没了，5 分钟内把它拉回来。
if [ -f "$MODDIR/watchdog.sh" ]; then
    setsid sh "$MODDIR/watchdog.sh" > /dev/null 2>&1 < /dev/null &
fi

exit 0
