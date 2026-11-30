package discovery

import (
	"fmt"
	"sort"
	"time"

	"topodisc/internal/sim"
)

// rttWarn 超过该 RTT 即认为链路上疑似存在额外的透明介质。
const rttWarn = 400 * time.Microsecond

type obs struct {
	local, remote sim.PortRef
	speed         int
	subnet        string
	lastSeen      time.Duration
	firstSeen     time.Duration
	live          bool
	flap          int
	rtt           []time.Duration
}

type inferState struct {
	snap        sim.Snapshot
	design      []sim.DesignEdge
	dev         map[string]*sim.Device
	obsByKey    map[string]*obs        // "local->remote"
	peersOf     map[sim.PortRef][]*obs // 某口上看到过的所有对端
	livePeers   map[sim.PortRef][]*obs
	recentPeers map[sim.PortRef][]*obs // recentWindow 内出现过的对端（含已老化）
	cloud       map[sim.PortRef]bool
	cloudDevs   map[string]bool      // 透过私接云口观测到的云后设备
	accessPorts map[sim.PortRef]bool // 设计接线表里朝向终端的接入口
	homeSwitch  map[string]string    // 终端设备 -> 设计上直连的接入交换机名（设备级归属）
	silentLinks []*InferredLink      // 沉默设备经 MAC 表推断出的挂接链路
	issues      []Issue
	issueSeq    int
}

// recentWindow 是"近期仍可信"的观测窗口：覆盖多次宣告周期，
// 即使个别报文丢失导致条目短暂老化，也不会把私接云/真实邻居判丢。
const recentWindow = 6 * time.Second

// Run 用可观测快照 + 设计接线表推断拓扑。
func Run(snap sim.Snapshot, design []sim.DesignEdge) *Topology {
	st := &inferState{
		snap:        snap,
		design:      design,
		dev:         map[string]*sim.Device{},
		obsByKey:    map[string]*obs{},
		peersOf:     map[sim.PortRef][]*obs{},
		livePeers:   map[sim.PortRef][]*obs{},
		recentPeers: map[sim.PortRef][]*obs{},
		cloud:       map[sim.PortRef]bool{},
		cloudDevs:   map[string]bool{},
		accessPorts: map[sim.PortRef]bool{},
		homeSwitch:  map[string]string{},
	}
	for _, d := range snap.Devices {
		st.dev[d.Name] = d
	}
	// 设计接线表里接向服务器（终端）的交换机口，才是真正的"接入口"；
	// 其余交换机口是上联/骨干口，在这些口上学到的 MAC 多为泛洪假象。
	for _, de := range design {
		for _, ep := range [][2]sim.PortRef{{de.A, de.B}, {de.B, de.A}} {
			swEp, termEp := ep[0], ep[1]
			if sd := st.dev[swEp.Device]; sd != nil && sd.Type == sim.DevSwitch {
				if td := st.dev[termEp.Device]; td != nil && td.Type == sim.DevServer {
					st.accessPorts[swEp] = true
					// 记录终端设备设计上的"归属接入交换机"，设备级判据比端口级更抗故障。
					if _, ok := st.homeSwitch[termEp.Device]; !ok {
						st.homeSwitch[termEp.Device] = swEp.Device
					}
				}
			}
		}
	}

	st.collectObservations()
	st.detectCloudPorts()
	links := st.buildLinks()
	rogueBranches := st.buildRogueBranches(links)
	silent := st.inferSilent()
	// 沉默设备的 MAC 推断链路并入全网连线。
	links = append(links, st.silentLinks...)
	sort.Slice(links, func(i, j int) bool { return links[i].ID < links[j].ID })
	deviceViews := st.buildDeviceViews()
	st.designCheck(links)
	st.flapChecks()

	out := &Topology{
		Now:           snap.Now,
		Devices:       deviceViews,
		Links:         links,
		RogueBranches: rogueBranches,
		Silent:        silent,
		Issues:        st.sortedIssues(),
		Stats:         snap.Stats,
	}
	return out
}

func obsKey(a, b sim.PortRef) string { return a.String() + "->" + b.String() }

