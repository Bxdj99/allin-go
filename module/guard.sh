#!/system/bin/sh
# shellcheck shell=ash
# 常驻守护循环：每分钟一轮，负责
#   1. 应用网关放下的在线更新包（$STAGE）
#   2. 端口配置变更后重启网关
#   3. 网关掉线重拉
#   4. 每 10 分钟回写配置与日志
#   5. 到点跑 WorkBuddy 全套自动任务（签到等）
#   6. 到点跑全供应商签到（/api/checkin/run-all，7 家一次跑完）
#
# 单独抽成一个脚本、而不是 service.sh 里的匿名后台子 shell，
# 是因为匿名子 shell 没有会话保护：父脚本 exit 后就靠 init 收养，
# 一旦被系统回收就静默消失，而网关进程还在 ——
# 表现就是「网关正常但自动签到不跑」。抽出来之后可以
# 独立 setsid、独立写 pid 文件、被 watchdog 独立检测与重启。

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)

RUNDIR=/data/local/tmp/allin-run
STAGE="$RUNDIR/stage"
MODDATA="$MODDIR/data"
# 网关写下的配置中转文件（uid 2000 可写；模块目录被 SELinux 挡住）
CFG_STAGING=/data/local/tmp/allin-config.pending
RUNDATA="$RUNDIR/data"
LOG="$MODDIR/allin.log"
GWLOG="$MODDIR/gateway.log"
RUNLOG="$RUNDIR/gateway.log"
SCHED_STATE="$RUNDATA/schedule.state"

PORT=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9]*\).*/\1/p' "$RUNDATA/config.json" 2>/dev/null | head -1)
[ -z "$PORT" ] && PORT=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9]*\).*/\1/p' "$MODDATA/config.json" 2>/dev/null | head -1)
[ -z "$PORT" ] && PORT=6868

API="http://127.0.0.1:$PORT/api/workbuddy/tasks"
RUNAS=2000
BUSYBOX=""
# 与 service.sh 的 find_busybox 保持同一份路径清单，避免开机能降权、
# 守护重拉却找不到 busybox 的差异。
for c in \
    /data/adb/magisk/busybox \
    /data/adb/ksu/bin/busybox \
    /data/adb/ap/bin/busybox \
    /data/adb/modules/busybox-ndk/system/bin/busybox \
    /system/xbin/busybox \
    /system/bin/busybox \
    /vendor/bin/busybox
do
    [ -x "$c" ] && { BUSYBOX="$c"; break; }
done
[ -z "$BUSYBOX" ] && command -v busybox >/dev/null 2>&1 && BUSYBOX=$(command -v busybox)

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') $*" >> "$LOG"; }

# 可信、原子的在线更新安装器（与 service.sh 共用）。
if [ -f "$MODDIR/update.sh" ]; then
    . "$MODDIR/update.sh"
else
    apply_staged_update() { log "缺少 update.sh，拒绝自动应用在线更新"; return 1; }
    rollback_staged_update() { return 0; }
    finalize_staged_update() { return 0; }
fi

# 把 /api/checkin/run-all 的返回压成一行：claimed 3 done 4 failed 1
# busybox 的 grep -o + sort + uniq -c 足够，别引入 jq 依赖。
summarize_checkin() {
    echo "$1" | grep -o '"outcome":"[a-z_]*"' 2>/dev/null \
        | sed 's/.*:"//;s/"//' | sort | uniq -c \
        | awk '{printf "%s=%s ", $2, $1}'
}

# 精确匹配监听端口：旧写法 grep ":$PORT" 会把 3425 当成 34250 的前缀。
port_up() {
    ss -tln 2>/dev/null | grep -Eq "[:.]$PORT[[:space:]]" && return 0
    netstat -tln 2>/dev/null | grep -Eq "[:.]$PORT[[:space:]]" && return 0
    return 1
}

# gateway_pid 返回「精确监听本端口、且 cmdline 确实是 allin」的 PID。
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

# 端口有监听 + PID 身份正确 + /api/health 回 service=allin-go。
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

file_sum() {
    if [ ! -f "$1" ]; then echo "missing"; return; fi
    if command -v md5sum >/dev/null 2>&1; then
        md5sum "$1" 2>/dev/null | cut -d' ' -f1; return
    fi
    if [ -n "$BUSYBOX" ]; then
        "$BUSYBOX" md5sum "$1" 2>/dev/null | cut -d' ' -f1; return
    fi
    set -- $(wc -c < "$1") $(date -r "$1" +%s 2>/dev/null || echo 0)
    echo "$1-$2"
}

