package sim

import (
	"fmt"
	"math/rand"
	"sort"
	"time"
)

const (
	DefaultAnnounceInterval = 1000 * time.Millisecond
	DefaultHoldTime         = 3000 * time.Millisecond
	DefaultMACAge           = 30 * time.Second
	baseLinkLatency         = 100 * time.Microsecond // 0.1ms，普通线缆
	transparentExtraLatency = 600 * time.Microsecond // 透明设备每段额外延迟
	dataSendInterval        = 900 * time.Millisecond
	maxFrameTTL             = 16
	maxRTTSamples           = 5
)

// EngineConfig 是模拟器参数。
type EngineConfig struct {
	Seed            int64
	AnnounceLossPct float64 // 每次宣告帧投递的丢包概率 0~1
	DataLossPct     float64
	MACAge          time.Duration
	Tick            time.Duration
}

// EngineStats 是模拟器运行计数。
type EngineStats struct {
	AnnounceSent     int64
	AnnounceDropped  int64
	DataSent         int64
	DataDropped      int64
	FramesDelivered  int64
	NeighborTimeouts int64
	MacTimeouts      int64
}

// PeerHistory 是邻居表条目过期后仍保留的历史观测（发现模块据此避免
// 把短暂丢包/过期误判为"单向链路"）。
type PeerHistory struct {
	Local     PortRef
	Remote    PortRef
	SpeedMbps int
	Subnet    string
	FirstSeen time.Duration
	LastSeen  time.Duration
	FlapCount int
	SeenCount int
	RTT       []time.Duration
}

// Engine 是整个模拟世界。
type Engine struct {
	cfg       EngineConfig
	rng       *rand.Rand
	devices   map[string]*Device
	deviceOrd []string
	links     []*PhysicalLink

	// 物理邻接：一个口对插着哪个口（透明设备有两个口，分别入表）。
	portIndex  map[PortRef]PortRef
	linkByPort map[PortRef]*PhysicalLink

	// 活的邻居表：local port -> remote port -> entry
	neighbors map[PortRef]map[PortRef]*NeighborEntry
	// 历史观测（永不过期，自测期间数据量很小）
	history map[PortRef]map[PortRef]*PeerHistory
	// 刚被 sweep 老化、等待重新出现的条目（精确统计 flap）。
	pendingRebuild map[string]time.Duration
	// MAC 表：设备名 -> MAC -> entry
	macTable map[string]map[string]*MacEntry
	// MAC 学习历史（不过期）：某设备某口历史上学到过的所有 MAC，
	// 用于在宣告大面积丢失时仍能识别"一口后多设备"的私接云。
	macSeen map[PortRef]map[string]bool

	nextAnnounce map[string]time.Duration
	nextData     map[string]time.Duration

	now   time.Duration
	stats EngineStats
}

func NewEngine(cfg EngineConfig) *Engine {
	if cfg.MACAge == 0 {
		cfg.MACAge = DefaultMACAge
	}
	if cfg.Tick == 0 {
		cfg.Tick = 100 * time.Millisecond
	}
	return &Engine{
		cfg:            cfg,
		rng:            rand.New(rand.NewSource(cfg.Seed)),
		devices:        map[string]*Device{},
		portIndex:      map[PortRef]PortRef{},
		linkByPort:     map[PortRef]*PhysicalLink{},
		neighbors:      map[PortRef]map[PortRef]*NeighborEntry{},
		history:        map[PortRef]map[PortRef]*PeerHistory{},
		pendingRebuild: map[string]time.Duration{},
		macTable:       map[string]map[string]*MacEntry{},
		macSeen:        map[PortRef]map[string]bool{},
		nextAnnounce:   map[string]time.Duration{},
		nextData:       map[string]time.Duration{},
	}
}

func (e *Engine) RNG() *rand.Rand             { return e.rng }
func (e *Engine) Now() time.Duration          { return e.now }
func (e *Engine) Stats() EngineStats          { return e.stats }
func (e *Engine) Devices() map[string]*Device { return e.devices }
func (e *Engine) Links() []*PhysicalLink      { return e.links }

