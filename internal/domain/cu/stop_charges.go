package cu

import (
	"context"
	"database/sql"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type StopCharge struct {
	At                 time.Time
	Amount, OtherRates float64
	shared             bool
}

// StopCharges 仅取同一账号的同步流水和校准记录。日期条件留足跨时区余量，
// 最终按解析后的 UTC 瞬间判断，避免 T、空格和小数秒改变结算窗口。
func StopCharges(ctx context.Context, tx *sql.Tx, account, node, prefix string, start, end time.Time) ([]StopCharge, time.Time, error) {
	start, end = start.UTC(), end.UTC()
	rows, err := tx.QueryContext(ctx, `SELECT created_at,node_id,cu_consumed,balance_adjustment_cu
 FROM ledger_records WHERE account_id=? AND mode='live' AND
 (balance_adjustment_cu<>0 OR (note LIKE ? AND (node_id=? OR node_id IS NULL)))
 AND created_at>=? AND created_at<?`, account, prefix+"%", node, start.AddDate(0, 0, -1).Format(time.DateOnly), end.AddDate(0, 0, 2).Format(time.DateOnly))
	var adjustment time.Time
	var charges []StopCharge
	if err != nil {
		return nil, adjustment, err
	}
	defer rows.Close()
	shared := false
	for rows.Next() {
		var stamp string
		var id sql.NullString
		var amount, delta float64
		if err := rows.Scan(&stamp, &id, &amount, &delta); err != nil {
			return nil, adjustment, err
		}
		at, ok := core.ParseUTCTimestamp(stamp)
		if !ok || at.Before(start) || at.After(end) {
			continue
		}
		if delta != 0 {
			if at.After(adjustment) {
				adjustment = at
			}
			continue
		}
		shared = shared || !id.Valid
		charges = append(charges, StopCharge{At: at, Amount: amount, shared: !id.Valid})
	}
	if err := rows.Err(); err != nil || !shared {
		return charges, adjustment, err
	}
	peers, err := tx.QueryContext(ctx, `SELECT created_at,status,verified_stopped,COALESCE(NULLIF(stopped_at,''),updated_at),cu_per_hour FROM pool_nodes
 WHERE account_id=? AND mode='live' AND source_type='colab' AND id<>? AND cu_per_hour>0 AND status IN ('running','warm','orphan','stopped')`, account, node)
	if err != nil {
		return nil, adjustment, err
	}
	defer peers.Close()
	for peers.Next() {
		var stamp, status, stop string
		var verified bool
		var rate float64
		if err := peers.Scan(&stamp, &status, &verified, &stop, &rate); err != nil {
			return nil, adjustment, err
		}
		opened, ok := core.ParseUTCTimestamp(stamp)
		closed, known := core.ParseUTCTimestamp(stop)
		// A stop without provider confirmation is not a confirmed
		// billing end. Keep it in the potential peer interval.
		confirmedStop := status == "stopped" && verified
		if !ok || confirmedStop && !known {
			continue
		}
		for i, c := range charges {
			if c.shared && !opened.After(c.At) && (!confirmedStop || !closed.Before(c.At)) {
				charges[i].OtherRates += rate
			}
		}
	}
	return charges, adjustment, peers.Err()
}