# 只搬网关 stdout 日志，不动配置。
# 签到这种「跑完就要看结果」的场景单独调它，避免等 10 分钟一轮的 sync_back。
flush_runlog() {
    if [ -s "$RUNLOG" ]; then
        cat "$RUNLOG" >> "$GWLOG" 2>/dev/null
        : > "$RUNLOG" 2>/dev/null
    fi
}

sync_back() {
    # 优先搬网关写下的「待落地」文件。
    #
    # 为什么需要这个：网关以 uid 2000 运行，写不了 root:root 600 的
    # $MODDATA/config.json。所以面板每次保存时会同时在模块目录写下
    # config.json.pending（644，uid 2000 可写），由这里以 root 身份搬正。
    # 这样「面板改完 → 权威盘同步」是秒级的，不再依赖 10 分钟一轮的轮询，
    # 也就不会出现「这 10 分钟内重启就回退」。
    if [ -f "$CFG_STAGING" ]; then
        if cp -f "$CFG_STAGING" "$MODDATA/config.json" 2>/dev/null; then
            chmod 600 "$MODDATA/config.json" 2>/dev/null
            rm -f "$CFG_STAGING" 2>/dev/null
            log "已应用面板写入的配置（staging → 权威盘）"
        fi
    fi
    if [ -f "$RUNDATA/config.json" ]; then
        cp -f "$RUNDATA/config.json" "$MODDATA/config.json" 2>/dev/null
    fi
    if [ -f "$SCHED_STATE" ]; then
        cp -f "$SCHED_STATE" "$MODDATA/schedule.state" 2>/dev/null
    fi
    if [ -s "$RUNLOG" ]; then
        # 全量搬，不再只 tail 500 行。
        # 签到失败时要看上游原话，尾部截断会正好把 [CHECKIN] 那些行切掉。
        cat "$RUNLOG" >> "$GWLOG" 2>/dev/null
        : > "$RUNLOG" 2>/dev/null
    fi
}

