#!/usr/bin/env python3
"""把 Go 版监听器部署到 OpenWrt 路由器（静态二进制，直接跑在宿主，不走 Docker）。

先交叉编译：
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o afu-scale-arm64 .
    （按你的路由器架构调整 GOARCH：arm64 / arm / 386 / amd64）

再设置连接信息并部署：
    AFU_HOST=<router-ip> AFU_SSH_USER=root AFU_SSH_PASS=xxxx python3 deploy_go.py
"""
import os
import sys

# 公共部署模块在仓库根目录
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
from _deploy_common import connect, ssh_run  # noqa: E402

HOST = "/root/afu-scale"
BIN = "afu-scale-arm64"
REMOTE_BIN = f"{HOST}/{BIN}"
WATCHDOG = f"{HOST}/afu-scale-watchdog.sh"
CRON_BAK = f"{HOST}/crontab.bak.deploy"


def ssh(cmd: str, wait: float = 4):
    out = ssh_run(cmd, wait=wait)
    print(out.strip())
    return out


def main() -> None:
    if not os.path.exists(os.path.join(os.path.dirname(__file__), BIN)):
        raise SystemExit(f"找不到 {BIN}，请先交叉编译（见本文件顶部说明）。")

    t, sftp = connect()
    cron_paused = False
    try:
        print("→ 创建目录")
        ssh(f"mkdir -p {HOST}/data")

        print("→ 暂停 watchdog cron，避免旧二进制被自动拉起")
        ssh(f"crontab -l > {CRON_BAK}; "
            f"crontab -l | grep -v '#afu-watchdog' | crontab -; "
            "crontab -l | grep afu-watchdog || echo cron-paused")
        cron_paused = True

        print("→ 停掉旧 Go 进程（先停才能覆盖二进制）")
        ssh("killall -9 afu-scale-arm64 2>/dev/null; sleep 1; "
            "pidof afu-scale-arm64 || echo old-stopped")

        print("→ 若旧版是 Docker 部署，停掉容器释放端口和 BlueZ")
        ssh("docker stop afu-scale 2>/dev/null; docker rm afu-scale 2>/dev/null; echo done")

        print("→ 清理 BlueZ 残留连接（改成你的秤 MAC）")
        ssh("timeout 5 bluetoothctl disconnect AA:BB:CC:DD:EE:FF 2>/dev/null; "
            "timeout 5 bluetoothctl remove AA:BB:CC:DD:EE:FF 2>/dev/null; echo cleaned", wait=5)

        print("→ 上传 watchdog 脚本")
        sftp.put(os.path.join(os.path.dirname(__file__), "afu-scale-watchdog.sh"), WATCHDOG)
        ssh(f"chmod +x {WATCHDOG}")

        print("→ 上传二进制（.new + mv，避免 text file busy）")
        new_bin = REMOTE_BIN + ".new"
        sftp.put(os.path.join(os.path.dirname(__file__), BIN), new_bin)
        ssh(f"chmod +x {new_bin} && mv -f {new_bin} {REMOTE_BIN} && sha256sum {REMOTE_BIN}")

        print("→ 初始化 profiles.json（若宿主没有才写示例，避免覆盖已有数据）")
        ssh(f"test -f {HOST}/data/profiles.json || "
            f"cp {HOST}/data/profiles.example.json {HOST}/data/profiles.json 2>/dev/null || "
            f"echo '{{\"members\":[{{\"id\":\"me\",\"name\":\"Me\",\"sex\":\"male\",\"birth\":\"199001\",\"height\":170}}]}}' > {HOST}/data/profiles.json")

        print("→ 恢复 watchdog cron")
        ssh(f"crontab {CRON_BAK} && rm -f {CRON_BAK} && crontab -l | grep afu-watchdog || "
            f"(echo '* * * * * {WATCHDOG} #afu-watchdog' | crontab -)")
        cron_paused = False

        print("→ 通过 watchdog 启动（含蓝牙残留清理）")
        ssh(f"{WATCHDOG} start; sleep 2; pidof afu-scale-arm64 || echo start-failed", wait=4)

        print("→ 状态与日志")
        ssh(f"pidof afu-scale-arm64; echo ---; "
            f"tail -20 {HOST}/goapp.log 2>/dev/null; echo ---; "
            "curl -s http://127.0.0.1:8099/health; echo", wait=5)
    finally:
        if cron_paused:
            print("→ 异常退出，恢复 watchdog cron")
            ssh(f"test -f {CRON_BAK} && crontab {CRON_BAK} && rm -f {CRON_BAK}")
        sftp.close()
        t.close()


if __name__ == "__main__":
    main()
