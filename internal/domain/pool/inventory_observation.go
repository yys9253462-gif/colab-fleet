package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// InventoryObservation 与余额结算独立。清单不完整时只记录官方计数及缺口，不能推测端点、卡型或已实扣金额。
type InventoryObservation struct {
	Count      int     `json:"assignments_count"`
	Rate       float64 `json:"consumption_rate_hourly"`
	ObservedAt string  `json:"observed_at"`
	Unlocated  int     `json:"unlocated"`
	RateOnly   bool    `json:"rate_only,omitempty"`
	NotifiedAt string  `json:"notified_at,omitempty"`
}

func ReadInventoryObservation(raw string) InventoryObservation {
	var o InventoryObservation
	if raw != "" && json.Unmarshal([]byte(raw), &o) != nil {
		return InventoryObservation{}
	}
	return o
}

func (o InventoryObservation) JSON() string {
	// 只包含经过解码的有限数值及本地时间字符串。
	b, _ := json.Marshal(o)
	return string(b)
}

func (o InventoryObservation) Warning() string {
	if o.Unlocated <= 0 && !o.RateOnly {
		return ""
	}
	reason := fmt.Sprintf("官方报告 %d 个实例，其中 %d 个未定位", o.Count, o.Unlocated)
	if o.RateOnly {
		reason = "官方仍报告消耗，实例清单为空"
	}
	return fmt.Sprintf("上次核对（%s）%s，账号费率 %.2f CU/时。无法自动定位，请人工终止不需要的会话。请先在 Colab「运行时 → 管理会话」核对。", o.ObservedAt, reason, o.Rate)
}

// RecordInventoryCheck 保存扫描或未能完整对账时的独立证据。按同一账号端点去重，不能把已登记又被扫描到的卡计两次。
// 旧清单不能覆盖后续成功同步、退卡或其他扫描已保存的结果。
func RecordInventoryCheck(ctx context.Context, store *db.Store, publisher bus.EventBus, id string, revision int64, fromSync bool, info *colab.CCUInfo, listed []string, now time.Time) (string, error) {
	if info == nil || info.BalanceUnavailable {
		return "", nil
	}
	var old, alias string
	var observed InventoryObservation
	var notify, saved bool
	err := db.RunWithRetry(ctx, 3, func() error {
		saved, notify = false, false
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		where := "sync_applied_revision=?"
		if fromSync {
			where = "sync_revision=? AND sync_applied_revision<sync_revision"
		}
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation,''),alias FROM accounts WHERE id=? AND status='active' AND `+where, id, revision).Scan(&old, &alias)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		known := make(map[string]bool)
		for _, ep := range listed {
			if ep = strings.TrimSpace(ep); ep != "" {
				known[ep] = true
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT TRIM(colab_endpoint) FROM pool_nodes WHERE account_id=? AND mode='live' AND source_type='colab' AND status IN ('running','warm','orphan') AND TRIM(COALESCE(colab_endpoint,''))<>''`, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ep string
			if err := rows.Scan(&ep); err != nil {
				rows.Close()
				return err
			}
			known[ep] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		previous := ReadInventoryObservation(old)
		observed = InventoryObservation{Count: info.AssignmentsCount, Rate: info.ConsumptionRateHourly, ObservedAt: now.UTC().Format(time.RFC3339),
			Unlocated: max(0, info.AssignmentsCount-len(known)), RateOnly: info.AssignmentsCount == 0 && info.ConsumptionRateHourly > 0 && len(known) == 0}
		if observed.Unlocated > 0 || observed.RateOnly {
			last, _ := time.Parse(time.RFC3339, previous.NotifiedAt)
			notify = publisher != nil && (previous.Unlocated == 0 && !previous.RateOnly || now.Sub(last) >= time.Hour)
			observed.NotifiedAt = previous.NotifiedAt
			if notify {
				observed.NotifiedAt = observed.ObservedAt
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE accounts SET inventory_observation=? WHERE id=? AND status='active' AND COALESCE(inventory_observation,'')=? AND `+where, observed.JSON(), id, old, revision)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		saved = n == 1
		return tx.Commit()
	})
	if err != nil || !saved {
		return "", err
	}
	warning := observed.Warning()
	if notify {
		msg := fmt.Sprintf("账号「%s」%s", colab.RedactSecrets(alias), warning)
		raw, _ := json.Marshal(map[string]string{"type": "unlocated_assignment", "account_id": id, "message": msg})
		if err := publisher.Publish(ctx, TopicPoolEvents, raw); err != nil {
			slog.Warn("未定位的云端实例告警未能发布", "account_id", id)
		}
	}
	return warning, nil
}

// inventoryScanner 在一次用户扫描中同时取回独立的用量证据，二次停机确认仍走原来的只读清单。
type inventoryScanner interface {
	ScanRemoteInventory(context.Context, string) ([]RemoteAssignment, *colab.CCUInfo, error)
}

// isCompleteRemoteInventory 判断远端扫描在有可用官方用量背书时是否构成完整清单：
// 要求无空白或重复端点、无未定位计费冲突，且官方报告实例数与可见端点数严格相等。
func isCompleteRemoteInventory(remotes []RemoteAssignment, visible map[string]bool, info *colab.CCUInfo) bool {
	if info == nil || info.BalanceUnavailable {
		return false
	}
	if len(visible) != len(remotes) {
		return false
	}
	return colab.UnlocatedBilling(info, len(visible)) == nil && info.AssignmentsCount == len(visible)
}
