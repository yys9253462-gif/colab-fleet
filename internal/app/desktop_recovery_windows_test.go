package app

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/sys/windows"
)

func holdDesktopLock(t *testing.T, dir string) func() {
	f, err := os.OpenFile(filepath.Join(dir, "desktop.lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		t.Fatal(err)
	}
	return func() { f.Close() }
}

func TestDesktopRollbackRestoresOnlyChangedSchema(t *testing.T) {
	for _, mode := range []string{"migrated", "unchanged", "invalid", "in-use"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			backup := filepath.Join(dir, "desktop-updates", "backup-test")
			if err := os.MkdirAll(backup, 0700); err != nil {
				t.Fatal(err)
			}
			helper := filepath.Join(backup, "previous.exe")
			target := filepath.Join(dir, "target.exe")
			if err := os.WriteFile(helper, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "nexus_v2.db")
			snap := filepath.Join(backup, "nexus_v2.db")
			ctx := t.Context()
			store, err := db.Open(ctx, path, "")
			if err != nil {
				t.Fatal(err)
			}
			exec := func(stmt string, args ...any) {
				if _, err := store.SQL.ExecContext(ctx, stmt, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("CREATE TABLE rollback_fixture(value TEXT)")
			exec("INSERT INTO rollback_fixture VALUES ('before')")
			exec("VACUUM INTO ?", snap)
			if mode != "unchanged" {
				exec("INSERT INTO goose_db_version(version_id,is_applied) VALUES (9001,1)")
			}
			exec("UPDATE rollback_fixture SET value='after'")
			store.Close()
			if mode == "invalid" {
				if err := os.WriteFile(snap, []byte("broken"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "in-use" {
				release := holdDesktopLock(t, dir)
				defer release()
			}
			err = restorePreviousDesktop(target, helper, dir)
			if (mode == "invalid" || mode == "in-use") != (err != nil) {
				t.Fatalf("错误的恢复状态 %v", err)
			}
			read := func(file string) string {
				s, err := db.OpenExisting(context.Background(), file, "", true)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				var val string
				if err = s.Reader().QueryRowContext(ctx, "SELECT value FROM rollback_fixture").Scan(&val); err != nil {
					t.Fatal(err)
				}
				return val
			}
			if mode == "migrated" {
				if read(path) != "before" {
					t.Fatal("已迁移的数据库没有随旧程序恢复")
				}
				if read(filepath.Join(backup, "failed-database", "nexus_v2.db")) != "after" {
					t.Fatal("未保留失败版本的数据")
				}
			} else if read(path) != "after" {
				t.Fatal("未迁移、正在运行或无效备份时不得覆盖现有数据")
			}
			if mode == "invalid" {
				gotBin, readErr := os.ReadFile(target)
				if readErr != nil || string(gotBin) != "new" {
					t.Fatalf("快照无效时提前替换了可执行文件，造成程序与数据库撕裂：%q err=%v", string(gotBin), readErr)
				}
			}
		})
	}
}

func TestDesktopRollbackRecoversCorruptedAndDirtyWALDatabase(t *testing.T) {
	for _, scenario := range []string{"corrupted-main-only", "corrupted", "dirty-wal", "diverged-schema", "missing-db"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			backup := filepath.Join(dir, "desktop-updates", "backup-crash")
			if err := os.MkdirAll(backup, 0700); err != nil {
				t.Fatal(err)
			}
			helper := filepath.Join(backup, "previous.exe")
			target := filepath.Join(dir, "target.exe")
			if err := os.WriteFile(helper, []byte("old-binary"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("new-binary"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "nexus_v2.db")
			snap := filepath.Join(backup, "nexus_v2.db")
			ctx := t.Context()
			store, err := db.Open(ctx, path, "")
			if err != nil {
				t.Fatal(err)
			}
			exec := func(stmt string, args ...any) {
				if _, err := store.SQL.ExecContext(ctx, stmt, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("CREATE TABLE rollback_fixture(value TEXT)")
			exec("INSERT INTO rollback_fixture VALUES ('before')")
			exec("VACUUM INTO ?", snap)
			if scenario == "diverged-schema" {
				// 模拟半迁移或版本记录被改写，不再以快照为前缀。
				exec("DELETE FROM goose_db_version WHERE version_id = (SELECT MAX(version_id) FROM goose_db_version WHERE version_id > 1)")
				exec("INSERT INTO goose_db_version(version_id,is_applied) VALUES (9901,1)")
			}
			exec("UPDATE rollback_fixture SET value='after'")
			store.Close()

			switch scenario {
			case "corrupted-main-only":
				// 仅损坏主库文件本身、无任何 WAL/SHM 残留，直击只读检查失败分支。
				if err := os.WriteFile(path, []byte("not-a-valid-sqlite-database"), 0600); err != nil {
					t.Fatal(err)
				}
			case "corrupted":
				// 模拟新版崩溃写入损坏的数据库文件以及残留 WAL/SHM。
				if err := os.WriteFile(path, []byte("not-a-valid-sqlite-database"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path+"-wal", []byte("corrupt-wal-frames"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path+"-shm", []byte("corrupt-shm"), 0600); err != nil {
					t.Fatal(err)
				}
			case "dirty-wal":
				// 模拟新版强杀残留未刷盘的 -wal 与 -shm（即便只读打开可能报错或未刷盘）。
				if err := os.WriteFile(path+"-wal", []byte("uncheckpointed-wal-data"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path+"-shm", []byte("stale-shm-header"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing-db":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path+"-wal", []byte("orphan-wal"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			if err := restorePreviousDesktop(target, helper, dir); err != nil {
				t.Fatalf("场景 %s 下快照完好却拒绝回滚：%v", scenario, err)
			}
			// 验证数据目录已还原为干净快照，且不存在残留的 -wal/-shm 文件。
			restored, err := db.OpenExisting(context.Background(), path, "", true)
			if err != nil {
				t.Fatalf("恢复后的数据库无法只读打开：%v", err)
			}
			var val string
			err = restored.Reader().QueryRowContext(ctx, "SELECT value FROM rollback_fixture").Scan(&val)
			_ = restored.Close()
			if err != nil || val != "before" {
				t.Fatalf("未从干净快照还原数据：val=%q err=%v", val, err)
			}
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if _, statErr := os.Stat(path + suffix); !os.IsNotExist(statErr) {
					t.Fatalf("数据目录仍残留附属日志文件 %s", path+suffix)
				}
			}
			// 验证坏库或残余 WAL 已隔离留存到 failed-database 目录。
			quarantine := filepath.Join(backup, "failed-database")
			if scenario != "missing-db" {
				if _, statErr := os.Stat(filepath.Join(quarantine, "nexus_v2.db")); statErr != nil {
					t.Fatalf("未能隔离留存原坏库现场：%v", statErr)
				}
			}
			if scenario == "corrupted" || scenario == "dirty-wal" || scenario == "missing-db" {
				if _, statErr := os.Stat(filepath.Join(quarantine, "nexus_v2.db-wal")); statErr != nil {
					t.Fatalf("未能隔离留存残留 WAL 日志：%v", statErr)
				}
			}
			// 验证可执行文件已同步恢复为旧版程序。
			gotBin, err := os.ReadFile(target)
			if err != nil || string(gotBin) != "old-binary" {
				t.Fatalf("可执行文件未恢复为旧版本：%q err=%v", string(gotBin), err)
			}
		})
	}
}

func TestDesktopReadyCanonicalVersion(t *testing.T) {
	var probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			v := "2.2.23"
			if probes.Add(1) > 1 {
				v = "v2.2.23"
			}
			fmt.Fprintf(w, `{"status":"ok","version":"%s"}`, v)
		} else {
			fmt.Fprint(w, `{"ready":true}`)
		}
	}))
	defer srv.Close()
	proc, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Release()
	if err = waitDesktopReady(srv.Listener.Addr().(*net.TCPAddr).Port, "v2.2.23", proc); err != nil || probes.Load() != 1 {
		t.Fatal("漏掉不带 v 的同版本健康回执")
	}
}
