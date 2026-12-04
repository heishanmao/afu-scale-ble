package main

// 本文件是 protocol.py 的逐字节对齐 Go 移植版。
// 所有包类型常量、校验位、单位换算、重量字段解析、资料下发编码都保持一致。

import (
	"encoding/binary"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	packetWeight  = 213
	packetADC     = 214
	packetHistory = 216
	packetSetting = 223
)

func getBit(value int, bit uint) int {
	if value&(1<<bit) != 0 {
		return 1
	}
	return 0
}

func setBit(value int, bit uint) int {
	return value | (1 << bit)
}

func u16(data []byte, offset int) int {
	if offset+2 > len(data) {
		return 0
	}
	return int(binary.BigEndian.Uint16(data[offset : offset+2]))
}

func u32(data []byte, offset int) int {
	if offset+4 > len(data) {
		return 0
	}
	return int(binary.BigEndian.Uint32(data[offset : offset+4]))
}

// Python: int(value + 1.0) if int(value*10.0)%10 >= 9 else int(value)
func getInt(value float64) int {
	if int(value*10.0)%10 >= 9 {
		return int(value + 1.0)
	}
	return int(value)
}

func roundTo(value float64, precision int) float64 {
	f := math.Pow(10, float64(precision))
	return math.Round(value*f) / f
}

// Python _gunit_general
func gunitGeneral(value float64, division int, precision int) float64 {
	switch division {
	case 0:
		scaled := int((float64(getInt(value*1000.0)) + 5) / 10.0)
		return float64(scaled) / 100.0
	case 1:
		raw := getInt(value * 1000.0)
		if raw%10 == 9 {
			raw += 10
		}
		scaled := int(raw / 10)
		if scaled%2 != 0 {
			scaled++
		}
		return float64(scaled) / 100.0
	case 2:
		raw := int((float64(getInt(value*1000.0)) + 20) / 10.0)
		scaled := (raw/10)*10
		if raw%10 >= 5 {
			scaled += 5
		}
		return float64(scaled) / 100.0
	case 3:
		scaled := int((float64(getInt(value*100.0)) + 5) / 10.0)
		return float64(scaled) / 10.0
	case 4:
		raw := getInt(value * 100.0)
		if raw%10 == 9 {
			raw += 10
		}
		scaled := int(raw / 10)
		if scaled%2 != 0 {
			scaled++
		}
		return float64(scaled) / 10.0
	default:
		return roundTo(value, precision)
	}
}

func g2kgGeneral(grams int, division int, precision int) float64 {
	return gunitGeneral(float64(grams)/1000.0, division, precision)
}

func g2lbGeneral(grams int, division int, precision int) float64 {
	return gunitGeneral(float64(grams)*0.0022046, division, precision)
}

// Python float2int
func float2int(value float64, precision int) int {
	factor := int(math.Pow(10, float64(precision+1)))
	scaled := int(value * float64(factor))
	if value*float64(factor)-float64(scaled) >= 0.8 {
		scaled += 10
	}
	return scaled / 10
}

// Python _weight_fields —— 返回与 Python dict 等价的 map
func weightFields(encoded int, overrides map[string]int) map[string]interface{} {
	if overrides == nil {
		overrides = map[string]int{}
	}
	grams := encoded & 0x3FFFF
	kgDivision, ok := overrides["kg_division"]
	if !ok {
		kgDivision = (encoded & 0x1C0000) >> 18
	}
	lbDivision, ok := overrides["lb_division"]
	if !ok {
		lbDivision = (encoded & 0xE00000) >> 21
	}
	precisionKG := 2
	if kgDivision != 0 && kgDivision != 1 && kgDivision != 2 {
		precisionKG = 1
	}
	precisionLB := 2
	if lbDivision != 0 && lbDivision != 1 && lbDivision != 2 {
		precisionLB = 1
	}
	weightLB := g2lbGeneral(grams, lbDivision, precisionLB)
	weightST := int(weightLB / 14.0)
	return map[string]interface{}{
		"has_temperature":    getBit(encoded, 28),
		"precision_kg":       precisionKG,
		"precision_lb":       precisionLB,
		"weight_g":           grams,
		"kg_scale_division":  kgDivision,
		"lb_scale_division":  lbDivision,
		"weight_kg":          g2kgGeneral(grams, kgDivision, precisionKG),
		"weight_lb":          weightLB,
		"weight_st":          weightST,
		"weight_st_lb":       weightLB - float64(weightST*14),
		"state":              getBit(encoded, 31),
		"dianji":             getBit(encoded, 24),
		"supportHr":          getBit(encoded, 25),
		"supportPh":          getBit(encoded, 26),
		"supportZx":          getBit(encoded, 27),
	}
}

