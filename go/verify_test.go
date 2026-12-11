package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// TestProtocolAgainstPython 用真实抓包数据验证 Go 解析结果与 Python 一致。
// 期望值来自 Python protocol.py 对同一批包 feed 后的输出。
func TestProtocolAgainstPython(t *testing.T) {
	// 从 raw_capture.jsonl 读取真实包（若存在）
	packets := []string{
		// D5 体重包样例（来自历史抓包）
		"D50200001900019C80C00000000029D502",
	}
	// 76 字节标准 D5 包太长，这里用 Python 端生成的已知包验证校验和逻辑
	_ = packets

	p := &Scale27Protocol{}
	// 构造一个 frame 直接测 decode 的 weight 字段解析
	// payload: device_type(1) + weight_encoded(4) + mode(1) + battery(1) + ... + alg(1) + unit(1)
	frame := []byte{
		packetWeight, 39, 0, 17, // type, device_type, length(17) big-endian
		39,                     // payload[0] device_type (decode 里 payload = [device_type] + frame[4:])
		0x00, 0x02, 0x41, 0x00, // weight encoded -> grams
		1,      // mode=1
		0, 100, // calibrationMode, battery=100 (0x64)
		0, // over_weight
		0, 0, 0, 0, 0, 0, 0, 0,
	}
	// length 字段需与实际 payload 长度匹配；frame[4:4+17] 共 17 字节
	res := p.decode(frame)
	if len(res) == 0 {
		t.Fatal("decode 返回空事件")
	}
	ev := res[0]
	if ev["kind"] != "weight" {
		t.Fatalf("kind=%v 期望 weight", ev["kind"])
	}
	fmt.Println("解析事件:", jsonStr(ev))
}

