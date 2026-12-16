package pool

import (
	"context"
	"testing"
	"time"
)

// 扫描到 CPU 会话不纳管；未知型号按 0 显存登记并在扫描结果里提示。
func TestP1A03ScanSkipsCPUAndFlagsUnknownHardware(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, env.store, "acc-a03", "original-node", 100, 3, time.Now().UTC().Format(time.RFC3339), "")
	env.op.orphans["acc-a03"] = []RemoteAssignment{
		{ColabEndpoint: "ep-a03-none", GPUType: "NONE"},
		{ColabEndpoint: "ep-a03-cpu", GPUType: "CPU"},
		{ColabEndpoint: "ep-a03-unknown", GPUType: ""},
	}
	out, err := env.svc.ScanAccountsForUntracked(ctx, []string{"acc-a03"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var cpuNodes int
	if err := env.store.SQL.QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint IN ('ep-a03-none','ep-a03-cpu')`).Scan(&cpuNodes); err != nil {
		t.Fatal(err)
	}
	var unknownVRAM float64
	var unknownGPU string
	if err := env.store.SQL.QueryRow(`SELECT gpu_type, vram_total_gb FROM pool_nodes WHERE colab_endpoint='ep-a03-unknown'`).Scan(&unknownGPU, &unknownVRAM); err != nil {
		t.Fatal(err)
	}
	if cpuNodes != 0 || unknownVRAM != 0 || unknownGPU == "T4-16GB" || len(out.Warnings) == 0 {
		t.Fatalf("扫描把 CPU/未知型号当成显卡：cpuNodes=%d unknown=%s vram=%.0f warnings=%v", cpuNodes, unknownGPU, unknownVRAM, out.Warnings)
	}
}
