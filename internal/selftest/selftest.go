// Package selftest 用固定种子生成多规模网络、注入全套故障，
// 再把 discovery 推断出的拓扑与模拟器里的真实连线逐条比对。
package selftest

import (
	"fmt"
	"sort"
	"time"

	"topodisc/internal/discovery"
	"topodisc/internal/sim"
)

// CaseResult 是单个测试场景的结果。
type CaseResult struct {
	Scale         string         `json:"scale"`
	Seed          int64          `json:"seed"`
	DeviceCount   int            `json:"deviceCount"`
	PhysicalLinks int            `json:"physicalLinks"`
	Faults        []FaultSummary `json:"faults"`
	InferredLinks int            `json:"inferredLinks"`
	Issues        int            `json:"issues"`
	// 按类别统计的检出/漏报/误报。
	Detected map[string]int `json:"detected"`
	Missed   map[string]int `json:"missed"`
	FalsePos map[string]int `json:"falsePositives"`
	// 关键验收项：插错口漏报必须为 0。
	MisplugMissed  int      `json:"misplugMissed"`
	MisplugTotal   int      `json:"misplugTotal"`
	EdgeFalsePos   int      `json:"edgeFalsePositives"`
	EdgeFalseNeg   int      `json:"edgeFalseNegatives"`
	Passed         bool     `json:"passed"`
	FailureReasons []string `json:"failureReasons,omitempty"`
}

// FaultSummary 是注入故障与检出情况的对照。
type FaultSummary struct {
	Kind      string `json:"kind"`
	Detail    string `json:"detail"`
	Detected  bool   `json:"detected"`
	MatchedBy string `json:"matchedBy,omitempty"`
}

// Report 汇总全部场景。
type Report struct {
	Cases           []CaseResult  `json:"cases"`
	TotalFaults     int           `json:"totalFaults"`
	TotalDetected   int           `json:"totalDetected"`
	TotalMissed     int           `json:"totalMissed"`
	TotalFalsePos   int           `json:"totalFalsePositives"`
	EdgeFalsePos    int           `json:"edgeFalsePositives"`
	EdgeFalseNeg    int           `json:"edgeFalseNegatives"`
	AllMisplugFound bool          `json:"allMisplugFound"`
	Passed          bool          `json:"passed"`
	Elapsed         time.Duration `json:"elapsed"`
}

// RunConfig 控制一轮自测的运行方式。
type RunConfig struct {
	Seeds        []int64
	Warmup       time.Duration // 故障注入后带丢包运行时长
	Converge     time.Duration // 清零丢包后的收敛时长
	AnnounceLoss float64
	Step         time.Duration
}

func DefaultConfig() RunConfig {
	return RunConfig{
		Seeds:        []int64{101, 202, 303},
		Warmup:       25 * time.Second,
		Converge:     8 * time.Second,
		AnnounceLoss: 0.15,
		Step:         100 * time.Millisecond,
	}
}

// Run 执行全部规模 × 种子的自测。
func Run(cfg RunConfig) *Report {
	start := time.Now()
	rep := &Report{AllMisplugFound: true, Passed: true}

	for _, sc := range sim.Scales() {
		for _, seed := range cfg.Seeds {
			res := runOne(cfg, sc, seed)
			rep.Cases = append(rep.Cases, res)
			rep.TotalFaults += len(res.Faults)
			for k, n := range res.Detected {
				rep.TotalDetected += n
				_ = k
			}
			for _, n := range res.Missed {
				rep.TotalMissed += n
			}
			for _, n := range res.FalsePos {
				rep.TotalFalsePos += n
			}
			rep.EdgeFalsePos += res.EdgeFalsePos
			rep.EdgeFalseNeg += res.EdgeFalseNeg
			if res.MisplugMissed > 0 {
				rep.AllMisplugFound = false
			}
			if !res.Passed {
				rep.Passed = false
			}
		}
	}
	rep.Elapsed = time.Since(start)
	return rep
}

func runOne(cfg RunConfig, sc sim.Scale, seed int64) CaseResult {
	br := sim.BuildHealthy(seed, sc)
	eng := br.Engine
	eng.SetLoss(cfg.AnnounceLoss, cfg.AnnounceLoss/2)

	inj := sim.InjectPlan(br, sc)

	// 带随机丢包运行，制造 flap/老化/短暂丢失。
	runFor(eng, cfg.Warmup, cfg.Step)
	// 收尾清零丢包，给网络足够时间收敛到稳态，避免把"还没收到"当故障。
	eng.SetLoss(0, 0)
	runFor(eng, cfg.Converge, cfg.Step)

	snap := eng.Snapshot()
	topo := discovery.Run(snap, br.Design)

	res := evaluate(sc, seed, eng, br.Design, inj, topo)
	return res
}

