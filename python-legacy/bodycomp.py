from __future__ import annotations

from typing import Any


def _as_float(value: Any, default: float | None = None) -> float | None:
    try:
        return float(value)
    except (TypeError, ValueError):
        return default


def _as_int(value: Any, default: int | None = None) -> int | None:
    try:
        return int(value)
    except (TypeError, ValueError):
        return default


def _is_male(sex: Any) -> bool:
    return str(sex).strip().lower() in {"male", "m", "man", "男", "1"}


def _clamp(value: float, low: float, high: float) -> float:
    return max(low, min(high, value))


def _pct_mass(weight_kg: float, percent: float) -> float:
    return weight_kg * percent / 100.0


def _first_resistance(impendences: list[Any] | None) -> float | None:
    if not impendences:
        return None
    for value in impendences:
        resistance = _as_float(value)
        if resistance is not None and 100.0 <= resistance <= 1500.0:
            return resistance
    return None


def _deurenberg_body_fat_percent(weight_kg: float, height_cm: float, age: int, sex: Any) -> float:
    bmi = weight_kg / ((height_cm / 100.0) ** 2)
    sex_value = 1 if _is_male(sex) else 0
    return (1.20 * bmi) + (0.23 * age) - (10.8 * sex_value) - 5.4


def _segal_ffm(weight_kg: float, height_cm: float, age: int, sex: Any, resistance_ohm: float) -> tuple[float, str]:
    height_sq = height_cm * height_cm
    if _is_male(sex):
        ffm = 9.33285 + (0.00066360 * height_sq) - (0.02117 * resistance_ohm) + (0.62854 * weight_kg) - (0.12380 * age)
        body_fat_percent = 100.0 * (weight_kg - ffm) / weight_kg
        if body_fat_percent < 20.0:
            return ffm, "segal_3a_male_lt20"
        ffm = 14.52435 + (0.00088580 * height_sq) - (0.02999 * resistance_ohm) + (0.42688 * weight_kg) - (0.07002 * age)
        return ffm, "segal_3b_male_ge20"

    ffm = 10.43485 + (0.00064602 * height_sq) - (0.01397 * resistance_ohm) + (0.42087 * weight_kg)
    body_fat_percent = 100.0 * (weight_kg - ffm) / weight_kg
    if body_fat_percent < 30.0:
        return ffm, "segal_3c_female_lt30"
    ffm = 9.37938 + (0.00091186 * height_sq) - (0.01466 * resistance_ohm) + (0.29990 * weight_kg) - (0.07012 * age)
    return ffm, "segal_3d_female_ge30"


def _base_body_fat_percent(
    *,
    weight_kg: float,
    height_cm: float,
    age: int,
    sex: Any,
    resistance_ohm: float | None,
) -> tuple[float, str, float | None]:
    if resistance_ohm is not None:
        ffm, model = _segal_ffm(weight_kg, height_cm, age, sex, resistance_ohm)
        ffm = _clamp(ffm, weight_kg * 0.35, weight_kg * 0.97)
        return 100.0 * (weight_kg - ffm) / weight_kg, model, ffm

    body_fat_percent = _deurenberg_body_fat_percent(weight_kg, height_cm, age, sex)
    ffm = weight_kg * (1.0 - (body_fat_percent / 100.0))
    return body_fat_percent, "deurenberg_bmi_fallback", ffm


def estimate_body_composition(
    *,
    weight_kg: Any,
    height_cm: Any,
    age: Any,
    sex: Any,
    impendences: list[Any] | None = None,
    profile: dict[str, Any] | None = None,
) -> dict[str, Any] | None:
    weight = _as_float(weight_kg)
    height = _as_float(height_cm)
    age_int = _as_int(age)
    if weight is None or height is None or age_int is None or weight <= 0.0 or height <= 0.0:
        return None

    resistance = _first_resistance(impendences)
    base_body_fat, model, ffm = _base_body_fat_percent(
        weight_kg=weight,
        height_cm=height,
        age=age_int,
        sex=sex,
        resistance_ohm=resistance,
    )
    body_fat_percent = _clamp(base_body_fat, 3.0 if _is_male(sex) else 8.0, 60.0)
    fat_mass = _pct_mass(weight, body_fat_percent)
    fat_free_mass = weight - fat_mass

    bone_percent = 4.5 if _is_male(sex) else 4.0
    muscle_percent = _clamp(100.0 - body_fat_percent - bone_percent, 20.0, 95.0)

    lean_percent = 100.0 - body_fat_percent
    water_percent = _clamp(lean_percent * 0.70, 25.0, 80.0)
    protein_percent = _clamp(lean_percent * 0.238, 5.0, 35.0)
    skeletal_percent = _clamp(muscle_percent * 0.527, 10.0, 70.0)
    subcutaneous_percent = _clamp(body_fat_percent * 0.72, 1.0, body_fat_percent)

    return {
        "model": model,
        "base_model": model,
        "resistance_ohm": round(resistance, 2) if resistance is not None else None,
        "body_fat_percent": round(body_fat_percent, 1),
        "fat_mass_kg": round(fat_mass, 1),
        "fat_free_mass_kg": round(fat_free_mass, 1),
        "muscle_percent": round(muscle_percent, 1),
        "muscle_mass_kg": round(_pct_mass(weight, muscle_percent), 1),
        "water_percent": round(water_percent, 1),
        "water_mass_kg": round(_pct_mass(weight, water_percent), 1),
        "protein_percent": round(protein_percent, 1),
        "protein_mass_kg": round(_pct_mass(weight, protein_percent), 1),
        "bone_percent": round(bone_percent, 1),
        "bone_mass_kg": round(_pct_mass(weight, bone_percent), 1),
        "skeletal_muscle_percent": round(skeletal_percent, 1),
        "skeletal_muscle_mass_kg": round(_pct_mass(weight, skeletal_percent), 1),
        "subcutaneous_fat_percent": round(subcutaneous_percent, 1),
        "subcutaneous_fat_mass_kg": round(_pct_mass(weight, subcutaneous_percent), 1),
    }


def format_body_composition(estimate: dict[str, Any]) -> list[str]:
    return [
        (
            f"体脂估算: {estimate['body_fat_percent']:.1f}% / {estimate['fat_mass_kg']:.1f} kg"
            f"（{estimate['model']}）"
        ),
        (
            f"肌肉率: {estimate['muscle_percent']:.1f}% / {estimate['muscle_mass_kg']:.1f} kg；"
            f"骨骼肌: {estimate['skeletal_muscle_percent']:.1f}% / {estimate['skeletal_muscle_mass_kg']:.1f} kg"
        ),
        (
            f"水分: {estimate['water_percent']:.1f}% / {estimate['water_mass_kg']:.1f} kg；"
            f"蛋白质: {estimate['protein_percent']:.1f}% / {estimate['protein_mass_kg']:.1f} kg；"
            f"骨量: {estimate['bone_percent']:.1f}% / {estimate['bone_mass_kg']:.1f} kg"
        ),
        (
            f"皮下脂肪: {estimate['subcutaneous_fat_percent']:.1f}% / "
            f"{estimate['subcutaneous_fat_mass_kg']:.1f} kg"
        ),
    ]
