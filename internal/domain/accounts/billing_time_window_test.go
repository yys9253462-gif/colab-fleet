package accounts

import (
	"context"
	"database/sql"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"testing"
	"time"
)

func TestOfflineIntervalOnlyCardCharged(t *testing.T) {
	f := newSecondSettlementFixture(t)
	f.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=1,created_at=?,updated_at=? WHERE id='active'", formatISOUTC(f.base.Add(time.Minute)), formatISOUTC(f.base.Add(20*time.Minute))); err != nil {
			return err
		}
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", 100, 0, true, f.base); err != nil {
			return err
		}
		got, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", 97, 0, true, f.base.Add(30*time.Minute))
		if got != 3 {
			t.Errorf("区间内唯一云卡未归账：%v", got)
		}
		return err
	})
}
func TestOfficialIncrementTracksGrantAfterExpiry(t *testing.T) {
	f := newSecondSettlementFixture(t)
	f.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", 100, 0, true, f.base); err != nil {
			return err
		}
		// 标记该批次已由管理员确认到期日，验证已确认批次到期后新增授信正常累计。
		if _, err := tx.Exec(`UPDATE cu_batches SET expiry_confirmed = 1 WHERE account_id = 'acc'`); err != nil {
			return err
		}
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", 30, 0, true, f.base.AddDate(0, 0, 93)); err != nil {
			return err
		}
		var total float64
		if err := tx.QueryRow("SELECT cu_total_granted FROM accounts WHERE id='acc'").Scan(&total); err != nil {
			return err
		}
		if total != 130 {
			t.Errorf("前一批次到期后新增授信未累计：%v", total)
		}
		return nil
	})
}
func TestRoundedDustAndTinyBurn(t *testing.T) {
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	id := managedAccount(t, svc, "tiny")
	if _, err := store.SQL.Exec("UPDATE cu_batches SET remaining_cu=0.00004 WHERE account_id=?", id); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.DeleteExpiredBatches(t.Context(), id, "test"); err != nil || n != 1 {
		t.Errorf("四位归零残批未清理：%d %v", n, err)
	}
	if _, err := store.SQL.Exec("INSERT INTO pool_nodes(id,name,account_id,source_type,status,mode,cu_per_hour,gpu_type,created_at,updated_at,last_heartbeat_at) VALUES('n','n',?,'colab','running','live',0.0001,'T4','2026','2026','2026')", id); err != nil {
		t.Fatal(err)
	}
	count, burn, repCount, repBurn, err := queryPoolRunwayBurnStatsExec(t.Context(), store.Reader(), "live")
	runway, _ := formatBurnForecast(repCount, repBurn, 1)
	if err != nil || count != 1 || burn != 0.0001 || repCount != 1 || repBurn != 0.0001 || runway == nil || *runway != 10000 {
		t.Errorf("低燃速 %g 续航计算异常 %v", burn, err)
	}
}
