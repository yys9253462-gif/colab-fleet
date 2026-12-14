package pool

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestLegacyStopMigrationKeepsUnassignedChargeWithActiveNode(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "legacy.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider, err := goose.NewProvider(goose.DialectSQLite3, store.SQL,
		os.DirFS(filepath.Join("..", "..", "infra", "db", "migrations")), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 30); err != nil {
		t.Fatal(err)
	}
	// 旧卡 A 于 01:00 停机，03:00 才改备注。02:00 的账号流水只能抵扣 B 的消耗。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
        (id, name, account_id, gpu_type, cu_per_hour, status, verified_stopped, last_heartbeat_at, created_at, updated_at)
        VALUES ('a', '旧卡', 'acc', 'T4', 10, 'stopped', 1, '2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z', '2026-12-10T03:00:00Z'),
               ('b', '新卡', 'acc', 'T4', 10, 'running', 0, '2026-12-10T01:30:00Z', '2026-12-10T01:30:00Z', '2026-12-10T01:30:00Z'),
               ('c', '同秒停机', 'other', 'T4', 10, 'stopped', 1, '2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z', '2026-12-10T03:00:00Z');
        INSERT INTO audit_logs(id, resource, action, status, created_at)
        VALUES ('stop', 'a', 'pool.node_stopped', 'ok', '2026-12-10T01:00:00Z'),
               ('same', 'c', 'pool.node_stopped', 'ok', '2026-12-10T02:00:00.250Z');
        INSERT INTO ledger_records(id, account_id, gpu_type, cu_consumed, note, created_at)
        VALUES ('sync', 'acc', 'T4', 10, ?, '2026-12-10T02:00:00Z'),
               ('split', 'other', 'T4', 10, ?, '2026-12-10T02:00:00Z')`, LiveBalanceSyncLedgerNotePrefix, LiveBalanceSyncLedgerNotePrefix); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	plan, err := ComputeStopSettlement(ctx, tx, "acc", "b", "live", 10, "2026-12-10T01:30:00Z",
		time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if plan.AlreadySyncedCU != 10 || plan.SettledCU != 15 {
		t.Fatalf("B 应抵扣 10 CU、补记 15 CU，实际抵扣 %g CU、补记 %g CU", plan.AlreadySyncedCU, plan.SettledCU)
	}
	// C 的停机审计晚于同秒的整秒流水，不能因小数点与 Z 的文本顺序被排除。
	plan, err = ComputeStopSettlement(ctx, tx, "other", "d", "live", 10, "2026-12-10T01:30:00Z",
		time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC))
	if err != nil || plan.AlreadySyncedCU != 5 {
		t.Fatalf("同秒停机的 C 与 D 应各抵扣 5 CU，实际抵扣 %g CU，错误 %v", plan.AlreadySyncedCU, err)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_records WHERE node_id IS NULL AND cu_consumed=10 AND id='sync'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("历史同步流水被改写，匹配 %d 笔，错误 %v", count, err)
	}
}
