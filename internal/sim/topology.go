package sim

import (
	"fmt"
	"time"
)

// DesignEdge 是设计接线表里的一条线（标准答案：应该怎么接）。
type DesignEdge struct {
	A, B             PortRef
	Kind             string // backbone / uplink / access
	SpeedA, SpeedB   int
	SubnetA, SubnetB string
}

// Scale 描述一种自测网络规模。
type Scale struct {
	Name             string
	Sites            int
	AccessPerSite    int
	ServersPerAccess int
	TwoCore          bool
	TwoAgg           bool
}

func Scales() []Scale {
	return []Scale{
		{Name: "small", Sites: 2, AccessPerSite: 1, ServersPerAccess: 3, TwoCore: false, TwoAgg: false},
		{Name: "medium", Sites: 4, AccessPerSite: 2, ServersPerAccess: 4, TwoCore: true, TwoAgg: true},
		{Name: "large", Sites: 8, AccessPerSite: 2, ServersPerAccess: 5, TwoCore: true, TwoAgg: true},
	}
}

// BuildResult 是生成结果：健康网络的引擎 + 设计接线表 + 布局深度。
type BuildResult struct {
	Engine *Engine
	Design []DesignEdge
	Depth  map[string]int
}

type portCursor struct{ n int }

func newDevice(name, site string, t DeviceType, portCount int, interval, hold time.Duration, silent bool) *Device {
	d := &Device{
		Name: name, Type: t, Site: site,
		Ports:            map[string]*Port{},
		AnnounceInterval: interval,
		HoldTime:         hold,
		Silent:           silent,
	}
	// 预建全部物理口：已用口按需改速率/网段，未用口作为空闲口（插错口的落点）。
	for i := 1; i <= portCount; i++ {
		var pname string
		switch t {
		case DevRouter:
			pname = routerPortName(i)
		case DevServer:
			pname = serverPortName(i - 1)
		default:
			pname = switchPortName(i)
		}
		d.Ports[pname] = &Port{Name: pname, SpeedMbps: 1000, Subnet: "0.0.0.0/0", Enabled: true}
	}
	return d
}

func switchPortName(i int) string { return fmt.Sprintf("GE1/0/%d", i) }
func routerPortName(i int) string { return fmt.Sprintf("GE0/0/%d", i) }
func serverPortName(i int) string { return fmt.Sprintf("eth%d", i) }

// BuildHealthy 用固定 seed 生成一个健康（无故障）网络。
func BuildHealthy(seed int64, sc Scale) *BuildResult {
	eng := NewEngine(EngineConfig{Seed: seed, Tick: 100 * time.Millisecond})
	cursor := map[string]*portCursor{}
	depth := map[string]int{}
	var design []DesignEdge
	subnetSeq := 200

	nextPort := func(dev *Device, speed int, subnet string) *Port {
		c := cursor[dev.Name]
		if c == nil {
			c = &portCursor{}
			cursor[dev.Name] = c
		}
		c.n++
		var name string
		switch dev.Type {
		case DevRouter:
			name = routerPortName(c.n)
		case DevServer:
			name = serverPortName(c.n - 1)
		default:
			name = switchPortName(c.n)
		}
		p, ok := dev.Ports[name]
		if !ok {
			p = &Port{Name: name, Enabled: true}
			dev.Ports[name] = p
		}
		p.SpeedMbps = speed
		p.Subnet = subnet
		p.Enabled = true
		return p
	}

	// 端口按需创建。
	link := func(aDev, bDev *Device, speed int, kind string) {
		sn := fmt.Sprintf("10.%d.%d.0/30", subnetSeq/256, subnetSeq%256)
		subnetSeq++
		pa := nextPort(aDev, speed, sn)
		pb := nextPort(bDev, speed, sn)
		eng.AddLink(PortRef{aDev.Name, pa.Name}, PortRef{bDev.Name, pb.Name})
		design = append(design, DesignEdge{
			A: PortRef{aDev.Name, pa.Name}, B: PortRef{bDev.Name, pb.Name},
			Kind: kind, SpeedA: speed, SpeedB: speed, SubnetA: sn, SubnetB: sn,
		})
	}

	// 1. 核心路由器。
	var cores []*Device
	coreN := 1
	if sc.TwoCore {
		coreN = 2
	}
	for i := 1; i <= coreN; i++ {
		d := newDevice(fmt.Sprintf("CR%d", i), "HQ", DevRouter, 24, DefaultAnnounceInterval, DefaultHoldTime, false)
		eng.AddDevice(d)
		depth[d.Name] = 0
		cores = append(cores, d)
	}
	if len(cores) == 2 {
		link(cores[0], cores[1], 10000, "backbone")
	}

	// 2. 汇聚交换机。
	var aggs []*Device
	aggN := 1
	if sc.TwoAgg {
		aggN = 2
	}
	for i := 1; i <= aggN; i++ {
		d := newDevice(fmt.Sprintf("AGG%d", i), "HQ", DevSwitch, 24, DefaultAnnounceInterval, DefaultHoldTime, false)
		eng.AddDevice(d)
		depth[d.Name] = 1
		aggs = append(aggs, d)
		for _, cr := range cores {
			link(cr, d, 10000, "backbone")
		}
	}

	// 3. 各基地：接入交换机 + 下联服务器。
	for s := 1; s <= sc.Sites; s++ {
		site := fmt.Sprintf("SITE%d", s)
		accessSeg := fmt.Sprintf("10.%d.1.0/24", s)
		for a := 1; a <= sc.AccessPerSite; a++ {
			swName := fmt.Sprintf("%s-ASW%d", site, a)
			asw := newDevice(swName, site, DevSwitch, 24, DefaultAnnounceInterval, DefaultHoldTime, false)
			eng.AddDevice(asw)
			depth[swName] = 2

			// 单上联（保树形、无二层环），在汇聚之间轮询。
			up := aggs[(s+a)%len(aggs)]
			link(up, asw, 1000, "uplink")

			for v := 1; v <= sc.ServersPerAccess; v++ {
				srvName := fmt.Sprintf("%s-SRV%d-%d", site, a, v)
				srv := newDevice(srvName, site, DevServer, 2, DefaultAnnounceInterval, DefaultHoldTime, false)
				eng.AddDevice(srv)
				depth[srvName] = 3
				pa := nextPort(asw, 1000, accessSeg)
				pb := nextPort(srv, 1000, accessSeg)
				eng.AddLink(PortRef{asw.Name, pa.Name}, PortRef{srv.Name, pb.Name})
				design = append(design, DesignEdge{
					A: PortRef{asw.Name, pa.Name}, B: PortRef{srv.Name, pb.Name},
					Kind: "access", SpeedA: 1000, SpeedB: 1000,
					SubnetA: accessSeg, SubnetB: accessSeg,
				})
			}
		}
	}

	return &BuildResult{Engine: eng, Design: design, Depth: depth}
}
