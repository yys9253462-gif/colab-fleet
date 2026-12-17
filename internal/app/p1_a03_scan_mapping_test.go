package app

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 旧网页清单里加速器为 NONE 的实例不应映射成 16 GB T4（S53：改为标记 CPU 保留，由扫描跳过纳管）。
func TestP1A03LegacyScanMappingSkipsCPU(t *testing.T) {
	if got, ok := remoteAssignmentFromListed(colab.ListedAssignment{Endpoint: "ep-none", Accelerator: "NONE"}, false); !ok || got.GPUType != "CPU" || got.VRAMTotalGB != 0 {
		t.Fatalf("NONE 实例应标记为 CPU 保留：%+v %v", got, ok)
	}
	got, ok := remoteAssignmentFromListed(colab.ListedAssignment{Endpoint: "ep-x", Accelerator: "V100"}, false)
	if !ok || got.VRAMTotalGB != 0 || got.GPUType == "T4-16GB" {
		t.Fatalf("未知型号回退成 T4：%+v %v", got, ok)
	}
	got, ok = remoteAssignmentFromListed(colab.ListedAssignment{Endpoint: "ep-l4", Accelerator: "L4"}, false)
	if !ok || got.GPUType != "L4-24GB" || got.VRAMTotalGB != 24 {
		t.Fatalf("已知型号映射错误：%+v", got)
	}
}