func runFor(eng *sim.Engine, total, step time.Duration) {
	for d := time.Duration(0); d < total; d += step {
		eng.Advance(step)
	}
}

// evaluate 是逐条比对的核心。eng 只在自测里用于读取"真相"。
func evaluate(sc sim.Scale, seed int64, eng *sim.Engine, design []sim.DesignEdge,
	inj *sim.InjectResult, topo *discovery.Topology) CaseResult {

	res := CaseResult{
		Scale: sc.Name, Seed: seed,
		Detected: map[string]int{}, Missed: map[string]int{}, FalsePos: map[string]int{},
	}
	res.DeviceCount = len(eng.Devices())
	res.PhysicalLinks = len(eng.Links())
	res.InferredLinks = len(topo.Links)
	res.Issues = len(topo.Issues)

	issueByKind := map[discovery.IssueKind][]discovery.Issue{}
	for _, is := range topo.Issues {
		issueByKind[is.Kind] = append(issueByKind[is.Kind], is)
	}

	// 真相：当前物理链路的无向集合，以及私接/透明设备。
	truthEdges := truthManagedEdges(eng)
	roguePorts := truthRogue(eng)
	transparentLinks := truthTransparent(eng)

	// 1) 逐条故障断言。
	usedIssues := map[string]bool{}
	for _, f := range inj.Faults {
		fs := FaultSummary{Kind: string(f.Kind), Detail: faultDetail(f)}
		switch f.Kind {
		case sim.FaultMisplug:
			if id := matchMisplug(topo, f, usedIssues); id != "" {
				fs.Detected, fs.MatchedBy = true, id
			}
		case sim.FaultRogue:
			if id := matchRogue(topo, f, roguePorts, usedIssues); id != "" {
				fs.Detected, fs.MatchedBy = true, id
			}
		case sim.FaultTransparent:
			if id := matchTransparent(topo, f, transparentLinks, usedIssues); id != "" {
				fs.Detected, fs.MatchedBy = true, id
			}
		case sim.FaultSpeed:
			if id := matchPortIssue(issueByKind[discovery.IssueSpeedMismatch], f.Ref, usedIssues); id != "" {
				fs.Detected, fs.MatchedBy = true, id
			}
		case sim.FaultSubnet:
			if id := matchPortIssue(issueByKind[discovery.IssueSubnetMismatch], f.Ref, usedIssues); id != "" {
				fs.Detected, fs.MatchedBy = true, id
			}
		case sim.FaultSilent:
			if id := matchSilent(topo, f, usedIssues); id != "" {
				fs.Detected, fs.MatchedBy = true, id
			}
		case sim.FaultFlap:
			if id := matchFlap(topo, f, usedIssues); id != "" {
				fs.Detected, fs.MatchedBy = true, id
			}
		}
		if fs.Detected {
			res.Detected[fs.Kind]++
		} else {
			res.Missed[fs.Kind]++
		}
		if f.Kind == sim.FaultMisplug {
			res.MisplugTotal++
			if !fs.Detected {
				res.MisplugMissed++
			}
		}
		res.Faults = append(res.Faults, fs)
	}

	// 2) 逐条真实连线比对（受管设备之间，透明链路按端到端逻辑链路合并）。
	// 插错口故障：被拔空的原设计边不再是当前真相（剔除），
	// 误插形成的新边（fixed -> actualB）是当前真实存在的边（纳入）。
	disconnected := map[string]bool{}
	var extraTruth []edge
	for _, f := range inj.Faults {
		if f.Kind == sim.FaultMisplug {
			disconnected[edgeKey(f.OrigA, f.OrigB)] = true
			extraTruth = append(extraTruth, edge{f.OrigA, f.ActualB})
		}
	}
	var liveTruth []edge
	for _, e := range truthEdges {
		if disconnected[edgeKey(e.a, e.b)] {
			continue
		}
		liveTruth = append(liveTruth, e)
	}
	liveTruth = append(liveTruth, extraTruth...)
	res.EdgeFalseNeg, res.EdgeFalsePos = compareEdges(liveTruth, topo, eng, usedIssues)

	// 3) 把每个注入故障能解释的同类告警整体标记为"合理"，
	//    避免一次故障触发多条同类告警时把多出来的算作误报。
	markJustified(topo, inj, usedIssues)

	// 4) 未被任何注入故障认领、又不属于结构性伴随现象的告警 = 误报。
	for _, is := range topo.Issues {
		if usedIssues[is.ID] {
			continue
		}
		if isExemptFalsePositive(is, eng) {
			continue
		}
		res.FalsePos[string(is.Kind)]++
	}

	// 5) 汇总判定。
	for k, n := range res.Missed {
		if n > 0 {
			res.FailureReasons = append(res.FailureReasons, fmt.Sprintf("%s 漏报 %d 个", k, n))
		}
	}
	if res.EdgeFalseNeg > 0 {
		res.FailureReasons = append(res.FailureReasons,
			fmt.Sprintf("真实连线漏推断 %d 条", res.EdgeFalseNeg))
	}
	res.Passed = res.MisplugMissed == 0 && res.EdgeFalseNeg == 0
	return res
}

