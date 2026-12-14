package db

import (
	"context"
	"database/sql/driver"
	"errors"

	"github.com/jackc/pgx/v5/stdlib"
)

// 在 pgx 驱动边界统一改写问号占位符，使直连、事务与预编译语句共享完全一致的占位符语义。
type rebindingConnector struct{ driver.Connector }

func (c rebindingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	pgConn, ok := conn.(*stdlib.Conn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("PostgreSQL 底层连接类型不匹配，无法启用占位符改写")
	}
	return &rebindingConn{pgConn}, nil
}

type rebindingConn struct{ *stdlib.Conn }

func (c *rebindingConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *rebindingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return c.Conn.PrepareContext(ctx, RebindQuery(DialectPostgres, query))
}

func (c *rebindingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.ExecContext(ctx, RebindQuery(DialectPostgres, query), args)
}

func (c *rebindingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.QueryContext(ctx, RebindQuery(DialectPostgres, query), args)
}
