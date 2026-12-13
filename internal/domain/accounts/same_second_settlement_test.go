package accounts

import (
	"context"
	"database/sql"
	"math"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type secondSettlementFixture struct {
	*testing.T
	*db.Store
	base time.Time
}

func newSecondSettlementFixture(t *testing.T) *secondSettlementFixture {
	t.Helper()
	_, store, _, _ := newTestEnv(t, core.ModeLive)
	f := &secondSettlementFixture{T: t, Store: store, base: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	started := formatISOUTC(f.base.Add(-2 * time.Hour))
	if _, err := store.SQL.ExecContext(t.Context(), `INSERT INTO accounts(id,alias,email,created_at,updated_at)
		VALUES('acc','本地合成账号','fixture@example.invalid',?,?)`, started, started); err != nil {
		t.Fatal(err)
	}
	// 用另一台已在运行的合成节点归属最后的官方实扣，避免“无来源余额调整”干扰核对。
	if _, err := store.SQL.ExecContext(t.Context(), `INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,
		cu_per_hour,status,mode,created_at,updated_at,last_heartbeat_at)
		VALUES('active','演练节点','acc','colab','L4',12,'running','live',?,?,?)`, started, started, started); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *secondSettlementFixture) transaction(fn func(context.Context, *sql.Tx) error) {
	f.Helper()
	ctx := f.Context()
	tx, err := f.SQL.BeginTx(ctx, nil)
	if err != nil {
		f.Fatal(err)
	}
	defer tx.Rollback()
	if err := fn(ctx, tx); err != nil {
		f.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.Fatal(err)
	}
}

func (f *secondSettlementFixture) observe(after time.Duration, amount float64) {
	f.Helper()
	f.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", amount, 12, true, f.base.Add(after))
		return err
	})
}

