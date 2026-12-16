// 本文件实现抢卡任务执行者数据库心跳续期与失联僵死任务自动回收（含写锁重试）。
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
)

// 从数据库确认任务仍归执行者所有。写入长时间不可用时，应在回收阈值之前停止继续申请。
func (s *Service) watchOwner(ctx context.Context, id string, cancel context.CancelFunc) {
	last := s.nowUTC()
	tick := time.NewTicker(ownerHeartbeatInterval)
	defer tick.Stop()
	checkpoint := time.NewTicker(2 * time.Second)
	defer checkpoint.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-checkpoint.C:
			// 另一副本可能在本实例处于最长五分钟退避时发出停止。先核对再刷日志；只读库查询套 4 秒独立超时，避免挂起阻塞续租与停派保护。
			var status, owner string
			var requested int64
			readCtx, stopRead := context.WithTimeout(ctx, 4*time.Second)
			err := s.store.Reader().QueryRowContext(readCtx, "SELECT status,owner_id,suspend_requested FROM racer_tasks WHERE id=?", id).Scan(&status, &owner, &requested)
			stopRead()
			if err == nil &&
				(status == "cancelled" || requested > 0 || (owner != "" && owner != s.eventSource)) {
				cancel()
			}
			s.flushRunningLog(ctx, id)
		case <-tick.C:
			check, stop := context.WithTimeout(ctx, 10*time.Second)
			n, err := s.touchOwnerHeartbeat(check, id)
			stop()
			if err == nil {
				if n == 0 {
					cancel()
					return
				}
				last = s.nowUTC()
			} else if s.clustered && s.nowUTC().Sub(last) > staleOwnerLimit/2 {
				// 只停止派发。watchOwner 在执行者实际退出时由 stopOwner 结束，
				// 期间仍需继续续租，防止迟到回执同时被另一实例复核和处置。
				cancel()
			}
		}
	}
}

func (s *Service) touchOwnerHeartbeat(ctx context.Context, id string) (int64, error) {
	var affected int64
	err := db.RunWithRetry(ctx, 3, func() error {
		result, execErr := s.store.SQL.ExecContext(
			ctx,
			"UPDATE racer_tasks SET owner_heartbeat_at=? WHERE id=? AND ((owner_id='' AND suspend_requested=0) OR owner_id=?) AND "+UnsettledTaskSQL,
			s.nowUTC().Format("2006-01-02T15:04:05Z"),
			id, s.eventSource,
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

// RunSuspendedRecovery 在更新中断或未完成交接时恢复已确认停派的任务。服务仍活跃的实例不得抢占。
func (s *Service) RunSuspendedRecovery(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.settleOrphanedStops(ctx); err != nil && ctx.Err() == nil {
			log.Print("结束已退出执行者的停止记录失败，稍后重试")
		}
		if _, err := s.resumeAvailable(ctx, false); err != nil && ctx.Err() == nil {
			log.Print("恢复已挂起任务失败，稍后重试")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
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

	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, owner_heartbeat_at, COALESCE(created_at, ''),owner_id,suspend_requested, CASE WHEN `+recoverySQL+` THEN 1 ELSE 0 END FROM racer_tasks WHERE `+UnsettledTaskSQL,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	type candidate struct {
		id        string
		stamp     string
		malformed bool
		owner     string
		lease     int64
		resume    bool
	}
	var pending []candidate
	for rows.Next() {
		var (
			id        string
			hb        sql.NullString
			createdAt string
			owner     string
			lease     int64
			resume    int
		)
		if err := rows.Scan(&id, &hb, &createdAt, &owner, &lease, &resume); err != nil {
			return err
		}
		s.mu.RLock()
		owned := s.activeCancels[id] != nil
		s.mu.RUnlock()
		if owned {
			continue
		}
		// 旧控制面不会续心跳（库中为 NULL 或空串），也不会出现在本进程的 activeCancels 中。
		// 严格保留 478d0e7 滚动升级保护约定：严禁仅凭创建时间回收 NULL/空串旧任务。
		if !hb.Valid || hb.String == "" {
			continue
		}
		trimmedHB := strings.TrimSpace(hb.String)
		if trimmedHB != "" {
			if at, ok := core.ParseUTCTimestamp(trimmedHB); ok {
				if !at.Before(cutoff) {
					continue
				}
				pending = append(pending, candidate{id: id, stamp: hb.String, owner: owner, lease: lease, resume: resume != 0})
				continue
			}
		}
		// 纯空白心跳串或无法解析的畸形非空时间戳：退化按 created_at 兜底判定，若超期或创建时间同样畸形则告警回收防永久占坑。
		if trimmedCreated := strings.TrimSpace(createdAt); trimmedCreated != "" {
			if cat, ok := core.ParseUTCTimestamp(trimmedCreated); ok && !cat.Before(cutoff) {
				continue
			}
		}
		rawDesc := "(纯空白)"
		if trimmedHB != "" {
			rawDesc = SanitizeErrorText(trimmedHB, 64)
		}
		log.Printf("[星穹二代] 检测到抢卡任务 %s 存在空白或畸形心跳时间戳（%s），已纳入失联任务回收", id, rawDesc)
		pending = append(pending, candidate{id: id, stamp: hb.String, owner: owner, lease: lease, resume: resume != 0, malformed: true})
	}
	if err := rows.Err(); err != nil {
		return err
	}

	finishedAt := nowUTC.Format(time.RFC3339)
	var firstErr error
	for _, c := range pending {
		if c.resume {
			if c.lease <= nowUTC.Unix() {
				if _, err := s.resumeTask(ctx, c.id, c.owner, c.stamp, c.lease); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			continue
		}
		var affected int64
		recErr := db.RunWithRetry(ctx, 5, func() error {
			result, execErr := s.store.SQL.ExecContext(ctx,
				`UPDATE racer_tasks SET status=CASE WHEN status='succeeded' THEN 'succeeded' ELSE 'cancelled' END, finished_at=? WHERE id=? AND owner_heartbeat_at=? AND owner_id=? AND NOT (`+PendingWinnerSQL+`) AND `+UnsettledTaskSQL,
				finishedAt, c.id, c.stamp, c.owner)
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
		s.writeAudit(ctx, "system", "racer.owner_expired", c.id, "warning", auditDetail, nowUTC.Format("2006-01-02T15:04:05Z"))
	}
	return firstErr
}