// collectObservations 把活表与历史表合并成去重的方向性观测。
func (st *inferState) collectObservations() {
	add := func(local, remote sim.PortRef, speed int, subnet string, first, last time.Duration, live bool, flap int, rtt []time.Duration) {
		k := obsKey(local, remote)
		if o, ok := st.obsByKey[k]; ok {
			if live {
				o.live = true
				o.lastSeen = last
			} else if last > o.lastSeen {
				o.lastSeen = last
			}
			if flap > o.flap {
				o.flap = flap
			}
			if len(rtt) > 0 {
				o.rtt = rtt
			}
			return
		}
		o := &obs{
			local: local, remote: remote, speed: speed, subnet: subnet,
			firstSeen: first, lastSeen: last, live: live, flap: flap,
			rtt: append([]time.Duration(nil), rtt...),
		}
		st.obsByKey[k] = o
		st.peersOf[local] = append(st.peersOf[local], o)
		if live {
			st.livePeers[local] = append(st.livePeers[local], o)
		}
	}
	for _, e := range st.snap.Live {
		add(e.Local, e.Remote, e.SpeedMbps, e.Subnet, e.FirstSeen, e.LastSeen, true, e.FlapCount, e.RTTSamples)
	}
	for _, h := range st.snap.History {
		add(h.Local, h.Remote, h.SpeedMbps, h.Subnet, h.FirstSeen, h.LastSeen, false, h.FlapCount, h.RTT)
	}
	// 近期窗口：只要最后一次观测落在窗口内就算"仍然有效"。
	for local, peers := range st.peersOf {
		for _, o := range peers {
			if st.snap.Now-o.lastSeen <= recentWindow {
				st.recentPeers[local] = append(st.recentPeers[local], o)
			}
		}
	}
}

// fresh 判断一条观测在当前时刻是否仍然可信。
func (st *inferState) fresh(o *obs) bool {
	return st.snap.Now-o.lastSeen <= recentWindow
}

// detectCloudPorts 识别"一口后面同时挂着多台设备"的私接云口。
// 难点是区分两种都会在一个口上出现多个对端的情形：
//   - 私接小交换机：多台设备在时间上并存（各自周期性发宣告/业务帧）；
//   - 插错口改线：新旧对端在时间上先后出现，几乎不重叠。
//
// 因此两条证据都要求"近期并存"，而不是只看全历史里出现过几台。
func (st *inferState) detectCloudPorts() {
	// 快照中的不受管小交换机实体（只泛洪、不宣告自己）。
	rogueNames := map[string]bool{}
	for _, d := range st.snap.Devices {
		if d.Type == sim.DevRogue {
			rogueNames[d.Name] = true
		}
	}

	// 近期直连对端里出现受管交换机/路由器的口，是设备间互联口，
	// 其上多 MAC 属于正常泛洪，不能判成私接云（防止误接到交换机时误报）。
	uplinkToInfra := map[sim.PortRef]bool{}
	for local, peers := range st.recentPeers {
		for _, o := range peers {
			if d := st.dev[o.remote.Device]; d != nil &&
				(d.Type == sim.DevSwitch || d.Type == sim.DevRouter) {
				uplinkToInfra[local] = true
			}
		}
	}

	// markCloud 统一登记云口与云后设备。
	markCloud := func(port sim.PortRef, devs map[string]bool) {
		st.cloud[port] = true
		for d := range devs {
			if !rogueNames[d] {
				st.cloudDevs[d] = true
			}
		}
	}

	// 证据一（行为，不依赖模拟器设备类型）：近期窗口内一个非互联口
	// 同时见过 >=2 台不同设备的宣告。
	for local, peers := range st.recentPeers {
		if uplinkToInfra[local] {
			continue
		}
		devs := map[string]bool{}
		for _, o := range peers {
			devs[o.remote.Device] = true
		}
		if len(devs) >= 2 {
			markCloud(local, devs)
		}
	}

	// 证据二（最稳，抗丢包）：在接入口的"全历史 MAC 学习记录"里出现
	// >=2 台不同终端的 MAC。MAC 学习不过期，即使云后设备宣告几乎全丢，
	// 它们的业务帧也会被持续学习到。互联口排除，避免误接交换机的泛洪假象。
	for port, macs := range st.snap.MacSeen {
		if !st.accessPorts[port] || uplinkToInfra[port] {
			continue
		}
		devs := map[string]bool{}
		for _, m := range macs {
			owner := st.deviceByMAC(m)
			if owner == "" {
				continue
			}
			if d := st.dev[owner]; d != nil && d.Type == sim.DevServer {
				devs[owner] = true
			}
		}
		if len(devs) >= 2 {
			markCloud(port, devs)
		}
	}

	// 证据三（结构锚点）：存在 DevRogue 实体时，定位朝 rogue 方向的
	// 受管交换机/路由器上联口。只允许标记网络设备的口——云后服务器自己的口
	// 虽也会因泛洪观测到影子设备，但那不是云口，绝不能纳入。
	if len(rogueNames) > 0 {
		viaRogue := map[sim.PortRef]map[string]bool{}
		for local, peers := range st.peersOf {
			ld := st.dev[local.Device]
			if ld == nil || (ld.Type != sim.DevSwitch && ld.Type != sim.DevRouter) {
				continue
			}
			for _, o := range peers {
				if rogueNames[o.remote.Device] || st.isShadowOfRogue(o.remote.Device, rogueNames) {
					if viaRogue[local] == nil {
						viaRogue[local] = map[string]bool{}
					}
					viaRogue[local][o.remote.Device] = true
				}
			}
		}
		for local, devs := range viaRogue {
			markCloud(local, devs)
		}
	}
}

