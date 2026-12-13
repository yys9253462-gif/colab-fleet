// 本文件实现抢卡任务执行者数据库心跳续期与失联僵死任务自动回收（含升级前历史空心跳兜底与写锁重试）。
package racer

import (
	"context"
	"database/sql"
	"log"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	ownerHeartbeatInterval = 30 * time.Second
	staleOwnerLimit        = 5 * time.Minute
	// legacyNullHeartbeatLimit 升级前历史空心跳任务宽容兜底阈值，避免滚动升级瞬时误杀旧版活跃任务同时防止永久占坑。
	legacyNullHeartbeatLimit = 24 * time.Hour
)

// 从数据库确认任务仍归执行者所有。写入长时间不可用时，应在回收阈值之前停止继续申请。
func (s *Service) watchOwner(ctx context.Context, id string, cancel context.CancelFunc) {
	last := time.Now()
	tick := time.NewTicker(ownerHeartbeatInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			check, stop := context.WithTimeout(ctx, 10*time.Second)
			n, err := s.touchOwnerHeartbeat(check, id)
			stop()
			if err == nil {
				if n == 0 {
					cancel()
					return
				}
				last = time.Now()
			} else if time.Since(last) > staleOwnerLimit/2 {
				cancel()
				return
			}
		}
	}
}

func (s *Service) touchOwnerHeartbeat(ctx context.Context, id string) (int64, error) {
	var affected int64
	err := db.RunWithRetry(ctx, 3, func() error {
		result, execErr := s.store.SQL.ExecContext(
			ctx,
			"UPDATE racer_tasks SET owner_heartbeat_at=? WHERE id=? AND status IN "+ActiveTaskStatusesSQL,
			s.nowUTC().Format("2006-01-02T15:04:05Z"),
			id,
		)
		if execErr != nil {
			return execErr
		}
		n, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return rowsErr
		}
		affected = n
		return nil
	})
	return affected, err
}

// RunOwnerRecovery 供接入分布式总线的控制面和后台实例调用。数据库条件更新允许多个副本同时巡检。
func (s *Service) RunOwnerRecovery(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.recoverStaleOwners(ctx, s.nowUTC()); err != nil && ctx.Err() == nil {
			log.Print("检查失联抢卡任务失败，下次巡检将重试")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) recoverStaleOwners(ctx context.Context, now time.Time) error {
	nowUTC := now.UTC()
	cutoff := nowUTC.Add(-staleOwnerLimit)
	legacyCutoff := nowUTC.Add(-legacyNullHeartbeatLimit)

	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, owner_heartbeat_at, COALESCE(created_at, '') FROM racer_tasks WHERE status IN `+ActiveTaskStatusesSQL,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	type candidate struct {
		id           string
		hasHeartbeat bool
		stamp        string
	}
	var pending []candidate
	for rows.Next() {
		var (
			id        string
			hb        sql.NullString
			createdAt string
		)
		if err := rows.Scan(&id, &hb, &createdAt); err != nil {
			return err
		}
		s.mu.RLock()
		owned := s.activeCancels[id] != nil
		s.mu.RUnlock()
		if owned {
			continue
		}
		if hb.Valid && strings.TrimSpace(hb.String) != "" {
			at, ok := core.ParseUTCTimestamp(hb.String)
			if !ok || !at.Before(cutoff) {
				continue
			}
			pending = append(pending, candidate{id: id, hasHeartbeat: true, stamp: hb.String})
			continue
		}
		// 历史空心跳（NULL 或空串）任务：创建时间为空或已超过 24 小时宽容阈值即视作升级前僵死任务予以回收。
		if strings.TrimSpace(createdAt) != "" {
			cat, ok := core.ParseUTCTimestamp(createdAt)
			if !ok || !cat.Before(legacyCutoff) {
				continue
			}
		}
		pending = append(pending, candidate{id: id, hasHeartbeat: false})
	}
	if err := rows.Err(); err != nil {
		return err
	}

	finishedAt := nowUTC.Format(time.RFC3339)
	var firstErr error
	for _, c := range pending {
		var affected int64
		recErr := db.RunWithRetry(ctx, 5, func() error {
			var (
				result  sql.Result
				execErr error
			)
			if c.hasHeartbeat {
				result, execErr = s.store.SQL.ExecContext(
					ctx,
					`UPDATE racer_tasks SET status='cancelled', finished_at=? WHERE id=? AND owner_heartbeat_at=? AND status IN `+ActiveTaskStatusesSQL,
					finishedAt, c.id, c.stamp,
				)
			} else {
				result, execErr = s.store.SQL.ExecContext(
					ctx,
					`UPDATE racer_tasks SET status='cancelled', finished_at=? WHERE id=? AND (owner_heartbeat_at IS NULL OR owner_heartbeat_at='') AND status IN `+ActiveTaskStatusesSQL,
					finishedAt, c.id,
				)
			}
			if execErr != nil {
				return execErr
			}
			n, rowsErr := result.RowsAffected()
			if rowsErr != nil {
				return rowsErr
			}
			affected = n
			return nil
		})
		if recErr != nil {
			if firstErr == nil {
				firstErr = recErr
			}
			continue
		}
		if affected == 0 {
			continue
		}
		s.mu.RLock()
		onStopped := s.onTasksStopped
		s.mu.RUnlock()
		if onStopped != nil {
			onStopped([]string{c.id})
		}
		// 只收回任务名额，不能推测云端是否建卡或代替用户停卡。
		auditDetail := "抢卡执行者心跳已超时，请同步账号并在显卡池核对在途申请"
		if !c.hasHeartbeat {
			auditDetail = "升级前遗留空心跳抢卡任务已超期，已自动收回任务名额，请在显卡池核对关联账号"
		}
		s.writeAudit(ctx, "system", "racer.owner_expired", c.id, "warning", auditDetail, nowUTC.Format("2006-01-02T15:04:05Z"))
	}
	return firstErr
}
