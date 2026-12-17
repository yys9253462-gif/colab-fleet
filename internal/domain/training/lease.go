package training

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 每次预留或接管都使用独立凭据。工作协程始终携带启动时的快照，不能从最新的任务记录借用新凭据。
// 用户跨实例取消时使用发起取消前读到的快照。WithoutCancel 保留该值，断线后的回执也必须核对归属。
type ownerLease struct {
	owner, token string
}

type leaseKey struct{}

func (s *Service) newLease() ownerLease {
	return ownerLease{owner: s.getInstanceID(), token: uuid.NewString()}
}
func (l ownerLease) bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, leaseKey{}, l)
}
func leaseFrom(ctx context.Context) (ownerLease, bool) {
	l, ok := ctx.Value(leaseKey{}).(ownerLease)
	return l, ok
}

func (s *Service) sharedNow(ctx context.Context) (time.Time, error) {
	if s.nowFn != nil {
		now, err := s.nowFn(ctx)
		return now.UTC(), err
	}
	return s.store.SharedUTC(ctx)
}

func (s *Service) sharedNowISO(ctx context.Context) string {
	if now, err := s.sharedNow(ctx); err == nil {
		return now.Format(time.RFC3339Nano)
	}
	return core.UTCNowISO()
}

func (s *Service) updateOwned(ctx context.Context, id, status, extra, set string, args ...any) error {
	l, ok := leaseFrom(ctx)
	if !ok {
		return ErrConflict
	}
	return db.RunWithRetry(ctx, 3, func() error {
		now, err := s.sharedNow(ctx)
		if err != nil {
			return err
		}
		execArgs := make([]any, 0, len(args)+5)
		execArgs = append(execArgs, args...)
		execArgs = append(execArgs, now.Format(time.RFC3339Nano), id, status, l.owner, l.token)
		result, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET `+set+`, updated_at = ?
   WHERE id = ? AND status = ? AND owner_id = ? AND owner_token = ?`+extra, execArgs...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n != 1 {
			return fmt.Errorf("%w: 训练状态或归属已变化，请刷新查看", ErrConflict)
		}
		return err
	})
}

func (s *Service) updateSaving(ctx context.Context, id, set string, args ...any) error {
	return s.updateOwned(ctx, id, StatusSaving, "", set, args...)
}
func (s *Service) updateTraining(ctx context.Context, id, set string, args ...any) error {
	return s.updateOwned(ctx, id, StatusTraining, "", set, args...)
}

// updateTrainingKeepUpdatedAt 按当前租约更新训练中任务字段，但不刷新 updated_at，
// 防止写入失联待核或空闲核实提示时顺延启动回执丢失任务的 15 分钟 launchTimeout 判定基准。
func (s *Service) updateTrainingKeepUpdatedAt(ctx context.Context, id, set string, args ...any) error {
	l, ok := leaseFrom(ctx)
	if !ok {
		return ErrConflict
	}
	return db.RunWithRetry(ctx, 3, func() error {
		execArgs := make([]any, 0, len(args)+4)
		execArgs = append(execArgs, args...)
		execArgs = append(execArgs, id, StatusTraining, l.owner, l.token)
		result, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET `+set+`
   WHERE id = ? AND status = ? AND owner_id = ? AND owner_token = ?`, execArgs...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n != 1 {
			return fmt.Errorf("%w: 训练状态或归属已变化，请刷新查看", ErrConflict)
		}
		return err
	})
}
func (s *Service) updatePreparing(ctx context.Context, id, set string, args ...any) error {
	return s.updateOwned(ctx, id, StatusPreparing, "", set, args...)
}

// 外部操作可能持续数十分钟，写文件、登记音色或下发新命令前重新确认工作协程仍持有本轮租约。
func (s *Service) renewLease(ctx context.Context, id, status string) error {
	l, ok := leaseFrom(ctx)
	if !ok {
		return ErrConflict
	}
	return db.RunWithRetry(ctx, 3, func() error {
		now, err := s.sharedNow(ctx)
		if err != nil {
			return err
		}
		res, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET owner_heartbeat_at = ? WHERE id = ? AND status = ? AND owner_id = ? AND owner_token = ?`, now.Format(time.RFC3339Nano), id, status, l.owner, l.token)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n != 1 {
			return ErrConflict
		}
		return err
	})
}
