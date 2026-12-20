// 本文件实现抢卡任务执行者数据库心跳续期与失联僵死任务自动回收（含写锁重试）。
package racer

import (
	"context"
	"database/sql"
	"encoding/json"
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
			"UPDATE racer_tasks SET owner_heartbeat_at=? WHERE id=? AND owner_id=? AND "+UnsettledTaskSQL,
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

// RunSuspendedRecovery 在更新中断或未完成交接时恢复已确认停派的任务，并周期补查挂起手停/留置任务的未闭合创建线索。
// 优先完成轻量本地收尾与挂起恢复，再执行可能涉及外部云端查询的未闭合线索补查，避免慢网络阻塞快速恢复。
// 服务仍活跃的实例不得抢占。
func (s *Service) RunSuspendedRecovery(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	wakeCh := s.reviewWakeCh
	for ctx.Err() == nil {
		if err := s.settleOrphanedStops(ctx); err != nil && ctx.Err() == nil {
			log.Print("结束已退出执行者的停止记录失败，稍后重试")
		}
		if _, err := s.resumeAvailable(ctx, false); err != nil && ctx.Err() == nil {
			log.Print("恢复已挂起任务失败，稍后重试")
		}
		if _, _, err := s.settleRestartedReviews(ctx, false); err != nil && ctx.Err() == nil {
			log.Print("补查未结清任务的云端创建线索失败，稍后重试")
		}
		select {
		case <-ctx.Done():
			return
		case <-wakeCh:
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
	// 面板升级候选新版验证期持有排他锁期间禁止抢占任务、写死终态或接触云端。
	if validatingUpgrade() {
		return nil
	}
	nowUTC := now.UTC()
	cutoff := nowUTC.Add(-staleOwnerLimit)

	const cols = `SELECT id, owner_heartbeat_at, COALESCE(created_at, ''), owner_id, suspend_requested, CASE WHEN ` + recoverySQL + ` THEN 1 ELSE 0 END, COALESCE(status, ''), COALESCE(mode, ''), COALESCE(review_json, '') FROM racer_tasks`
	rows, err := s.store.Reader().QueryContext(
		ctx,
		cols+` WHERE status IN `+ActiveTaskStatusesSQL+
			` UNION ALL `+
			cols+` WHERE status IN ('succeeded','cancelled') AND finished_at IS NULL AND (COALESCE(owner_heartbeat_at,'')<>'' OR (status='cancelled' AND `+PendingWinnerSQL+`) OR (`+PendingReviewClaimsSQL+`))`,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	type candidate struct {
		id         string
		stamp      string
		createdAt  string
		malformed  bool
		owner      string
		lease      int64
		resume     bool
		status     string
		mode       string
		reviewJSON string
	}
	var pending []candidate
	for rows.Next() {
		var (
			id         string
			hb         sql.NullString
			createdAt  string
			owner      string
			lease      int64
			resume     int
			status     string
			mode       string
			reviewJSON string
		)
		if err := rows.Scan(&id, &hb, &createdAt, &owner, &lease, &resume, &status, &mode, &reviewJSON); err != nil {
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
				pending = append(pending, candidate{id: id, stamp: hb.String, createdAt: createdAt, owner: owner, lease: lease, resume: resume != 0, status: status, mode: mode, reviewJSON: reviewJSON})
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
		pending = append(pending, candidate{id: id, stamp: hb.String, createdAt: createdAt, owner: owner, lease: lease, resume: resume != 0, malformed: true, status: status, mode: mode, reviewJSON: reviewJSON})
	}
	if err := rows.Err(); err != nil {
		return err
	}

	loopStart := time.Now()
	var firstErr error
	for _, c := range pending {
		var curNow time.Time
		if s.nowFunc != nil {
			curNow = s.nowUTC()
		} else {
			curNow = nowUTC.Add(time.Since(loopStart))
		}
		finishedAt := curNow.Format(time.RFC3339)
		if c.resume {
			if c.lease <= curNow.Unix() {
				if _, err := s.resumeTask(ctx, c.id, c.owner, c.stamp, c.lease); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			continue
		}
		if (c.status == "succeeded" || c.status == "cancelled") && hasOpenReviewStateAt(c.reviewJSON, curNow) {
			settled, recErr := s.recoverStaleOpenClaims(ctx, c.id, c.status, c.mode, c.owner, c.stamp, c.createdAt, c.reviewJSON, curNow, finishedAt)
			if recErr != nil && firstErr == nil {
				firstErr = recErr
			}
			if !settled {
				continue
			}
			s.mu.RLock()
			onStopped := s.onTasksStopped
			s.mu.RUnlock()
			if onStopped != nil {
				onStopped([]string{c.id})
			}
			auditDetail := "抢卡执行者心跳已超时，已完成未闭合云端线索核对与告警收尾"
			s.writeAudit(ctx, "system", "racer.owner_expired", c.id, "warning", auditDetail, curNow.Format("2006-01-02T15:04:05Z"))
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
		s.writeAudit(ctx, "system", "racer.owner_expired", c.id, "warning", auditDetail, curNow.Format("2006-01-02T15:04:05Z"))
	}
	return firstErr
}

// recoverStaleOpenClaims 在集群失联回收含未闭合云端创建线索的 succeeded / cancelled 任务前，
// 先按模式隔离检查并原子抢占收尾权，执行只查不申核对、双查释放迟到卡或写入持久化未定位告警后再写 finished_at。
func (s *Service) recoverStaleOpenClaims(ctx context.Context, taskID, status, mode, oldOwner, oldStamp, createdAt, reviewRaw string, nowUTC time.Time, finishedAt string) (bool, error) {
	if validatingUpgrade() {
		return false, nil
	}
	s.reviewRecheckMu.Lock()
	defer s.reviewRecheckMu.Unlock()

	activeMode, modeErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if modeErr != nil {
		// 只读库读取运行模式异常时绝不误清主写库所有权，原样返回错误等待下次巡检重试。
		return false, modeErr
	}
	if mode != string(activeMode) {
		// 跨模式绝不触碰旧模式云端也不写死 finished_at，仅释放失联旧执行权并置 suspend_requested=-1 留待切回原模式后自动补查。
		err := db.RunWithRetry(ctx, 5, func() error {
			_, execErr := s.store.SQL.ExecContext(ctx,
				`UPDATE racer_tasks SET owner_id='', owner_heartbeat_at=NULL,
				        suspend_requested=CASE WHEN suspend_requested>0 THEN suspend_requested ELSE -1 END
				 WHERE id=? AND owner_heartbeat_at=? AND owner_id=? AND status=? AND finished_at IS NULL AND NOT (`+PendingWinnerSQL+`)`,
				taskID, oldStamp, oldOwner, status)
			return execErr
		})
		return false, err
	}

	var cp reviewCheckpoint
	if json.Unmarshal([]byte(reviewRaw), &cp) != nil {
		return false, nil
	}
	if nowUTC.IsZero() {
		nowUTC = s.nowUTC()
	}
	open := openReviewAccountsAt(cp, nowUTC)
	if len(open) == 0 {
		return false, nil
	}

	// 每次抢占使用实时时钟作为 claimBeat，避免多任务顺序补查时复用循环开始前的过期时间戳。
	claimBeat := nowUTC.Format("2006-01-02T15:04:05Z")
	var claimed int64
	if err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx,
			`UPDATE racer_tasks SET owner_id=?, owner_heartbeat_at=?
			 WHERE id=? AND owner_heartbeat_at=? AND owner_id=? AND status=? AND finished_at IS NULL AND review_json=? AND NOT (`+PendingWinnerSQL+`)`,
			s.eventSource, claimBeat, taskID, oldStamp, oldOwner, status, reviewRaw)
		if execErr != nil {
			return execErr
		}
		claimed, execErr = res.RowsAffected()
		return execErr
	}); err != nil {
		return false, err
	}
	if claimed == 0 {
		return false, nil
	}

	budgetCtx, cancelBudget := s.recheckBudgetContext(ctx, defaultBackgroundRecheckBudget)
	defer cancelBudget()
	// 占锁期间启动心跳续租，防止慢核对期间被集群其他副本误判失联并发重复查卡/双写告警。
	stopHB := s.startRecheckHeartbeat(budgetCtx, taskID, s.eventSource, claimBeat)
	started, _ := core.ParseUTCTimestamp(createdAt)
	persistCP, alertCP, left, partialUpdated, deferred := s.recheckRestartedClaims(budgetCtx, false, taskID, mode, cp, open, started)
	curReviewRaw := reviewRaw
	if deferred {
		if partialUpdated {
			s.persistPartialRecheckCheckpoint(ctx, taskID, s.eventSource, curReviewRaw, true, persistCP)
		}
		finalBeat := stopHB()
		s.releaseDeadRecheckOwner(ctx, taskID, s.eventSource, finalBeat)
		return false, nil
	}
	if finishedAt == "" {
		finishedAt = s.nowUTC().Format(time.RFC3339)
	}
	finSpec := recheckFinishSpec{
		ownerID:      s.eventSource,
		statusFilter: status,
		oldReviewRaw: curReviewRaw,
		newReviewRaw: marshalRecheckCheckpointOrFallback(persistCP, curReviewRaw),
		finishedAt:   finishedAt,
	}
	var (
		done int64
		err  error
	)
	if len(left) > 0 {
		sourceType := "restart_peer_recheck"
		if status == "cancelled" {
			sourceType = "restart_stop_recheck"
		}
		done, err = s.settleRecheckWithAlerts(ctx, taskID, mode, sourceType, alertCP, left, &finSpec)
	} else {
		done, err = s.settleRecheckClean(ctx, taskID, finSpec)
	}
	if err != nil || done == 0 {
		if err != nil {
			log.Printf("[星穹二代] 集群失联任务 %s 原子结清失败，保留未结清状态：%v", taskID, err)
		}
		if partialUpdated {
			s.persistPartialRecheckCheckpoint(ctx, taskID, s.eventSource, curReviewRaw, true, persistCP)
		}
		finalBeat := stopHB()
		s.releaseDeadRecheckOwner(ctx, taskID, s.eventSource, finalBeat)
		if err != nil {
			return false, err
		}
		return false, nil
	}
	_ = stopHB()
	return true, nil
}
