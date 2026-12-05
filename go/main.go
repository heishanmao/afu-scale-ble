package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	dataDir      = "/root/afu-scale/data"
	logFile      = "/root/afu-scale/data/measurements.jsonl"
	profilesFile = "/root/afu-scale/data/profiles.json"
	rawFile      = "/root/afu-scale/data/raw_packets.jsonl"

	targetMAC       = "aa:bb:cc:dd:ee:ff"
	scanEvery       = 1500 * time.Millisecond
	refractory      = 60 * time.Second
	emptyCooldown   = 30 * time.Second
	maxMeasurements = 3
	secondWait      = 5 * time.Minute
	logEvery        = 40
)

var logMu sync.Mutex

// 固定东八区：这台设备始终在中国，不依赖进程的 TZ 环境变量
var cst = time.FixedZone("CST", 8*3600)

func nowLocal() time.Time { return time.Now().In(cst) }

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
	f, err := os.Open(logFile)
	if err != nil {
		return 0
	}
	defer f.Close()
	var vals []float64
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec map[string]interface{}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec["member_id"] != memberID {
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
	f, err := os.Open(logFile)
	if err != nil {
		return 0, ""
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	// 第一轮：优先找该成员自己的最近体重
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		var rec map[string]interface{}
		if err := json.Unmarshal([]byte(lines[i]), &rec); err != nil {
			continue
		}
		if rec["member_id"] == memberID {
			if wv, ok := toFloat(rec["weight_kg"]); ok && wv > 2 {
				t, _ := rec["time"].(string)
				return wv, t
			}
		}
	}
	// 兜底：该成员没有历史（新建成员 / 刚改过 id）时，退化用全局最近一次体重。
	// 秤只有一台，避免参考体重=0 导致屏幕差值不显示。
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		var rec map[string]interface{}
		if err := json.Unmarshal([]byte(lines[i]), &rec); err != nil {
			continue
		}
		if wv, ok := toFloat(rec["weight_kg"]); ok && wv > 2 {
			t, _ := rec["time"].(string)
			return wv, t
		}
	}
	return 0, ""
}

func saveRecord(rec map[string]interface{}) {
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		logf("写入记录失败: %v", err)
		return
	}
	defer f.Close()
	b, _ := json.Marshal(rec)
	_, _ = f.Write(append(b, '\n'))
	logf("已写入记录: %vkg / %v", rec["weight_kg"], rec["member_name"])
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

