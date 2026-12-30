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
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// validatingUpgrade 判断当前进程是否正处于安装器升级验证排他锁保护期内（可由包内单测注入模拟）。
var validatingUpgrade = detectValidatingUpgrade

// 原任务仍保留账号席位。正数为等待安装器接棒的租约截止时间，负数表示进程退出后可立即接管。
const resumableSQL = "max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL AND status IN " + ActiveTaskStatusesSQL

// PendingWinnerSQL 匹配仍持有待登记胜卡（review_json 含紧凑 Owned 节点）且尚未写入终态的不限轮数任务。
// Owned 仅由 reviewCheckpoint 以紧凑 JSON 写入。恢复有确定胜卡的手停任务时必须保留 cancelled，绝不恢复新申请。
const PendingWinnerSQL = `review_json LIKE '%"Owned":{%' AND max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL`

// PendingReviewClaimsSQL 匹配无待登记胜卡但 review_json 非空非空对象（可能含未闭合创建线索、人工核对端点、
// 退卡后未结清隔离态或已截断/损坏检查点，交由 Go 层 json.Unmarshal 与 openReviewAccountsAt 精确判定）的未结清不限轮数任务。
const PendingReviewClaimsSQL = `TRIM(COALESCE(review_json,'')) NOT IN ('', '{}', 'null') AND max_attempts=0 AND zero_cu_t4=0 AND finished_at IS NULL`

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
	suspendEvent := RacerLogEntry{
		Mode:      taskMode,
		TaskID:    taskID,
		Type:      "task_suspended",
		Message:   reason,
		Timestamp: s.nowUTC().Format(time.RFC3339Nano),
	}
	s.mu.RLock()
	if run := s.activeLogs[taskID]; run != nil {
		logs = append([]RacerLogEntry(nil), run.entries...)
	}
	s.mu.RUnlock()
	logsToSave := taskLogTail(append(append([]RacerLogEntry(nil), logs...), suspendEvent), MaxTaskLogEntries)
	raw, _ := json.Marshal(logsToSave)
	tail, _ := json.Marshal(taskLogTail(logsToSave, listHistoryTaskMaxLogs))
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
		// 与用户停止指令交错时，交给原终态分支结束收尾，严禁提前广播 task_suspended。
		if err := s.store.Reader().QueryRowContext(ctx, "SELECT status FROM racer_tasks WHERE id=? AND owner_id=?", taskID, s.eventSource).Scan(&status); err != nil {
			return s.settleStoppedAfterReadError(taskID, logs)
		}
		return status != "cancelled"
	}
	s.publishTaskEvent(ctx, suspendEvent, false)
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
            WHERE id=? AND owner_id=? AND status='cancelled' AND finished_at IS NULL AND NOT (`+PendingWinnerSQL+`) AND NOT (`+PendingReviewClaimsSQL+`) AND logs_json NOT LIKE '%服务停机排水超时%'`, core.UTCNowISO(), string(raw), string(tail), taskID, s.eventSource)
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
		s.recordCorruptResumeAudit(ctx, id, orig.Mode, "原任务参数 JSON 损坏，已阻止自动恢复派发，请人工核对云端会话。")
		return false, errors.New("原任务参数损坏，已阻止自动派发")
	}
	req.MultiRegionEnabled = multi != 0 || len(req.RegionCodes) > 0 || (req.IncludeDirectRegion != nil && !*req.IncludeDirectRegion)
	req.OwnerID = s.eventSource
	req.ResumeFrom = &orig
	adjusted, err := resumeRecoveryWindow(checkpoint, beat, orig.Logs, s.nowUTC())
	if err != nil {
		s.recordCorruptResumeAudit(ctx, id, orig.Mode, "原任务核对检查点 review_json 损坏，已阻止自动恢复，请人工核对云端会话。")
		return false, err
	}
	// 仅在真正抢占数据库所有权与启动本地协程的窄窗口持有 startMu，降低对并发 StartTask 的阻塞。
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.mu.RLock()
	owned = s.activeCancels[id] != nil || s.activeLogs[id] != nil
	s.mu.RUnlock()
	if owned || s.IsShuttingDown() || validatingUpgrade() {
		return false, nil
	}
	var taken bool
	err = db.RunWithRetry(ctx, 5, func() error {
		result, err := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status=CASE WHEN status='cancelled' THEN status ELSE 'pending' END,owner_id=?,owner_heartbeat_at=?,suspend_requested=0,review_json=?
    WHERE id=? AND status=? AND owner_id=? AND COALESCE(owner_heartbeat_at,'')=? AND suspend_requested=? AND review_json=? AND `+recoverySQL, s.eventSource, s.nowUTC().Format(time.RFC3339Nano), adjusted, id, orig.Status, owner, beat, lease, checkpoint)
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

