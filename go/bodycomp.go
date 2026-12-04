package main

// 本文件是 bodycomp.py 的 Go 移植版，Segal 公式逐项对齐。

import (
	"math"
	"strconv"
	"strings"
)

func clamp(v, low, high float64) float64 {
	if v < low {
		return low
	}
	if v > high {
		return high
	}
	return v
}

func isMale(sex string) bool {
	s := strings.ToLower(strings.TrimSpace(sex))
	return s == "male" || s == "m" || s == "man" || s == "男" || s == "1"
}

func pctMass(weight, percent float64) float64 {
	return weight * percent / 100.0
}

func toFloat(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

// 从阻抗列表里找第一个 100~1500Ω 的有效值
func firstResistance(imp []interface{}) (float64, bool) {
	for _, item := range imp {
		if v, ok := toFloat(item); ok && v >= 100.0 && v <= 1500.0 {
			return v, true
		}
	}
	return 0, false
}

func deurenbergBF(weight, height float64, age int, sex string) float64 {
	bmi := weight / math.Pow(height/100.0, 2)
	sexValue := 0.0
	if isMale(sex) {
		sexValue = 1
	}
	return 1.20*bmi + 0.23*float64(age) - 10.8*sexValue - 5.4
}

// Segal 3 公式：返回 (ffm, model)
func segalFFM(weight, height float64, age int, sex string, resistance float64) (float64, string) {
	hsq := height * height
	if isMale(sex) {
		ffm := 9.33285 + 0.00066360*hsq - 0.02117*resistance + 0.62854*weight - 0.12380*float64(age)
		bf := 100.0 * (weight - ffm) / weight
		if bf < 20.0 {
			return ffm, "segal_3a_male_lt20"
		}
		ffm = 14.52435 + 0.00088580*hsq - 0.02999*resistance + 0.42688*weight - 0.07002*float64(age)
		return ffm, "segal_3b_male_ge20"
	}
	ffm := 10.43485 + 0.00064602*hsq - 0.01397*resistance + 0.42087*weight
	bf := 100.0 * (weight - ffm) / weight
	if bf < 30.0 {
		return ffm, "segal_3c_female_lt30"
	}
	ffm = 9.37938 + 0.00091186*hsq - 0.01466*resistance + 0.29990*weight - 0.07012*float64(age)
	return ffm, "segal_3d_female_ge30"
}

func baseBodyFat(weight, height float64, age int, sex string, resistance float64, hasResistance bool) (float64, string, float64) {
	if hasResistance {
		ffm, model := segalFFM(weight, height, age, sex, resistance)
		ffm = clamp(ffm, weight*0.35, weight*0.97)
		return 100.0 * (weight - ffm) / weight, model, ffm
	}
	bf := deurenbergBF(weight, height, age, sex)
	ffm := weight * (1.0 - bf/100.0)
	return bf, "deurenberg_bmi_fallback", ffm
}

// EstimateBodyComposition 与 Python estimate_body_composition 一致，返回可直接 JSON 序列化的 map
func EstimateBodyComposition(weightKG, heightCM float64, age int, sex string, imp []interface{}) map[string]interface{} {
	if weightKG <= 0 || heightCM <= 0 {
		return nil
	}
	resistance, has := firstResistance(imp)
	baseBF, model, _ := baseBodyFat(weightKG, heightCM, age, sex, resistance, has)
	low := 3.0
	if !isMale(sex) {
		low = 8.0
	}
	bf := clamp(baseBF, low, 60.0)
	fatMass := pctMass(weightKG, bf)
	ffm := weightKG - fatMass

	bonePercent := 4.5
	if !isMale(sex) {
		bonePercent = 4.0
	}
	musclePercent := clamp(100.0-bf-bonePercent, 20.0, 95.0)
	leanPercent := 100.0 - bf
	waterPercent := clamp(leanPercent*0.70, 25.0, 80.0)
	proteinPercent := clamp(leanPercent*0.238, 5.0, 35.0)
	skeletalPercent := clamp(musclePercent*0.527, 10.0, 70.0)
	subcutaneousPercent := clamp(bf*0.72, 1.0, bf)

	var resOut interface{}
	if has {
		resOut = roundTo(resistance, 2)
	}
	return map[string]interface{}{
		"model":                    model,
		"base_model":               model,
		"resistance_ohm":           resOut,
		"body_fat_percent":         roundTo(bf, 1),
		"fat_mass_kg":              roundTo(fatMass, 1),
		"fat_free_mass_kg":         roundTo(ffm, 1),
		"muscle_percent":           roundTo(musclePercent, 1),
		"muscle_mass_kg":           roundTo(pctMass(weightKG, musclePercent), 1),
		"water_percent":            roundTo(waterPercent, 1),
		"water_mass_kg":            roundTo(pctMass(weightKG, waterPercent), 1),
		"protein_percent":          roundTo(proteinPercent, 1),
		"protein_mass_kg":          roundTo(pctMass(weightKG, proteinPercent), 1),
		"bone_percent":             roundTo(bonePercent, 1),
		"bone_mass_kg":             roundTo(pctMass(weightKG, bonePercent), 1),
		"skeletal_muscle_percent":  roundTo(skeletalPercent, 1),
		"skeletal_muscle_mass_kg":  roundTo(pctMass(weightKG, skeletalPercent), 1),
		"subcutaneous_fat_percent": roundTo(subcutaneousPercent, 1),
		"subcutaneous_fat_mass_kg": roundTo(pctMass(weightKG, subcutaneousPercent), 1),
	}
}
