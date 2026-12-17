package racer

import "testing"

// S53 P1-13：复核认领的无名迟到 CLI 实例无法建立隧道，不能作为胜卡入池，也不算“型号暂不可核实”去惩罚出口。
func TestS53P1_13AnonymousCLICardRejectedWithoutPenalty(t *testing.T) {
	for _, gpu := range []string{"G4", "H100", "L4", "T4", "A100"} {
		card := &AllocateResult{ManagedCLI: true, GPUType: gpu, VRAMTotalGB: 24, VerifiedVRAMGB: 24, ColabEndpoint: "ep"}
		if gpu == "A100" {
			card.VRAMTotalGB, card.VerifiedVRAMGB = 0, 0
		}
		if allocationRejection([]string{gpu}, 0, card) == "" {
			t.Fatalf("%s 无名 CLI 实例被当作胜卡", gpu)
		}
		if cannotIdentify(card) {
			t.Fatalf("%s 无名 CLI 实例不应进入型号核实惩罚", gpu)
		}
		card.CLISessionName = "nexus-named"
		if gpu != "A100" && allocationRejection([]string{gpu}, 0, card) != "" {
			t.Fatalf("%s 有会话名的实例被误拒", gpu)
		}
	}
}
