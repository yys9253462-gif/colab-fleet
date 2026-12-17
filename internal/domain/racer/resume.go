package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 原任务仍保留账号席位。正数为等待安装器接棒的租约截止时间，负数表示进程退出后可立即接管。
const resumableSQL = "max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL AND status IN " + ActiveTaskStatusesSQL

// PendingWinnerSQL 匹配仍持有待登记胜卡（review_json 含紧凑 Owned 节点）且尚未写入终态的不限轮数任务。
// Owned 仅由 reviewCheckpoint 以紧凑 JSON 写入。恢复有确定胜卡的手停任务时必须保留 cancelled，绝不恢复新申请。
const PendingWinnerSQL = `review_json LIKE '%"Owned":{%' AND max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL`
const recoverySQL = "(" + resumableSQL + " OR (status='cancelled' AND " + PendingWinnerSQL + "))"

// suspendIfNeeded 在取消执行但未写入用户取消时保留原任务。只有原执行者可以交出所有权。
// 读写失败也不得降为 cancelled；保留原记录，让启动恢复或失联接管再次核对。
func (s *Service) suspendIfNeeded(taskID string, logs []RacerLogEntry) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var status, owner, taskMode string
	var until int64
	err := db.RunWithRetry(ctx, 3, func() error {
		return s.store.Reader().QueryRowContext(ctx, "SELECT status,owner_id,suspend_requested,mode FROM racer_tasks WHERE id=?", taskID).Scan(&status, &owner, &until, &taskMode)
	})
	if err != nil {
		return s.settleStoppedAfterReadError(taskID, logs)
	}
	if owner != s.eventSource {
		return true
	}
	if status == "cancelled" {
		return false
	}
	if !isActiveTaskStatus(status) {
		return true
	}
	reason := "执行中断，恢复后将先核对云端申请。"
	if until > 0 {
		reason = "任务已挂起，升级完成后将核对云端申请并继续。"
	}
	s.publishTaskEvent(ctx, RacerLogEntry{Mode: taskMode, TaskID: taskID, Type: "task_suspended", Message: reason}, false)
	s.mu.RLock()
	if run := s.activeLogs[taskID]; run != nil {
		logs = append([]RacerLogEntry(nil), run.entries...)
	}
	s.mu.RUnlock()
	raw, _ := json.Marshal(logs)
	tail, _ := json.Marshal(taskLogTail(logs, listHistoryTaskMaxLogs))
	var changed int64
	err = db.RunWithRetry(ctx, 3, func() error {
		r, e := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='queued',owner_id='',owner_heartbeat_at=NULL,
   suspend_requested=CASE WHEN suspend_requested>0 THEN suspend_requested ELSE -1 END,logs_json=?,logs_tail_json=?
   WHERE id=? AND owner_id=? AND `+resumableSQL, string(raw), string(tail), taskID, s.eventSource)
		if e != nil {
			return e
		}
		changed, e = r.RowsAffected()
		return e
	})
	if err != nil {
		log.Printf("[星穹二代] 任务 %s 挂起写入失败，等待恢复核对", taskID)
		return true
	}
	if changed == 0 {
		// 与用户停止指令交错时，交给原终态分支结束收尾。
		if err := s.store.Reader().QueryRowContext(ctx, "SELECT status FROM racer_tasks WHERE id=? AND owner_id=?", taskID, s.eventSource).Scan(&status); err != nil {
			return s.settleStoppedAfterReadError(taskID, logs)
		}
		return status != "cancelled"
	}
	return true
}

// 只读连接持续出错时，用独立写入窗口核实用户停止指令，不能把升级挂起或已转移的任务改为取消。
func (s *Service) settleStoppedAfterReadError(taskID string, logs []RacerLogEntry) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	raw, _ := json.Marshal(logs)
	tail, _ := json.Marshal(taskLogTail(logs, listHistoryTaskMaxLogs))
	var changed int64
	err := db.RunWithRetry(ctx, 5, func() error {
		result, err := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET finished_at=?,logs_json=?,logs_tail_json=?
            WHERE id=? AND owner_id=? AND status='cancelled' AND finished_at IS NULL AND NOT (`+PendingWinnerSQL+`)`, core.UTCNowISO(), string(raw), string(tail), taskID, s.eventSource)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		return err
	})
	if err != nil || changed == 0 {
		log.Printf("[星穹二代] 未能确认任务 %s 为本机手动停止，保留原记录以供恢复", taskID)
		return true
	}
	// 回到原终态流程以保留 task_cancelled 事件和审计。即使再次故障，名额也已释放。
	return false
}

