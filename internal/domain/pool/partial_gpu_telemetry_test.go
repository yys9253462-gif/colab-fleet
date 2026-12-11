package pool

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestQARegularPartialTelemetryDoesNotErasePreviousGPU(t *testing.T) {
	const disk = "__NEXUS_DISK__\nFilesystem 1G-blocks Used Available Use% Mounted on\n/dev/root 120G 5G 115G 5% /\n"
	for _, tc := range []struct {
		name                         string
		gpuOutput                    string
		unreadableView               bool
		wantUsed, wantUtil, wantTemp float64
	}{
		{"仅采到磁盘", "", false, 6.5, 53.5, 57.5},
		{"节点详情回读失败", "", true, 6.5, 53.5, 57.5},
		{"GPU总量无效", "-1, 9000, 71, 48, T4\n", false, 6.5, 53.5, 57.5},
		{"完整采样确认GPU空闲", "16384, 0, 0, 38, T4\n", false, 0, 0, 38},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			seedAccountAndColabNode(t, e.store, "acc", "node", 10, 1.96, "2026-12-01T00:00:00Z", "")
			if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET vram_total_gb=16,vram_used_gb=6.5,gpu_util_percent=53.5,disk_total_gb=100,disk_used_gb=4 WHERE id='node'"); err != nil {
				t.Fatal(err)
			}
			e.svc.SetNodeTemperature("node", 57.5)
			if tc.unreadableView {
				breakDetailReadAfterHeartbeat(t, e)
			}
			sample := colab.ParseTelemetryProbeOutput(tc.gpuOutput + disk)
			if sample == nil || sample.DiskUsedGB != 5 {
				t.Fatal("磁盘探针样例解析失败")
			}
			e.op.keepAliveResult = KeepAliveResult{Alive: true, Telemetry: &TelemetrySnapshot{
				VRAMTotalGB: sample.VRAMTotalGB, VRAMUsedGB: sample.VRAMUsedGB, GPUUtilPercent: sample.GPUUtilPercent,
				GPUTemperatureC: sample.GPUTemperatureC, DiskTotalGB: sample.DiskTotalGB, DiskUsedGB: sample.DiskUsedGB,
			}}
			hb, err := e.svc.HeartbeatNode(t.Context(), "node", "test")
			if err != nil || !hb.OK {
				t.Fatalf("立即心跳失败: %v, %s", err, hb.Message)
			}
			var total, used, util, diskTotal, diskUsed float64
			if err := e.store.SQL.QueryRow("SELECT vram_total_gb,vram_used_gb,gpu_util_percent,disk_total_gb,disk_used_gb FROM pool_nodes WHERE id='node'").Scan(&total, &used, &util, &diskTotal, &diskUsed); err != nil {
				t.Fatal(err)
			}
			if total != 16 || used != tc.wantUsed || util != tc.wantUtil || diskTotal != 120 || diskUsed != 5 {
				t.Errorf("落库显存 %g/%g、GPU 利用率 %g、磁盘 %g/%g，预期 %g/16、%g、5/120", used, total, util, diskUsed, diskTotal, tc.wantUsed, tc.wantUtil)
			}
			if hb.VRAMTotalGB != 16 || hb.VRAMUsedGB != tc.wantUsed || hb.GPUUtilPercent != tc.wantUtil || hb.VRAMPercent != CalcVRAMPercent(tc.wantUsed, 16) || hb.DiskTotalGB != 120 || hb.DiskUsedGB != 5 || hb.GPUTemperatureC == nil || *hb.GPUTemperatureC != tc.wantTemp {
				t.Errorf("心跳回执显存 %g/%g、GPU 利用率 %g、显存占比 %g、磁盘 %g/%g、温度 %v，与已知采样不一致", hb.VRAMUsedGB, hb.VRAMTotalGB, hb.GPUUtilPercent, hb.VRAMPercent, hb.DiskUsedGB, hb.DiskTotalGB, hb.GPUTemperatureC)
			}
		})
	}
}

func TestHeartbeatWithoutTelemetryReturnsSavedReadings(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "acc", "node", 10, 1.96, "2026-12-01T00:00:00Z", "")
	breakDetailReadAfterHeartbeat(t, e)
	e.op.keepAliveResult = KeepAliveResult{Alive: true}
	hb, err := e.svc.HeartbeatNode(t.Context(), "node", "test")
	if err != nil || !hb.OK || hb.KeepAliveCount != 1 {
		t.Fatalf("无遥测心跳失败: %v, %s", err, hb.Message)
	}
	if hb.VRAMTotalGB != 96 || hb.VRAMUsedGB != 24 || hb.VRAMPercent != 25 || hb.GPUUtilPercent != 35 || hb.DiskTotalGB != 200 || hb.DiskUsedGB != 40 {
		t.Fatalf("无遥测心跳应返回已有节点读数，实际显存 %g/%g、GPU 利用率 %g、磁盘 %g/%g", hb.VRAMUsedGB, hb.VRAMTotalGB, hb.GPUUtilPercent, hb.DiskUsedGB, hb.DiskTotalGB)
	}
}

func breakDetailReadAfterHeartbeat(t *testing.T, e *poolTestEnv) {
	t.Helper()
	// 让初始 GetNode 成功，心跳写入后仅节点详情的整数扫描失败。
	_, err := e.store.SQL.Exec(`CREATE TRIGGER unreadable_node AFTER UPDATE OF keep_alive_count ON pool_nodes
		BEGIN UPDATE pool_nodes SET ssh_port='invalid' WHERE id=NEW.id; END`)
	if err != nil {
		t.Fatal(err)
	}
}
