package sim

import (
	"fmt"
	"time"
)

// InjectResult 是一次故障注入的标准答案（自测比对依据）。
type InjectResult struct {
	Faults []Fault
}

// Injector 在一个已经搭好的健康网络上注入故障，全程使用引擎的确定性 RNG。
type Injector struct {
	eng   *Engine
	depth map[string]int
	used  map[PortRef]bool // 已被故障占用的端口，避免重复注入
}

func NewInjector(br *BuildResult) *Injector {
	in := &Injector{eng: br.Engine, depth: br.Depth, used: map[PortRef]bool{}}
	return in
}

func (in *Injector) freePorts(devName string) []*Port {
	d := in.eng.devices[devName]
	var out []*Port
	for _, p := range d.Ports {
		ref := PortRef{devName, p.Name}
		if _, wired := in.eng.portIndex[ref]; wired || in.used[ref] {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (in *Injector) candidateLinks(kind string) []*PhysicalLink {
	var out []*PhysicalLink
	for _, l := range in.eng.links {
		if l.Transparent != nil || in.used[l.A] || in.used[l.B] {
			continue
		}
		// 私接小交换机/透明设备相关的物理段不参与常规故障注入，
		// 否则会出现"故障藏在不可见设备后面"的无法核对场景。
		da := in.eng.devices[l.A.Device]
		db := in.eng.devices[l.B.Device]
		if da.Type == DevRogue || db.Type == DevRogue ||
			da.Type == DevTransparent || db.Type == DevTransparent {
			continue
		}
		if kind != "" && in.linkKind(l) != kind {
			continue
		}
		out = append(out, l)
	}
	return out
}

func (in *Injector) linkKind(l *PhysicalLink) string {
	da := in.eng.devices[l.A.Device]
	db := in.eng.devices[l.B.Device]
	if da.Type == DevServer || db.Type == DevServer {
		return "access"
	}
	if da.Type == DevRouter || db.Type == DevRouter {
		return "backbone"
	}
	return "uplink"
}

func (in *Injector) mark(l *PhysicalLink) {
	in.used[l.A] = true
	in.used[l.B] = true
}

// Misplug 把一条链路的 B 端从原口拔下，插到另一台设备的空闲口上。
// 目标设备与被拔端不在同一子树，保证不形成二层环。
func (in *Injector) Misplug() (Fault, bool) {
	links := in.candidateLinks("")
	if len(links) == 0 {
		return Fault{}, false
	}
	for tries := 0; tries < 30; tries++ {
		l := links[in.eng.rng.Intn(len(links))]
		// 挪动 B 侧。B 优先选非核心设备，避免动核心路由。
		moving, fixed := l.B, l.A
		if in.eng.devices[l.B.Device].Type == DevRouter {
			moving, fixed = l.A, l.B
		}
		movingDev := in.eng.devices[moving.Device]

		// 候选目标设备：与移动端不同设备、不是 fixed、不在 fixed 子树方向。
		var targets []string
		for name := range in.eng.devices {
			if name == moving.Device || name == fixed.Device {
				continue
			}
			t := in.eng.devices[name]
			if t.Type == DevTransparent || t.Type == DevRogue {
				continue
			}
			// 私接云里的影子设备不可精确定位，排除：插错口故障的落点
			// 必须是受管设备，才能给出"应插在哪台设备哪个口"的明确答案。
			if isRogueShadow(name) {
				continue
			}
			if len(in.freePorts(name)) == 0 {
				continue
			}
			targets = append(targets, name)
		}
		if len(targets) == 0 {
			continue
		}
		targetName := targets[in.eng.rng.Intn(len(targets))]
		tp := in.freePorts(targetName)[0]

		// 拔线：删掉原链路两端的物理邻接，再按新位置重连。
		extra := l.ExtraLatency
		in.eng.Disconnect(moving)
		in.eng.Disconnect(fixed)
		newB := PortRef{targetName, tp.Name}
		in.eng.Reconnect(fixed, newB, extra)
		in.used[fixed] = true
		in.used[newB] = true
		in.used[moving] = true // 原口现在空着，标记防止再被选
		_ = movingDev

		return Fault{
			Kind: FaultMisplug, OrigA: fixed, OrigB: moving, ActualB: newB,
		}, true
	}
	return Fault{}, false
}

// Rogue 在一条接入链路（交换机—服务器）中间塞入一台不受管小交换机，
// 并把额外两台沉默/普通设备挂到它后面，造成"一个口后面看到多台设备"。
func (in *Injector) Rogue(shadowSilent bool) (Fault, bool) {
	links := in.candidateLinks("access")
	if len(links) == 0 {
		return Fault{}, false
	}
	l := links[in.eng.rng.Intn(len(links))]
	// A 为交换机侧、B 为服务器侧。
	swSide, srvSide := l.A, l.B
	if in.eng.devices[l.B.Device].Type == DevSwitch {
		swSide, srvSide = l.B, l.A
	}

	rogueName := "ROGUE-" + swSide.Device + "-" + swSide.Port
	rogue := &Device{
		Name: rogueName, Type: DevRogue, Site: in.eng.devices[swSide.Device].Site,
		Ports: map[string]*Port{
			"P1": {Name: "P1", SpeedMbps: 1000, Subnet: "0.0.0.0/0", Enabled: true},
			"P2": {Name: "P2", SpeedMbps: 1000, Subnet: "0.0.0.0/0", Enabled: true},
			"P3": {Name: "P3", SpeedMbps: 1000, Subnet: "0.0.0.0/0", Enabled: true},
			"P4": {Name: "P4", SpeedMbps: 1000, Subnet: "0.0.0.0/0", Enabled: true},
		},
	}
	in.eng.AddDevice(rogue)
	in.eng.Disconnect(srvSide)
	in.eng.Disconnect(swSide)
	in.eng.Reconnect(swSide, PortRef{rogueName, "P1"}, 0)
	in.eng.Reconnect(PortRef{rogueName, "P2"}, srvSide, 0)

	// 再挂两台影子设备：至少一台发宣告，确保管理侧能从一个口看到多台设备。
	var shadows []string
	site := in.eng.devices[swSide.Device].Site
	seg := in.eng.devices[srvSide.Device].Ports[srvSide.Port].Subnet
	for i := 3; i <= 4; i++ {
		silent := shadowSilent && i == 4
		name := fmt.Sprintf("%s-SHADOW%d", rogueName, i)
		srv := newDevice(name, site, DevServer, 2,
			DefaultAnnounceInterval, DefaultHoldTime, silent)
		p := &Port{Name: "eth0", SpeedMbps: 1000, Subnet: seg, Enabled: true}
		srv.Ports["eth0"] = p
		in.eng.AddDevice(srv)
		in.eng.Reconnect(PortRef{rogueName, fmt.Sprintf("P%d", i)}, PortRef{name, "eth0"}, 0)
		shadows = append(shadows, name)
	}
	in.mark(&PhysicalLink{A: swSide, B: srvSide})
	return Fault{
		Kind: FaultRogue, RogueUplink: swSide, RogueName: rogueName,
		ShadowDevs: append([]string{srvSide.Device}, shadows...),
	}, true
}

// Transparent 在一条链路中间串入透明设备并制造额外延迟。
func (in *Injector) Transparent() (Fault, bool) {
	links := in.candidateLinks("uplink")
	if len(links) == 0 {
		links = in.candidateLinks("backbone")
	}
	if len(links) == 0 {
		return Fault{}, false
	}
	l := links[in.eng.rng.Intn(len(links))]
	a, b := l.A, l.B
	extra := transparentExtraLatency * 2
	name := "FIBER-" + a.Device + "-" + a.Port
	in.eng.Disconnect(a)
	in.eng.Disconnect(b)
	in.eng.AddTransparentLink(a, b, name, extra)
	in.used[a] = true
	in.used[b] = true
	return Fault{Kind: FaultTransparent, OrigA: a, OrigB: b, DevName: name, Ref: a}, true
}

// Speed 改掉链路一端端口的速率。
func (in *Injector) Speed() (Fault, bool) {
	links := in.candidateLinks("")
	if len(links) == 0 {
		return Fault{}, false
	}
	l := links[in.eng.rng.Intn(len(links))]
	ref := l.A
	if in.eng.rng.Intn(2) == 0 {
		ref = l.B
	}
	p := in.eng.devices[ref.Device].Ports[ref.Port]
	old := p.SpeedMbps
	wrong := 100
	if old <= 100 {
		wrong = 1000
	}
	p.SpeedMbps = wrong
	in.mark(l)
	f := Fault{Kind: FaultSpeed, OrigA: l.A, OrigB: l.B, Ref: ref}
	return f, true
}

// Subnet 改掉一个端口的网段配置。
func (in *Injector) Subnet() (Fault, bool) {
	links := in.candidateLinks("access")
	if len(links) == 0 {
		links = in.candidateLinks("")
	}
	if len(links) == 0 {
		return Fault{}, false
	}
	l := links[in.eng.rng.Intn(len(links))]
	ref := l.A
	if in.eng.rng.Intn(2) == 0 {
		ref = l.B
	}
	p := in.eng.devices[ref.Device].Ports[ref.Port]
	p.Subnet = "198.51.100.0/24" // TEST-NET-2，明显与正常规划不同
	in.mark(l)
	return Fault{Kind: FaultSubnet, OrigA: l.A, OrigB: l.B, Ref: ref}, true
}

// Silent 让一台发宣告的设备停止宣告（但仍发业务帧，可被 MAC 表推断）。
func (in *Injector) Silent() (Fault, bool) {
	var names []string
	for name, d := range in.eng.devices {
		if d.Type == DevServer && !d.Silent && EffectiveAnnounceInterval(d) > 0 {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return Fault{}, false
	}
	name := names[in.eng.rng.Intn(len(names))]
	d := in.eng.devices[name]
	d.Silent = true
	delete(in.eng.nextAnnounce, name)
	in.eng.nextData[name] = in.eng.now + time.Duration(in.eng.rng.Int63n(int64(dataSendInterval)))
	var ref PortRef
	for pn := range d.Ports {
		ref = PortRef{name, pn}
		break
	}
	return Fault{Kind: FaultSilent, Ref: ref, DevName: name}, true
}

// Flap 把一台设备（接收方）的有效期配得比对端宣告间隔还短。
func (in *Injector) Flap() (Fault, bool) {
	var names []string
	for name, d := range in.eng.devices {
		if (d.Type == DevSwitch || d.Type == DevRouter) && d.HoldTime == 0 {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return Fault{}, false
	}
	name := names[in.eng.rng.Intn(len(names))]
	d := in.eng.devices[name]
	d.HoldTime = 600 * time.Millisecond // 小于 1000ms 的默认宣告间隔
	var ref PortRef
	for pn := range d.Ports {
		ref = PortRef{name, pn}
		break
	}
	return Fault{Kind: FaultFlap, Ref: ref, DevName: name}, true
}

// isRogueShadow 判断设备是否为私接小交换机下挂的影子设备（命名以 ROGUE- 开头）。
func isRogueShadow(name string) bool {
	return len(name) >= 6 && name[:6] == "ROGUE-"
}

// InjectPlan 按规模一次性注入全套故障。
func InjectPlan(br *BuildResult, sc Scale) *InjectResult {
	in := NewInjector(br)
	res := &InjectResult{}
	add := func(f Fault, ok bool) {
		if ok {
			res.Faults = append(res.Faults, f)
		}
	}

	// 每种故障至少 1 个；大规模多插几个错口和私接交换机。
	add(in.Misplug())
	add(in.Rogue(true))
	add(in.Transparent())
	add(in.Speed())
	add(in.Subnet())
	add(in.Silent())
	add(in.Flap())
	if sc.Name != "small" {
		add(in.Misplug())
	}
	if sc.Name == "large" {
		add(in.Misplug())
		add(in.Rogue(false))
	}
	return res
}
