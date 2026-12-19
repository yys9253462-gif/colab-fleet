//go:build windows

package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/sys/windows"
)

// TestS62DesktopWALZeroFramesCompatible 验证 R3-AR-P1-1：
// 合法的 32 字节 0 帧预写日志（-wal）必须被 desktopDatabaseCompatible 判定为兼容，
// 不得触发健康活库被误隔离覆盖回旧快照；而校验和损坏的 WAL 头仍必须被判定为不兼容。
func TestS62DesktopWALZeroFramesCompatible(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	backup := filepath.Join(dir, "desktop-updates", "backup-s62-wal0")
	if err := os.MkdirAll(backup, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "nexus_v2.db")
	snapPath := filepath.Join(backup, "nexus_v2.db")

	store, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, "CREATE TABLE s62_wal0(v TEXT); INSERT INTO s62_wal0 VALUES('before');"); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, "VACUUM INTO ?", snapPath); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, "UPDATE s62_wal0 SET v='after'"); err != nil {
		store.Close()
		t.Fatal(err)
	}
	var busy, frames, saved int
	_ = store.SQL.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &saved)
	rawWAL, rErr := os.ReadFile(dbPath + "-wal")
	store.Close()
	if rErr != nil || len(rawWAL) < 32 {
		t.Fatalf("未能提取真实 SQLite 32 字节 WAL 头：len=%d err=%v", len(rawWAL), rErr)
	}
	validZeroFrameWAL := append([]byte(nil), rawWAL[:32]...)
	oldVersions, err := desktopSchema(ctx, snapPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("合法32字节0帧WAL判兼容", func(t *testing.T) {
		if err := os.WriteFile(dbPath+"-wal", validZeroFrameWAL, 0o600); err != nil {
			t.Fatal(err)
		}
		compat, compatErr := desktopDatabaseCompatible(ctx, dbPath, backup, oldVersions, true, false)
		if !compat || compatErr != nil {
			t.Fatalf("合法 32 字节 0 帧 WAL 被误判为不兼容：compatible=%v err=%v", compat, compatErr)
		}
	})

	t.Run("校验和损坏的32字节WAL头仍判不兼容", func(t *testing.T) {
		corruptWAL := append([]byte(nil), validZeroFrameWAL...)
		corruptWAL[31] ^= 0xff
		if err := os.WriteFile(dbPath+"-wal", corruptWAL, 0o600); err != nil {
			t.Fatal(err)
		}
		compat, _ := desktopDatabaseCompatible(ctx, dbPath, backup, oldVersions, true, false)
		if compat {
			t.Fatal("校验和损坏的 WAL 头被误判为兼容")
		}
	})
}

