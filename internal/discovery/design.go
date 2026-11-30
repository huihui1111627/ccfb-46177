package discovery

import (
	"fmt"
	"sort"

	"topodisc/internal/sim"
)

// designCheck 把推断链路与设计接线表逐条核对。
// 关键输出是 misplug：不仅说"不对"，还要指出这根线按设计应该插在哪台设备的哪个口。
func (st *inferState) designCheck(links []*InferredLink) {
	designFor := map[sim.PortRef]sim.DesignEdge{}
	designPorts := map[sim.PortRef]bool{}
	for _, de := range st.design {
		designFor[de.A] = de
		designFor[de.B] = de
		designPorts[de.A] = true
		designPorts[de.B] = true
	}

	// 推断出的无向链路按端口集合建索引，并标记是否与设计吻合。
	// 只有当前活跃（非 stale、非私接云）的链路才参与插错口判定，
	// 避免 flap/老化残留把已消失的旧连线当成现在的错误接线。
	actualEndpoints := map[sim.PortRef][]*InferredLink{}
	for _, l := range links {
		if l.Stale {
			continue
		}
		actualEndpoints[l.A] = append(actualEndpoints[l.A], l)
		actualEndpoints[l.B] = append(actualEndpoints[l.B], l)
	}

	matchedDesign := map[string]bool{}
	for _, l := range links {
		matched, de := st.matchesDesign(l)
		if matched {
			l.DesignMatch = true
			matchedDesign[designKey(de)] = true
			// 链路位置正确，再核对速率/网段是否被改错。
			st.checkDesignValues(l, de)
		}
	}

	// 1) 每条设计线：找不到实际连线 → missing 或 misplug。
	for _, de := range st.design {
		if matchedDesign[designKey(de)] {
			continue
		}
		st.classifyMissingDesign(de, actualEndpoints, designFor)
	}

	// 2) 每条实际链路：设计里没有 → 插错线的落点 / 私接 / 多余线。
	for _, l := range links {
		if l.DesignMatch {
			continue
		}
		if l.RogueCloud {
			continue // 私接云已单独告警
		}
		st.classifyExtraActual(l, designFor, designPorts)
	}
}

func designKey(de sim.DesignEdge) string {
	return undirectedID(de.A, de.B)
}

// matchesDesign 判断一条推断链路是否正好对应某条设计线。
// 注意：LinkInferred（沉默设备的 MAC/设计兜底推断）是软证据，
// 不能用来证明物理接线正确，否则会掩盖同口上真实存在的插错口，故排除。
func (st *inferState) matchesDesign(l *InferredLink) (bool, sim.DesignEdge) {
	if l.Status == LinkInferred {
		return false, sim.DesignEdge{}
	}
	for _, de := range st.design {
		if (de.A == l.A && de.B == l.B) || (de.A == l.B && de.B == l.A) {
			return true, de
		}
	}
	return false, sim.DesignEdge{}
}

// checkDesignValues 位置正确的链路，若两端速率/网段与设计不符则告警。
func (st *inferState) checkDesignValues(l *InferredLink, de sim.DesignEdge) {
	da := st.dev[l.A.Device]
	db := st.dev[l.B.Device]
	if da == nil || db == nil {
		return
	}
	pa := da.Ports[l.A.Port]
	pb := db.Ports[l.B.Port]
	if pa == nil || pb == nil {
		return
	}
	// 速率：设计两端各自的标称值。
	if pa.SpeedMbps != de.SpeedA {
		st.issue(IssueSpeedMismatch, SevWarning,
			fmt.Sprintf("%s 速率被改为 %d Mbps，设计要求 %d Mbps（链路 %s ↔ %s）",
				l.A, pa.SpeedMbps, de.SpeedA, l.A, l.B),
			l.A, l.B)
	}
	if pb.SpeedMbps != de.SpeedB {
		st.issue(IssueSpeedMismatch, SevWarning,
			fmt.Sprintf("%s 速率被改为 %d Mbps，设计要求 %d Mbps（链路 %s ↔ %s）",
				l.B, pb.SpeedMbps, de.SpeedB, l.A, l.B),
			l.A, l.B)
	}
	// 网段：与设计不符即告警（同时两端不一致已在 infer 里报过，这里聚焦"改错"）。
	if pa.Subnet != de.SubnetA {
		st.issue(IssueSubnetMismatch, SevWarning,
			fmt.Sprintf("%s 网段被改为 %s，设计要求 %s", l.A, pa.Subnet, de.SubnetA),
			l.A)
	}
	if pb.Subnet != de.SubnetB {
		st.issue(IssueSubnetMismatch, SevWarning,
			fmt.Sprintf("%s 网段被改为 %s，设计要求 %s", l.B, pb.Subnet, de.SubnetB),
			l.B)
	}
}

