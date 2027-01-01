package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestIssue49_RunDesktopBlocksWhenPendingRollbackExists 验证 #49 启动入口集成：
// 原生桌面主入口 runDesktop 在拿到 desktop.lock 之后、打开数据库之前执行恢复门禁检验，
// 一旦检测到中断的回滚清单，立刻阻断启动且绝不打开或改写活动数据库。
func TestIssue49_RunDesktopBlocksWhenPendingRollbackExists(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	dataDir := t.TempDir()
	updates := filepath.Join(dataDir, "desktop-updates")
	backup := filepath.Join(updates, "backup-i49-cmd")
	quarantine := filepath.Join(backup, "failed-database")
	if err := os.MkdirAll(quarantine, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"schema_version":2,"phase":"isolating_db","backup_name":"backup-i49-cmd","quarantine_name":"failed-database","db_file_name":"nexus_v2.db","Original":["nexus_v2.db-wal"]}`
	if err := os.WriteFile(filepath.Join(updates, "rollback-pending.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(quarantine, "rollback-pending.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("COLAB_NEXUS_DATA_DIR", dataDir)
	t.Setenv("COLAB_NEXUS_MODE", "live")

	err = runDesktop(true)
	_ = os.Chdir(origWD)
	if err == nil || !strings.Contains(err.Error(), "回滚尚未完成") {
		t.Fatalf("存在未完成回滚清单时 runDesktop 必须阻断启动，实得=%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "nexus_v2.db")); !os.IsNotExist(statErr) {
		t.Fatalf("门禁阻断时绝不应初始化或打开活动数据库：%v", statErr)
	}
}
