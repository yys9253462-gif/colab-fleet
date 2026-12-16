package cu

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"
)

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func Load(ctx context.Context, exec executor, accountID string, now time.Time) (Batches, error) {
	rows, err := exec.QueryContext(ctx, `SELECT id,granted_cu,remaining_cu,granted_at,expires_at,note FROM cu_batches WHERE account_id = ?`, accountID)
	if err != nil {
		return nil, fmt.Errorf("查询账号计算单元批次失败: %w", err)
	}
	defer rows.Close()
	var bs Batches
	for rows.Next() {
		var b Batch
		if err := rows.Scan(&b.ID, &b.GrantedCU, &b.RemainingCU, &b.GrantedAt, &b.ExpiresAt, &b.Note); err != nil {
			return nil, err
		}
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
	for _, b := range bs {
		var err error
		switch {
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
			fallback -= Round(amount)
		}
	} else {
		applied = bs.Deduct(amount)
		if err := bs.SaveChanges(ctx, exec); err != nil {
			return nil, 0, 0, 0, err
		}
	}
	active, soon := bs.Totals(fallback)
	_, err = exec.ExecContext(ctx, `UPDATE accounts SET cu_balance = ?, updated_at = ?
		WHERE id = ? AND (cu_balance < 0 OR ABS(cu_balance - ?) >= ?)`,
		active, now.UTC().Format(time.RFC3339), accountID, active, balanceSyncTolerance)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	return bs, active, soon, applied, nil
}
