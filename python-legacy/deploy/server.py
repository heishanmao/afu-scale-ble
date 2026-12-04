#!/usr/bin/env python3
"""R28S 常驻体脂秤监听器：持续扫描 -> 唤醒即连接 -> 测量 -> 写日志 -> 提供 HTTP 查看。

数据写到 /data/measurements.jsonl（宿主挂载），不上传云端。
"""
from __future__ import annotations

import asyncio
import json
import re
import sys
from datetime import date, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from threading import Thread

import bleak
from bleak import BleakClient, BleakScanner

from advertising import parse_advertisement
from bodycomp import estimate_body_composition
from protocol import Scale27Protocol, UserInfo, encode_time_and_user_info_27

WRITE_UUID = "0000ffb1-0000-1000-8000-00805f9b34fb"
NOTIFY_UUID = "0000ffb2-0000-1000-8000-00805f9b34fb"
DATA_DIR = Path("/data")
LOG = DATA_DIR / "measurements.jsonl"
PROFILES = DATA_DIR / "profiles.json"
SCAN_INTERVAL = 1.5
TARGET_MAC = "aa:bb:cc:dd:ee:ff"  # TODO: 改成你的秤 MAC
WAIT_SECONDS = 75
REFRACTORY = 60  # 成功测量后的冷却，避免同一次唤醒重复记多条
EMPTY_COOLDOWN = 180    # 空测量（只有历史包）后的冷却：拉长让秤有机会睡眠，省电
MAX_MEASUREMENTS = 3    # 一次连接内最多连续测几次（方便连测第二、第三次）
SECOND_MEASURE_WAIT = 90  # 测完后保持连接等待下一次站秤的秒数
LOG_EVERY = 40  # 每 N 轮打印一次心跳，便于确认扫描在跑


def log(msg: str) -> None:
    print(f"[{datetime.now().strftime('%H:%M:%S')}] {msg}", flush=True)


def age_from_birth(birth) -> int | None:
    if not birth:
        return None
    text = str(birth)
    m = re.match(r"(\d{4})\s*年\s*(\d{1,2})\s*月", text)
    digits = (m.group(1) + f"{int(m.group(2)):02d}") if m else re.sub(r"\D", "", text)
    if len(digits) < 6:
        return None
    y, mo = int(digits[:4]), int(digits[4:6])
    d = int(digits[6:8]) if len(digits) >= 8 else 1
    today = date.today()
    a = today.year - y
    if (today.month, today.day) < (mo, d):
        a -= 1
    return a


def age_of(m: dict) -> int:
    if m.get("birth"):
        a = age_from_birth(m["birth"])
        if a is not None:
            return a
    return int(m.get("age", 35))


def load_members() -> list[dict]:
    try:
        return json.loads(PROFILES.read_text(encoding="utf-8")).get("members", [])
    except Exception as e:
        log(f"读取 profiles.json 失败: {e}")
        return []


def last_weight_for(member_id: str) -> float:
    """取该成员最近一次体重，作为下发给秤的参考体重（秤屏幕差值用）。"""
    if not LOG.exists():
        return 0.0
    try:
        for line in reversed(LOG.read_text(encoding="utf-8").splitlines()):
            if not line.strip():
                continue
            rec = json.loads(line)
            if rec.get("member_id") == member_id and rec.get("weight_kg", 0) > 2:
                return float(rec["weight_kg"])
    except Exception as e:
        log(f"读取上次体重失败: {e}")
    return 0.0


def save_record(rec: dict) -> None:
    DATA_DIR.mkdir(parents=True, exist_ok=True)
    with LOG.open("a", encoding="utf-8") as f:
        f.write(json.dumps(rec, ensure_ascii=False) + "\n")
    log(f"已写入记录: {rec['weight_kg']}kg / {rec.get('member_name')}")


