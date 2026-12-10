// 本文件验证第 5 轮脱敏配置备份导出/导入闭环：空站默认网关策略导出、预设同名去重防双胞胎、工作台片段往返、Warnings 显式告警与网关缓存精准失效回调。
package ledger

import (
	"context"
	"sync/atomic"
	"testing"
)

func TestR5BackupExportImportDedupeSnippetsWarningsAndGatewayCacheHook(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	now := env.svc.nowISO()

	// 1. 全新空站导出必须恒定携带 gateway_config 默认策略（绝不留 nil）。
	emptySnap, err := env.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatalf("空站导出脱敏备份失败: %v", err)
	}
	if emptySnap.GatewayConfig == nil || emptySnap.GatewayConfig.RoutingStrategy != "lowest_latency" || emptySnap.GatewayConfig.TimeoutSeconds != 300 {
		t.Fatalf("空站导出备份必须带出与推理网关同源的默认 gateway_config，实际: %+v", emptySnap.GatewayConfig)
	}

	// 2. 预置 1 条抢卡预设（含关联账号）与 1 条工作台代码片段，验证导出完整携带。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO racer_presets (id, name, description, gpu_tiers_json, min_vram_gb, account_ids_json, poll_interval_seconds, max_rounds, continuous, created_at, updated_at)
		VALUES ('preset-old-1', '主力冲刺策略', '旧描述', '["A100-80GB"]', 40, '["acc-1","acc-2"]', 20, 5, 0, ?, ?)`,
		now, now,
	); err != nil {
		t.Fatalf("插入测试抢卡预设失败: %v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
		VALUES ('snip-1', '显存巡检脚本', 'nvidia-smi', 'gpu', '查看显存占用', ?, ?)`,
		now, now,
	); err != nil {
		t.Fatalf("插入测试代码片段失败: %v", err)
	}

	snap, err := env.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatalf("导出脱敏备份失败: %v", err)
	}
	if len(snap.RacerPresets) != 1 || len(snap.RacerPresets[0].AccountIDs) != 2 {
		t.Fatalf("导出抢卡预设未完整保留 account_ids: %+v", snap.RacerPresets)
	}
	if len(snap.WorkbenchSnippets) != 1 || snap.WorkbenchSnippets[0].Command != "nvidia-smi" {
		t.Fatalf("导出备份未完整保留 workbench_snippets: %+v", snap.WorkbenchSnippets)
	}

	// 3. 注册网关缓存失效回调计数器，先测非法恢复请求绝不能误触发回调。
	var gwHookCalls atomic.Int32
	env.svc.SetOnGatewayConfigRestored(func() {
		gwHookCalls.Add(1)
	})
	badSnap := snap
	badSnap.GatewayConfig = &BackupGatewayConfigSection{
		RoutingStrategy:               "invalid_strategy",
		CircuitBreakerThreshold:       3,
		CircuitBreakerCooldownSeconds: 60,
		MaxRetries:                    1,
		TimeoutSeconds:                60,
	}
	if _, badErr := env.svc.RestoreBackup(ctx, badSnap, "admin"); badErr == nil {
		t.Fatal("非法网关策略备份竟被放行恢复")
	}
	if gwHookCalls.Load() != 0 {
		t.Fatalf("失败回滚的备份恢复绝不能触发网关缓存失效回调，实际触发 %d 次", gwHookCalls.Load())
	}

	// 4. 构造同名异编号预设（测防双胞胎去重）+ 新增代码片段 + 新网关策略，执行原子恢复。
	restoreSnap := RedactedBackupSnapshot{
		SchemaVersion: "v2",
		Redacted:      true,
		GatewayConfig: &BackupGatewayConfigSection{
			RoutingStrategy:               "lowest_latency",
			CircuitBreakerThreshold:       5,
			CircuitBreakerCooldownSeconds: 90,
			MaxRetries:                    3,
			TimeoutSeconds:                180,
		},
		RacerPresets: []BackupPresetItem{
			{
				ID:                  "preset-brand-new-id-999",
				Name:                "  主力冲刺策略  ", // 与库中 preset-old-1 同名异编号
				Description:         "跨机迁移后的新描述",
				GPUTiers:            []string{"G4-Blackwell-96GB", "A100-80GB"},
				MinVRAMGB:           80,
				AccountIDs:          []string{"acc-9"},
				PollIntervalSeconds: 15,
				MaxRounds:           10,
				Continuous:          true,
			},
		},
		WorkbenchSnippets: []BackupSnippetItem{
			{
				ID:          "snip-1",
				Title:       "显存巡检脚本（升级版）",
				Command:     "nvidia-smi --query-gpu=name,memory.used --format=csv",
				Category:    "gpu",
				Description: "定时查看显存",
			},
			{
				ID:          "snip-2",
				Title:       "CUDA 检查",
				Command:     "python3 -c 'import torch; print(torch.cuda.is_available())'",
				Category:    "diagnose",
				Description: "检查 PyTorch CUDA",
			},
		},
	}

	res, err := env.svc.RestoreBackup(ctx, restoreSnap, "admin")
	if err != nil {
		t.Fatalf("合法脱敏备份恢复失败: %v", err)
	}
	if gwHookCalls.Load() != 1 {
		t.Fatalf("恢复 gateway_config 后必须精准触发 1 次缓存失效回调，实际 %d 次", gwHookCalls.Load())
	}
	if res.RestoredSnippetsCount != 2 {
		t.Fatalf("期望恢复 2 条代码片段，实际 %d", res.RestoredSnippetsCount)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("恢复结果必须返回明确的 Warnings 提醒外部敏感凭据/告警通道需手动补充")
	}

	// 断言同名异编号预设不会产生双胞胎（总数严格为 1，且原地更新了描述与显存要求）
	var presetCount int
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM racer_presets`).Scan(&presetCount); err != nil {
		t.Fatal(err)
	}
	if presetCount != 1 {
		t.Fatalf("同名异编号预设恢复产生了双胞胎！期望总数=1，实际=%d", presetCount)
	}
	var gotDesc string
	var gotMinVRAM float64
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT description, min_vram_gb FROM racer_presets WHERE id = 'preset-old-1'`).Scan(&gotDesc, &gotMinVRAM); err != nil {
		t.Fatalf("原预设记录未就地更新: %v", err)
	}
	if gotDesc != "跨机迁移后的新描述" || gotMinVRAM != 80 {
		t.Fatalf("同名预设原地更新字段不符: desc=%q minVRAM=%.1f", gotDesc, gotMinVRAM)
	}

	// 断言两条代码片段已真实写入数据库
	var snipCount int
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM workbench_snippets`).Scan(&snipCount); err != nil {
		t.Fatal(err)
	}
	if snipCount != 2 {
		t.Fatalf("期望库内存在 2 条工作台代码片段，实际=%d", snipCount)
	}
}