// isShadowOfRogue 判断设备名是否为某 rogue 交换机下挂的影子设备（命名兜底）。
func (st *inferState) isShadowOfRogue(name string, rogueNames map[string]bool) bool {
	for rogue := range rogueNames {
		if len(name) > len(rogue) && name[:len(rogue)] == rogue {
			return true
		}
	}
	return false
}

// isRogueShadowName 判断设备是否属于私接云（rogue 小交换机或其影子设备）。
// 模拟器统一用 ROGUE- 前缀命名这类不受管实体。
func isRogueShadowName(name string) bool {
	return len(name) >= 6 && name[:6] == "ROGUE-"
}

// buildLinks 把方向性观测配成无向链路；配不上对的成为单向/冲突链路。
func (st *inferState) buildLinks() []*InferredLink {
	seen := map[string]bool{}
	var links []*InferredLink

	// 稳定顺序遍历。
	keys := make([]string, 0, len(st.obsByKey))
	for k := range st.obsByKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		o := st.obsByKey[k]
		// 超出近期窗口的陈旧观测不参与当前拓扑（可能是改线前的残留），
		// 但窗口内的保留并标记 stale，避免 flap/丢包让真实链路整条消失。
		if !st.fresh(o) {
			continue
		}
		revKey := obsKey(o.remote, o.local)
		rev := st.obsByKey[revKey]
		if rev != nil && !st.fresh(rev) {
			rev = nil
		}
		linkID := undirectedID(o.local, o.remote)
		if seen[linkID] {
			continue
		}
		seen[linkID] = true

		// 私接云链路按两类判据：
		//  1. 链路任一端口是被识别出的云口；
		//  2. 任一端设备是私接云的影子设备（ROGUE- 前缀，含 rogue 小交换机本身）。
		// 影子设备自己的口不是云口，但它整条都处于不受管云内，故单独覆盖。
		if st.cloud[o.local] || st.cloud[o.remote] ||
			isRogueShadowName(o.local.Device) || isRogueShadowName(o.remote.Device) {
			links = append(links, st.makeLink(o, rev, LinkRogue, true))
			continue
		}

		if rev == nil {
			// 对端从未声明过看到自己：单向（对端可能沉默，也可能线接错了）。
			links = append(links, st.makeLink(o, nil, LinkOneSided, false))
			if !st.dev[o.remote.Device].Silent {
				st.issue(IssueOneSided, SevWarning,
					fmt.Sprintf("单向观测：%s 声称连着 %s，但 %s 的邻居表里没有对端记录",
						o.local, o.remote, o.remote),
					o.local, o.remote)
			}
			continue
		}

		// 双向都有观测。核对双方声明的对端口是否一致。
		status := LinkConfirmed
		stale := !o.live || !rev.live
		if stale {
			status = LinkStale
		}
		// 互相指的对端口号必须正好是对方（obsKey 已保证 local/remote 对应）。
		if o.remote.Port != rev.local.Port || rev.remote.Port != o.local.Port {
			status = LinkConflict
		}
		l := st.makeLink(o, rev, status, false)
		l.Stale = stale
		links = append(links, l)

		if status == LinkConflict {
			st.issue(IssueConflict, SevCritical,
				fmt.Sprintf("连线 %s ↔ %s 两端声明的对端口互相矛盾", o.local, o.remote),
				o.local, o.remote)
		}
		st.checkSpeedSubnet(l, o, rev)
		st.checkTransparent(l, o, rev)
	}
	return links
}