// SetLoss 允许在运行过程中调整丢包率（自测收尾时清零，保证状态收敛）。
func (e *Engine) SetLoss(announce, data float64) {
	e.cfg.AnnounceLossPct = announce
	e.cfg.DataLossPct = data
}
func (e *Engine) SortedDeviceNames() []string {
	out := append([]string{}, e.deviceOrd...)
	sort.Strings(out)
	return out
}

// AddDevice 注册一台设备。
func (e *Engine) AddDevice(d *Device) {
	if _, ok := e.devices[d.Name]; ok {
		panic("duplicate device " + d.Name)
	}
	e.devices[d.Name] = d
	e.deviceOrd = append(e.deviceOrd, d.Name)
	for name := range d.Ports {
		e.neighbors[PortRef{d.Name, name}] = map[PortRef]*NeighborEntry{}
		e.history[PortRef{d.Name, name}] = map[PortRef]*PeerHistory{}
	}
	if d.Type == DevSwitch || d.Type == DevRogue {
		e.macTable[d.Name] = map[string]*MacEntry{}
	}
	// 首包在 0~interval 之间随机相位发出，避免全网同步。
	if d.AnnounceInterval > 0 && !d.Silent {
		e.nextAnnounce[d.Name] = time.Duration(e.rng.Int63n(int64(d.AnnounceInterval)))
	}
	if d.Silent {
		e.nextData[d.Name] = time.Duration(e.rng.Int63n(int64(dataSendInterval)))
	}
}

// AddLink 增加一条普通物理连线。
func (e *Engine) AddLink(a, b PortRef) *PhysicalLink {
	return e.addLink(a, b, nil, 0)
}

// AddTransparentLink 在 a、b 之间串入一台透明设备（如光纤收发器）。
func (e *Engine) AddTransparentLink(a, b PortRef, transparentName string, extra time.Duration) *PhysicalLink {
	t := &Device{
		Name: transparentName,
		Type: DevTransparent,
		Site: e.devices[a.Device].Site,
		Ports: map[string]*Port{
			"T1": {Name: "T1", SpeedMbps: e.devices[a.Device].Port(a.Port).SpeedMbps, Enabled: true},
			"T2": {Name: "T2", SpeedMbps: e.devices[b.Device].Port(b.Port).SpeedMbps, Enabled: true},
		},
	}
	e.AddDevice(t)
	e.addLink(a, PortRef{transparentName, "T1"}, &PortRef{transparentName, "T1"}, extra)
	l := e.addLink(PortRef{transparentName, "T2"}, b, &PortRef{transparentName, "T1"}, extra)
	return l
}

func (e *Engine) addLink(a, b PortRef, t *PortRef, extra time.Duration) *PhysicalLink {
	if _, used := e.portIndex[a]; used {
		panic(fmt.Sprintf("port %s already wired", a))
	}
	if _, used := e.portIndex[b]; used {
		panic(fmt.Sprintf("port %s already wired", b))
	}
	l := &PhysicalLink{ID: len(e.links) + 1, A: a, B: b, Transparent: t, ExtraLatency: extra}
	e.links = append(e.links, l)
	e.portIndex[a] = b
	e.portIndex[b] = a
	e.linkByPort[a] = l
	e.linkByPort[b] = l
	return l
}

// Disconnect / Reconnect 供故障注入使用。
func (e *Engine) Disconnect(p PortRef) (PortRef, *PhysicalLink) {
	other, ok := e.portIndex[p]
	if !ok {
		return PortRef{}, nil
	}
	l := e.linkByPort[p]
	delete(e.portIndex, p)
	delete(e.portIndex, other)
	delete(e.linkByPort, p)
	delete(e.linkByPort, other)
	return other, l
}

func (e *Engine) Reconnect(a, b PortRef, extra time.Duration) *PhysicalLink {
	return e.addLink(a, b, nil, extra)
}

// EffectiveAnnounceInterval 返回设备实际宣告间隔（0 表示不发）。
func EffectiveAnnounceInterval(d *Device) time.Duration {
	if d.Silent || d.AnnounceInterval <= 0 {
		return 0
	}
	return d.AnnounceInterval
}

