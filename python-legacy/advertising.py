from __future__ import annotations

from dataclasses import asdict, dataclass
from typing import Any


SCALE_SERVICE_UUIDS = (
    "0000ffb0-0000-1000-8000-00805f9b34fb",
)
EXPECTED_NAME_PREFIX = "AFU-WL"
EXPECTED_SUBTYPE = 7


@dataclass(slots=True)
class ScaleAdvertisement:
    address: str
    name: str
    rssi: int | None
    services: list[str]
    manufacturer_data: bytes
    actual_mac: str | None
    communication_type: str
    category: int
    device_type: str
    device_subtype: int
    protocol_ver: int | None = None

    def to_dict(self) -> dict[str, Any]:
        data = asdict(self)
        data["manufacturer_data"] = self.manufacturer_data.hex().upper()
        data["protocol_device_type"] = self.protocol_device_type
        return data

    @property
    def protocol_device_type(self) -> int:
        if self.communication_type == "connect":
            return self.device_subtype | 0x20
        return self.device_subtype | 0xA0


def _uuid16_from_uuid(uuid: str) -> int | None:
    normalized = uuid.lower()
    if len(normalized) >= 8 and normalized[4:8] == "0000":
        return None
    if normalized.startswith("0000") and "-0000-1000-8000-00805f9b34fb" in normalized:
        try:
            return int(normalized[4:8], 16)
        except ValueError:
            return None
    if len(normalized) == 4:
        try:
            return int(normalized, 16)
        except ValueError:
            return None
    return None


def _mac_from_manufacturer(data: bytes) -> str | None:
    if len(data) < 8 or data[0] != 0xAC:
        return None
    mac_bytes = data[2:8][::-1]
    return ":".join(f"{b:02X}" for b in mac_bytes)


def _manufacturer_candidates(advertisement_data: Any) -> list[bytes]:
    candidates: list[bytes] = []

    manufacturer_data = getattr(advertisement_data, "manufacturer_data", None) or {}
    for company_id, payload in manufacturer_data.items():
        try:
            prefix = int(company_id).to_bytes(2, "little", signed=False)
        except (OverflowError, ValueError, TypeError):
            continue
        candidates.append(prefix + bytes(payload))

    service_data = getattr(advertisement_data, "service_data", None) or {}
    for uuid, payload in service_data.items():
        uuid16 = _uuid16_from_uuid(str(uuid))
        if uuid16 is None:
            continue
        key_hex = f"{uuid16:04X}"
        if "AC" not in key_hex:
            continue
        reconstructed = uuid16.to_bytes(2, "little", signed=False) + bytes(payload)
        if "2C" in key_hex:
            defaults = bytes([0x33, 0x91, 0x1E, 0x1A, 0x0A, 0x01, 0xFF, 0x00, 0x00, 0x44, 0x00])
            body = bytes(payload)
            if len(body) <= 6:
                reconstructed = uuid16.to_bytes(2, "little") + body + defaults
            elif len(body) > 6 and body[6] == 0:
                reconstructed = uuid16.to_bytes(2, "little") + body[:6] + defaults
        candidates.append(reconstructed)

    return candidates


def parse_advertisement(device: Any, advertisement_data: Any) -> ScaleAdvertisement | None:
    name = getattr(advertisement_data, "local_name", None) or getattr(device, "name", None) or ""
    if not name.startswith(EXPECTED_NAME_PREFIX):
        return None

    services = [str(s).lower() for s in (getattr(advertisement_data, "service_uuids", None) or [])]
    candidates = _manufacturer_candidates(advertisement_data)
    if len(candidates) == 2:
        candidates = [candidates[1]]

    manufacturer = next((candidate for candidate in candidates if candidate and candidate[0] == 0xAC), None)
    if manufacturer is None or len(manufacturer) < 2:
        return None

    flags = manufacturer[1]
    communication_type = "broadcast" if ((flags >> 7) & 1) else "connect"
    category = (flags & 0x70) >> 4
    subtype = flags & 0x0F

    if category != 2 or subtype != EXPECTED_SUBTYPE:
        return None

    protocol_ver: int | None = None
    if len(manufacturer) >= 9:
        protocol_ver = manufacturer[8]

    return ScaleAdvertisement(
        address=str(getattr(device, "address", "")),
        name=name,
        rssi=getattr(advertisement_data, "rssi", None),
        services=services,
        manufacturer_data=manufacturer,
        actual_mac=_mac_from_manufacturer(manufacturer),
        communication_type=communication_type,
        category=category,
        device_type="fat_scale",
        device_subtype=subtype,
        protocol_ver=protocol_ver,
    )
