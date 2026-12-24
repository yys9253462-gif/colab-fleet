package cu

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func Load(ctx context.Context, exec executor, accountID string, now time.Time) (Batches, error) {
	rows, err := exec.QueryContext(ctx, `SELECT id,granted_cu,remaining_cu,granted_at,expires_at,note,expiry_confirmed FROM cu_batches WHERE account_id = ?`, accountID)
	if err != nil {
		return nil, fmt.Errorf("查询账号计算单元批次失败: %w", err)
	}
	defer rows.Close()
	var bs Batches
	for rows.Next() {
		b := Batch{account: accountID}
		var confirmed int
		if err := rows.Scan(&b.ID, &b.GrantedCU, &b.RemainingCU, &b.GrantedAt, &b.ExpiresAt, &b.Note, &confirmed); err != nil {
			return nil, err
		}
		b.ExpiryConfirmed = confirmed != 0
		bs = append(bs, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	bs.Prepare(now)
	return bs, nil
}

// SaveChanges 由持有账号锁的调用方在当前事务内保存。只规范日期时不重写余额。
func (bs Batches) SaveChanges(ctx context.Context, exec executor) error {
	if err := bs.ReleaseManualExpiry(ctx, exec); err != nil {
		return err
	}
	for _, b := range bs {
		var err error
		switch {
		case b.grantedChanged && b.timeChanged && b.amountChanged:
			_, err = exec.ExecContext(ctx, `UPDATE cu_batches SET granted_cu=?, expires_at=?, remaining_cu=? WHERE id=?`, b.GrantedCU, b.ExpiresAt, b.RemainingCU, b.ID)
		case b.grantedChanged && b.amountChanged:
			_, err = exec.ExecContext(ctx, `UPDATE cu_batches SET granted_cu=?, remaining_cu=? WHERE id=?`, b.GrantedCU, b.RemainingCU, b.ID)
		case b.grantedChanged && b.timeChanged:
			_, err = exec.ExecContext(ctx, `UPDATE cu_batches SET granted_cu=?, expires_at=? WHERE id=?`, b.GrantedCU, b.ExpiresAt, b.ID)
		case b.grantedChanged:
			_, err = exec.ExecContext(ctx, `UPDATE cu_batches SET granted_cu=? WHERE id=?`, b.GrantedCU, b.ID)
		case b.timeChanged && b.amountChanged:
			_, err = exec.ExecContext(ctx, `UPDATE cu_batches SET expires_at=?, remaining_cu=? WHERE id=?`, b.ExpiresAt, b.RemainingCU, b.ID)
		case b.timeChanged:
			_, err = exec.ExecContext(ctx, `UPDATE cu_batches SET expires_at=? WHERE id=?`, b.ExpiresAt, b.ID)
		case b.amountChanged:
			_, err = exec.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu=? WHERE id=?`, b.RemainingCU, b.ID)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// ReleaseManualExpiry 把本周期手工追加、随后到期清零的剩余额从官方观测快照的手工净变动中抵减。
// 手工批次从未进入官方余额，它的到期不对应官方下降；不抵减时下次同步会把这笔到期与手工入批
// 重复扣减，吞掉等额的真实官方扣费。每笔到期额只抵减一次，调用后即清空。
func (bs Batches) ReleaseManualExpiry(ctx context.Context, exec executor) error {
	expired := map[string]map[string]float64{}
	for i := range bs {
		if bs[i].expiredCU > 0 && bs[i].account != "" {
			if expired[bs[i].account] == nil {
				expired[bs[i].account] = map[string]float64{}
			}
			expired[bs[i].account][bs[i].ID] += bs[i].expiredCU
		}
	}
	for account, amounts := range expired {
		updatedGranted, reduced, err := releaseManualExpiry(ctx, exec, account, amounts)
		if err != nil {
			return err
		}
		for i := range bs {
			if bs[i].account != account {
				continue
			}
			bs[i].expiredCU = 0
			if nextGranted, ok := updatedGranted[bs[i].ID]; ok {
				if bs[i].grantedChanged {
					// 若调用方已提前缩减内存 GrantedCU，叠加本次释放额并保留 grantedChanged 供 SaveChanges 落盘。
					bs[i].GrantedCU = Round(max(bs[i].RemainingCU, bs[i].GrantedCU-reduced[bs[i].ID]))
				} else {
					// 与数据库刚落盘的 granted_cu 保持一致，防止后续 ShrinkGrantedIDs + SaveChanges 用旧内存值覆写数据库。
					bs[i].GrantedCU = nextGranted
				}
			}
		}
	}
	for i := range bs {
		bs[i].expiredCU = 0
	}
	return nil
}

// 快照字段与 accounts.officialBalanceSnapshot 对应；按原始 JSON 修改，保留其余字段不变。
const (
	manualDeltaKey   = "manual_batch_delta_cu"
	manualIDsKey     = "manual_batch_ids"
	manualAmountsKey = "manual_batch_amounts"
)

func releaseManualExpiry(ctx context.Context, exec executor, accountID string, amounts map[string]float64) (map[string]float64, map[string]float64, error) {
	var raw sql.NullString
	var curTotalGranted float64
	err := exec.QueryRowContext(ctx, `SELECT last_cu_official_snapshot, cu_total_granted FROM accounts WHERE id = ?`, accountID).Scan(&raw, &curTotalGranted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil, nil, nil
	}
	var snap map[string]json.RawMessage
	if json.Unmarshal([]byte(raw.String), &snap) != nil || snap == nil {
		return nil, nil, nil
	}
	var ids []string
	if v, ok := snap[manualIDsKey]; !ok || json.Unmarshal(v, &ids) != nil || len(ids) == 0 {
		return nil, nil, nil
	}
	var delta float64
	if v, ok := snap[manualDeltaKey]; ok {
		_ = json.Unmarshal(v, &delta)
	}
	var trackedAmounts map[string]float64
	if v, ok := snap[manualAmountsKey]; ok {
		_ = json.Unmarshal(v, &trackedAmounts)
	}
	// 兼容旧版缺失 manual_batch_amounts 映射的快照：先按库内当前 granted_cu 为已识别手工批回填可信追踪上限，
	// 防止部分消费后到期被提前踢出追踪名单，或释放额超过剩余未印证额度造成过扣。
	if trackedAmounts == nil {
		trackedAmounts = make(map[string]float64)
	}
	seenPre := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seenPre[id] {
			continue
		}
		seenPre[id] = true
		if _, known := trackedAmounts[id]; known {
			continue
		}
		var grant float64
		if scanErr := exec.QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id = ? AND account_id = ?`, id, accountID).Scan(&grant); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				continue
			}
			return nil, nil, scanErr
		}
		trackedAmounts[id] = Round(max(0, grant))
	}

	released := 0.0
	totalBatchReduced := 0.0
	updatedGranted := make(map[string]float64)
	reducedByBatch := make(map[string]float64)
	seen := make(map[string]bool, len(ids))
	keptIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		amount, ok := amounts[id]
		if !ok {
			keptIDs = append(keptIDs, id)
			continue
		}
		amt := Round(amount)
		if tracked, known := trackedAmounts[id]; known {
			amt = min(amt, Round(max(0, tracked)))
		}
		if amt <= 0 {
			if tracked, known := trackedAmounts[id]; known && tracked > 0 {
				keptIDs = append(keptIDs, id)
			} else {
				delete(trackedAmounts, id)
			}
			continue
		}
		released = Round(released + amt)

		var curGranted float64
		rowExists := true
		if scanErr := exec.QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id = ? AND account_id = ?`, id, accountID).Scan(&curGranted); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				rowExists = false
			} else {
				return nil, nil, scanErr
			}
		}
		nextGranted := 0.0
		if rowExists {
			curGranted = Round(max(0, curGranted))
			nextGranted = Round(max(0, curGranted-amt))
			actualReduced := Round(max(0, curGranted-nextGranted))
			updatedGranted[id] = nextGranted
			reducedByBatch[id] = actualReduced
			totalBatchReduced = Round(totalBatchReduced + actualReduced)
		}

		left := 0.0
		if trackedAmt, hasTracked := trackedAmounts[id]; hasTracked {
			left = Round(trackedAmt - amt)
		} else if rowExists {
			left = nextGranted
		}
		if left > 0 {
			trackedAmounts[id] = left
			keptIDs = append(keptIDs, id)
		} else {
			delete(trackedAmounts, id)
		}
	}
	ids = keptIDs
	if released == 0 {
		return nil, nil, nil
	}
	delta = Round(delta - released)
	if delta == 0 {
		delete(snap, manualDeltaKey)
	} else if snap[manualDeltaKey], err = json.Marshal(delta); err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		delete(snap, manualIDsKey)
	} else if snap[manualIDsKey], err = json.Marshal(ids); err != nil {
		return nil, nil, err
	}
	if len(trackedAmounts) == 0 {
		delete(snap, manualAmountsKey)
	} else if snap[manualAmountsKey], err = json.Marshal(trackedAmounts); err != nil {
		return nil, nil, err
	}
	out, err := json.Marshal(snap)
	if err != nil {
		return nil, nil, err
	}
	// 同步缩减已到期未印证手工批的 granted_cu 并扣减账号 cu_total_granted，在 Go 侧四舍五入确保 SQLite 与 PostgreSQL 行为一致。
	for bid, nextGranted := range updatedGranted {
		if _, err := exec.ExecContext(ctx, `UPDATE cu_batches SET granted_cu = ? WHERE id = ? AND account_id = ?`, nextGranted, bid, accountID); err != nil {
			return nil, nil, err
		}
	}
	nextTotalGranted := Round(max(0, curTotalGranted-totalBatchReduced))
	_, err = exec.ExecContext(ctx, `UPDATE accounts SET last_cu_official_snapshot = ?, cu_total_granted = ? WHERE id = ?`, string(out), nextTotalGranted, accountID)
	if err != nil {
		return nil, nil, err
	}
	return updatedGranted, reducedByBatch, nil
}

// Settle 在现有事务内清理过期批次、扣款和校准账号余额。金额为零时仅做校准。
func Settle(ctx context.Context, exec executor, accountID string, amount float64, now time.Time) (Batches, float64, float64, error) {
	bs, active, soon, _, err := SettleApplied(ctx, exec, accountID, amount, now)
	return bs, active, soon, err
}

// SettleApplied 与 Settle 相同，额外返回实际扣减额。余额最多扣到零，
// 请求额超过可用余额时实际扣减额小于请求额，调用方不能把差额记成已扣。
func SettleApplied(ctx context.Context, exec executor, accountID string, amount float64, now time.Time) (Batches, float64, float64, float64, error) {
	if math.IsNaN(amount) || math.IsInf(amount, 0) {
		amount = 0
	}
	bs, err := Load(ctx, exec, accountID, now)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	var fallback, applied float64
	if len(bs) == 0 {
		err := exec.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = ?`, accountID).Scan(&fallback)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, 0, 0, nil
		}
		if err != nil {
			return nil, 0, 0, 0, err
		}
		invalidFallback := math.IsNaN(fallback) || math.IsInf(fallback, 0) || fallback < 0
		if amount <= 0 && !invalidFallback {
			return bs, Round(fallback), 0, 0, nil
		}
		fallback = sanitizeNonNegative(fallback)
		if amount > 0 {
			applied = Round(min(Round(amount), fallback))
			fallback = sanitizeNonNegative(fallback - Round(amount))
		}
	} else {
		applied = bs.Deduct(amount)
		if err := bs.SaveChanges(ctx, exec); err != nil {
			return nil, 0, 0, 0, err
		}
	}
	active, soon := bs.Totals(fallback)
	_, err = exec.ExecContext(ctx, `UPDATE accounts SET cu_balance = ?, updated_at = ?
		WHERE id = ? AND (cu_balance IS NULL OR cu_balance < 0 OR ABS(cu_balance - ?) >= ?)`,
		active, now.UTC().Format(time.RFC3339), accountID, active, balanceSyncTolerance)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	return bs, active, soon, applied, nil
}
