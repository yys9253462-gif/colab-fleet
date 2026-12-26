// 本文件验证 BUG-04：一代迁移器统一启用 query_only(ON) 并在干净停服 WAL 库上自动启用 immutable=1，
// 实现零 -wal/-shm 落盘污染与只读备份目录兼容，同时在活跃 WAL 场景仍准确读取未合并最新提交。
package migratev1

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestS84Bug04MigratorReadOnlyImmutableAndActiveWAL(t *testing.T) {
	ctx := context.Background()
	v1Dir := t.TempDir()
	v1DBPath := filepath.Join(v1Dir, "nexus.db")

	// 1. 构建处于 WAL 模式的干净停服一代源库，并确保关闭后磁盘无 -wal/-shm 残留。
	v1Store, err := db.Open(ctx, v1DBPath, "")
	if err != nil {
		t.Fatalf("初始化一代测试库失败: %v", err)
	}
	now := core.UTCNowISO()
	if _, err := v1Store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('s84_clean', '"stopped"', ?)`, now,
	); err != nil {
		_ = v1Store.Close()
		t.Fatal(err)
	}
	if err := v1Store.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(v1DBPath + "-wal")
	_ = os.Remove(v1DBPath + "-shm")

	if !db.CanOpenSQLiteReadOnlyImmutable(v1DBPath) {
		t.Fatal("干净停服 WAL 库应满足 CanOpenSQLiteReadOnlyImmutable=true")
	}

	// 2. 在类 Unix 非 root 环境下将源目录置为 0555 只读目录、源库置为 0444 只读文件，验证 immutable=1 可无损完成迁移演练。
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(v1DBPath, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(v1Dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(v1Dir, 0o700)
			_ = os.Chmod(v1DBPath, 0o600)
		})
	}

	dryRep, err := Run(ctx, nil, nil, Options{
		SourceDataDir: v1Dir,
		DryRun:        true,
	})
	if err != nil || !dryRep.IntegrityOK {
		t.Fatalf("干净停服 WAL 一代库只读演练失败: rep=%+v err=%v", dryRep, err)
	}
	if dryRep.RowsMigrated < 1 {
		t.Fatalf("预期至少读取到 1 条系统配置记录，实际 %d", dryRep.RowsMigrated)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, statErr := os.Lstat(v1DBPath + suffix); !os.IsNotExist(statErr) {
			t.Fatalf("BUG-04 违约：对干净停服 WAL 一代库执行迁移演练后在源目录新建残留了 %s", v1DBPath+suffix)
		}
	}

	// 恢复可写权限后构造阳性对照：活跃 WAL 库中尚未检查点合并的新记录必须被正常读出。
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		_ = os.Chmod(v1Dir, 0o700)
		_ = os.Chmod(v1DBPath, 0o600)
	}
	liveV1, err := db.Open(ctx, v1DBPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer liveV1.Close()
	if _, err := liveV1.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('s84_live_wal', '"uncheckpointed"', ?)`, now,
	); err != nil {
		t.Fatal(err)
	}
	if db.CanOpenSQLiteReadOnlyImmutable(v1DBPath) {
		t.Fatal("活跃 WAL 写入态不应被误判为可 immutable=1 打开")
	}

	v2Store, err := db.Open(ctx, filepath.Join(t.TempDir(), "v2.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer v2Store.Close()
	v2Vault := core.NewVaultWithSecret(t.TempDir(), "FAKE-S84-V2-SECRET-TEST-ONLY")
	liveRep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
	if err != nil || !liveRep.IntegrityOK {
		t.Fatalf("活跃 WAL 一代库正式迁移失败: rep=%+v err=%v", liveRep, err)
	}
	var got string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key='s84_live_wal'`).Scan(&got); err != nil || got != `"uncheckpointed"` {
		t.Fatalf("活跃 WAL 中未检查点的新提交记录未迁入二代库: got=%q err=%v", got, err)
	}
}
