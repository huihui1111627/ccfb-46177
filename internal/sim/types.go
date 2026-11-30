// Package sim 是一个单进程的离散时间网络模拟器：
// 设备、端口、物理连线、链路层宣告报文（类似 LLDP）、
// MAC 地址学习、私接小交换机泛洪、透明设备直通都在这里模拟。
package sim

import "time"

// 设备类型。
type DeviceType int

const (
	DevRouter DeviceType = iota
	DevSwitch
	DevServer
	DevRogue       // 不受管的私接小交换机：不发宣告，但会泛洪所有帧
	DevTransparent // 光纤收发器一类的透明设备：不发宣告、不学 MAC，仅透传
)

func (d DeviceType) String() string {
	switch d {
	case DevRouter:
		return "router"
	case DevSwitch:
		return "switch"
	case DevServer:
		return "server"
	case DevRogue:
		return "rogue-switch"
	case DevTransparent:
		return "transparent"
	}
	return "unknown"
}

// Port 是设备上的一个物理端口。
type Port struct {
	Name      string
	SpeedMbps int    // 本端口配置/协商速率
	Subnet    string // 本端口所在网段（宣告时带上）
	Enabled   bool
}

// Device 是一台模拟设备。
type Device struct {
	Name  string
	Type  DeviceType
	Site  string
	Ports map[string]*Port
	// AnnounceInterval 为 0 表示该设备不发宣告（老设备/沉默设备）。
	AnnounceInterval time.Duration
	// 该设备从任意口收到宣告后的有效期；0 时用默认值。
	HoldTime time.Duration
	Silent   bool // 不发宣告，只产生业务流量
}

func (d *Device) Port(name string) *Port { return d.Ports[name] }

// PortRef 全局唯一地标识一个端口。
type PortRef struct {
	Device string `json:"device"`
	Port   string `json:"port"`
}

func (p PortRef) String() string { return p.Device + "|" + p.Port }

// PhysicalLink 是模拟器里的"真相"——一条物理链路（或一段透传介质）。
// Transparent 非空表示中间串了透明设备。
type PhysicalLink struct {
	ID           int
	A, B         PortRef
	Transparent  *PortRef // 中间透明设备的引用（只占两个口，这里记其中一个口）
	ExtraLatency time.Duration
}

// NeighborEntry 是某台设备邻居表里的一条活记录。
type NeighborEntry struct {
	Local      PortRef
	Remote     PortRef // 对端自报的名字+口号
	SpeedMbps  int     // 对端自报速率
	Subnet     string  // 对端自报网段
	FirstSeen  time.Duration
	LastSeen   time.Duration
	ExpiresAt  time.Duration
	RTTSamples []time.Duration // 最近若干次 RTT 采样
	FlapCount  int             // 历史上本邻居消失后重新出现的次数
}

// MacEntry 是交换机 MAC 地址表里的一条记录。
type MacEntry struct {
	Device    string
	MAC       string
	LearntOn  PortRef
	FirstSeen time.Duration
	LastSeen  time.Duration
	ExpiresAt time.Duration
}

// 故障类型（注入器与自测共用）。
type FaultKind string

const (
	FaultMisplug     FaultKind = "misplug"     // 线插错口
	FaultRogue       FaultKind = "rogue"       // 私接不受管小交换机
	FaultTransparent FaultKind = "transparent" // 串入透明设备
	FaultSpeed       FaultKind = "speed"       // 速率被改错
	FaultSubnet      FaultKind = "subnet"      // 网段被改错
	FaultSilent      FaultKind = "silent"      // 设备不发宣告
	FaultFlap        FaultKind = "flap"        // 有效期配得比对端发送间隔还短
	FaultLoss        FaultKind = "loss"        // 宣告随机丢失（全局参数，不单独建 Fault）
)

// Fault 记录一次注入的故障（自测的标准答案）。
type Fault struct {
	Kind FaultKind
	// misplug: 被挪动的链路原来的两个端点
	OrigA, OrigB PortRef
	// misplug: 线现在实际插着的位置（B 侧被挪到 ActualB）
	ActualB PortRef
	// rogue: 私接小交换机所在的（受管侧）端口
	RogueUplink PortRef
	RogueName   string
	ShadowDevs  []string // 挂在私接交换机后面的设备名
	// transparent: 原链路端点 + 透明设备名
	DevName string
	// speed/subnet/flap/silent: 受影响的设备或端口
	Ref PortRef
}

// FrameKind 区分模拟的两类二层帧。
type FrameKind int

const (
	FrameAnnounce FrameKind = iota // 宣告帧（类似 LLDP，只送一跳，不被泛洪）
	FrameData                      // 业务数据帧（被交换机泛洪/转发，触发 MAC 学习）
)

// Frame 是模拟的二层帧。
type Frame struct {
	Kind    FrameKind
	SrcMAC  string
	Src     PortRef // 发送方（announce 时即宣告者身份）
	Ann     *Announcement
	Ingress PortRef // 当前处理设备上的入端口（首次投递时由发送口对端填充）
	SentAt  time.Duration
	TTL     int
}

// Announcement 是宣告帧携带的内容。
type Announcement struct {
	DeviceName string
	PortName   string
	SpeedMbps  int
	Subnet     string
}
