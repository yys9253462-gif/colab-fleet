package ledger

import (
	"context"
	"database/sql"
	"fmt"
)

// 调用方在同一个写事务内持有对应表的写锁。按实际新增数判断，同名、同编号更新不占名额。
// 已有旧数据超出上限时可以原地更正，但不允许继续增加。
func restoredCountCheck(ctx context.Context, tx *sql.Tx, countSQL, label string, limit, incoming int) (func() error, error) {
	var before int
	if err := tx.QueryRowContext(ctx, countSQL).Scan(&before); err != nil {
		return nil, err
	}
	return func() error {
		if before+incoming <= limit {
			return nil
		}
		var after int
		if err := tx.QueryRowContext(ctx, countSQL).Scan(&after); err != nil {
			return err
		}
		if after > max(before, limit) {
			return fmt.Errorf("%w：%s合并后共 %d 项，超过 %d 项上限，请减少新增项后重试", ErrInvalidLedgerInput, label, after, limit)
		}
		return nil
	}, nil
}