def build_record(weights: list[dict], adcs: list[dict], member: dict, device) -> dict | None:
    """从一轮测量的体重/阻抗事件生成记录。"""
    if not weights:
        return None
    candidates = [w for w in weights if w.get("weight_kg", 0) > 2]
    stable = [w for w in candidates if w.get("stable")]
    final_w = stable[-1] if stable else (candidates[-1] if candidates else weights[-1])
    final_a = adcs[-1] if adcs else None

    rec = {
        "time": datetime.now().isoformat(timespec="seconds"),
        "source": "r28s-ble",
        "device": device.address,
        "member_id": member["id"],
        "member_name": member["name"],
        "profile_snapshot": {"sex": member["sex"], "birth": member.get("birth"),
                             "age": age_of(member), "height": member["height"]},
        "weight_kg": round(final_w["weight_kg"], 2),
        "stable": final_w.get("stable"),
        "battery": final_w.get("battery"),
        "adcs": final_a.get("adcs") if final_a else None,
        "impedance": final_a.get("impendences") if final_a else None,
    }
    body = estimate_body_composition(
        weight_kg=rec["weight_kg"], height_cm=member["height"], age=age_of(member),
        sex=member["sex"], impendences=rec["impedance"],
    )
    if body and rec["impedance"]:
        rec["body_estimation"] = body
        rec["bmi"] = round(rec["weight_kg"] / ((member["height"] / 100) ** 2), 1)
    elif not rec["impedance"]:
        rec["note"] = "阻抗未抓到（脚底过干或站姿），仅记录体重"
    return rec


async def measure_session(device, parsed, members: list[dict]) -> list[dict]:
    """一次连接内可连续测多次：测完保持连接，有人再站就继续记，超时才断开。"""
    member = next((m for m in members if m.get("address", "").lower() == device.address.lower()), None)
    if member is None:
        member = members[0] if members else {"id": "me", "name": "Me", "sex": "male", "height": 170, "birth": "199001"}

    proto = Scale27Protocol()
    weights: list[dict] = []
    adcs: list[dict] = []
    stable_seen = asyncio.Event()
    live_weight_seen = asyncio.Event()
    off_scale_seen = asyncio.Event()  # 收到小重量（人下秤），允许触发下一轮
    on_scale = False

    def on_notify(_char, data: bytearray) -> None:
        nonlocal on_scale
        raw_hex = bytes(data).hex().upper()
        capture_path = DATA_DIR / "raw_packets.jsonl"
        try:
            with capture_path.open("a", encoding="utf-8") as cf:
                cf.write(json.dumps({"t": datetime.now().isoformat(timespec="milliseconds"),
                                     "hex": raw_hex, "len": len(data)}, ensure_ascii=False) + "\n")
        except Exception:
            pass
        for event in proto.feed(bytes(data)).events:
            kind = event.get("kind")
            if kind == "weight" and event.get("weight_kg"):
                w = event.get("weight_kg", 0)
                weights.append(event)
                if w > 2:
                    live_weight_seen.set()
                    on_scale = True
                elif on_scale and w < 2:
                    # 人下秤了：清掉上一轮残留，允许下一次站秤触发新测量
                    off_scale_seen.set()
                if event.get("stable") and w > 2:
                    stable_seen.set()
            elif kind == "adc" and event.get("adcs"):
                if any(float(x) > 1 for x in event["adcs"]):
                    adcs.append(event)
            elif kind == "history":
                pass  # 历史包只存原始文件，不刷屏
            elif kind == "unknown":
                log(f"  [未知包] {event.get('payload')}")

    records: list[dict] = []
    async with BleakClient(device, timeout=20.0) as client:
        log(f"已连接 {device.address}，等待站秤（成员: {member['name']}）...")
        await client.start_notify(NOTIFY_UUID, on_notify)
        device_type = parsed.protocol_device_type if parsed is not None else 39
        protocol_ver = (parsed.protocol_ver if parsed is not None else 1) or 0
        user_age = age_of(member)
        ref_weight = last_weight_for(member["id"])
        packets = encode_time_and_user_info_27(
            device_type=device_type, protocol_ver=protocol_ver,
            user=UserInfo.from_dict({**member, "age": user_age}),
            profile_weight=ref_weight,
        )
        for p in packets:
            await client.write_gatt_char(WRITE_UUID, p, response=False)
            await asyncio.sleep(0.08)
        log(f"已下发用户资料（age={user_age}, 参考体重={ref_weight}kg）")

        for round_idx in range(MAX_MEASUREMENTS):
            if round_idx > 0:
                # 下一轮：先等人下秤，再等重新站上去
                weights.clear()
                adcs.clear()
                stable_seen.clear()
                live_weight_seen.clear()
                off_scale_seen.clear()
                on_scale = False
                log(f"保持连接，等待第 {round_idx + 1} 次测量（{SECOND_MEASURE_WAIT}s）...")
                try:
                    await asyncio.wait_for(off_scale_seen.wait(), timeout=10)
                    log("检测到下秤，等待再次站上 ...")
                except asyncio.TimeoutError:
                    pass  # 没看到下秤包也继续等站秤
                live_weight_seen.clear()
                # 用本次会话刚测完的体重更新参考体重，让秤屏幕的差值基于上一次。
                # 注意：records 此时还没落盘（save_record 在 measure_session 返回后才执行），
                # 不能再用 last_weight_for() 从日志读，否则会拿到连接前的旧体重。
                ref_weight = records[-1]["weight_kg"] if records else last_weight_for(member["id"])
                packets = encode_time_and_user_info_27(
                    device_type=device_type, protocol_ver=protocol_ver,
                    user=UserInfo.from_dict({**member, "age": user_age}),
                    profile_weight=ref_weight,
                )
                for p in packets:
                    await client.write_gatt_char(WRITE_UUID, p, response=False)
                    await asyncio.sleep(0.08)
                log(f"已更新参考体重={ref_weight}kg（第 {round_idx + 1} 次）")

            try:
                await asyncio.wait_for(live_weight_seen.wait(),
                                       timeout=30 if round_idx == 0 else SECOND_MEASURE_WAIT)
            except asyncio.TimeoutError:
                if round_idx == 0:
                    log("30s 内只有历史包，判定无人测量，断开让秤休眠")
                else:
                    log(f"{SECOND_MEASURE_WAIT}s 内没有再次站秤，断开让秤休眠")
                break

            try:
                await asyncio.wait_for(stable_seen.wait(), timeout=40)
                log("体重已稳定，再等 18s 抓阻抗 ...")
            except asyncio.TimeoutError:
                log("等待体重稳定超时")

            for _ in range(18):
                if adcs:
                    break
                await asyncio.sleep(1)

            rec = build_record(weights, adcs, member, device)
            if rec:
                records.append(rec)
                log(f"第 {round_idx + 1} 次记录: {rec['weight_kg']}kg")
            await asyncio.sleep(2)  # 缓冲，避免下秤瞬间的小重量混入

        try:
            await client.stop_notify(NOTIFY_UUID)
        except Exception:
            pass

    return records


