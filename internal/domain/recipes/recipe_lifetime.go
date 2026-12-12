package recipes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 配方由两种运行模式共用。首次部署先锁节点再锁自定义配方，删除只取配方锁。
// 远端执行期间只持有可续租的操作锁，不占数据库连接。
func (s *Service) lockCustomRecipe(ctx context.Context, id string) (func(), error) {
	release, acquired, err := bus.TryLockRenewing(ctx, s.nodeLocks, "recipes:custom:"+id, 5*time.Minute, 10*time.Minute)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, fmt.Errorf("%w: 该自定义配方正在部署或删除，请稍后重试", ErrConflict)
	}
	return release, nil
}

// 下发前核对选卡期间的删除。登记时再在事务内核对，防止独立进程的锁互不可见。
// PostgreSQL 的键共享锁与删除的 FOR UPDATE 互斥；SQLite 写事务使用 BEGIN IMMEDIATE。
func (s *Service) checkDeploymentRecipe(ctx context.Context, tx *sql.Tx, id string) error {
	query := "SELECT 1 FROM recipes WHERE id=? AND builtin=0"
	lookup := s.store.Reader().QueryRowContext
	if tx != nil {
		lookup = tx.QueryRowContext
		if s.store.Dialect == db.DialectPostgres {
			query += " FOR KEY SHARE"
		}
	}
	var exists int
	err := lookup(ctx, query, id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (s *Service) deleteUnusedRecipe(ctx context.Context, id string) (string, error) {
	var name string
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		query := "SELECT name FROM recipes WHERE id=? AND builtin=0"
		if s.store.Dialect == db.DialectPostgres {
			query += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, query, id).Scan(&name); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		// 等到配方行锁后再单独读取，才能看到刚提交的部署。
		var active int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM recipe_deployments WHERE recipe_id=? AND status IN ("+core.ActiveDeploymentStatusSQLIn+")", id).Scan(&active); err != nil {
			return fmt.Errorf("检查关联活跃部署失败: %w", err)
		}
		if active > 0 {
			return fmt.Errorf("%w: 该配方仍有 %d 个活跃部署运行中，请先停止部署后再删除", ErrConflict, active)
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM recipes WHERE id=? AND builtin=0", id)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrNotFound
		}
		return tx.Commit()
	})
	return name, err
}