// Python normalize_impendences
func normalizeImpendences(adcs []float64, weightKG float64) []float64 {
	if len(adcs) == 5 {
		return []float64{
			roundTo(adcs[4], 2), roundTo(adcs[0], 2), roundTo(adcs[1], 2),
			roundTo(adcs[2], 2), roundTo(adcs[3], 2),
		}
	}
	out := make([]float64, 0, len(adcs))
	for _, v := range adcs {
		adjusted := v
		if adjusted >= 1500.0 && weightKG > 0.0 {
			adjusted = (((adjusted - 1000.0) + ((weightKG * 10.0) * -0.4)) / 0.6) / 10.0
		}
		out = append(out, roundTo(adjusted, 2))
	}
	return out
}

type FeedResult struct {
	Status string
	Frame  []byte
	Events []map[string]interface{}
}

type Scale27Protocol struct {
	packets [][]byte
}

func (p *Scale27Protocol) Feed(data []byte) FeedResult {
	buf := make([]byte, len(data))
	copy(buf, data)
	p.packets = append(p.packets, buf)
	status, frame := p.assemble(p.packets)
	if status == "perfect" || status == "error" || status == "verify_error" {
		p.packets = nil
	}
	if status != "perfect" || frame == nil {
		return FeedResult{Status: status}
	}
	return FeedResult{Status: status, Frame: frame, Events: p.decode(frame)}
}

func (p *Scale27Protocol) assemble(packets [][]byte) (string, []byte) {
	if len(packets) == 0 {
		return "imperfect", nil
	}
	first := packets[0]
	if len(first) < 20 {
		return "imperfect", nil
	}
	seqOrFlags := first[1] & 0xFF
	if getBit(int(seqOrFlags), 7) != 0 {
		return "error", nil
	}
	body18 := first[2:20]
	checksum := 0
	for _, b := range body18[:17] {
		checksum += int(b)
	}
	checksum &= 0x1F
	checksumByte := body18[17]
	status := "verify_error"
	if checksum == (int(checksumByte) & 0x1F) {
		status = "perfect"
	}
	packetType := body18[16]
	groupIndex := (int(checksumByte) & 0xE0) >> 5

	if packetType == packetSetting && body18[0] == 6 {
		if len(packets) != 5 {
			return "imperfect", nil
		}
		combined := make([]byte, 128)
		lastGroup := groupIndex
		for index, packet := range packets {
			if len(packet) < 18 {
				return "imperfect", nil
			}
			marker := packet[3]
			lastGroup = (int(marker) & 0xF0) >> 4
			if (int(marker) & 0x0F) != index {
				return "error", nil
			}
			copy(combined[index*14:index*14+14], packet[4:18])
		}
		frame := []byte{byte(packetType), byte(seqOrFlags)}
		b := make([]byte, 2)
		binary.BigEndian.PutUint16(b, 67)
		frame = append(frame, b...)
		frame = append(frame, 6, byte(lastGroup))
		frame = append(frame, combined[:64]...)
		frame = append(frame, byte(groupIndex))
		return status, frame
	}

	frame := []byte{byte(packetType), byte(seqOrFlags)}
	b := make([]byte, 2)
	binary.BigEndian.PutUint16(b, 17)
	frame = append(frame, b...)
	frame = append(frame, body18[:16]...)
	frame = append(frame, byte(groupIndex))
	return status, frame
}

func (p *Scale27Protocol) decode(frame []byte) []map[string]interface{} {
	if len(frame) < 4 {
		return nil
	}
	packetType := int(frame[0])
	deviceType := int(frame[1])
	length := u16(frame, 2)
	end := 4 + length
	if end > len(frame) {
		end = len(frame)
	}
	payload := append([]byte{byte(deviceType)}, frame[4:end]...)

	var events []map[string]interface{}
	switch packetType {
	case packetWeight:
		events = decodeWeight(payload)
	case packetADC:
		events = decodeADC(payload)
	case packetHistory:
		events = decodeHistory(payload)
	case packetSetting:
		events = decodeSetting(payload)
	default:
		events = []map[string]interface{}{{"kind": "unknown", "payload": strings.ToUpper(hexEncode(payload))}}
	}
	for _, event := range events {
		event["package_type"] = packetType
		event["device_type"] = deviceType
	}
	return events
}

