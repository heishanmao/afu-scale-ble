package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// callTimeout 通过 context 给 DBus 调用加超时，避免 BlueZ 卡住时永久阻塞。
// 实测过 Connect 在设备对象消失时会挂死，必须有超时兜底。
func callTimeout(obj dbus.BusObject, method string, timeout time.Duration, args ...interface{}) *dbus.Call {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return obj.CallWithContext(ctx, method, 0, args...)
}

// callNoReply 用于「发出去就行、不需要结果」的方法（Disconnect / RemoveDevice 等）。
// 关键：FlagNoReplyExpected 会让 dbus-daemon 不为该调用登记 pending reply，
// 因此 BlueZ 卡住时这类调用不会给连接堆积等待项——这是 pending 爆满的源头级防御。
func callNoReply(obj dbus.BusObject, method string, args ...interface{}) {
	_ = obj.Call(method, dbus.FlagNoReplyExpected, args...)
}

// BlueZ DBus 常量
const (
	bluezService          = "org.bluez"
	rootPath              = dbus.ObjectPath("/")
	adapterIface          = "org.bluez.Adapter1"
	deviceIface           = "org.bluez.Device1"
	serviceIface          = "org.bluez.GattService1"
	charIface             = "org.bluez.GattCharacteristic1"
	propsIface            = "org.freedesktop.DBus.Properties"
	objMgrIface           = "org.freedesktop.DBus.ObjectManager"
	propsChangedMember    = "PropertiesChanged"
	interfacesAddedMember = "InterfacesAdded"

	writeUUID  = "0000ffb1-0000-1000-8000-00805f9b34fb"
	notifyUUID = "0000ffb2-0000-1000-8000-00805f9b34fb"

	// RSSI 属性在 BlueZ 设备对象里会被缓存：秤睡了以后对象还在、RSSI 还能读到，
	// 单看「属性存在」会把睡眠误判成广播。只认最近 advFreshWindow 内有真实
	// PropertiesChanged / InterfacesAdded 信号的设备才算在广播。
	advFreshWindow = 8 * time.Second

	// HCI 唤醒判据：只统计目标 MAC 的可连接 ADV_IND 中 Apple iBeacon 厂商数据
	// （"Unknown type 0xff with 25 bytes data"）；空闲身份广播是 9 bytes，不计。
	//
	// 阈值演进：2026-12-09 定 2（当时以为空闲凑不到 2 个），结果 12-10 早上
	// 6~12 点爆发 672 次：2 个/5s=596 次、3=54、4=18、5=2（全是空闲噪声），
	// 真踩秤只有 2 次：13 和 22 个/5s。噪声和真踩之间有巨大鸿沟，阈值 2 把
	// 596 次噪声全放进来，一早上假唤醒 377 次、耗电且挡住真踩秤（早两次只同步一次）。
	//
	// 2026-12-10 阈值 8/5s 挡掉了噪声，但 12:51 真踩只攒到 8~9 个/5s（弱信号），
	// 光凑阈值就花掉 ~5s，再 Connect+HAN+下发资料 ~3s，等链路可用时人已下秤，
	// 12s 假唤醒看门狗把它误杀。先改 4/3s，13:29 实测真踩只到 3 个/3s 仍未触发，
	// 再降到 3/3s（等效 1/s）。相比早上的 2/5s=0.4/s 仍严 2.5 倍：早上 2/5s 有
	// 596 次噪声、3/5s 只有 54 次、5/5s 仅 2 次，3/3s 只会放进极少数密集噪声。
	// 残余假唤醒由 12s 看门狗兜底（早上一晚上 377 次已是 2/5s 的代价，不再重演）。
	hciWakeWindow    = 3 * time.Second
	hciWakeMinEvents = 3
)

type managedObject = map[string]map[string]dbus.Variant

// BLE 封装 BlueZ DBus 操作
type BLE struct {
	conn      *dbus.Conn
	objMgr    dbus.BusObject
	adapter   dbus.ObjectPath
	targetMAC string
	nameHint  string

	mu         sync.Mutex
	lastAdv    map[dbus.ObjectPath]time.Time // 设备最后一次广播（RSSI 变化）时间
	lastRSSI   map[dbus.ObjectPath]int16     // 上次读到的 RSSI，用于主循环主动探测广播
	sigCh      chan *dbus.Signal
	quitCh     chan struct{}   // 重连时通知旧 consumeSignals 退出
	notifyCh   chan []byte     // 当前订阅的 notify 数据
	notifyPath dbus.ObjectPath // 当前订阅的 characteristic 路径

	// DBus RSSI 在 OpenWrt BlueZ 5.83 上会缓存不更新（实测恒为 -93），
	// 所以另起 hcidump 监听 HCI 原始广播。5s 内目标广播爆发即判定唤醒。
	hciAdvMu       sync.Mutex
	hciAdvTimes    []time.Time
	hciWakeAt      time.Time
	hciLastLog     time.Time
	hciLastNearLog time.Time
	hciCmd         *exec.Cmd
	hciStop        chan struct{}
}