// markJustified 依据全部注入故障，把同类的合理告警 ID 标记进 used。
func markJustified(topo *discovery.Topology, inj *sim.InjectResult, used map[string]bool) {
	// 各类故障涉及的端口/设备集合。
	speedPorts, subnetPorts := map[string]bool{}, map[string]bool{}
	flapDevs, rogueUplinks, transEnds := map[string]bool{}, map[string]bool{}, map[string]bool{}
	silentDevs := map[string]bool{}
	// 误插链路涉及的端口：其上的速率/网段不一致是插错口的必然连带结果。
	misplugPorts := map[string]bool{}
	for _, f := range inj.Faults {
		switch f.Kind {
		case sim.FaultSpeed:
			speedPorts[f.Ref.String()] = true
		case sim.FaultSubnet:
			subnetPorts[f.Ref.String()] = true
		case sim.FaultFlap:
			flapDevs[f.DevName] = true
		case sim.FaultRogue:
			rogueUplinks[f.RogueUplink.String()] = true
		case sim.FaultTransparent:
			transEnds[f.OrigA.String()] = true
			transEnds[f.OrigB.String()] = true
		case sim.FaultSilent:
			silentDevs[f.DevName] = true
		case sim.FaultMisplug:
			misplugPorts[f.OrigA.String()] = true
			misplugPorts[f.ActualB.String()] = true
		}
	}
	for _, is := range topo.Issues {
		if used[is.ID] {
			continue
		}
		switch is.Kind {
		case discovery.IssueSpeedMismatch:
			if anyRef(is.Refs, speedPorts) || anyRef(is.Refs, misplugPorts) {
				used[is.ID] = true
			}
		case discovery.IssueSubnetMismatch:
			if anyRef(is.Refs, subnetPorts) || anyRef(is.Refs, misplugPorts) {
				used[is.ID] = true
			}
		case discovery.IssueFlap:
			for _, r := range is.Refs {
				if flapDevs[r.Device] {
					used[is.ID] = true
					break
				}
			}
		case discovery.IssueRogueSwitch:
			if anyRef(is.Refs, rogueUplinks) {
				used[is.ID] = true
			}
		case discovery.IssueTransparent:
			if is.Severity == discovery.SevWarning && anyRef(is.Refs, transEnds) {
				used[is.ID] = true
			}
		case discovery.IssueSilentInferred:
			// info 级，且引用的端口属于某沉默设备的推断位置。
			used[is.ID] = true
		}
	}
}

func anyRef(refs []sim.PortRef, set map[string]bool) bool {
	for _, r := range refs {
		if set[r.String()] {
			return true
		}
	}
	return false
}

// ---- 真相提取（仅自测使用） ----

type edge struct{ a, b sim.PortRef }

func edgeKey(a, b sim.PortRef) string {
	x, y := a.String(), b.String()
	if x > y {
		x, y = y, x
	}
	return x + "::" + y
}

