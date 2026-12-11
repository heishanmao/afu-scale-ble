# afu-scale-ble

**蚂蚁阿福 × 沃莱（Welland / ICOMON）体脂秤 —— 蓝牙直读、本地记录、不上云。**

绕过厂商 App，用 BLE 直接读取体重和阻抗，在本地用 BIA 公式估算体成分，数据存成 JSONL。可常驻跑在 OpenWrt 路由器上，人在秤上站一下就自动记录，并从 LuCI 管理后台查看。

> **许可证：PolyForm Noncommercial 1.0.0** —— 允许个人学习、研究、修改和分发，**禁止商业/盈利用途**。详见 [LICENSE](LICENSE)。

---

## 目录结构

| 路径 | 说明 |
|---|---|
| `go/` | **最新版（推荐）**。Go 实现，直接对接 BlueZ DBus，单静态二进制，常驻 OpenWrt 路由 |
| `python-legacy/` | **历史版本**。Python + bleak，PC 端直读 / Docker 部署，保留供学习和参考 |
| `profiles.example.json` | 成员配置示例（复制成 `profiles.json` 再改） |
| `_deploy_common.py` | 部署脚本公共层：从环境变量读取路由器 SSH 凭据 |

---

## 两个版本怎么选

| | Go 版（`go/`） | Python 历史版（`python-legacy/`） |
|---|---|---|
| 状态 | 活跃维护，功能最新 | 冻结归档，不再新增功能 |
| 运行方式 | 静态二进制直接跑在路由器宿主 | PC 上跑脚本，或 Docker 容器 |
| BLE 依赖 | 直接调 BlueZ DBus（godbus/dbus/v5），无 Python 运行时 | bleak |
| 常驻监听 | 是，开机自启式长期运行 | 需 Docker `--restart unless-stopped` |
| Web 页面 | 内嵌 HTTP 服务（8099），含成员配置 API、电量显示 | 同端口页面，无配置 API、无电量显示 |
| LuCI 集成 | 支持（`deploy_luci.py`） | 无 |
| 适用 | 想长期无人值守部署 | 想在 PC 上实验、抓包、研究协议 |

---

## 工作原理

### BLE 协议

- 设备广播名：`AFU-WL-TZ-A1`，协议为沃莱 **Scale27**。
- GATT 服务与特征：
  - 主服务 `0000ffb0-0000-1000-8000-00805f9b34fb`
  - 写特征 `0000ffb1-0000-1000-8000-00805f9b34fb`（下发时间/用户资料）
  - 通知特征 `0000ffb2-0000-1000-8000-00805f9b34fb`（体重/阻抗包）
  - 另有一个 `00001530-1212-efde-1523-785feabcd123` 服务，其通知/写特征是 `00001531-1212-efde-1523-785feabcd123`（实测数据仍走 `ffb2`）
- 通知包类型（首字节）：
  - `0xD5` 体重包（含稳定标志、电池、重量编码）
  - `0xD6` ADC / 阻抗包
  - `0xD8` 历史记录包
  - `0xDF` 设置包
