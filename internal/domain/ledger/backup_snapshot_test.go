package ledger

import (
	"context"
	"testing"
	"time"
)

func TestExportBackupUsesOneCommittedSnapshot(t *testing.T) {
	e := newLedgerTestEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	writer := NewService(e.store, e.vault, e.svc.settings)
	restore := func(label, strategy, gpu string) {
		t.Helper()
		_, err := writer.RestoreBackup(ctx, RedactedBackupSnapshot{
			SchemaVersion: "v2", Redacted: true,
			Settings:          &BackupSettingsSection{SiteTitle: label},
			GatewayConfig:     &BackupGatewayConfigSection{RoutingStrategy: strategy, CircuitBreakerThreshold: 3, CircuitBreakerCooldownSeconds: 60, MaxRetries: 2, TimeoutSeconds: 300},
			RacerPresets:      []BackupPresetItem{{ID: "fixture-preset", Name: "本地演练", Description: label, GPUTiers: []string{gpu}}},
			WorkbenchSnippets: []BackupSnippetItem{{ID: "fixture-snippet", Title: "版本", Command: "echo " + label}},
		}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
	}
	restore("演练A", "lowest_latency", "T4")
	clockCalls := 0
	e.svc.SetNowFunc(func() time.Time {
		clockCalls++
		// 第一次取时属于设置查询。读完设置、填写导出时间时，让另一服务提交整套 B。
		if clockCalls == 2 {
			restore("演练B", "round_robin", "L4")
		}
		return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	})
	check := func(label, strategy, gpu string) {
		t.Helper()
		snap, err := e.svc.ExportBackup(ctx, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if snap.Settings == nil || snap.GatewayConfig == nil || len(snap.RacerPresets) != 1 || len(snap.WorkbenchSnippets) != 1 || len(snap.RacerPresets[0].GPUTiers) != 1 {
			t.Fatal("系统设置、网关、预设或书签分节缺失")
		}
		preset, snippet := snap.RacerPresets[0], snap.WorkbenchSnippets[0]
		if snap.Settings.SiteTitle != label || snap.GatewayConfig.RoutingStrategy != strategy || preset.GPUTiers[0] != gpu || preset.Description != label || snippet.Command != "echo "+label {
			t.Errorf("导出应完整属于 %s，实际站名 %s、网关 %s、预设 %s/%s、书签 %s", label, snap.Settings.SiteTitle, snap.GatewayConfig.RoutingStrategy, preset.Description, preset.GPUTiers[0], snippet.Command)
		}
	}
	check("演练A", "lowest_latency", "T4")
	check("演练B", "round_robin", "L4")
	assertBackupAuditCount(t, e, 2)
}

func TestExportBackupReleasesSingleConnectionBeforeAudit(t *testing.T) {
	e := newLedgerTestEnv(t)
	// PostgreSQL 的 Reader 与写操作共用池。SQLite 也按单连接回退配置回放这一场景。
	originalReader := e.store.ReadSQL
	e.store.ReadSQL = nil
	defer func() { e.store.ReadSQL = originalReader }()
	e.store.SQL.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := e.svc.ExportBackup(ctx, "fixture"); err != nil {
		t.Fatal(err)
	}
	assertBackupAuditCount(t, e, 1)
}
