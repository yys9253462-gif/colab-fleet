package db

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// TestSwarm20261224Migration0049HistoricalExpiryConfirmedEvidenceOnly 验证：
// 1. 升级路径（47 -> 48 -> 49 与 48 -> 49）下，仅对具备可信证据的历史批次确认 expiry_confirmed=1：
//   - 具备同账号、同 UTC 秒成功 account.batch_add 审计日志的非系统盲写批次；
//   - 批次编号显式记录在 accounts.last_cu_official_snapshot.manual_batch_ids 中的非系统盲写批次。
//
// 2. 官方自动同步批、同秒伴生的「初始余额结转批次」、建号默认「账号初始余额批次」、失败审计、空到期日与未知来源历史批均必须保持 expiry_confirmed=0（待核实）。
func TestSwarm20261224Migration0049HistoricalExpiryConfirmedEvidenceOnly(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "mig0049.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer st.Close()

	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}

	seedFixtures := func(t *testing.T, withColumn bool) {
		t.Helper()
		for _, q := range []string{`DELETE FROM audit_logs`, `DELETE FROM cu_batches`, `DELETE FROM accounts`} {
			if _, err := st.SQL.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, last_cu_official_snapshot, created_at, updated_at) VALUES
			('acc-hist', '历史号', 'hist@example.invalid', 'pro', 'compute', 'active', 200, 200, '{"current_balance":100,"observed_stop_ids":[],"manual_batch_delta_cu":25,"manual_batch_ids":["b-manual-snap"],"manual_batch_amounts":{"b-manual-snap":25},"other_ids":["b-cross-array-trap"]}', '2026-10-01T00:00:00Z', '2026-10-01T00:00:00Z')`,
		); err != nil {
			t.Fatal(err)
		}
		// 注意：b-manual-audit 与 b-carryover-same-sec 刻意使用完全相同的 granted_at，验证同秒结转批不会被误确认；
		// b-cross-array-trap 仅出现在 manual_batch_ids 之后的其他 JSON 数组中，验证不会跨 ] 误匹配。
		if withColumn {
			_, err = st.SQL.ExecContext(ctx, `
				INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
				('b-manual-audit',      'acc-hist', 30, 30, '2026-11-10T08:30:15Z', '2026-12-10T08:30:15Z', '三月活动充值', 0),
				('b-carryover-same-sec','acc-hist', 80, 80, '2026-11-10T08:30:15Z', '2027-02-08T08:30:15Z', '初始余额结转批次', 0),
				('b-manual-snap',       'acc-hist', 25, 25, '2026-11-12T09:00:00Z', '2026-12-12T09:00:00Z', '迁移导入手工批', 0),
				('b-cross-array-trap',  'acc-hist', 18, 18, '2026-11-13T09:00:00Z', '2026-12-13T09:00:00Z', '跨数组干扰批次', 0),
				('b-official-first',    'acc-hist', 100,100,'2026-10-01T00:00:00Z', '2026-12-30T00:00:00Z', '谷歌官方首次同步余额', 0),
				('b-official-inc',      'acc-hist', 50, 50, '2026-10-15T00:00:00Z', '2027-01-13T00:00:00Z', '谷歌官方余额增额同步', 0),
				('b-official-restore',  'acc-hist', 10, 10, '2026-10-20T00:00:00Z', '2027-01-18T00:00:00Z', '谷歌官方余额回补同步', 0),
				('b-create-init',       'acc-hist', 40, 40, '2026-10-01T00:00:00Z', '2026-12-30T00:00:00Z', '账号初始余额批次', 0),
				('b-unknown',           'acc-hist', 60, 60, '2026-11-01T00:00:00Z', '2026-12-01T00:00:00Z', '历史未知来源批', 0),
				('b-failed-audit',      'acc-hist', 15, 15, '2026-11-15T12:00:00Z', '2026-12-15T12:00:00Z', '失败审计批次', 0),
				('b-empty-expiry',      'acc-hist', 12, 12, '2026-11-16T12:00:00Z', '',                     '空截止日批次', 0)`)
		} else {
			_, err = st.SQL.ExecContext(ctx, `
				INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note) VALUES
				('b-manual-audit',      'acc-hist', 30, 30, '2026-11-10T08:30:15Z', '2026-12-10T08:30:15Z', '三月活动充值'),
				('b-carryover-same-sec','acc-hist', 80, 80, '2026-11-10T08:30:15Z', '2027-02-08T08:30:15Z', '初始余额结转批次'),
				('b-manual-snap',       'acc-hist', 25, 25, '2026-11-12T09:00:00Z', '2026-12-12T09:00:00Z', '迁移导入手工批'),
				('b-cross-array-trap',  'acc-hist', 18, 18, '2026-11-13T09:00:00Z', '2026-12-13T09:00:00Z', '跨数组干扰批次'),
				('b-official-first',    'acc-hist', 100,100,'2026-10-01T00:00:00Z', '2026-12-30T00:00:00Z', '谷歌官方首次同步余额'),
				('b-official-inc',      'acc-hist', 50, 50, '2026-10-15T00:00:00Z', '2027-01-13T00:00:00Z', '谷歌官方余额增额同步'),
				('b-official-restore',  'acc-hist', 10, 10, '2026-10-20T00:00:00Z', '2027-01-18T00:00:00Z', '谷歌官方余额回补同步'),
				('b-create-init',       'acc-hist', 40, 40, '2026-10-01T00:00:00Z', '2026-12-30T00:00:00Z', '账号初始余额批次'),
				('b-unknown',           'acc-hist', 60, 60, '2026-11-01T00:00:00Z', '2026-12-01T00:00:00Z', '历史未知来源批'),
				('b-failed-audit',      'acc-hist', 15, 15, '2026-11-15T12:00:00Z', '2026-12-15T12:00:00Z', '失败审计批次'),
				('b-empty-expiry',      'acc-hist', 12, 12, '2026-11-16T12:00:00Z', '',                     '空截止日批次')`)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at) VALUES
			('aud-ok-add',     'admin', 'account.batch_add', 'acc-hist', 'ok',    '为账号追加 30.0000 计算单元批次（有效期 30 天）', '{}', '2026-11-10T08:30:15.123456789Z'),
			('aud-fail-add',   'admin', 'account.batch_add', 'acc-hist', 'error', '追加失败', '{}', '2026-11-15T12:00:00.000000000Z'),
			('aud-empty-exp',  'admin', 'account.batch_add', 'acc-hist', 'ok',    '空到期日异常记录', '{}', '2026-11-16T12:00:00.000000000Z')`,
		); err != nil {
			t.Fatal(err)
		}
	}

	want := map[string]int{
		"b-manual-audit":       1,
		"b-manual-snap":        1,
		"b-cross-array-trap":   0,
		"b-carryover-same-sec": 0,
		"b-official-first":     0,
		"b-official-inc":       0,
		"b-official-restore":   0,
		"b-create-init":        0,
		"b-unknown":            0,
		"b-failed-audit":       0,
		"b-empty-expiry":       0,
	}

	verify := func(t *testing.T) {
		t.Helper()
		for id, expected := range want {
			var got int
			if err := st.SQL.QueryRowContext(ctx, `SELECT expiry_confirmed FROM cu_batches WHERE id = ?`, id).Scan(&got); err != nil {
				t.Fatalf("查询批次 %s 失败: %v", id, err)
			}
			if got != expected {
				t.Errorf("批次 %s: expiry_confirmed=%d，期望 %d", id, got, expected)
			}
		}
	}

	t.Run("从0047直升含0048与0049", func(t *testing.T) {
		if _, err := p.DownTo(ctx, 47); err != nil {
			t.Fatalf("回退至 47 失败: %v", err)
		}
		seedFixtures(t, false)
		if _, err := p.Up(ctx); err != nil {
			t.Fatalf("从 47 升级失败: %v", err)
		}
		verify(t)
	})

	t.Run("从已跑完0048的老库升至0049可补确认且Down与重升幂等", func(t *testing.T) {
		if _, err := p.DownTo(ctx, 48); err != nil {
			t.Fatalf("回退至 48 失败: %v", err)
		}
		seedFixtures(t, true)
		if _, err := p.Up(ctx); err != nil {
			t.Fatalf("从 48 升至 49 失败: %v", err)
		}
		verify(t)
		if _, err := p.DownTo(ctx, 48); err != nil {
			t.Fatalf("0049 Down 失败: %v", err)
		}
		if _, err := p.Up(ctx); err != nil {
			t.Fatalf("0049 重复 Up 失败: %v", err)
		}
		verify(t)
	})
}