// resumeTask 在原 ID 下接管，旧执行者心跳及其更新失效。接管者尚未核对时不直接申请显卡。
func (s *Service) resumeTask(ctx context.Context, id, owner, beat string, lease int64) (bool, error) {
	if validatingUpgrade() || lease > s.nowUTC().Unix() {
		return false, nil
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.mu.RLock()
	owned := s.activeCancels[id] != nil || s.activeLogs[id] != nil
	s.mu.RUnlock()
	if owned || s.IsShuttingDown() {
		return false, nil
	}
	orig, err := s.GetTask(ctx, id)
	if err != nil || orig.MaxAttempts != 0 || orig.ZeroCUT4 || orig.FinishedAt != nil || (!isActiveTaskStatus(orig.Status) && orig.Status != "cancelled") {
		return false, err
	}
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return false, err
	}
	if string(mode) != orig.Mode {
		// 旧模式绝不接管或发起云端操作。
		// 对已确认失联的无胜卡可续跑任务转为 queued 并交还执行权，避免残留 running 阻断新模式下的面板升级。
		if !orig.PendingWinner {
			if isActiveTaskStatus(orig.Status) && (orig.Status != "queued" || owner != "" || beat != "" || lease == 0) {
				if err := db.RunWithRetry(ctx, 5, func() error {
					_, execErr := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks
						SET status='queued', owner_id='', owner_heartbeat_at=NULL,
						    suspend_requested=CASE WHEN suspend_requested>0 THEN suspend_requested ELSE -1 END
						WHERE id=? AND mode=? AND owner_id=? AND COALESCE(owner_heartbeat_at,'')=? AND suspend_requested=? AND `+resumableSQL+` AND NOT (`+PendingWinnerSQL+`)`,
						id, orig.Mode, owner, beat, lease)
					return execErr
				}); err != nil {
					return false, err
				}
			}
			return false, nil
		}
		old := &inactiveWinner{mode: orig.Mode, owner: owner, beat: beat, lease: lease}
		err = s.completePendingWinner(ctx, id, nil, "原运行模式的胜卡补登记已超时", old)
		if errors.Is(err, ErrTaskConflict) || errors.Is(err, ErrTaskNotFound) {
			return false, nil
		}
		return false, err
	}
	req := previousRequest(orig)
	var accounts, regions, priority, checkpoint string
	var multi int
	err = s.store.Reader().QueryRowContext(ctx, `SELECT auto_lock_holder,multi_region_enabled,account_ids_json,region_codes_json,gpu_priority_json,review_json FROM racer_tasks WHERE id=?`, id).Scan(&req.AutoLockHolder, &multi, &accounts, &regions, &priority, &checkpoint)
	if err != nil {
		return false, err
	}
	if json.Unmarshal([]byte(accounts), &req.AccountIDs) != nil || json.Unmarshal([]byte(regions), &req.RegionCodes) != nil || json.Unmarshal([]byte(priority), &req.GPUPriority) != nil {
		return false, errors.New("原任务参数损坏，已阻止自动派发")
	}
	req.MultiRegionEnabled = multi != 0 || len(req.RegionCodes) > 0 || (req.IncludeDirectRegion != nil && !*req.IncludeDirectRegion)
	req.OwnerID = s.eventSource
	req.ResumeFrom = &orig
	adjusted, err := resumeRecoveryWindow(checkpoint, beat, orig.Logs, s.nowUTC())
	if err != nil {
		return false, err
	}
	var taken bool
	err = db.RunWithRetry(ctx, 5, func() error {
		result, err := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status=CASE WHEN status='cancelled' THEN status ELSE 'pending' END,owner_id=?,owner_heartbeat_at=?,suspend_requested=0,review_json=?
    WHERE id=? AND owner_id=? AND COALESCE(owner_heartbeat_at,'')=? AND suspend_requested=? AND review_json=? AND `+recoverySQL, s.eventSource, s.nowUTC().Format(time.RFC3339Nano), adjusted, id, owner, beat, lease, checkpoint)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		taken = n == 1
		return err
	})
	if err != nil || !taken {
		return false, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.IsShuttingDown() {
		s.mu.Unlock()
		cancel()
		s.rollbackShutdownResume(id, orig.Logs)
		return false, nil
	}
	s.tasksWG.Add(2)
	s.activeCancels[id] = cancel
	s.mu.Unlock()
	go s.taskExecution(runCtx, cancel, id, req, req.RegionCodes, "system", orig.Mode)()
	return true, nil
}

// RecoverInterruptedTasks 仅供无 Redis 的单机启动，旧进程已退出。手动停止仅补办已确认胜卡的入池，绝不恢复申请。
func (s *Service) RecoverInterruptedTasks(ctx context.Context) (int64, error) {
	if s.store == nil || s.store.SQL == nil {
		return 0, nil
	}
	// 胜卡已入池、延迟补查前中断的任务：先只核对未闭合线索，再写结束时间。
	settled, held, err := s.settleRestartedReviews(ctx)
	if err != nil {
		return 0, err
	}
	// 告警未能写入的任务保留未结束状态，下次启动再核对。
	skip, args := "", []any{core.UTCNowISO()}
	for _, id := range held {
		skip += ",?"
		args = append(args, id)
	}
	if skip != "" {
		skip = " AND id NOT IN (" + skip[1:] + ")"
	}
	var n int64
	err = db.RunWithRetry(ctx, 5, func() error {
		r, err := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status=CASE WHEN status='succeeded' THEN 'succeeded' ELSE 'cancelled' END,finished_at=? WHERE `+UnsettledTaskSQL+` AND NOT (`+recoverySQL+`)`+skip, args...)
		if err != nil {
			return err
		}
		n, err = r.RowsAffected()
		return err
	})
	if err != nil {
		return 0, err
	}
	n += settled
	resumed, err := s.resumeAvailable(ctx, true)
	return n + resumed, err
}

func (s *Service) resumeAvailable(ctx context.Context, startup bool) (int64, error) {
	q := `SELECT id,owner_id,COALESCE(owner_heartbeat_at,''),suspend_requested FROM racer_tasks WHERE ` + recoverySQL
	// 首次启动同样要等安装器确认，不得用启动行为绕过尚未到期的升级租约。
	q += ` AND suspend_requested<=?`
	args := []any{s.nowUTC().Unix()}
	if !startup {
		// 单机还有可能在上次启动读取失效或切换模式时遗留无主任务。
		// 集群必须先走执行者超时判定，不能接管其他副本仍在运行的任务。
		if s.clustered {
			q += ` AND suspend_requested<>0 AND owner_id=''`
		}
	}
	rows, err := s.store.Reader().QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type item struct {
		id, owner, beat string
		lease           int64
	}
	var items []item
	for rows.Next() {
		var i item
		if err := rows.Scan(&i.id, &i.owner, &i.beat, &i.lease); err != nil {
			return 0, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rows.Close()
	var n int64
	var errs []error
	for _, i := range items {
		taken, err := s.resumeTask(ctx, i.id, i.owner, i.beat, i.lease)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			errs = append(errs, err)
		}
		if taken {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// 主写库在最终落盘窗口也不可用时，本实例仍在运行，不能等下次进程重启才释放名额。
// 只核对本次进程所有、已停止且缺少终态的任务，其他副本由各自的执行者和失联接管负责。
func (s *Service) settleOrphanedStops(ctx context.Context) error {
	if s.eventSource == "" {
		return nil
	}
	// 也覆盖首胜后延迟补查期间保持 finished_at 为空的 succeeded 行：执行协程已退出而终态落盘失败时，
	// 单机模式没有失联回收，这类行会一直占用并发名额并拦住面板与安装器升级。
	const scope = "owner_id=? AND status IN ('cancelled','succeeded') AND finished_at IS NULL AND NOT (" + PendingWinnerSQL + ")"
	rows, err := s.store.Reader().QueryContext(ctx, "SELECT id FROM racer_tasks WHERE "+scope, s.eventSource)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		// 排除刚创建或刚接管、还来不及注册执行协程的短窗口。
		s.startMu.Lock()
		s.mu.RLock()
		owned := s.activeCancels[id] != nil || s.activeLogs[id] != nil
		s.mu.RUnlock()
		s.startMu.Unlock()
		if owned {
			continue
		}
		if _, err := s.store.SQL.ExecContext(ctx, "UPDATE racer_tasks SET finished_at=? WHERE id=? AND "+scope, core.UTCNowISO(), id, s.eventSource); err != nil {
			return err
		}
	}
	return nil
}

// rollbackShutdownResume 在接管任务后瞬间遭遇进程停机时安全交还执行权：
// 对可续跑任务写入 queued 挂起；对手停待登记胜卡任务同步释放 owner_id、清空心跳并置 suspend_requested=-1，
// 使集群其他副本无需等待 5 分钟心跳超时即可接管补登记。
func (s *Service) rollbackShutdownResume(taskID string, logs []RacerLogEntry) {
	if s.suspendIfNeeded(taskID, logs) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := db.RunWithRetry(ctx, 3, func() error {
		_, err := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks
			SET owner_id='', owner_heartbeat_at=NULL,
			    suspend_requested=CASE WHEN suspend_requested>0 THEN suspend_requested ELSE -1 END
			WHERE id=? AND owner_id=? AND status='cancelled' AND `+PendingWinnerSQL, taskID, s.eventSource)
		return err
	}); err != nil {
		log.Printf("[星穹二代] 停机回滚释放手停待登记胜卡 %s 所有权失败，将由集群超时接管", taskID)
	}
}

// settleRestartedReviews 处理 succeeded 但未写结束时间、review_json 仍有未闭合线索的任务。
// 只按原线索读取云端清单，不发新申请：查到未入池的实例就双查释放，查不清就写持久告警，最后写结束时间。
// held 为告警写入失败、需保留未结束状态的任务。
func (s *Service) settleRestartedReviews(ctx context.Context) (n int64, held []string, err error) {
	type pendingTask struct{ id, mode, raw, created string }
	// 只处理当前激活模式的任务；其他模式的任务保持未结束，切回原模式重启后再核对，避免演练模式越界操作实机账号。
	active, modeErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT id,COALESCE(mode,''),COALESCE(review_json,''),COALESCE(created_at,'') FROM racer_tasks
	    WHERE status='succeeded' AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')<>'' AND NOT (`+recoverySQL+`)`)
	if err != nil {
		return 0, nil, err
	}
	var tasks []pendingTask
	for rows.Next() {
		var t pendingTask
		if err := rows.Scan(&t.id, &t.mode, &t.raw, &t.created); err != nil {
			rows.Close()
			return 0, nil, err
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	for _, t := range tasks {
		var cp reviewCheckpoint
		if t.raw == "" || json.Unmarshal([]byte(t.raw), &cp) != nil {
			continue
		}
		open := map[string]bool{}
		for id, r := range cp.Accounts {
			if r != nil && slices.ContainsFunc(r.Claims, func(c ReviewClaim) bool { return !c.Resolved }) {
				open[id] = true
			}
		}
		if len(open) == 0 {
			continue
		}
		if modeErr != nil || t.mode != string(active) {
			held = append(held, t.id)
			continue
		}
		started, _ := time.Parse(time.RFC3339, t.created)
		left := s.recheckRestartedClaims(ctx, t.id, t.mode, cp, open, started)
		if len(left) > 0 {
			if err := s.warnRestartedClaims(ctx, t.id, t.mode, cp, left); err != nil {
				log.Printf("[星穹二代] 抢卡任务 %s 重启补查告警写入失败: %v", t.id, err)
				held = append(held, t.id)
				continue
			}
		}
		var done int64
		err := db.RunWithRetry(ctx, 5, func() error {
			r, err := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET finished_at=? WHERE id=? AND status='succeeded' AND finished_at IS NULL AND review_json=?`, core.UTCNowISO(), t.id, t.raw)
			if err != nil {
				return err
			}
			done, err = r.RowsAffected()
			return err
		})
		n += done
		if err != nil {
			return n, held, err
		}
	}
	return n, held, nil
}

// recheckRestartedClaims 返回仍无法确认的账号。已入池的实例不释放，读数报错、不确定或匹配不足均列入返回值。
func (s *Service) recheckRestartedClaims(ctx context.Context, taskID, mode string, cp reviewCheckpoint, open map[string]bool, started time.Time) []string {
	c := newContinuousRun(ctx, s, taskID, mode, s.eventSource)
	defer c.close()
	c.records = cp.Accounts
	var left []string
	for _, id := range slices.Sorted(maps.Keys(open)) {
		expected := 0
		for _, cl := range c.records[id].Claims {
			if !cl.Resolved {
				expected++
			}
		}
		check, cancel := context.WithTimeout(c.svc.shutdownContext(), 25*time.Second)
		snap, err := c.query(check, c.request(id))
		cancel()
		if err != nil {
			left = append(left, id)
			continue
		}
		matched := 0
		failed := false
		for _, card := range snap.Owned {
			if card == nil || card.AccountID != id || card.ColabEndpoint == "" {
				continue
			}
			held, err := c.registered(ctx, card)
			if err != nil {
				failed = true
				continue
			}
			if held {
				continue
			}
			matched++
			ok, err := s.releaseWithGuard(ctx, ReleaseRequest{Reviewed: true, AccountID: card.AccountID, RuntimeID: card.RuntimeID, ColabEndpoint: card.ColabEndpoint,
				EndpointURL: card.EndpointURL, CLISessionName: card.CLISessionName, EnforceDoubleCheck: true, Mode: mode, ManagedCLI: card.ManagedCLI})
			if !ok || err != nil {
				failed = true
				continue
			}
			// 与运行期退卡一致：推进账号同步版本，防止启动时在途的旧扫描把已停的卡重新纳管。
			if err := s.reconcileReleasedPeer(ctx, started, card); err != nil {
				log.Printf("[星穹二代] 抢卡任务 %s 重启补查释放后本地核对失败：%v", taskID, err)
			}
		}
		if failed || snap.Uncertain || matched < expected {
			left = append(left, id)
		}
	}
	return left
}

// warnRestartedClaims 按显卡池未定位提示的契约逐条登记告警（单个 account_id 与非空 endpoint），
// 同时把 review_alert 追加进任务日志并推送事件流，抢卡页与显卡池都能看到。
func (s *Service) warnRestartedClaims(ctx context.Context, taskID, mode string, cp reviewCheckpoint, left []string) error {
	msg := fmt.Sprintf("抢卡任务在胜卡入池后、补查其他创建请求前中断。重启后仍有 %d 个账号的创建请求无法确认是否建出实例，可能仍在计费。请到 Colab 管理会话核对，或在显卡池扫描游离卡。", len(left))
	type notice struct{ account, endpoint, owner string }
	var notices []notice
	for _, id := range left {
		r := cp.Accounts[id]
		owner := ""
		if r != nil && r.Baseline != nil {
			owner = r.Baseline.Owner
		}
		seen := map[string]bool{}
		if r != nil {
			for _, cl := range r.Claims {
				if cl.Resolved {
					continue
				}
				if ep := restartClaimLabel(cl); !seen[ep] {
					seen[ep] = true
					notices = append(notices, notice{id, ep, owner})
				}
			}
		}
		if len(seen) == 0 {
			notices = append(notices, notice{id, "未定位的创建请求", owner})
		}
	}
	ev := s.publishTaskEvent(ctx, RacerLogEntry{Type: "review_alert", TaskID: taskID, Mode: mode, Message: msg}, false)
	return db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stamp := core.UTCNowISO()
		for _, n := range notices {
			meta := map[string]string{"account_id": n.account, "endpoint": n.endpoint, "mode": mode, "phase": "restart_peer_recheck"}
			if n.owner != "" {
				meta["owner"] = n.owner
			}
			raw, _ := json.Marshal(meta)
			if _, err := tx.ExecContext(ctx, `INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at) VALUES(?,?,'racer.winner_unlocated',?,'warning',?,?,?)`,
				"aud-"+uuid.NewString(), "system", taskID, msg, string(raw), stamp); err != nil {
				return err
			}
		}
		var rawLogs string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(logs_json,'') FROM racer_tasks WHERE id=?`, taskID).Scan(&rawLogs); err != nil {
			return err
		}
		var logs []RacerLogEntry
		if rawLogs != "" {
			_ = json.Unmarshal([]byte(rawLogs), &logs)
		}
		logs = append(logs, ev)
		data, _ := json.Marshal(logs)
		tail, _ := json.Marshal(taskLogTail(logs, listHistoryTaskMaxLogs))
		if _, err := tx.ExecContext(ctx, `UPDATE racer_tasks SET logs_json=?, logs_tail_json=? WHERE id=? AND status='succeeded' AND finished_at IS NULL`, string(data), string(tail), taskID); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// restartClaimLabel 为未闭合线索给出可核对的标识：已知端点优先，其次 CLI 会话名，均不含凭据。
func restartClaimLabel(cl ReviewClaim) string {
	if ep := strings.TrimSpace(cl.Endpoint); ep != "" {
		return ep
	}
	if name := strings.TrimSpace(cl.Name); name != "" {
		return "CLI 会话 " + name
	}
	if cl.Accelerator != "" {
		return "未定位的 " + cl.Accelerator + " 创建请求"
	}
	return "未定位的创建请求"
}
