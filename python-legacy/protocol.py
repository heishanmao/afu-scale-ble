from __future__ import annotations

import re
from dataclasses import dataclass
from datetime import date, datetime
from typing import Any


PACKET_WEIGHT = 213
PACKET_ADC = 214
PACKET_HISTORY = 216
PACKET_SETTING = 223


def get_bit(value: int, bit: int) -> int:
    return 1 if value & (1 << bit) else 0


def set_bit(value: int, bit: int) -> int:
    return value | (1 << bit)


def _u16(data: bytes, offset: int) -> int:
    return int.from_bytes(data[offset : offset + 2], "big", signed=False)


def _u32(data: bytes, offset: int) -> int:
    return int.from_bytes(data[offset : offset + 4], "big", signed=False)


def _get_int(value: float) -> int:
    return int(value + 1.0) if int(value * 10.0) % 10 >= 9 else int(value)


def _gunit_general(value: float, division: int, precision: int) -> float:
    if division == 0:
        scaled = int((_get_int(value * 1000.0) + 5) / 10.0)
        return scaled / 100.0
    if division == 1:
        raw = _get_int(value * 1000.0)
        if raw % 10 == 9:
            raw += 10
        scaled = int(raw / 10.0)
        if scaled % 2:
            scaled += 1
        return scaled / 100.0
    if division == 2:
        raw = int((_get_int(value * 1000.0) + 20) / 10.0)
        scaled = ((raw // 10) * 10) + 5 if raw % 10 >= 5 else (raw // 10) * 10
        return scaled / 100.0
    if division == 3:
        scaled = int((_get_int(value * 100.0) + 5) / 10.0)
        return scaled / 10.0
    if division == 4:
        raw = _get_int(value * 100.0)
        if raw % 10 == 9:
            raw += 10
        scaled = int(raw / 10.0)
        if scaled % 2:
            scaled += 1
        return scaled / 10.0
    return round(value, precision)


def g2kg_general(grams: int | float, division: int, precision: int) -> float:
    return _gunit_general(float(grams) / 1000.0, division, precision)


def g2lb_general(grams: int | float, division: int, precision: int) -> float:
    return _gunit_general(float(grams) * 0.0022046, division, precision)


def float2int(value: float, precision: int) -> int:
    factor = 10 ** (precision + 1)
    scaled = int(value * factor)
    if value * factor - scaled >= 0.8:
        scaled += 10
    return scaled // 10


def _weight_fields(encoded: int, overrides: dict[str, int] | None = None) -> dict[str, Any]:
    overrides = overrides or {}
    grams = encoded & 0x3FFFF
    kg_division = overrides.get("kg_division", (encoded & 0x1C0000) >> 18)
    lb_division = overrides.get("lb_division", (encoded & 0xE00000) >> 21)
    precision_kg = 2 if kg_division in (0, 1, 2) else 1
    precision_lb = 2 if lb_division in (0, 1, 2) else 1
    weight_lb = g2lb_general(grams, lb_division, precision_lb)
    return {
        "has_temperature": get_bit(encoded, 28),
        "precision_kg": precision_kg,
        "precision_lb": precision_lb,
        "weight_g": grams,
        "kg_scale_division": kg_division,
        "lb_scale_division": lb_division,
        "weight_kg": g2kg_general(grams, kg_division, precision_kg),
        "weight_lb": weight_lb,
        "weight_st": int(weight_lb / 14.0),
        "weight_st_lb": weight_lb - (int(weight_lb / 14.0) * 14),
        "state": get_bit(encoded, 31),
        "dianji": get_bit(encoded, 24),
        "supportHr": get_bit(encoded, 25),
        "supportPh": get_bit(encoded, 26),
        "supportZx": get_bit(encoded, 27),
    }


def normalize_impendences(adcs: list[float], weight_kg: float | int | None) -> list[float]:
    if len(adcs) == 5:
        return [round(float(value), 2) for value in (adcs[4], adcs[0], adcs[1], adcs[2], adcs[3])]

    normalized: list[float] = []
    weight = float(weight_kg or 0.0)
    for value in adcs:
        adjusted = float(value)
        if adjusted >= 1500.0 and weight > 0.0:
            adjusted = (((adjusted - 1000.0) + ((weight * 10.0) * -0.4)) / 0.6) / 10.0
        normalized.append(round(adjusted, 2))
    return normalized


@dataclass(slots=True)
class FeedResult:
    status: str
    frame: bytes | None
    events: list[dict[str, Any]]


class Scale27Protocol:
    def __init__(self) -> None:
        self._packets: list[bytes] = []

    def feed(self, data: bytes) -> FeedResult:
        self._packets.append(bytes(data))
        status, frame = self._assemble(self._packets)
        if status in {"perfect", "error", "verify_error"}:
            self._packets.clear()
        if status != "perfect" or frame is None:
            return FeedResult(status=status, frame=frame, events=[])
        return FeedResult(status=status, frame=frame, events=self.decode(frame))

    def _assemble(self, packets: list[bytes]) -> tuple[str, bytes | None]:
        if not packets:
            return "imperfect", None
        first = packets[0]
        if len(first) < 20:
            return "imperfect", None

        seq_or_flags = first[1] & 0xFF
        if get_bit(seq_or_flags, 7):
            return "error", None

        body18 = first[2:20]
        checksum = sum(body18[:17]) & 0x1F
        checksum_byte = body18[17]
        status = "perfect" if checksum == (checksum_byte & 0x1F) else "verify_error"
        packet_type = body18[16]
        group_index = (checksum_byte & 0xE0) >> 5

        if packet_type == PACKET_SETTING and body18[0] == 6:
            if len(packets) != 5:
                return "imperfect", None
            combined = bytearray(128)
            last_group = group_index
            for index, packet in enumerate(packets):
                if len(packet) < 18:
                    return "imperfect", None
                marker = packet[3]
                last_group = (marker & 0xF0) >> 4
                if (marker & 0x0F) != index:
                    return "error", None
                combined[index * 14 : index * 14 + 14] = packet[4:18]
            frame = bytearray([packet_type, seq_or_flags])
            frame += (67).to_bytes(2, "big")
            frame += bytes([6, last_group])
            frame += combined[:64]
            frame += bytes([group_index])
            return status, bytes(frame)

        frame = bytearray([packet_type, seq_or_flags])
        frame += (17).to_bytes(2, "big")
        frame += body18[:16]
        frame += bytes([group_index])
        return status, bytes(frame)

    def decode(self, frame: bytes) -> list[dict[str, Any]]:
        if len(frame) < 4:
            return []
        packet_type = frame[0]
        device_type = frame[1]
        length = _u16(frame, 2)
        payload = bytes([device_type]) + frame[4 : 4 + length]

        if packet_type == PACKET_WEIGHT:
            events = self._decode_weight(payload)
        elif packet_type == PACKET_ADC:
            events = self._decode_adc(payload)
        elif packet_type == PACKET_HISTORY:
            events = self._decode_history(payload)
        elif packet_type == PACKET_SETTING:
            events = self._decode_setting(payload)
        else:
            events = [{"kind": "unknown", "payload": payload.hex().upper()}]

        for event in events:
            event["package_type"] = packet_type
            event["device_type"] = device_type
        return events

    def _decode_weight(self, payload: bytes) -> list[dict[str, Any]]:
        if len(payload) < 8:
            return []
        encoded = _u32(payload, 1)
        mode = payload[5]
        event: dict[str, Any] = {"kind": "weight", "mode": mode}

        if mode == 1 and len(payload) >= 9:
            event["calibrationMode"] = payload[6]
            event["charging"] = get_bit(payload[7], 7)
            event["battery"] = payload[7] & 0x7F
            event["over_weight"] = payload[8]
        elif mode == 2 and len(payload) >= 11:
            bits = _u32(payload, 6)
            event["support_funs"] = [bit for bit in range(32) if get_bit(bits, bit)]
            event["charging"] = get_bit(payload[10], 7)
            event["battery"] = payload[10] & 0x7F

        event.update(_weight_fields(encoded))
        event["alg_type"] = payload[-2] if len(payload) >= 2 else 0
        event["unit"] = payload[-1] if payload else 0
        event["stable"] = bool(event["state"])
        return [event]

    def _decode_adc(self, payload: bytes) -> list[dict[str, Any]]:
        if len(payload) < 5 or get_bit(payload[0], 7):
            return []
        count = payload[1]
        offset = 3
        adcs: list[float] = []
        for _ in range(count):
            if offset + 2 > len(payload):
                return []
            adcs.append(float(_u16(payload, offset)))
            offset += 2
        if offset >= len(payload):
            return []
        mode = payload[offset]
        offset += 1

        event: dict[str, Any] = {"kind": "adc", "mode": mode, "adcs": adcs}
        if mode == 1 and offset + 4 <= len(payload):
            event.update(_weight_fields(_u32(payload, offset)))
        if "weight_kg" in event:
            event["impendences"] = normalize_impendences(adcs, event.get("weight_kg"))
        event["alg_type"] = payload[-2] if len(payload) >= 2 else 0
        event["unit"] = payload[-1] if payload else 0
        return [event]

    def _decode_history(self, payload: bytes) -> list[dict[str, Any]]:
        if len(payload) < 10:
            return []
        event: dict[str, Any] = {"kind": "history"}
        offset = 0
        device_type = payload[offset]
        offset += 1

        if device_type != 42:
            if offset + 9 > len(payload):
                return []
            history_type = payload[offset]
            offset += 1
            event["history_type"] = history_type
            event["time"] = _u32(payload, offset)
            offset += 4
            event["weight"] = _weight_fields(_u32(payload, offset))
            offset += 4
            adcs: list[float] = []
            if history_type == 0 and offset + 4 <= len(payload):
                offset += 2
                event["hr"] = payload[offset]
                offset += 1
                count = payload[offset]
                offset += 1
                for _ in range(count):
                    if offset + 2 > len(payload):
                        break
                    adcs.append(float(_u16(payload, offset)))
                    offset += 2
            elif history_type == 2 and offset + 2 <= len(payload):
                event["remainHistoryCount"] = payload[offset]
                offset += 1
                count = payload[offset]
                offset += 1
                for _ in range(count):
                    if offset + 2 > len(payload):
                        break
                    adcs.append(float(_u16(payload, offset)))
                    offset += 2
                event["hr"] = 0
            else:
                for _ in range(2):
                    if offset + 2 > len(payload):
                        break
                    adcs.append(float(_u16(payload, offset)))
                    offset += 2
                offset += 2
            event["adcs"] = adcs
            if offset + 2 <= len(payload):
                event["alg_type"] = payload[offset]
                event["unit"] = payload[offset + 1]
        else:
            if offset + 14 > len(payload):
                return []
            event["time"] = _u32(payload, offset)
            offset += 4
            event["weight"] = _weight_fields(_u32(payload, offset))
            offset += 4
            event["adcs"] = [float(_u16(payload, offset))]
            offset += 2
            offset += 4
            event["hr"] = payload[offset]
            offset += 1
            if offset + 2 <= len(payload):
                event["alg_type"] = payload[offset]
                event["unit"] = payload[offset + 1]
        return [event]

    def _decode_setting(self, payload: bytes) -> list[dict[str, Any]]:
        if len(payload) < 2:
            return []
        event: dict[str, Any] = {"kind": "setting", "operate_type": payload[1]}
        if payload[1] == 6 and len(payload) >= 67:
            event["signIndex"] = payload[2]
            event["sign"] = payload[3:67].hex().upper()
        return [event]


def age_from_birth(birth: Any) -> int | None:
    """从出生日期算周岁；支持 199109 / 1991-09 / 1991-09-15 / 1991年9月。"""
    if not birth:
        return None
    text = str(birth)
    m = re.match(r"(\d{4})\s*年\s*(\d{1,2})\s*月", text)
    digits = (m.group(1) + f"{int(m.group(2)):02d}") if m else re.sub(r"\D", "", text)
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


@dataclass(slots=True)
class UserInfo:
    age: int
    height: int
    sex: str
    unit: int = 0

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> "UserInfo":
        age = data.get("age")
        if age is None and data.get("birth"):
            age = age_from_birth(data["birth"])
        return cls(
            age=int(age or 0),
            height=int(data.get("height", 172)),
            sex=str(data.get("sex", data.get("gender", "unknown"))),
            unit=_unit_value(data.get("unit", 0)),
        )

    @property
    def sex_value_for_27(self) -> int:
        normalized = self.sex.lower()
        return 1 if normalized in {"male", "m", "man", "男"} else 2


def _unit_value(value: Any) -> int:
    if isinstance(value, int):
        return value
    normalized = str(value).strip().lower()
    units = {"kg": 0, "kilogram": 0, "lb": 1, "lbs": 1, "pound": 1, "st": 2, "jin": 3, "斤": 3}
    return units.get(normalized, 0)


def _local_utc_offset_seconds() -> int:
    offset = datetime.now().astimezone().utcoffset()
    return int(offset.total_seconds()) if offset is not None else 0


def _split_outgoing(payload19: bytes) -> bytes:
    data = bytearray(payload19)
    if len(data) < 19:
        data.extend(b"\x00" * (19 - len(data)))
    checksum = sum(data[2:19]) & 0xFF
    data.append(checksum)
    return bytes(data)


def _default_function_flags() -> int:
    flags = 0
    flags = set_bit(flags, 0)  # impedance/body-fat measurement
    flags = set_bit(flags, 1)
    return flags


def encode_time_and_user_info_27(*, device_type: int, protocol_ver: int, user: UserInfo,
                                 profile_weight: float = 0.0,
                                 target_weight_value: float = 0.0) -> list[bytes]:
    """下发时间+用户资料。

    profile_weight = 该成员上次体重（参考体重）。秤屏幕的「差值」用它来算，
    写 0 会让秤认为上次是 0kg，屏幕就不会正确显示体重差值。
    target_weight_value = 目标体重，可选。
    """
    now = int(datetime.now().timestamp())
    utc_quarters = int(_local_utc_offset_seconds() / 900) & 0xFF
    user_index = 1
    profile_weight = float(profile_weight or 0.0)
    target_weight_value = float(target_weight_value or 0.0)
    people_type = 0

    weight = float2int(profile_weight, 2)
    if protocol_ver in (1, 2) and people_type == 1:
        weight = set_bit(weight, 15)

    target_weight = float2int(target_weight_value, 2)
    function_flags = _default_function_flags()

    payload = bytearray()
    payload.append(0xAC)
    payload.append(device_type & 0xFF)
    payload += now.to_bytes(4, "big", signed=False)
    payload.append(utc_quarters)
    payload.append(user.unit & 0xFF)
    payload.append(user_index & 0xFF)
    payload.append(user.height & 0xFF)
    payload += weight.to_bytes(2, "big", signed=False)
    payload.append(user.age & 0xFF)
    payload.append(user.sex_value_for_27 & 0xFF)
    payload += target_weight.to_bytes(2, "big", signed=False)
    payload.append(function_flags & 0xFF)
    payload.append(0)
    payload.append(0xD0)
    return [_split_outgoing(bytes(payload))]
