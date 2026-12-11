package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// dataDir 用变量以便在测试中替换为临时目录
var dataDir = "/root/afu-scale/data"

const (
	profilesFile = "/root/afu-scale/data/profiles.json"
	rawFile      = "/root/afu-scale/data/raw_packets.jsonl"

	targetMAC       = "aa:bb:cc:dd:ee:ff"
	scanEvery       = 1500 * time.Millisecond
	maxMeasurements = 3
	secondWait      = 45 * time.Second
	// 假唤醒快速断开：空闲时 iBeacon 也会凑够阈值触发唤醒，连上后秤只吐
	// history、完全没有实时体重包。首轮只等 fakeWakeWait，收不到任何实时
	// 体重包就立即断开释放通道。
	// 2026-12-11：真踩实测链路建立后 1~2s 就出体重包（11:51:48→49 检测到站秤），
	// 12s 太保守。降到 5s 仍有 2~3 倍余量；配合假唤醒后缩短抑制（见会话结束处），
	// 把一次假唤醒占通道从 27s 压到 13s，尽量不挡紧接着的真踩秤。
	fakeWakeWait = 5 * time.Second
	logEvery     = 40
)

// 布防状态机：只有观察到秤「广播消失（睡下去）」之后，才允许被下一次广播唤醒。
//
// 背景：断连动作本身会让秤短暂广播（BLE 断连余波）。若断连后仅靠固定冷却时间
// 就重连，服务会在「断开→余波广播→冷却到点→重连→空等→断开」里自激循环，
// 秤永远没机会真正休眠。改为观察边沿：广播消失=睡了=布防；此后广播再出现
// 才是真实踩醒，才连接。误触/空连后秤一睡下去，就再也不会被自动拽醒。
type armState int

const (
	armArmed    armState = iota // 已布防：广播一出现就连接（真实踩醒）
	armWatching                 // 观察中：断连后等广播消失，期间即使有广播也不连
)

// 广播消失需要连续多个扫描周期确认，避免单次 RSSI 读取抖动误判为休眠
const quietTicksNeeded = 3

var logMu sync.Mutex

// 固定东八区：这台设备始终在中国，不依赖进程的 TZ 环境变量
var cst = time.FixedZone("CST", 8*3600)

func nowLocal() time.Time { return time.Now().In(cst) }

func toFloatValue(v interface{}) float64 {
	f, _ := toFloat(v)
	return f
}

func logf(format string, args ...interface{}) {
	logMu.Lock()
	defer logMu.Unlock()
	msg := fmt.Sprintf("[%s] %s\n", nowLocal().Format("15:04:05"), fmt.Sprintf(format, args...))
	fmt.Print(msg)
	if f, err := os.OpenFile("/root/afu-scale/goapp.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); err == nil {
		_, _ = f.WriteString(msg)
		_ = f.Close()
	}
}

type Member struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Sex     string  `json:"sex"`
	Birth   string  `json:"birth"`
	Age     int     `json:"age,omitempty"`
	Height  float64 `json:"height"`
	Address string  `json:"address,omitempty"`
	Example bool    `json:"example,omitempty"`
}

func ageOf(m Member) int {
	if m.Birth != "" {
		if a := ageFromBirth(m.Birth); a > 0 {
			return a
		}
	}
	if m.Age > 0 {
		return m.Age
	}
	return 35
}

