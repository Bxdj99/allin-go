#!/system/bin/sh
# shellcheck shell=ash
# 可信、原子的在线更新安装器。
#
# 由 service.sh 与 guard.sh 共用，避免两条 root 消费路径各写一套逻辑。
# 信任链：网关只负责把 ZIP 和同名 .sig 放进交接目录；
# 这里调用 root 所有的已安装二进制做 Ed25519 验签，验签不过不碰任何活动文件。
#
# 事务：先解压到独立目录 → 验签/校验 → 备份旧文件 → 逐个原子替换 →
# module.prop 最后写。任一步失败都从备份回滚。

UPDATE_FILES="bin/allin service.sh action.sh uninstall.sh guard.sh watchdog.sh boot-completed.sh update.sh"

update_log() {
    # 复用调用方的 log()；没有就退回 echo 到 stdout。
    if command -v log >/dev/null 2>&1; then
        log "$*"
    else
        echo "$*"
    fi
}

update_verify_zip() {
    zip="$1"
    sig="$2"
    if [ ! -f "$sig" ]; then
        update_log "更新包缺少签名文件，拒绝安装"
        return 1
    fi
    if [ ! -x "$MODDIR/bin/allin" ]; then
        update_log "缺少已安装二进制，无法验签，拒绝安装"
        return 1
    fi
    out=$("$MODDIR/bin/allin" update-verify "$zip" "$sig" 2>&1)
    rc=$?
    if [ $rc -ne 0 ]; then
        update_log "更新包验签失败，拒绝安装: $(echo "$out" | head -2)"
        return 1
    fi
    update_log "更新包验签通过，版本 $out"
    echo "$out"
    return 0
}

update_backup() {
    rollback="$STAGE/rollback"
    rm -rf "$rollback"
    mkdir -p "$rollback" 2>/dev/null || return 1
    for f in $UPDATE_FILES module.prop; do
        if [ -f "$MODDIR/$f" ]; then
            mkdir -p "$rollback/$(dirname "$f")" 2>/dev/null
            cp -a "$MODDIR/$f" "$rollback/$f" 2>/dev/null || return 1
        fi
    done
    return 0
}

update_install_one() {
    src="$1"; dst="$2"; mode="$3"
    tmp="$dst.new.$$"
    if ! cp -f "$src" "$tmp" 2>/dev/null; then
        update_log "写入失败: $dst"
        return 1
    fi
    chmod "$mode" "$tmp" 2>/dev/null
    if ! mv -f "$tmp" "$dst" 2>/dev/null; then
        rm -f "$tmp" 2>/dev/null
        update_log "替换失败: $dst"
        return 1
    fi
    return 0
}

rollback_staged_update() {
    rollback="$STAGE/rollback"
    [ -d "$rollback" ] || return 0
    update_log "回滚到更新前版本"
    for f in $UPDATE_FILES module.prop; do
        if [ -f "$rollback/$f" ]; then
            mkdir -p "$MODDIR/$(dirname "$f")" 2>/dev/null
            cp -f "$rollback/$f" "$MODDIR/$f" 2>/dev/null
            case "$f" in
                *.sh|bin/allin) chmod 755 "$MODDIR/$f" 2>/dev/null ;;
                *) chmod 644 "$MODDIR/$f" 2>/dev/null ;;
            esac
        else
            # 更新前不存在的新文件，回滚时一并移除。
            rm -f "$MODDIR/$f" 2>/dev/null
        fi
    done
    rm -f "$MODDIR/bin/allin.pending" "$MODDIR/service.sh.pending" 2>/dev/null
    rm -rf "$rollback" 2>/dev/null
}

finalize_staged_update() {
    rm -rf "$STAGE/rollback" "$STAGE/x" 2>/dev/null
    rm -f "$STAGE/allin-update.zip" "$STAGE/allin-update.zip.sig" "$STAGE/applied.version" 2>/dev/null
}

# apply_staged_update 应用交接目录里的更新包。
# 成功返回 0 并保留 rollback 目录；调用方重启网关并确认健康后
# 再调用 finalize_staged_update；健康失败则 rollback_staged_update。
apply_staged_update() {
    ZIP="$STAGE/allin-update.zip"
    SIG="$STAGE/allin-update.zip.sig"
    [ -f "$ZIP" ] || return 0

    update_log "发现待应用的在线更新包"
    version=$(update_verify_zip "$ZIP" "$SIG") || {
        # 保留被拒绝的包供排查，但不再反复尝试。
        mv -f "$ZIP" "$STAGE/allin-update.rejected.zip" 2>/dev/null
        mv -f "$SIG" "$STAGE/allin-update.rejected.zip.sig" 2>/dev/null
        return 1
    }

    WORK="$STAGE/x"
    rm -rf "$WORK"
    mkdir -p "$WORK" 2>/dev/null || return 1
    if [ -n "$BUSYBOX" ]; then
        "$BUSYBOX" unzip -o -q "$ZIP" -d "$WORK" 2>/dev/null
    else
        unzip -o -q "$ZIP" -d "$WORK" 2>/dev/null
    fi

    for f in $UPDATE_FILES module.prop; do
        if [ ! -f "$WORK/$f" ]; then
            update_log "更新包缺少 $f，拒绝安装"
            rm -rf "$WORK"
            return 1
        fi
    done
    if ! grep -q '^id=allin$' "$WORK/module.prop" 2>/dev/null; then
        update_log "更新包 id 不是 allin，拒绝安装"
        rm -rf "$WORK"
        return 1
    fi

    update_backup || { update_log "备份旧版本失败，放弃更新"; rm -rf "$WORK"; return 1; }

    # module.prop 最后写：先写它会让「版本号已变、二进制没换」的半套状态
    # 看起来像更新成功。
    for f in $UPDATE_FILES; do
        mode=755
        case "$f" in
            module.prop) mode=644 ;;
        esac
        if ! update_install_one "$WORK/$f" "$MODDIR/$f" "$mode"; then
            rollback_staged_update
            rm -rf "$WORK"
            return 1
        fi
    done
    if ! update_install_one "$WORK/module.prop" "$MODDIR/module.prop" 644; then
        rollback_staged_update
        rm -rf "$WORK"
        return 1
    fi

    echo "$version" > "$STAGE/applied.version" 2>/dev/null
    rm -rf "$WORK"
    update_log "在线更新已安装（$version），等待健康检查确认"
    return 0
}