// classifyMissingDesign 处理"设计上应该存在、但实际没看到"的线。
// 若设计线的一端仍连着一条陌生链路，则判定为插错口并给出应插位置。
func (st *inferState) classifyMissingDesign(de sim.DesignEdge,
	actualEndpoints map[sim.PortRef][]*InferredLink, designFor map[sim.PortRef]sim.DesignEdge) {

	// 找到"还在原口、但对端变了"的那一侧。
	for _, fixed := range []sim.PortRef{de.A, de.B} {
		ls := actualEndpoints[fixed]
		if len(ls) == 0 {
			continue
		}
		// 该口当前实际连着的、且不属于任何设计线的链路。
		// inferred 链路是沉默设备的软推断，不代表真实物理接线，跳过。
		var wrong *InferredLink
		for _, l := range ls {
			if l.DesignMatch || l.RogueCloud || l.Status == LinkInferred {
				continue
			}
			wrong = l
			break
		}
		if wrong == nil {
			continue
		}
		var actualOther sim.PortRef
		if wrong.A == fixed {
			actualOther = wrong.B
		} else {
			actualOther = wrong.A
		}
		expectedOther := de.B
		if fixed == de.B {
			expectedOther = de.A
		}
		st.issueFix(IssueMisplug, SevCritical,
			fmt.Sprintf("插错口：%s 当前与 %s 相连；按设计接线表，这根线应插在 %s 的 %s 口（即 %s）",
				fixed, actualOther, expectedOther.Device, expectedOther.Port, expectedOther),
			actualOther, expectedOther, fixed, actualOther, expectedOther)
		return
	}

	// 两端都找不到异常链路：链路整体缺失（断线/设备宕机）。
	st.issue(IssueMissingLink, SevCritical,
		fmt.Sprintf("设计链路缺失：%s ↔ %s 在当前网络中完全观测不到", de.A, de.B),
		de.A, de.B)
}

// classifyExtraActual 处理实际存在、但设计里没有的链路。
func (st *inferState) classifyExtraActual(l *InferredLink,
	designFor map[sim.PortRef]sim.DesignEdge, designPorts map[sim.PortRef]bool) {

	// 若某一端是设计端口（本该插别处），通常已被 misplug 覆盖；这里只兜底。
	aDesign, aKnown := designFor[l.A]
	bDesign, bKnown := designFor[l.B]
	switch {
	case aKnown && !bKnown:
		expected := aDesign.B
		if aDesign.A != l.A {
			expected = aDesign.A
		}
		st.issueFix(IssueExtraLink, SevWarning,
			fmt.Sprintf("非设计连线 %s ↔ %s；%s 按设计应连接 %s", l.A, l.B, l.A, expected),
			l.B, expected, l.A, l.B, expected)
	case bKnown && !aKnown:
		expected := bDesign.A
		if bDesign.B != l.B {
			expected = bDesign.B
		}
		st.issueFix(IssueExtraLink, SevWarning,
			fmt.Sprintf("非设计连线 %s ↔ %s；%s 按设计应连接 %s", l.A, l.B, l.B, expected),
			l.A, expected, l.A, l.B, expected)
	default:
		st.issue(IssueExtraLink, SevWarning,
			fmt.Sprintf("发现设计接线表之外的连线：%s ↔ %s", l.A, l.B),
			l.A, l.B)
	}
}

// flapChecks 基于历史观测的 flap 计数和静态配置（有效期 < 对端宣告间隔）告警。
// empiricalFlapThreshold：实测 flap 达到该次数才作为独立问题告警。
// 15% 丢包下偶发 3~4 次老化仍属正常抖动；配置型 flap（有效期<间隔）在
// 观测窗口内会周期性触发十几次，远超该阈值，故取 5 作为经验分界。
const empiricalFlapThreshold = 5

func (st *inferState) flapChecks() {
	// 1) 静态配置检查：接收方有效期 < 宣告方间隔 → 邻居表必然时有时无。
	//    这是确定性的配置缺陷，不依赖实测，每个受影响邻居口报一条。
	staticBadPorts := map[sim.PortRef]bool{}
	for _, o := range st.obsByKey {
		rcv := st.dev[o.local.Device]
		snd := st.dev[o.remote.Device]
		if rcv == nil || snd == nil {
			continue
		}
		hold := sim.EffectiveHoldTime(rcv)
		iv := sim.EffectiveAnnounceInterval(snd)
		if iv > 0 && hold < iv {
			staticBadPorts[o.local] = true
			st.issue(IssueFlap, SevWarning,
				fmt.Sprintf("%s 的邻居有效期 %s 短于对端 %s 的宣告间隔 %s，该邻居条目会反复过期重建（时有时无）",
					o.local, hold, o.remote.Device, iv),
				o.local, o.remote)
		}
	}

	// 2) 实测：仅当 flap 次数达到阈值、且没有静态配置缺陷解释时才告警，
	//    避免把随机丢包的偶发老化误报成 flap 故障。私接云（ROGUE-）设备
	//    的抖动已由 rogue 告警覆盖，不再单独报 flap。
	flapPorts := map[sim.PortRef]int{}
	for _, o := range st.obsByKey {
		if isRogueShadowName(o.local.Device) || isRogueShadowName(o.remote.Device) {
			continue
		}
		if o.flap >= empiricalFlapThreshold && !staticBadPorts[o.local] {
			if o.flap > flapPorts[o.local] {
				flapPorts[o.local] = o.flap
			}
		}
	}
	ports := make([]sim.PortRef, 0, len(flapPorts))
	for p := range flapPorts {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i].String() < ports[j].String() })
	for _, p := range ports {
		st.issue(IssueFlap, SevWarning,
			fmt.Sprintf("%s 的邻居条目已持续发生 %d 次过期重建（flap），请检查链路质量或有效期配置",
				p, flapPorts[p]),
			p)
	}
}
