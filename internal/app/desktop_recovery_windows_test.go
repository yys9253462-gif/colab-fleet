package app

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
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

func TestDesktopRollbackCommittedWAL(t *testing.T) {
	for _, scenario := range []string{"same-schema", "without-shm", "migration-in-wal", "busy-exe"} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			backup := filepath.Join(dir, "desktop-updates", "backup-test")
			must(os.MkdirAll(backup, 0700))
			target, helper := filepath.Join(dir, "target.exe"), filepath.Join(backup, "previous.exe")
			must(os.WriteFile(target, []byte("new"), 0600))
			must(os.WriteFile(helper, []byte("old"), 0600))
			active, source := filepath.Join(dir, "nexus_v2.db"), filepath.Join(dir, "writer.db")
			ctx := t.Context()
			store, err := db.Open(ctx, source, "")
			must(err)
			defer store.Close()
			run := func(stmt string, args ...any) {
				t.Helper()
				_, err := store.SQL.ExecContext(ctx, stmt, args...)
				must(err)
			}
			run("PRAGMA wal_autocheckpoint=0")
			run("CREATE TABLE rollback_fixture(value TEXT)")
			run("INSERT INTO rollback_fixture VALUES ('before')")
			run("VACUUM INTO ?", filepath.Join(backup, "nexus_v2.db"))
			run("PRAGMA wal_checkpoint(TRUNCATE)")
			if scenario == "migration-in-wal" || scenario == "busy-exe" {
				run("INSERT INTO goose_db_version(version_id,is_applied) VALUES (9001,1)")
			}
			run("UPDATE rollback_fixture SET value='after'")
			read := func(file string) string {
				t.Helper()
				s, err := db.OpenExisting(ctx, file, "", true)
				must(err)
				defer s.Close()
				var val string
				must(s.Reader().QueryRowContext(ctx, "SELECT value FROM rollback_fixture").Scan(&val))
				return val
			}
			// 独立的写库保持静止，主文件仍为 before，已提交的 after 仅在日志中。
			base := filepath.Join(dir, "main-only.db")
			must(copyDesktopFile(source, base))
			if read(base) != "before" {
				t.Fatal("未形成仅写入 WAL 的已提交事务")
			}
			saved := map[string][]byte{}
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if scenario == "without-shm" && suffix == "-shm" {
					continue
				}
				must(copyDesktopFile(source+suffix, active+suffix))
				saved[suffix], err = os.ReadFile(active + suffix)
				must(err)
			}
			if len(saved["-wal"]) == 0 {
				t.Fatal("未生成有效 WAL")
			}
			if scenario == "busy-exe" {
				p, err := windows.UTF16PtrFromString(target)
				must(err)
				h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
				must(err)
				defer windows.CloseHandle(h)
			}
			outcome := restorePreviousDesktop(target, helper, dir)
			binary, err := os.ReadFile(target)
			must(err)
			if scenario == "busy-exe" {
				if !isWindowsFileBusy(outcome) || string(binary) != "new" {
					t.Fatalf("程序被占用时应保留新版并返回占用错误，得到 %q %v", binary, outcome)
				}
				for suffix, want := range saved {
					got, err := os.ReadFile(active + suffix)
					if err != nil || !bytes.Equal(got, want) {
						t.Errorf("替换程序失败后未原样恢复 %s：%v", filepath.Base(active+suffix), err)
					}
				}
			} else {
				must(outcome)
				if string(binary) != "old" {
					t.Fatal("程序未回滚")
				}
			}
			if scenario == "migration-in-wal" {
				if read(active) != "before" || read(filepath.Join(backup, "failed-database", "nexus_v2.db")) != "after" {
					t.Fatal("未检测到 WAL 中的迁移或未隔离原库")
				}
			} else if got := read(active); got != "after" {
				t.Fatalf("回滚后活动库丢失已提交变更，得到 %q", got)
			}
		})
	}
}