func NewBLE(targetMAC string) (*BLE, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil, fmt.Errorf("连接 system bus 失败: %w", err)
	}
	b := &BLE{
		conn:      conn,
		objMgr:    conn.Object(bluezService, rootPath),
		targetMAC: strings.ToLower(targetMAC),
		nameHint:  "afu-wl",
		lastAdv:   make(map[dbus.ObjectPath]time.Time),
		lastRSSI:  make(map[dbus.ObjectPath]int16),
		sigCh:     make(chan *dbus.Signal, 256),
		quitCh:    make(chan struct{}),
		notifyCh:  make(chan []byte, 256),
	}
	if err := b.setupConnection(); err != nil {
		conn.Close()
		return nil, err
	}
	b.startHCIMonitor()
	return b, nil
}

// startHCIMonitor 启动 hcidump 监听 HCI 原始广播。
// DBus 的 Device1.RSSI 在本机 BlueZ 5.83 上会缓存不更新，靠它判断「新广播」
// 会永远不触发；HCI 层看到的 RSSI 和广播爆发是真实的。
func (b *BLE) startHCIMonitor() {
	if b.hciStop != nil {
		return
	}
	b.hciStop = make(chan struct{})
	go func() {
		for {
			select {
			case <-b.hciStop:
				return
			default:
			}
			cmd := exec.Command("hcidump", "-i", "hci0", "-X")
			out, err := cmd.StdoutPipe()
			if err != nil {
				logf("HCI 监听启动失败: %v，退化为 DBus RSSI 判断", err)
				time.Sleep(3 * time.Second)
				continue
			}
			if err := cmd.Start(); err != nil {
				logf("HCI 监听启动失败: %v，退化为 DBus RSSI 判断", err)
				time.Sleep(3 * time.Second)
				continue
			}
			b.hciAdvMu.Lock()
			b.hciCmd = cmd
			b.hciAdvMu.Unlock()

			scanner := bufio.NewScanner(out)
			scanner.Buffer(make([]byte, 64*1024), 1024*1024)
			needle := "bdaddr " + b.targetMAC
			// hcidump 每个 HCI event 是一个块；按完整块判断，避免把目标 MAC 和
			// 随后其它设备的广播数据混在一起。只认可连接 ADV_IND 里的 iBeacon
			// 厂商数据（25 bytes），空闲身份广播是 9 bytes，不再计数。
			var block []string
			countWakeBlock := func() {
				if len(block) == 0 {
					return
				}
				hasMAC, hasADV, hasWake := false, false, false
				for _, l := range block {
					if strings.Contains(l, needle) {
						hasMAC = true
					}
					if strings.Contains(l, "adv_ind - connectable undirected advertising") {
						hasADV = true
					}
					if strings.Contains(l, "unknown type 0xff with 25 bytes data") {
						hasWake = true
					}
				}
				if hasMAC && hasADV && hasWake {
					now := time.Now()
					b.hciAdvMu.Lock()
					b.hciAdvTimes = append(b.hciAdvTimes, now)
					cutoff := now.Add(-hciWakeWindow)
					i := 0
					for i < len(b.hciAdvTimes) && b.hciAdvTimes[i].Before(cutoff) {
						i++
					}
					b.hciAdvTimes = b.hciAdvTimes[i:]
					if len(b.hciAdvTimes) >= hciWakeMinEvents {
						b.hciWakeAt = now
						if now.Sub(b.hciLastLog) > 10*time.Second {
							b.hciLastLog = now
							logf("HCI 检测到踩秤 iBeacon 广播爆发（%d 个/%v）", len(b.hciAdvTimes), hciWakeWindow)
						}
					} else if len(b.hciAdvTimes) >= hciWakeMinEvents-1 && now.Sub(b.hciLastNearLog) > 10*time.Second {
						b.hciLastNearLog = now
						logf("HCI 踩秤 iBeacon 计数 %d/%v，未达唤醒阈值 %d", len(b.hciAdvTimes), hciWakeWindow, hciWakeMinEvents)
					}
					b.hciAdvMu.Unlock()
				}
				block = block[:0]
			}
			for scanner.Scan() {
				line := strings.ToLower(scanner.Text())
				if strings.HasPrefix(line, "> hci event:") {
					countWakeBlock()
				}
				block = append(block, line)
			}
			countWakeBlock()
			_ = cmd.Wait()
			b.hciAdvMu.Lock()
			b.hciCmd = nil
			b.hciAdvMu.Unlock()
			select {
			case <-b.hciStop:
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
}

// hciWakeFresh 报告最近是否由 HCI 广播爆发判定为唤醒。
func (b *BLE) hciWakeFresh() bool {
	b.hciAdvMu.Lock()
	defer b.hciAdvMu.Unlock()
	return time.Since(b.hciWakeAt) <= advFreshWindow
}

// setupConnection 负责在新 conn 上订阅信号并定位适配器，NewBLE 与 reconnect 共用。
func (b *BLE) setupConnection() error {
	if err := b.conn.AddMatchSignal(
		dbus.WithMatchInterface(propsIface),
		dbus.WithMatchMember(propsChangedMember),
	); err != nil {
		return fmt.Errorf("AddMatchSignal(PropertiesChanged) 失败: %w", err)
	}
	// 关键：秤睡眠时 BlueZ 会移除设备对象，踩醒后重新创建并发 InterfacesAdded。
	// 只监听 PropertiesChanged 会漏掉「对象重新出现」这一刻，导致误判为没广播。
	if err := b.conn.AddMatchSignal(
		dbus.WithMatchInterface(objMgrIface),
		dbus.WithMatchMember(interfacesAddedMember),
	); err != nil {
		return fmt.Errorf("AddMatchSignal(InterfacesAdded) 失败: %w", err)
	}
	b.conn.Signal(b.sigCh)
	go b.consumeSignals()

	// 找适配器
	objects, err := b.getManagedObjects()
	if err != nil {
		return err
	}
	for path, ifaces := range objects {
		if _, ok := ifaces[adapterIface]; ok {
			b.adapter = path
			break
		}
	}
	if b.adapter == "" {
		return errors.New("找不到 BlueZ 适配器（org.bluez.Adapter1）")
	}
	return nil
}

// reconnect 重建 DBus 连接。BlueZ 卡死时 CallWithContext 超时后底层 pending call
// 不会从连接里移除，继续扫描会把 pending 槽位耗尽（默认 64），之后所有 DBus 调用
// 都瞬间失败且永远不会自愈。换一条新连接是唯一可靠的恢复方式。
// reconnect 重建 DBus 连接。restoreDiscovery=true 用于主循环扫描异常自愈；
// 会话中（ConnectDevice 清 pending）必须传 false：主循环在连接前已 StopDiscovery，
// 若这里擅自恢复扫描，会重现 2026-12-07「边扫边连 8 次全失败」，且扫描会不断
// 让 Device1 对象消失/重建，制造额外的「对象不存在」。
func (b *BLE) reconnect(restoreDiscovery bool) {
	// 停掉旧的信号消费者，避免旧 goroutine 继续往老 channel 写
	select {
	case <-b.quitCh:
	default:
		close(b.quitCh)
	}
	b.conn.RemoveSignal(b.sigCh)
	_ = b.conn.Close()

	conn, err := dbus.SystemBus()
	if err != nil {
		logf("重建 DBus 连接失败: %v", err)
		return
	}
	b.conn = conn
	b.objMgr = conn.Object(bluezService, rootPath)
	b.adapter = ""
	b.sigCh = make(chan *dbus.Signal, 256)
	b.quitCh = make(chan struct{})
	b.notifyCh = make(chan []byte, 256)
	b.notifyPath = ""
	b.mu.Lock()
	b.lastAdv = make(map[dbus.ObjectPath]time.Time)
	b.lastRSSI = make(map[dbus.ObjectPath]int16)
	b.mu.Unlock()
	if err := b.setupConnection(); err != nil {
		logf("重建 DBus 连接后初始化失败: %v", err)
		return
	}
	if restoreDiscovery {
		// 主循环自愈：新连接上的 adapter 对象需重新开启扫描，否则发现不了秤
		b.setDiscovery(true)
		logf("DBus 连接已重建，扫描已恢复")
	} else {
		logf("DBus 连接已重建，会话中保持扫描关闭")
	}
}

func (b *BLE) Close() {
	if b.hciStop != nil {
		close(b.hciStop)
		b.hciStop = nil
		b.hciAdvMu.Lock()
		if b.hciCmd != nil && b.hciCmd.Process != nil {
			_ = b.hciCmd.Process.Kill()
		}
		b.hciCmd = nil
		b.hciAdvMu.Unlock()
	}
	_ = b.conn.RemoveMatchSignal(dbus.WithMatchInterface(propsIface), dbus.WithMatchMember(propsChangedMember))
	_ = b.conn.RemoveMatchSignal(dbus.WithMatchInterface(objMgrIface), dbus.WithMatchMember(interfacesAddedMember))
	b.conn.RemoveSignal(b.sigCh)
	b.conn.Close()
}

// consumeSignals 处理 PropertiesChanged：更新广播时间戳 + 转发 notify 数据
func (b *BLE) consumeSignals() {
	// 捕获当前 channel：重连后 b.sigCh 会被替换，旧 goroutine 必须退出，
	// 否则永远阻塞在旧 channel 上，且新连接的信号没人处理。
	sigCh, quitCh := b.sigCh, b.quitCh
	for {
		select {
		case <-quitCh:
			return
		case sig, ok := <-sigCh:
			if !ok {
				return
			}
			// ObjectManager.InterfacesAdded：设备对象重新出现（秤被踩醒）。
			// Body: [ObjectPath, map[iface]map[prop]Variant]
			if sig.Name == objMgrIface+"."+interfacesAddedMember && len(sig.Body) >= 2 {
				path, ok := sig.Body[0].(dbus.ObjectPath)
				if !ok {
					continue
				}
				ifaces, ok := sig.Body[1].(map[string]map[string]dbus.Variant)
				if !ok {
					continue
				}
				if dev, isDev := ifaces[deviceIface]; isDev {
					// 只记录目标秤，不要对家里所有 BLE 设备刷屏
					addr := strings.ToLower(variantString(dev["Address"]))
					name := strings.ToLower(variantString(dev["Name"]))
					if addr != b.targetMAC && !strings.Contains(name, b.nameHint) {
						continue
					}
					b.mu.Lock()
					b.lastAdv[path] = time.Now()
					b.mu.Unlock()
					logf("  秤设备对象重新出现（InterfacesAdded）: %s, ManufacturerData=%v",
						path, dev["ManufacturerData"].Value())
				}
				continue
			}
			if len(sig.Body) < 2 {
				continue
			}
			iface, ok := sig.Body[0].(string)
			if !ok || iface != charIface && iface != deviceIface {
				continue
			}
			changed, ok := sig.Body[1].(map[string]dbus.Variant)
			if !ok {
				continue
			}
			now := time.Now()
			if iface == deviceIface {
				// 任何设备属性变化（尤其 RSSI）都视为一次广播活动
				b.mu.Lock()
				b.lastAdv[sig.Path] = now
				b.mu.Unlock()
				continue
			}
			// GattCharacteristic1 的 Value 属性 = notify 数据。
			// 连接期间只有我们订阅的 ffb2 会发 notify，无需按 path 过滤，
			// 也避免读取 notifyPath 造成的数据竞争。
			if iface == charIface {
				if v, ok := changed["Value"]; ok {
					if raw, ok := v.Value().([]byte); ok && len(raw) > 0 {
						select {
						case b.notifyCh <- raw:
						default: // 防止阻塞
						}
					}
				}
			}
		}
	}
}

func (b *BLE) getManagedObjects() (map[dbus.ObjectPath]managedObject, error) {
	var out map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := callTimeout(b.objMgr, objMgrIface+".GetManagedObjects", 5*time.Second).Store(&out); err != nil {
		return nil, fmt.Errorf("GetManagedObjects 失败: %w", err)
	}
	return out, nil
}

func (b *BLE) setDiscovery(on bool) {
	adapterObj := b.conn.Object(bluezService, b.adapter)
	method := "StopDiscovery"
	if on {
		method = "StartDiscovery"
	}
	call := callTimeout(adapterObj, adapterIface+"."+method, 5*time.Second)
	if err := call.Err; err != nil {
		// BlueZ 僵死时会出现 "Operation already in progress" 但实际 Discovering=no，
		// 必须先 Stop 再 Start 才能恢复。
		if on && strings.Contains(err.Error(), "already in progress") {
			logf("扫描启动卡住，先 Stop 再重启")
			_ = callTimeout(adapterObj, adapterIface+".StopDiscovery", 5*time.Second).Err
			time.Sleep(300 * time.Millisecond)
			if err2 := callTimeout(adapterObj, adapterIface+".StartDiscovery", 5*time.Second).Err; err2 != nil {
				logf("重启扫描仍失败: %v", err2)
			}
			return
		}
		// AlreadyDiscovering / NotDiscovering 视为正常
		if !strings.Contains(err.Error(), "Already") && !strings.Contains(err.Error(), "NotDiscovering") {
			logf("扫描开关 %s 警告: %v", method, err)
		}
	}
}

// discoveryHealthy 检查适配器是否真的在 Discovering。
// BlueZ 偶发僵死时 StartDiscovery 会超时但程序照常心跳，导致"看似在跑、实际发现不了秤"。
func (b *BLE) discoveryHealthy() bool {
	var v dbus.Variant
	if err := callTimeout(b.conn.Object(bluezService, b.adapter), propsIface+".Get", 3*time.Second,
		adapterIface, "Discovering").Store(&v); err != nil {
		return false
	}
	if x, ok := v.Value().(bool); ok {
		return x
	}
	return false
}

// RestartBluetooth 重启蓝牙守护进程（僵死时的终极自愈手段）。
// 实测 OpenWrt 上 restart 子命令不生效（PID 不变），必须 stop + start。
func RestartBluetooth() {
	_ = exec.Command("/etc/init.d/bluetoothd", "stop").Run()
	time.Sleep(1 * time.Second)
	_ = exec.Command("/etc/init.d/bluetoothd", "start").Run()
}

// KillResidualLELink 从 HCI 层断开目标秤残留的 LE 链路。
// 进程被强杀后 BlueZ 设备对象可能已被删除，但控制器仍持有 ACL 链接，
// 秤以为还连着就不再广播；此时 bluetoothctl 找不到设备，只能按 handle 断链。
func KillResidualLELink(mac string) {
	out, err := exec.Command("hcitool", "con").Output()
	if err != nil {
		return
	}
	target := strings.ToUpper(mac)
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(strings.ToUpper(line), target) {
			continue
		}
		fields := strings.Fields(line)
		for i, f := range fields {
			if f == "handle" && i+1 < len(fields) {
				handle := fields[i+1]
				logf("  HCI 层发现残留 LE 链路（handle %s），强制断开", handle)
				_ = exec.Command("hcitool", "ledc", handle).Run()
				break
			}
		}
	}
}

func variantString(v dbus.Variant) string {
	if s, ok := v.Value().(string); ok {
		return s
	}
	return ""
}

func variantBool(v dbus.Variant) bool {
	if x, ok := v.Value().(bool); ok {
		return x
	}
	return false
}

// isMeasurementAdvert 判断当前广播是不是 iBeacon 格式的测量唤醒广播。
// 实测该秤有两种广播：
//   - 身份广播：ManufacturerData key=0x27ac(10156)，内容是设备地址；
//   - 测量唤醒：ManufacturerData key=0x004c(Apple)，内容是 iBeacon
//     (02 15 ... 00 01 00 01 c4)。
//
// 2026-12-07 19:30 实测：只认 iBeacon 会偶发错过可连接窗口，而失败后秤仍会
// 继续发一阵 0x27ac 身份广播。因此 15s 抑制过后，两种广播都允许触发连接。
func isMeasurementAdvert(dev map[string]dbus.Variant) bool {
	v, ok := dev["ManufacturerData"]
	if !ok {
		return false
	}
	var raw []byte
	switch md := v.Value().(type) {
	case map[uint16]dbus.Variant:
		if x, ok := md[0x004c]; ok {
			raw, _ = x.Value().([]byte)
		}
	case map[int]dbus.Variant:
		if x, ok := md[0x004c]; ok {
			raw, _ = x.Value().([]byte)
		}
	}
	return len(raw) >= 2 && raw[0] == 0x02 && raw[1] == 0x15
}

// isIdentityAdvert 判断是否为 0x27ac 身份广播。
func isIdentityAdvert(dev map[string]dbus.Variant) bool {
	v, ok := dev["ManufacturerData"]
	if !ok {
		return false
	}
	switch md := v.Value().(type) {
	case map[uint16]dbus.Variant:
		_, ok := md[0x27ac]
		return ok
	case map[int]dbus.Variant:
		_, ok := md[0x27ac]
		return ok
	}
	return false
}

// findDevice 找到目标秤的 Device1 对象路径。
// 返回：路径、是否已连接、是否刚广播、是否为测量广播、是否为身份广播。
func (b *BLE) findDevice(objects map[dbus.ObjectPath]managedObject) (dbus.ObjectPath, bool, bool, bool, bool) {
	for path, ifaces := range objects {
		dev, ok := ifaces[deviceIface]
		if !ok {
			continue
		}
		addr := strings.ToLower(variantString(dev["Address"]))
		name := strings.ToLower(variantString(dev["Name"]))
		isTarget := addr == b.targetMAC || strings.Contains(name, b.nameHint)
		if !isTarget {
			continue
		}
		connected := variantBool(dev["Connected"])
		if connected {
			return path, true, false, false, false
		}

		// 判断「真的在广播」需要两个条件：
		//   1. RSSI 属性可读（对象没被 BlueZ 删干净）
		//   2. 最近 advFreshWindow 内有 RSSI 变化信号 / InterfacesAdded
		// 只看 RSSI 属性会踩坑：秤休眠后 BlueZ 仍可能缓存对象和 RSSI，
		// attribute 一直可读，服务就会误以为秤一直醒着，永远无法重新布防。
		devObj := b.conn.Object(bluezService, path)
		var rssi int16
		rssiErr := callTimeout(devObj, propsIface+".Get", 2*time.Second,
			deviceIface, "RSSI").Store(&rssi)
		if rssiErr != nil {
			return path, false, false, false, false // 僵尸对象，不是真广播
		}
		b.mu.Lock()
		prev, had := b.lastRSSI[path]
		b.lastRSSI[path] = rssi
		// 只有在 RSSI 真的变化时补一次时间戳；属性被 BlueZ 缓存时不能刷新，
		// 否则会一直把睡眠中的秤当成「仍在广播」。
		if !had || rssi != prev {
			b.lastAdv[path] = time.Now()
		}
		// DBus RSSI 会缓存不更新；HCI 广播爆发是更可靠的唤醒信号。
		fresh := time.Since(b.lastAdv[path]) <= advFreshWindow || b.hciWakeFresh()
		b.mu.Unlock()
		return path, false, fresh, fresh && isMeasurementAdvert(dev), fresh && isIdentityAdvert(dev)
	}
	return "", false, false, false, false
}

// ResolveDevicePath 按 MAC/名称重新从 BlueZ 取当前 Device1 对象路径。
// Connect 超时后秤可能已经休眠，BlueZ 会删掉旧对象；继续用旧路径会报
// "Method Connect ... doesn't exist"，必须刷新。
func (b *BLE) ResolveDevicePath() dbus.ObjectPath {
	objects, err := b.getManagedObjects()
	if err != nil {
		return ""
	}
	for path, ifaces := range objects {
		dev, ok := ifaces[deviceIface]
		if !ok {
			continue
		}
		addr := strings.ToLower(variantString(dev["Address"]))
		name := strings.ToLower(variantString(dev["Name"]))
		if addr == b.targetMAC || strings.Contains(name, b.nameHint) {
			return path
		}
	}
	return ""
}

const (
	// 2026-12-08 日志：09:36 连续 3 次 3s 超时把短广播窗耗光，第 4 次对象已消失；
	// 而 10:19 成功的那次 Connect 在 1s 内返回。说明 3s 超时没有收益，只是少了一倍重试机会。
	// 改成 2s×6：总时长基本不变，但窗口内的尝试次数翻倍。
	// 2026-12-11：成功 Connect 实测 <1s；超时后的 2.5s 宽限期承担了 403 次救回
	// （其中 98% 在 2s 内完成）。把本地超时 2s→1.5s，失败一次少烧 0.5s，
	// 而本来 1.5~2s 才返回的握手会走进宽限期被接住，不会丢。
	connectAttemptTimeout = 1500 * time.Millisecond
	connectAttempts       = 6
	// 2026-12-09：context deadline exceeded 只是本地不再等，BlueZ 侧 Connect 可能
	// 仍在进行；旧逻辑立刻 Disconnect 会把本来能成的连接硬掐断。超时后先给一段
	// 宽限期轮询 Connected，确认没连上才断开重试。
	connectGraceAfterTimeout = 2500 * time.Millisecond
	// CallWithContext 超时后 dbus-daemon 侧仍记着 pending reply（默认上限 64），
	// 密集重试会让它们在一次会话内堆积。每失败 3 次重建一次连接，把 pending 清掉。
	connectReconnectAfter = 3
)

// leccFallbackEnabled 是否启用 HCI 层直连兜底（探索性功能）。
// 默认关闭；设置环境变量 AFU_LECC_FALLBACK=1 才启用。
// 背景：DBus Device1.Connect 在秤短广播窗下经常 context deadline exceeded，
// 底层用 hcitool lecc 直接发 HCI create-connection，绕过 BlueZ 用户态的
// DBus 排队/超时，理论上能更快抢到广播窗。
func leccFallbackEnabled() bool {
	return os.Getenv("AFU_LECC_FALLBACK") == "1"
}

// tryLeccConnect 用 hcitool lecc 在 HCI 层直连秤，然后等 BlueZ 认账。
// 秤是 public 地址（bluetoothctl info 已确认），无需 --random。
// 返回 (路径, 是否成功)：成功后 BlueZ 应自动创建/更新 Device1 对象并
// 发起 GATT 服务发现，后续 findCharacteristic 可照常工作。
func (b *BLE) tryLeccConnect() (dbus.ObjectPath, bool) {
	cmd := exec.Command("hcitool", "lecc", b.targetMAC)
	out, err := cmd.CombinedOutput()
	if err != nil {
		logf("  [lecc] HCI 直连失败: %v (%s)", err, strings.TrimSpace(string(out)))
		return "", false
	}
	handle := strings.TrimSpace(string(out))
	logf("  [lecc] HCI 链路已建立: %s，等待 BlueZ 认账...", handle)

	// BlueZ 需要几百毫秒到几秒把 HCI 链路映射成 Device1.Connected=yes 并枚举 GATT。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p := b.ResolveDevicePath(); p != "" && b.isConnected(p) {
			logf("  [lecc] BlueZ 已认账: %s (Connected=yes)", p)
			return p, true
		}
		time.Sleep(200 * time.Millisecond)
	}
	logf("  [lecc] HCI 已连但 BlueZ 未认账（Device1.Connected 仍为 no），此路不通")
	// 清掉可能残留的 HCI 链路，避免秤以为还连着而不广播
	callNoReply(b.conn.Object(bluezService, b.adapter), adapterIface+".RemoveDevice", b.ResolveDevicePath())
	KillResidualLELink(b.targetMAC)
	return "", false
}

