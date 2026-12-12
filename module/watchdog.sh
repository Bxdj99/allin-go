#!/system/bin/sh
# shellcheck shell=ash
# 守护循环的看门狗。
#
# 为什么需要它：自动任务（签到等）靠 guard.sh 里那个 60 秒循环驱动。
# 循环是普通后台子 shell，没有会话保护，实测会在断电、系统内存回收、
# 在线更新重启等情况下静默消失 —— 而网关进程本身还在跑。
# 结果就是「网关看起来一切正常，但自动签到就是不执行」。
# 线上真实发生过：11-24 21:56 跑完最后一轮后循环消失，
# 第二天 9 点整个签到窗口没有任何进程触发，13 小时后才被人发现。
#
# 本脚本只做一件事：每 5 分钟看一眼 guard.sh 是否活着，没了就重拉。
# 开销极小（纯 shell + /proc 检查），不碰网络、不碰网关。

MODDIR=$(cd "$(dirname "$0")" 2>/dev/null && pwd)
LOG="$MODDIR/allin.log"
LOCK="$MODDIR/run/watchdog.pid"
GUARD_LOCK="$MODDIR/run/guard.pid"

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') [watchdog] $*" >> "$LOG"; }

mkdir -p "$MODDIR/run" 2>/dev/null

# pid 会被复用，光看 /proc/<pid> 在不在不够：必须核对 cmdline。
pid_is_script() {
    _pid="$1"; _name="$2"
    [ -n "$_pid" ] || return 1
    [ -r "/proc/$_pid/cmdline" ] || return 1
    tr '\0' ' ' < "/proc/$_pid/cmdline" 2>/dev/null | grep -q "$_name"
}

# 单实例：原子抢占（临时文件 + ln，目标存在即失败），避免两个看门狗
# 同时启动都通过检查，也避免读到写了一半的锁。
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
    if pid_is_script "$OLD" "watchdog.sh"; then
        exit 0
    fi
    # 只有锁仍是那个死实例时才清，避免删掉别人刚抢到的锁。
    [ "$(cat "$LOCK" 2>/dev/null)" = "$OLD" ] && rm -f "$LOCK"
    acquire_lock || exit 0
fi
# 只删自己写的锁：无条件 rm 会删掉别的实例（或后来者）的锁，
# 导致守护多开（12-12 实测两组 guard/watchdog 并存）。
release_lock() { [ "$(cat "$LOCK" 2>/dev/null)" = "$$" ] && rm -f "$LOCK"; }
trap release_lock EXIT INT TERM

# 守护循环是否存活：pid 文件指向的进程还得真的是 guard.sh。
guard_alive() {
    [ -f "$GUARD_LOCK" ] || return 1
    pid=$(cat "$GUARD_LOCK" 2>/dev/null)
    pid_is_script "$pid" "guard.sh"
}

log "看门狗启动（pid $$）"

while true; do
    sleep 300
    if ! guard_alive; then
        # 清掉过期 pid 文件，否则 guard.sh 的单实例保护会让它直接退出
        [ -f "$GUARD_LOCK" ] && {
            pid=$(cat "$GUARD_LOCK" 2>/dev/null)
            pid_is_script "$pid" "guard.sh" || rm -f "$GUARD_LOCK"
        }
        log "守护循环不在，重新拉起 guard.sh"
        setsid sh "$MODDIR/guard.sh" > /dev/null 2>&1 < /dev/null &
        sleep 10
        if guard_alive; then
            log "守护循环已恢复"
        else
            log "恢复失败，5 分钟后重试"
        fi
    fi
done
