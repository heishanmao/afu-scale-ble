#!/bin/sh
# afu-scale 守护脚本：进程存活检查 + 日志轮转 + 蓝牙残留清理
# 由 cron 每分钟调用一次；开机时由 rc.local 调用（带 start 参数）。
HOST=/root/afu-scale
PROC=afu-scale-arm64
BIN=$HOST/$PROC
LOG=$HOST/goapp.log
STDOUT_LOG=$HOST/goapp.stdout
WLOG=$HOST/watchdog.log
MAC=AA:BB:CC:DD:EE:FF
MAX_LOG_KB=2048
KEEP=3

log() { echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*" >> "$WLOG"; }

cleanup_bt() {
    # 进程重启前清理残留链路，避免秤以为还连着而不广播
    handle=$(hcitool con 2>/dev/null | grep -i "$MAC" | grep -o 'handle [0-9]*' | awk '{print $2}')
    [ -n "$handle" ] && hcitool ledc "$handle" >/dev/null 2>&1 && log "清理残留 LE 链路 handle=$handle"
    return 0
}

start_service() {
    cleanup_bt
    DBUS_SYSTEM_BUS_ADDRESS=unix:path=/var/run/dbus/system_bus_socket \
    TZ=Asia/Shanghai nohup "$BIN" > "$STDOUT_LOG" 2>&1 &
    sleep 2
    if [ -n "$(pidof "$PROC" 2>/dev/null)" ]; then
        log "服务已启动 pid=$(pidof "$PROC" | head -1)"
    else
        log "启动失败，查看 $STDOUT_LOG"
    fi
}

rotate_logs() {
    [ -f "$LOG" ] || return 0
    size=$(wc -c < "$LOG" 2>/dev/null || echo 0)
    [ "$size" -lt $((MAX_LOG_KB * 1024)) ] && return 0
    log "日志轮转：$(du -h "$LOG" | cut -f1) 超过 ${MAX_LOG_KB}KB"
    i=$((KEEP - 1))
    while [ "$i" -ge 1 ]; do
        [ -f "$LOG.$i" ] && mv -f "$LOG.$i" "$LOG.$((i + 1))"
        i=$((i - 1))
    done
    mv -f "$LOG" "$LOG.1"
    : > "$LOG"
    # stdout 也一起收拢，避免无界增长
    : > "$STDOUT_LOG"
}

case "$1" in
    start)
        # rc.local 调用：若已在跑则跳过
        if [ -n "$(pidof "$PROC" 2>/dev/null)" ]; then
            log "开机检查：服务已在运行"
        else
            log "开机自启"
            start_service
        fi
        ;;
    *)
        # cron 调用
        if [ -z "$(pidof "$PROC" 2>/dev/null)" ]; then
            log "检测到进程不存在，拉起"
            start_service
        fi
        rotate_logs
        ;;
esac
