//go:build windows

// 本文件为议题 #49（Windows 回滚必须先原子持久化恢复清单含 fsync，再隔离/移动主库与 -wal/-shm，
// 且桌面启动必须在实例锁内执行恢复门禁检验，杜绝任意崩溃点重开半截旧主库丢失 WAL 已提交事务）的故障注入专项回归测试。
package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func setupIssue49CommittedWALFixture(t *testing.T, withMigration bool) (dataDir, backupDir, targetExe, helperExe, activeDB string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dataDir = t.TempDir()
	backupDir = filepath.Join(dataDir, "desktop-updates", "backup-i49")
	must(os.MkdirAll(backupDir, 0700))
	targetExe = filepath.Join(dataDir, "colab-nexus.exe")
	helperExe = filepath.Join(backupDir, "previous.exe")
	must(os.WriteFile(targetExe, []byte("new-desktop-binary-v90"), 0600))
	must(os.WriteFile(helperExe, []byte("old-desktop-binary-v89"), 0600))

	activeDB = filepath.Join(dataDir, "nexus_v2.db")
	writerDB := filepath.Join(dataDir, "writer-source.db")
	ctx := t.Context()
	store, err := db.Open(ctx, writerDB, "")
	must(err)
	defer store.Close()

	run := func(stmt string, args ...any) {
		t.Helper()
		if _, err := store.SQL.ExecContext(ctx, stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("PRAGMA wal_autocheckpoint=0")
	run("CREATE TABLE rollback_i49(val TEXT)")
	run("INSERT INTO rollback_i49 VALUES ('baseline')")
	run("VACUUM INTO ?", filepath.Join(backupDir, "nexus_v2.db"))
	run("PRAGMA wal_checkpoint(TRUNCATE)")
	if withMigration {
		run("INSERT INTO goose_db_version(version_id,is_applied) VALUES (9049,1)")
	}
	run("INSERT INTO rollback_i49 VALUES ('committed-only-in-wal')")

	for _, suffix := range []string{"", "-wal", "-shm"} {
		must(copyDesktopFile(writerDB+suffix, activeDB+suffix))
	}
	if info, err := os.Stat(activeDB + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("未生成非空 WAL 文件：err=%v", err)
	}
	return dataDir, backupDir, targetExe, helperExe, activeDB
}

func TestIssue49_RollbackPersistsPendingBeforeMovingWALAndBlocksHalfwayStartup(t *testing.T) {
	// 逐个故障注入点验证：从刚写清单、仅移走 -wal（主库仍看似完整）、移走 -shm、移走主库、装完快照但程序未换，
	// 任何一步强制终止后：
	// 1）在移动 -wal 之前，顶层与隔离目录恢复清单均已原子落盘；
	// 2）后续重启调用 VerifyDesktopRecoveryGate 绝不放行半截/失配数据库；
	// 3）仅在程序与快照均已完整替换（after_replace_exe / before_finish_clear_pending）且摘要匹配旧程序+旧快照时，
	//    VerifyDesktopRecoveryGate 允许用旧程序收尾放行，且用新程序仍严格阻断；
	// 4）原始备份快照与隔离现场均完整保留，绝不自动删除现场。
	faultStages := []struct {
		stage             string
		expectWALMoved    bool
		expectOldExeAllow bool
	}{
		{"after_record_pending", false, false},
		{"before_move_-wal", false, false},
		{"after_move_-wal", true, false},
		{"after_move_-shm", true, false},
		{"after_move_primary", true, false},
		{"after_install_snapshot", true, false},
		{"before_replace_exe", true, false},
		{"after_replace_exe", true, false},
		{"before_finish_clear_pending", true, true},
	}

	for _, tc := range faultStages {
		t.Run("故障点_"+tc.stage, func(t *testing.T) {
			dataDir, backupDir, targetExe, helperExe, activeDB := setupIssue49CommittedWALFixture(t, true)
			desktopRecoveryFaultHook = func(stage string) error {
				if stage == tc.stage {
					return errDesktopSimulatedCrash
				}
				return nil
			}
			t.Cleanup(func() { desktopRecoveryFaultHook = nil })

			err := restorePreviousDesktop(targetExe, helperExe, dataDir)
			if tc.stage == "before_finish_clear_pending" {
				if err != nil {
					t.Fatalf("finish 阶段模拟中断不应覆盖已成功的程序替换错误：%v", err)
				}
			} else if !errors.Is(err, errDesktopSimulatedCrash) {
				t.Fatalf("期望在 %s 触发模拟硬终止，实得=%v", tc.stage, err)
			}

			// 核心不变量：只要发生过任一文件移动或已过落盘点，恢复清单必须已在磁盘存在。
			topPending := filepath.Join(dataDir, "desktop-updates", desktopRollbackPendingFileName)
			qPending := filepath.Join(backupDir, "failed-database", desktopRollbackPendingFileName)
			topRaw, topErr := os.ReadFile(topPending)
			qRaw, qErr := os.ReadFile(qPending)
			if topErr != nil || qErr != nil {
				t.Fatalf("故障点 %s 缺少持久化恢复清单：topErr=%v qErr=%v", tc.stage, topErr, qErr)
			}
			var rec desktopRollbackPendingRecord
			if jsonErr := json.Unmarshal(topRaw, &rec); jsonErr != nil || len(rec.PlannedFiles) == 0 {
				t.Fatalf("恢复清单内容损坏或缺少预盘点文件摘要：raw=%s err=%v", string(topRaw), jsonErr)
			}
			if !strings.Contains(string(qRaw), "nexus_v2.db-wal") {
				t.Fatalf("隔离目录清单未提前登记 WAL 文件：%s", string(qRaw))
			}

			// 重点复现 #49 原场景：after_move_-wal 时主库仍在且仅凭 PRAGMA quick_check 会返回 ok，
			// 但 VerifyDesktopRecoveryGate 必须明确阻断启动，绝不允许静默打开缺 WAL 事务的半截主库！
			if tc.stage == "after_move_-wal" {
				if _, stErr := os.Stat(activeDB); stErr != nil {
					t.Fatalf("after_move_-wal 时主库应仍在活动目录：%v", stErr)
				}
				if _, stErr := os.Stat(activeDB + "-wal"); !os.IsNotExist(stErr) {
					t.Fatalf("after_move_-wal 时 WAL 应已移入隔离目录")
				}
				// 对照验证：仅开主库 quick_check 会看似 ok 且丢掉 committed-only-in-wal，证明不能靠 quick_check 判定完整性。
				s, openErr := db.OpenExisting(context.Background(), activeDB, "", true)
				if openErr == nil {
					var cnt int
					_ = s.Reader().QueryRowContext(context.Background(), "SELECT COUNT(*) FROM rollback_i49").Scan(&cnt)
					_ = s.Close()
					if cnt != 1 {
						t.Fatalf("预期仅主库看不到 WAL 中新增行，实际行数=%d", cnt)
					}
				}
			}

			// 用新版程序或当前未替换程序校验门禁：除已完整替换旧程序+旧快照且用旧程序启动外，一律阻断！
			if tc.expectOldExeAllow {
				// 伪装仍用新版二进制启动时必须阻断。
				fakeNewExe := filepath.Join(dataDir, "still-new.exe")
				if err := os.WriteFile(fakeNewExe, []byte("new-desktop-binary-v90"), 0600); err != nil {
					t.Fatal(err)
				}
				if gateErr := VerifyDesktopRecoveryGate(dataDir, fakeNewExe); gateErr == nil {
					t.Fatalf("阶段 %s 下程序摘要仍为新版，恢复门禁却误放行", tc.stage)
				}
				// 用已恢复的旧版目标程序启动时，经快照+程序双摘要核验通过并自动收尾清理清单。
				if gateErr := VerifyDesktopRecoveryGate(dataDir, targetExe); gateErr != nil {
					t.Fatalf("阶段 %s 下旧程序与旧快照已完整匹配，恢复门禁应自动收尾放行，实得=%v", tc.stage, gateErr)
				}
				if _, stErr := os.Stat(topPending); !os.IsNotExist(stErr) {
					t.Fatalf("安全收尾后应移除顶层恢复清单")
				}
				// 备份快照与隔离现场必须完整保留。
				if _, stErr := os.Stat(filepath.Join(backupDir, "nexus_v2.db")); stErr != nil {
					t.Fatalf("备份快照被意外删除：%v", stErr)
				}
				if _, stErr := os.Stat(filepath.Join(backupDir, "failed-database", "nexus_v2.db-wal")); stErr != nil {
					t.Fatalf("隔离 WAL 现场被意外删除：%v", stErr)
				}
			} else {
				if gateErr := VerifyDesktopRecoveryGate(dataDir, targetExe); gateErr == nil {
					t.Fatalf("阶段 %s 回滚尚未完成，VerifyDesktopRecoveryGate 必须阻断启动却放行了", tc.stage)
				}
				if gateErr := VerifyDesktopRecoveryGate(dataDir, helperExe); gateErr == nil {
					t.Fatalf("阶段 %s 数据库或程序尚未完成替换，即使传入旧程序路径也必须阻断", tc.stage)
				}
				// 校验门禁阻断后仍保留现场与清单，不自动删除。
				if _, stErr := os.Stat(topPending); stErr != nil {
					t.Fatalf("门禁阻断后不得擅自删除恢复清单：%v", stErr)
				}
			}
		})
	}
}

func TestIssue49_RecoveryGateRejectsUntrustedExternalPathsAndCorruptedManifest(t *testing.T) {
	t.Run("拒绝外部越权路径遍历清单", func(t *testing.T) {
		dataDir := t.TempDir()
		updates := filepath.Join(dataDir, "desktop-updates")
		if err := os.MkdirAll(updates, 0700); err != nil {
			t.Fatal(err)
		}
		badManifest := `{"schema_version":2,"phase":"exe_restored","backup_name":"..\\outside","quarantine_name":"failed-database","db_file_name":"nexus_v2.db"}`
		if err := os.WriteFile(filepath.Join(updates, desktopRollbackPendingFileName), []byte(badManifest), 0600); err != nil {
			t.Fatal(err)
		}
		if err := VerifyDesktopRecoveryGate(dataDir, ""); err == nil || !strings.Contains(err.Error(), "非法备份路径") {
			t.Fatalf("必须拒绝包含路径穿越的外部恢复清单，实得=%v", err)
		}
	})

	t.Run("拒绝损坏的恢复清单JSON", func(t *testing.T) {
		dataDir := t.TempDir()
		updates := filepath.Join(dataDir, "desktop-updates")
		if err := os.MkdirAll(updates, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(updates, desktopRollbackPendingFileName), []byte("{corrupted"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := VerifyDesktopRecoveryGate(dataDir, ""); err == nil {
			t.Fatalf("损坏的恢复清单必须阻断启动")
		}
	})

	t.Run("无待恢复清单时门禁直接放行", func(t *testing.T) {
		dataDir := t.TempDir()
		if err := VerifyDesktopRecoveryGate(dataDir, ""); err != nil {
			t.Fatalf("干净数据目录不应被恢复门禁阻断：%v", err)
		}
	})
}
