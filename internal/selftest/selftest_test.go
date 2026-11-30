package selftest_test

import (
	"testing"

	"topodisc/internal/selftest"
)

// TestSelfTest 运行固定种子的全规模自测，硬性验收：
//   - 插错口零漏报（需求 5 的关键指标）；
//   - 真实连线零漏推断；
//   - 全部注入故障均被检出。
func TestSelfTest(t *testing.T) {
	rep := selftest.Run(selftest.DefaultConfig())

	if !rep.AllMisplugFound {
		t.Errorf("插错口存在漏报：共 %d 个，漏 %d 个",
			rep.TotalFaults, rep.EdgeFalseNeg)
	}
	if rep.EdgeFalseNeg != 0 {
		t.Errorf("真实连线存在漏推断：%d 条", rep.EdgeFalseNeg)
	}
	if rep.TotalMissed != 0 {
		t.Errorf("注入故障存在漏报：%d 个（共 %d）", rep.TotalMissed, rep.TotalFaults)
	}
	if !rep.Passed {
		t.Fatalf("自测未通过：%+v", rep.Cases)
	}
	t.Logf("故障 %d 个全部检出；连线误报 %d、漏报 %d",
		rep.TotalFaults, rep.EdgeFalsePos, rep.EdgeFalseNeg)
}