async def watcher() -> None:
    last_seen = 0.0
    current_cooldown = REFRACTORY
    ticks = 0
    log("监听器启动，持续扫描体脂秤 ...")
    while True:
        try:
            # 用 discover() 主动扫描：比长驻回调更不容易漏掉短广播窗口
            devices = await BleakScanner.discover(timeout=SCAN_INTERVAL)
            ticks += 1
            if ticks % LOG_EVERY == 0:
                log(f"心跳：第 {ticks} 轮扫描，本轮发现 {len(devices)} 个 BLE 设备")
            found = {}
            for d in devices:
                name = (d.name or "").lower()
                is_target = d.address.lower() == TARGET_MAC or "afu-wl" in name
                if is_target:
                    # discover() 返回的 device 没有广播数据，parsed 传 None，连接时跳过资料下发
                    # 但我们有 profile 缓存，仍可用已知 device_type=39/protocol_ver=1 下发
                    found[d.address] = (d, None)
            now = asyncio.get_event_loop().time()
            if found and now - last_seen > current_cooldown:
                for addr, (dev, parsed) in found.items():
                    log(f"发现秤 {addr} ({dev.name})，开始测量")
                    recs = await measure_session(dev, parsed, load_members())
                    last_seen = asyncio.get_event_loop().time()
                    if recs:
                        for rec in recs:
                            save_record(rec)
                        current_cooldown = REFRACTORY
                        log(f"本轮共记录 {len(recs)} 次测量")
                        break
                    # 空测量（只有历史包、没人站）拉长冷却，避免秤被反复唤醒空转耗电
                    current_cooldown = EMPTY_COOLDOWN
                    log(f"本次无人测量，冷却 {EMPTY_COOLDOWN}s 让秤睡眠省电")
        except asyncio.CancelledError:
            raise
        except Exception as e:
            log(f"扫描异常: {e}")
            await asyncio.sleep(2)


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path.startswith("/api/data"):
            rows = []
            if LOG.exists():
                for line in LOG.read_text(encoding="utf-8").splitlines():
                    if line.strip():
                        try:
                            rows.append(json.loads(line))
                        except json.JSONDecodeError:
                            pass
            body = json.dumps({"members": load_members(), "rows": rows}, ensure_ascii=False).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Access-Control-Allow-Origin", "*")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        elif self.path.startswith("/health"):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
        else:
            page = self.make_page()
            body = page.encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("Cache-Control", "no-store, no-cache, must-revalidate")
            self.send_header("Pragma", "no-cache")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    def make_page(self) -> str:
        return """<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<title>体脂秤实时数据 · R28S</title>
<script src="https://cdn.jsdelivr.net/npm/chart.js@4.4.1/dist/chart.umd.min.js"></script>
<style>body{font-family:-apple-system,"Segoe UI","Microsoft YaHei",sans-serif;margin:20px;color:#222;background:#fafafa}
h1{font-size:20px}.note{color:#888;font-size:12px}.card{background:#fff;border:1px solid #e5e5e5;border-radius:10px;padding:16px;margin-bottom:14px}
table{border-collapse:collapse;width:100%;font-size:13px}th,td{border-bottom:1px solid #eee;padding:7px;text-align:left}th{background:#f5f5f5}
.chart{height:260px}
#result{display:none;position:fixed;inset:0;background:rgba(0,0,0,.55);z-index:10;align-items:center;justify-content:center}
#result .box{background:#fff;border-radius:16px;padding:36px 48px;text-align:center;min-width:300px}
#result .label{font-size:15px;color:#777}
#result .big{font-size:54px;font-weight:500;margin:10px 0}
#result .unit{font-size:18px;color:#999;margin-left:4px}
#result .sub{font-size:13px;color:#888;margin-top:8px}
#result .dots{font-size:20px;color:#ccc;letter-spacing:8px;margin-top:16px}
#result .dot.on{color:#2563eb}</style></head><body>
<h1>体脂秤实时数据</h1><p class="note">R28S 常驻监听 · 踩一下秤即自动记录 · <a href="/api/data">原始数据</a> · <span style="color:#aaa">v2 含差值轮播</span></p>
<div class="card"><div class="chart"><canvas id="c"></canvas></div></div>
<div class="card"><table><thead><tr><th>时间</th><th>成员</th><th>体重(kg)</th><th>差值(kg)</th><th>阻抗(Ω)</th><th>体脂(%)</th><th>BMI</th></tr></thead><tbody id="tb"></tbody></table></div>
<div id="result"><div class="box">
 <div class="label" id="rlabel"></div>
 <div class="big"><span id="rval"></span><span class="unit" id="runit"></span></div>
 <div class="sub" id="rsub"></div>
 <div class="dots" id="rdots"></div>
</div></div>
<script>
let chart=null, lastTime=null, timer=null;
const STEPS=[
 {k:'weight_kg', label:'体重', unit:'kg', get:(r)=>r.weight_kg, sub:(r)=>r.stable?'读数已稳定':'测量中'},
 {k:'weight_delta', label:'体重差值', unit:'kg', get:(r)=>r.weight_delta,
    fmt:(v)=>(v>0?'+':'')+v.toFixed(2),
    sub:(r)=>r.weight_delta>0?'比上次增加':r.weight_delta<0?'比上次减少':'与上次持平'},
 {k:'body_fat_percent', label:'体脂率', unit:'%', get:(r)=>r.body_estimation&&r.body_estimation.body_fat_percent, sub:(r)=>'本地 BIA 估算'},
 {k:'bmi', label:'BMI', unit:'', get:(r)=>r.bmi, sub:(r)=>r.bmi? (r.bmi<18.5?'偏瘦':r.bmi<24?'正常':r.bmi<28?'偏重':'肥胖'):''},
 {k:'muscle_mass_kg', label:'肌肉量', unit:'kg', get:(r)=>r.body_estimation&&r.body_estimation.muscle_mass_kg, sub:(r)=>'本地 BIA 估算'}
];
function showResult(r){
 const box=document.getElementById('result');
 const steps=STEPS.filter(s=>{const v=s.get(r); return v!==undefined&&v!==null;});
 let i=0;
 function render(){
  const s=steps[i]; const v=s.get(r);
  document.getElementById('rlabel').textContent=(r.member_name||'')+' · '+s.label;
  document.getElementById('rval').textContent=s.fmt?s.fmt(v):v;
  document.getElementById('runit').textContent=s.unit;
  document.getElementById('rsub').textContent=s.sub(r);
  document.getElementById('rdots').innerHTML=steps.map((_,j)=>'<span class="dot'+(j===i?' on':'')+'">●</span>').join('');
  i=(i+1)%steps.length;
 }
 render(); box.style.display='flex';
 if(timer)clearInterval(timer); timer=setInterval(render,1800);
 setTimeout(()=>{box.style.display='none'; if(timer)clearInterval(timer);}, steps.length*1800+2500);
}
async function load(){
 const r=await fetch('/api/data'); const d=await r.json();
 const rows=d.rows.slice().reverse();
 // 差值 = 本次体重 - 同一成员上一次体重（rows 为新→旧，往后找第一条同成员记录）
 rows.forEach((x,i)=>{
   let prev=null;
   for(let j=i+1;j<rows.length;j++){ if(rows[j].member_id===x.member_id){prev=rows[j];break;} }
   x.weight_delta = prev? Math.round((x.weight_kg-prev.weight_kg)*100)/100 : null;
 });
 document.getElementById('tb').innerHTML=rows.map(x=>{const b=x.body_estimation||{};
  const dl=(x.weight_delta===null||x.weight_delta===undefined)?'-':((x.weight_delta>0?'+':'')+x.weight_delta.toFixed(2));
  return '<tr><td>'+x.time+'</td><td>'+(x.member_name||'')+'</td><td>'+x.weight_kg+'</td><td>'+dl+'</td><td>'+((x.impedance||[]).join('/')||'-')+'</td><td>'+(b.body_fat_percent??'-')+'</td><td>'+(x.bmi??'-')+'</td></tr>';}).join('');
 const labels=rows.map(x=>x.time.slice(5,16));
 if(chart)chart.destroy();
 chart=new Chart(document.getElementById('c'),{type:'line',data:{labels,datasets:[{label:'体重 kg',data:rows.map(x=>x.weight_kg),borderColor:'#2563eb',tension:.3,pointRadius:4}]},
  options:{responsive:true,maintainAspectRatio:false,plugins:{legend:{position:'bottom'}}}});
 if(rows.length){const t=rows[0].time; if(lastTime!==null && t!==lastTime) showResult(rows[0]); lastTime=t;}
}
load(); setInterval(load,3000);
</script></body></html>"""

    def log_message(self, *args):
        pass


def main() -> None:
    DATA_DIR.mkdir(parents=True, exist_ok=True)
    if not PROFILES.exists():
        PROFILES.write_text(json.dumps({"members": [
            {"id": "me", "name": "Me", "sex": "male", "birth": "199001", "height": 170,
             "address": "AA:BB:CC:DD:EE:FF"}
        ]}, ensure_ascii=False, indent=2), encoding="utf-8")

    def http_server():
        ThreadingHTTPServer(("0.0.0.0", 8099), Handler).serve_forever()

    Thread(target=http_server, daemon=True).start()
    log("HTTP 查看页已启动: http://<router-ip>:8099")
    asyncio.run(watcher())


if __name__ == "__main__":
    main()