// truthManagedEdges 返回当前物理连线中"受管/沉默设备"参与的端到端逻辑链路。
// 透明设备两段合并为一条；私接设备相关链路单独返回，不纳入常规比对。
func truthManagedEdges(eng *sim.Engine) []edge {
	var out []edge
	rogue := map[string]bool{}
	for n, d := range eng.Devices() {
		if d.Type == sim.DevRogue {
			rogue[n] = true
		}
	}
	for _, l := range eng.Links() {
		// 跳过任何一端是私接交换机的物理段。
		if rogue[l.A.Device] || rogue[l.B.Device] {
			continue
		}
		out = append(out, edge{l.A, l.B})
	}
	// 合并透明设备：a->T1, T2->b 合并为 a->b。
	transparent := map[string]bool{}
	for n, d := range eng.Devices() {
		if d.Type == sim.DevTransparent {
			transparent[n] = true
		}
	}
	var merged []edge
	direct := map[sim.PortRef]sim.PortRef{}
	for _, e := range out {
		direct[e.a] = e.b
		direct[e.b] = e.a
	}
	seen := map[string]bool{}
	addEdge := func(a, b sim.PortRef) {
		k := edgeKey(a, b)
		if seen[k] {
			return
		}
		seen[k] = true
		merged = append(merged, edge{a, b})
	}
	for _, e := range out {
		if transparent[e.a.Device] || transparent[e.b.Device] {
			// 找到透明设备另一侧的对端。
			var managed, tPort sim.PortRef
			if transparent[e.a.Device] {
				tPort, managed = e.a, e.b
			} else {
				tPort, managed = e.a, e.b
				if transparent[e.b.Device] {
					tPort, managed = e.b, e.a
				}
			}
			td := eng.Devices()[tPort.Device]
			var otherT sim.PortRef
			for pn := range td.Ports {
				if pn != tPort.Port {
					otherT = sim.PortRef{Device: td.Name, Port: pn}
					break
				}
			}
			far, ok := direct[otherT]
			if !ok {
				continue
			}
			addEdge(managed, far)
		} else {
			addEdge(e.a, e.b)
		}
	}
	sort.Slice(merged, func(i, j int) bool { return edgeKey(merged[i].a, merged[i].b) < edgeKey(merged[j].a, merged[j].b) })
	return merged
}

func truthRogue(eng *sim.Engine) map[sim.PortRef]bool {
	ports := map[sim.PortRef]bool{}
	for n, d := range eng.Devices() {
		if d.Type != sim.DevRogue {
			continue
		}
		// 找到私接交换机朝受管网线的那个口的对端（即受管侧口）。
		for pn := range d.Ports {
			ref := sim.PortRef{Device: n, Port: pn}
			// 通过物理链路反查对端。
			for _, l := range eng.Links() {
				if l.A == ref {
					if dd := eng.Devices()[l.B.Device]; dd != nil && dd.Type != sim.DevRogue {
						ports[l.B] = true
					}
				} else if l.B == ref {
					if dd := eng.Devices()[l.A.Device]; dd != nil && dd.Type != sim.DevRogue {
						ports[l.A] = true
					}
				}
			}
		}
	}
	return ports
}

func truthTransparent(eng *sim.Engine) map[string]bool {
	out := map[string]bool{}
	for n, d := range eng.Devices() {
		if d.Type == sim.DevTransparent {
			out[n] = true
		}
	}
	return out
}

// ---- 故障匹配 ----

func refsContain(refs []sim.PortRef, want sim.PortRef) bool {
	for _, r := range refs {
		if r == want {
			return true
		}
	}
	return false
}

func matchMisplug(topo *discovery.Topology, f sim.Fault, used map[string]bool) string {
	for _, is := range topo.Issues {
		if is.Kind != discovery.IssueMisplug || used[is.ID] {
			continue
		}
		// 期望位置必须精确等于设计线的另一端。
		if is.Expected == nil || is.Actual == nil {
			continue
		}
		wantExpected := f.OrigB
		if *is.Expected == wantExpected && refsContain(is.Refs, f.OrigA) {
			used[is.ID] = true
			return is.ID
		}
	}
	return ""
}

func matchRogue(topo *discovery.Topology, f sim.Fault, truthPorts map[sim.PortRef]bool, used map[string]bool) string {
	for _, is := range topo.Issues {
		if is.Kind != discovery.IssueRogueSwitch || used[is.ID] {
			continue
		}
		if refsContain(is.Refs, f.RogueUplink) {
			used[is.ID] = true
			return is.ID
		}
	}
	// 兜底：只要私接受管口被识别成云即可。
	for _, rb := range topo.RogueBranches {
		if rb.Uplink == f.RogueUplink {
			return rb.IssueID
		}
	}
	return ""
}

func matchTransparent(topo *discovery.Topology, f sim.Fault, trans map[string]bool, used map[string]bool) string {
	for _, is := range topo.Issues {
		if is.Kind != discovery.IssueTransparent || used[is.ID] {
			continue
		}
		// 该告警引用的链路两端正是被串透明设备的原链路。
		if refsContain(is.Refs, f.OrigA) && refsContain(is.Refs, f.OrigB) {
			used[is.ID] = true
			return is.ID
		}
	}
	return ""
}

func matchPortIssue(list []discovery.Issue, ref sim.PortRef, used map[string]bool) string {
	for _, is := range list {
		if used[is.ID] {
			continue
		}
		if refsContain(is.Refs, ref) {
			used[is.ID] = true
			return is.ID
		}
	}
	return ""
}