func (f *secondSettlementFixture) settle(after time.Duration, id string, cu float64) {
	f.Helper()
	f.transaction(func(ctx context.Context, tx *sql.Tx) error {
		now := f.base.Add(after)
		if _, err := deductCUFIFOExec(ctx, tx, "acc", cu, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO ledger_records
			(id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,mode,note,created_at)
			VALUES(?,'acc','本地合成账号','ended','L4',30,?,'live','节点停机估算补记：本地演练',?)`, id, cu, formatISOUTC(now))
		return err
	})
}

func (f *secondSettlementFixture) check(balance, net, reversed float64, offsetRows int) {
	f.Helper()
	var stored, remaining, billed, offsets float64
	var rows int
	err := f.Reader().QueryRowContext(f.Context(), `SELECT a.cu_balance,
		(SELECT COALESCE(SUM(remaining_cu),0) FROM cu_batches WHERE account_id=a.id),
		(SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id=a.id),
		(SELECT COALESCE(SUM(-cu_consumed),0) FROM ledger_records WHERE account_id=a.id AND note LIKE '停机估算冲回%'),
		(SELECT COUNT(*) FROM ledger_records WHERE account_id=a.id AND note LIKE '停机估算冲回%')
		FROM accounts a WHERE a.id='acc'`).Scan(&stored, &remaining, &billed, &offsets, &rows)
	if err != nil {
		f.Fatal(err)
	}
	f.Logf("合成账号与批次余额 %.4f/%.4f CU，账本净耗 %.4f CU，冲回 %.4f CU（%d 条）", stored, remaining, billed, offsets, rows)
	if math.Abs(stored-balance) > .0001 || math.Abs(remaining-balance) > .0001 || math.Abs(billed-net) > .0001 ||
		math.Abs(offsets-reversed) > .0001 || rows != offsetRows {
		f.Errorf("账号/批次余额 %.4f/%.4f，账本净耗 %.4f，冲回 %.4f（%d 条）；期望余额 %.4f，净耗 %.4f，冲回 %.4f（%d 条）",
			stored, remaining, billed, offsets, rows, balance, net, reversed, offsetRows)
	}
}

func (f *secondSettlementFixture) prune(after time.Duration, expected int64) {
	f.Helper()
	service := ledger.NewService(f.Store, nil, core.Settings{Mode: core.ModeLive})
	service.SetNowFunc(func() time.Time { return f.base.Add(after) })
	deleted, err := service.PruneRecords(f.Context(), 0, "live", "本地演练")
	if err != nil || deleted != expected {
		f.Fatalf("清理临时账本时删除 %d 条，期望 %d 条，错误 %v", deleted, expected, err)
	}
}

func TestSettlementOffsetAtObservationSecond(t *testing.T) {
	t.Run("先采样再停卡与持久化重试", func(t *testing.T) {
		f := newSecondSettlementFixture(t)
		f.observe(100*time.Millisecond, 100)
		f.settle(750*time.Millisecond, "estimate-a", 5)
		// 模拟控制面关库后重启。其他后端仍以独立事务复查同一组持久化证据。
		if f.Dialect == db.DialectSQLite {
			path := f.DSN
			if err := f.Store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := db.Open(t.Context(), path, "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			f.Store = reopened
		}
		f.observe(20*time.Minute, 100)
		f.observe(20*time.Minute, 100)
		f.observe(40*time.Minute, 96)
		f.check(96, 4, 5, 1)
		var originalAmount float64
		var originalNote string
		if err := f.Reader().QueryRowContext(t.Context(), "SELECT cu_consumed,note FROM ledger_records WHERE id='estimate-a'").
			Scan(&originalAmount, &originalNote); err != nil || originalAmount != 5 || originalNote != "节点停机估算补记：本地演练" {
			t.Fatalf("追加冲回后原估算流水有变化，金额 %.4f，错误 %v", originalAmount, err)
		}
	})
	t.Run("采样前已存在的同秒估算不能被充值冲回", func(t *testing.T) {
		f := newSecondSettlementFixture(t)
		f.observe(-time.Minute, 100)
		f.settle(100*time.Millisecond, "estimate-before", 5)
		f.observe(250*time.Millisecond, 95)
		f.observe(20*time.Minute, 105)
		f.check(105, 5, 0, 0)
	})
	t.Run("同秒两侧只冲回采样后新增的估算", func(t *testing.T) {
		f := newSecondSettlementFixture(t)
		f.observe(-time.Minute, 100)
		f.settle(100*time.Millisecond, "estimate-before", 5)
		f.observe(250*time.Millisecond, 95)
		f.settle(500*time.Millisecond, "estimate-after", 2)
		f.observe(20*time.Minute, 100)
		f.check(100, 5, 2, 1)
	})
	t.Run("同秒重复观测和两次停卡各冲回一次", func(t *testing.T) {
		f := newSecondSettlementFixture(t)
		f.observe(100*time.Millisecond, 100)
		f.settle(200*time.Millisecond, "estimate-first", 5)
		f.observe(300*time.Millisecond, 100)
		f.observe(350*time.Millisecond, 100)
		f.settle(500*time.Millisecond, "estimate-second", 3)
		f.observe(700*time.Millisecond, 100)
		f.observe(800*time.Millisecond, 100)
		f.check(100, 0, 8, 2)
	})
	t.Run("旧观测缺少同秒证据只冲有序记录", func(t *testing.T) {
		f := newSecondSettlementFixture(t)
		f.observe(0, 100)
		if _, err := f.SQL.ExecContext(t.Context(), `UPDATE accounts SET last_cu_official_snapshot='{"current_balance":100}' WHERE id='acc'`); err != nil {
			t.Fatal(err)
		}
		f.settle(500*time.Millisecond, "estimate-ambiguous", 5)
		f.settle(time.Minute, "estimate-later", 2)
		f.observe(20*time.Minute, 100)
		f.check(100, 5, 2, 1)
		// 新观测发生在冲回的同一秒，检查点还须正确处理当时已有的负数流水。
		f.settle(20*time.Minute+500*time.Millisecond, "estimate-new", 1)
		f.observe(25*time.Minute, 100)
		f.check(100, 5, 3, 2)
	})
	t.Run("清理已冲回的流水后充值不能产生新冲回", func(t *testing.T) {
		f := newSecondSettlementFixture(t)
		f.observe(-2*time.Minute, 100)
		f.settle(-time.Minute, "estimate-pruned", 5)
		f.observe(100*time.Millisecond, 100)
		f.check(100, 0, 5, 1)
		// 72 小时结算保护窗内，停机估算与冲回流水受保护不会被清理。
		f.prune(250*time.Millisecond, 0)
		// 超过 72 小时保护窗后允许清理，再同步到新充值时不能产生新的误冲回。
		f.prune(73*time.Hour, 2)
		f.observe(73*time.Hour+time.Minute, 110)
		f.check(110, 0, 0, 0)
	})
	t.Run("清理后仍识别同秒新产生的估算", func(t *testing.T) {
		f := newSecondSettlementFixture(t)
		f.observe(-time.Minute, 100)
		f.settle(100*time.Millisecond, "estimate-pruned", 5)
		f.observe(200*time.Millisecond, 95)
		// 72 小时结算保护窗内，同秒停机估算流水不会被清理误删。
		f.prune(300*time.Millisecond, 0)
		// 模拟旧估算记录已从账本移除，验证同秒快照仍能忽略缺失旧编号并准确识别同秒新增估算。
		if _, err := f.SQL.ExecContext(t.Context(), "DELETE FROM ledger_records WHERE id='estimate-pruned'"); err != nil {
			t.Fatal(err)
		}
		f.settle(500*time.Millisecond, "estimate-created-after-prune", 3)
		f.observe(time.Minute, 95)
		f.check(95, 0, 3, 1)
	})
}
