#!/usr/bin/env python3
"""把体脂秤页面接入 OpenWrt 的 LuCI 管理后台（admin -> 服务 -> 体脂秤数据）。

方案：LuCI controller + view，view 用 iframe 嵌入 Go 服务的 8099 页面。
Go 负责采集与渲染，LuCI 只提供统一入口和主题外壳。

用法：
    AFU_HOST=<router-ip> AFU_SSH_USER=root AFU_SSH_PASS=xxxx python3 deploy_luci.py
"""
import os
import sys

# 公共部署模块在仓库根目录
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
from _deploy_common import connect, ssh_run  # noqa: E402

CONTROLLER = "/usr/lib/lua/luci/controller/afu_scale.lua"
VIEW_DIR = "/usr/lib/lua/luci/view/afu_scale"
VIEW = VIEW_DIR + "/main.htm"


def ssh(cmd: str, wait: float = 4):
    out = ssh_run(cmd, wait=wait)
    print(out.strip())
    return out


def build_view(host: str) -> str:
    """把路由器地址注入 iframe 的 URL。"""
    return '''<%+header%>
<style>
.afu-wrap{margin:-10px 0 0 0}
.afu-bar{display:flex;align-items:center;gap:10px;margin-bottom:8px;flex-wrap:wrap}
.afu-bar h2{margin:0;font-size:18px}
.afu-hint{color:#888;font-size:12px}
.afu-frame{width:100%;height:76vh;border:1px solid #ddd;border-radius:6px;background:#fff}
.afu-err{color:#c62828;font-size:13px}
</style>

<div class="afu-wrap">
  <div class="afu-bar">
    <h2><%=luci.i18n.translate("体脂秤数据")%></h2>
    <span class="afu-hint">常驻监听 · 踩一下秤自动记录 · Go 版</span>
    <button class="btn" onclick="document.getElementById('afu-iframe').contentWindow.location.reload()"><%=luci.i18n.translate("刷新")%></button>
  </div>
  <div id="afu-status" class="afu-err"></div>
  <iframe id="afu-iframe" class="afu-frame" src="http://''' + host + ''':8099/" onload="document.getElementById('afu-status').textContent='';"></iframe>
</div>

<script>
(function(){
  var img = new Image();
  img.onerror = function(){ document.getElementById('afu-status').textContent = '<%=luci.i18n.translate("提示：体脂秤采集服务未运行，请检查 8099 端口")%>'; };
  img.src = 'http://''' + host + ''':8099/health?t=' + Date.now();
})();
</script>
<%+footer%>
'''


CONTROLLER_LUA = '''module("luci.controller.afu_scale", package.seeall)

function index()
	entry({"admin", "services", "afu_scale"}, template("afu_scale/main"), _("体脂秤数据"), 91)
end
'''


def main() -> None:
    host = os.environ.get("AFU_HOST", "").strip()
    if not host:
        raise SystemExit("缺少环境变量 AFU_HOST（例如 <router-ip>）")

    t, sftp = connect()
    try:
        print("→ 创建 view 目录")
        ssh(f"mkdir -p {VIEW_DIR}")

        print("→ 上传 controller")
        with sftp.open(CONTROLLER, "wb") as f:
            f.write(CONTROLLER_LUA.encode("utf-8"))

        print("→ 上传 view（地址: %s）" % host)
        with sftp.open(VIEW, "wb") as f:
            f.write(build_view(host).encode("utf-8"))

        print("→ 清 LuCI 缓存并重载")
        ssh("rm -rf /tmp/luci-* /tmp/luci-modulecache 2>/dev/null; /etc/init.d/uhttpd restart 2>&1 | tail -2; echo RELOADED", wait=6)

        print("→ 验证文件")
        ssh(f"ls -la {CONTROLLER} {VIEW}")
        print("\n完成。LuCI 菜单：admin -> 服务 -> 体脂秤数据")
        print(f"访问：http://{host}/cgi-bin/luci/admin/services/afu_scale")
    finally:
        sftp.close()
        t.close()


if __name__ == "__main__":
    main()
