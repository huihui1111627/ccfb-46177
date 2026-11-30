package discovery_test

import (
	"testing"
	"time"

	"topodisc/internal/discovery"
	"topodisc/internal/sim"
)

// buildMini 构造一个最小的健康网络：交换机 ASW 下联两台服务器。
func buildMini() (*sim.Engine, []sim.DesignEdge) {
	eng := sim.NewEngine(sim.EngineConfig{Seed: 1})
	asw := &sim.Device{Name: "ASW", Type: sim.DevSwitch, Site: "S1",
		Ports: map[string]*sim.Port{
			"GE1": {Name: "GE1", SpeedMbps: 1000, Subnet: "10.0.0.0/24", Enabled: true},
			"GE2": {Name: "GE2", SpeedMbps: 1000, Subnet: "10.0.0.0/24", Enabled: true},
		},
		AnnounceInterval: time.Second, HoldTime: 3 * time.Second}
	s1 := &sim.Device{Name: "SRV1", Type: sim.DevServer, Site: "S1",
		Ports:            map[string]*sim.Port{"eth0": {Name: "eth0", SpeedMbps: 1000, Subnet: "10.0.0.0/24", Enabled: true}},
		AnnounceInterval: time.Second, HoldTime: 3 * time.Second}
	s2 := &sim.Device{Name: "SRV2", Type: sim.DevServer, Site: "S1",
		Ports:            map[string]*sim.Port{"eth0": {Name: "eth0", SpeedMbps: 1000, Subnet: "10.0.0.0/24", Enabled: true}},
		AnnounceInterval: time.Second, HoldTime: 3 * time.Second}
	eng.AddDevice(asw)
	eng.AddDevice(s1)
	eng.AddDevice(s2)
	eng.AddLink(sim.PortRef{Device: "ASW", Port: "GE1"}, sim.PortRef{Device: "SRV1", Port: "eth0"})
	eng.AddLink(sim.PortRef{Device: "ASW", Port: "GE2"}, sim.PortRef{Device: "SRV2", Port: "eth0"})
	design := []sim.DesignEdge{
		{A: sim.PortRef{Device: "ASW", Port: "GE1"}, B: sim.PortRef{Device: "SRV1", Port: "eth0"},
			Kind: "access", SpeedA: 1000, SpeedB: 1000, SubnetA: "10.0.0.0/24", SubnetB: "10.0.0.0/24"},
		{A: sim.PortRef{Device: "ASW", Port: "GE2"}, B: sim.PortRef{Device: "SRV2", Port: "eth0"},
			Kind: "access", SpeedA: 1000, SpeedB: 1000, SubnetA: "10.0.0.0/24", SubnetB: "10.0.0.0/24"},
	}
	return eng, design
}

func advance(eng *sim.Engine, d time.Duration) {
	for t := time.Duration(0); t < d; t += 100 * time.Millisecond {
		eng.Advance(100 * time.Millisecond)
	}
}

func hasIssue(t *testing.T, topo *discovery.Topology, kind discovery.IssueKind) bool {
	t.Helper()
	for _, is := range topo.Issues {
		if is.Kind == kind {
			return true
		}
	}
	return false
}

// TestHealthyNoCritical：健康网络不应产生 critical 告警。
func TestHealthyNoCritical(t *testing.T) {
	eng, design := buildMini()
	advance(eng, 6*time.Second)
	topo := discovery.Run(eng.Snapshot(), design)
	for _, is := range topo.Issues {
		if is.Severity == discovery.SevCritical {
			t.Fatalf("健康网络出现 critical 告警：%s", is.Message)
		}
	}
}

// TestSpeedMismatch：改掉一端速率后应产生速率不一致告警。
func TestSpeedMismatch(t *testing.T) {
	eng, design := buildMini()
	advance(eng, 4*time.Second)
	eng.Devices()["SRV1"].Ports["eth0"].SpeedMbps = 100
	advance(eng, 4*time.Second)
	topo := discovery.Run(eng.Snapshot(), design)
	if !hasIssue(t, topo, discovery.IssueSpeedMismatch) {
		t.Fatal("未检出速率不一致")
	}
}

// TestSilentInferred：服务器停止宣告后，应能靠 MAC 表推断其挂接口。
func TestSilentInferred(t *testing.T) {
	eng, design := buildMini()
	advance(eng, 4*time.Second)
	eng.Devices()["SRV1"].Silent = true
	advance(eng, 8*time.Second)
	topo := discovery.Run(eng.Snapshot(), design)
	found := false
	for _, sd := range topo.Silent {
		if sd.Name == "SRV1" && sd.Inferred && sd.AttachedTo != nil &&
			sd.AttachedTo.Device == "ASW" {
			found = true
		}
	}
	if !found {
		t.Fatalf("沉默设备 SRV1 未被正确推断到 ASW：%+v", topo.Silent)
	}
}
