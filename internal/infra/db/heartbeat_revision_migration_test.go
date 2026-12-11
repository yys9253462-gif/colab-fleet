package db

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestHeartbeatRevisionMigrationPreservesNodeState(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heartbeat-upgrade.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	dialect := goose.DialectSQLite3
	if store.Dialect == DialectPostgres {
		dialect = goose.DialectPostgres
	}
	provider, err := goose.NewProvider(dialect, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 22); err != nil {
		t.Fatal(err)
	}
	const stamp = "2026-12-01T08:00:00Z"
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
		id,name,source_type,gpu_type,mode,status,keep_alive_count,colab_presence_revision,
		vram_total_gb,vram_used_gb,gpu_util_percent,vram_used_observed,gpu_util_observed,
		last_heartbeat_at,created_at,updated_at)
		VALUES ('legacy-node','旧节点','colab','T4','live','running',7,13,16,6.5,0,TRUE,TRUE,?,?,?)`,
		stamp, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	checkLegacy := func() {
		t.Helper()
		var count, presence int64
		var used, util float64
		var observed bool
		var last string
		if err := store.Reader().QueryRowContext(ctx, `SELECT keep_alive_count,colab_presence_revision,
			vram_used_gb,gpu_util_percent,gpu_util_observed,last_heartbeat_at FROM pool_nodes WHERE id='legacy-node'`).
			Scan(&count, &presence, &used, &util, &observed, &last); err != nil {
			t.Fatal(err)
		}
		if count != 7 || presence != 13 || used != 6.5 || util != 0 || !observed || last != stamp {
			t.Fatal("迁移改变了旧节点的计数、时间或已有 GPU 观测")
		}
	}
	for i := range 2 {
		if _, err := provider.UpTo(ctx, 23); err != nil {
			t.Fatal(err)
		}
		checkLegacy()
		var issued, sampled, result int64
		var temperature sql.NullFloat64
		var failedAt sql.NullString
		if err := store.Reader().QueryRowContext(ctx, `SELECT heartbeat_revision,heartbeat_sample_revision,
			heartbeat_result_revision,gpu_temperature_c,heartbeat_failed_at FROM pool_nodes WHERE id='legacy-node'`).
			Scan(&issued, &sampled, &result, &temperature, &failedAt); err != nil {
			t.Fatal(err)
		}
		if issued != 0 || sampled != 0 || result != 0 || temperature.Valid || failedAt.Valid {
			t.Fatal("历史节点不应得到虚构的温度、失败记录或采样序号")
		}
		if i == 0 {
			if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET heartbeat_revision=2, heartbeat_sample_revision=1,
				heartbeat_result_revision=2, gpu_temperature_c=38, heartbeat_failed_at=? WHERE id='legacy-node'`, stamp); err != nil {
				t.Fatal(err)
			}
			if _, err := provider.DownTo(ctx, 22); err != nil {
				t.Fatal(err)
			}
			checkLegacy()
		}
	}
}
