package colab

import "testing"

// P1-05：命令行清单的 Hardware: None 统一成 CPU，避免以 None 型号出现在池与已持卡统计里。
func TestS53P105PublicHardwareSpecNormalizesCPU(t *testing.T) {
	for _, acc := range []string{"None", "NONE", "VARIANT_CPU", "cpu"} {
		if got := (ListedAssignment{Accelerator: acc}).PublicHardwareSpec(); got.Label != "CPU" || got.VRAMGB != 0 || got.CUPerHour != 0 {
			t.Fatalf("%s -> %+v", acc, got)
		}
	}
	if got := (ListedAssignment{Accelerator: "T4"}).PublicHardwareSpec(); got.Label == "CPU" {
		t.Fatalf("T4 被误判为 CPU：%+v", got)
	}
}