func TestDesktopRollbackRecoveryRecord(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "active.db")
	stage := filepath.Join(dir, "restore.db")
	quarantine := filepath.Join(dir, "failed-database")
	if err := os.Mkdir(quarantine, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{file: "new", file + "-journal": "new-journal", stage: "before"} {
		if err := os.WriteFile(name, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := &desktopDatabaseRestorePlan{needed: true, file: file, stage: stage, dir: quarantine}
	defer p.cleanup()
	if err := p.apply(); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(quarantine, "rollback-pending.json")
	if data, err := os.ReadFile(record); err != nil || !bytes.Contains(data, []byte("active.db-journal")) {
		t.Fatalf("缺少恢复清单或附属日志：%s，%v", data, err)
	}
	cause := fmt.Errorf("模拟程序替换失败")
	if err := p.undoApplied(cause); err != cause {
		t.Fatalf("撤回快照失败：%v", err)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatal("事务已撤回，仍标为待恢复")
	}
	for name, value := range map[string]string{file: "new", file + "-journal": "new-journal"} {
		if got, err := os.ReadFile(name); err != nil || string(got) != value {
			t.Fatalf("未恢复 %s：%s，%v", name, got, err)
		}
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
	if err = waitDesktopReady("", srv.Listener.Addr().(*net.TCPAddr).Port, "v2.2.23", proc); err != nil || probes.Load() != 1 {
		t.Fatal("漏掉不带 v 的同版本健康回执")
	}
}

func TestWaitDesktopReadyFollowsDynamicPortAndChecksInstanceID(t *testing.T) {
	dir := t.TempDir()
	otherID := uuid.NewString()
	targetID := uuid.NewString()

	// 旧端口被另一个同版本面板占用，验证 waitDesktopReady 绝不会误把它当成本次新启动的实例。
	var otherProbes atomic.Int32
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			otherProbes.Add(1)
			fmt.Fprintf(w, `{"status":"ok","version":"v2.2.30","instance_id":"%s"}`, otherID)
		} else {
			fmt.Fprint(w, `{"ready":true}`)
		}
	}))
	defer otherSrv.Close()
	oldPort := otherSrv.Listener.Addr().(*net.TCPAddr).Port

	// 新版遇端口冲突自动回退到随机空闲端口，稍后写入 desktop.port 与 desktop.lock 实例编号。
	var targetProbes atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			targetProbes.Add(1)
			fmt.Fprintf(w, `{"status":"ok","version":"v2.2.30","instance_id":"%s"}`, targetID)
		} else {
			fmt.Fprint(w, `{"ready":true}`)
		}
	}))
	defer targetSrv.Close()
	newPort := targetSrv.Listener.Addr().(*net.TCPAddr).Port

	if err := os.WriteFile(filepath.Join(dir, "desktop.port"), []byte(strconv.Itoa(oldPort)), 0600); err != nil {
		t.Fatal(err)
	}
	lockFile, err := os.OpenFile(filepath.Join(dir, "desktop.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := windows.LockFileEx(windows.Handle(lockFile.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		t.Fatal(err)
	}
	if _, err := lockFile.WriteAt([]byte(desktopStartingLockMarker), 1); err != nil {
		t.Fatal(err)
	}

	// 模拟新版启动 200ms 后改用随机空闲端口并落盘 desktop.port 与真实 instance_id。
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(dir, "desktop.port"), []byte(strconv.Itoa(newPort)), 0600)
		_, _ = lockFile.WriteAt([]byte(targetID), 1)
	}()

	proc, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Release()

	start := time.Now()
	if err := waitDesktopReadyWithTimeout(dir, oldPort, "v2.2.30", proc, 4*time.Second); err != nil {
		t.Fatalf("新版切换随机空闲端口后未识别就绪：%v", err)
	}
	if targetProbes.Load() == 0 {
		t.Fatal("未向动态切换的新端口发起健康校验，可能误认了旧端口上的其他实例")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("动态端口切换识别耗时异常：%v", time.Since(start))
	}

	// 若 desktop.port 仍指向旧端口上的他人实例（instance_id 不匹配），必须严格拒绝并超时。
	if err := os.WriteFile(filepath.Join(dir, "desktop.port"), []byte(strconv.Itoa(oldPort)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := waitDesktopReadyWithTimeout(dir, oldPort, "v2.2.30", proc, 600*time.Millisecond); err == nil {
		t.Fatal("旧端口上的他人同版本实例 instance_id 不匹配，却被误判就绪")
	}
}

func TestTerminateDesktopProcessReapsTimedOutChild(t *testing.T) {
	// 启动一个真实驻留的阻塞子进程（不依赖外部网络），验证超时后 terminateDesktopProcess 彻底结束它，不遗留幽灵进程。
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(sys, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoLogo", "-NoProfile", "-Command", "Start-Sleep -Seconds 30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		if processStart(pid) != 0 {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	if processStart(pid) == 0 {
		t.Fatal("测试子进程未成功存活")
	}
	// 用不存在端口触发短超时，再执行回收，验证进程被彻底终止。
	if err := waitDesktopReadyWithTimeout(t.TempDir(), 1, "v2.2.30", cmd.Process, 350*time.Millisecond); err == nil {
		t.Fatal("未监听实例不应被判就绪")
	}
	terminateDesktopProcess(cmd.Process)
	if processStart(pid) != 0 {
		t.Fatalf("超时回收后子进程 %d 仍存活，存在幽灵实例泄漏", pid)
	}
}

func TestDesktopRollbackWaitsBeyond300msLockContention(t *testing.T) {
	if desktopRollbackLockWait < 3*time.Second {
		t.Fatalf("回滚抢锁等待时间过短（%v），至少需 3 秒以上", desktopRollbackLockWait)
	}
	dir := t.TempDir()
	backup := filepath.Join(dir, "desktop-updates", "backup-lockwait")
	if err := os.MkdirAll(backup, 0700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(backup, "previous.exe")
	target := filepath.Join(dir, "target.exe")
	if err := os.WriteFile(helper, []byte("old-exe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("new-exe"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "nexus_v2.db")
	snap := filepath.Join(backup, "nexus_v2.db")
	ctx := t.Context()
	store, err := db.Open(ctx, path, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.ExecContext(ctx, "CREATE TABLE rollback_fixture(value TEXT); INSERT INTO rollback_fixture VALUES ('before')")
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	_, err = store.SQL.ExecContext(ctx, "VACUUM INTO ?", snap)
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	_, err = store.SQL.ExecContext(ctx, "INSERT INTO goose_db_version(version_id,is_applied) VALUES (9002,1); UPDATE rollback_fixture SET value='after'")
	store.Close()
	if err != nil {
		t.Fatal(err)
	}

	// 模拟并发进程短暂占锁 600ms（明显超过旧版 300ms 限制）后释放，验证回滚耐心抢锁并完成恢复。
	release := holdDesktopLock(t, dir)
	go func() {
		time.Sleep(600 * time.Millisecond)
		release()
	}()
	if err := restorePreviousDesktop(target, helper, dir); err != nil {
		t.Fatalf("短暂占锁 600ms 释放后未能完成回滚：%v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "old-exe" {
		t.Fatalf("程序未成功回滚为旧版：%q %v", got, err)
	}
}

func TestValidateDesktopUpdatePathsHandlesJunctionAndShortPath(t *testing.T) {
	base := t.TempDir()
	realData := filepath.Join(base, "Long Directory Name Data")
	backupDir := filepath.Join(realData, "desktop-updates", "backup-123")
	realAppDir := filepath.Join(base, "Long Application Folder")
	if err := os.MkdirAll(backupDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(realAppDir, 0700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(backupDir, "previous.exe")
	target := filepath.Join(realAppDir, "colab-nexus.exe")
	stage := filepath.Join(realAppDir, ".colab-fleet-stage.new")
	for _, f := range []string{helper, target, stage} {
		if err := os.WriteFile(f, []byte("bin"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	wantDigest := strings.Repeat("a", 64)

	// 1. 使用 Windows 目录联接（Junction，普通用户无需提权）分别映射数据目录与应用目录，验证跨联接形态比对通过。
	dataJunction := filepath.Join(base, "data-link")
	appJunction := filepath.Join(base, "app-link")
	if out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", dataJunction, realData).CombinedOutput(); err != nil {
		t.Fatalf("创建数据目录联接失败：%v %s", err, string(out))
	}
	if out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", appJunction, realAppDir).CombinedOutput(); err != nil {
		t.Fatalf("创建程序目录联接失败：%v %s", err, string(out))
	}
	normHelper, normData, normTarget, normStage, trusted, err := validateDesktopUpdatePaths(
		helper,
		dataJunction,
		filepath.Join(appJunction, "colab-nexus.exe"),
		stage,
		wantDigest,
	)
	if err != nil || !trusted {
		t.Fatalf("目录联接场景下路径归属校验误拒：trusted=%v err=%v", trusted, err)
	}
	if !strings.EqualFold(filepath.Dir(normTarget), filepath.Dir(normStage)) ||
		!strings.EqualFold(filepath.Dir(filepath.Dir(filepath.Dir(normHelper))), normData) {
		t.Fatalf("规范化后路径归属不一致：helper=%q data=%q target=%q stage=%q", normHelper, normData, normTarget, normStage)
	}

	// 2. 若当前文件系统启用了 8.3 短路径名，进一步验证短路径与长路径交叉比对。
	if src, convErr := windows.UTF16PtrFromString(realData); convErr == nil {
		buf := make([]uint16, 512)
		if n, sErr := windows.GetShortPathName(src, &buf[0], uint32(len(buf))); sErr == nil && n > 0 && int(n) < len(buf) {
			shortData := windows.UTF16ToString(buf[:n])
			if _, _, _, _, ok, vErr := validateDesktopUpdatePaths(helper, shortData, target, stage, wantDigest); vErr != nil || !ok {
				t.Fatalf("8.3 短路径 %q 与长路径 helper %q 比对失败：%v", shortData, helper, vErr)
			}
		}
	}

	// 3. 越权/伪造路径仍必须被严格拒绝，且 cleanupTrustedDesktopStage 绝不删除目录外或非暂存命名的文件。
	outside := filepath.Join(base, "keep-me.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, trusted, err := validateDesktopUpdatePaths(helper, realData, target, outside, wantDigest); err == nil || !trusted {
		t.Fatalf("外部暂存路径应被拒绝且识别可信助手：trusted=%v err=%v", trusted, err)
	}
	cleanupTrustedDesktopStage(target, outside)
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("cleanupTrustedDesktopStage 误删了非暂存外部文件：%v", err)
	}
	// 合法暂存文件在失败收口时应被清理。
	cleanupTrustedDesktopStage(filepath.Join(appJunction, "colab-nexus.exe"), stage)
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("cleanupTrustedDesktopStage 未清理跨联接的合法暂存文件：%v", err)
	}
}