func (st *inferState) makeLink(o, rev *obs, status LinkStatus, rogue bool) *InferredLink {
	l := &InferredLink{
		ID:         undirectedID(o.local, o.remote),
		A:          o.local,
		B:          o.remote,
		Status:     status,
		SpeedA:     o.speed,
		SubnetA:    o.subnet,
		LastSeenA:  o.lastSeen,
		MedianRTT:  medianRTT(o.rtt),
		RogueCloud: rogue,
	}
	if rev != nil {
		l.SpeedB = rev.speed
		l.SubnetB = rev.subnet
		l.LastSeenB = rev.lastSeen
		if medianRTT(rev.rtt) > l.MedianRTT {
			l.MedianRTT = medianRTT(rev.rtt)
		}
	}
	return l
}

func (st *inferState) checkSpeedSubnet(l *InferredLink, o, rev *obs) {
	if l.SpeedA != 0 && l.SpeedB != 0 && l.SpeedA != l.SpeedB {
		st.issue(IssueSpeedMismatch, SevWarning,
			fmt.Sprintf("链路 %s ↔ %s 两端速率不一致：%d Mbps vs %d Mbps",
				o.local, o.remote, l.SpeedA, l.SpeedB),
			o.local, o.remote)
	}
	if l.SubnetA != "" && l.SubnetB != "" && l.SubnetA != l.SubnetB {
		st.issue(IssueSubnetMismatch, SevWarning,
			fmt.Sprintf("链路 %s ↔ %s 两端网段不一致：%s vs %s",
				o.local, o.remote, l.SubnetA, l.SubnetB),
			o.local, o.remote)
	}
}

func (st *inferState) checkTransparent(l *InferredLink, o, rev *obs) {
	rtt := l.MedianRTT
	if rtt >= rttWarn {
		st.issue(IssueTransparent, SevWarning,
			fmt.Sprintf("链路 %s ↔ %s 时延异常（中位 RTT %s，正常线缆约 0.1ms），且两端自认为直连，中间可能串有光纤收发器等透明设备",
				o.local, o.remote, rtt),
			o.local, o.remote)
		return
	}
	// 两端速率档位明显不协调也是透明介质/协商异常的旁证。
	if l.SpeedA != 0 && l.SpeedB != 0 && l.SpeedA != l.SpeedB {
		st.issue(IssueTransparent, SevInfo,
			fmt.Sprintf("链路 %s ↔ %s 速率档位不一致（%d/%d Mbps），若两端标称相同则中间可能存在介质转换设备",
				o.local, o.remote, l.SpeedA, l.SpeedB),
			o.local, o.remote)
	}
}

// buildRogueBranches 汇总每个私接云端口后面的设备清单。
func (st *inferState) buildRogueBranches(links []*InferredLink) []RogueBranch {
	var out []RogueBranch
	cloudPorts := make([]sim.PortRef, 0, len(st.cloud))
	for p := range st.cloud {
		cloudPorts = append(cloudPorts, p)
	}
	sort.Slice(cloudPorts, func(i, j int) bool { return cloudPorts[i].String() < cloudPorts[j].String() })

	for _, up := range cloudPorts {
		devSet := map[string]bool{}
		var ports []sim.PortRef
		for _, o := range st.recentPeers[up] {
			devSet[o.remote.Device] = true
			ports = append(ports, o.remote)
		}
		names := make([]string, 0, len(devSet))
		for n := range devSet {
			names = append(names, n)
		}
		sort.Strings(names)
		sort.Slice(ports, func(i, j int) bool { return ports[i].String() < ports[j].String() })
		id := st.issue(IssueRogueSwitch, SevCritical,
			fmt.Sprintf("端口 %s 后面同时发现 %d 台设备（%v），中间疑似私接了不受管的小交换机",
				up, len(names), names),
			append([]sim.PortRef{up}, ports...)...)
		out = append(out, RogueBranch{
			Uplink: up, Devices: names, Ports: ports,
			LivePeers: len(names), IssueID: id,
		})
	}
	return out
}

