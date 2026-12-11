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

func TestGPUOnlyHeartbeatPreservesPreviousDisk(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	seedAccountAndColabNode(t, e.store, "acc", "node", 10, 1.96, "2026-12-01T00:00:00Z", "")
	for _, sample := range []struct {
		line        string
		total, used float64
	}{
		{"", 200, 40},
		{"__NEXUS_DISK__\nFilesystem 1G-blocks Used Available Use% Mounted on\n/dev/root 100G 0G 100G 0% /\n", 100, 0},
	} {
		readings := colab.ParseTelemetryProbeOutput("16384, 1024, 19, 44, T4\n" + sample.line)
		if readings == nil || readings.VRAMUsedGB <= 0 {
			t.Fatal("测试 GPU 读数未被解析")
		}
		e.op.keepAliveResult = KeepAliveResult{Alive: true, Telemetry: &TelemetrySnapshot{
			VRAMTotalGB: readings.VRAMTotalGB, VRAMUsedGB: readings.VRAMUsedGB,
			GPUUtilPercent: readings.GPUUtilPercent, DiskTotalGB: readings.DiskTotalGB, DiskUsedGB: readings.DiskUsedGB,
		}}
		hb, err := e.svc.HeartbeatNode(ctx, "node", "test")
		var total, used float64
		if err != nil || !hb.OK {
			t.Fatalf("心跳失败：%v", err)
		}
		if err := e.store.Reader().QueryRowContext(ctx, "SELECT disk_total_gb,disk_used_gb FROM pool_nodes WHERE id='node'").Scan(&total, &used); err != nil {
			t.Fatal(err)
		}
		if total != sample.total || used != sample.used || hb.DiskTotalGB != total || hb.DiskUsedGB != used || hb.GPUUtilPercent != 19 {
			t.Errorf("数据库磁盘 %.0f/%.0f，心跳 %.0f/%.0f，预期 %.0f/%.0f，GPU %.0f", used, total, hb.DiskUsedGB, hb.DiskTotalGB, sample.used, sample.total, hb.GPUUtilPercent)
		}
	}
}

func TestHeartbeatPreservesFractionalDiskReadings(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "acc", "node", 10, 1.96, "2026-12-01T00:00:00Z", "")
	for _, tc := range []struct{ total, used, wantUsed float64 }{
		{21.67, 11.52, 11.52},
		{0, 24.25, 21.67},
		{21.67, 24.25, 21.67},
		{0, 0, 21.67},
	} {
		e.op.keepAliveResult = KeepAliveResult{Alive: true, Telemetry: &TelemetrySnapshot{DiskTotalGB: tc.total, DiskUsedGB: tc.used}}
		hb, err := e.svc.HeartbeatNode(t.Context(), "node", "test")
		// 旧 PostgreSQL 安装的容量列为 REAL，以心跳采样保留的两位小数核对。
		if err != nil || !hb.OK || RoundFloat(hb.DiskTotalGB, 2) != 21.67 || RoundFloat(hb.DiskUsedGB, 2) != tc.wantUsed {
			t.Fatalf("磁盘输入 %.2f/%.2f 返回 %.2f/%.2f：%v", tc.used, tc.total, hb.DiskUsedGB, hb.DiskTotalGB, err)
		}
	}
}

func poolWithUnmeasuredDeployment(t *testing.T) *poolTestEnv {
	t.Helper()
	e := newPoolTestEnv(t)
	const stamp = "2026-12-01T00:00:00Z"
	seedAccountAndColabNode(t, e.store, "acc", "node", 10, 1.96, stamp, "")
	if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=0,gpu_util_percent=0 WHERE id='node'"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec(`INSERT INTO recipes(id,name,category,description,estimated_vram_gb,estimated_disk_gb,created_at,updated_at)
		VALUES('rec','本地配方','llm','显存测试',12,20,?,?)`, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,node_name,status,mode,created_at)
		SELECT 'dep','rec','本地配方',id,name,'running',mode,? FROM pool_nodes WHERE id='node'`, stamp); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestMeasuredIdleGPUIsNotReplacedByDeploymentEstimate(t *testing.T) {
	e := poolWithUnmeasuredDeployment(t)
	ctx := t.Context()
	before, err := e.svc.GetNode(ctx, "node")
	if err != nil || before.VRAMUsedGB != 12 {
		t.Fatalf("首次采样前应保留配方估算，读到 %.1f：%v", before.VRAMUsedGB, err)
	}
	e.op.keepAliveResult = KeepAliveResult{Alive: true, Telemetry: &TelemetrySnapshot{VRAMTotalGB: 96}}
	hb, err := e.svc.HeartbeatNode(ctx, "node", "test")
	if err != nil || !hb.OK || hb.VRAMUsedGB != 0 || hb.GPUUtilPercent != 0 {
		t.Errorf("已确认空闲但心跳仍报告 %.1f GiB、%.1f%%：%v", hb.VRAMUsedGB, hb.GPUUtilPercent, err)
	}
	// 重建服务后也必须能区分零与尚未采样。
	reopened := NewService(e.store, nil, nil, nil, e.svc.mode, e.op)
	after, err := reopened.GetNode(ctx, "node")
	if err != nil || after.VRAMUsedGB != 0 || after.GPUUtilPercent != 0 {
		t.Errorf("已确认空闲但节点详情仍报告 %.1f GiB、%.1f%%：%v", after.VRAMUsedGB, after.GPUUtilPercent, err)
	}
	items, stats, err := reopened.ListNodes(ctx, "", "")
	if err != nil || len(items) != 1 || stats.UsedVRAMGB != 0 || items[0].GPUUtilPercent != 0 {
		t.Errorf("已确认空闲但显卡池总用量为 %.1f GiB：%v", stats.UsedVRAMGB, err)
	}
}

func TestExplicitZeroOnlyChangesReportedGPUMetric(t *testing.T) {
	zero := 0.0
	for _, tc := range []struct {
		name               string
		update             UpdateNodeRequest
		wantUsed, wantUtil float64
	}{
		{"只更新显存", UpdateNodeRequest{VRAMUsedGB: &zero}, 0, 18},
		{"只更新负载", UpdateNodeRequest{GPUUtilPercent: &zero}, 12, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := poolWithUnmeasuredDeployment(t)
			node, err := e.svc.UpdateNode(t.Context(), "node", tc.update, "test")
			if err != nil || node.VRAMUsedGB != tc.wantUsed || node.GPUUtilPercent != tc.wantUtil {
				t.Fatalf("单项观测返回 %.1f GiB、%.1f%%，错误 %v", node.VRAMUsedGB, node.GPUUtilPercent, err)
			}
		})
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
