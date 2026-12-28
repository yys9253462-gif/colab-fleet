// 本文件验证算力池节点系统内存（RAM）全链路贯通：心跳落库与防清零保护、未观测云卡规格基线展示、游离纳管及自有主机内存字段读写。
package pool

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS85HeartbeatRAMObservedPersistenceAndZeroOverwriteGuard 验证：
// 1. 首次含 RAMObserved=true 的心跳完整写入 ram_total_gb / ram_avail_gb / ram_observed=true 并在回执与节点视图一致呈现；
// 2. 后续缺 __NEXUS_MEM__ 分段的旧探针、无遥测心跳或非法 0 总量样本均绝不清空已有 RAM 实测值；
// 3. 真实可用内存耗尽（RAMObserved=true, RAMAvailGB=0）可正常写入 0.0 并保持 ram_observed=true。
func TestS85HeartbeatRAMObservedPersistenceAndZeroOverwriteGuard(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 28, 2, 0, 0, 0, time.UTC)
	seedAccountAndColabNode(t, env.store, "acc-ram-1", "node-ram-1", 100.0, 2.73, base.Format("2006-01-02T15:04:05Z"), "")
	if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET gpu_type = 'L4-24GB', vram_total_gb = 24.0 WHERE id = 'node-ram-1'`); err != nil {
		t.Fatal(err)
	}

	// 初始未观测云卡视图应呈现 L4 保守规格基线 50.0 GiB 且 RAMObserved=false
	before, err := env.svc.GetNode(ctx, "node-ram-1")
	if err != nil {
		t.Fatalf("查询未观测云卡失败: %v", err)
	}
	if before.RAMTotalGB != 50.0 || before.RAMAvailGB != 0.0 || before.RAMObserved {
		t.Fatalf("未观测 L4 云卡视图基线不符: total=%.2f avail=%.2f observed=%v, 期望 50/0/false",
			before.RAMTotalGB, before.RAMAvailGB, before.RAMObserved)
	}

	// 1. 首次实测心跳写入 52.0 / 51.0 / true
	env.svc.SetNowFunc(func() time.Time { return base.Add(1 * time.Minute) })
	parsed := colab.ParseTelemetryProbeOutput(
		"23034, 1024, 10, 46, NVIDIA L4\n__NEXUS_DISK__\nFilesystem 1G-blocks Used Available Use% Mounted on\n/dev/sda1 236G 40G 196G 17% /content\n__NEXUS_MEM__\nmem_total_kb=54525952\nmem_avail_kb=53477376\ncg2_max=max\n",
	)
	if parsed == nil || !parsed.RAMObserved {
		t.Fatalf("构造实测遥测失败: %+v", parsed)
	}
	env.op.keepAliveResult = KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB:     parsed.VRAMTotalGB,
			VRAMUsedGB:      parsed.VRAMUsedGB,
			GPUUtilPercent:  parsed.GPUUtilPercent,
			GPUTemperatureC: parsed.GPUTemperatureC,
			DiskTotalGB:     parsed.DiskTotalGB,
			DiskUsedGB:      parsed.DiskUsedGB,
			RAMTotalGB:      parsed.RAMTotalGB,
			RAMAvailGB:      parsed.RAMAvailGB,
			RAMObserved:     parsed.RAMObserved,
		},
	}
	hb1, err := env.svc.HeartbeatNode(ctx, "node-ram-1", "admin")
	if err != nil || !hb1.OK {
		t.Fatalf("首次实测心跳失败: %v (%s)", err, hb1.Message)
	}
	if hb1.RAMTotalGB != 52.0 || hb1.RAMAvailGB != 51.0 || !hb1.RAMObserved {
		t.Fatalf("首次实测心跳回执异常: total=%.2f avail=%.2f observed=%v", hb1.RAMTotalGB, hb1.RAMAvailGB, hb1.RAMObserved)
	}

	// 2. 缺 __NEXUS_MEM__ 分段的旧探针（RAMObserved=false, 0/0）绝不可把已有 52/51/true 清零
	env.svc.SetNowFunc(func() time.Time { return base.Add(2 * time.Minute) })
	legacy := colab.ParseTelemetryProbeOutput(
		"23034, 2048, 22, 49, NVIDIA L4\n__NEXUS_DISK__\nFilesystem 1G-blocks Used Available Use% Mounted on\n/dev/sda1 236G 42G 194G 18% /content\n",
	)
	if legacy == nil || legacy.RAMObserved {
		t.Fatalf("旧探针样例应为 RAMObserved=false: %+v", legacy)
	}
	env.op.keepAliveResult = KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB:     legacy.VRAMTotalGB,
			VRAMUsedGB:      legacy.VRAMUsedGB,
			GPUUtilPercent:  legacy.GPUUtilPercent,
			GPUTemperatureC: legacy.GPUTemperatureC,
			DiskTotalGB:     legacy.DiskTotalGB,
			DiskUsedGB:      legacy.DiskUsedGB,
			RAMTotalGB:      legacy.RAMTotalGB,
			RAMAvailGB:      legacy.RAMAvailGB,
			RAMObserved:     legacy.RAMObserved,
		},
	}
	hb2, err := env.svc.HeartbeatNode(ctx, "node-ram-1", "admin")
	if err != nil || !hb2.OK {
		t.Fatalf("缺内存段心跳失败: %v (%s)", err, hb2.Message)
	}
	if hb2.RAMTotalGB != 52.0 || hb2.RAMAvailGB != 51.0 || !hb2.RAMObserved {
		t.Fatalf("缺内存段探针误覆盖了已有 RAM 观测: total=%.2f avail=%.2f observed=%v", hb2.RAMTotalGB, hb2.RAMAvailGB, hb2.RAMObserved)
	}

	// 3. Telemetry=nil 或异常 RAMObserved=true 但 RAMTotalGB=0 均须保护已有观测值
	for _, badSnap := range []*TelemetrySnapshot{
		nil,
		{VRAMTotalGB: 22.49, VRAMUsedGB: 1.0, RAMObserved: true, RAMTotalGB: 0, RAMAvailGB: 0},
	} {
		base = base.Add(time.Minute)
		env.svc.SetNowFunc(func() time.Time { return base })
		env.op.keepAliveResult = KeepAliveResult{Alive: true, Telemetry: badSnap}
		hb, err := env.svc.HeartbeatNode(ctx, "node-ram-1", "admin")
		if err != nil || !hb.OK {
			t.Fatalf("保护测试心跳失败: %v", err)
		}
		if hb.RAMTotalGB != 52.0 || hb.RAMAvailGB != 51.0 || !hb.RAMObserved {
			t.Fatalf("异常/空遥测误覆盖已有 RAM 观测: got=(%.2f, %.2f, %v)", hb.RAMTotalGB, hb.RAMAvailGB, hb.RAMObserved)
		}
	}

	// 4. 真实内存可用归零（RAMObserved=true, 52.0 / 0.0）应准确落库并保持 RAMObserved=true
	env.svc.SetNowFunc(func() time.Time { return base.Add(5 * time.Minute) })
	env.op.keepAliveResult = KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB: 22.49, VRAMUsedGB: 18.0, GPUUtilPercent: 90.0,
			RAMTotalGB: 52.0, RAMAvailGB: 0.0, RAMObserved: true,
		},
	}
	hbZeroAvail, err := env.svc.HeartbeatNode(ctx, "node-ram-1", "admin")
	if err != nil || !hbZeroAvail.OK {
		t.Fatalf("真实零可用内存心跳失败: %v", err)
	}
	if hbZeroAvail.RAMTotalGB != 52.0 || hbZeroAvail.RAMAvailGB != 0.0 || !hbZeroAvail.RAMObserved {
		t.Fatalf("真实零可用内存未准确落库: %+v", hbZeroAvail)
	}

	nodeAfter, err := env.svc.GetNode(ctx, "node-ram-1")
	if err != nil || nodeAfter.RAMTotalGB != 52.0 || nodeAfter.RAMAvailGB != 0.0 || !nodeAfter.RAMObserved {
		t.Fatalf("GetNode 读取实测内存不符: %+v err=%v", nodeAfter, err)
	}

	// 5. 停机后保留总内存容量，重置实时可用内存与观测标记
	if _, err := env.svc.StopNode(ctx, "node-ram-1", StopNodeRequest{Reason: "内存停机重置验证"}, "admin"); err != nil {
		t.Fatalf("停机释放失败: %v", err)
	}
	stopped, err := env.svc.GetNode(ctx, "node-ram-1")
	if err != nil {
		t.Fatalf("停机后回查失败: %v", err)
	}
	if stopped.RAMTotalGB != 52.0 || stopped.RAMAvailGB != 0.0 || stopped.RAMObserved {
		t.Fatalf("停机后应保留 ram_total_gb=52.0 并重置 ram_avail_gb=0/ram_observed=false，实际 %.2f/%.2f/%v",
			stopped.RAMTotalGB, stopped.RAMAvailGB, stopped.RAMObserved)
	}
}

// TestS85PoolSSHAndOrphanRAMSpecIntegration 验证自有主机创建/更新可选 RAMTotalGB 及游离云卡纳管规格基线。
func TestS85PoolSSHAndOrphanRAMSpecIntegration(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })

	// 1. 自有 SSH 节点可选传入 RAMTotalGB；非法负值或超大值被拦截
	if _, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name:          "坏内存主机",
		GPUType:       "RTX-4090",
		VRAMTotalGB:   24,
		RAMTotalGB:    -8,
		SSHHost:       "203.0.113.50",
		SSHPort:       22,
		SSHUser:       "root",
		SSHAuthType:   "password",
		SSHCredential: "FAKE-SSH-PASS-TEST-ONLY",
	}, "admin"); err == nil {
		t.Fatal("负数系统总内存必须被拒绝")
	}

	sshNode, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name:          "内存已知主机",
		GPUType:       "RTX-4090",
		VRAMTotalGB:   24,
		RAMTotalGB:    128.0,
		SSHHost:       "203.0.113.51",
		SSHPort:       22,
		SSHUser:       "root",
		SSHAuthType:   "password",
		SSHCredential: "FAKE-SSH-PASS-TEST-ONLY",
	}, "admin")
	if err != nil {
		t.Fatalf("创建带系统内存的自有主机失败: %v", err)
	}
	if sshNode.RAMTotalGB != 128.0 || sshNode.RAMAvailGB != 0.0 || sshNode.RAMObserved {
		t.Fatalf("新建自有主机内存字段不符: total=%.2f avail=%.2f observed=%v", sshNode.RAMTotalGB, sshNode.RAMAvailGB, sshNode.RAMObserved)
	}

	// UpdateNode 更新 RAMTotalGB 不伪刷 last_heartbeat_at，且非法值被拦截
	zeroRAM := 0.0
	if _, err := env.svc.UpdateNode(ctx, sshNode.ID, UpdateNodeRequest{RAMTotalGB: &zeroRAM}, "admin"); err == nil {
		t.Fatal("UpdateNode 传入 0 GiB 系统总内存应被拒绝")
	}
	env.svc.SetNowFunc(func() time.Time { return now.Add(10 * time.Minute) })
	newRAM := 256.0
	updated, err := env.svc.UpdateNode(ctx, sshNode.ID, UpdateNodeRequest{RAMTotalGB: &newRAM}, "admin")
	if err != nil {
		t.Fatalf("更新自有主机系统总内存失败: %v", err)
	}
	if updated.RAMTotalGB != 256.0 || updated.LastHeartbeatAt != sshNode.LastHeartbeatAt {
		t.Fatalf("更新系统总内存异常或伪刷了心跳时间: ram=%.2f hb=%s wantHB=%s",
			updated.RAMTotalGB, updated.LastHeartbeatAt, sshNode.LastHeartbeatAt)
	}

	// 2. 游离扫描新建已知云卡入库时，落库权威规格 UsableRAMGB 并保持 ram_observed=false
	const stamp = "2026-12-28T03:00:00Z"
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-orphan-ram', '巡检号', 'orphan-ram@example.invalid', 'pro', 'compute', 'active', 100.0, 100.0, ?, ?)`,
		stamp, stamp,
	); err != nil {
		t.Fatal(err)
	}
	env.op.orphans["acc-orphan-ram"] = []RemoteAssignment{
		{
			ColabEndpoint: "gpu-l4-s-s85-ram",
			GPUType:       "L4-24GB",
			VRAMTotalGB:   24.0,
			CUPerHour:     2.73,
			EndpointURL:   "https://runtime.example.invalid",
		},
	}
	scanRes, err := env.svc.ScanOrphans(ctx, "admin")
	if err != nil || scanRes.OrphansFound != 1 {
		t.Fatalf("游离扫描登记失败: res=%+v err=%v", scanRes, err)
	}
	var dbRAMTotal, dbRAMAvail float64
	var dbRAMObs bool
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT ram_total_gb, ram_avail_gb, ram_observed FROM pool_nodes WHERE id = ?`,
		scanRes.Items[0].RegisteredID).Scan(&dbRAMTotal, &dbRAMAvail, &dbRAMObs); err != nil {
		t.Fatalf("回读游离纳管节点内存列失败: %v", err)
	}
	if dbRAMTotal != 50.0 || dbRAMAvail != 0.0 || dbRAMObs {
		t.Fatalf("游离纳管 L4 云卡应落库规格基线 50/0/false，实际 %.2f/%.2f/%v", dbRAMTotal, dbRAMAvail, dbRAMObs)
	}
}
