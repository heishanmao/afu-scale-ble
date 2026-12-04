#!/usr/bin/env python3
"""蚂蚁阿福 × 沃莱体脂秤 - 本地蓝牙直读

扫描 -> 连接 -> 写入用户资料触发体脂测量 -> 解析体重/阻抗 -> BIA 估算 -> 写 JSONL
数据只存本地，不上传任何云端。
"""
from __future__ import annotations

import argparse
import asyncio
import json
import re
import sys
from datetime import date, datetime
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from bleak import BleakClient, BleakScanner

from advertising import parse_advertisement
from bodycomp import estimate_body_composition
from protocol import Scale27Protocol, UserInfo, encode_time_and_user_info_27

WRITE_UUID = "0000ffb1-0000-1000-8000-00805f9b34fb"
NOTIFY_UUID = "0000ffb2-0000-1000-8000-00805f9b34fb"
LOG_PATH = HERE / "measurements.jsonl"
PROFILE_PATH = HERE / "profile.json"
PROFILES_PATH = HERE / "profiles.json"


def age_from_birth(birth) -> int | None:
    """从出生日期算周岁。支持 199109 / 1991-09 / 1991-09-15 / 1991年9月。"""
    if birth is None or birth == "":
        return None
    text = str(birth)
    chinese = re.match(r"(\d{4})\s*年\s*(\d{1,2})\s*月", text)
    digits = (chinese.group(1) + f"{int(chinese.group(2)):02d}") if chinese else re.sub(r"\D", "", text)
    if len(digits) < 6:
        return None
    year, month = int(digits[:4]), int(digits[4:6])
    day = int(digits[6:8]) if len(digits) >= 8 else 1
    if not (1900 <= year <= 2100 and 1 <= month <= 12 and 1 <= day <= 31):
        return None
    today = date.today()
    age = today.year - year
    if (today.month, today.day) < (month, day):
        age -= 1
    return age


def member_age(member: dict) -> int:
    """优先用 birth 动态算；没有 birth 时退回静态 age。"""
    if member.get("birth"):
        a = age_from_birth(member["birth"])
        if a is not None:
            return a
    return int(member.get("age", 35))


def load_members() -> list[dict]:
    """多人档案：profiles.json 优先，兼容旧的单人 profile.json。"""
    if PROFILES_PATH.exists():
        data = json.loads(PROFILES_PATH.read_text(encoding="utf-8"))
        members = data.get("members", [])
        if members:
            return members
    if PROFILE_PATH.exists():
        p = json.loads(PROFILE_PATH.read_text(encoding="utf-8"))
        return [{"id": "me", "name": "Me", "address": p.get("address", ""),
                 "sex": p.get("sex", "male"), "age": p.get("age", 35),
                 "height": p.get("height", 172)}]
    return [{"id": "me", "name": "Me", "sex": "male", "age": 35, "height": 172}]


def pick_member(members: list[dict], member_id: str | None) -> dict:
    if member_id:
        for m in members:
            if m["id"] == member_id:
                return m
        raise SystemExit(f"找不到成员 id={member_id}，可用: {[m['id'] for m in members]}")
    if len(members) == 1:
        return members[0]
    raise SystemExit(f"检测到 {len(members)} 个成员，请用 --member 指定，例如 --member {members[0]['id']}")


async def ensure_bluetooth_on() -> None:
    """Windows 上蓝牙可能被关掉，尝试用 WinRT 无线电 API 打开（无需管理员）。"""
    if sys.platform != "win32":
        return
    try:
        from winrt.windows.devices.radios import Radio, RadioState

        radios = await Radio.get_radios_async()
        for radio in radios:
            if "bluetooth" in radio.name.lower() and radio.state != RadioState.ON:
                print(f"蓝牙无线电当前关闭，正在打开: {radio.name}")
                await radio.set_state_async(RadioState.ON)
                await asyncio.sleep(1.0)
    except Exception as exc:
        print(f"[提示] 自动开启蓝牙失败: {exc}；若扫描失败请到系统设置手动开启蓝牙。")


