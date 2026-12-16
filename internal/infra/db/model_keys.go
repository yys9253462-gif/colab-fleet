package db

import (
	"context"
	"database/sql"
)

// LockModelGatewayKeys 串行化短事务内的密钥绑定、部署登记及轮换。
// SQLite 由写事务及忙重试保证。调用方不得在锁内执行远端操作。
func LockModelGatewayKeys(ctx context.Context, tx *sql.Tx, store *Store) error {
	if store.Dialect != DialectPostgres {
		return nil
	}
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(1852143734, 50)")
	return err
}