// EffectiveHoldTime 返回该设备作为接收方时给邻居条目的有效期。
func EffectiveHoldTime(d *Device) time.Duration {
	if d.HoldTime > 0 {
		return d.HoldTime
	}
	return DefaultHoldTime
}

// MACFor 给每台设备分配一个确定的 MAC（模拟器里用名字派生）。
func MACFor(deviceName string) string {
	h := uint64(1469598103934665603)
	for i := 0; i < len(deviceName); i++ {
		h ^= uint64(deviceName[i])
		h *= 1099511628211
	}
	return fmt.Sprintf("02:00:%02x:%02x:%02x:%02x",
		(h>>40)&0xff, (h>>24)&0xff, (h>>8)&0xff, h&0xff)
}

// Advance 把模拟时间向前推进 step。
func (e *Engine) Advance(step time.Duration) {
	target := e.now + step

	// 1. 宣告报文。
	for _, name := range e.deviceOrd {
		d := e.devices[name]
		iv := EffectiveAnnounceInterval(d)
		if iv == 0 {
			continue
		}
		next := e.nextAnnounce[name]
		for next <= target {
			e.sendAnnounce(d, next)
			// ±10% 抖动，确定性来自 rng。
			jitter := time.Duration(e.rng.Int63n(int64(iv)/5)) - iv/10
			next += iv + jitter
		}
		e.nextAnnounce[name] = next
	}

	// 2. 沉默设备的业务流量（让交换机学 MAC）。
	for _, name := range e.deviceOrd {
		d := e.devices[name]
		if !d.Silent {
			continue
		}
		next := e.nextData[name]
		for next <= target {
			e.sendData(d, next)
			next += dataSendInterval + time.Duration(e.rng.Int63n(int64(200*time.Millisecond)))
		}
		e.nextData[name] = next
	}

	e.now = target
	e.sweep()
}

func (e *Engine) sendAnnounce(d *Device, at time.Duration) {
	for _, pname := range sortedPorts(d) {
		p := d.Ports[pname]
		if !p.Enabled {
			continue
		}
		src := PortRef{d.Name, pname}
		f := &Frame{
			Kind:   FrameAnnounce,
			SrcMAC: MACFor(d.Name),
			Src:    src,
			Ann: &Announcement{
				DeviceName: d.Name,
				PortName:   pname,
				SpeedMbps:  p.SpeedMbps,
				Subnet:     p.Subnet,
			},
			SentAt: at,
			TTL:    maxFrameTTL,
		}
		e.stats.AnnounceSent++
		e.dispatch(src, f, at)
	}
}

func (e *Engine) sendData(d *Device, at time.Duration) {
	// 沉默设备从第一个启用口发出业务帧。
	for _, pname := range sortedPorts(d) {
		p := d.Ports[pname]
		if !p.Enabled {
			continue
		}
		src := PortRef{d.Name, pname}
		f := &Frame{
			Kind:   FrameData,
			SrcMAC: MACFor(d.Name),
			Src:    src,
			SentAt: at,
			TTL:    maxFrameTTL,
		}
		e.stats.DataSent++
		e.dispatch(src, f, at)
		break
	}
}

// dispatch 把帧从 src 口送上物理线，决定丢包与到达时间。
func (e *Engine) dispatch(src PortRef, f *Frame, at time.Duration) {
	neigh, ok := e.portIndex[src]
	if !ok {
		return // 口上没接线
	}
	l := e.linkByPort[src]
	loss := e.cfg.DataLossPct
	if f.Kind == FrameAnnounce {
		loss = e.cfg.AnnounceLossPct
	}
	if e.rng.Float64() < loss {
		if f.Kind == FrameAnnounce {
			e.stats.AnnounceDropped++
		} else {
			e.stats.DataDropped++
		}
		return
	}
	arrival := at + baseLinkLatency + l.ExtraLatency
	f.Ingress = neigh
	e.deliver(f, arrival)
}

