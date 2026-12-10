package db

import (
	"context"
	"database/sql/driver"

	"github.com/jackc/pgx/v5/stdlib"
)

// Convert application placeholders at the pgx boundary so queries on DB, Tx and
// prepared statements share the same binding rules.
type rebindingConnector struct{ driver.Connector }

func (c rebindingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &rebindingConn{conn.(*stdlib.Conn)}, nil
}

type rebindingConn struct{ *stdlib.Conn }

func (c *rebindingConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *rebindingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return c.Conn.PrepareContext(ctx, RebindQuery(DialectPostgres, query))
}

func (c *rebindingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) != 0 {
		query = RebindQuery(DialectPostgres, query)
	}
	return c.Conn.ExecContext(ctx, query, args)
}

func (c *rebindingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if len(args) != 0 {
		query = RebindQuery(DialectPostgres, query)
	}
	return c.Conn.QueryContext(ctx, query, args)
}
