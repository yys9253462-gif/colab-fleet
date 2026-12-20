package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 胜出写池与最终日志分两次落库，本机在这段间隙仍会继续写入。已取消的任务另由
// UnsettledTaskSQL 跨实例保护，覆盖停止下发后尚在等待分配或退卡回执的时间。
func (s *Service) executionGuard() (string, []any) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.activeLogs) == 0 {
		return UnsettledTaskSQL, nil
	}
	ids := make([]any, 0, len(s.activeLogs))
	for id := range s.activeLogs {
		ids = append(ids, id)
	}
	return "(" + UnsettledTaskSQL + " OR id IN (?" + strings.Repeat(",?", len(ids)-1) + "))", ids
}

// ClearHistory 按需清空服务端实时事件流回放缓冲与当前模式下已结束的历史竞速任务（运行中任务与算力池节点始终受保护）。
func (s *Service) ClearHistory(ctx context.Context, req ClearRacerHistoryRequest, actor string) (ClearRacerHistoryResult, error) {
	clearEvents := req.ClearEvents
	clearTasks := req.ClearFinishedTasks
	if !clearEvents && !clearTasks {
		clearEvents = true
		clearTasks = true
	}

	var res ClearRacerHistoryResult
	res.OK = true

	var (
		lastEvent  int64
		targetMode core.RuntimeMode
	)
	if clearEvents {
		s.mu.RLock()
		lastEvent = s.eventSeq
		s.mu.RUnlock()
	}

	if clearTasks {
		err := db.RunWithRetry(ctx, 5, func() error {
			tx, err := s.store.SQL.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			mode, err := core.ReadRuntimeMode(ctx, tx, s.mode)
			if err != nil {
				return fmt.Errorf("核对清理历史的运行模式失败：%w", err)
			}
			targetMode = mode
			guard, ids := s.executionGuard()
			args := append([]any{mode}, ids...)
			rows, err := tx.ExecContext(ctx, `DELETE FROM racer_tasks WHERE mode = ? AND NOT `+guard, args...)
			if err != nil {
				return err
			}
			deleted, err := rows.RowsAffected()
			if err != nil {
				return err
			}
			var running int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM racer_tasks WHERE mode = ? AND `+guard, args...).Scan(&running); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			res.DeletedTasks, res.KeptRunningTasks = int(deleted), running
			return nil
		})
		if err != nil {
			return ClearRacerHistoryResult{}, fmt.Errorf("清空历史竞速任务失败: %w", err)
		}
	} else if clearEvents {
		mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
		if err != nil {
			return ClearRacerHistoryResult{}, fmt.Errorf("核对清理实时事件流的运行模式失败：%w", err)
		}
		targetMode = mode
	}

	if clearEvents {
		// 删除任务提交后，仅移除当前运行模式下、在这次调用开始时已发布且仍在回放缓冲内的条目，严格隔离另一模式的缓冲。
		modeKey := normalizeEventMode(string(targetMode), s.mode)
		s.mu.Lock()
		buf := s.recentEventsByMode[modeKey]
		res.ClearedEvents = sort.Search(len(buf), func(i int) bool { return buf[i].Seq > lastEvent })
		s.recentEventsByMode[modeKey] = slices.Delete(buf, 0, res.ClearedEvents)
		if s.lastClearedSeqByMode == nil {
			s.lastClearedSeqByMode = make(map[string]int64)
		}
		if lastEvent > s.lastClearedSeqByMode[modeKey] {
			s.lastClearedSeqByMode[modeKey] = lastEvent
		}
		s.mu.Unlock()
		// 经事件总线与可选集群控制回调同步通知其余副本清空同模式回放缓冲。
		s.publishHistoryCleared(ctx, modeKey)
	}

	switch {
	case clearTasks && clearEvents:
		if res.DeletedTasks > 0 && res.KeptRunningTasks > 0 {
			res.Message = fmt.Sprintf("已清空 %d 条历史竞速任务与实时事件流（保留 %d 条运行中任务）", res.DeletedTasks, res.KeptRunningTasks)
		} else if res.DeletedTasks > 0 {
			res.Message = fmt.Sprintf("已清空 %d 条历史竞速任务与实时事件流", res.DeletedTasks)
		} else if res.KeptRunningTasks > 0 {
			res.Message = fmt.Sprintf("暂无已结束的历史任务，已清空实时事件流（保留 %d 条运行中任务）", res.KeptRunningTasks)
		} else {
			res.Message = "已清空实时事件流，暂无历史竞速任务"
		}
	case clearTasks:
		if res.DeletedTasks > 0 && res.KeptRunningTasks > 0 {
			res.Message = fmt.Sprintf("已清空 %d 条历史竞速任务（保留 %d 条运行中任务）", res.DeletedTasks, res.KeptRunningTasks)
		} else if res.DeletedTasks > 0 {
			res.Message = fmt.Sprintf("已清空 %d 条历史竞速任务", res.DeletedTasks)
		} else {
			res.Message = "当前没有可清空的已结束竞速任务"
		}
	default:
		if res.ClearedEvents > 0 {
			res.Message = fmt.Sprintf("已清空实时事件流（共 %d 条回放记录）", res.ClearedEvents)
		} else {
			res.Message = "实时事件流已清空"
		}
	}

	if res.DeletedTasks > 0 || res.ClearedEvents > 0 {
		s.writeAudit(ctx, actor, "racer.clear_history", "racer_tasks:"+normalizeEventMode(string(targetMode), s.mode), "ok", res.Message, core.UTCNowISO())
	}
	return res, nil
}

// DeleteTask 安全删除单条已结束的抢卡历史任务（运行中/待启动/排队任务或跨运行模式任务返回 ErrTaskConflict）。
func (s *Service) DeleteTask(ctx context.Context, taskID, actor string) error {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return ErrTaskNotFound
	}
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return fmt.Errorf("核对删除任务的运行模式失败：%w", err)
	}
	activeMode := string(mode)
	task, err := s.GetTask(ctx, cleanID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(task.Mode, activeMode) {
		return racerModeConflict()
	}
	if isActiveTaskStatus(task.Status) {
		return fmt.Errorf("%w: 任务仍在运行中，请先停止后再删除", ErrTaskConflict)
	}
	if task.PendingWinner {
		return fmt.Errorf("%w: 任务仍有待登记胜卡，请等待入池或先放弃补登记后再删除", ErrTaskConflict)
	}
	err = db.RunWithRetry(ctx, 5, func() error {
		guard, ids := s.executionGuard()
		res, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM racer_tasks WHERE id = ? AND mode = ? AND NOT `+guard, append([]any{cleanID, activeMode}, ids...)...)
		if execErr != nil {
			return execErr
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: 任务已变更，请刷新后再删除", ErrTaskConflict)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.writeAudit(ctx, actor, "racer.task_deleted", cleanID, "ok", fmt.Sprintf("删除已结束抢卡任务「%s」", task.Name), core.UTCNowISO())
	return nil
}

func isActiveTaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "running", "queued":
		return true
	default:
		return false
	}
}

// 列表按是否已经写入终态区分收尾和已停止。执行者续租和回收另由 UnsettledTaskSQL 保护。
const runningTaskSQL = "(status IN " + ActiveTaskStatusesSQL + " OR (status='cancelled' AND finished_at IS NULL))"

func (t *RacerTaskOut) isRunning() bool {
	return isActiveTaskStatus(t.Status) || (t.Status == "cancelled" && t.FinishedAt == nil)
}

// ListTasks 按创建时间倒序查询当前运行模式下的抢卡历史任务。
func (s *Service) ListTasks(ctx context.Context, limit int) ([]RacerTaskOut, error) {
	// 先预拍活跃并发快照再查库，消除“先读旧库行、后见已注销 activeLogs”的 TOCTOU 峰值回退归零竞态。
	snaps := s.snapshotActiveConcurrency()
	reader := s.store.Reader()
	mode, err := core.ReadRuntimeMode(ctx, reader, s.mode)
	if err != nil {
		return nil, err
	}
	items, err := listTasksForMode(ctx, reader, mode, limit)
	applyConcurrencySnapshots(items, snaps)
	s.fillConcurrency(items)
	return items, err
}

type taskHistoryReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func listTasksForMode(ctx context.Context, reader taskHistoryReader, mode core.RuntimeMode, limit int) ([]RacerTaskOut, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := reader.QueryContext(
		ctx,
		`SELECT id, name, status, account_ids_json, gpu_priority_json,
		        min_vram_gb, max_attempts, interval_seconds, cli_backoff_mode,
		        region_codes_json, region_probe_concurrency, include_direct_region,
		        winner_account_id, winner_node_id,
		        winner_gpu_type, winner_vram_gb, cancelled_peers_count,
		        released_duplicates_count, downgrade_rejections, cooldown_skips,
		        auto_keep_alive, keep_alive_interval_seconds, zero_cu_t4,
		        CASE WHEN `+runningTaskSQL+` OR logs_tail_json = '' THEN logs_json ELSE logs_tail_json END,
		        logs_tail_json,
		        mode, created_at, finished_at, CASE WHEN `+PendingWinnerSQL+` THEN 1 ELSE 0 END,
		        CASE WHEN COALESCE(review_json, '') LIKE '%"StaggerAccounts":true%' THEN 1 ELSE 0 END
		 FROM racer_tasks
		 WHERE mode = ?
		 ORDER BY CASE WHEN `+runningTaskSQL+` OR `+PendingWinnerSQL+` THEN 0 ELSE 1 END ASC, created_at DESC, id DESC LIMIT ?`,
		string(mode), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// 列表视图对历史任务的巨型日志数组执行尾部瘦身（运行、排队、收尾中或最新第 1 条保留尾部 60 条，其余历史保留尾部 12 条），
	// 既保留轮次统计与胜出/报错终态供列表和终端回看，又杜绝几十 KB 历史日志拖慢跨国渲染。
	// 已结束任务直接读取落库时写好的尾部列，不再整列读出全量日志。
	items := make([]RacerTaskOut, 0)
	for rows.Next() {
		t, scanErr := scanRacerTask(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		capLogs := listHistoryTaskMaxLogs
		if len(items) == 0 || t.isRunning() {
			capLogs = listRecentTaskMaxLogs
		}
		t.Truncated = t.Truncated || logsTruncated(t.Logs, capLogs)
		t.Logs = taskLogTail(t.Logs, capLogs)
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 最新一条已结束任务（活跃任务置顶后可能位于其后）读到的是 12 条尾部，补读全量日志后截到 60 条供终端回看。
	for i := range items {
		if items[i].isRunning() {
			continue
		}
		if len(items[i].Logs) >= listHistoryTaskMaxLogs {
			var full string
			if err := reader.QueryRowContext(ctx, `SELECT logs_json FROM racer_tasks WHERE id = ?`, items[i].ID).Scan(&full); err != nil {
				return nil, err
			}
			var logs []RacerLogEntry
			if json.Unmarshal([]byte(full), &logs) == nil {
				items[i].Truncated = items[i].Truncated || logsTruncated(logs, listRecentTaskMaxLogs)
				items[i].Logs = taskLogTail(logs, listRecentTaskMaxLogs)
			} else {
				items[i].Truncated = true
			}
		}
		break
	}
	return items, nil
}

const (
	listRecentTaskMaxLogs  = 60
	listHistoryTaskMaxLogs = 12
)

// RacerTaskCounts 表示当前运行模式下全库抢卡任务的真实聚合战绩统计（不受列表 limit 截断影响）。
type RacerTaskCounts struct {
	Total        int `json:"total"`
	WonCount     int `json:"won_count"`
	RunningCount int `json:"running_count"`
}

// CountTasksSummary 聚合当前运行模式全库抢卡任务总数、累计胜出次数与进行中任务数。
func (s *Service) CountTasksSummary(ctx context.Context) (RacerTaskCounts, error) {
	reader := s.store.Reader()
	mode, err := core.ReadRuntimeMode(ctx, reader, s.mode)
	if err != nil {
		return RacerTaskCounts{}, err
	}
	return countTasksForMode(ctx, reader, mode)
}

func countTasksForMode(ctx context.Context, reader taskHistoryReader, mode core.RuntimeMode) (RacerTaskCounts, error) {
	var counts RacerTaskCounts
	err := reader.QueryRowContext(
		ctx,
		`SELECT
		     COUNT(1),
		     COALESCE(SUM(CASE WHEN status IN ('succeeded', 'won') THEN 1 ELSE 0 END), 0),
		     COALESCE(SUM(CASE WHEN `+runningTaskSQL+` THEN 1 ELSE 0 END), 0)
		 FROM racer_tasks
		 WHERE mode = ?`,
		string(mode),
	).Scan(&counts.Total, &counts.WonCount, &counts.RunningCount)
	if err != nil {
		return RacerTaskCounts{}, err
	}
	return counts, nil
}

// 列表、尾部日志和汇总须对应同一份已提交的模式与任务记录。
func (s *Service) taskPage(ctx context.Context, limit int) ([]RacerTaskOut, RacerTaskCounts, error) {
	// 先预拍活跃并发快照再开只读事务，避免与退出注销 activeLogs 交叉造成峰值瞬态归零。
	snaps := s.snapshotActiveConcurrency()
	opts := &sql.TxOptions{ReadOnly: true}
	if s.store.Dialect == db.DialectPostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.store.Reader().BeginTx(ctx, opts)
	if err != nil {
		return nil, RacerTaskCounts{}, err
	}
	defer tx.Rollback()
	mode, err := core.ReadRuntimeMode(ctx, tx, s.mode)
	if err != nil {
		return nil, RacerTaskCounts{}, err
	}
	items, err := listTasksForMode(ctx, tx, mode, limit)
	if err != nil {
		return nil, RacerTaskCounts{}, err
	}
	counts, err := countTasksForMode(ctx, tx, mode)
	if err != nil {
		return nil, RacerTaskCounts{}, err
	}
	if err := tx.Commit(); err != nil {
		return nil, RacerTaskCounts{}, err
	}
	applyConcurrencySnapshots(items, snaps)
	s.fillConcurrency(items)
	return items, counts, nil
}

// GetTask 查询单条抢卡任务详情。
func (s *Service) GetTask(ctx context.Context, taskID string) (RacerTaskOut, error) {
	id := strings.TrimSpace(taskID)
	// 先预拍该任务活跃并发快照再读库，杜绝收尾瞬间 TOCTOU 导致峰值回退归零。
	snap, hasSnap := s.snapshotTaskConcurrency(id)
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, name, status, account_ids_json, gpu_priority_json,
		        min_vram_gb, max_attempts, interval_seconds, cli_backoff_mode,
		        region_codes_json, region_probe_concurrency, include_direct_region,
		        winner_account_id, winner_node_id,
		        winner_gpu_type, winner_vram_gb, cancelled_peers_count,
		        released_duplicates_count, downgrade_rejections, cooldown_skips,
		        auto_keep_alive, keep_alive_interval_seconds, zero_cu_t4, logs_json, logs_tail_json, mode, created_at, finished_at, CASE WHEN `+PendingWinnerSQL+` THEN 1 ELSE 0 END,
		        CASE WHEN COALESCE(review_json, '') LIKE '%"StaggerAccounts":true%' THEN 1 ELSE 0 END
		 FROM racer_tasks WHERE id = ? LIMIT 1`,
		id,
	)
	if err != nil {
		return RacerTaskOut{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return RacerTaskOut{}, err
		}
		return RacerTaskOut{}, ErrTaskNotFound
	}
	item, err := scanRacerTask(rows)
	if err != nil {
		return RacerTaskOut{}, err
	}
	if hasSnap && snap.mode == item.Mode {
		item.applyConcurrency(snap.latest)
	}
	s.mu.RLock()
	if run := s.activeLogs[item.ID]; run != nil && run.mode == item.Mode {
		item.applyConcurrency(run.latest)
	}
	s.mu.RUnlock()
	return item, nil
}
