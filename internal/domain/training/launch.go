package training

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const launchTimeout = 15 * time.Minute

// reserveNode 在同一事务内检查占用并写入整理或训练任务。SQLite 使用即时写事务；
// PostgreSQL 先锁显卡行，使同卡的不同草稿也按顺序检查，而独立显卡仍可并行。
func (s *Service) reserveNode(ctx context.Context, nodeID, query string, args ...any) error {
	return db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.store.Dialect == db.DialectPostgres {
			var id string
			if err := tx.QueryRowContext(ctx, "SELECT id FROM pool_nodes WHERE id = ? FOR UPDATE", nodeID).Scan(&id); err != nil {
				return err
			}
		}
		var busy int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM training_jobs WHERE node_id = ? AND status IN (?, ?, ?)",
			nodeID, StatusPreparing, StatusTraining, StatusSaving).Scan(&busy); err != nil {
			return err
		}
		if busy > 0 {
			return fmt.Errorf("%w: 这张卡上已有训练任务在进行，请等它结束", ErrConflict)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("%w: 任务状态已变化，请刷新后重试", ErrConflict)
		}
		return tx.Commit()
	})
}

// training 且 started_at 为空表示已保留启动参数，尚未取得远端回执。
func (s *Service) finishPendingLaunch(ctx context.Context, id, status, message, started string) error {
	return db.RunWithRetry(ctx, 3, func() error {
		_, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET status = ?, message = ?, started_at = ?, updated_at = ?
			WHERE id = ? AND status = ? AND started_at = ''`, status, message, started, core.UTCNowISO(), id, StatusTraining)
		return err
	})
}

func (s *Service) rejectLaunch(ctx context.Context, id string, cause error) (Job, error) {
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.finishPendingLaunch(dbCtx, id, StatusReview, "启动未完成，可检查后重试", ""); err != nil {
		s.watch(id)
		return Job{}, errors.Join(cause, err)
	}
	return Job{}, cause
}