async def find_scale(address: str = "", timeout: float = 12.0):
    """扫描目标秤。返回 (bleak_device, parsed_advertisement)。"""
    print(f"扫描 {timeout:.0f}s ... 请轻踩一下体脂秤让它唤醒")
    found = {}

    def on_detection(device, adv):
        parsed = parse_advertisement(device, adv)
        name = (device.name or "").lower()
        if address and device.address.lower() == address.lower():
            found[device.address] = (device, parsed)
        elif "afu-wl" in name or parsed is not None:
            found[device.address] = (device, parsed)

    async with BleakScanner(on_detection):
        await asyncio.sleep(timeout)

    if not found:
        print("未发现体脂秤。确认：① 秤在电脑旁边 ② 已轻踩唤醒 ③ 系统蓝牙已开启")
        return None, None

    devices = list(found.values())
    for dev, parsed in devices:
        info = parsed.to_dict() if parsed else {}
        print(f"  {dev.address} | {dev.name} | subtype={info.get('device_subtype')} "
              f"protocol_ver={info.get('protocol_ver')} rssi={info.get('rssi')}")
    # 优先选有解析结果的
    devices.sort(key=lambda x: x[1] is None)
    return devices[0]


async def read_once(args) -> None:
    await ensure_bluetooth_on()
    members = load_members()
    member = pick_member(members, args.member)
    print(f"当前成员: {member['name']} ({member['sex']} / {member.get('birth') or str(member_age(member))+'岁'} / {member['height']}cm)")
    if member.get("example"):
        print("  [注意] 该成员资料是示例值，体成分估算会不准；请编辑 profiles.json")
    address = args.address or member.get("address", "") or next(
        (m.get("address", "") for m in members if m.get("address")), "")
    device, parsed = await find_scale(address, args.timeout)
    if device is None:
        return

    # profiles.json 用 birth 动态算年龄；协议层只认识 age，必须在这里补上
    user = UserInfo.from_dict({**member, "age": member_age(member)})
    protocol = Scale27Protocol()
    weights: list[dict] = []
    adcs: list[dict] = []
    done = asyncio.Event()

    def on_notify(_char, data: bytearray) -> None:
        result = protocol.feed(bytes(data))
        for event in result.events:
            kind = event.get("kind")
            if kind == "weight" and event.get("weight_kg"):
                weights.append(event)
                state = "stable" if event.get("stable") else "measuring"
                print(f"  体重 {event['weight_kg']:.2f} kg  [{state}]")
            elif kind == "adc" and event.get("adcs"):
                adcs_raw = event["adcs"]
                imp = event.get("impendences") or []
                # 空秤/占位包 ADC 全为 0，忽略；有效阻抗至少要有一个非零值
                if any(float(x) > 1 for x in adcs_raw):
                    adcs.append(event)
                    print(f"  阻抗 ADC={adcs_raw}  换算={imp} Ω")
                    if not done.is_set():
                        done.set()
                else:
                    print(f"  [占位包] ADC={adcs_raw}，等待有效测量 ...")

    print(f"连接 {device.address} ...")
    async with BleakClient(device, timeout=20.0) as client:
        print("已连接。请光脚站上秤并保持稳定 ...")
        await client.start_notify(NOTIFY_UUID, on_notify)

        if parsed is not None:
            packets = encode_time_and_user_info_27(
                device_type=parsed.protocol_device_type,
                protocol_ver=parsed.protocol_ver or 0,
                user=user,
            )
            for packet in packets:
                await client.write_gatt_char(WRITE_UUID, packet, response=False)
                await asyncio.sleep(0.08)
            print("已下发用户资料（触发体脂测量）")
        else:
            print("[提示] 未解析到设备型号，只读取体重，不下发用户资料")

        try:
            await asyncio.wait_for(done.wait(), timeout=args.wait)
        except asyncio.TimeoutError:
            print("等待测量超时（默认 45s）")

        if args.keep:
            print("继续收包 20s（调试模式）...")
            await asyncio.sleep(20)
        try:
            await client.stop_notify(NOTIFY_UUID)
        except Exception:
            pass

    if not weights:
        print("未读到体重数据。请确认站上秤、脚底干燥。")
        return

    # 人下秤后秤还会发小数值，不能取最后一条；优先取最后一个 stable 且合理的体重
    candidates = [w for w in weights if w.get("weight_kg", 0) > 2]
    stable_w = [w for w in candidates if w.get("stable")]
    final_w = stable_w[-1] if stable_w else (candidates[-1] if candidates else weights[-1])
    final_a = adcs[-1] if adcs else None
    record = {
        "time": datetime.now().isoformat(timespec="seconds"),
        "source": "ble-direct",
        "device": device.address,
        "member_id": member["id"],
        "member_name": member["name"],
        "profile_snapshot": {"sex": member["sex"], "birth": member.get("birth"),
                             "age": member_age(member), "height": member["height"]},
        "weight_kg": round(final_w["weight_kg"], 2),
        "stable": final_w.get("stable"),
        "battery": final_w.get("battery"),
        "adcs": final_a.get("adcs") if final_a else None,
        "impedance": final_a.get("impendences") if final_a else None,
    }

    body = estimate_body_composition(
        weight_kg=record["weight_kg"],
        height_cm=member["height"],
        age=member_age(member),
        sex=member["sex"],
        impendences=record["impedance"],
    )
    if body:
        record["body_estimation"] = body
        height_m = member["height"] / 100.0
        record["bmi"] = round(record["weight_kg"] / (height_m * height_m), 1)

    LOG_PATH.parent.mkdir(parents=True, exist_ok=True)
    with LOG_PATH.open("a", encoding="utf-8") as fh:
        fh.write(json.dumps(record, ensure_ascii=False) + "\n")

    print("\n=== 测量结果 ===")
    print(f"体重: {record['weight_kg']:.2f} kg")
    if record["impedance"]:
        print(f"阻抗: {record['impedance']} Ω")
    if body:
        print(f"体脂率(估算): {body.get('body_fat_percent')}%  "
              f"肌肉量(估算): {body.get('muscle_mass_kg')} kg  "
              f"BMI: {record.get('bmi')}")
        print("注: 体成分由本地 BIA 公式估算，与蚂蚁阿福 App 数值可能有偏差。")
    print(f"已追加写入: {LOG_PATH}")