// TestS62DesktopUpdateConvergedAndEarlyExitReleaseLease 验证 R3-AR-P1-2：
// 1）更新助手被强杀但新版已就绪，inspectPanelUpdate 收敛为 succeeded 时必须解除抢卡挂起租约；
// 2）ApplyDesktopUpdate 在原进程未确认移交（早退）时必须解除抢卡挂起租约并清理临时整库备份。
func TestS62DesktopUpdateConvergedAndEarlyExitReleaseLease(t *testing.T) {
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("提升权限环境下桌面自更新默认禁用")
	}

	t.Run("助手退出后inspectPanelUpdate收敛succeeded时解除抢卡挂起租约", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "nexus_v2.db")
		ctx := t.Context()
		store, err := db.Open(ctx, dbPath, "")
		if err != nil {
			t.Fatal(err)
		}
		futureLease := time.Now().Add(5 * time.Minute).Unix()
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO racer_tasks (id, name, status, mode, max_attempts, zero_cu_t4, owner_id, suspend_requested, created_at)
			VALUES ('race-s62-conv', '挂起任务', 'queued', 'live', 0, 0, '', ?, ?)`, futureLease, core.UTCNowISO()); err != nil {
			store.Close()
			t.Fatal(err)
		}
		store.Close()

		origVer := core.Version
		core.Version = "2.2.99"
		t.Cleanup(func() { core.Version = origVer })

		// 写入一个已退出 PID=0 的助手 running 状态，触发 inspectPanelUpdate 收敛为 succeeded。
		if err := setDesktopProgressWithOptions(dir, "v2.2.99", "running", "正在重启面板", 0, false); err != nil {
			t.Fatal(err)
		}
		got := inspectPanelUpdate(core.Settings{DataDir: dir, RequestDesktopShutdown: func() {}})
		if got.State != "succeeded" {
			t.Fatalf("期望收敛为 succeeded，实际 state=%q msg=%q", got.State, got.Message)
		}

		verifyStore, err := db.OpenExisting(ctx, dbPath, "", true)
		if err != nil {
			t.Fatal(err)
		}
		defer verifyStore.Close()
		var suspend int64
		if err := verifyStore.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='race-s62-conv'`).Scan(&suspend); err != nil {
			t.Fatal(err)
		}
		if suspend != -1 {
			t.Fatalf("被杀后收敛 succeeded 未解除抢卡挂起租约：期望 -1，实际 %d", suspend)
		}
	})

	t.Run("替换前早退收口立即解除抢卡挂起租约并清理临时整库备份", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "nexus_v2.db")
		ctx := t.Context()
		store, err := db.Open(ctx, dbPath, "")
		if err != nil {
			t.Fatal(err)
		}
		futureLease := time.Now().Add(5 * time.Minute).Unix()
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO racer_tasks (id, name, status, mode, max_attempts, zero_cu_t4, owner_id, suspend_requested, created_at)
			VALUES ('race-s62-early', '早退挂起任务', 'queued', 'live', 0, 0, '', ?, ?)`, futureLease, core.UTCNowISO()); err != nil {
			store.Close()
			t.Fatal(err)
		}
		store.Close()

		backupDir := filepath.Join(dir, "desktop-updates", "backup-s62-early")
		if err := os.MkdirAll(backupDir, 0o700); err != nil {
			t.Fatal(err)
		}
		helperPath := filepath.Join(backupDir, "previous.exe")
		backupDBPath := filepath.Join(backupDir, "nexus_v2.db")
		if err := os.WriteFile(helperPath, []byte("exe"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(backupDBPath, []byte("big-snapshot"), 0o600); err != nil {
			t.Fatal(err)
		}

		abortDesktopUpdateBeforeReplace(dir, helperPath, "v2.2.99", "未收到更新移交确认，已取消替换。")

		if _, statErr := os.Stat(backupDBPath); !os.IsNotExist(statErr) {
			t.Fatalf("替换前早退未清理临时整库备份文件：err=%v", statErr)
		}
		verifyStore, err := db.OpenExisting(ctx, dbPath, "", true)
		if err != nil {
			t.Fatal(err)
		}
		defer verifyStore.Close()
		var suspend int64
		if err := verifyStore.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='race-s62-early'`).Scan(&suspend); err != nil {
			t.Fatal(err)
		}
		if suspend != -1 {
			t.Fatalf("替换前早退未解除抢卡挂起租约：期望 -1，实际 %d", suspend)
		}
	})
}

// TestS62TerminateDesktopProcessKillsGrandchildTree 验证 R3-P1-2：
// terminateDesktopProcess 必须回收包含孙进程在内的整棵子进程树，绝不遗留孤儿窗口进程。
func TestS62TerminateDesktopProcessKillsGrandchildTree(t *testing.T) {
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	ps := filepath.Join(sys, "WindowsPowerShell", "v1.0", "powershell.exe")
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	script := "$p = Start-Process -FilePath '" + ps + "' -ArgumentList '-NoLogo','-NoProfile','-Command','Start-Sleep -Seconds 40' -WindowStyle Hidden -PassThru; " +
		"[IO.File]::WriteAllText('" + pidFile + "', [string]$p.Id); Start-Sleep -Seconds 40"
	cmd := exec.Command(ps, "-NoLogo", "-NoProfile", "-Command", script)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	parentPID := cmd.Process.Pid
	var grandPID int
	t.Cleanup(func() {
		if grandPID > 0 && processStart(grandPID) != 0 {
			if p, fErr := os.FindProcess(grandPID); fErr == nil {
				_ = p.Kill()
				_ = p.Release()
			}
		}
		if processStart(parentPID) != 0 {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		raw, rErr := os.ReadFile(pidFile)
		if rErr == nil {
			if parsed, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && parsed > 0 {
				grandPID = parsed
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if grandPID == 0 || processStart(grandPID) == 0 {
		t.Fatalf("测试未能拉起存活孙进程：grandPID=%d", grandPID)
	}

	terminateDesktopProcess(cmd.Process)

	// 给操作系统极短时间回收进程对象句柄。
	waitEnd := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitEnd) && processStart(grandPID) != 0 {
		time.Sleep(50 * time.Millisecond)
	}
	if processStart(parentPID) != 0 {
		t.Fatalf("父进程 %d 未被回收", parentPID)
	}
	if processStart(grandPID) != 0 {
		t.Fatalf("terminateDesktopProcess 漏杀了孙进程 %d，遗留孤儿进程树", grandPID)
	}
}