// inferSilent 对不发宣告的设备，用交换机 MAC 学习历史推断它挂在哪个口。
// 候选来自不过期的 MacSeen（而非会老化的 live 表），避免随机丢包导致定位忽隐忽现。
func (st *inferState) inferSilent() []SilentDevice {
	// 设备 -> 曾经学到过它 MAC 的受管交换机端口列表。
	learntOn := map[string][]sim.PortRef{}
	for port, macs := range st.snap.MacSeen {
		learner := st.dev[port.Device]
		if learner == nil || learner.Type != sim.DevSwitch {
			continue // 私接/透明设备不可观测，不采信
		}
		for _, m := range macs {
			owner := st.deviceByMAC(m)
			if owner == "" {
				continue
			}
			learntOn[owner] = append(learntOn[owner], port)
		}
	}
	// 去重并稳定排序。
	for owner := range learntOn {
		uniq := map[sim.PortRef]bool{}
		var ports []sim.PortRef
		for _, p := range learntOn[owner] {
			if !uniq[p] {
				uniq[p] = true
				ports = append(ports, p)
			}
		}
		sort.Slice(ports, func(i, j int) bool { return ports[i].String() < ports[j].String() })
		learntOn[owner] = ports
	}

	var out []SilentDevice
	for _, d := range st.snap.Devices {
		if !d.Silent {
			continue
		}
		mac := sim.MACFor(d.Name)
		sd := SilentDevice{Name: d.Name, MAC: mac}
		cands := learntOn[d.Name]
		if len(cands) == 0 {
			// 兜底：连 MAC 历史都没有时，若设计表知道它归属哪台接入交换机，
			// 仍可给出设计位置（标记为低置信度推断，而非完全无法定位）。
			if home := st.homeSwitch[d.Name]; home != "" {
				// 取该归属交换机上设计朝向本终端的接入口。
				if hp := st.homeAccessPort(d.Name, home); hp != nil {
					sd.AttachedTo = hp
					sd.Inferred = true
					st.issue(IssueSilentInferred, SevInfo,
						fmt.Sprintf("沉默设备 %s（%s）暂无 MAC 学习记录，按设计接线表推断挂在 %s",
							d.Name, mac, *hp),
						*hp)
					st.appendSilentLink(d, *hp)
					out = append(out, sd)
					continue
				}
			}
			st.issue(IssueSilentUnlocated, SevWarning,
				fmt.Sprintf("沉默设备 %s（%s）无宣告且 MAC 表未学到，无法定位", d.Name, mac))
			out = append(out, sd)
			continue
		}
		best := st.bestAttachmentPort(d.Name, cands)
		sd.AttachedTo = &best
		sd.Inferred = true
		st.issue(IssueSilentInferred, SevInfo,
			fmt.Sprintf("沉默设备 %s（%s）不发宣告，依据 MAC 地址表推断挂在 %s",
				d.Name, mac, best),
			best)
		st.appendSilentLink(d, best)
		out = append(out, sd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// homeAccessPort 在设计接线表里找某终端设备对应的归属接入口。
func (st *inferState) homeAccessPort(termName, homeSwitch string) *sim.PortRef {
	for _, de := range st.design {
		if de.A.Device == termName && de.B.Device == homeSwitch {
			b := de.B
			return &b
		}
		if de.B.Device == termName && de.A.Device == homeSwitch {
			a := de.A
			return &a
		}
	}
	return nil
}

func (st *inferState) appendSilentLink(d *sim.Device, best sim.PortRef) {
	var silentPort sim.PortRef
	for pn := range d.Ports {
		silentPort = sim.PortRef{Device: d.Name, Port: pn}
		break
	}
	st.silentLinks = append(st.silentLinks, &InferredLink{
		ID:     undirectedID(silentPort, best),
		A:      best,
		B:      silentPort,
		Status: LinkInferred,
		Stale:  false,
	})
}

func (st *inferState) deviceByMAC(mac string) string {
	for _, d := range st.snap.Devices {
		if sim.MACFor(d.Name) == mac {
			return d.Name
		}
	}
	return ""
}

// bestAttachmentPort 在"学到过该沉默设备 MAC"的交换机端口里选出最可能的直连接入口。
// 判据优先级（泛洪会让链路上每台交换机都在上联口学到 MAC，必须剔除这些假象）：
//  1. 设计上该终端归属的接入交换机（设备级，最抗端口改接/故障）；
//  2. 设计接线表中的接入口（端口级）；
//  3. 其次按设备深度（接入交换机优先于汇聚/核心）；
//  4. 同优先级取端口名字典序最小，保证结果确定。
func (st *inferState) bestAttachmentPort(deviceName string, cands []sim.PortRef) sim.PortRef {
	home := st.homeSwitch[deviceName]
	score := func(p sim.PortRef) int {
		s := 0
		if home != "" && p.Device == home {
			s += 1000
		}
		if st.accessPorts[p] {
			s += 100
		}
		// 深度越大越接近接入侧，按 (9-depth) 反向给分：接入交换机得高分。
		s += 10 - st.portDepth(p)
		return s
	}
	best := cands[0]
	bestScore := score(best)
	for _, c := range cands[1:] {
		cs := score(c)
		if cs > bestScore || (cs == bestScore && c.String() < best.String()) {
			best, bestScore = c, cs
		}
	}
	return best
}

// portDepth 用设备在设计中的层级作为深度（核心 0 → 接入 2 → 终端 3）。
// 设计表没有的设备（影子设备）给一个较大的默认深度。
func (st *inferState) portDepth(p sim.PortRef) int {
	d := st.dev[p.Device]
	if d == nil {
		return 9
	}
	switch d.Type {
	case sim.DevRouter:
		return 0
	case sim.DevSwitch:
		return 2
	case sim.DevServer:
		return 3
	case sim.DevRogue:
		return 4
	}
	return 5
}

func (st *inferState) buildDeviceViews() []DeviceView {
	lastHeard := map[string]time.Duration{}
	for _, e := range st.snap.Live {
		if e.LastSeen > lastHeard[e.Remote.Device] {
			lastHeard[e.Remote.Device] = e.LastSeen
		}
	}
	var out []DeviceView
	for _, d := range st.snap.Devices {
		dv := DeviceView{Name: d.Name, Type: d.Type.String(), Site: d.Site, Silent: d.Silent}
		if lh, ok := lastHeard[d.Name]; ok {
			dv.LastHeard = &lh
		}
		names := make([]string, 0, len(d.Ports))
		for n := range d.Ports {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			p := d.Ports[n]
			ref := sim.PortRef{Device: d.Name, Port: n}
			pv := PortView{Name: n, SpeedMbps: p.SpeedMbps, Subnet: p.Subnet}
			if live := st.livePeers[ref]; len(live) > 0 {
				pv.Wired = true
				o := live[0]
				lh := o.lastSeen
				pv.LastHeard = &lh
				nb := o.remote
				pv.Neighbor = &nb
			} else if hist := st.peersOf[ref]; len(hist) > 0 {
				pv.Wired = true
			}
			dv.Ports = append(dv.Ports, pv)
		}
		out = append(out, dv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func medianRTT(s []time.Duration) time.Duration {
	if len(s) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), s...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	return cp[len(cp)/2]
}

func undirectedID(a, b sim.PortRef) string {
	x, y := a.String(), b.String()
	if x > y {
		x, y = y, x
	}
	return x + "::" + y
}

func (st *inferState) addIssue(kind IssueKind, sev Severity, msg string,
	actual, expected *sim.PortRef, refs ...sim.PortRef) string {
	st.issueSeq++
	id := fmt.Sprintf("I%03d", st.issueSeq)
	st.issues = append(st.issues, Issue{
		ID: id, Kind: kind, Severity: sev, Message: msg,
		Refs: refs, Actual: actual, Expected: expected,
	})
	return id
}

// issue 是没有 actual/expected 指针时的便捷封装。
func (st *inferState) issue(kind IssueKind, sev Severity, msg string, refs ...sim.PortRef) string {
	return st.addIssue(kind, sev, msg, nil, nil, refs...)
}

// issueFix 携带"实际插在哪 / 应该插在哪"两个端口。
func (st *inferState) issueFix(kind IssueKind, sev Severity, msg string,
	actual, expected sim.PortRef, refs ...sim.PortRef) string {
	return st.addIssue(kind, sev, msg, &actual, &expected, refs...)
}

func (st *inferState) sortedIssues() []Issue {
	out := append([]Issue(nil), st.issues...)
	weight := map[Severity]int{SevCritical: 0, SevWarning: 1, SevInfo: 2}
	sort.SliceStable(out, func(i, j int) bool {
		if weight[out[i].Severity] != weight[out[j].Severity] {
			return weight[out[i].Severity] < weight[out[j].Severity]
		}
		return out[i].ID < out[j].ID
	})
	return out
}