- **蓝牙通知里只有体重和阻抗，没有体脂/BMI/差值字段**。体脂、肌肉、水分、蛋白、骨量由本地 BIA 公式估算；账号与算法来自社区项目 [Mrzhang2002/ant-afu-welland-scale](https://github.com/Mrzhang2002/ant-afu-welland-scale)，并做逐字节对齐验证。

### 秤屏幕的「差值」是怎么来的

说明书上的轮显顺序是：体重 → 差值 → 体脂 → BMI。**差值不是秤从蓝牙回传的，而是秤自己根据「上次体重」算的**——这个参考体重必须由接收端在下发用户资料时写进包里（bytes 10–11，单位 0.01kg）。上游社区代码把这个字段写死为 0，导致秤以为上次是 0kg，屏幕差值一直不正确。本项目已修复：连接前从历史日志取该成员最近体重填入，一次连接内连续测量时每轮更新。

### 生命周期与省电

- 秤空闲时仍会发身份广播（`0x27ac`）和偶发 iBeacon；这些**不触发连接**，否则会把秤反复拽醒。
- 唤醒只认 HCI 原始广播：目标 MAC、可连接 `ADV_IND`、Apple iBeacon 25-byte payload，且 **3 秒窗口内至少 4 个**（阈值 `4/3s`）。RSSI 重叠不可靠，密度才是真踩判据。
- 连接前先 `StopDiscovery`；连接超时后本地只等 1.5s，再留 2.5s 宽限期等 BlueZ 完成握手，避免把可成功的连接自伤掉。短超时共 6 次重试，每 3 次重建 DBus 清 pending，但**会话中保持扫描关闭**。
- 假链路靠「下发用户资料 WriteValue 成功」当写探测：只有 `Connected=yes` 或缓存 GATT 不算；失败即断链、清残余 HCI LE 链路、刷新设备路径重来，最多 3 轮。
- 连接后立刻下发用户资料，触发秤把锁存的历史吐出来做兜底；首轮 **12s 内没有任何实时体重包**就判假唤醒立即断开。会话结束后固定抑制 **15s**，覆盖固件休眠和断连余波，也不会挡住休眠后的真踩。
- 真站秤后最多等 45s，稳定后再等 18s 抓阻抗；一次连接最多连续测 3 次，检测到下秤可接着测。45s 无人站秤就断开让秤休眠。
- 历史记录只含体重、没有可用阻抗，补不出体脂；只有整轮完全没抓到实时测量时才会写 history，重复包自动去重。
- 必须是 BLE 断开连接，秤才会真正休眠——「一直保持连接」反而更费电。

---

## Go 版部署（推荐）

### 1. 交叉编译

目标架构按你的路由器改（`arm64` / `arm` / `386` / `amd64`）：

```bash
cd go
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o afu-scale-arm64 .
```

### 2. 配置连接信息（环境变量，**不要写死口令**）

```bash
export AFU_HOST='<路由器IP>'
export AFU_SSH_USER=root
export AFU_SSH_PASS='你的口令'
```

### 3. 部署

```bash
pip install paramiko
python3 deploy_go.py        # 上传二进制并后台启动
python3 deploy_luci.py      # 可选：接入 LuCI 菜单
```

脚本会做：暂停 watchdog → 停旧进程/旧容器 → 断开残留 BLE 连接 → 上传 watchdog 脚本和二进制 → 初始化 `profiles.json`（仅当不存在）→ 恢复 cron → 后台启动 → 打印状态和日志。

### 4. 查看

- 页面：`http://<路由器IP>:8099/`
- API：`/api/data`（仪表盘数据）、`/api/data?view=public&days=N`（卡片用只读数据：只含 Scott，按天一条 `date/weight_kg/bmi/body_fat_percent/muscle_percent/battery`，默认 90 天；不含 MAC/阻抗/原始包/成员列表）、`/api/profiles`（成员配置，GET 读 / POST 写）、`/health`
- LuCI 菜单：`admin → 服务 → 体脂秤数据`
- 运行日志：路由器上 `/root/afu-scale/goapp.log`
- 数据：`/root/afu-scale/data/measurements-YYYY-MM-DD.jsonl`（每天一个明细文件）
  - 明细只保留 **1 天**；更早的数据按「日期 + 成员」压缩成 `summary.jsonl` 里的一条，长期保留。改保留天数前先备份，rollup 会直接删明细。
  - 汇总代表值取当天**最早一次有效测量**（接近晨起空腹、跨天可比），`weight_avg/min/max`、`body_fat_avg`、`muscle_avg` 作为参考
  - 图表按天一个点：实线是晨起代表值，虚线是当天均值（体重/体脂/肌肉都有）
  - 旧版单文件 `measurements.jsonl` 首次启动会自动拆分，并保留 `.migrated-*` 备份

### 5. 成员配置

页面底部「⚙ 成员配置」可在线修改姓名/性别/出生日期/身高/MAC、添加或删除成员，保存到 `profiles.json` 立即生效。

字段说明：

```json
{
  "members": [
    {
      "id": "me",                        // 唯一标识，改名会导致历史记录匹配不上
      "name": "Me",
      "sex": "male",                     // male / female
      "birth": "199001",                 // 支持 199001 / 1990-01 / 1990-01-15
      "height": 170,                     // cm
      "address": "AA:BB:CC:DD:EE:FF"     // 秤的 MAC；留空则用第一个成员
    }
  ]
}
```

> **注意**：`id` 一旦有历史记录就不要随便改。改名请先同步迁移每日明细和 `summary.jsonl` 里的 `member_id`，否则参考体重会取不到（本程序有兜底：取不到该成员时用全局最近一次体重，但网页差值会按成员分开算）。

### 6. 多成员的限制

秤只有一台、一个 MAC，常驻监听按 `address` 匹配成员，因此默认只会落到配置的第一个成员。要真正区分家人，需要秤支持切换用户/多 MAC，或自行扩展"测量时手动选成员"的逻辑。

---

## Python 历史版用法

在 PC 上（需可用蓝牙）：

```bash
cd python-legacy
pip install bleak

python read.py --list-members        # 列出成员
python read.py --member me           # 以某成员身份测一次
python read.py --scan                # 只扫描附近 BLE 设备
python trend.py                      # 生成离线趋势页 measurements-trend.html
```

抓包调试：

```bash
python capture.py 0 --daemon --wait 180   # 常驻抓包 180 秒
```

原始包写到 `raw_capture.jsonl`，可用 `protocol.py` 逐字节解析。

Docker 常驻部署见 `python-legacy/deploy/`（需 Docker + 宿主蓝牙 DBus）。

---

## 数据格式

`measurements-YYYY-MM-DD.jsonl` 每行一条 JSON；`summary.jsonl` 每行是一条按天+成员压缩后的汇总（带 `aggregated: true`、`samples`、`weight_avg/min/max`、`body_fat_avg`、`muscle_avg`，`weight_kg` 为当天最早一次有效读数）：

```json
{
  "time": "2026-12-04T18:20:13",
  "source": "r28s-ble",
  "device": "aa:bb:cc:dd:ee:ff",
  "member_id": "me",
  "member_name": "Me",
  "profile_snapshot": {"sex": "male", "birth": "199001", "age": 36, "height": 170},
  "weight_kg": 74.3,
  "stable": true,
  "battery": 100,
  "impedance": [398, 358],
  "body_estimation": {"model": "segal_3a_male_lt20", "body_fat_percent": 14.7, "...": "..."},
  "bmi": 24.5
}
```

网页的差值 = 本次体重 − 同一成员上次体重，本地计算。

`battery` 来自体重包的电量字节（D5 mode=2 时 `payload[10] & 0x7F`，单位 %），页面顶部徽章和数据表格都会显示。部分固件可能固定报 100%。

---

## 常见坑

- **秤连不上 / 蓝牙图标不亮**：确认踩醒秤在广播；确认连接前已停扫描；核对 MAC 和 `address` 配置。
- **空闲频繁假唤醒、占住通道**：先看日志有没有 `连接后 12s 无任何实时体重包` 和 `本次无人测量`。这是空闲 iBeacon 误触发；服务会断链并抑制 15s。不要靠压短 12s 等待或 15s 抑制来「提速」——曾分别造成真踩被误断和自激循环。
- **只有体重没有阻抗**：光脚、双脚贴合电极；脚底过干时秤回传 ADC `[0,0]`。可先微微湿润脚底。
- **PC 与路由器切换**：停掉一端的程序后，还要 `bluetoothctl disconnect <MAC>` 释放宿主 BlueZ 连接，否则另一端扫不到。
- **时区**：Go 版内部固定东八区，不依赖进程 `TZ`；Docker 历史版镜像已设 `TZ=Asia/Shanghai`。
- **体成分口径**：Segal BIA 公式估算，与厂商 App 算法不同，数值仅供趋势参考；体重是直接读取的准确值。

---

## 验证

Go 版 `go/verify_test.go` 包含协议一致性测试：用真实抓包验证解析结果与 Python 版逐字节一致、参考体重编码正确、BIA 计算一致。

```bash
cd go && go test ./...
```

---

## 版权与免责

Copyright 2026 Scott Zheng (heishanmao).

本项目按 **PolyForm Noncommercial License 1.0.0** 发布：允许个人学习、研究、实验、修改和分发，**禁止商业使用或盈利**。完整条款见 [LICENSE](LICENSE)。

本项目为个人逆向研究产物，与蚂蚁集团、沃莱（Welland）、ICOMON 等厂商无关，未使用其任何专有代码或商标授权。体成分数据为估算，不构成医疗建议。
