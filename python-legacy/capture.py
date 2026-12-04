#!/usr/bin/env python3
"""抓取体脂秤所有原始 BLE 数据包（广播包 + GATT notify），用于逆向体脂/BMI 字段。

把每个字节原样存到 raw_capture.jsonl，不做任何协议解析，避免遗漏字段。
"""
from __future__ import annotations

import argparse
import asyncio
import json
import sys
from datetime import datetime
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from bleak import BleakClient, BleakScanner

from advertising import parse_advertisement
from protocol import UserInfo, encode_time_and_user_info_27
from read import member_age

TARGET = "aa:bb:cc:dd:ee:ff"  # TODO: 改成你的秤 MAC
WRITE_UUID = "0000ffb1-0000-1000-8000-00805f9b34fb"
NOTIFY_UUID = "0000ffb2-0000-1000-8000-00805f9b34fb"
OUT = HERE / "raw_capture.jsonl"

profile = json.loads((HERE / "profiles.json").read_text(encoding="utf-8"))["members"][0]


def ts() -> str:
    return datetime.now().isoformat(timespec="milliseconds")


def save(rec: dict) -> None:
    with OUT.open("a", encoding="utf-8") as f:
        f.write(json.dumps(rec, ensure_ascii=False) + "\n")


async def main(args: argparse.Namespace) -> None:
    scan_secs = args.scan_secs
    daemon = args.daemon
    print("=" * 60)
    print(f"原始抓包模式 · 输出 {OUT}" + (" · 常驻模式" if daemon else ""))
    print("请踩醒秤并光脚站上去保持 15 秒")
    print("=" * 60, flush=True)

    found: dict[str, object] = {}
    adv_count = 0

    def on_detection(device, adv):
        nonlocal adv_count
        if device.address.lower() != TARGET:
            return
        adv_count += 1
        md = {str(k): bytes(v).hex().upper() for k, v in (adv.manufacturer_data or {}).items()}
        sd = {str(k): bytes(v).hex().upper() for k, v in (adv.service_data or {}).items()}
        parsed = parse_advertisement(device, adv)
        save({"t": ts(), "kind": "adv", "rssi": adv.rssi,
              "name": device.name, "md": md, "sd": sd,
              "services": [str(s) for s in (adv.service_uuids or [])],
              "parsed": parsed.to_dict() if parsed else None})
        found[device.address] = (device, parsed)

    # 常驻模式：反复短扫，直到发现秤
    import time
    deadline = time.monotonic() + (3600 if daemon else scan_secs)
    while not found and time.monotonic() < deadline:
        async with BleakScanner(on_detection):
            await asyncio.sleep(2.0)
        if not daemon:
            break
    print(f"发现 {len(found)} 台目标秤（广播包 {adv_count} 个）", flush=True)
    if not found:
        print("未发现秤")
        return

    device, parsed_adv = list(found.values())[0]
    notify_count = 0
    packets_by_char: dict[str, int] = {}

    def make_handler(char_name: str):
        def handler(_char, data: bytearray) -> None:
            nonlocal notify_count
            notify_count += 1
            hexs = bytes(data).hex().upper()
            packets_by_char[char_name] = packets_by_char.get(char_name, 0) + 1
            save({"t": ts(), "kind": "notify", "char": char_name,
                  "len": len(data), "hex": hexs})
            if notify_count <= 8 or notify_count % 20 == 0:
                print(f"  [{char_name}] #{notify_count}: {hexs}", flush=True)
        return handler

    async with BleakClient(device, timeout=20.0) as client:
        # 枚举所有服务和特征，并订阅全部可通知特征（避免漏掉 1530 上的隐藏数据）
        notify_uuids: list[str] = []
        try:
            raw_services = client.services.services
            services = raw_services.values() if hasattr(raw_services, "values") else raw_services
            for s in services:
                print(f"  服务 {s.uuid}", flush=True)
                for c in s.characteristics:
                    props = list(c.properties)
                    print(f"    特征 {c.uuid} 属性={props}", flush=True)
                    if "notify" in props or "indicate" in props:
                        notify_uuids.append(str(c.uuid))
        except Exception as e:
            print(f"  列服务失败: {e}", flush=True)

        print("已连接 —— 请现在光脚站上秤，保持 15 秒", flush=True)
        for uuid in dict.fromkeys(notify_uuids):
            label = uuid.split("-")[0][-4:]
            try:
                await client.start_notify(uuid, make_handler(label))
                print(f"  已订阅通知 {uuid}", flush=True)
            except Exception as e:
                print(f"  订阅 {uuid} 失败: {e}", flush=True)
        if NOTIFY_UUID.lower() not in [u.lower() for u in dict.fromkeys(notify_uuids)]:
            await client.start_notify(NOTIFY_UUID, make_handler("ffb2"))
            print(f"  已订阅兜底通知 {NOTIFY_UUID}", flush=True)

        # birth 不会自动进协议层，统一在这里注入动态年龄
        user = UserInfo.from_dict({**profile, "age": member_age(profile)})
        packets = encode_time_and_user_info_27(
            device_type=39, protocol_ver=1, user=user)
        for p in packets:
            await client.write_gatt_char(WRITE_UUID, p, response=False)
            await asyncio.sleep(0.08)
        print(f"已下发用户资料(age={member_age(profile)}): {packets[0].hex().upper()}", flush=True)
        print(f"等待 {args.wait:.0f}s 收取完整测量包（体重/阻抗）...", flush=True)
        await asyncio.sleep(args.wait)
        for uuid in dict.fromkeys(notify_uuids + [NOTIFY_UUID]):
            try:
                await client.stop_notify(uuid)
            except Exception:
                pass

    print("=" * 60)
    print(f"抓包完成：广播 {adv_count} 个，notify {notify_count} 个")
    print("按特征分组:")
    for char, n in sorted(packets_by_char.items(), key=lambda x: -x[1]):
        print(f"  {char}: {n} 个")
    print(f"原始数据已存: {OUT}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description="体脂秤原始 BLE 抓包")
    parser.add_argument("scan_secs", nargs="?", type=float, default=15.0,
                        help="非 daemon 模式最长等待秤出现的秒数")
    parser.add_argument("--daemon", action="store_true", help="常驻扫描直到发现秤")
    parser.add_argument("--wait", type=float, default=180.0,
                        help="连接后收集数据包的秒数（默认 180）")
    asyncio.run(main(parser.parse_args()))