// measureSession 一次连接内连续测多次（对齐 Python measure_session）
func measureSession(ble *BLE, devPath dbus.ObjectPath, mac string, members []Member, onRecord func(map[string]interface{})) []map[string]interface{} {
	member := Member{ID: "me", Name: "Me", Sex: "male", Height: 170, Birth: "1990-01"}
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
	stableSeen := false
	liveWeightSeen := false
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
				// 只存原始包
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
	var notifyPath dbus.ObjectPath
	notifyStarted := false
	defer func() {
		if notifyStarted {
			ble.StopNotify(notifyPath)
		}
		ble.ensureDisconnected(devPath)
	}()

	// 连接 + GATT 服务发现打包重试：秤广播窗口短，连接太晚时服务还没枚举
	// 出来，findCharacteristic 会失败。断开重连一次通常就能拿到完整服务表。
	var writePath dbus.ObjectPath
	ready := false
	for attempt := 1; attempt <= 2; attempt++ {
		if err := ble.ConnectDevice(devPath); err != nil {
			logf("连接失败（第%d次）: %v", attempt, err)
			ble.DisconnectDevice(devPath)
			time.Sleep(600 * time.Millisecond)
			continue
		}
		wp, errW := ble.findCharacteristic(devPath, writeUUID)
		if errW != nil {
			logf("找 write characteristic 失败（第%d次）: %v", attempt, errW)
			ble.DisconnectDevice(devPath)
			time.Sleep(600 * time.Millisecond)
			continue
		}
		np, errN := ble.findCharacteristic(devPath, notifyUUID)
		if errN != nil {
			logf("找 notify characteristic 失败（第%d次）: %v", attempt, errN)
			ble.DisconnectDevice(devPath)
			time.Sleep(600 * time.Millisecond)
			continue
		}
		writePath, notifyPath, ready = wp, np, true
		break
	}
	if !ready {
		logf("连接/服务发现两轮均失败，本轮放弃")
		return nil
	}
	logf("已连接 %s，等待站秤（成员: %s）...", mac, member.Name)

	if err := ble.StartNotify(notifyPath); err != nil {
		logf("启动 notify 失败: %v", err)
		return nil
	}
	notifyStarted = true

	deviceType := 39
	protocolVer := 1
	userAge := ageOf(member)
	refWeight := lastWeightFor(member.ID)
	sendProfile := func(ref float64) {
		user := UserInfo{Age: userAge, Height: int(member.Height), Sex: member.Sex, Unit: 0}
		packets := encodeTimeAndUserInfo27(deviceType, protocolVer, user, ref, 0)
		for _, p := range packets {
			if err := ble.WriteValue(writePath, p); err != nil {
				logf("下发资料失败: %v", err)
			}
			time.Sleep(80 * time.Millisecond)
		}
	}
	// 关键优化：不再一连上就下发资料。空等 5 分钟没人站时，若已下发资料，
	// 秤会进入"期待测量"态，超时强行断开可能把它卡死（2026-12-05 故障）。
	// 改为首次收到 weight 包（人真的站上去）才下发，体脂由本地算、不受影响。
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

		// 首轮也用较长窗口：连上后下发资料需要时间，用户看到蓝牙图标再踩秤
		// 往往已经过了十几秒，30s 太短容易误判无人。90s 更宽容。
		timeout := secondWait
		if !waitUntil(&liveWeightSeen, timeout, 50*time.Millisecond, drainNotify) {
			logf("%vs 内没有站秤，断开让秤休眠", int(timeout.Seconds()))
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
	// 默认 profiles
	if _, err := os.Stat(profilesFile); os.IsNotExist(err) {
		def := map[string]interface{}{"members": []map[string]interface{}{
			{"id": "me", "name": "Me", "sex": "male", "birth": "1990-01", "height": 170, "address": "AA:BB:CC:DD:EE:FF"},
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
		if p, connected, _ := ble.findDevice(objs); p != "" && connected {
			clearStaleScale(ble, p)
		}
	}

	ble.setDiscovery(true)
	logf("监听器启动，持续扫描体脂秤 ...")

	lastSeen := time.Time{}
	currentCooldown := refractory
	ticks := 0
	scanFails := 0
	lastHealth := time.Now()
	inSession := false
	lastStaleClean := time.Time{}
	for {
		objects, err := ble.getManagedObjects()
		if err != nil {
			logf("扫描异常: %v", err)
			time.Sleep(2 * time.Second)
			continue
		}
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
		devPath, connected, advertising := ble.findDevice(objects)
		// 空闲时若秤 Connected=yes，只能是被强杀/重启留下的残留连接：
		// 秤不会广播，必须强制清掉，否则永远发现不了。
		if !inSession && time.Since(lastStaleClean) > 10*time.Second {
			lastStaleClean = time.Now()
			// 设备对象已不存在时也要扫 HCI 层：残留 ACL 会让秤永不广播
			KillResidualLELink(targetMAC)
			if devPath != "" && connected {
				clearStaleScale(ble, devPath)
				devPath = ""
			}
		}
		if devPath != "" && !connected && advertising && time.Since(lastSeen) > currentCooldown {
			logf("发现秤 %s（广播中），开始测量", devPath)
			inSession = true
			// 关键：连接前先停止扫描。BlueZ 在 discovery 进行中收到 Connect
			// 会因竞争直接 abort（le-connection-abort-by-local），必须与 bleak 一样先停再连。
			ble.setDiscovery(false)
			time.Sleep(300 * time.Millisecond)
			// 会话级看门狗：等待窗口拉长到 5 分钟 + 3 次测量，正常最长约 18 分钟，
			// 留足余量，超时强制返回避免卡死监听循环。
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
			lastSeen = time.Now()
			if len(recs) > 0 {
				// 记录已在 measureSession 中逐条实时写入，这里只统计
				currentCooldown = refractory
				logf("本轮共记录 %d 次测量", len(recs))
			} else {
				currentCooldown = emptyCooldown
				logf("本次无人测量，冷却 %vs 让秤睡眠省电", int(emptyCooldown.Seconds()))
			}
			// 不主动 RemoveDevice：保留缓存更稳，靠 RSSI 时间戳判断广播即可。
			// 断开后 BlueZ 会自然更新设备状态。
		}
		time.Sleep(scanEvery)
	}
}