func loadMembers() []Member {
	data, err := os.ReadFile(profilesFile)
	if err != nil {
		logf("读取 profiles.json 失败: %v", err)
		return nil
	}
	var wrapper struct {
		Members []Member `json:"members"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		logf("解析 profiles.json 失败: %v", err)
		return nil
	}
	return wrapper.Members
}

// lastWeightFor 取该成员最近一次有效体重（>2kg）作为参考体重
func lastWeightFor(memberID string) float64 {
	w, _ := lastWeightAndTime(memberID)
	return w
}

// maxWeightDrift 判定「临时/他人数据」的体重偏差阈值（kg）。
// 同一个人的体重短期波动不可能超过 3kg；超过基本是半踩、下秤过渡
// 或别人踩了，这类记录不入库、也不算到该成员头上。
const maxWeightDrift = 3.0

// trustedWeightFor 取该成员最近若干条体重的中位数作为可信基准。
// 用中位数而非最后一条，避免某次漏网的异常值污染后续判断。
func trustedWeightFor(memberID string) float64 {
	rows := readAllRecords()
	var vals []float64
	for _, rec := range rows {
		if recordMember(rec) != memberID {
			continue
		}
		if w, ok := toFloat(rec["weight_kg"]); ok && w > 2 {
			vals = append(vals, w)
		}
	}
	if len(vals) == 0 {
		return 0
	}
	// 只取最近 5 条求中位数
	if len(vals) > 5 {
		vals = vals[len(vals)-5:]
	}
	sort.Float64s(vals)
	return vals[len(vals)/2]
}

// plausibleWeight 判断新体重是否可信。返回 (是否可信, 可信基准)。
// 没有历史基准时（首次测量）一律接受。
func plausibleWeight(memberID string, w float64) (bool, float64) {
	if w <= 2 {
		return false, 0
	}
	base := trustedWeightFor(memberID)
	if base <= 0 {
		return true, 0
	}
	diff := w - base
	if diff < 0 {
		diff = -diff
	}
	if diff > maxWeightDrift {
		return false, base
	}
	return true, base
}

func lastWeightAndTime(memberID string) (float64, string) {
	rows := readAllRecords()
	// 第一轮：优先找该成员自己的最近体重
	for i := len(rows) - 1; i >= 0; i-- {
		rec := rows[i]
		if recordMember(rec) == memberID {
			if wv, ok := toFloat(rec["weight_kg"]); ok && wv > 2 {
				return wv, recordTime(rec)
			}
		}
	}
	// 兜底：该成员没有历史（新建成员 / 刚改过 id）时，退化用全局最近一次体重。
	// 秤只有一台，避免参考体重=0 导致屏幕差值不显示。
	for i := len(rows) - 1; i >= 0; i-- {
		if wv, ok := toFloat(rows[i]["weight_kg"]); ok && wv > 2 {
			return wv, recordTime(rows[i])
		}
	}
	return 0, ""
}

func appendRaw(hexStr string, length int) {
	f, err := os.OpenFile(rawFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	rec := map[string]interface{}{
		"t":   nowLocal().Format("2006-01-02T15:04:05.000"),
		"hex": hexStr,
		"len": length,
	}
	b, _ := json.Marshal(rec)
	_, _ = f.Write(append(b, '\n'))
}

// buildRecord 从一轮的体重/阻抗事件生成记录（对齐 Python build_record）
func buildRecord(weights []map[string]interface{}, adcs []map[string]interface{}, member Member, mac string) map[string]interface{} {
	if len(weights) == 0 {
		return nil
	}
	var candidates []map[string]interface{}
	for _, w := range weights {
		if wv, ok := toFloat(w["weight_kg"]); ok && wv > 2 {
			candidates = append(candidates, w)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	finalW := candidates[len(candidates)-1]
	for i := len(candidates) - 1; i >= 0; i-- {
		if stable, ok := candidates[i]["stable"].(bool); ok && stable {
			finalW = candidates[i]
			break
		}
	}
	var finalImp []interface{}
	if len(adcs) > 0 {
		if v, ok := adcs[len(adcs)-1]["impendences"]; ok {
			finalImp, _ = v.([]interface{})
		}
	}
	wv, _ := toFloat(finalW["weight_kg"])
	rec := map[string]interface{}{
		"time":        nowLocal().Format("2006-01-02T15:04:05"),
		"source":      "r28s-ble",
		"device":      mac,
		"member_id":   member.ID,
		"member_name": member.Name,
		"profile_snapshot": map[string]interface{}{
			"sex": member.Sex, "birth": member.Birth, "age": ageOf(member), "height": member.Height,
		},
		"weight_kg": roundTo(wv, 2),
		"stable":    finalW["stable"],
		"battery":   finalW["battery"],
		"adcs":      nil,
		"impedance": nil,
	}
	if len(adcs) > 0 {
		rec["adcs"] = adcs[len(adcs)-1]["adcs"]
	}
	if len(finalImp) > 0 {
		rec["impedance"] = finalImp
	}
	body := EstimateBodyComposition(wv, member.Height, ageOf(member), member.Sex, finalImp)
	if body != nil && len(finalImp) > 0 {
		rec["body_estimation"] = body
		rec["bmi"] = roundTo(wv/((member.Height/100.0)*(member.Height/100.0)), 1)
	} else if len(finalImp) == 0 {
		rec["note"] = "阻抗未抓到（脚底过干或站姿），仅记录体重"
	}
	return rec
}

// recordFromHistory 把秤在断连期间自己测完、存进去的历史记录转成展示记录。
// 这对「服务连晚了/第一次连接失败」很关键：原厂固件会自己完成测量并保存，
// 我们连上后即使人已下秤，也能从 history 包把数据补回来。
func recordFromHistory(ev map[string]interface{}, member Member, mac string) map[string]interface{} {
	wmap, ok := ev["weight"].(map[string]interface{})
	if !ok {
		return nil
	}
	wv, ok := toFloat(wmap["weight_kg"])
	if !ok || wv <= 2 {
		return nil
	}
	sec, ok := toFloat(ev["time"])
	if !ok || sec <= 0 {
		return nil
	}
	ts := time.Unix(int64(sec), 0).In(cst).Format("2006-01-02T15:04:05")
	adcs, _ := ev["adcs"].([]float64)
	imp := normalizeImpendences(adcs, wv)
	rec := map[string]interface{}{
		"time":        ts,
		"source":      "r28s-history",
		"device":      mac,
		"member_id":   member.ID,
		"member_name": member.Name,
		"profile_snapshot": map[string]interface{}{
			"sex": member.Sex, "birth": member.Birth, "age": ageOf(member), "height": member.Height,
		},
		"weight_kg": roundTo(wv, 2),
		"stable":    true,
		"adcs":      nil,
		"impedance": nil,
	}
	if len(adcs) > 0 {
		vals := make([]interface{}, len(adcs))
		for i, v := range adcs {
			vals[i] = roundTo(v, 2)
		}
		rec["adcs"] = vals
	}
	if len(imp) > 0 {
		vals := make([]interface{}, len(imp))
		for i, v := range imp {
			vals[i] = v
		}
		rec["impedance"] = vals
		body := EstimateBodyComposition(wv, member.Height, ageOf(member), member.Sex, vals)
		if body != nil {
			rec["body_estimation"] = body
			rec["bmi"] = roundTo(wv/((member.Height/100.0)*(member.Height/100.0)), 1)
		}
	} else {
		rec["note"] = "历史记录：阻抗未抓到，仅记录体重"
	}
	return rec
}

// measureSession 一次连接内连续测多次（对齐 Python measure_session）
func measureSession(ble *BLE, devPath dbus.ObjectPath, mac string, members []Member, onRecord func(map[string]interface{})) []map[string]interface{} {
	member := Member{ID: "me", Name: "我", Sex: "male", Height: 174, Birth: "1991-09"}
	found := false
	for _, m := range members {
		if strings.EqualFold(m.Address, mac) {
			member = m
			found = true
			break
		}
	}
	if !found && len(members) > 0 {
		member = members[0]
	}

	proto := &Scale27Protocol{}
	var weights []map[string]interface{}
	var adcs []map[string]interface{}
	var pendingHistory []map[string]interface{}
	stableSeen := false
	liveWeightSeen := false
	anyWeightSeen := false // 收到过任意实时体重包（含 <2kg 过渡值），用于识别假唤醒
	offScaleSeen := false
	onScale := false
	var onFirstWeight func() // 首次检测到站秤时下发用户资料（连接后赋值）

	// 由于一个连接内多轮，用回调处理 notify
	processNotify := func(raw []byte) {
		appendRaw(strings.ToUpper(hexEncode(raw)), len(raw))
		res := proto.Feed(raw)
		for _, ev := range res.Events {
			switch ev["kind"] {
			case "weight":
				wv, ok := toFloat(ev["weight_kg"])
				if !ok || wv == 0 {
					continue
				}
				weights = append(weights, ev)
				anyWeightSeen = true
				if wv > 2 {
					if !liveWeightSeen && onFirstWeight != nil {
						onFirstWeight() // 人真的站上去了才下发资料，避免空连接把秤带入期待态
					}
					liveWeightSeen = true
					onScale = true
				} else if onScale && wv < 2 {
					offScaleSeen = true
				}
				if st, ok := ev["stable"].(bool); ok && st && wv > 2 {
					stableSeen = true
				}
			case "adc":
				if arr, ok := ev["adcs"].([]float64); ok {
					nonzero := false
					for _, x := range arr {
						if x > 1 {
							nonzero = true
						}
					}
					if nonzero {
						// 转 []interface{} 便于 JSON
						ifaces := make([]interface{}, len(arr))
						for i, x := range arr {
							ifaces[i] = x
						}
						ev2 := map[string]interface{}{}
						for k, v := range ev {
							ev2[k] = v
						}
						ev2["adcs"] = ifaces
						if imp, ok := ev["impendences"].([]float64); ok {
							impI := make([]interface{}, len(imp))
							for i, x := range imp {
								impI[i] = x
							}
							ev2["impendences"] = impI
						}
						adcs = append(adcs, ev2)
					}
				}
			case "history":
				// 秤在没连上时自己测完会存历史；每次连接按顺序吐一条、重复 4 次。
				// 先把原始字段（类型/时间/剩余条数/重量）完整打出来，便于区分
				// 「秤里真有记录但我们丢了」和「秤根本没锁存这次测量」。
				ht, _ := toFloat(ev["history_type"])
				remain, _ := toFloat(ev["remainHistoryCount"])
				rawKG := 0.0
				if wmap, ok := ev["weight"].(map[string]interface{}); ok {
					rawKG = toFloatValue(wmap["weight_kg"])
				}
				logf("收到秤内历史: type=%d time=%v remain=%d weight=%.2fkg",
					int(ht), ev["time"], int(remain), rawKG)
				if rec := recordFromHistory(ev, member, mac); rec != nil {
					if good, base := plausibleWeight(member.ID, toFloatValue(rec["weight_kg"])); !good {
						logf("历史记录 %.2fkg 与可信体重 %.2fkg 差异过大，丢弃",
							toFloatValue(rec["weight_kg"]), base)
					} else {
						// 2026-12-09：连接后下发资料会立刻吐出秤里保存的旧记录。
						// 若本轮已经抓到实时测量，不能再把这些旧记录写进明细，
						// 否则用户今天踩一次，12-07 的历史会跟着冒出来。
						// 先暂存，等本轮结束再决定：只有完全没抓到实时测量时才补抓 history。
						pendingHistory = append(pendingHistory, rec)
						logf("暂存秤内历史: %s / %.2fkg（待本轮结束时决定）",
							recordTime(rec), toFloatValue(rec["weight_kg"]))
					}
				}
			case "unknown":
				logf("  [未知包] %v", ev["payload"])
			}
		}
	}

	// 单 goroutine 主动 pump notify 队列，所有状态（weights/adcs/flags）都在本 goroutine，
	// 避免后台 goroutine 写标志位、主 goroutine 读造成的数据竞争。
	drainNotify := func() {
		for {
			select {
			case raw := <-ble.notifyCh:
				processNotify(raw)
			default:
				return
			}
		}
	}

	var records []map[string]interface{}
	var writePath, notifyPath dbus.ObjectPath
	notifyStarted := false
	defer func() {
		if notifyStarted {
			ble.StopNotify(notifyPath)
		}
		ble.ensureDisconnected(devPath)
	}()

	deviceType := 39
	protocolVer := 1
	userAge := ageOf(member)
	refWeight := lastWeightFor(member.ID)
	// sendProfile 同时充当"写探测"：只有 WriteValue 真正成功才算链路可用。
	// 2026-12-09：Device1.Connected=yes 和缓存的 GATT 服务树都可能残留，
	// 旧代码只要枚举到 characteristic 就进会话，随后 WriteValue 报
	// "Not connected"，白等 45s 错过整个踩秤窗口。现在写失败即判假连接。
	sendProfile := func(ref float64) bool {
		user := UserInfo{Age: userAge, Height: int(member.Height), Sex: member.Sex, Unit: 0}
		packets := encodeTimeAndUserInfo27(deviceType, protocolVer, user, ref, 0)
		ok := true
		for _, p := range packets {
			if err := ble.WriteValue(writePath, p); err != nil {
				logf("下发资料失败: %v", err)
				ok = false
				break
			}
			time.Sleep(80 * time.Millisecond)
		}
		return ok
	}

	// 连接 + GATT 服务发现 + 写探测打包重试：秤广播窗口短，连接太晚时服务
	// 还没枚举出来，findCharacteristic 会失败。断开重连通常就能拿到完整服务表。
	// 2026-12-08：加到 3 轮——首轮常因链路假连接（枚举卡住）浪费一个窗口，
	// 留出第 3 轮给"踩下去这一次"抓到实时包，避免只从 history 补到体重。
	ready := false
	for attempt := 1; attempt <= 3; attempt++ {
		connectedPath, err := ble.ConnectDevice(devPath)
		if err != nil {
			logf("连接失败（第%d次）: %v", attempt, err)
			// ConnectDevice 内部已在每次失败时断开过；这里不再对可能已失效的
			// 旧路径调用 Disconnect，只刷新路径准备下一轮。
			time.Sleep(400 * time.Millisecond)
			if refreshed := ble.ResolveDevicePath(); refreshed != "" {
				devPath = refreshed
			}
			continue
		}
		devPath = connectedPath
		logf("链路已建立（第%d次），开始枚举 GATT 服务", attempt)
		wp, errW := ble.findCharacteristic(devPath, writeUUID)
		if errW != nil {
			logf("找 write characteristic 失败（第%d次）: %v", attempt, errW)
			// 2026-12-09：GATT 枚举报"链路已掉"时，BlueZ 的 Device1.Connected
			// 常残留 yes（半连接），下一轮 ConnectDevice 会秒回 AlreadyConnected
			// 却拿不到服务树，白耗整个广播窗。必须按 HCI handle 强制断链，
			// 让 BlueZ 回到真未连接状态，下一轮才是真正的新连接。
			linkGone := strings.Contains(errW.Error(), "链路已掉")
			ble.DisconnectDevice(devPath)
			if linkGone {
				KillResidualLELink(mac)
				// 断链后刷新路径：旧 Device1 对象可能已被 BlueZ 回收
				if refreshed := ble.ResolveDevicePath(); refreshed != "" {
					devPath = refreshed
				}
			}
			time.Sleep(300 * time.Millisecond)
			continue
		}
		np, errN := ble.findCharacteristic(devPath, notifyUUID)
		if errN != nil {
			logf("找 notify characteristic 失败（第%d次）: %v", attempt, errN)
			linkGone := strings.Contains(errN.Error(), "链路已掉")
			ble.DisconnectDevice(devPath)
			if linkGone {
				KillResidualLELink(mac)
				if refreshed := ble.ResolveDevicePath(); refreshed != "" {
					devPath = refreshed
				}
			}
			time.Sleep(300 * time.Millisecond)
			continue
		}
		writePath, notifyPath = wp, np
		if err := ble.StartNotify(notifyPath); err != nil {
			logf("启动 notify 失败（第%d次，按假连接处理）: %v", attempt, err)
			ble.DisconnectDevice(devPath)
			KillResidualLELink(mac)
			if refreshed := ble.ResolveDevicePath(); refreshed != "" {
				devPath = refreshed
			}
			time.Sleep(300 * time.Millisecond)
			continue
		}
		notifyStarted = true
		// 真正的就绪判据：下发资料写成功。连接后立刻下发一次，主动触发秤
		// 把锁存的历史吐出来（用户只踩 15s 时实时包常抓不到，靠 history 兜底）。
		if !sendProfile(refWeight) {
			logf("写探测失败（第%d次），判定假连接，强制断链重连", attempt)
			ble.StopNotify(notifyPath)
			notifyStarted = false
			ble.DisconnectDevice(devPath)
			KillResidualLELink(mac)
			if refreshed := ble.ResolveDevicePath(); refreshed != "" {
				devPath = refreshed
			}
			time.Sleep(300 * time.Millisecond)
			continue
		}
		ready = true
		logf("连接后已下发资料，触发秤吐 history（age=%d, 参考体重=%.2fkg）", userAge, refWeight)
		break
	}
	if !ready {
		logf("连接/服务发现三轮均失败，本轮放弃")
		return nil
	}
	logf("已连接 %s，等待站秤（成员: %s）...", mac, member.Name)

	// 站秤时再下发一次（用最新参考体重），让秤屏幕正确显示差值。
	onFirstWeight = func() {
		sendProfile(refWeight)
		logf("检测到站秤，已下发用户资料（age=%d, 参考体重=%.2fkg）", userAge, refWeight)
	}

	for round := 0; round < maxMeasurements; round++ {
		if round > 0 {
			weights = nil
			adcs = nil
			stableSeen = false
			liveWeightSeen = false
			offScaleSeen = false
			onScale = false
			logf("保持连接，等待第 %d 次测量（%vs）...", round+1, int(secondWait.Seconds()))
			// 先等人下秤（最多 10s）
			waitUntil(&offScaleSeen, 10*time.Second, 50*time.Millisecond, drainNotify)
			liveWeightSeen = false
			ref := refWeight
			if len(records) > 0 {
				if v, ok := toFloat(records[len(records)-1]["weight_kg"]); ok {
					ref = v
				}
			}
			sendProfile(ref)
			refWeight = ref
			logf("已更新参考体重=%.2fkg（第 %d 次）", ref, round+1)
		}

		// 首轮假唤醒快速识别：连上后先等一小段，若秤完全没吐过实时体重包
		// （anyWeightSeen 仍 false，只有 history），说明是空闲 iBeacon 误触发，
		// 立即断开释放通道，不再空等 45s + 15s 抑制挡住真踩秤。
		// 真踩秤连接后 ~5s 就出体重包，12s 窗口足够；即使过渡值(<2kg)也算
		// 有人站过，避免把慢速踩秤误判成假唤醒。
		if round == 0 && !anyWeightSeen {
			if !waitUntil(&anyWeightSeen, fakeWakeWait, 50*time.Millisecond, drainNotify) {
				logf("连接后 %vs 无任何实时体重包（仅 history），判定假唤醒，立即断开", int(fakeWakeWait.Seconds()))
				break
			}
		}

		// 按厂商设计：连上后只等一个短窗口，没人测就立刻断开让秤休眠。
		// 可靠性由更快的 Connect / 更长的 GATT 枚举窗口保证，而不是靠死攥链路。
		if !waitUntil(&liveWeightSeen, secondWait, 50*time.Millisecond, drainNotify) {
			logf("%vs 内没有站秤，断开让秤休眠", int(secondWait.Seconds()))
			break
		}
		if !waitUntil(&stableSeen, 40*time.Second, 50*time.Millisecond, drainNotify) {
			logf("等待体重稳定超时")
		} else {
			logf("体重已稳定，再等 18s 抓阻抗 ...")
		}
		// 最多等 18s 抓阻抗
		deadline := time.Now().Add(18 * time.Second)
		for len(adcs) == 0 && time.Now().Before(deadline) {
			drainNotify()
			time.Sleep(200 * time.Millisecond)
		}
		drainNotify() // 最后再收一次
		rec := buildRecord(weights, adcs, member, mac)
		if rec != nil {
			if w, ok := toFloat(rec["weight_kg"]); ok {
				// 合理性过滤：与历史体重差异过大的是过渡/他人数据，不入库
				if good, base := plausibleWeight(member.ID, w); !good {
					logf("第 %d 次 %.2fkg 与可信体重 %.2fkg 差异超 %.1fkg，判定临时数据丢弃",
						round+1, w, base, maxWeightDrift)
				} else {
					records = append(records, rec)
					if onRecord != nil {
						onRecord(rec) // 立即落盘，页面不用等 5 分钟会话结束
					}
					logf("第 %d 次记录: %vkg", round+1, rec["weight_kg"])
				}
			} else {
				records = append(records, rec)
				if onRecord != nil {
					onRecord(rec)
				}
				logf("第 %d 次记录: %vkg", round+1, rec["weight_kg"])
			}
		}
		time.Sleep(2 * time.Second)
	}

	// 历史兜底：只有在本次会话完全没有抓到实时测量时才落盘。
	// 同一个 history 包固件会重复吐 4 次，appendUniqueJSONL 会负责去重。
	if len(pendingHistory) > 0 {
		if len(records) == 0 {
			for _, rec := range pendingHistory {
				if onRecord != nil {
					onRecord(rec)
				}
				logf("从秤内历史补抓记录: %s / %.2fkg",
					recordTime(rec), toFloatValue(rec["weight_kg"]))
			}
		} else {
			logf("本轮已有 %d 条实时记录，丢弃 %d 条秤内历史回放，避免写入旧数据",
				len(records), len(pendingHistory))
		}
	}
	return records
}

// waitUntil 轮询等待 flag 变 true，每轮先 pump notify 队列
func waitUntil(flag *bool, timeout, tick time.Duration, drain func()) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if *flag {
			return true
		}
		drain()
		time.Sleep(tick)
	}
	drain()
	return *flag
}

// clearStaleScale 清理并非本服务会话持有的秤连接（进程被强杀/重启后 BlueZ 残留）。
// 秤以为还连着就不再广播，新进程会永远扫不到它。
func clearStaleScale(ble *BLE, path dbus.ObjectPath) {
	logf("发现残留的秤连接（无活动会话），强制断开并移除设备对象")
	ble.DisconnectDevice(path)
	time.Sleep(300 * time.Millisecond)
	ble.RemoveDevice(path)
	KillResidualLELink(targetMAC)
}

func main() {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		logf("创建 data 目录失败: %v", err)
	}
	// 迁移旧单文件、按天拆分并清理超过保留窗口的明细
	prepareStorage()
	// 默认 profiles
	if _, err := os.Stat(profilesFile); os.IsNotExist(err) {
		def := map[string]interface{}{"members": []map[string]interface{}{
			{"id": "me", "name": "我", "sex": "male", "birth": "1991-09", "height": 174, "address": "AA:BB:CC:DD:EE:FF"},
		}}
		b, _ := json.MarshalIndent(def, "", "  ")
		_ = os.WriteFile(profilesFile, b, 0644)
	}

	// 启动 HTTP（展示层在 web.go）
	go startHTTP()

	ble, err := NewBLE(targetMAC)
	if err != nil {
		logf("BLE 初始化失败: %v", err)
		select {}
	}
	defer ble.Close()

	// 启动时先按 HCI handle 清理残留链路（此时 BlueZ 设备对象可能已不存在）
	KillResidualLELink(targetMAC)
	// 启动时清理上次进程被强杀留下的残留连接
	if objs, err := ble.getManagedObjects(); err == nil {
		if p, connected, _, _, _ := ble.findDevice(objs); p != "" && connected {
			clearStaleScale(ble, p)
		}
	}

	ble.setDiscovery(true)
	logf("监听器启动，持续扫描体脂秤 ...")

	// 断连后只做 15 秒极短抑制：覆盖固件休眠时间，挡掉断连余波 iBeacon，
	// 但不会像之前的观察门控那样把休眠后真实踩秤也挡掉。
	ignoreMeasureUntil := time.Time{}
	ticks := 0
	scanFails := 0
	dbusFails := 0
	lastHealth := time.Now()
	inSession := false
	lastStaleClean := time.Time{}
	for {
		objects, err := ble.getManagedObjects()
		if err != nil {
			logf("扫描异常: %v", err)
			dbusFails++
			// godbus 的 pending replies 有上限；BlueZ 卡住时 CallWithContext 虽会超时返回，
			// 但 dbus-daemon 侧仍为它记着 pending reply，继续每 1.5s 扫描会不断堆积，
			// 最终把连接彻底堵死。源头防御已用 FlagNoReplyExpected 消除「无需返回值」调用的
			// pending；这里对 getManagedObjects（必须要有返回值）一旦失败就重建连接，
			// 避免等待期间再堆新的 pending。
			if dbusFails >= 1 || strings.Contains(err.Error(), "maximum number of pending") {
				logf("DBus 连接疑似堵塞（连续 %d 次失败），重建连接自愈", dbusFails)
				ble.reconnect(true) // 主循环：恢复扫描继续监听
				dbusFails = 0
				time.Sleep(1 * time.Second)
			}
			time.Sleep(2 * time.Second)
			continue
		}
		dbusFails = 0
		ticks++
		if ticks%logEvery == 0 {
			logf("心跳：第 %d 轮扫描，共 %d 个 BLE 对象", ticks, len(objects))
		}
		// 扫描健康自检（每分钟一次）：程序活着但 BlueZ 没在扫描时发现不了秤。
		// 连续 3 次不健康 → 重启蓝牙守护进程自愈。
		if time.Since(lastHealth) > 20*time.Second {
			lastHealth = time.Now()
			if !ble.discoveryHealthy() {
				scanFails++
				logf("扫描健康检查失败（%d/3），尝试重启扫描", scanFails)
				ble.setDiscovery(true)
				if scanFails >= 3 {
					logf("扫描连续失败，重启蓝牙守护进程")
					RestartBluetooth()
					time.Sleep(5 * time.Second)
					ble.setDiscovery(true)
					scanFails = 0
				}
			} else {
				scanFails = 0
			}
		}
		devPath, connected, advertising, _, _ := ble.findDevice(objects)
		// 空闲时若秤 Connected=yes，只能是被强杀/重启留下的残留连接：
		// 秤不会广播，必须强制清掉，否则永远发现不了。
		// 残留 HCI 链路会让秤以为还连着、不广播。实测踩秤后 10s 才清会错过整个广播窗，
		// 缩短到 5s，尽快把僵死链路清掉。
		if !inSession && time.Since(lastStaleClean) > 5*time.Second {
			lastStaleClean = time.Now()
			// 设备对象已不存在时也要扫 HCI 层：残留 ACL 会让秤永不广播
			KillResidualLELink(targetMAC)
			if devPath != "" && connected {
				clearStaleScale(ble, devPath)
				devPath = ""
			}
		}
		// 耗电：身份广播/iBeacon 在秤空闲待机时也持续发，若据此连接会让秤反复
		// 被唤醒、无法休眠。改为只认 HCI 原始广播爆发（真踩判据，空闲不会触发）。
		// 连接晚漏采由「连接后下发资料触发 history」兜底，不再靠身份广播抢窗口。
		woken := ble.hciWakeFresh()
		if devPath != "" && !connected && advertising && woken && time.Now().After(ignoreMeasureUntil) {
			logf("HCI 踩秤唤醒，连接 %s 开始同步", devPath)
			inSession = true
			// 连接前停扫描：边扫描边连会触发 "扫描启动卡住"，2026-12-07 19:30
			// 实测保持扫描时 8 次 Connect 全失败且会话结束立即卡住，已回滚。
			// 停完立刻 Connect，不再 sleep 300ms，避免耗掉唤醒广播窗。
			ble.setDiscovery(false)
			// 会话级看门狗：空闲 45s + 最多 3 次测量，留足余量避免卡死监听循环。
			sessionDone := make(chan []map[string]interface{}, 1)
			go func() {
				sessionDone <- measureSession(ble, devPath, targetMAC, loadMembers(), func(rec map[string]interface{}) {
					saveRecord(rec)
				})
			}()
			var recs []map[string]interface{}
			select {
			case recs = <-sessionDone:
			case <-time.After(20 * time.Minute):
				logf("测量会话超时（20分钟），强制恢复监听")
			}
			// 关键：确认连接真的断开后再恢复扫描。若 BlueZ 卡在 Connected=yes，
			// StartDiscovery 会超时、后续踩秤发现不了（2026-12-05 早上的故障）。
			ble.ensureDisconnected(devPath)
			inSession = false
			ble.setDiscovery(true)
			// 抑制时长按会话性质分：真测完保持 15s 让秤安静休眠；
			// 假唤醒（无实时记录）只用 8s，避免占通道过久挡住紧接着的真踩。
			// 假唤醒从 12s 等待 + 15s 抑制 = 27s 压到 5s + 8s = 13s。
			suppress := 8 * time.Second
			if len(recs) > 0 {
				suppress = 15 * time.Second
			}
			ignoreMeasureUntil = time.Now().Add(suppress)
			if len(recs) > 0 {
				logf("本轮共记录 %d 次测量，继续监听（抑制 %vs）", len(recs), int(suppress.Seconds()))
			} else {
				logf("本次无人测量，继续监听（假唤醒抑制 %vs，不挡下一次踩秤）", int(suppress.Seconds()))
			}
			// 不主动 RemoveDevice：保留缓存更稳，靠 RSSI 时间戳判断广播即可。
			// 断开后 BlueZ 会自然更新设备状态。
		}
		time.Sleep(scanEvery)
	}
}
