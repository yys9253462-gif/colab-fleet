package training

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// writeAgedFile 写入文件并把修改时间回拨 age，模拟崩溃残留或刚写入的暂存文件。
func writeAgedFile(t *testing.T, path string, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// TestP1T01CleanupSkipsWhenInventoryFails 验证任务清单查询、扫描任一步出错时整体跳过启动清理，不按孤儿删除 source.wav。
func TestP1T01CleanupSkipsWhenInventoryFails(t *testing.T) {
	cases := map[string]func(t *testing.T) *sql.DB{
		"查询失败": func(t *testing.T) *sql.DB {
			broken, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "closed.db"))
			if err != nil {
				t.Fatal(err)
			}
			_ = broken.Close()
			return broken
		},
		"扫描失败": func(t *testing.T) *sql.DB {
			bad, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "bad.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = bad.Close() })
			for _, stmt := range []string{
				`CREATE TABLE training_jobs (id TEXT, status TEXT, owner_id TEXT, owner_heartbeat_at TEXT, finished_at TEXT)`,
				`INSERT INTO training_jobs VALUES (NULL, 'preparing', '', '', '')`,
			} {
				if _, err := bad.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			return bad
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			svc, _, store, dir := setupV27TrainingFixture(t, newV27NodeStub())
			orig := store.ReadSQL
			store.ReadSQL = mk(t)
			t.Cleanup(func() { store.ReadSQL = orig })
			src := filepath.Join(dir, "training", "train-0123456789ab", "source.wav")
			writeAgedFile(t, src, time.Hour)
			svc.cleanupOrphanArtifacts(t.Context())
			if !fileExists(src) {
				t.Fatalf("任务清单读取失败（%s）时仍删除了 source.wav", name)
			}
		})
	}
}

// TestP1T01CleanupKeepsFreshUnregisteredFiles 验证刚写入、尚未登记任务的 source.wav 与试听残片在宽限期内不被删，旧残留照常清理。
func TestP1T01CleanupKeepsFreshUnregisteredFiles(t *testing.T) {
	svc, _, _, dir := setupV27TrainingFixture(t, newV27NodeStub())
	freshSrc := filepath.Join(dir, "training", "train-aaaaaaaaaaaa", "source.wav")
	freshPart := filepath.Join(dir, "training", "train-aaaaaaaaaaaa", ".sample-x.part")
	oldSrc := filepath.Join(dir, "training", "train-bbbbbbbbbbbb", "source.wav")
	writeAgedFile(t, freshSrc, time.Second)
	writeAgedFile(t, freshPart, time.Second)
	writeAgedFile(t, oldSrc, time.Hour)
	svc.cleanupOrphanArtifacts(t.Context())
	if !fileExists(freshSrc) {
		t.Fatal("刚写入尚未登记任务的 source.wav 被当作孤儿删除")
	}
	if !fileExists(freshPart) {
		t.Fatal("刚写入的试听临时文件被当作孤儿删除")
	}
	if fileExists(oldSrc) {
		t.Fatal("超过宽限期的遗留 source.wav 应被清理")
	}
}
