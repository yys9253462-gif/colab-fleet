package racer

import (
	"context"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"log"
	"time"
)

const ownerHeartbeatInterval = 30 * time.Second
const staleOwnerLimit = 5 * time.Minute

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
			result, err := s.store.SQL.ExecContext(check, "UPDATE racer_tasks SET owner_heartbeat_at=? WHERE id=? AND status IN "+ActiveTaskStatusesSQL, core.UTCNowISO(), id)
			stop()
			if err == nil {
				var n int64
				n, err = result.RowsAffected()
				if err == nil && n == 0 {
					cancel()
					return
				}
			}
			if err == nil {
				last = time.Now()
			} else if time.Since(last) > staleOwnerLimit/2 {
				cancel()
				return
			}
		}
	}
}

// RunOwnerRecovery 供接入分布式总线的控制面和后台实例调用。数据库条件更新允许多个副本同时巡检。
func (s *Service) RunOwnerRecovery(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.recoverStaleOwners(ctx, time.Now().UTC()); err != nil && ctx.Err() == nil {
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
	cutoff := now.Add(-staleOwnerLimit)
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id,owner_heartbeat_at FROM racer_tasks WHERE status IN `+ActiveTaskStatusesSQL+`
 AND owner_heartbeat_at IS NOT NULL AND owner_heartbeat_at<?`, cutoff.Format(time.RFC3339))
	if err != nil {
		return err
	}
	defer rows.Close()
	type candidate struct{ id, stamp string }
	var pending []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.stamp); err != nil {
			return err
		}
		at, ok := core.ParseUTCTimestamp(c.stamp)
		if !ok || !at.Before(cutoff) {
			continue
		}
		s.mu.RLock()
		owned := s.activeCancels[c.id] != nil
		s.mu.RUnlock()
		if !owned {
			pending = append(pending, c)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range pending {
		result, err := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='cancelled',finished_at=? WHERE id=? AND owner_heartbeat_at=? AND status IN `+ActiveTaskStatusesSQL, now.Format(time.RFC3339), c.id, c.stamp)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		s.mu.RLock()
		onStopped := s.onTasksStopped
		s.mu.RUnlock()
		if onStopped != nil {
			onStopped([]string{c.id})
		}
		// 只收回任务名额，不能推测云端是否建卡或代替用户停卡。
		s.writeAudit(ctx, "system", "racer.owner_expired", c.id, "warning", "抢卡执行者心跳已超时，请同步账号并在显卡池核对在途申请", core.UTCNowISO())
	}
	return nil
}
