package db

import (
	"context"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestPostgresLiveMigrations0048To0051AndQueries 在设置 COLAB_TEST_POSTGRES_URL 时连接真实外部关系库，
// 验证 0048->0049->0050->0051 连续升级、0049 对抗防跨数组守卫、0050/0051 新表查询与回退重升幂等。
func TestPostgresLiveMigrations0048To0051AndQueries(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("COLAB_TEST_POSTGRES_URL"))
	if dsn == "" {
		t.Skip("未设置 COLAB_TEST_POSTGRES_URL，跳过真实外部关系库联机迁移验证")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 先以跳过迁移方式打开，并清空测试库的 public 模式保证从零开始。
	store, err := OpenPostgresWithOptions(ctx, dsn, PostgresPoolOptions{SkipMigrate: true})
	if err != nil {
		t.Fatalf("连接测试用外部关系库失败：%v", err)
	}
	defer store.Close()

	if _, err := store.SQL.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("重置测试库模式失败：%v", err)
	}

	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatalf("读取内嵌迁移目录失败：%v", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatalf("构造迁移提供器失败：%v", err)
	}

	// 1. 升至 0048，写入带对抗夹具的历史数据
	if _, err := provider.UpTo(ctx, 48); err != nil {
		t.Fatalf("真实外部关系库升至 0048 失败：%v", err)
	}
	snap := `{"balance":100,"manual_batch_delta_cu":20,"manual_batch_ids":["b-snap"],"other_ids":["b-cross-array-trap"]}`
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO accounts
		(id, alias, email, tier, role, status, cu_balance, cu_total_granted, last_cu_official_snapshot, created_at, updated_at)
		VALUES ('acc-pg', '外部库测试号', 'pg@example.invalid', 'pro', 'compute', 'active', 120, 120, ?, '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z')`, snap); err != nil {
		t.Fatalf("插入测试账号失败：%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO cu_batches
		(id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
		('b-audit',            'acc-pg', 30, 30, '2026-11-10T08:30:15.500000000Z', '2026-12-10T08:30:15Z', '人工补录', 0),
		('b-snap',             'acc-pg', 20, 20, '2026-11-12T00:00:00Z',           '2026-12-12T00:00:00Z', '历史手工批次', 0),
		('b-cross-array-trap', 'acc-pg', 25, 25, '2026-11-12T01:00:00Z',           '2026-12-12T01:00:00Z', '跨数组陷阱批', 0),
		('b-official',         'acc-pg', 50, 50, '2026-11-10T08:30:15.500000000Z', '2027-02-10T08:30:15Z', '谷歌官方首次同步余额', 0),
		('b-unknown',          'acc-pg', 15, 15, '2026-11-14T00:00:00Z',           '2026-12-14T00:00:00Z', '旧版未知来源', 0)`); err != nil {
		t.Fatalf("插入测试批次失败：%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO audit_logs
		(id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES ('aud-pg-1', 'admin', 'account.batch_add', 'acc-pg', 'ok', '追加', '{}', '2026-11-10T08:30:15.123456789Z')`); err != nil {
		t.Fatalf("插入测试审计记录失败：%v", err)
	}

	// 2. 逐级升 49 -> 50 -> 51 -> 52 -> 53
	for _, v := range []int64{49, 50, 51, 52, 53} {
		if _, err := provider.UpTo(ctx, v); err != nil {
			t.Fatalf("真实外部关系库升至 %04d 失败：%v", v, err)
		}
	}

	// 2.1 验证 BUG-01：强类型 PostgreSQL 执行 core.AccountBalanceReportedSQL 不抛类型错误
	var reportedCount int
	if err := store.SQL.QueryRowContext(ctx,
		"SELECT COUNT(1) FROM accounts WHERE "+core.AccountBalanceReportedSQL,
	).Scan(&reportedCount); err != nil || reportedCount != 1 {
		t.Fatalf("真实外部关系库执行 AccountBalanceReportedSQL 失败：count=%d err=%v", reportedCount, err)
	}

	// 3. 校验 0049 在真实 PostgreSQL 下的精确回填与跨数组陷阱拦截
	wantConfirmed := map[string]int{
		"b-audit":            1,
		"b-snap":             1,
		"b-cross-array-trap": 0,
		"b-official":         0,
		"b-unknown":          0,
	}
	for id, want := range wantConfirmed {
		var got int
		if err := store.SQL.QueryRowContext(ctx, `SELECT expiry_confirmed FROM cu_batches WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("读取批次 %s 确认标记失败：%v", id, err)
		}
		if got != want {
			t.Fatalf("真实外部关系库批次 %s expiry_confirmed=%d，期望 %d", id, got, want)
		}
	}

	// 4. 校验 0050 写入、冲突更新、FOR UPDATE 与显式整数读取
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开启外部关系库事务失败：%v", err)
	}
	var email string
	if err := tx.QueryRowContext(ctx, `SELECT email FROM accounts WHERE id = ? FOR UPDATE`, "acc-pg").Scan(&email); err != nil {
		_ = tx.Rollback()
		t.Fatalf("外部关系库行锁查询失败：%v", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
		(account_id, endpoint, runtime_id, owner_hash, released, pending_create, updated_at)
		VALUES (?, ?, ?, ?, 0, 1, ?)
		ON CONFLICT(account_id, endpoint) DO UPDATE SET updated_at = excluded.updated_at`,
		"acc-pg", "nexus-pg-1", "nexus-pg-1", "hash-pg", nowISO); err != nil {
		_ = tx.Rollback()
		t.Fatalf("写入 0050 公开运行时映射失败：%v", err)
	}
	var alreadyPending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM colab_public_runtime_links WHERE account_id=? AND pending_create=1 AND runtime_id<>?)`,
		"acc-pg", "nexus-pg-2").Scan(&alreadyPending); err != nil || !alreadyPending {
		_ = tx.Rollback()
		t.Fatalf("外部关系库 EXISTS 校验失败：alreadyPending=%v err=%v", alreadyPending, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交 0050 事务失败：%v", err)
	}
	var rtID, ownerHash string
	var releasedInt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT l.runtime_id, l.owner_hash, l.released, a.email
		FROM colab_public_runtime_links l JOIN accounts a ON a.id = l.account_id
		WHERE l.account_id = ? AND l.endpoint = ?`, "acc-pg", "nexus-pg-1").Scan(&rtID, &ownerHash, &releasedInt, &email); err != nil || rtID != "nexus-pg-1" || releasedInt != 0 {
		t.Fatalf("回读 0050 记录失败：rtID=%s releasedInt=%d err=%v", rtID, releasedInt, err)
	}

	// 5. 校验 0051 写入、冲突更新、终态裁剪与非终态保护
	oldTS := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	for _, row := range [][3]string{
		{"pg-old-done", "completed", oldTS},
		{"pg-old-uncertain", "uncertain", oldTS},
		{"pg-new-done", "completed", nowISO},
	} {
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO gateway_image_job_receipts
			(id, key_id, model, mode, status, node_id, delivery, cached, error_code, created_at, updated_at)
			VALUES (?, 'k-pg', 'flux', 'live', ?, '', 'file_url', 0, '', ?, ?)
			ON CONFLICT(id) DO UPDATE SET status=excluded.status, updated_at=excluded.updated_at`,
			row[0], row[1], row[2], row[2]); err != nil {
			t.Fatalf("写入 0051 回执 %s 失败：%v", row[0], err)
		}
	}
	cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := store.SQL.ExecContext(ctx, `DELETE FROM gateway_image_job_receipts
		WHERE status IN ('completed', 'failed', 'cancelled') AND updated_at < ?`, cutoff); err != nil {
		t.Fatalf("外部关系库按时间裁剪终态回执失败：%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `DELETE FROM gateway_image_job_receipts
		WHERE status IN ('completed', 'failed', 'cancelled')
		  AND id NOT IN (
			  SELECT id FROM gateway_image_job_receipts
			  WHERE status IN ('completed', 'failed', 'cancelled')
			  ORDER BY updated_at DESC, id DESC
			  LIMIT ?
		  )`, 1); err != nil {
		t.Fatalf("外部关系库按数量裁剪终态回执失败：%v", err)
	}
	var cnt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM gateway_image_job_receipts`).Scan(&cnt); err != nil || cnt != 2 {
		t.Fatalf("外部关系库裁剪后期望剩 2 条（pg-old-uncertain 与 pg-new-done），实际 %d，err=%v", cnt, err)
	}

	// 6. 验证真实外部关系库回退 53 -> 48 再重升至 53（幂等无损）
	if _, err := provider.DownTo(ctx, 48); err != nil {
		t.Fatalf("真实外部关系库回退至 48 失败：%v", err)
	}
	ver, err := provider.GetDBVersion(ctx)
	if err != nil || ver != 48 {
		t.Fatalf("回退后版本号异常：ver=%d err=%v", ver, err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("回退后重升至 53 失败：%v", err)
	}
	ver, err = provider.GetDBVersion(ctx)
	if err != nil || ver != 53 {
		t.Fatalf("重升后版本号异常：ver=%d err=%v", ver, err)
	}
	var statusList []*goose.MigrationResult
	if statusList, err = provider.Up(ctx); err != nil || len(statusList) != 0 {
		t.Fatalf("二次重复升级应为幂等零操作：len=%d err=%v", len(statusList), err)
	}
}
