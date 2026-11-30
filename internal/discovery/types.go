// Package discovery 只依据"可观测数据"（活邻居表、历史观测、MAC 表、
// 设计接线表）推断全网拓扑并产出告警，绝不读取模拟器里的物理连线真相。
package discovery

import (
	"time"

	"topodisc/internal/sim"
)

// IssueKind 是告警类别。
type IssueKind string

const (
	IssueMisplug         IssueKind = "misplug"          // 插错口，并给出应插位置
	IssueMissingLink     IssueKind = "missing-link"     // 设计上有、实际上完全看不到
	IssueOneSided        IssueKind = "one-sided"        // 只有一端看到对端
	IssueConflict        IssueKind = "conflict"         // 两端声明的对端互相矛盾
	IssueRogueSwitch     IssueKind = "rogue-switch"     // 口后私接不受管小交换机
	IssueTransparent     IssueKind = "transparent"      // 疑似中间有透明设备
	IssueSpeedMismatch   IssueKind = "speed-mismatch"   // 两端速率不一致
	IssueSubnetMismatch  IssueKind = "subnet-mismatch"  // 同一连线两端网段不一致/与设计不符
	IssueFlap            IssueKind = "flap"             // 邻居条目反复消失（有效期 < 宣告间隔）
	IssueSilentInferred  IssueKind = "silent-inferred"  // 不发宣告设备，经 MAC 表推断位置
	IssueSilentUnlocated IssueKind = "silent-unlocated" // 沉默设备完全定位不到
	IssueExtraLink       IssueKind = "extra-link"       // 设计表之外的连线
)

// Severity 等级。
type Severity string

const (
	SevCritical Severity = "critical"
	SevWarning  Severity = "warning"
	SevInfo     Severity = "info"
)

// LinkStatus 是推断链路的状态。
type LinkStatus string

const (
	LinkConfirmed LinkStatus = "confirmed"
	LinkStale     LinkStatus = "stale" // 仅历史里有，活表已过期（flap/老化中）
	LinkOneSided  LinkStatus = "one-sided"
	LinkConflict  LinkStatus = "conflict"
	LinkInferred  LinkStatus = "inferred" // 沉默设备经 MAC 推断的挂接
	LinkRogue     LinkStatus = "rogue"    // 属于私接小交换机云
)

// Issue 是一条告警/核对结果。
type Issue struct {
	ID       string        `json:"id"`
	Kind     IssueKind     `json:"kind"`
	Severity Severity      `json:"severity"`
	Message  string        `json:"message"`
	Refs     []sim.PortRef `json:"refs"`
	// misplug 专用：线现在插着的位置，以及按设计应该插的位置。
	Actual   *sim.PortRef `json:"actual,omitempty"`
	Expected *sim.PortRef `json:"expected,omitempty"`
}

// InferredLink 是推断出来的一条全网连线。
type InferredLink struct {
	ID          string        `json:"id"`
	A           sim.PortRef   `json:"a"`
	B           sim.PortRef   `json:"b"`
	Status      LinkStatus    `json:"status"`
	SpeedA      int           `json:"speedA"`
	SpeedB      int           `json:"speedB"`
	SubnetA     string        `json:"subnetA"`
	SubnetB     string        `json:"subnetB"`
	LastSeenA   time.Duration `json:"lastSeenA"` // A 最后一次收到 B 宣告的时间
	LastSeenB   time.Duration `json:"lastSeenB"`
	MedianRTT   time.Duration `json:"medianRtt"`
	RogueCloud  bool          `json:"rogueCloud"`
	DesignMatch bool          `json:"designMatch"`
	Stale       bool          `json:"stale"` // 近期出现过但当前活表中没有（flap/老化中）
}

// RogueBranch 描述一个被判定为"口后有私接小交换机"的分支。
type RogueBranch struct {
	Uplink    sim.PortRef   `json:"uplink"`
	Devices   []string      `json:"devices"`
	Ports     []sim.PortRef `json:"ports"`
	LivePeers int           `json:"livePeers"`
	IssueID   string        `json:"issueId"`
}

// SilentDevice 是一个不发宣告、靠 MAC 表推断位置的设备。
type SilentDevice struct {
	Name       string       `json:"name"`
	MAC        string       `json:"mac"`
	AttachedTo *sim.PortRef `json:"attachedTo,omitempty"`
	Inferred   bool         `json:"inferred"`
}

// DeviceView 是页面上一台设备的视图。
type DeviceView struct {
	Name      string         `json:"name"`
	Type      string         `json:"type"`
	Site      string         `json:"site"`
	Silent    bool           `json:"silent"`
	LastHeard *time.Duration `json:"lastHeard,omitempty"`
	Ports     []PortView     `json:"ports"`
}

// PortView 是设备端口视图。
type PortView struct {
	Name      string         `json:"name"`
	SpeedMbps int            `json:"speedMbps"`
	Subnet    string         `json:"subnet"`
	Wired     bool           `json:"wired"`
	LastHeard *time.Duration `json:"lastHeard,omitempty"`
	Neighbor  *sim.PortRef   `json:"neighbor,omitempty"`
}

// Topology 是发现模块对外的完整结果。
type Topology struct {
	Now           time.Duration   `json:"now"`
	Devices       []DeviceView    `json:"devices"`
	Links         []*InferredLink `json:"links"`
	RogueBranches []RogueBranch   `json:"rogueBranches"`
	Silent        []SilentDevice  `json:"silentDevices"`
	Issues        []Issue         `json:"issues"`
	Stats         sim.EngineStats `json:"stats"`
}
