package main

import (
	"context"
	"errors"
	"fmt"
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
	bluezService   = "org.bluez"
	rootPath       = dbus.ObjectPath("/")
	adapterIface   = "org.bluez.Adapter1"
	deviceIface    = "org.bluez.Device1"
	serviceIface   = "org.bluez.GattService1"
	charIface      = "org.bluez.GattCharacteristic1"
	propsIface     = "org.freedesktop.DBus.Properties"
	objMgrIface    = "org.freedesktop.DBus.ObjectManager"
	propsChangedMember = "PropertiesChanged"

	writeUUID  = "0000ffb1-0000-1000-8000-00805f9b34fb"
	notifyUUID = "0000ffb2-0000-1000-8000-00805f9b34fb"
)

type managedObject = map[string]map[string]dbus.Variant

// BLE 封装 BlueZ DBus 操作
type BLE struct {
	conn       *dbus.Conn
	objMgr     dbus.BusObject
	adapter    dbus.ObjectPath
	targetMAC  string
	nameHint   string

	mu         sync.Mutex
	lastAdv    map[dbus.ObjectPath]time.Time // 设备最后一次广播（RSSI 变化）时间
	sigCh      chan *dbus.Signal
	notifyCh   chan []byte                    // 当前订阅的 notify 数据
	notifyPath dbus.ObjectPath                // 当前订阅的 characteristic 路径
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
		sigCh:     make(chan *dbus.Signal, 256),
		notifyCh:  make(chan []byte, 256),
	}
	if err := b.conn.AddMatchSignal(
		dbus.WithMatchInterface(propsIface),
		dbus.WithMatchMember(propsChangedMember),
	); err != nil {
		return nil, fmt.Errorf("AddMatchSignal 失败: %w", err)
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
	b.conn.RemoveSignal(b.sigCh)
	b.conn.Close()
}

// consumeSignals 处理 PropertiesChanged：更新广播时间戳 + 转发 notify 数据
func (b *BLE) consumeSignals() {
	for sig := range b.sigCh {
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
		// AlreadyDiscovering / NotDiscovering 视为正常
		if !strings.Contains(err.Error(), "Already") && !strings.Contains(err.Error(), "NotDiscovering") {
			logf("扫描开关 %s 警告: %v", method, err)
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
		b.mu.Lock()
		last := b.lastAdv[path]
		b.mu.Unlock()
		return path, connected, time.Since(last) < 8*time.Second
	}
	return "", false, false
}

// ConnectDevice 连接秤，带重试（BlueZ 偶发 le-connection-abort-by-local）
func (b *BLE) ConnectDevice(path dbus.ObjectPath) error {
	dev := b.conn.Object(bluezService, path)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(1500 * time.Millisecond)
		}
		call := callTimeout(dev, deviceIface+".Connect", 20*time.Second)
		err := call.Err
		if err == nil || strings.Contains(err.Error(), "AlreadyConnected") {
			return nil
		}
		lastErr = err
		logf("  连接尝试 %d/3 失败: %v", attempt+1, err)
		// 半连接状态需先断开再重试
		_ = callTimeout(dev, deviceIface+".Disconnect", 5*time.Second)
		time.Sleep(800 * time.Millisecond)
	}
	return lastErr
}

func (b *BLE) DisconnectDevice(path dbus.ObjectPath) {
	dev := b.conn.Object(bluezService, path)
	_ = callTimeout(dev, deviceIface+".Disconnect", 5*time.Second)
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