async def scan_only(args) -> None:
    await ensure_bluetooth_on()
    print(f"扫描 {args.timeout:.0f}s ... 请轻踩体脂秤唤醒")
    devices = await BleakScanner.discover(timeout=args.timeout)
    for dev in devices:
        print(f"  {dev.address} | {dev.name}")


def main() -> None:
    parser = argparse.ArgumentParser(description="蚂蚁阿福体脂秤本地直读")
    parser.add_argument("--address", help="体脂秤 MAC 地址（可选，省略则自动扫描）")
    parser.add_argument("--member", help="成员 id（对应 profiles.json；多人时必填）")
    parser.add_argument("--list-members", action="store_true", help="列出所有成员")
    parser.add_argument("--timeout", type=float, default=12.0, help="扫描秒数")
    parser.add_argument("--wait", type=float, default=45.0, help="等待测量秒数")
    parser.add_argument("--keep", action="store_true", help="测量后继续收包 20s（调试）")
    parser.add_argument("--scan", action="store_true", help="只扫描附近 BLE 设备")
    args = parser.parse_args()
    if args.list_members:
        for m in load_members():
            flag = "  [示例值]" if m.get("example") else ""
            birth = m.get('birth') or f"{member_age(m)}岁"
            print(f"{m['id']:<12} {m['name']:<10} {m['sex']} / {birth} / {m['height']}cm{flag}")
        return
    if args.scan:
        asyncio.run(scan_only(args))
    else:
        asyncio.run(read_once(args))


if __name__ == "__main__":
    main()
