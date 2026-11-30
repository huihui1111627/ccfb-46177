package selftest

import (
	"fmt"
	"strings"
)

// FormatText 把报告渲染成适合终端阅读的中文表格。
func FormatText(rep *Report) string {
	var b strings.Builder
	b.WriteString("================ 网络拓扑发现自测报告 ================\n\n")
	for _, c := range rep.Cases {
		fmt.Fprintf(&b, "【%s 规模 | 种子 %d】设备 %d 台，物理链路 %d 条，推断链路 %d 条，告警 %d 条\n",
			c.Scale, c.Seed, c.DeviceCount, c.PhysicalLinks, c.InferredLinks, c.Issues)
		for _, f := range c.Faults {
			mark := "✓ 检出"
			if !f.Detected {
				mark = "✗ 漏报"
			}
			fmt.Fprintf(&b, "   %-12s %s  %s\n", f.Kind, mark, f.Detail)
		}
		if len(c.Missed) > 0 || c.EdgeFalseNeg > 0 || c.EdgeFalsePos > 0 {
			fmt.Fprintf(&b, "   漏报分类: %v | 连线漏推断 %d | 连线多推断 %d | 误报分类: %v\n",
				c.Missed, c.EdgeFalseNeg, c.EdgeFalsePos, c.FalsePos)
		} else if totalFP(c.FalsePos) > 0 {
			fmt.Fprintf(&b, "   误报分类: %v\n", c.FalsePos)
		}
		if len(c.FailureReasons) > 0 {
			fmt.Fprintf(&b, "   失败原因: %s\n", strings.Join(c.FailureReasons, "; "))
		}
		fmt.Fprintf(&b, "   插错口: %d/%d 检出   结论: %s\n\n",
			c.MisplugTotal-c.MisplugMissed, c.MisplugTotal, passText(c.Passed))
	}
	b.WriteString("------------------------------------------------------\n")
	fmt.Fprintf(&b, "注入故障总数: %d，检出 %d，漏报 %d\n", rep.TotalFaults, rep.TotalDetected, rep.TotalMissed)
	fmt.Fprintf(&b, "误报告警总数: %d（结构性伴随告警与 info 提示不计）\n", rep.TotalFalsePos)
	fmt.Fprintf(&b, "连线级误报 %d 条，漏报 %d 条\n", rep.EdgeFalsePos, rep.EdgeFalseNeg)
	fmt.Fprintf(&b, "插错口零漏报: %s\n", passText(rep.AllMisplugFound))
	fmt.Fprintf(&b, "总体结论: %s（耗时 %s）\n", passText(rep.Passed), rep.Elapsed.Round(1e6))
	b.WriteString("======================================================\n")
	return b.String()
}

func totalFP(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

func passText(ok bool) string {
	if ok {
		return "通过"
	}
	return "未通过"
}
