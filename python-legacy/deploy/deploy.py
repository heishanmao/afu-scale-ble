#!/usr/bin/env python3
"""【历史版本】把 Python 版 afu-scale 部署到路由器（Docker + 宿主蓝牙）。

注意：这是被 Go 版取代的历史实现，保留仅供学习/参考。新部署请用 ../go/deploy_go.py。

用法：
    AFU_HOST=<router-ip> AFU_SSH_USER=root AFU_SSH_PASS=xxxx python3 deploy.py
"""
import io
import os
import sys
import tarfile

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)              # python-legacy/
REPO = os.path.dirname(ROOT)              # 仓库根目录
sys.path.insert(0, REPO)
from _deploy_common import connect, ssh_run  # noqa: E402

REMOTE_HOST = "/root/afu-scale"
# 只上传代码文件，不上传任何真实 profiles/measurements（隐私数据）
FILES = ["Dockerfile", "server.py"]

# 示例成员配置（部署时若远端没有才写入）
EXAMPLE_PROFILES = (
    '{"members":[{"id":"me","name":"Me","sex":"male",'
    '"birth":"199001","height":170}]}'
)


def ssh(cmd: str, wait: float = 4):
    out = ssh_run(cmd, wait=wait)
    print(out.strip())
    return out


def main() -> None:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as tf:
        for name in FILES:
            path = os.path.join(HERE, name)
            if os.path.exists(path):
                tf.add(path, arcname=name)
        # 代码模块在上级目录
        for name in ["protocol.py", "bodycomp.py", "advertising.py"]:
            tf.add(os.path.join(ROOT, name), arcname=name)
    data = buf.getvalue()

    t, sftp = connect()
    try:
        print("→ 创建目录")
        ssh(f"mkdir -p {REMOTE_HOST}/data")

        print("→ 上传代码")
        with sftp.open(f"{REMOTE_HOST}/src.tar", "wb") as f:
            f.write(data)
        ssh(f"cd {REMOTE_HOST} && tar xf src.tar && rm src.tar")

        print("→ 初始化 profiles.json（若远端没有才写示例）")
        ssh(f"test -f {REMOTE_HOST}/data/profiles.json || "
            f"echo '{EXAMPLE_PROFILES}' > {REMOTE_HOST}/data/profiles.json")

        print("→ 构建镜像（首次约需 1-2 分钟）")
        ssh(f"cd {REMOTE_HOST} && docker build -t afu-scale:latest .", wait=60)

        print("→ 启动/重启容器")
        ssh("docker rm -f afu-scale 2>/dev/null || true")
        ssh(
            "docker run -d --name afu-scale --restart unless-stopped "
            "--net=host --privileged "
            "-v /var/run/dbus:/var/run/dbus "
            "-e DBUS_SYSTEM_BUS_ADDRESS=unix:path=/var/run/dbus/system_bus_socket "
            f"-v {REMOTE_HOST}/data:/data "
            "afu-scale:latest",
            wait=5,
        )
        print("→ 状态")
        ssh("docker ps --filter name=afu-scale --format '{{.Names}} {{.Status}}'; "
            "docker logs --tail 20 afu-scale 2>&1")
    finally:
        sftp.close()
        t.close()


if __name__ == "__main__":
    main()