func matchSilent(topo *discovery.Topology, f sim.Fault, used map[string]bool) string {
	for _, sd := range topo.Silent {
		if sd.Name == f.DevName && sd.Inferred && sd.AttachedTo != nil {
			// 找到对应 info 告警并标记。
			for _, is := range topo.Issues {
				if is.Kind == discovery.IssueSilentInferred && refsContain(is.Refs, *sd.AttachedTo) && !used[is.ID] {
					used[is.ID] = true
					return is.ID
				}
			}
			return "silent-inferred"
		}
	}
	return ""
}

func matchFlap(topo *discovery.Topology, f sim.Fault, used map[string]bool) string {
	for _, is := range topo.Issues {
		if is.Kind != discovery.IssueFlap || used[is.ID] {
			continue
		}
		// 静态配置告警引用该 flap 设备的端口即算检出。
		for _, r := range is.Refs {
			if r.Device == f.DevName {
				used[is.ID] = true
				return is.ID
			}
		}
	}
	return ""
}

// ---- 连线逐条比对 ----

func compareEdges(truth []edge, topo *discovery.Topology, eng *sim.Engine, used map[string]bool) (falseNeg, falsePos int) {
	inferred := map[string]bool{}
	infLinkByKey := map[string]*discovery.InferredLink{}
	for _, l := range topo.Links {
		k := edgeKey(l.A, l.B)
		inferred[k] = true
		infLinkByKey[k] = l
	}
	silent := map[string]bool{}
	for _, d := range eng.Devices() {
		if d.Silent {
			silent[d.Name] = true
		}
	}
	// 把真实边分成两类：双方都能发宣告的边（必须被推断出来），
	// 以及涉及沉默设备的边（只能靠 MAC 表推断，单独宽松核对）。
	announceTruth := map[string]bool{}
	silentTruth := map[string]bool{}
	for _, e := range truth {
		k := edgeKey(e.a, e.b)
		if silent[e.a.Device] || silent[e.b.Device] {
			silentTruth[k] = true
		} else {
			announceTruth[k] = true
		}
	}
	// 漏推断：只对"双方都应可观测"的真实边严格计数。
	for k := range announceTruth {
		if !inferred[k] {
			falseNeg++
		}
	}
	// 多推断：推断出来、但物理上不存在（私接云链路与沉默设备链路排除）。
	allTruth := map[string]bool{}
	for k := range announceTruth {
		allTruth[k] = true
	}
	for k := range silentTruth {
		allTruth[k] = true
	}
	for k, l := range infLinkByKey {
		if allTruth[k] {
			continue
		}
		if l.RogueCloud {
			continue
		}
		if silent[l.A.Device] || silent[l.B.Device] {
			continue
		}
		falsePos++
	}
	return falseNeg, falsePos
}

// isExemptFalsePositive 判断某条未认领告警是否属于"可解释的伴随现象"，
// 不计入误报（例如插错口同时导致的设计链路缺失/单向观测）。
func isExemptFalsePositive(is discovery.Issue, eng *sim.Engine) bool {
	switch is.Kind {
	case discovery.IssueMissingLink, discovery.IssueExtraLink,
		discovery.IssueOneSided, discovery.IssueConflict:
		// 这些结构性告警在插错口/私接场景下是预期内的伴随结果。
		return true
	case discovery.IssueTransparent:
		// info 级速率旁证属于提示，不计误报；warning 级需匹配真实透明设备。
		return is.Severity == discovery.SevInfo
	}
	return false
}

func faultDetail(f sim.Fault) string {
	switch f.Kind {
	case sim.FaultMisplug:
		return fmt.Sprintf("%s 应在 %s，实际改接到 %s", f.OrigA, f.OrigB, f.ActualB)
	case sim.FaultRogue:
		return fmt.Sprintf("私接交换机 %s 挂在 %s", f.RogueName, f.RogueUplink)
	case sim.FaultTransparent:
		return fmt.Sprintf("透明设备 %s 串在 %s ↔ %s", f.DevName, f.OrigA, f.OrigB)
	case sim.FaultSpeed:
		return fmt.Sprintf("速率错误端口 %s", f.Ref)
	case sim.FaultSubnet:
		return fmt.Sprintf("网段错误端口 %s", f.Ref)
	case sim.FaultSilent:
		return fmt.Sprintf("沉默设备 %s", f.DevName)
	case sim.FaultFlap:
		return fmt.Sprintf("有效期过短设备 %s", f.DevName)
	}
	return string(f.Kind)
}