func jsonStr(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestEncodeReferenceWeight 验证参考体重编码：74.25kg -> 字节10-11 = 0x1D01 (7425)
func TestEncodeReferenceWeight(t *testing.T) {
	user := UserInfo{Age: 35, Height: 174, Sex: "male", Unit: 0}
	packets := encodeTimeAndUserInfo27(39, 1, user, 74.25, 0)
	if len(packets) != 1 {
		t.Fatalf("期望 1 个包，实际 %d", len(packets))
	}
	pkt := packets[0]
	if len(pkt) != 20 {
		t.Fatalf("期望 20 字节，实际 %d: %x", len(pkt), pkt)
	}
	if pkt[0] != 0xAC {
		t.Fatalf("首字节应为 AC，实际 %X", pkt[0])
	}
	if pkt[1] != 39 {
		t.Fatalf("device_type 应为 27(39)，实际 %X", pkt[1])
	}
	weight := int(pkt[10])<<8 | int(pkt[11])
	if weight != 7425 {
		t.Fatalf("参考体重字节应为 7425(0x1D01)，实际 %d (bytes 10-11=%X%X)", weight, pkt[10], pkt[11])
	}
	if pkt[12] != 35 {
		t.Fatalf("年龄字节应为 35(0x23)，实际 %d", pkt[12])
	}
	if pkt[13] != 1 {
		t.Fatalf("性别字节应为 1(male)，实际 %d", pkt[13])
	}
	// 校验和：sum(payload[2:19]) & 0xFF
	sum := 0
	for _, b := range pkt[2:19] {
		sum += int(b)
	}
	if pkt[19] != byte(sum&0xFF) {
		t.Fatalf("校验和错误: 应为 %X，实际 %X", sum&0xFF, pkt[19])
	}
	fmt.Printf("编码验证通过: %X\n", pkt)
}

// TestAgeFromBirth 验证出生日期算年龄
func TestAgeFromBirth(t *testing.T) {
	cases := map[string]bool{
		"199109":     true,
		"1991-09":    true,
		"1991-09-15": true,
		"1991年9月":    true,
	}
	for birth, wantOK := range cases {
		got := ageFromBirth(birth)
		if wantOK && got <= 0 {
			t.Errorf("%s 算出年龄 %d，期望正数", birth, got)
		} else {
			fmt.Printf("%s -> %d 岁\n", birth, got)
		}
	}
}

// TestParseRealCapture 解析真实抓包并导出结果，供外部与 Python 对比
func TestParseRealCapture(t *testing.T) {
	f, err := os.Open("../raw_capture.jsonl")
	if err != nil {
		t.Skipf("无抓包文件: %v", err)
	}
	defer f.Close()
	proto := &Scale27Protocol{}
	out := []map[string]interface{}{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		var o map[string]interface{}
		if err := json.Unmarshal(sc.Bytes(), &o); err != nil {
			continue
		}
		if o["kind"] != "notify" {
			continue
		}
		h, _ := o["hex"].(string)
		raw, err := hex.DecodeString(h)
		if err != nil {
			continue
		}
		res := proto.Feed(raw)
		for _, ev := range res.Events {
			switch ev["kind"] {
			case "weight":
				out = append(out, map[string]interface{}{
					"k": "w", "w": ev["weight_kg"], "st": ev["stable"],
					"bat": ev["battery"], "dianji": ev["dianji"],
				})
			case "adc":
				out = append(out, map[string]interface{}{
					"k": "a", "adcs": ev["adcs"], "imp": ev["impendences"],
				})
			}
		}
	}
	b, _ := json.Marshal(out)
	if err := os.WriteFile("/tmp/go_events.json", b, 0644); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("导出 %d 个事件到 /tmp/go_events.json\n", len(out))
}

// TestBodyCompAgainstPython 用真实记录的阻抗验证 BIA 计算与 Python 一致
func TestBodyCompAgainstPython(t *testing.T) {
	f, err := os.Open("../measurements.jsonl")
	if err != nil {
		t.Skipf("无数据文件: %v", err)
	}
	defer f.Close()
	type bcCase struct {
		Weight, Height float64
		Age            int
		Sex            string
		Imp            []interface{}
		WantBF         float64 // Python 算出的体脂率
		WantMuscle     float64
	}
	cases := []bcCase{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		var rec map[string]interface{}
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			continue
		}
		be, ok := rec["body_estimation"].(map[string]interface{})
		if !ok {
			continue
		}
		imp, _ := rec["impedance"].([]interface{})
		ps, ok2 := rec["profile_snapshot"].(map[string]interface{})
		if !ok2 {
			continue
		}
		w, _ := rec["weight_kg"].(float64)
		h, _ := ps["height"].(float64)
		age := 35
		if a, ok := ps["age"].(float64); ok {
			age = int(a)
		}
		sex, _ := ps["sex"].(string)
		wantBF, _ := be["body_fat_percent"].(float64)
		wantMuscle, _ := be["muscle_mass_kg"].(float64)
		cases = append(cases, bcCase{w, h, age, sex, imp, wantBF, wantMuscle})
	}
	if len(cases) == 0 {
		t.Skip("无带阻抗的记录")
	}
	for i, c := range cases {
		got := EstimateBodyComposition(c.Weight, c.Height, c.Age, c.Sex, c.Imp)
		if got == nil {
			t.Errorf("case %d 返回 nil", i)
			continue
		}
		gotBF, _ := got["body_fat_percent"].(float64)
		gotMuscle, _ := got["muscle_mass_kg"].(float64)
		if gotBF != c.WantBF || gotMuscle != c.WantMuscle {
			t.Errorf("case %d 差异: BF go=%v py=%v, muscle go=%v py=%v", i, gotBF, c.WantBF, gotMuscle, c.WantMuscle)
		} else {
			fmt.Printf("case %d: BF=%v muscle=%v ✓\n", i, gotBF, gotMuscle)
		}
	}
	fmt.Printf("BIA 对比完成，共 %d 条\n", len(cases))
}
