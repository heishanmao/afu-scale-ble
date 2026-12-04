# -*- coding: utf-8 -*-
"""部署脚本的公共连接层（公开版）。

不内置任何口令 / IP。所有连接参数从环境变量读取：

    AFU_HOST     路由器地址，例如 <router-ip>
    AFU_SSH_USER SSH 用户名，例如 root
    AFU_SSH_PASS SSH 密码

依赖：pip install paramiko

用法示例：
    AFU_HOST=<router-ip> AFU_SSH_USER=root AFU_SSH_PASS=xxxx python3 deploy_go.py
"""
import os
import sys


def cfg() -> tuple[str, str, str]:
    """读取并返回 (host, user, password)，缺任一则报错退出。"""
    host = os.environ.get("AFU_HOST", "").strip()
    user = os.environ.get("AFU_SSH_USER", "").strip()
    password = os.environ.get("AFU_SSH_PASS", "").strip()
    missing = [k for k, v in
               (("AFU_HOST", host), ("AFU_SSH_USER", user), ("AFU_SSH_PASS", password))
               if not v]
    if missing:
        raise SystemExit("缺少环境变量: " + ", ".join(missing) +
                         "\n请参考 _deploy_common.py 顶部说明。")
    return host, user, password


def ssh_run(cmd: str, wait: float = 4, timeout: int = 120) -> str:
    """在设备上执行一条命令并返回输出文本。"""
    import time
    import paramiko

    host, user, password = cfg()
    client = paramiko.SSHClient()
    client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    client.connect(host, username=user, password=password,
                   timeout=timeout, banner_timeout=timeout)
    try:
        _, stdout, stderr = client.exec_command(cmd + " 2>&1", timeout=timeout)
        time.sleep(wait)
        buf = b""
        while True:
            chunk = stdout.read(65535)
            if not chunk:
                break
            buf += chunk
        err = stderr.read()
        return buf.decode("utf-8", "replace") + err.decode("utf-8", "replace")
    finally:
        client.close()


def connect() -> tuple[object, object]:
    """返回 (paramiko.Transport, SFTPClient)，用于上传文件。"""
    import paramiko
    from paramiko import SFTPClient

    host, user, password = cfg()
    t = paramiko.Transport((host, 22))
    t.banner_timeout = 30
    t.start_client(timeout=30)
    t.auth_password(user, password)
    sftp = SFTPClient.from_transport(t)
    return t, sftp


if __name__ == "__main__":
    print("本模块供 deploy_go.py / deploy_luci.py 引用，不单独运行。")
    print("需要的环境变量: AFU_HOST, AFU_SSH_USER, AFU_SSH_PASS")
    sys.exit(0)