func decodeWeight(payload []byte) []map[string]interface{} {
	if len(payload) < 8 {
		return nil
	}
	encoded := u32(payload, 1)
	mode := int(payload[5])
	event := map[string]interface{}{"kind": "weight", "mode": mode}
	if mode == 1 && len(payload) >= 9 {
		event["calibrationMode"] = int(payload[6])
		event["charging"] = getBit(int(payload[7]), 7)
		event["battery"] = int(payload[7]) & 0x7F
		event["over_weight"] = int(payload[8])
	} else if mode == 2 && len(payload) >= 11 {
		bits := u32(payload, 6)
		funs := []int{}
		for bit := uint(0); bit < 32; bit++ {
			if getBit(bits, bit) != 0 {
				funs = append(funs, int(bit))
			}
		}
		event["support_funs"] = funs
		event["charging"] = getBit(int(payload[10]), 7)
		event["battery"] = int(payload[10]) & 0x7F
	}
	for k, v := range weightFields(encoded, nil) {
		event[k] = v
	}
	alg := 0
	if len(payload) >= 2 {
		alg = int(payload[len(payload)-2])
	}
	event["alg_type"] = alg
	event["unit"] = int(payload[len(payload)-1])
	event["stable"] = event["state"].(int) != 0
	return []map[string]interface{}{event}
}

func decodeADC(payload []byte) []map[string]interface{} {
	if len(payload) < 5 || getBit(int(payload[0]), 7) != 0 {
		return nil
	}
	count := int(payload[1])
	offset := 3
	adcs := []float64{}
	for i := 0; i < count; i++ {
		if offset+2 > len(payload) {
			return nil
		}
		adcs = append(adcs, float64(u16(payload, offset)))
		offset += 2
	}
	if offset >= len(payload) {
		return nil
	}
	mode := int(payload[offset])
	offset++
	event := map[string]interface{}{"kind": "adc", "mode": mode, "adcs": adcs}
	if mode == 1 && offset+4 <= len(payload) {
		for k, v := range weightFields(u32(payload, offset), nil) {
			event[k] = v
		}
	}
	if w, ok := event["weight_kg"]; ok {
		event["impendences"] = normalizeImpendences(adcs, w.(float64))
	}
	alg := 0
	if len(payload) >= 2 {
		alg = int(payload[len(payload)-2])
	}
	event["alg_type"] = alg
	event["unit"] = int(payload[len(payload)-1])
	return []map[string]interface{}{event}
}

func decodeHistory(payload []byte) []map[string]interface{} {
	if len(payload) < 10 {
		return nil
	}
	event := map[string]interface{}{"kind": "history"}
	offset := 0
	deviceType := int(payload[offset])
	offset++
	if deviceType != 42 {
		if offset+9 > len(payload) {
			return nil
		}
		historyType := int(payload[offset])
		offset++
		event["history_type"] = historyType
		event["time"] = u32(payload, offset)
		offset += 4
		event["weight"] = weightFields(u32(payload, offset), nil)
		offset += 4
		adcs := []float64{}
		if historyType == 0 && offset+4 <= len(payload) {
			offset += 2
			event["hr"] = int(payload[offset])
			offset++
			count := int(payload[offset])
			offset++
			for i := 0; i < count; i++ {
				if offset+2 > len(payload) {
					break
				}
				adcs = append(adcs, float64(u16(payload, offset)))
				offset += 2
			}
		} else if historyType == 2 && offset+2 <= len(payload) {
			event["remainHistoryCount"] = int(payload[offset])
			offset++
			count := int(payload[offset])
			offset++
			for i := 0; i < count; i++ {
				if offset+2 > len(payload) {
					break
				}
				adcs = append(adcs, float64(u16(payload, offset)))
				offset += 2
			}
			event["hr"] = 0
		} else {
			for i := 0; i < 2; i++ {
				if offset+2 > len(payload) {
					break
				}
				adcs = append(adcs, float64(u16(payload, offset)))
				offset += 2
			}
			offset += 2
		}
		event["adcs"] = adcs
		if offset+2 <= len(payload) {
			event["alg_type"] = int(payload[offset])
			event["unit"] = int(payload[offset+1])
		}
	} else {
		if offset+14 > len(payload) {
			return nil
		}
		event["time"] = u32(payload, offset)
		offset += 4
		event["weight"] = weightFields(u32(payload, offset), nil)
		offset += 4
		event["adcs"] = []float64{float64(u16(payload, offset))}
		offset += 2
		offset += 4
		event["hr"] = int(payload[offset])
		offset++
		if offset+2 <= len(payload) {
			event["alg_type"] = int(payload[offset])
			event["unit"] = int(payload[offset+1])
		}
	}
	return []map[string]interface{}{event}
}

