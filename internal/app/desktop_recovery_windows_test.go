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