summarize_tasks() {
    RESP="$1"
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

start_gateway() {
    # 缺少降权工具时拒绝以 root 启动，与 service.sh 同一口径。
    if [ -z "$BUSYBOX" ]; then
        log "找不到 busybox/setuidgid，拒绝以 root 重启网关"
        return 1
    fi
    setsid "$BUSYBOX" setuidgid "$RUNAS" "$RUNDIR/allin" \
        -config "$RUNDATA/config.json" >> "$RUNLOG" 2>&1 < /dev/null &

    n=0
    pid=""
    while [ $n -lt 20 ]; do
        sleep 1
        pid=$(gateway_pid) && break
        pid=""
        n=$((n+1))
    done
    if [ -z "$pid" ]; then
        log "重启后 20 秒内未监听端口 $PORT"
        return 1
    fi
    real_uid=$(awk '/^Uid:/{print $2}' "/proc/$pid/status" 2>/dev/null)
    if [ "$real_uid" != "$RUNAS" ]; then
        log "重启后网关实际 UID=$real_uid，不是 $RUNAS（停止 pid $pid）"
        kill -9 "$pid" 2>/dev/null
        return 1
    fi
    log "网关已以 uid=$RUNAS 重启（pid $pid）"
    return 0
}

# ---- 单实例保护 ----
# 不能只看 /proc/<pid> 在不在：Android 的 pid 会复用。
# 实测 11-30 guard 死了，pid 文件里的 9223 被 com.coloros.smartsidebar 占用，
# watchdog 也跟着误判「guard 还活着」，于是自动签到停摆没人发现。
# 必须再核对 cmdline 里确实有 guard.sh。
pid_is_script() {
    _pid="$1"; _name="$2"
    [ -n "$_pid" ] || return 1
    [ -r "/proc/$_pid/cmdline" ] || return 1
    tr '\0' ' ' < "/proc/$_pid/cmdline" 2>/dev/null | grep -q "$_name"
}
LOCK="$MODDIR/run/guard.pid"
mkdir -p "$MODDIR/run" 2>/dev/null
# 原子抢占：先写临时文件再 ln。ln 在目标存在时会失败，是原子创建；
# 读锁的一方也不会读到写了一半的空文件（echo > 会先截断，输家曾因此
# 误判为死锁、删掉赢家的锁再抢，12-12 实测 watchdog 仍然多开）。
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
    if pid_is_script "$OLD" "guard.sh"; then
        exit 0
    fi
    # 只有锁仍是那个死实例时才清，避免删掉别人刚抢到的锁。
    [ "$(cat "$LOCK" 2>/dev/null)" = "$OLD" ] && rm -f "$LOCK"
    acquire_lock || exit 0
fi
# 只删自己写的锁：两个实例交错启动时，无条件 rm 会把对方（或后来者）的
# 锁文件删掉，于是又能再起一个，留下多组守护同时巡检（12-12 实测）。
release_lock() { [ "$(cat "$LOCK" 2>/dev/null)" = "$$" ] && rm -f "$LOCK"; }
trap release_lock EXIT INT TERM

log "守护循环启动（pid $$）"

last=""
ticks=0
while true; do
    sleep 60
    ticks=$((ticks+1))

    if [ -f "$STAGE/allin-update.zip" ]; then
        log "守护循环发现更新包，开始应用"
        if apply_staged_update; then
            # 安装器已经替换了模块目录里的文件；运行目录是网关实际执行的副本，
            # 必须同步过去并重启旧进程。
            OLDPID=$(gateway_pid)
            [ -n "$OLDPID" ] && kill -9 "$OLDPID" 2>/dev/null && sleep 1
            cp -f "$MODDIR/bin/allin" "$RUNDIR/allin" 2>/dev/null
            chown "$RUNAS:$RUNAS" "$RUNDIR/allin" 2>/dev/null
            chmod 755 "$RUNDIR/allin" 2>/dev/null
            log "更新已应用，重启网关"
            start_gateway
            n=0
            while [ $n -lt 20 ]; do
                gateway_healthy && {
                    log "网关已重启并通过健康检查 $PORT"
                    finalize_staged_update
                    break
                }
                sleep 2
                n=$((n+1))
            done
            if [ $n -ge 20 ]; then
                log "新版本未通过健康检查，回滚到更新前版本"
                rollback_staged_update
                OLDPID=$(gateway_pid)
                [ -n "$OLDPID" ] && kill -9 "$OLDPID" 2>/dev/null && sleep 1
                cp -f "$MODDIR/bin/allin" "$RUNDIR/allin" 2>/dev/null
                chown "$RUNAS:$RUNAS" "$RUNDIR/allin" 2>/dev/null
                chmod 755 "$RUNDIR/allin" 2>/dev/null
                start_gateway
            fi
        fi
        sync_back
    fi

    CFGPORT=$(sed -n 's/.*"port"[[:space:]]*:[[:space:]]*\([0-9]*\).*/\1/p' "$RUNDATA/config.json" 2>/dev/null | head -1)
    if [ -n "$CFGPORT" ] && [ "$CFGPORT" != "$PORT" ]; then
        log "端口配置变更 $PORT → $CFGPORT，重启网关"
        OLDPID=$(gateway_pid)
        [ -n "$OLDPID" ] && kill -9 "$OLDPID" 2>/dev/null
        PORT="$CFGPORT"
        API="http://127.0.0.1:$PORT/api/workbuddy/tasks"
        sleep 1
        start_gateway
    fi

    if ! gateway_healthy; then
        log "网关掉线或身份不符，重拉"
        start_gateway
    fi

    # 每轮都检查「面板刚写的配置」，不等 10 分钟。
    # 面板改完到权威盘落地必须尽快完成，否则这中间重启就会回退。
    if [ -f "$CFG_STAGING" ]; then
        if cp -f "$CFG_STAGING" "$MODDATA/config.json" 2>/dev/null; then
            chmod 600 "$MODDATA/config.json" 2>/dev/null
            rm -f "$CFG_STAGING" 2>/dev/null
            log "已应用面板写入的配置（staging → 权威盘）"
        fi
    fi

    if [ $((ticks % 10)) -eq 0 ]; then
        sync_back
        TDAY=$(date +%Y%m%d)
        if ! grep -q "签到汇总 $TDAY" "$LOG" 2>/dev/null; then
            DONE=$(grep "workbuddy tasks slot=$TDAY-" "$LOG" 2>/dev/null | tail -1)
            if [ -n "$DONE" ]; then
                echo "$(date '+%Y-%m-%d %H:%M:%S') 签到汇总 $TDAY: $(echo "$DONE" | sed 's/.*slot=[0-9-]* //')" >> "$LOG"
            fi
        fi
    fi

    H=$(date +%H)
    slot="$(date +%Y%m%d)-$H"

    # 读自动任务开关与执行小时。
    # 不直接从 config.json 用 sed 抠：config.json 是多行缩进 JSON，
    # 早期写法用了 BRE 的 \| 分支（\(true\|false\)），而 busybox sed 的 BRE
    # 不支持 \|，于是开关永远读不到、永远回退成 true，
    # 面板上「关闭自动任务」从来不起作用；checkinHours 同样不可靠。
    AC=true
    HOURS="9,21"
    if [ -f "$SCHED_STATE" ]; then
        _ac=$(sed -n 's/^autoCheckin=//p' "$SCHED_STATE" 2>/dev/null | head -1 | tr -d ' \r')
        case "$_ac" in
            0|false|False|FALSE) AC=false ;;
            1|true|True|TRUE)    AC=true ;;
        esac
        _hrs=$(sed -n 's/^checkinHours=//p' "$SCHED_STATE" 2>/dev/null | head -1 | tr -d ' \r')
        [ -n "$_hrs" ] && HOURS="$_hrs"
    else
        # 兜底：刚升级上来、网关还没写过哨兵时退回读 JSON。
        # 必须用 [-E] 扩展正则，busybox sed 的 BRE 不认 \|。
        _ac=$(sed -nE 's/.*"autoCheckin"[[:space:]]*:[[:space:]]*(true|false).*/\1/p' "$RUNDATA/config.json" 2>/dev/null | head -1)
        case "$_ac" in
            false) AC=false ;;
        esac
        _hrs=$(sed -nE 's/.*"checkinHours"[[:space:]]*:[[:space:]]*\[([0-9, ]*)\].*/\1/p' "$RUNDATA/config.json" 2>/dev/null | tr -d ' ' | head -1)
        [ -n "$_hrs" ] && HOURS="$_hrs"
    fi

    IN_HOURS=false
    for hh in $(echo "$HOURS" | tr ',' ' '); do
        hh=$((hh+0))
        if [ "$hh" = "$((H+0))" ]; then IN_HOURS=true; break; fi
    done
    if [ "$AC" = "true" ] && [ "$IN_HOURS" = "true" ] && [ "$last" != "$slot" ]; then
        K=$(sed -n 's/.*"authKey"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$RUNDATA/config.json" 2>/dev/null | head -1)
        if [ -n "$K" ]; then
            RESP=$(curl -s -m 300 -X POST "$API" \
                -H "Authorization: Bearer $K" \
                -H 'Content-Type: application/json' -d '{}' 2>/dev/null)
            case "$RESP" in
                *'"ok":true'*)
                    log "workbuddy tasks slot=$slot ok $(summarize_tasks "$RESP")"
                    ;;
                *'"ok":false'*)
                    log "workbuddy tasks slot=$slot 有任务失败 $(summarize_tasks "$RESP")"
                    ;;
                *)
                    log "workbuddy tasks slot=$slot 返回异常: $(echo "$RESP" | cut -c1-200)"
                    ;;
            esac
            # ---- 全供应商签到（WorkBuddy 之外的 6 家）----
            # 之前这里只调 /api/workbuddy/tasks，其它 6 家的签到接口虽然实现了
            # 却没有任何东西去调用 → 表现成「只有 WorkBuddy 会签到」。
            # run-all 自己会跳过今日已签的账号，也不会重放 outcome=unknown，跑多轮安全。
            CKAPI="http://127.0.0.1:$PORT/api/checkin/run-all"
            CKRESP=$(curl -s -m 240 -X POST "$CKAPI" \
                -H "Authorization: Bearer $K" \
                -H 'Content-Type: application/json' -d '{}' 2>/dev/null)
            case "$CKRESP" in
                *'"results"'*) log "checkin run-all slot=$slot $(summarize_checkin "$CKRESP")" ;;
                *'没有可签到的账号'*) log "checkin run-all slot=$slot 跳过：没有可签到的账号" ;;
                "") log "checkin run-all slot=$slot 无响应" ;;
                *) log "checkin run-all slot=$slot 返回异常: $(echo "$CKRESP" | cut -c1-200)" ;;
            esac

            # 跑完立刻把网关日志搬进 gateway.log。
            # 否则 sync_back 的日志搬运要等 ticks%10（最多 10 分钟），
            # 用户跑完马上来看日志会看不到任何 [CHECKIN] 记录。
            flush_runlog
            sync_back
        else
            log "workbuddy tasks slot=$slot 跳过：配置里读不到 authKey"
        fi
        last="$slot"
    fi
done