// ConnectDevice 连接秤，用密集短超时抢秤的唤醒广播窗。
// 之前单次 10s 超时会把十几秒的广播窗一次耗光；超时后 Device1 对象消失，
// 后续重试打在僵尸路径上，形成"连不上"的主要故障。现在 2s×6 次，
// 每次失败后重新解析路径，每 3 次失败重建 DBus 连接清除 pending，
// 并返回实际成功的路径给调用方。
// 2026-12-09：2s 本地超时后不再立刻 Disconnect，而是再轮询 Connected 2.5s，
// 避免把 BlueZ 侧仍在进行的握手掐断；确认没连上才断开重试。
// 主循环在调用本函数前已经 StopDiscovery，这里不再重复停扫描。
func (b *BLE) ConnectDevice(path dbus.ObjectPath) (dbus.ObjectPath, error) {
	var lastErr error
	consecutiveFails := 0
	for attempt := 1; attempt <= connectAttempts; attempt++ {
		if path == "" {
			// 秤被踩醒后 BlueZ 会先移除、再重建 Device1 对象，中间有 1~2s 空档：
			// 2026-12-10 13:41 实测三次会话在 13:41:52~54 全部因「对象不存在」放弃，
			// 而 13:41:54 对象又带着 iBeacon 回来了——广播窗其实还开着。
			// 这里最多等 3s 让 InterfacesAdded 把对象带回来，别整轮白费。
			deadline := time.Now().Add(3 * time.Second)
			for {
				path = b.ResolveDevicePath()
				if path != "" {
					break
				}
				if time.Now().After(deadline) {
					lastErr = errors.New("设备对象不存在，等待下一次广播")
					logf("  连接尝试 %d/%d 失败: %v", attempt, connectAttempts, lastErr)
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			if path == "" {
				break
			}
		}
		dev := b.conn.Object(bluezService, path)
		call := callTimeout(dev, deviceIface+".Connect", connectAttemptTimeout)
		err := call.Err
		if err == nil || strings.Contains(err.Error(), "AlreadyConnected") {
			return path, nil
		}
		lastErr = err
		objectGone := strings.Contains(err.Error(), "doesn't exist") || strings.Contains(err.Error(), "UnknownObject")
		if objectGone {
			logf("  连接尝试 %d/%d 失败: Device1 对象已消失，刷新路径", attempt, connectAttempts)
		} else if strings.Contains(err.Error(), "context deadline exceeded") {
			// 本地超时不代表 BlueZ 放弃。旧逻辑在这里立刻 Disconnect，实测会把
			// 正在进行的握手硬掐断；先轮询 Connected 给握手机会。
			logf("  连接尝试 %d/%d 本地超时，等待 BlueZ 完成握手...", attempt, connectAttempts)
			deadline := time.Now().Add(connectGraceAfterTimeout)
			connected := false
			for time.Now().Before(deadline) {
				if b.isConnectedWithin(path, 500*time.Millisecond) {
					connected = true
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			if connected {
				logf("  连接尝试 %d/%d 在宽限期内连上", attempt, connectAttempts)
				return path, nil
			}
			logf("  连接尝试 %d/%d 宽限期未连上，断开重试", attempt, connectAttempts)
			callNoReply(dev, deviceIface+".Disconnect")
		} else {
			logf("  连接尝试 %d/%d 失败: %v", attempt, connectAttempts, err)
			// 半连接状态需先断开再重试；用 NoReply 避免 BlueZ 卡住时堆积 pending。
			callNoReply(dev, deviceIface+".Disconnect")
		}
		consecutiveFails++
		path = ""
		if consecutiveFails%connectReconnectAfter == 0 {
			logf("  连续 %d 次连接失败，重建 DBus 连接清除 pending", consecutiveFails)
			b.reconnect(false) // 会话中：保持扫描关闭，否则边扫边连必失败
		}
		time.Sleep(200 * time.Millisecond)
	}
	// DBus 全部失败后，尝试 HCI 层直连兜底（仅在环境变量开启时）。
	// 这是探索性功能：若 BlueZ 能把 HCI 链路认成 Device1 并枚举 GATT，
	// 就能救回那些 DBus Connect 一直超时的短广播窗。
	if leccFallbackEnabled() {
		logf("  [lecc] DBus Connect 全部失败，尝试 HCI 直连兜底")
		if p, ok := b.tryLeccConnect(); ok {
			return p, nil
		}
	}
	return "", lastErr
}

func (b *BLE) DisconnectDevice(path dbus.ObjectPath) {
	dev := b.conn.Object(bluezService, path)
	callNoReply(dev, deviceIface+".Disconnect")
}

// isConnected 读取设备当前的 Connected 属性（对象消失视为未连接）
func (b *BLE) isConnected(path dbus.ObjectPath) bool {
	var v dbus.Variant
	if err := callTimeout(b.conn.Object(bluezService, path), propsIface+".Get", 3*time.Second,
		deviceIface, "Connected").Store(&v); err != nil {
		return false
	}
	if x, ok := v.Value().(bool); ok {
		return x
	}
	return false
}

// isConnectedWithin 是 isConnected 的短超时版本，用于 Connect 超时后的宽限轮询。
// 用 500ms 超时避免 DBus 卡住时把宽限期一次耗光。
func (b *BLE) isConnectedWithin(path dbus.ObjectPath, timeout time.Duration) bool {
	var v dbus.Variant
	if err := callTimeout(b.conn.Object(bluezService, path), propsIface+".Get", timeout,
		deviceIface, "Connected").Store(&v); err != nil {
		return false
	}
	x, ok := v.Value().(bool)
	return ok && x
}

// ensureDisconnected 会话结束后确保连接真的断开。
// 实测 BlueZ 偶发 Disconnect 返回成功但设备仍 Connected=yes，此时 Scan 起不来、
// 后续踩秤发现不了。这里轮询确认，超时就 RemoveDevice 强制清掉僵尸连接。
func (b *BLE) ensureDisconnected(path dbus.ObjectPath) {
	b.DisconnectDevice(path)
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !b.isConnected(path) {
			return
		}
		time.Sleep(400 * time.Millisecond)
	}
	// 不再调用 RemoveDevice：实测它会让 BlueZ 状态机卡死，进而引发 DBus pending 堆积。
	// 改为 HCI 层按 handle 断链（不经过 BlueZ 状态机），更可靠且不会制造 pending。
	logf("  连接未真正断开，改用 HCI 层强制断链（不再 RemoveDevice）")
	KillResidualLELink(b.targetMAC)
	time.Sleep(300 * time.Millisecond)
}

// RemoveDevice 从 BlueZ 缓存移除设备（保留给明确需要重建对象语义的场景）。
// 用 NoReplyExpected，避免 BlueZ 卡住时为连接堆积 pending reply。
func (b *BLE) RemoveDevice(path dbus.ObjectPath) {
	adapterObj := b.conn.Object(bluezService, b.adapter)
	callNoReply(adapterObj, adapterIface+".RemoveDevice", path)
}

// findCharacteristic 在设备对象树下找指定 UUID 的 characteristic 路径。
// 连接后 BlueZ 需要时间做 GATT 服务发现，因此轮询等待（模拟 bleak 的 get_services 行为）。
func (b *BLE) findCharacteristic(devPath dbus.ObjectPath, uuid string) (dbus.ObjectPath, error) {
	uuid = strings.ToLower(uuid)
	// 2026-12-08：原 25s 死等是误判。实测正常枚举 1-3s；枚举卡住的真实原因
	// 往往是链路已掉（Connect 返回成功但秤已在短广播窗末尾休眠），此时死等
	// 25s 只会白白耗掉用户 8-10s 的站秤窗口，导致第一次测量只从 history 补到
	// 体重（history 包不带阻抗），必须重踩第二次。改为 10s 上限 + 周期性检查
	// Connected，链路掉了立即返回让上层快速重连。
	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	lastLogged := time.Time{}
	polls := 0
	for {
		polls++
		// 每 2 轮（约 1s）确认一次链路。真掉了就别再枚举，立刻让上层重连。
		if polls%2 == 0 && !b.isConnected(devPath) {
			return "", fmt.Errorf("链路已掉，需重连")
		}
		objects, err := b.getManagedObjects()
		if err != nil {
			lastErr = err
		} else {
			prefix := string(devPath)
			foundUUIDs := []string{}
			for path, ifaces := range objects {
				if !strings.HasPrefix(string(path), prefix) {
					continue
				}
				ch, ok := ifaces[charIface]
				if !ok {
					continue
				}
				cu := variantString(ch["UUID"])
				foundUUIDs = append(foundUUIDs, cu)
				if strings.ToLower(cu) == uuid {
					return path, nil
				}
			}
			lastErr = fmt.Errorf("找不到 characteristic %s", uuid)
			// 每 3 秒打印一次已发现的 characteristic，便于诊断
			if time.Since(lastLogged) > 3*time.Second && len(foundUUIDs) > 0 {
				logf("  [诊断] 已发现 characteristic: %v", foundUUIDs)
				lastLogged = time.Now()
			}
		}
		if time.Now().After(deadline) {
			return "", lastErr
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// StartNotify 订阅 notify，之后数据从 b.notifyCh 读取
func (b *BLE) StartNotify(path dbus.ObjectPath) error {
	b.notifyPath = path
	// 清空残留
	for {
		select {
		case <-b.notifyCh:
		default:
			goto drained
		}
	}
drained:
	ch := b.conn.Object(bluezService, path)
	if err := callTimeout(ch, charIface+".StartNotify", 10*time.Second).Err; err != nil {
		return err
	}
	return nil
}

func (b *BLE) StopNotify(path dbus.ObjectPath) {
	ch := b.conn.Object(bluezService, path)
	_ = callTimeout(ch, charIface+".StopNotify", 5*time.Second)
	b.notifyPath = ""
}

// WriteValue 写 characteristic。response=false 用 "type":"command"（write-without-response）
func (b *BLE) WriteValue(path dbus.ObjectPath, data []byte) error {
	ch := b.conn.Object(bluezService, path)
	opts := map[string]dbus.Variant{
		"type": dbus.MakeVariant("command"),
	}
	return callTimeout(ch, charIface+".WriteValue", 5*time.Second, data, opts).Err
}

// ReadNotify 读取一条 notify 数据（带超时）
func (b *BLE) ReadNotify(timeout time.Duration) ([]byte, bool) {
	select {
	case raw := <-b.notifyCh:
		return raw, true
	case <-time.After(timeout):
		return nil, false
	}
}