// deliver 在虚拟时间 arrival 上让入端口所属设备处理帧，必要时继续转发。
func (e *Engine) deliver(f *Frame, arrival time.Duration) {
	if f.TTL <= 0 {
		return
	}
	f.TTL--
	e.stats.FramesDelivered++
	dev, ok := e.devices[f.Ingress.Device]
	if !ok {
		return
	}

	switch dev.Type {
	case DevTransparent:
		// 透明设备：从另一个口原样透传，不宣告、不学 MAC。
		var out string
		for _, pname := range sortedPorts(dev) {
			if pname != f.Ingress.Port && dev.Ports[pname].Enabled {
				out = pname
				break
			}
		}
		if out == "" {
			return
		}
		e.dispatch(PortRef{dev.Name, out}, f, arrival)
		return
	case DevRogue:
		// 私接小交换机：没有管理栈，任何帧都当未知帧泛洪（含宣告组播）。
		if f.Kind == FrameData {
			e.learnMAC(dev.Name, f.SrcMAC, f.Ingress, arrival)
		}
		e.flood(dev, f, arrival)
		return
	}

	// 受管设备（路由器/交换机/服务器）。
	switch f.Kind {
	case FrameAnnounce:
		e.recordNeighbor(dev, f, arrival)
		if dev.Type == DevSwitch {
			e.learnMAC(dev.Name, f.SrcMAC, f.Ingress, arrival)
		}
		// 宣告帧到此为止，不转发。
	case FrameData:
		if dev.Type == DevSwitch {
			e.learnMAC(dev.Name, f.SrcMAC, f.Ingress, arrival)
			e.flood(dev, f, arrival)
		}
		// 路由器/服务器是三层/终端，二层帧到此为止。
	}
}

func (e *Engine) flood(dev *Device, f *Frame, at time.Duration) {
	for _, pname := range sortedPorts(dev) {
		if pname == f.Ingress.Port || !dev.Ports[pname].Enabled {
			continue
		}
		out := PortRef{dev.Name, pname}
		if _, wired := e.portIndex[out]; !wired {
			continue
		}
		// 复制帧，各走各的路径。
		nf := *f
		e.dispatch(out, &nf, at)
	}
}

func (e *Engine) recordNeighbor(dev *Device, f *Frame, at time.Duration) {
	local := f.Ingress
	remote := PortRef{f.Ann.DeviceName, f.Ann.PortName}
	table := e.neighbors[local]
	hold := EffectiveHoldTime(dev)

	if ent, ok := table[remote]; ok {
		ent.LastSeen = at
		ent.ExpiresAt = at + hold
		ent.SpeedMbps = f.Ann.SpeedMbps
		ent.Subnet = f.Ann.Subnet
		ent.RTTSamples = appendRTT(ent.RTTSamples, at-f.SentAt)
	} else {
		ent := &NeighborEntry{
			Local:      local,
			Remote:     remote,
			SpeedMbps:  f.Ann.SpeedMbps,
			Subnet:     f.Ann.Subnet,
			FirstSeen:  at,
			LastSeen:   at,
			ExpiresAt:  at + hold,
			RTTSamples: []time.Duration{at - f.SentAt},
		}
		table[remote] = ent
		e.stats.NeighborTimeouts += 0 // 占位，保持计数语义清晰
	}

	// 历史表：条目消失后再出现即 flap。
	hist := e.history[local]
	h, ok := hist[remote]
	if !ok {
		hist[remote] = &PeerHistory{
			Local: local, Remote: remote,
			SpeedMbps: f.Ann.SpeedMbps, Subnet: f.Ann.Subnet,
			FirstSeen: at, LastSeen: at, SeenCount: 1,
			RTT: []time.Duration{at - f.SentAt},
		}
	} else {
		// 只有该条目确实在 sweep 中老化过、现在重新出现，才计一次 flap。
		pk := local.String() + "->" + remote.String()
		if _, timedOut := e.pendingRebuild[pk]; timedOut {
			h.FlapCount++
			delete(e.pendingRebuild, pk)
		}
		h.LastSeen = at
		h.SeenCount++
		h.SpeedMbps = f.Ann.SpeedMbps
		h.Subnet = f.Ann.Subnet
		h.RTT = appendRTT(h.RTT, at-f.SentAt)
	}
}

