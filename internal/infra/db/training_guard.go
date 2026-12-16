package db

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// GuardTrainingReservation 在检查活跃训练前登记本次节点操作，完成后独立释放。
// 仅登记期间与训练预留争用同一节点行锁，绝不跨远端调用持有事务。
// 操作最长四分钟，另留两分钟供回执入库和异常退出后的自动回收。
func (s *Store) GuardTrainingReservation(ctx context.Context, nodeID string) (context.Context, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	token := uuid.NewString()
	err := RunWithRetry(ctx, 3, func() error {
		tx, err := s.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.Dialect == DialectPostgres {
			var locked string
			if err := tx.QueryRowContext(ctx, "SELECT id FROM pool_nodes WHERE id = ? FOR UPDATE", nodeID).Scan(&locked); err != nil {
				return err
			}
		}
		now := time.Now()
		if s.Dialect == DialectPostgres {
			if err := tx.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM training_node_guards WHERE node_id = ? AND expires_at <= ?", nodeID, now.Unix()); err != nil {
			return err
		}
		// 两种数据库都在写入时检查节点仍存在。缺卡返回 sql.ErrNoRows，不登记孤儿保护。
		var stored string
		if err = tx.QueryRowContext(ctx, `INSERT INTO training_node_guards(token,node_id,expires_at)
 SELECT ?,id,? FROM pool_nodes WHERE id=? RETURNING token`, token, now.Add(6*time.Minute).Unix(), nodeID).Scan(&stored); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, func() {
		cancel()
		finish, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		err := RunWithRetry(finish, 3, func() error {
			_, err := s.SQL.ExecContext(finish, "DELETE FROM training_node_guards WHERE token = ?", token)
			return err
		})
		if err != nil {
			slog.Warn("节点操作保护暂未释放，将在租期结束后自动失效", "node", nodeID, "error", err)
		}
	}, nil
}

// SharedUTC 共享数据库下所有控制面以同一时钟判断租期，单机文件库使用本机时钟。
func (s *Store) SharedUTC(ctx context.Context) (time.Time, error) {
	if s.Dialect != DialectPostgres {
		return time.Now().UTC(), nil
	}
	var now time.Time
	err := s.SQL.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now)
	return now.UTC(), err
}