// recordCorruptResumeAudit 对因 JSON 损坏而无法自动恢复或补查的任务落盘一次性人工告警，防止静默丢线索或日志刷屏；
// 尽力从 account_ids_json 补齐非空 account_id（解析失败或为空时兜底写 "__corrupt_task__"），防止告警被显卡池与账单对账器静默过滤。
func (s *Service) recordCorruptResumeAudit(ctx context.Context, taskID, mode, detail string) error {
	if s == nil || s.store == nil || s.store.SQL == nil || taskID == "" {
		return nil
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	var accountIDs []string
	var rawAccounts string
	if err := s.store.Reader().QueryRowContext(writeCtx, `SELECT COALESCE(account_ids_json,'') FROM racer_tasks WHERE id=?`, taskID).Scan(&rawAccounts); err == nil {
		var parsed []string
		if json.Unmarshal([]byte(rawAccounts), &parsed) == nil {
			for _, id := range parsed {
				if trimmed := strings.TrimSpace(id); trimmed != "" && !slices.Contains(accountIDs, trimmed) {
					accountIDs = append(accountIDs, trimmed)
				}
			}
		}
	}
	if len(accountIDs) == 0 {
		accountIDs = []string{"__corrupt_task__"}
	}
	var firstErr error
	for _, accID := range accountIDs {
		var exists int
		if err := s.store.Reader().QueryRowContext(writeCtx,
			`SELECT COUNT(1) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=? AND detail=? AND metadata_json LIKE ?`,
			taskID, detail, `%"account_id":"`+accID+`"%`).Scan(&exists); err == nil && exists > 0 {
			continue
		}
		metaRaw, _ := json.Marshal(map[string]any{
			"account_id":        accID,
			"mode":              mode,
			"endpoint":          "",
			"endpoint_is_label": true,
			"claim_label":       "损坏的任务恢复记录",
			"phase":             "corrupt_resume_checkpoint",
		})
		if _, err := s.store.SQL.ExecContext(writeCtx,
			`INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at) VALUES(?,'system','racer.winner_unlocated',?,'warning',?,?,?)`,
			"aud-"+uuid.NewString(), taskID, detail, string(metaRaw), s.nowUTC().Format(time.RFC3339Nano)); err != nil {
			log.Printf("[星穹二代] 任务 %s 账号 %s 损坏检查点兜底告警写入失败：%v", taskID, accID, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// RecoverInterruptedTasks 仅供无 Redis 的单机启动，旧进程已退出。手动停止仅补办已确认胜卡的入池，绝不恢复申请。
func (s *Service) RecoverInterruptedTasks(ctx context.Context) (int64, error) {
	if s.store == nil || s.store.SQL == nil {
		return 0, nil
	}
	// 胜卡已入池或手停收尾前中断、仍含未闭合线索的任务：先只查不申核对并释放/告警，再写结束时间。
	settled, held, err := s.settleRestartedReviews(ctx, true)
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

// openReviewAccounts 返回 review_json 检查点中仍含未闭合创建线索、未核清人工端点或退卡后未结清隔离态的账号集合。
func openReviewAccounts(cp reviewCheckpoint) map[string]bool {
	return openReviewAccountsAt(cp, time.Now().UTC())
}

func openReviewAccountsAt(cp reviewCheckpoint, now time.Time) map[string]bool {
	open := map[string]bool{}
	for id, r := range cp.Accounts {
		if r == nil {
			continue
		}
		if strings.TrimSpace(r.ManualEndpoint) != "" ||
			slices.ContainsFunc(r.Claims, func(c ReviewClaim) bool { return !c.Resolved }) ||
			hasPostCreateIsolationAt(r, now) {
			open[id] = true
		}
	}
	return open
}

// hasOpenReviewState 反序列化 review_json 并精确判断是否存在未闭合创建线索或待人工核对端点。
func hasOpenReviewState(raw string) bool {
	return hasOpenReviewStateAt(raw, time.Now().UTC())
}

func hasOpenReviewStateAt(raw string, now time.Time) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	var cp reviewCheckpoint
	if json.Unmarshal([]byte(raw), &cp) != nil {
		// 损坏的非空检查点绝不可被静默视作无线索而直接写死终态。
		return true
	}
	return len(openReviewAccountsAt(cp, now)) > 0
}

// 主写库在最终落盘窗口也不可用时，本实例仍在运行，不能等下次进程重启才释放名额。
// 集群模式下只核对本次进程所有、已停止且缺少终态的任务；单机模式下无其他在线副本，
// 对已退出且不含未闭合线索的无主或旧进程遗留任务一并收尾，防止永久占坑阻断新建抢卡与自更新。
func (s *Service) settleOrphanedStops(ctx context.Context) error {
	if s.eventSource == "" {
		return nil
	}
	const baseScope = "status IN ('cancelled','succeeded') AND finished_at IS NULL AND NOT (" + PendingWinnerSQL + ")"
	var (
		rows *sql.Rows
		err  error
	)
	if s.clustered {
		rows, err = s.store.Reader().QueryContext(ctx, "SELECT id, COALESCE(owner_id,''), COALESCE(owner_heartbeat_at,''), COALESCE(created_at,''), COALESCE(review_json,'') FROM racer_tasks WHERE owner_id=? AND "+baseScope, s.eventSource)
	} else {
		rows, err = s.store.Reader().QueryContext(ctx, "SELECT id, COALESCE(owner_id,''), COALESCE(owner_heartbeat_at,''), COALESCE(created_at,''), COALESCE(review_json,'') FROM racer_tasks WHERE "+baseScope)
	}
	if err != nil {
		return err
	}
	type orphanRow struct{ id, owner, beat, created, raw string }
	var items []orphanRow
	for rows.Next() {
		var item orphanRow
		if err := rows.Scan(&item.id, &item.owner, &item.beat, &item.created, &item.raw); err != nil {
			rows.Close()
			return err
		}
		items = append(items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := s.nowUTC()
	cutoff := now.Add(-staleOwnerLimit)
	for _, item := range items {
		// 单机模式下若发现异主（owner_id 非空且非本实例），仅在其心跳或创建时间明确过期超过 staleOwnerLimit 时视作已退出旧进程孤儿，
		// 避免在共享库误清理另一活跃副本或无法判定时效的非标准记录。
		if item.owner != "" && item.owner != s.eventSource {
			stale := false
			if ts, ok := core.ParseUTCTimestamp(strings.TrimSpace(item.beat)); ok {
				stale = ts.Before(cutoff)
			} else if strings.TrimSpace(item.beat) == "" {
				if cts, ok := core.ParseUTCTimestamp(strings.TrimSpace(item.created)); ok {
					stale = cts.Before(cutoff)
				}
			}
			if !stale {
				continue
			}
		}
		// 仍含未闭合创建线索、损坏检查点或人工核对端点的任务交由 settleRestartedReviews 核对，严禁直接写死结束时间。
		if hasOpenReviewStateAt(item.raw, now) {
			continue
		}
		// 排除刚创建或刚接管、还来不及注册执行协程的短窗口。
		s.startMu.Lock()
		s.mu.RLock()
		owned := s.activeCancels[item.id] != nil || s.activeLogs[item.id] != nil
		s.mu.RUnlock()
		s.startMu.Unlock()
		if owned {
			continue
		}
		if _, err := s.store.SQL.ExecContext(ctx,
			"UPDATE racer_tasks SET finished_at=? WHERE id=? AND COALESCE(owner_id,'')=? AND COALESCE(review_json,'')=? AND "+baseScope,
			core.UTCNowISO(), item.id, item.owner, item.raw); err != nil {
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

const (
	// defaultStartupRecheckBudget 单机启动阶段同步重启补查的总超时预算（显著低于健康检查窗口），
	// 避免慢上游或慢释放阻塞网络监听就绪；超预算任务将留置由 RunSuspendedRecovery 后台接力完成。
	defaultStartupRecheckBudget = 15 * time.Second
	// defaultBackgroundRecheckBudget 运行期后台巡检单轮未闭合线索补查总超时预算。
	defaultBackgroundRecheckBudget = 90 * time.Second
)

func (s *Service) recheckBudgetContext(parent context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if budget <= 0 {
		budget = defaultStartupRecheckBudget
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	stopAfter := context.AfterFunc(s.shutdownContext(), cancel)
	return ctx, func() {
		stopAfter()
		cancel()
	}
}

const recheckHeartbeatInterval = 30 * time.Second

// startRecheckHeartbeat 在重启/失联补查占锁期间每 30 秒续写 owner_heartbeat_at，
// 避免多账号核对耗时超过心跳阈值时被集群其他副本抢占重复查卡或双写告警；
// 返回的停止函数会等待续租协程完全退出并回传最新已落库的心跳时间戳，供 releaseDeadRecheckOwner 精准放锁。
func (s *Service) startRecheckHeartbeat(parent context.Context, taskID, ownerID, initialBeat string) func() string {
	if s == nil || s.store == nil || s.store.SQL == nil || taskID == "" || ownerID == "" {
		return func() string { return initialBeat }
	}
	hbCtx, cancel := context.WithCancel(parent)
	var (
		mu      sync.Mutex
		curBeat = initialBeat
		wg      sync.WaitGroup
		once    sync.Once
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(recheckHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				nextBeat := s.nowUTC().Format("2006-01-02T15:04:05Z")
				writeCtx, stopWrite := context.WithTimeout(hbCtx, 3*time.Second)
				err := db.RunWithRetry(writeCtx, 2, func() error {
					_, execErr := s.store.SQL.ExecContext(writeCtx,
						`UPDATE racer_tasks SET owner_heartbeat_at=? WHERE id=? AND owner_id=? AND status IN ('succeeded','cancelled') AND finished_at IS NULL`,
						nextBeat, taskID, ownerID)
					return execErr
				})
				stopWrite()
				if err == nil {
					mu.Lock()
					curBeat = nextBeat
					mu.Unlock()
				}
			}
		}
	}()
	return func() string {
		once.Do(func() {
			cancel()
			wg.Wait()
		})
		mu.Lock()
		defer mu.Unlock()
		return curBeat
	}
}

func (s *Service) persistPartialRecheckCheckpoint(ctx context.Context, taskID, claimOwner, oldRaw string, claimedByUs bool, persistCP reviewCheckpoint) {
	nextRaw, mErr := json.Marshal(persistCP)
	if mErr != nil {
		log.Printf("[星穹二代] 抢卡任务 %s 阶段补查检查点序列化失败：%v", taskID, mErr)
		return
	}
	writeCtx, stopWrite := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stopWrite()
	err := db.RunWithRetry(writeCtx, 3, func() error {
		if claimedByUs {
			_, execErr := s.store.SQL.ExecContext(writeCtx, `UPDATE racer_tasks SET review_json=? WHERE id=? AND owner_id=? AND status IN ('succeeded','cancelled') AND finished_at IS NULL AND review_json=?`,
				string(nextRaw), taskID, claimOwner, oldRaw)
			return execErr
		}
		_, execErr := s.store.SQL.ExecContext(writeCtx, `UPDATE racer_tasks SET review_json=? WHERE id=? AND status IN ('succeeded','cancelled') AND finished_at IS NULL AND review_json=?`,
			string(nextRaw), taskID, oldRaw)
		return execErr
	})
	if err != nil {
		log.Printf("[星穹二代] 抢卡任务 %s 回写阶段补查检查点失败：%v", taskID, err)
	}
}

func (s *Service) releaseDeadRecheckOwner(ctx context.Context, taskID, ownerID, beat string) {
	if ownerID == "" && beat == "" {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if relErr := db.RunWithRetry(writeCtx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(writeCtx, `UPDATE racer_tasks
			SET owner_id='', owner_heartbeat_at=NULL,
			    suspend_requested=CASE WHEN suspend_requested>0 THEN suspend_requested ELSE -1 END
			WHERE id=? AND status IN ('succeeded','cancelled') AND finished_at IS NULL
			  AND COALESCE(owner_id,'')=? AND COALESCE(owner_heartbeat_at,'')=?`,
			taskID, ownerID, beat)
		return execErr
	}); relErr != nil {
		log.Printf("[星穹二代] 留置任务 %s 释放已退出执行权失败：%v", taskID, relErr)
	}
}

// settleRestartedReviews 处理 succeeded 或 cancelled 但未写结束时间、review_json 仍有未闭合线索的任务。
// 只按原线索读取云端清单，不发新申请：查到未入池的实例就双查释放，查不清就写持久告警，最后写结束时间。
// startup=true 表示单机启动阶段（旧进程已退出，受启动总超时预算保护避免阻塞监听就绪）；
// startup=false 表示运行期周期巡检（跳过本进程与集群其他活跃副本任务）。
// held 为跨模式、升级验证中、告警写入失败或超启动预算待后台重试、需保留未结束状态的任务。
func (s *Service) settleRestartedReviews(ctx context.Context, startup bool) (n int64, held []string, err error) {
	if s.store == nil || s.store.SQL == nil {
		return 0, nil, nil
	}
	s.reviewRecheckMu.Lock()
	defer s.reviewRecheckMu.Unlock()

	type pendingTask struct{ id, status, mode, ownerID, beat, raw, created string }
	// 只处理当前激活模式的任务；其他模式的任务交还已失效执行权并保持未结束，切回原模式后由周期巡检自动核对，
	// 既避免演练模式越界操作实机账号，也避免已死旧执行者的残留心跳阻断另一模式的面板与安装器升级。
	active, modeErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT id,COALESCE(status,''),COALESCE(mode,''),COALESCE(owner_id,''),COALESCE(owner_heartbeat_at,''),COALESCE(review_json,''),COALESCE(created_at,'') FROM racer_tasks
	    WHERE status IN ('succeeded','cancelled') AND finished_at IS NULL AND NOT (`+recoverySQL+`)
	      AND TRIM(COALESCE(review_json,'')) NOT IN ('', '{}', 'null')`)
	if err != nil {
		return 0, nil, err
	}
	var tasks []pendingTask
	for rows.Next() {
		var t pendingTask
		if err := rows.Scan(&t.id, &t.status, &t.mode, &t.ownerID, &t.beat, &t.raw, &t.created); err != nil {
			rows.Close()
			return 0, nil, err
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	budget := defaultBackgroundRecheckBudget
	if startup {
		budget = s.startupRecheckBudget
		if budget <= 0 {
			budget = defaultStartupRecheckBudget
		}
	}
	budgetCtx, cancelBudget := s.recheckBudgetContext(ctx, budget)
	defer cancelBudget()

	for _, t := range tasks {
		if t.raw == "" {
			continue
		}
		var cp reviewCheckpoint
		if json.Unmarshal([]byte(t.raw), &cp) != nil {
			if validatingUpgrade() {
				held = append(held, t.id)
				continue
			}
			if !startup {
				s.startMu.Lock()
				s.mu.RLock()
				owned := s.activeCancels[t.id] != nil || s.activeLogs[t.id] != nil
				clustered := s.clustered
				selfOwner := s.eventSource
				s.mu.RUnlock()
				s.startMu.Unlock()
				if owned || (clustered && t.ownerID != "" && t.ownerID != selfOwner) {
					continue
				}
			}
			log.Printf("[星穹二代] 抢卡任务 %s 的待核对检查点 review_json 已损坏，记录人工核对告警并收尾", t.id)
			if auditErr := s.recordCorruptResumeAudit(ctx, t.id, t.mode, "待核对任务的 review_json 损坏，无法自动完成云端释放核对，请人工检查 Colab 会话与显卡池游离卡。"); auditErr != nil {
				held = append(held, t.id)
				continue
			}
			var done int64
			finErr := db.RunWithRetry(ctx, 5, func() error {
				r, execErr := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET finished_at=?, owner_id='', owner_heartbeat_at=NULL,
					suspend_requested=CASE WHEN suspend_requested>0 THEN suspend_requested ELSE -1 END
					WHERE id=? AND COALESCE(owner_id,'')=? AND status IN ('succeeded','cancelled') AND finished_at IS NULL AND review_json=?`,
					core.UTCNowISO(), t.id, t.ownerID, t.raw)
				if execErr != nil {
					return execErr
				}
				done, execErr = r.RowsAffected()
				return execErr
			})
			if finErr != nil {
				held = append(held, t.id)
				continue
			}
			n += done
			continue
		}
		open := openReviewAccountsAt(cp, s.nowUTC())
		if len(open) == 0 {
			// 仅含已过期历史 ReleasedAt 等无需云端查询的残余字段时，无需等待升级验证锁即可本地补写 finished_at 释放占坑。
			if !startup {
				s.startMu.Lock()
				s.mu.RLock()
				owned := s.activeCancels[t.id] != nil || s.activeLogs[t.id] != nil
				clustered := s.clustered
				selfOwner := s.eventSource
				s.mu.RUnlock()
				s.startMu.Unlock()
				if owned || (clustered && t.ownerID != "" && t.ownerID != selfOwner) {
					continue
				}
			}
			var done int64
			_ = db.RunWithRetry(ctx, 3, func() error {
				r, execErr := s.store.SQL.ExecContext(ctx,
					`UPDATE racer_tasks SET finished_at=? WHERE id=? AND COALESCE(owner_id,'')=? AND status IN ('succeeded','cancelled') AND finished_at IS NULL AND review_json=?`,
					core.UTCNowISO(), t.id, t.ownerID, t.raw)
				if execErr != nil {
					return execErr
				}
				done, execErr = r.RowsAffected()
				return execErr
			})
			n += done
			continue
		}
		if validatingUpgrade() {
			// 面板升级验证锁持有期间绝不阻塞启动就绪或接触云端，留置待放锁后由 RunSuspendedRecovery 补查。
			held = append(held, t.id)
			continue
		}
		if !startup {
			// 排除本进程仍在执行收尾的任务（含刚创建/刚接管的短窗口）。
			s.startMu.Lock()
			s.mu.RLock()
			owned := s.activeCancels[t.id] != nil || s.activeLogs[t.id] != nil
			clustered := s.clustered
			selfOwner := s.eventSource
			s.mu.RUnlock()
			s.startMu.Unlock()
			if owned {
				continue
			}
			// 集群模式下带其他副本 owner_id 的行由该副本或 recoverStaleOwners 超时接管，周期巡检绝不提前抢占。
			if clustered && t.ownerID != "" && t.ownerID != selfOwner {
				continue
			}
		}
		if modeErr != nil {
			// 当前运行模式读取异常时不贸然改动任务执行权，留置待下一轮巡检重试。
			held = append(held, t.id)
			continue
		}
		if t.mode != string(active) {
			// 旧执行者已退出时释放失效的 owner_id 与 owner_heartbeat_at，保留未结清状态与未闭合线索，
			// 使另一模式的面板升级不被死执行者心跳卡死，切回原模式后由 RunSuspendedRecovery 自动补查结清。
			s.releaseDeadRecheckOwner(ctx, t.id, t.ownerID, t.beat)
			held = append(held, t.id)
			continue
		}
		if budgetCtx.Err() != nil {
			if startup {
				s.releaseDeadRecheckOwner(ctx, t.id, t.ownerID, t.beat)
			}
			held = append(held, t.id)
			continue
		}
		claimOwner := t.ownerID
		claimBeat := t.beat
		claimedByUs := false
		if !startup {
			claimOwner = s.eventSource
			if claimOwner == "" {
				claimOwner = "recheck-local"
			}
			claimBeat = s.nowUTC().Format("2006-01-02T15:04:05Z")
			var claimed int64
			claimErr := db.RunWithRetry(budgetCtx, 5, func() error {
				res, execErr := s.store.SQL.ExecContext(budgetCtx, `UPDATE racer_tasks
					SET owner_id=?, owner_heartbeat_at=?
					WHERE id=? AND COALESCE(owner_id,'')=? AND COALESCE(owner_heartbeat_at,'')=?
					  AND status=? AND finished_at IS NULL AND review_json=? AND NOT (`+PendingWinnerSQL+`)`,
					claimOwner, claimBeat, t.id, t.ownerID, t.beat, t.status, t.raw)
				if execErr != nil {
					return execErr
				}
				claimed, execErr = res.RowsAffected()
				return execErr
			})
			if claimErr != nil {
				if budgetCtx.Err() != nil {
					held = append(held, t.id)
					continue
				}
				return n, held, claimErr
			}
			if claimed == 0 {
				// 已被集群其他控制面副本抢先原子抢占，或任务已结清/被修改；绝不重复查询云端与双写告警。
				continue
			}
			claimedByUs = true
		}
		stopHB := func() string { return claimBeat }
		if claimedByUs {
			stopHB = s.startRecheckHeartbeat(budgetCtx, t.id, claimOwner, claimBeat)
		}
		started, _ := core.ParseUTCTimestamp(t.created)
		persistCP, alertCP, left, partialUpdated, deferred := s.recheckRestartedClaims(budgetCtx, startup, t.id, t.mode, cp, open, started)
		if deferred {
			// 启动超时预算耗尽或外部上下文取消：仅序列化未受失败/不确定污染的 persistCP 回写阶段成果，
			// 并留置任务交由 RunSuspendedRecovery 后台接力完成，绝不阻塞启动也不提前写死终态。
			if partialUpdated {
				s.persistPartialRecheckCheckpoint(ctx, t.id, claimOwner, t.raw, claimedByUs, persistCP)
			}
			finalBeat := stopHB()
			if claimedByUs || startup {
				s.releaseDeadRecheckOwner(ctx, t.id, claimOwner, finalBeat)
			}
			held = append(held, t.id)
			continue
		}
		finSpec := recheckFinishSpec{
			oldReviewRaw: t.raw,
			newReviewRaw: marshalRecheckCheckpointOrFallback(persistCP, t.raw),
			finishedAt:   core.UTCNowISO(),
		}
		if claimedByUs {
			finSpec.ownerID = claimOwner
		}
		var (
			done int64
			err  error
		)
		if len(left) > 0 {
			sourceType := "restart_peer_recheck"
			if t.status == "cancelled" {
				sourceType = "restart_stop_recheck"
			}
			done, err = s.settleRecheckWithAlerts(ctx, t.id, t.mode, sourceType, alertCP, left, &finSpec)
		} else {
			done, err = s.settleRecheckClean(ctx, t.id, finSpec)
		}
		n += done
		if err != nil {
			log.Printf("[星穹二代] 抢卡任务 %s 重启补查原子结清失败，保留未结清状态：%v", t.id, err)
			if partialUpdated {
				s.persistPartialRecheckCheckpoint(ctx, t.id, claimOwner, t.raw, claimedByUs, persistCP)
			}
			finalBeat := stopHB()
			if claimedByUs || startup {
				s.releaseDeadRecheckOwner(ctx, t.id, claimOwner, finalBeat)
			}
			held = append(held, t.id)
			continue
		}
		finalBeat := stopHB()
		if done == 0 {
			if claimedByUs || startup {
				s.releaseDeadRecheckOwner(ctx, t.id, claimOwner, finalBeat)
			}
		}
	}
	return n, held, nil
}

type restartFailedCard struct {
	endpoint    string
	kind        string
	sessionName string
	accelerator string
}

type restartUnresolvedAccount struct {
	accountID   string
	failedCards []restartFailedCard
}

func cardClaimKind(card *AllocateResult) string {
	if card == nil {
		return ""
	}
	if card.PublicV1Beta {
		return "public"
	}
	if card.ManagedCLI {
		return "cli"
	}
	return "legacy"
}

// cloneReviewCheckpoint 深拷贝检查点，确保阶段持久化副本 persistCP 与告警去重副本 alertCP 严格隔离，
// 防止释放失败或快照不确定分支原地修改 Claims.Resolved 后随阶段回写污染数据库。
func cloneReviewCheckpoint(cp reviewCheckpoint) reviewCheckpoint {
	out := reviewCheckpoint{
		VaultBlocked:    cp.VaultBlocked,
		PoolRejects:     cp.PoolRejects,
		StaggerAccounts: cp.StaggerAccounts,
	}
	if cp.Owned != nil {
		ownedCopy := *cp.Owned
		out.Owned = &ownedCopy
	}
	if cp.Alerts != nil {
		out.Alerts = maps.Clone(cp.Alerts)
	}
	if cp.Accounts != nil {
		out.Accounts = make(map[string]*reviewRecord, len(cp.Accounts))
		for id, r := range cp.Accounts {
			if r == nil {
				continue
			}
			rc := *r
			if r.Baseline != nil {
				b := *r.Baseline
				b.Endpoints = slices.Clone(r.Baseline.Endpoints)
				b.Registered = slices.Clone(r.Baseline.Registered)
				b.BoundClaims = slices.Clone(r.Baseline.BoundClaims)
				b.Owned = slices.Clone(r.Baseline.Owned)
				rc.Baseline = &b
			}
			rc.Claims = slices.Clone(r.Claims)
			if r.Hardware != nil {
				rc.Hardware = maps.Clone(r.Hardware)
			}
			if r.A100Wait != nil {
				rc.A100Wait = maps.Clone(r.A100Wait)
			}
			rc.Deferred = slices.Clone(r.Deferred)
			if r.Measuring != nil {
				rc.Measuring = maps.Clone(r.Measuring)
			}
			out.Accounts[id] = &rc
		}
	}
	return out
}

// recheckRestartedClaims 返回相互隔离的持久化阶段检查点 persistCP、告警去重工作副本 alertCP、
// 仍无法确认的账号清单 left、是否有已确认的阶段进展 partialUpdated，以及是否命中总超时预算 deferred。
// 已入池的实例不释放但计入已覆盖，读数报错、不确定、释放失败或匹配不足均列入返回值；
// 释放失败、不确定快照或中途超时的未处置线索绝不在 persistCP 中置为 Resolved=true。
func (s *Service) recheckRestartedClaims(budgetCtx context.Context, startup bool, taskID, mode string, cp reviewCheckpoint, open map[string]bool, started time.Time) (persistCP, alertCP reviewCheckpoint, left []restartUnresolvedAccount, partialUpdated bool, deferred bool) {
	persistCP = cloneReviewCheckpoint(cp)
	alertCP = cloneReviewCheckpoint(cp)
	c := newContinuousRun(budgetCtx, s, taskID, mode, s.eventSource)
	defer c.close()
	c.records = alertCP.Accounts
	for _, id := range slices.Sorted(maps.Keys(open)) {
		if budgetCtx.Err() != nil {
			return persistCP, alertCP, left, partialUpdated, true
		}
		persistRec := persistCP.Accounts[id]
		alertRec := alertCP.Accounts[id]
		expected := 0
		if persistRec != nil {
			for _, cl := range persistRec.Claims {
				if !cl.Resolved {
					expected++
				}
			}
		}
		// 纯 ManualEndpoint 账号（无未闭合创建线索）先在本地核查是否已入池或已被管理员 wack- 核销，
		// 避免无谓云端请求以及因云端瞬时故障复活已核销的告警。
		if expected == 0 && persistRec != nil {
			if manualEP := strings.TrimSpace(persistRec.ManualEndpoint); manualEP != "" {
				var inPool bool
				localCtx, cancelLocal := context.WithTimeout(budgetCtx, 3*time.Second)
				_ = s.store.Reader().QueryRowContext(localCtx, `SELECT EXISTS(SELECT 1 FROM pool_nodes
					WHERE account_id=? AND mode=? AND source_type='colab' AND status!='stopped' AND colab_endpoint=?)`,
					id, mode, manualEP).Scan(&inPool)
				resolvedLocal := inPool || c.manualResolved(localCtx, id, manualEP, ReviewSnapshot{})
				cancelLocal()
				if budgetCtx.Err() != nil {
					return persistCP, alertCP, left, partialUpdated, true
				}
				if resolvedLocal {
					persistRec.ManualEndpoint = ""
					persistRec.Claims = nil
					if alertRec != nil {
						alertRec.ManualEndpoint = ""
						alertRec.Claims = nil
					}
					partialUpdated = true
					continue
				}
			}
		}
		req := c.request(id)
		// 重启补查只用于释放迟到实例、绝不入池，清空优先实测队列并置 SkipMeasure 跳过远端隧道显存实测（O-01）。
		req.MeasureFirst = nil
		req.SkipMeasure = true
		check, cancel := context.WithTimeout(budgetCtx, 25*time.Second)
		snap, err := c.query(check, req)
		cancel()
		if err != nil {
			if budgetCtx.Err() != nil {
				return persistCP, alertCP, left, partialUpdated, true
			}
			left = append(left, restartUnresolvedAccount{accountID: id})
			continue
		}
		matched := 0
		failed := false
		var failedCards []restartFailedCard
		ownedCards := make([]*AllocateResult, 0, len(snap.Owned))
		for _, card := range snap.Owned {
			if card != nil && card.AccountID == id && card.ColabEndpoint != "" {
				ownedCards = append(ownedCards, card)
			}
		}
		coveredCards := make([]*AllocateResult, 0, len(ownedCards))
		usedPoolEndpoints := make(map[string]bool)
		recordFailedCard := func(card *AllocateResult) {
			ep := strings.TrimSpace(card.ColabEndpoint)
			if ep == "" {
				return
			}
			if !slices.ContainsFunc(failedCards, func(f restartFailedCard) bool { return f.endpoint == ep }) {
				failedCards = append(failedCards, restartFailedCard{
					endpoint:    ep,
					kind:        cardClaimKind(card),
					sessionName: strings.TrimSpace(card.CLISessionName),
					accelerator: strings.TrimSpace(card.GPUType),
				})
			}
			// 仅在告警去重副本 alertRec 中标记覆盖，严禁污染持久化副本 persistRec。
			if alertRec != nil {
				markRestartClaimCovered(alertRec.Claims, card, snap.BoundClaims)
			}
		}
		for idx, card := range ownedCards {
			if budgetCtx.Err() != nil {
				if !snap.Uncertain && len(coveredCards) > 0 && persistRec != nil {
					minOpen := len(failedCards) + (len(ownedCards) - idx)
					if pruneCoveredPersistClaims(persistRec, coveredCards, snap.BoundClaims, minOpen) {
						partialUpdated = true
					}
				}
				return persistCP, alertCP, left, partialUpdated, true
			}
			held, err := c.registered(budgetCtx, card)
			if err != nil {
				if budgetCtx.Err() != nil {
					if !snap.Uncertain && len(coveredCards) > 0 && persistRec != nil {
						minOpen := len(failedCards) + (len(ownedCards) - idx)
						if pruneCoveredPersistClaims(persistRec, coveredCards, snap.BoundClaims, minOpen) {
							partialUpdated = true
						}
					}
					return persistCP, alertCP, left, partialUpdated, true
				}
				failed = true
				recordFailedCard(card)
				continue
			}
			if held {
				usedPoolEndpoints[strings.TrimSpace(card.ColabEndpoint)] = true
				claimCovered := expected == 0 || (alertRec != nil && markRestartClaimCovered(alertRec.Claims, card, snap.BoundClaims))
				if claimCovered {
					matched++
					if !snap.Uncertain {
						coveredCards = append(coveredCards, card)
					}
				}
				continue
			}
			relReq := ReleaseRequest{Reviewed: true, AccountID: card.AccountID, RuntimeID: card.RuntimeID, ColabEndpoint: card.ColabEndpoint,
				EndpointURL: card.EndpointURL, CLISessionName: card.CLISessionName, EnforceDoubleCheck: true, Mode: mode, ManagedCLI: card.ManagedCLI}
			var ok bool
			if startup {
				// 启动阶段释放必须服从启动总超时预算与取消信号，严禁被 WithoutCancel 3 分钟超时卡死监听就绪；
				// 若被预算截断，立即返回 deferred=true 交由后台 RunSuspendedRecovery 接力释放。
				ok, err = s.allocator.Release(budgetCtx, relReq)
			} else {
				// 后台补查阶段采用 releaseWithBudget 保留 90 秒总预算与停机取消感知，防止剥离取消阻塞占锁。
				ok, err = s.releaseWithBudget(budgetCtx, relReq)
			}
			if errors.Is(err, ErrInPool) {
				usedPoolEndpoints[strings.TrimSpace(card.ColabEndpoint)] = true
				claimCovered := expected == 0 || (alertRec != nil && markRestartClaimCovered(alertRec.Claims, card, snap.BoundClaims))
				if claimCovered {
					matched++
					if !snap.Uncertain {
						coveredCards = append(coveredCards, card)
					}
				}
				continue
			}
			if !ok || err != nil {
				if budgetCtx.Err() != nil {
					if !snap.Uncertain && len(coveredCards) > 0 && persistRec != nil {
						minOpen := len(failedCards) + (len(ownedCards) - idx)
						if pruneCoveredPersistClaims(persistRec, coveredCards, snap.BoundClaims, minOpen) {
							partialUpdated = true
						}
					}
					return persistCP, alertCP, left, partialUpdated, true
				}
				failed = true
				recordFailedCard(card)
				continue
			}
			claimCovered := expected == 0 || (alertRec != nil && markRestartClaimCovered(alertRec.Claims, card, snap.BoundClaims))
			if claimCovered {
				matched++
				if !snap.Uncertain {
					coveredCards = append(coveredCards, card)
				}
			}
			// 与运行期退卡一致：推进账号同步版本，防止启动时在途的旧扫描把已停的卡重新纳管。
			if err := s.reconcileReleasedPeer(budgetCtx, started, card); err != nil {
				log.Printf("[星穹二代] 抢卡任务 %s 重启补查释放后本地核对失败：%v", taskID, err)
			}
		}
		// 真实 ReviewAllocation 契约下已入池端点只进 snap.Registered 而跳过 snap.Owned；
		// 遍历完 snap.Owned 后，对仍未闭合的线索补查 snap.Registered 与 pool_nodes 活跃纳管证据。
		if alertRec != nil {
			for i := range alertRec.Claims {
				if alertRec.Claims[i].Resolved {
					continue
				}
				if budgetCtx.Err() != nil {
					if !snap.Uncertain && len(coveredCards) > 0 && persistRec != nil {
						minOpen := max(len(failedCards), expected-matched)
						if minOpen < 1 {
							minOpen = 1
						}
						if pruneCoveredPersistClaims(persistRec, coveredCards, snap.BoundClaims, minOpen) {
							partialUpdated = true
						}
					}
					return persistCP, alertCP, left, partialUpdated, true
				}
				ep, pooled, pErr := s.findRegisteredPoolEndpointForClaim(budgetCtx, id, mode, alertRec.Claims[i], snap.Registered, usedPoolEndpoints)
				if pErr != nil {
					if budgetCtx.Err() != nil {
						if !snap.Uncertain && len(coveredCards) > 0 && persistRec != nil {
							minOpen := max(len(failedCards), expected-matched)
							if minOpen < 1 {
								minOpen = 1
							}
							if pruneCoveredPersistClaims(persistRec, coveredCards, snap.BoundClaims, minOpen) {
								partialUpdated = true
							}
						}
						return persistCP, alertCP, left, partialUpdated, true
					}
					failed = true
					continue
				}
				if pooled {
					usedPoolEndpoints[ep] = true
					matched++
					alertRec.Claims[i].Resolved = true
					if !snap.Uncertain {
						coveredCards = append(coveredCards, &AllocateResult{
							AccountID:      id,
							ColabEndpoint:  ep,
							CLISessionName: alertRec.Claims[i].Name,
							NotebookHash:   alertRec.Claims[i].NotebookHash,
						})
					}
				}
			}
		}
		manualPending := false
		manualCleared := false
		if alertRec != nil {
			if manualEP := strings.TrimSpace(alertRec.ManualEndpoint); manualEP != "" {
				// 后台释卡（releaseWithGuard）采用 WithoutCancel，返回时 budgetCtx 可能已到期；
				// 调用 manualResolved 前必须先检查预算上下文，超时直接留置重试，避免误判未核销复活已核销告警。
				if budgetCtx.Err() != nil {
					if !snap.Uncertain && len(coveredCards) > 0 && persistRec != nil {
						minOpen := max(len(failedCards), expected-matched)
						if pruneCoveredPersistClaims(persistRec, coveredCards, snap.BoundClaims, minOpen) {
							partialUpdated = true
						}
					}
					return persistCP, alertCP, left, partialUpdated, true
				}
				// 严格对齐 P2-25 防误清护栏：严禁凭单次云端清单空读静默清除人工核对端点，
				// 仅当端点已入池（snap.Registered）或管理员已在显卡池核销对应告警（wack-）时方可放行清除。
				if c.manualResolved(budgetCtx, id, manualEP, snap) {
					alertRec.ManualEndpoint = ""
					manualCleared = true
				} else {
					if budgetCtx.Err() != nil {
						if !snap.Uncertain && len(coveredCards) > 0 && persistRec != nil {
							minOpen := max(len(failedCards), expected-matched)
							if pruneCoveredPersistClaims(persistRec, coveredCards, snap.BoundClaims, minOpen) {
								partialUpdated = true
							}
						}
						return persistCP, alertCP, left, partialUpdated, true
					}
					manualPending = true
				}
			}
		}
		postCreateUnmatched := false
		if expected == 0 && !manualPending && persistRec != nil && hasPostCreateIsolationAt(persistRec, s.nowUTC()) {
			if inventoryError(snap, nil) != nil || !matchesBaseline(withoutCards(snap, coveredCards), req.Baseline) {
				postCreateUnmatched = true
			}
		}
		remainingAlertClaims := 0
		if alertRec != nil {
			remainingAlertClaims = openClaimCount(alertRec.Claims)
		}
		if failed || snap.Uncertain || matched < expected || remainingAlertClaims > 0 || manualPending || postCreateUnmatched {
			left = append(left, restartUnresolvedAccount{accountID: id, failedCards: failedCards})
			// 仅当快照确定且存在已确认释放/入池的卡片时，从 persistRec 精准剔除对应已完成线索，
			// 同时保证至少保留与未解决/失败卡数量对应的未闭合线索，绝不写入 Resolved=true 僵尸条目。
			if !snap.Uncertain && len(coveredCards) > 0 && persistRec != nil {
				minOpen := max(len(failedCards), max(expected-matched, remainingAlertClaims))
				if minOpen < 1 && (failed || matched < expected || remainingAlertClaims > 0) {
					minOpen = 1
				}
				if pruneCoveredPersistClaims(persistRec, coveredCards, snap.BoundClaims, minOpen) {
					partialUpdated = true
				}
			}
		} else if persistRec != nil {
			// 本账号全部线索、人工标记与退卡后隔离态均已核清，同步清理持久化状态（含 ReleasedAt），不残留脏字段命中 PendingReviewClaimsSQL。
			before := len(persistRec.Claims)
			wasIsolated := persistRec.Isolated || persistRec.PostCreateReview || persistRec.Inventory.Kind != "" || !persistRec.ReleasedAt.IsZero()
			persistRec.Claims = nil
			persistRec.Isolated = false
			persistRec.PostCreateReview = false
			persistRec.ReleasedAt = time.Time{}
			persistRec.Inventory = inventoryFailures{}
			if manualCleared {
				persistRec.ManualEndpoint = ""
			}
			if before > 0 || manualCleared || wasIsolated {
				partialUpdated = true
			}
		}
	}
	return persistCP, alertCP, left, partialUpdated, false
}

// findRegisteredPoolEndpointForClaim 针对在 snap.Owned 中未被发现的未闭合线索，
// 结合 snap.Registered 与 pool_nodes（同账号、同模式、未停止的 colab 实例）核验是否已被同步纳管入池。
func (s *Service) findRegisteredPoolEndpointForClaim(ctx context.Context, accountID, mode string, cl ReviewClaim, registered []string, used map[string]bool) (string, bool, error) {
	if ep := strings.TrimSpace(cl.Endpoint); ep != "" {
		if !used[ep] && slices.Contains(registered, ep) {
			return ep, true, nil
		}
		if !used[ep] {
			probe, cancel := context.WithTimeout(ctx, 3*time.Second)
			var foundEP string
			err := s.store.Reader().QueryRowContext(probe, `SELECT COALESCE(colab_endpoint,'') FROM pool_nodes
				WHERE account_id=? AND mode=? AND source_type='colab' AND status!='stopped' AND colab_endpoint=? LIMIT 1`,
				accountID, mode, ep).Scan(&foundEP)
			cancel()
			if err == nil && strings.TrimSpace(foundEP) != "" {
				return strings.TrimSpace(foundEP), true, nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", false, err
			}
		}
		return "", false, nil
	}
	queryByColumn := func(sqlText, arg string) (string, bool, error) {
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		rows, err := s.store.Reader().QueryContext(probe, sqlText, accountID, mode, arg)
		if err != nil {
			return "", false, err
		}
		defer rows.Close()
		for rows.Next() {
			var foundEP string
			if err := rows.Scan(&foundEP); err != nil {
				return "", false, err
			}
			foundEP = strings.TrimSpace(foundEP)
			if foundEP != "" && !used[foundEP] {
				return foundEP, true, nil
			}
		}
		if err := rows.Err(); err != nil {
			return "", false, err
		}
		return "", false, nil
	}
	if cl.Kind == "cli" {
		if name := strings.TrimSpace(cl.Name); name != "" {
			return queryByColumn(`SELECT COALESCE(colab_endpoint,'') FROM pool_nodes
				WHERE account_id=? AND mode=? AND source_type='colab' AND status!='stopped' AND TRIM(COALESCE(cli_session_name,''))=?`, name)
		}
	}
	if cl.Kind == "legacy" {
		if nb := strings.TrimSpace(cl.NotebookHash); nb != "" {
			return queryByColumn(`SELECT COALESCE(colab_endpoint,'') FROM pool_nodes
				WHERE account_id=? AND mode=? AND source_type='colab' AND status!='stopped' AND TRIM(COALESCE(notebook_hash,''))=?`, nb)
		}
	}
	return "", false, nil
}

// findMatchingRestartClaimIndex 返回 claims 中严格匹配指定卡片的未闭合线索下标，未命中返回 -1。
// 绝不拿首条未闭合的强标识线索（已绑定 Endpoint/Name/NotebookHash）做无条件兜底错配，
// 仅对没有任何强标识的纯通道/机型匿名线索在通道与加速器兼容时允许兜底匹配。
func findMatchingRestartClaimIndex(claims []ReviewClaim, card *AllocateResult, bound []ReviewClaim) int {
	if card == nil || len(claims) == 0 {
		return -1
	}
	ep := strings.TrimSpace(card.ColabEndpoint)
	if ep != "" {
		for _, b := range bound {
			if strings.TrimSpace(b.Endpoint) == ep {
				for i := range claims {
					if !claims[i].Resolved && sameReviewClaim(claims[i], b) {
						return i
					}
				}
			}
		}
		for i := range claims {
			if !claims[i].Resolved && strings.TrimSpace(claims[i].Endpoint) == ep {
				return i
			}
		}
	}
	if name := strings.TrimSpace(card.CLISessionName); name != "" {
		for i := range claims {
			if !claims[i].Resolved && claims[i].Kind == "cli" && strings.TrimSpace(claims[i].Name) == name {
				return i
			}
		}
	}
	if nb := strings.TrimSpace(card.NotebookHash); nb != "" {
		for i := range claims {
			if !claims[i].Resolved && claims[i].Kind == "legacy" && strings.TrimSpace(claims[i].NotebookHash) == nb {
				return i
			}
		}
	}
	kind := cardClaimKind(card)
	cardAcc := ""
	if list := AcceleratorPriority([]string{card.GPUType}); len(list) > 0 {
		cardAcc = list[0]
	}
	for i := range claims {
		cl := claims[i]
		if cl.Resolved {
			continue
		}
		// 已绑定任何强标识（端点、会话名或笔记本哈希）的线索必须精确命中，严禁被无关卡片错配抵消。
		if strings.TrimSpace(cl.Endpoint) != "" || strings.TrimSpace(cl.Name) != "" || strings.TrimSpace(cl.NotebookHash) != "" {
			continue
		}
		if cl.Kind != "" && kind != "" && cl.Kind != kind {
			continue
		}
		if cl.Accelerator != "" && cardAcc != "" && !strings.EqualFold(cl.Accelerator, cardAcc) {
			continue
		}
		return i
	}
	return -1
}

// pruneCoveredPersistClaims 在持久化副本中直接剔除已确认释放或已入池卡片对应的线索，
// 保证至少保留 minOpen 条未闭合线索且不残留 Resolved=true 条目。
func pruneCoveredPersistClaims(rec *reviewRecord, covered []*AllocateResult, bound []ReviewClaim, minOpen int) bool {
	if rec == nil || len(covered) == 0 || len(rec.Claims) == 0 {
		return false
	}
	openCount := 0
	for _, cl := range rec.Claims {
		if !cl.Resolved {
			openCount++
		}
	}
	changed := false
	for _, card := range covered {
		if openCount <= minOpen {
			break
		}
		idx := findMatchingRestartClaimIndex(rec.Claims, card, bound)
		if idx < 0 {
			continue
		}
		rec.Claims = slices.Delete(rec.Claims, idx, idx+1)
		openCount--
		changed = true
	}
	if changed {
		rec.Claims = slices.DeleteFunc(rec.Claims, func(cl ReviewClaim) bool { return cl.Resolved })
	}
	return changed
}

// markRestartClaimCovered 按绑定线索与端点/会话特征标记已被安全处置（已入池或已释放）或已记录真实失败端点的线索，
// 仅用于告警去重工作副本 alertCP，防止同账号部分已覆盖时在后续告警中重复误报。
func markRestartClaimCovered(claims []ReviewClaim, card *AllocateResult, bound []ReviewClaim) bool {
	idx := findMatchingRestartClaimIndex(claims, card, bound)
	if idx < 0 {
		return false
	}
	claims[idx].Resolved = true
	return true
}

// warnRestartedClaims 按显卡池未定位提示契约逐条登记告警：
//  1. 查到真实云端端点但释放失败（或原线索含真实端点）时，在 metadata_json.endpoint 写入真实端点；
//  2. 未定位到真实端点时，metadata_json.endpoint 必须留空串 "" 并显式标记 endpoint_is_label=true 及 claim_label，
//     严禁以中文占位标签冒充真实端点，避免后续同步或游离扫描凭 !visible[n.Endpoint] 自动误关告警；
//  3. 同步补充账号别名（account_alias，不含邮箱）与来源类型（source_type），并把 review_alert 追加进任务日志与事件流。
//
// recheckFinishSpec 描述重启/失联补查原子结清时对 racer_tasks 的乐观锁条件与落盘字段。
type recheckFinishSpec struct {
	ownerID      string // 非空时校验 AND owner_id=?
	statusFilter string // 非空时校验 AND status=?；为空时校验 AND status IN ('succeeded','cancelled')
	oldReviewRaw string // 乐观锁校验 AND review_json=?
	newReviewRaw string // 清理后的 persistCP 序列化结果
	finishedAt   string // 拟写入的 finished_at
}

func marshalRecheckCheckpointOrFallback(cp reviewCheckpoint, fallback string) string {
	raw, err := json.Marshal(cp)
	if err != nil {
		return fallback
	}
	return string(raw)
}

func (s *Service) settleRecheckClean(ctx context.Context, taskID string, fin recheckFinishSpec) (int64, error) {
	var done int64
	err := db.RunWithRetry(ctx, 5, func() error {
		query := `UPDATE racer_tasks SET review_json=?, finished_at=? WHERE id=?`
		args := []any{fin.newReviewRaw, fin.finishedAt, taskID}
		if fin.ownerID != "" {
			query += ` AND owner_id=?`
			args = append(args, fin.ownerID)
		}
		if fin.statusFilter != "" {
			query += ` AND status=?`
			args = append(args, fin.statusFilter)
		} else {
			query += ` AND status IN ('succeeded','cancelled')`
		}
		query += ` AND finished_at IS NULL AND review_json=?`
		args = append(args, fin.oldReviewRaw)
		res, execErr := s.store.SQL.ExecContext(ctx, query, args...)
		if execErr != nil {
			return execErr
		}
		done, execErr = res.RowsAffected()
		return execErr
	})
	return done, err
}

func (s *Service) warnRestartedClaims(ctx context.Context, taskID, mode, sourceType string, cp reviewCheckpoint, left []restartUnresolvedAccount) error {
	_, err := s.settleRecheckWithAlerts(ctx, taskID, mode, sourceType, cp, left, nil)
	return err
}

// settleRecheckWithAlerts 在同一数据库写事务内原子完成未定位审计落盘、任务日志追加、清理后 review_json 与 finished_at 结清，
// 仅在事务成功提交且确由本次结清后向事件流广播 review_alert，彻底杜绝写 finished_at 失败导致重入重复广播。
func (s *Service) settleRecheckWithAlerts(ctx context.Context, taskID, mode, sourceType string, cp reviewCheckpoint, left []restartUnresolvedAccount, fin *recheckFinishSpec) (int64, error) {
	if sourceType == "" {
		sourceType = "restart_peer_recheck"
	}
	msg := fmt.Sprintf("抢卡任务在胜卡入池后、补查其他创建请求前中断。重启后仍有 %d 个账号的创建请求无法确认是否建出实例，可能仍在计费。请到 Colab 管理会话核对，或在显卡池扫描游离卡。", len(left))
	if sourceType == "restart_stop_recheck" {
		msg = fmt.Sprintf("抢卡任务停止后核对未闭合创建请求时，仍有 %d 个账号无法确认是否已停止计费。请到 Colab 管理会话核对，或在显卡池扫描游离卡。", len(left))
	}
	aliasByID := make(map[string]string, len(left))
	for _, item := range left {
		var alias string
		if err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(alias,'') FROM accounts WHERE id=?`, item.accountID).Scan(&alias); err == nil {
			aliasByID[item.accountID] = strings.TrimSpace(alias)
		}
	}
	type notice struct {
		account        string
		accountAlias   string
		endpoint       string
		isLabel        bool
		claimLabel     string
		kind           string
		sessionName    string
		accelerator    string
		owner          string
		autoVerifyHint string
	}
	var notices []notice
	for _, item := range left {
		id := item.accountID
		alias := aliasByID[id]
		r := cp.Accounts[id]
		owner := ""
		if r != nil && r.Baseline != nil {
			owner = r.Baseline.Owner
		}
		seenEndpoint := map[string]bool{}
		seenLabel := map[string]bool{}
		added := 0
		for _, fc := range item.failedCards {
			if fc.endpoint == "" || seenEndpoint[fc.endpoint] {
				continue
			}
			seenEndpoint[fc.endpoint] = true
			added++
			notices = append(notices, notice{
				account:        id,
				accountAlias:   alias,
				endpoint:       fc.endpoint,
				isLabel:        false,
				kind:           fc.kind,
				sessionName:    fc.sessionName,
				accelerator:    fc.accelerator,
				owner:          owner,
				autoVerifyHint: "release_failed",
			})
		}
		if r != nil {
			for _, cl := range r.Claims {
				if cl.Resolved {
					continue
				}
				if ep := strings.TrimSpace(cl.Endpoint); ep != "" {
					if seenEndpoint[ep] {
						continue
					}
					seenEndpoint[ep] = true
					added++
					notices = append(notices, notice{
						account:        id,
						accountAlias:   alias,
						endpoint:       ep,
						isLabel:        false,
						kind:           strings.TrimSpace(cl.Kind),
						sessionName:    strings.TrimSpace(cl.Name),
						accelerator:    strings.TrimSpace(cl.Accelerator),
						owner:          owner,
						autoVerifyHint: "post_cancel_grace",
					})
					continue
				}
				label := restartClaimLabel(cl)
				if seenLabel[label] {
					continue
				}
				seenLabel[label] = true
				added++
				notices = append(notices, notice{
					account:        id,
					accountAlias:   alias,
					endpoint:       "",
					isLabel:        true,
					claimLabel:     label,
					kind:           strings.TrimSpace(cl.Kind),
					sessionName:    strings.TrimSpace(cl.Name),
					accelerator:    strings.TrimSpace(cl.Accelerator),
					owner:          owner,
					autoVerifyHint: "post_cancel_grace",
				})
			}
			if ep := strings.TrimSpace(r.ManualEndpoint); ep != "" && !seenEndpoint[ep] {
				seenEndpoint[ep] = true
				added++
				notices = append(notices, notice{
					account:        id,
					accountAlias:   alias,
					endpoint:       ep,
					isLabel:        false,
					owner:          owner,
					autoVerifyHint: "post_cancel_grace",
				})
			}
		}
		if added == 0 {
			notices = append(notices, notice{
				account:        id,
				accountAlias:   alias,
				endpoint:       "",
				isLabel:        true,
				claimLabel:     "未定位的创建请求",
				owner:          owner,
				autoVerifyHint: "post_cancel_grace",
			})
		}
	}
	alertAccountID := ""
	if len(left) == 1 {
		alertAccountID = left[0].accountID
	}
	var (
		committedEv   RacerLogEntry
		shouldPublish bool
		done          int64
	)
	err := db.RunWithRetry(ctx, 5, func() error {
		shouldPublish = false
		done = 0
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// 采用纳秒精度（与 winner_completion.go 对齐），防止同自然秒前半段冻结探针误关后半段新落库告警。
		stamp := s.nowUTC().Format(time.RFC3339Nano)
		ev := RacerLogEntry{
			Type:      "review_alert",
			TaskID:    taskID,
			AccountID: alertAccountID,
			Mode:      mode,
			Message:   msg,
			Timestamp: stamp,
		}
		// 事务开头一次性加载本任务全部已落库（含已核销 wack-）的未定位告警，按 (account_id, endpoint) 与
		// 空端点标签 (account_id, claim_label) 精确去重，防止重入重复插入或复活管理员已核销的告警；
		// 任何查询或扫描错误必须直接返错回滚，绝不静默跳过。
		existingEndpoints := make(map[string]bool)
		existingLabels := make(map[string]bool)
		existRows, qErr := tx.QueryContext(ctx, `SELECT COALESCE(u.metadata_json,'') FROM audit_logs u
			WHERE u.action='racer.winner_unlocated' AND u.resource=?`, taskID)
		if qErr != nil {
			return qErr
		}
		for existRows.Next() {
			var metaStr string
			if scanErr := existRows.Scan(&metaStr); scanErr != nil {
				existRows.Close()
				return scanErr
			}
			var existing struct {
				AccountID  string `json:"account_id"`
				Endpoint   string `json:"endpoint"`
				ClaimLabel string `json:"claim_label"`
			}
			if json.Unmarshal([]byte(metaStr), &existing) != nil {
				continue
			}
			acc := strings.TrimSpace(existing.AccountID)
			if ep := strings.TrimSpace(existing.Endpoint); ep != "" {
				existingEndpoints[acc+"\x00"+ep] = true
				// 兼容旧版将中文线索标签直接写入 endpoint 且不含 claim_label 字段的存量告警，防原地升级重跑重复插库。
				existingLabels[acc+"\x00"+ep] = true
			}
			if lbl := strings.TrimSpace(existing.ClaimLabel); lbl != "" {
				existingLabels[acc+"\x00"+lbl] = true
			}
		}
		if rowsErr := existRows.Err(); rowsErr != nil {
			existRows.Close()
			return rowsErr
		}
		existRows.Close()
		for _, n := range notices {
			meta := map[string]any{
				"account_id":       n.account,
				"endpoint":         n.endpoint,
				"mode":             mode,
				"phase":            "restart_peer_recheck",
				"source_type":      sourceType,
				"task_id":          taskID,
				"auto_verify_hint": n.autoVerifyHint,
			}
			if n.accountAlias != "" {
				meta["account_alias"] = n.accountAlias
			}
			if n.isLabel {
				meta["endpoint_is_label"] = true
			}
			if n.claimLabel != "" {
				meta["claim_label"] = n.claimLabel
			}
			if n.kind != "" {
				meta["kind"] = n.kind
			}
			if n.sessionName != "" {
				meta["cli_session_name"] = n.sessionName
			}
			if n.accelerator != "" {
				meta["accelerator"] = n.accelerator
			}
			if n.owner != "" {
				meta["owner"] = n.owner
			}
			accKey := strings.TrimSpace(n.account)
			if ep := strings.TrimSpace(n.endpoint); ep != "" {
				key := accKey + "\x00" + ep
				if existingEndpoints[key] {
					continue
				}
				existingEndpoints[key] = true
			} else if lbl := strings.TrimSpace(n.claimLabel); lbl != "" {
				key := accKey + "\x00" + lbl
				if existingLabels[key] {
					continue
				}
				existingLabels[key] = true
			}
			raw, _ := json.Marshal(meta)
			if _, err := tx.ExecContext(ctx, `INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at) VALUES(?,?,'racer.winner_unlocated',?,'warning',?,?,?)`,
				"aud-"+uuid.NewString(), "system", taskID, msg, string(raw), stamp); err != nil {
				return err
			}
		}
		var rawLogs, rawTailLogs string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(logs_json,''), COALESCE(logs_tail_json,'') FROM racer_tasks WHERE id=?`, taskID).Scan(&rawLogs, &rawTailLogs); err != nil {
			return err
		}
		var logs []RacerLogEntry
		if rawLogs != "" {
			if json.Unmarshal([]byte(rawLogs), &logs) != nil {
				logs = nil
				if strings.TrimSpace(rawTailLogs) != "" {
					_ = json.Unmarshal([]byte(rawTailLogs), &logs)
				}
			}
		} else if strings.TrimSpace(rawTailLogs) != "" {
			_ = json.Unmarshal([]byte(rawTailLogs), &logs)
		}
		// 合并相同文案的 review_alert 防重入膨胀，并严格截断在 MaxTaskLogEntries 内。
		merged := false
		for i := len(logs) - 1; i >= 0; i-- {
			if logs[i].Type == "review_alert" && logs[i].AccountID == ev.AccountID && logs[i].Message == ev.Message {
				if logs[i].RepeatCount <= 0 {
					logs[i].RepeatCount = 1
				}
				logs[i].RepeatCount++
				logs[i].LastTimestamp = stamp
				merged = true
				break
			}
		}
		if !merged {
			logs = append(logs, ev)
		}
		logs = taskLogTail(logs, MaxTaskLogEntries)
		data, _ := json.Marshal(logs)
		tail, _ := json.Marshal(taskLogTail(logs, listHistoryTaskMaxLogs))
		if fin != nil {
			query := `UPDATE racer_tasks SET logs_json=?, logs_tail_json=?, review_json=?, finished_at=? WHERE id=?`
			args := []any{string(data), string(tail), fin.newReviewRaw, fin.finishedAt, taskID}
			if fin.ownerID != "" {
				query += ` AND owner_id=?`
				args = append(args, fin.ownerID)
			}
			if fin.statusFilter != "" {
				query += ` AND status=?`
				args = append(args, fin.statusFilter)
			} else {
				query += ` AND status IN ('succeeded','cancelled')`
			}
			query += ` AND finished_at IS NULL AND review_json=?`
			args = append(args, fin.oldReviewRaw)
			res, execErr := tx.ExecContext(ctx, query, args...)
			if execErr != nil {
				return execErr
			}
			affected, affErr := res.RowsAffected()
			if affErr != nil {
				return affErr
			}
			if affected == 0 {
				// 已被其他副本抢先结清或修改，回滚整笔事务且不广播重复告警。
				return nil
			}
			done = affected
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE racer_tasks SET logs_json=?, logs_tail_json=? WHERE id=? AND status IN ('succeeded','cancelled') AND finished_at IS NULL`, string(data), string(tail), taskID); err != nil {
				return err
			}
			done = 1
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		committedEv = ev
		shouldPublish = true
		return nil
	})
	if err != nil {
		return 0, err
	}
	// 仅在数据库事务成功提交且确由本轮结清后向事件流广播 review_alert，并即时唤醒显卡池自动核对协程。
	if shouldPublish {
		s.publishTaskEvent(ctx, committedEv, false)
		if mode == string(core.ModeLive) {
			accIDs := make([]string, 0, len(left))
			for _, item := range left {
				if id := strings.TrimSpace(item.accountID); id != "" {
					accIDs = append(accIDs, id)
				}
			}
			s.publishUnlocatedVerifyRequested(ctx, accIDs, taskID, sourceType)
		}
	}
	return done, nil
}

// writePostWinnerUnlocatedAudits 在胜出后非停机路径下，将 finishReviews 未决账号或 recheckDelayed 释卡失败/未确认账号
// 按与 warnRestartedClaims 一致的显卡池未定位提示契约与去重口径原子落盘至 audit_logs，防止任务结清后静默漏卡。
func (s *Service) writePostWinnerUnlocatedAudits(ctx context.Context, taskID, mode string, cp reviewCheckpoint, left []restartUnresolvedAccount) error {
	if s == nil || s.store == nil || s.store.SQL == nil || taskID == "" || len(left) == 0 {
		return nil
	}
	msg := fmt.Sprintf("胜卡已入池，但仍有 %d 个账号的同伴创建或释放回执未能确认，云端可能存在计费实例。请到 Colab 管理会话核对，或在显卡池扫描游离卡。", len(left))
	aliasByID := make(map[string]string, len(left))
	for _, item := range left {
		var alias string
		if err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(alias,'') FROM accounts WHERE id=?`, item.accountID).Scan(&alias); err == nil {
			aliasByID[item.accountID] = strings.TrimSpace(alias)
		}
	}
	type notice struct {
		account        string
		accountAlias   string
		endpoint       string
		isLabel        bool
		claimLabel     string
		kind           string
		sessionName    string
		accelerator    string
		owner          string
		autoVerifyHint string
	}
	var notices []notice
	for _, item := range left {
		id := item.accountID
		alias := aliasByID[id]
		r := cp.Accounts[id]
		owner := ""
		if r != nil && r.Baseline != nil {
			owner = r.Baseline.Owner
		}
		seenEndpoint := map[string]bool{}
		seenLabel := map[string]bool{}
		added := 0
		for _, fc := range item.failedCards {
			if fc.endpoint == "" || seenEndpoint[fc.endpoint] {
				continue
			}
			seenEndpoint[fc.endpoint] = true
			added++
			notices = append(notices, notice{
				account:        id,
				accountAlias:   alias,
				endpoint:       fc.endpoint,
				isLabel:        false,
				kind:           fc.kind,
				sessionName:    fc.sessionName,
				accelerator:    fc.accelerator,
				owner:          owner,
				autoVerifyHint: "release_failed",
			})
		}
		if r != nil {
			for _, cl := range r.Claims {
				if cl.Resolved {
					continue
				}
				if ep := strings.TrimSpace(cl.Endpoint); ep != "" {
					if seenEndpoint[ep] {
						continue
					}
					seenEndpoint[ep] = true
					added++
					notices = append(notices, notice{
						account:        id,
						accountAlias:   alias,
						endpoint:       ep,
						isLabel:        false,
						kind:           strings.TrimSpace(cl.Kind),
						sessionName:    strings.TrimSpace(cl.Name),
						accelerator:    strings.TrimSpace(cl.Accelerator),
						owner:          owner,
						autoVerifyHint: "post_cancel_grace",
					})
					continue
				}
				label := restartClaimLabel(cl)
				if seenLabel[label] {
					continue
				}
				seenLabel[label] = true
				added++
				notices = append(notices, notice{
					account:        id,
					accountAlias:   alias,
					endpoint:       "",
					isLabel:        true,
					claimLabel:     label,
					kind:           strings.TrimSpace(cl.Kind),
					sessionName:    strings.TrimSpace(cl.Name),
					accelerator:    strings.TrimSpace(cl.Accelerator),
					owner:          owner,
					autoVerifyHint: "post_cancel_grace",
				})
			}
			if ep := strings.TrimSpace(r.ManualEndpoint); ep != "" && !seenEndpoint[ep] {
				seenEndpoint[ep] = true
				added++
				notices = append(notices, notice{
					account:        id,
					accountAlias:   alias,
					endpoint:       ep,
					isLabel:        false,
					owner:          owner,
					autoVerifyHint: "post_cancel_grace",
				})
			}
		}
		if added == 0 {
			notices = append(notices, notice{
				account:        id,
				accountAlias:   alias,
				endpoint:       "",
				isLabel:        true,
				claimLabel:     "未定位的创建请求",
				owner:          owner,
				autoVerifyHint: "post_cancel_grace",
			})
		}
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := db.RunWithRetry(writeCtx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(writeCtx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stamp := s.nowUTC().Format(time.RFC3339Nano)
		existingAccounts := make(map[string]bool)
		existingEndpoints := make(map[string]bool)
		existingLabels := make(map[string]bool)
		existRows, qErr := tx.QueryContext(writeCtx, `SELECT COALESCE(u.metadata_json,'') FROM audit_logs u
			WHERE u.action='racer.winner_unlocated' AND u.resource=?`, taskID)
		if qErr != nil {
			return qErr
		}
		for existRows.Next() {
			var metaStr string
			if scanErr := existRows.Scan(&metaStr); scanErr != nil {
				existRows.Close()
				return scanErr
			}
			var existing struct {
				AccountID  string `json:"account_id"`
				Endpoint   string `json:"endpoint"`
				ClaimLabel string `json:"claim_label"`
			}
			if json.Unmarshal([]byte(metaStr), &existing) != nil {
				continue
			}
			acc := strings.TrimSpace(existing.AccountID)
			if acc != "" {
				existingAccounts[acc] = true
			}
			if ep := strings.TrimSpace(existing.Endpoint); ep != "" {
				existingEndpoints[acc+"\x00"+ep] = true
				existingLabels[acc+"\x00"+ep] = true
			}
			if lbl := strings.TrimSpace(existing.ClaimLabel); lbl != "" {
				existingLabels[acc+"\x00"+lbl] = true
			}
		}
		if rowsErr := existRows.Err(); rowsErr != nil {
			existRows.Close()
			return rowsErr
		}
		existRows.Close()
		for _, n := range notices {
			meta := map[string]any{
				"account_id":       n.account,
				"endpoint":         n.endpoint,
				"mode":             mode,
				"phase":            "post_winner_recheck",
				"source_type":      "post_winner_recheck",
				"task_id":          taskID,
				"auto_verify_hint": n.autoVerifyHint,
			}
			if n.accountAlias != "" {
				meta["account_alias"] = n.accountAlias
			}
			if n.isLabel {
				meta["endpoint_is_label"] = true
			}
			if n.claimLabel != "" {
				meta["claim_label"] = n.claimLabel
			}
			if n.kind != "" {
				meta["kind"] = n.kind
			}
			if n.sessionName != "" {
				meta["cli_session_name"] = n.sessionName
			}
			if n.accelerator != "" {
				meta["accelerator"] = n.accelerator
			}
			if n.owner != "" {
				meta["owner"] = n.owner
			}
			accKey := strings.TrimSpace(n.account)
			if ep := strings.TrimSpace(n.endpoint); ep != "" {
				key := accKey + "\x00" + ep
				if existingEndpoints[key] {
					continue
				}
				existingEndpoints[key] = true
			} else if lbl := strings.TrimSpace(n.claimLabel); lbl != "" {
				// 若该账号已在本任务写入具体端点的未定位审计（如 finishUnlocated 已落盘），不再追加泛化兜底占位告警。
				if lbl == "未定位的创建请求" && existingAccounts[accKey] {
					continue
				}
				key := accKey + "\x00" + lbl
				if existingLabels[key] {
					continue
				}
				existingLabels[key] = true
			}
			if accKey != "" {
				existingAccounts[accKey] = true
			}
			raw, _ := json.Marshal(meta)
			if _, err := tx.ExecContext(writeCtx, `INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at) VALUES(?,?,'racer.winner_unlocated',?,'warning',?,?,?)`,
				"aud-"+uuid.NewString(), "system", taskID, msg, string(raw), stamp); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return err
	}
	if mode == string(core.ModeLive) {
		accIDs := make([]string, 0, len(left))
		for _, item := range left {
			if id := strings.TrimSpace(item.accountID); id != "" {
				accIDs = append(accIDs, id)
			}
		}
		s.publishUnlocatedVerifyRequested(ctx, accIDs, taskID, "post_winner_recheck")
	}
	return nil
}

// publishUnlocatedVerifyRequested 向 TopicPoolEvents 广播未定位自动核对即时唤醒事件，秒级触发后台核对。
func (s *Service) publishUnlocatedVerifyRequested(ctx context.Context, accountIDs []string, taskID, reason string) {
	if s == nil || s.bus == nil || len(accountIDs) == 0 {
		return
	}
	seen := make(map[string]bool, len(accountIDs))
	clean := make([]string, 0, len(accountIDs))
	for _, id := range accountIDs {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return
	}
	slices.Sort(clean)
	payload := map[string]any{
		"type":        pool.EventUnlocatedVerifyRequested,
		"account_ids": clean,
		"task_id":     strings.TrimSpace(taskID),
		"reason":      strings.TrimSpace(reason),
	}
	if len(clean) == 1 {
		payload["account_id"] = clean[0]
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.bus.Publish(pubCtx, pool.TopicPoolEvents, raw); err != nil {
		log.Printf("[星穹二代] 发布未定位自动核对唤醒事件失败（任务=%s）：%s", taskID, SanitizeErrorText(err.Error(), 120))
	}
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