func decodeSetting(payload []byte) []map[string]interface{} {
	if len(payload) < 2 {
		return nil
	}
	event := map[string]interface{}{"kind": "setting", "operate_type": int(payload[1])}
	if int(payload[1]) == 6 && len(payload) >= 67 {
		event["signIndex"] = int(payload[2])
		event["sign"] = strings.ToUpper(hexEncode(payload[3:67]))
	}
	return []map[string]interface{}{event}
}

var reChineseBirth = regexp.MustCompile(`(\d{4})\s*年\s*(\d{1,2})\s*月`)
var reNonDigit = regexp.MustCompile(`\D`)

func ageFromBirth(birth string) int {
	birth = strings.TrimSpace(birth)
	if birth == "" {
		return 0
	}
	digits := ""
	if m := reChineseBirth.FindStringSubmatch(birth); m != nil {
		month, _ := strconv.Atoi(m[2])
		digits = m[1] + fmt02(month)
	} else {
		digits = reNonDigit.ReplaceAllString(birth, "")
	}
	if len(digits) < 6 {
		return 0
	}
	year, _ := strconv.Atoi(digits[:4])
	month, _ := strconv.Atoi(digits[4:6])
	day := 1
	if len(digits) >= 8 {
		day, _ = strconv.Atoi(digits[6:8])
	}
	if year < 1900 || year > 2100 || month < 1 || month > 12 || day < 1 || day > 31 {
		return 0
	}
	now := time.Now().In(cst)
	age := now.Year() - year
	if now.Month() < time.Month(month) || (now.Month() == time.Month(month) && now.Day() < day) {
		age--
	}
	return age
}

func fmt02(v int) string {
	if v < 10 {
		return "0" + strconv.Itoa(v)
	}
	return strconv.Itoa(v)
}

// UserInfo 对齐 Python dataclass
type UserInfo struct {
	Age    int
	Height int
	Sex    string
	Unit   int
}

func unitValue(v interface{}) int {
	switch x := v.(type) {
	case int:
		return x
	case float64:
		return int(x)
	case string:
		units := map[string]int{"kg": 0, "kilogram": 0, "lb": 1, "lbs": 1, "pound": 1, "st": 2, "jin": 3, "斤": 3}
		if n, ok := units[strings.ToLower(strings.TrimSpace(x))]; ok {
			return n
		}
	}
	return 0
}

func (u UserInfo) sexValueFor27() int {
	s := strings.ToLower(u.Sex)
	if s == "male" || s == "m" || s == "man" || s == "男" {
		return 1
	}
	return 2
}

// 下发时间+用户资料。profileWeight 为参考体重（秤屏幕差值用）。
func encodeTimeAndUserInfo27(deviceType, protocolVer int, user UserInfo, profileWeight, targetWeight float64) [][]byte {
	now := int(time.Now().Unix())
	// 固定东八区偏移 28800 秒（不依赖进程 TZ），与 Python 版 Docker TZ=Asia/Shanghai 一致
	utcQuarters := (28800 / 900) & 0xFF // = 32 = 0x20
	userIndex := 1
	weight := float2int(profileWeight, 2)
	// people_type 恒为 0，protocol_ver 分支不会触发置位（与 Python 一致）
	_ = protocolVer
	target := float2int(targetWeight, 2)
	functionFlags := setBit(setBit(0, 0), 1) // = 3

	payload := []byte{0xAC, byte(deviceType & 0xFF)}
	b4 := make([]byte, 4)
	binary.BigEndian.PutUint32(b4, uint32(now))
	payload = append(payload, b4...)
	payload = append(payload,
		byte(utcQuarters),
		byte(user.Unit&0xFF),
		byte(userIndex&0xFF),
		byte(user.Height&0xFF),
	)
	b2 := make([]byte, 2)
	binary.BigEndian.PutUint16(b2, uint16(weight))
	payload = append(payload, b2...)
	payload = append(payload,
		byte(user.Age&0xFF),
		byte(user.sexValueFor27()&0xFF),
	)
	binary.BigEndian.PutUint16(b2, uint16(target))
	payload = append(payload, b2...)
	payload = append(payload, byte(functionFlags&0xFF), 0, 0xD0)

	// _split_outgoing
	for len(payload) < 19 {
		payload = append(payload, 0)
	}
	checksum := 0
	for _, x := range payload[2:19] {
		checksum += int(x)
	}
	payload = append(payload, byte(checksum&0xFF))
	return [][]byte{payload}
}
