// 本文件验证告警地址脱敏不泄露路径令牌，以及备份恢复对越界参数与内置配方编号的拦截。
package ledger

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestR10MaskWebhookURLHidesWholePath(t *testing.T) {
	got := MaskWebhookURL("https://api.telegram.org/bot123456:FAKE-TOKEN-TEST-ONLY/sendMessage?chat_id=1")
	if strings.Contains(got, "FAKE-TOKEN") || strings.Contains(got, "bot123456") {
		t.Fatalf("脱敏结果泄露了机器人令牌: %s", got)
	}
	if got != "https://api.telegram.org/***" {
		t.Fatalf("脱敏格式异常: %s", got)
	}
	// 旧版本已存的掩码再脱敏一次也要去掉首段令牌。
	if again := MaskWebhookURL("https://api.telegram.org/bot123456:FAKE-TOKEN-TEST-ONLY/***"); strings.Contains(again, "FAKE") {
		t.Fatalf("历史掩码未被修复: %s", again)
	}
}

func TestR10RestoreRejectsOutOfRangeAndReservedIDs(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	bad := RedactedBackupSnapshot{Redacted: true, GatewayConfig: &BackupGatewayConfigSection{RoutingStrategy: "lowest_latency", CircuitBreakerThreshold: 3, CircuitBreakerCooldownSeconds: 30, MaxRetries: 1000, TimeoutSeconds: 60}}
	if _, err := env.svc.RestoreBackup(ctx, bad, "tester"); !errors.Is(err, ErrInvalidLedgerInput) || !strings.Contains(err.Error(), "越界") {
		t.Fatalf("重试 1000 次的快照应被拒绝，实际 %v", err)
	}
	reserved := RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "model-future-x", Name: "占位", Category: "chat", EstimatedVRAMGB: 8, EstimatedDiskGB: 10}}}
	if _, err := env.svc.RestoreBackup(ctx, reserved, "tester"); !errors.Is(err, ErrInvalidLedgerInput) || !strings.Contains(err.Error(), "model-") {
		t.Fatalf("占用 model- 前缀的自定义配方应被拒绝，实际 %v", err)
	}
}
