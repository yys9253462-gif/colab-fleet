package app

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// P1-26：旧网页清单里的 CPU（NONE/CPU/空）会话要保留在扫描结果里（统一标 CPU、零显存零费率），
// 由扫描计入已知端点对齐官方分配数，再跳过纳管。
func TestS53LegacyScanKeepsCPUSessionAsKnownEndpoint(t *testing.T) {
	for _, acc := range []string{"NONE", "CPU", ""} {
		got, ok := remoteAssignmentFromListed(colab.ListedAssignment{Endpoint: "ep-cpu", Accelerator: acc}, false)
		if !ok || got.ColabEndpoint != "ep-cpu" || got.GPUType != "CPU" || got.VRAMTotalGB != 0 || got.CUPerHour != 0 {
			t.Fatalf("加速器 %q 的 CPU 会话未保留为 CPU 端点：%+v %v", acc, got, ok)
		}
	}
}

// P1-26：官方 CLI 会话清单的 CPU（含空加速器）会话与旧网页口径一致，标为 CPU 而非未知型号。
func TestS53CLIScanMarksCPUSession(t *testing.T) {
	for _, acc := range []string{"NONE", "CPU", ""} {
		list, err := remoteAssignmentsFromSessions(t.Context(), &colab.CLIProfile{}, []colab.CLIListedSession{{Endpoint: "ep-cpu", Accelerator: acc}})
		if err != nil || len(list) != 1 || list[0].GPUType != "CPU" || list[0].VRAMTotalGB != 0 || list[0].CUPerHour != 0 {
			t.Fatalf("CLI 加速器 %q 的 CPU 会话映射错误：%+v %v", acc, list, err)
		}
	}
}