func appendRTT(s []time.Duration, r time.Duration) []time.Duration {
	s = append(s, r)
	if len(s) > maxRTTSamples {
		s = s[len(s)-maxRTTSamples:]
	}
	return s
}

func (e *Engine) learnMAC(device, mac string, on PortRef, at time.Duration) {
	// 永久历史：该口学到过的每个 MAC 都记下来（不随老化清除）。
	if e.macSeen[on] == nil {
		e.macSeen[on] = map[string]bool{}
	}
	e.macSeen[on][mac] = true

	tab := e.macTable[device]
	if tab == nil {
		return
	}
	if ent, ok := tab[mac]; ok {
		ent.LastSeen = at
		ent.ExpiresAt = at + e.cfg.MACAge
		ent.LearntOn = on
		return
	}
	tab[mac] = &MacEntry{Device: device, MAC: mac, LearntOn: on, FirstSeen: at, LastSeen: at, ExpiresAt: at + e.cfg.MACAge}
}

func (e *Engine) sweep() {
	for local, table := range e.neighbors {
		for remote, ent := range table {
			if ent.ExpiresAt <= e.now {
				delete(table, remote)
				e.stats.NeighborTimeouts++
				// 记录"已老化、待重建"，下次收到同一邻居宣告时计一次 flap。
				e.pendingRebuild[local.String()+"->"+remote.String()] = e.now
			}
		}
	}
	for dev, tab := range e.macTable {
		for mac, ent := range tab {
			if ent.ExpiresAt <= e.now {
				delete(tab, mac)
				e.stats.MacTimeouts++
				_ = dev
			}
		}
	}
}

func sortedPorts(d *Device) []string {
	names := make([]string, 0, len(d.Ports))
	for n := range d.Ports {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Snapshot 是交给发现模块的全部"可观测数据"——刻意不含物理连线真相。
type Snapshot struct {
	Now      time.Duration
	Devices  []*Device
	Live     []*NeighborEntry
	History  []*PeerHistory
	MACTable []*MacEntry
	MacSeen  map[PortRef][]string // 端口 -> 历史学到过的所有 MAC（不过期）
	Stats    EngineStats
}

func (e *Engine) Snapshot() Snapshot {
	s := Snapshot{Now: e.now, Stats: e.stats}
	for _, name := range e.deviceOrd {
		s.Devices = append(s.Devices, e.devices[name])
	}
	for _, table := range e.neighbors {
		for _, ent := range table {
			cp := *ent
			cp.RTTSamples = append([]time.Duration(nil), ent.RTTSamples...)
			s.Live = append(s.Live, &cp)
		}
	}
	for _, table := range e.history {
		for _, h := range table {
			cp := *h
			cp.RTT = append([]time.Duration(nil), h.RTT...)
			s.History = append(s.History, &cp)
		}
	}
	for _, tab := range e.macTable {
		for _, ent := range tab {
			cp := *ent
			s.MACTable = append(s.MACTable, &cp)
		}
	}
	s.MacSeen = map[PortRef][]string{}
	for port, macs := range e.macSeen {
		list := make([]string, 0, len(macs))
		for m := range macs {
			list = append(list, m)
		}
		sort.Strings(list)
		s.MacSeen[port] = list
	}
	sort.Slice(s.Live, func(i, j int) bool { return entryKey(s.Live[i]) < entryKey(s.Live[j]) })
	sort.Slice(s.History, func(i, j int) bool {
		return s.History[i].Local.String()+s.History[i].Remote.String() <
			s.History[j].Local.String()+s.History[j].Remote.String()
	})
	sort.Slice(s.MACTable, func(i, j int) bool {
		return s.MACTable[i].Device+s.MACTable[i].MAC < s.MACTable[j].Device+s.MACTable[j].MAC
	})
	return s
}

func entryKey(en *NeighborEntry) string { return en.Local.String() + "->" + en.Remote.String() }
