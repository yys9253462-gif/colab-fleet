package accounts

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

type countingBatchTx struct {
	*sql.Tx
	queries int
}

func (tx *countingBatchTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	tx.queries++
	return tx.Tx.QueryContext(ctx, query, args...)
}

func TestCUDebitOrderAndReads(t *testing.T) {
	for _, path := range []string{"账号", "停机"} {
		t.Run(path, func(t *testing.T) {
			f := newSecondSettlementFixture(t)
			// 07:00-08:00 晚于 13:00Z。还需归零恰好到期的批次。
			_, err := f.SQL.Exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed) VALUES
				('late','acc',2,2,'2026-11-01T00:00:00Z','2026-12-01T07:00:00-08:00',1),
				('early','acc',3,3,'2026-11-01T00:00:00Z','2026-12-01T13:00:00Z',1),
				('expired','acc',1,1,'2026-11-01T00:00:00Z','2026-12-01 12:00:00',1)`)
			if err != nil {
				t.Fatal(err)
			}
			wantOrder := []string{"expired", "early", "late"}
			_, _, items, _, err := inspectAccountCUFromBatchesReadOnly(t.Context(), f.Reader(), "acc", 0, f.base)
			if err != nil || len(items) != 3 {
				t.Fatalf("查询批次失败 %v，%v", items, err)
			}
			for i, item := range items {
				if item.ID != wantOrder[i] {
					t.Errorf("第 %d 个展示批次为 %s，期望 %s", i, item.ID, wantOrder[i])
				}
			}
			f.transaction(func(ctx context.Context, tx *sql.Tx) error {
				if path == "停机" {
					return pool.DeductAccountCUBatchesInTx(ctx, tx, "acc", 1.0001, formatISOUTC(f.base))
				}
				counter := &countingBatchTx{Tx: tx}
				_, err := deductCUFIFOExec(ctx, counter, "acc", 1.0001, f.base)
				t.Logf("一次账号扣款查询批次 %d 次", counter.queries)
				if counter.queries != 1 {
					t.Errorf("每次扣款应只读取一次批次，实际 %d 次", counter.queries)
				}
				return err
			})
			var early, late, expired, balance float64
			if err := f.Reader().QueryRow(`SELECT cu_balance,
				(SELECT remaining_cu FROM cu_batches WHERE id='early'),
				(SELECT remaining_cu FROM cu_batches WHERE id='late'),
				(SELECT remaining_cu FROM cu_batches WHERE id='expired') FROM accounts WHERE id='acc'`).Scan(&balance, &early, &late, &expired); err != nil {
				t.Fatal(err)
			}
			if balance != 3.9999 || early != 1.9999 || late != 2 || expired != 0 {
				t.Fatalf("余额 %.4f，先到期 %.4f，后到期 %.4f，已到期 %.4f", balance, early, late, expired)
			}
		})
	}
}

func TestCUReconcileMinimumUnitAndRetry(t *testing.T) {
	f := newSecondSettlementFixture(t)
	f.observe(0, 0.0001)
	for i, want := range []float64{0, 0, 0.0001, 0.0001} {
		f.observe(time.Duration(i+1)*time.Minute, want)
		var balance, batches float64
		var count, ledger int
		if err := f.Reader().QueryRow(`SELECT cu_balance, (SELECT SUM(remaining_cu) FROM cu_batches),
			(SELECT COUNT(*) FROM cu_batches), (SELECT COUNT(*) FROM ledger_records) FROM accounts WHERE id='acc'`).Scan(&balance, &batches, &count, &ledger); err != nil {
			t.Fatal(err)
		}
		if balance != want || batches != want || count != 1 || ledger != 0 {
			t.Errorf("第 %d 次观测 %.4f，余额 %.4f，批次和 %.4f，共 %d 批，记账 %d 笔", i+1, want, balance, batches, count, ledger)
		}
	}
}

func TestCUReconcileRollback(t *testing.T) {
	f := newSecondSettlementFixture(t)
	f.observe(0, 10)
	if _, err := f.SQL.Exec(`CREATE TRIGGER fail_balance BEFORE UPDATE OF cu_balance ON accounts
		BEGIN SELECT RAISE(ABORT,'synthetic rollback'); END`); err != nil {
		t.Fatal(err)
	}
	tx, err := f.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	_, err = reconcileLiveCUBalanceTx(t.Context(), tx, "acc", 9, 12, true, f.base.Add(time.Minute))
	if undo := tx.Rollback(); undo != nil || err == nil {
		t.Fatalf("应触发写入失败并完整回滚，写入 %v，回滚 %v", err, undo)
	}
	f.check(10, 0, 0, 0)
	if _, err := f.SQL.Exec("DROP TRIGGER fail_balance"); err != nil {
		t.Fatal(err)
	}
	f.observe(time.Minute, 9)
	f.observe(time.Minute, 9)
	f.check(9, 1, 0, 0)
}

func TestCURestoreReverseOrder(t *testing.T) {
	f := newSecondSettlementFixture(t)
	_, err := f.SQL.Exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed) VALUES
		('a','acc',1,0,'2026-11-01T00:00:00Z','2026-12-02T00:00:00Z',1),
		('b','acc',1,0,'2026-11-01T00:00:00Z','2026-12-02T00:00:00Z',1),
		('expired','acc',1,0,'2026-11-01T00:00:00Z','2026-12-01 12:00:00',1)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, amount := range []float64{1, 1} {
		f.observe(time.Minute, amount)
		var a, b, expired float64
		var count int
		if err := f.Reader().QueryRow(`SELECT COUNT(*),
			(SELECT remaining_cu FROM cu_batches WHERE id='a'),
			(SELECT remaining_cu FROM cu_batches WHERE id='b'),
			(SELECT remaining_cu FROM cu_batches WHERE id='expired') FROM cu_batches`).Scan(&count, &a, &b, &expired); err != nil {
			t.Fatal(err)
		}
		if a != 0 || b != 1 || expired != 0 || count != 3 {
			t.Errorf("同到期日同授信时间应按扣款逆序回补，a=%.4f b=%.4f，过期批次 %.4f，共 %d 批", a, b, expired, count)
		}
	}
}

func TestCUSubsecondExpiry(t *testing.T) {
	f := newSecondSettlementFixture(t)
	_, err := f.SQL.Exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed)
		VALUES ('fraction','acc',1,1,'2026-11-01T00:00:00Z','2026-12-01T20:00:00.5+08:00',1)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		ms   int
		want float64
	}{{100, 1}, {200, 1}, {500, 0}} {
		f.transaction(func(ctx context.Context, tx *sql.Tx) error {
			bal, _, items, err := syncAccountCUFromBatchesExec(ctx, tx, "acc", f.base.Add(time.Duration(step.ms)*time.Millisecond))
			if err != nil {
				return err
			}
			if bal != step.want || len(items) != 1 || items[0].ExpiresAt != "2026-12-01T12:00:00.5Z" {
				t.Errorf("第 %d 毫秒，期望余额 %.4f，实际余额 %.4f，批次 %v", step.ms, step.want, bal, items)
			}
			return nil
		})
	}
}

func TestCUDebitMissingAndEmptyBatches(t *testing.T) {
	for _, tc := range []struct {
		name, expires string
		want          float64
	}{
		{"没有批次", "", 2.9999},
		{"全部到期", "2026-12-01 12:00:00", 0},
		{"最后一个单位", "2026-12-02T00:00:00Z", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSecondSettlementFixture(t)
			if _, err := f.SQL.Exec("UPDATE accounts SET cu_balance=? WHERE id='acc'", tc.want+0.0001); err != nil {
				t.Fatal(err)
			}
			if tc.expires != "" {
				if _, err := f.SQL.Exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed)
					VALUES('min','acc',0.0001,0.0001,'2026-11-01T00:00:00Z',?,1)`, tc.expires); err != nil {
					t.Fatal(err)
				}
			}
			f.transaction(func(ctx context.Context, tx *sql.Tx) error {
				_, err := deductCUFIFOExec(ctx, tx, "acc", 0.0001, f.base)
				return err
			})
			var got float64
			if err := f.Reader().QueryRow("SELECT cu_balance FROM accounts WHERE id='acc'").Scan(&got); err != nil || got != tc.want {
				t.Fatalf("余额 %.4f，期望 %.4f，错误 %v", got, tc.want, err)
			}
		})
	}
}
