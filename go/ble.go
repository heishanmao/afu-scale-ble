package main

import (
	"context"
	"errors"
	"fmt"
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
	notifyCh   chan []byte     // 当前订阅的 notify 数据
	notifyPath dbus.ObjectPath // 当前订阅的 characteristic 路径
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
		notifyCh:  make(chan []byte, 256),
	}
	if err := b.conn.AddMatchSignal(
		dbus.WithMatchInterface(propsIface),
		dbus.WithMatchMember(propsChangedMember),
	); err != nil {
		return nil, fmt.Errorf("AddMatchSignal(PropertiesChanged) 失败: %w", err)
	}
	// 关键：秤睡眠时 BlueZ 会移除设备对象，踩醒后重新创建并发 InterfacesAdded。
	// 只监听 PropertiesChanged 会漏掉「对象重新出现」这一刻，导致误判为没广播。
	if err := b.conn.AddMatchSignal(
		dbus.WithMatchInterface(objMgrIface),
		dbus.WithMatchMember(interfacesAddedMember),
	); err != nil {
		return nil, fmt.Errorf("AddMatchSignal(InterfacesAdded) 失败: %w", err)
	}
	b.conn.Signal(b.sigCh)
	go b.consumeSignals()

	// 找适配器
	objects, err := b.getManagedObjects()
	if err != nil {
		return nil, err
	}
	for path, ifaces := range objects {
		if _, ok := ifaces[adapterIface]; ok {
			b.adapter = path
			break
		}
	}
	if b.adapter == "" {
		return nil, errors.New("找不到 BlueZ 适配器（org.bluez.Adapter1）")
	}
	return b, nil
}

func (b *BLE) Close() {
	_ = b.conn.RemoveMatchSignal(dbus.WithMatchInterface(propsIface), dbus.WithMatchMember(propsChangedMember))
	_ = b.conn.RemoveMatchSignal(dbus.WithMatchInterface(objMgrIface), dbus.WithMatchMember(interfacesAddedMember))
	b.conn.RemoveSignal(b.sigCh)
	b.conn.Close()
}

// consumeSignals 处理 PropertiesChanged：更新广播时间戳 + 转发 notify 数据
func (b *BLE) consumeSignals() {
	for sig := range b.sigCh {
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
				logf("  秤设备对象重新出现（InterfacesAdded）: %s", path)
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

// findDevice 找到目标秤的 Device1 对象路径，并判断是否正在广播
func (b *BLE) findDevice(objects map[dbus.ObjectPath]managedObject) (dbus.ObjectPath, bool, bool) {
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
			return path, true, false
		}

		// 用 RSSI 属性是否存在判断「真的在广播」：
		//   广播中          -> RSSI 有值（-94 等），err=nil
		//   睡眠残留缓存对象 -> 没有 RSSI 属性（No such property 'RSSI'）
		// 之前「对象存在就连接」会误连睡眠残留的僵尸对象，导致
		// Device1.Connect doesn't exist。只有读到 RSSI 才算真广播。
		devObj := b.conn.Object(bluezService, path)
		var rssi int16
		rssiErr := callTimeout(devObj, propsIface+".Get", 2*time.Second,
			deviceIface, "RSSI").Store(&rssi)
		if rssiErr != nil {
			return path, false, false // 僵尸对象，不是真广播
		}
		b.mu.Lock()
		b.lastRSSI[path] = rssi
		b.lastAdv[path] = time.Now()
		b.mu.Unlock()
		return path, false, true
	}
	return "", false, false
}

// ConnectDevice 连接秤，带重试（BlueZ 偶发 le-connection-abort-by-local）
func (b *BLE) ConnectDevice(path dbus.ObjectPath) error {
	dev := b.conn.Object(bluezService, path)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		// 每次重试都确保 discovery 已停止：扫描中 Connect 会被 BlueZ 直接 abort
		// （le-connection-abort-by-local）。秤广播窗口只有几秒，不能拖到 20s。
		b.setDiscovery(false)
		time.Sleep(400 * time.Millisecond)
		call := callTimeout(dev, deviceIface+".Connect", 10*time.Second)
		err := call.Err
		if err == nil || strings.Contains(err.Error(), "AlreadyConnected") {
			return nil
		}
		// 设备对象消失（秤睡了）没必要再重试同样的路径
		if strings.Contains(err.Error(), "doesn't exist") || strings.Contains(err.Error(), "UnknownObject") {
			return err
		}
		lastErr = err
		logf("  连接尝试 %d/3 失败: %v", attempt+1, err)
		// 半连接状态需先断开再重试
		_ = callTimeout(dev, deviceIface+".Disconnect", 3*time.Second)
		time.Sleep(500 * time.Millisecond)
	}
	return lastErr
}

func (b *BLE) DisconnectDevice(path dbus.ObjectPath) {
	dev := b.conn.Object(bluezService, path)
	_ = callTimeout(dev, deviceIface+".Disconnect", 5*time.Second)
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
	logf("  连接未真正断开，强制 RemoveDevice 清理僵尸连接")
	b.RemoveDevice(path)
	b.DisconnectDevice(path)
}

// RemoveDevice 从 BlueZ 缓存移除设备，模拟 bleak.discover() 的"当轮广播"语义
func (b *BLE) RemoveDevice(path dbus.ObjectPath) {
	adapterObj := b.conn.Object(bluezService, b.adapter)
	_ = callTimeout(adapterObj, adapterIface+".RemoveDevice", 5*time.Second, path)
}

// findCharacteristic 在设备对象树下找指定 UUID 的 characteristic 路径。
// 连接后 BlueZ 需要时间做 GATT 服务发现，因此轮询等待（模拟 bleak 的 get_services 行为）。
func (b *BLE) findCharacteristic(devPath dbus.ObjectPath, uuid string) (dbus.ObjectPath, error) {
	uuid = strings.ToLower(uuid)
	deadline := time.Now().Add(12 * time.Second)
	var lastErr error
	lastLogged := time.Time{}
	for {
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
