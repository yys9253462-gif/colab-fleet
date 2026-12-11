// 本文件实现抢卡引擎服务入口、任务启停管控、任务查询与事件环形回放缓冲。
package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	// maxConcurrentRacerTasks 单个运行模式下同时允许存在的运行中抢卡任务上限，防止误连点挤爆代理与谷歌接口。
	maxConcurrentRacerTasks = 5
	// racerDuplicateStartWindow 相同参数抢卡请求防双击重复提交窗口。
	racerDuplicateStartWindow = 3 * time.Second
	// ActiveTaskStatusesSQL 用于任务统计、历史清理和面板升级门禁，包含旧版 queued 排队状态。
	ActiveTaskStatusesSQL = "('pending', 'running', 'queued')"
)

// Service 管理抢卡任务生命周期、策略预设与事件流广播。
type Service struct {
	store          *db.Store
	vault          *core.Vault
	bus            bus.EventBus
	mode           core.RuntimeMode
	allocator      RuntimeAllocator
	regionProvider RegionDialerProvider

	// startMu 串行保护 StartTask 的并发上限核验、同参/同账号防重窗口与原子插库，彻底根治多路并发穿透刷卡竞态。
	startMu sync.Mutex

	mu                  sync.RWMutex
	eventSeq            int64
	activeCancels       map[string]context.CancelFunc
	activeLogs          map[string]*activeTaskLog
	recentEvents        []RacerLogEntry
	recentStarts        map[string]time.Time
	recentAccountStarts map[string]time.Time

	shutdownOnce   sync.Once
	shutdownCh     chan struct{}
	onTasksStopped func(taskIDs []string)
	onTaskFinished func(accountIDs []string)

	// tasksWG 跟踪后台执行中的抢卡协程，停机时等待其释放运行时并落库终态后再关闭存储与隧道。
	tasksWG sync.WaitGroup
}

// shutdownTaskWait 停机时等待在途抢卡协程收尾的上限（与 7 秒 HTTP 排水合计需小于 systemd TimeoutStopSec=15）。
const shutdownTaskWait = 5 * time.Second

// SetOnTaskFinished 注册抢卡任务结束后的兜底回调：参数为本任务实际探测过的账号。
// 用于立刻核对这些账号在谷歌侧是否有本站未登记的运行时（抢到却没锁住的卡），并纳管为正常卡。
func (s *Service) SetOnTaskFinished(fn func(accountIDs []string)) {
	s.mu.Lock()
	s.onTaskFinished = fn
	s.mu.Unlock()
}

// SetOnTasksStopped 注册抢卡任务被主动取消后的集群控制广播回调，使跨副本执行中的协程可秒级中断。
func (s *Service) SetOnTasksStopped(fn func(taskIDs []string)) {
	s.mu.Lock()
	s.onTasksStopped = fn
	s.mu.Unlock()
}

// CancelLocalTask 仅取消当前进程内正在执行的指定抢卡任务（taskID 为空时取消全部本地活跃任务），返回触发取消的个数。
func (s *Service) CancelLocalTask(taskID string) int {
	cleanID := strings.TrimSpace(taskID)
	s.mu.Lock()
	cancelled := 0
	if cleanID == "" {
		for _, cancel := range s.activeCancels {
			if cancel != nil {
				cancel()
				cancelled++
			}
		}
	} else if cancel := s.activeCancels[cleanID]; cancel != nil {
		cancel()
		cancelled = 1
	}
	if cancelled > 0 && s.recentAccountStarts != nil {
		clear(s.recentAccountStarts)
	}
	s.mu.Unlock()
	return cancelled
}

// RegisterActiveCancelForTest 供跨副本取消集成测试注入本进程在途抢卡任务取消句柄。
func (s *Service) RegisterActiveCancelForTest(taskID string, cancel context.CancelFunc) {
	s.mu.Lock()
	if s.activeCancels == nil {
		s.activeCancels = make(map[string]context.CancelFunc)
	}
	s.activeCancels[strings.TrimSpace(taskID)] = cancel
	s.mu.Unlock()
}

// NewService 构造多账号多区域并发抢卡领域服务。
func NewService(
	store *db.Store,
	vault *core.Vault,
	eventBus bus.EventBus,
	mode core.RuntimeMode,
	allocator RuntimeAllocator,
	regionProvider RegionDialerProvider,
) *Service {
	if mode == "" {
		mode = core.ModeLive
	}
	if allocator == nil {
		allocator = defaultSimulationAllocator{}
	}
	return &Service{
		store:               store,
		vault:               vault,
		bus:                 eventBus,
		mode:                mode,
		allocator:           allocator,
		regionProvider:      regionProvider,
		activeCancels:       make(map[string]context.CancelFunc),
		activeLogs:          make(map[string]*activeTaskLog),
		recentEvents:        make([]RacerLogEntry, 0, DefaultReplayBufferSize),
		recentStarts:        make(map[string]time.Time),
		recentAccountStarts: make(map[string]time.Time),
		shutdownCh:          make(chan struct{}),
	}
}

// StartTask 校验并创建一条新的并发抢卡任务（带 0 账号拦截 400、负参防呆、3 秒短窗防双击 409 与并发上限护栏）。
func (s *Service) StartTask(ctx context.Context, req StartRacerRequest, actor string) (RacerTaskOut, error) {
	select {
	case <-s.ShutdownCh():
		// 停机后不再接新任务：其执行协程不会被取消，会在存储关闭后继续运行。
		return RacerTaskOut{}, fmt.Errorf("%w: 服务正在停机，请稍后重试", ErrInvalidRacerInput)
	default:
	}
	if req.MaxAttempts < 0 {
		return RacerTaskOut{}, fmt.Errorf("%w: 最大探测轮数不能为负数", ErrInvalidRacerInput)
	}
	if req.MinVRAMGB < 0 {
		return RacerTaskOut{}, fmt.Errorf("%w: 最低显存门槛不能为负数", ErrInvalidRacerInput)
	}
	if req.ZeroCUT4 {
		if err := prepareZeroCUT4(&req); err != nil {
			return RacerTaskOut{}, err
		}
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "多账号并发抢卡任务"
	}
	req.Name = name

	if len(req.GPUPriority) == 0 {
		req.GPUPriority = []string{"A100-40GB", "L4-24GB", "T4-16GB"}
	}
	if req.IntervalSeconds <= 0 {
		req.IntervalSeconds = 2.0
	}
	if req.CLIBackoffMode != "official" {
		req.CLIBackoffMode = "fast"
	}
	if req.RegionProbeConcurrency <= 0 {
		req.RegionProbeConcurrency = 3
	} else if req.RegionProbeConcurrency > 6 {
		req.RegionProbeConcurrency = 6
	}
	includeDirectFlag := 1
	if req.IncludeDirectRegion != nil && !*req.IncludeDirectRegion {
		includeDirectFlag = 0
	}

	var normRegions []string
	if req.MultiRegionEnabled {
		if len(req.AccountIDs) == 1 {
			var webAccount bool
			if err := s.store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM google_account_bindings WHERE account_id=? AND mode='live')`, strings.TrimSpace(req.AccountIDs[0])).Scan(&webAccount); err != nil {
				return RacerTaskOut{}, err
			}
			if webAccount {
				return RacerTaskOut{}, fmt.Errorf("%w: 通过公开 Colab API 申请时请关闭多地区并发", ErrInvalidRacerInput)
			}
		}
		var err error
		normRegions, err = NormalizeRegionCodes(req.RegionCodes)
		if err != nil {
			return RacerTaskOut{}, fmt.Errorf("%w: %s", ErrInvalidRacerInput, err.Error())
		}
	} else {
		normRegions = []string{}
	}

	// 进程内互斥临界区：将并发上限校验、3 秒同参防重、单账号在途冲突检查与原子落库合并为严格串行操作，
	// 彻底消除 20 路并发请求同时读到 runningCount=0 穿透刷出多张冗余卡的竞态；落库后立即释放，绝不在锁内做网络探测。
	s.startMu.Lock()
	startLocked := true
	unlockStart := func() {
		if startLocked {
			startLocked = false
			s.startMu.Unlock()
		}
	}
	defer unlockStart()

	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return RacerTaskOut{}, fmt.Errorf("读取抢卡运行模式失败: %w", err)
	}
	activeMode := string(mode)
	if req.ExpectedMode != "" && req.ExpectedMode != activeMode {
		return RacerTaskOut{}, racerModeConflict()
	}
	runningSets, err := s.runningAccountSets(ctx, activeMode)
	if err != nil {
		return RacerTaskOut{}, fmt.Errorf("检查运行中抢卡任务失败: %w", err)
	}
	if len(runningSets) >= maxConcurrentRacerTasks {
		return RacerTaskOut{}, fmt.Errorf("%w: 当前运行中的抢卡任务已达并发上限（%d 个），请先停止旧任务后再启动", ErrTaskConflict, maxConcurrentRacerTasks)
	}

	reqAccSet := normalizeAccountIDSet(req.AccountIDs)
	now := time.Now()
	fp := ""
	if !req.ExecuteSync {
		fp = buildRacerStartFingerprint(activeMode, req, normRegions, includeDirectFlag)
		s.mu.Lock()
		if s.recentStarts == nil {
			s.recentStarts = make(map[string]time.Time)
		}
		for k, ts := range s.recentStarts {
			if now.Sub(ts) > racerDuplicateStartWindow*2 {
				delete(s.recentStarts, k)
			}
		}
		if prevAt, ok := s.recentStarts[fp]; ok && now.Sub(prevAt) < racerDuplicateStartWindow {
			s.mu.Unlock()
			return RacerTaskOut{}, fmt.Errorf("%w: 检测到重复提交，请勿短时间内连续双击启动相同抢卡任务", ErrTaskConflict)
		}
		// 对显式指定账号的异步抢卡，检查是否同账号正处于短窗并发提交期（防不同任务名并发轰炸同一账号）。
		if len(reqAccSet) > 0 && !strings.HasSuffix(req.Name, "（重试）") {
			if s.recentAccountStarts == nil {
				s.recentAccountStarts = make(map[string]time.Time)
			}
			for k, ts := range s.recentAccountStarts {
				if now.Sub(ts) > racerDuplicateStartWindow*2 {
					delete(s.recentAccountStarts, k)
				}
			}
			for accID := range reqAccSet {
				if prevAt, ok := s.recentAccountStarts[activeMode+"|"+accID]; ok && now.Sub(prevAt) < racerDuplicateStartWindow {
					s.mu.Unlock()
					return RacerTaskOut{}, fmt.Errorf("%w: 账号 %s 正在处理并发抢卡请求，请勿短时间内重复触发", ErrTaskConflict, accID)
				}
			}
		}
		s.mu.Unlock()

	}

	// 先检查在途任务，再查其可能刚入池的赢家。任务结束与赢家节点入库在同一事务中提交。
	tmpCooldownSkips := 0
	eligible, skipped, err := s.loadEligibleAccounts(ctx, activeMode, req.AccountIDs, req.ZeroCUT4, &tmpCooldownSkips, func(string, string, string, string, string, int) {}, 0)
	if err != nil {
		return RacerTaskOut{}, fmt.Errorf("检查候选算力账号失败: %w", err)
	}
	if len(skipped.occupied) > 0 && (len(reqAccSet) > 0 || len(eligible) == 0 && skipped.cooling == 0) {
		return RacerTaskOut{}, fmt.Errorf("%w: 账号「%s」已持有显卡，请到显卡池查看，或选择其他空闲账号", ErrTaskConflict, strings.Join(skipped.occupied, "、"))
	}
	if len(eligible) == 0 {
		if skipped.cooling > 0 {
			return RacerTaskOut{}, fmt.Errorf("%w: 当前暂无可用的空闲算力账号（%d 个处于限流冷却期），请先解除冷却或稍后重试", ErrInvalidRacerInput, skipped.cooling)
		}
		return RacerTaskOut{}, fmt.Errorf("%w: %s", ErrInvalidRacerInput, skipped.reason(req.ZeroCUT4))
	}
	if conflictAcc, conflict := findRunningAccountConflict(runningSets, reqAccSet, skipped.publicOnly); conflict {
		if conflictAcc != "" {
			return RacerTaskOut{}, fmt.Errorf("%w: 账号 %s 已有正在执行中的抢卡任务，请等待当前任务结束或先停止后再启动", ErrTaskConflict, conflictAcc)
		}
		return RacerTaskOut{}, fmt.Errorf("%w: 全池已有正在执行中的抢卡任务，请等待当前任务结束或先停止后再启动", ErrTaskConflict)
	}

	taskID := "race-" + uuid.NewString()[:10]
	nowISO := core.UTCNowISO()
	accJSON, _ := json.Marshal(nonNilStrings(req.AccountIDs))
	gpuJSON, _ := json.Marshal(req.GPUPriority)
	regJSON, _ := json.Marshal(normRegions)
	zeroCUFlag := 0
	if req.ZeroCUT4 {
		zeroCUFlag = 1
	}
	autoKeepAliveFlag := 1
	if req.AutoKeepAlive != nil && !*req.AutoKeepAlive {
		autoKeepAliveFlag = 0
	}

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.store.Dialect == db.DialectPostgres {
			// 模式可能来自旧键或进程默认值，单个设置行不一定存在。
			// 只在登记的短事务内阻止设置写入；SQLite 写事务已串行。
			if _, err := tx.ExecContext(ctx, "LOCK TABLE system_settings IN SHARE MODE"); err != nil {
				return err
			}
		}
		current, err := core.ReadRuntimeMode(ctx, tx, s.mode)
		if err != nil {
			return err
		}
		if current != mode {
			return racerModeConflict()
		}
		_, err = tx.ExecContext(
			ctx,
			`INSERT INTO racer_tasks (
				id, name, status, account_ids_json, gpu_priority_json,
				min_vram_gb, max_attempts, interval_seconds, cli_backoff_mode,
				region_codes_json, region_probe_concurrency, include_direct_region,
				auto_keep_alive, keep_alive_interval_seconds, zero_cu_t4, logs_json, mode, created_at
			) VALUES (?, ?, 'pending', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', ?, ?)`,
			taskID, name, string(accJSON), string(gpuJSON),
			req.MinVRAMGB, req.MaxAttempts, req.IntervalSeconds, req.CLIBackoffMode,
			string(regJSON), req.RegionProbeConcurrency, includeDirectFlag, autoKeepAliveFlag, req.KeepAliveIntervalSec, zeroCUFlag, activeMode, nowISO,
		)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return RacerTaskOut{}, fmt.Errorf("创建抢卡任务记录失败: %w", err)
	}

	taskCtx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.activeCancels[taskID] = cancel
	if !req.ExecuteSync && fp != "" {
		if s.recentStarts == nil {
			s.recentStarts = make(map[string]time.Time)
		}
		s.recentStarts[fp] = now
		if len(reqAccSet) > 0 {
			if s.recentAccountStarts == nil {
				s.recentAccountStarts = make(map[string]time.Time)
			}
			for accID := range reqAccSet {
				s.recentAccountStarts[activeMode+"|"+accID] = now
			}
		}
	}
	s.mu.Unlock()
	unlockStart()

	if req.ExecuteSync {
		s.executeTask(taskCtx, taskID, req, normRegions, actor, activeMode)
		return s.GetTask(ctx, taskID)
	}

	s.tasksWG.Add(1)
	go func() {
		defer s.tasksWG.Done()
		s.executeTask(taskCtx, taskID, req, normRegions, actor, activeMode)
	}()
	return s.GetTask(ctx, taskID)
}

// StopTask 立即取消指定抢卡任务；若 taskID 为空则取消当前模式下的全部在途任务。
func (s *Service) StopTask(ctx context.Context, taskID, actor string) (StopRacerResult, error) {
	cleanID := strings.TrimSpace(taskID)
	filter, target := "id = ?", cleanID
	if cleanID == "" {
		mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
		if err != nil {
			return StopRacerResult{}, fmt.Errorf("核对停止任务的运行模式失败：%w", err)
		}
		filter, target = "mode = ?", string(mode)
	}
	var stopped []string
	err := db.RunWithRetry(ctx, 5, func() error {
		rows, err := s.store.SQL.QueryContext(ctx, `UPDATE racer_tasks SET status='cancelled',finished_at=?
			WHERE `+filter+` AND status IN `+ActiveTaskStatusesSQL+` RETURNING id`, core.UTCNowISO(), target)
		if err != nil {
			return err
		}
		defer rows.Close()
		stopped = make([]string, 0)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			stopped = append(stopped, id)
		}
		return rows.Err()
	})
	if err != nil {
		return StopRacerResult{}, err
	}
	s.mu.Lock()
	for _, id := range stopped {
		if cancel := s.activeCancels[id]; cancel != nil {
			cancel()
		}
	}
	if len(stopped) > 0 && s.recentAccountStarts != nil {
		clear(s.recentAccountStarts)
	}
	onStopped := s.onTasksStopped
	s.mu.Unlock()
	if len(stopped) > 0 && onStopped != nil {
		onStopped(append([]string(nil), stopped...))
	}

	msg := fmt.Sprintf("已下发停止指令，共终止 %d 个抢卡任务", len(stopped))
	if len(stopped) == 0 {
		msg = "当前没有正在运行中的抢卡任务"
		if cleanID != "" {
			task, err := s.GetTask(ctx, cleanID)
			if err != nil {
				return StopRacerResult{}, err
			}
			if task.Status == "succeeded" {
				msg = "申请已完成。可在「显卡池」查看或释放该运行时。"
			}
		}
	} else {
		s.writeAudit(ctx, actor, "racer.stop_requested", strings.Join(stopped, ","), "ok", msg, core.UTCNowISO())
	}
	return StopRacerResult{
		OK:           true,
		StoppedCount: len(stopped),
		StoppedIDs:   stopped,
		Message:      msg,
	}, nil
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

	var lastEvent int64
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
			rows, err := tx.ExecContext(ctx, `DELETE FROM racer_tasks WHERE mode = ? AND status NOT IN `+ActiveTaskStatusesSQL, mode)
			if err != nil {
				return err
			}
			deleted, err := rows.RowsAffected()
			if err != nil {
				return err
			}
			var running int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM racer_tasks WHERE mode = ? AND status IN `+ActiveTaskStatusesSQL, mode).Scan(&running); err != nil {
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
	}

	if clearEvents {
		// 删除任务提交后，仅移除这次调用开始时已发布、且仍在回放缓冲内的条目。
		s.mu.Lock()
		res.ClearedEvents = sort.Search(len(s.recentEvents), func(i int) bool { return s.recentEvents[i].Seq > lastEvent })
		s.recentEvents = slices.Delete(s.recentEvents, 0, res.ClearedEvents)
		s.mu.Unlock()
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
		s.writeAudit(ctx, actor, "racer.clear_history", "", "ok", res.Message, core.UTCNowISO())
	}
	return res, nil
}

// ShutdownCh 返回服务停机广播通道，供 SSE 长连接在收到停机信号时毫秒级退出。
func (s *Service) ShutdownCh() <-chan struct{} {
	if s.shutdownCh == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.shutdownCh
}

// IsShuttingDown 返回抢卡事件流是否已进入停机排水状态。
func (s *Service) IsShuttingDown() bool {
	if s.shutdownCh == nil {
		return false
	}
	select {
	case <-s.shutdownCh:
		return true
	default:
		return false
	}
}

// CloseStreams 立即广播关闭全部抢卡 SSE 实时长连接，确保 http.Server.Shutdown 秒级完成。
func (s *Service) CloseStreams() {
	s.shutdownOnce.Do(func() {
		if s.shutdownCh != nil {
			close(s.shutdownCh)
		}
	})
}

// Shutdown 服务停机时优雅取消全部在途抢卡协程并关闭所有实时推送长连接。
func (s *Service) Shutdown() {
	s.CloseStreams()
	s.mu.Lock()
	for _, cancel := range s.activeCancels {
		cancel()
	}
	clear(s.activeCancels)
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.tasksWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownTaskWait):
	}
}

// RecoverInterruptedTasks 在单机（role=all）启动时把上次进程遗留的在途任务标记为 cancelled。
// 这些任务的执行协程已随旧进程消失，若不回收会永久占用并发上限与账号冲突检查。集群角色下无法区分归属实例，不应调用。
func (s *Service) RecoverInterruptedTasks(ctx context.Context) (int64, error) {
	if s.store == nil || s.store.SQL == nil {
		return 0, nil
	}
	var n int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, err := s.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='cancelled', finished_at=? WHERE status IN `+ActiveTaskStatusesSQL, core.UTCNowISO())
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return n, err
}

func (s *Service) resolveDefaultKeepAliveInterval(ctx context.Context) int {
	if s.store != nil && s.store.SQL != nil {
		var raw string
		if err := s.store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'keep_alive_default_interval_seconds'`).Scan(&raw); err == nil {
			var v int
			if json.Unmarshal([]byte(raw), &v) == nil && v >= 60 && v <= 1800 {
				return v
			}
		}
	}
	return 300
}

// DeleteTask 安全删除单条已结束的抢卡历史任务（运行中/待启动任务返回 ErrTaskConflict）。
func (s *Service) DeleteTask(ctx context.Context, taskID, actor string) error {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return ErrTaskNotFound
	}
	task, err := s.GetTask(ctx, cleanID)
	if err != nil {
		return err
	}
	switch task.Status {
	case "pending", "running", "queued":
		return fmt.Errorf("%w: 任务仍在运行中，请先停止后再删除", ErrTaskConflict)
	}
	err = db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM racer_tasks WHERE id = ? AND status NOT IN `+ActiveTaskStatusesSQL, cleanID)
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

// RetryTask 复制原抢卡任务配置立即创建并启动一条新抢卡任务。
func (s *Service) RetryTask(ctx context.Context, taskID, actor string) (RacerTaskOut, error) {
	orig, err := s.GetTask(ctx, strings.TrimSpace(taskID))
	if err != nil {
		return RacerTaskOut{}, err
	}
	name := strings.TrimSpace(orig.Name)
	if name == "" {
		name = "多账号并发抢卡任务"
	}
	if !strings.HasSuffix(name, "（重试）") {
		name += "（重试）"
	}
	includeDirect := true
	if orig.IncludeDirectRegion != nil {
		includeDirect = *orig.IncludeDirectRegion
	}
	concurrency := orig.RegionProbeConcurrency
	if concurrency <= 0 {
		concurrency = 3
	}
	req := StartRacerRequest{
		ZeroCUT4:               orig.ZeroCUT4,
		Name:                   name,
		AccountIDs:             orig.AccountIDs,
		GPUPriority:            orig.GPUPriority,
		MinVRAMGB:              orig.MinVRAMGB,
		MaxAttempts:            orig.MaxAttempts,
		IntervalSeconds:        orig.IntervalSeconds,
		CLIBackoffMode:         orig.CLIBackoffMode,
		MultiRegionEnabled:     len(orig.RegionCodes) > 0,
		RegionCodes:            orig.RegionCodes,
		IncludeDirectRegion:    &includeDirect,
		RegionProbeConcurrency: concurrency,
		AutoKeepAlive:          &orig.autoKeepAlive,
		KeepAliveIntervalSec:   orig.keepAliveIntervalSec,
	}
	req.ExpectedMode = orig.Mode
	return s.StartTask(ctx, req, actor)
}

func racerModeConflict() error {
	return fmt.Errorf("%w: 面板运行模式已切换，请刷新页面并确认当前模式后再申请", ErrTaskConflict)
}

func (s *Service) unregisterActiveTask(taskID string) {
	s.mu.Lock()
	delete(s.activeCancels, taskID)
	delete(s.activeLogs, taskID)
	s.mu.Unlock()
}

func buildRacerStartFingerprint(mode string, req StartRacerRequest, normRegions []string, includeDirectFlag int) string {
	accs := append([]string(nil), req.AccountIDs...)
	sort.Strings(accs)
	regs := append([]string(nil), normRegions...)
	sort.Strings(regs)
	return fmt.Sprintf("%s|%s|%s|%s|%s|%.1f|%d|%d|%d|%t",
		mode,
		strings.TrimSpace(req.Name),
		strings.Join(accs, ","),
		strings.Join(req.GPUPriority, ","),
		strings.Join(regs, ","),
		req.MinVRAMGB,
		req.MaxAttempts,
		req.RegionProbeConcurrency,
		includeDirectFlag,
		req.ZeroCUT4,
	)
}

// ListTasks 按创建时间倒序查询当前运行模式下的抢卡历史任务。
func (s *Service) ListTasks(ctx context.Context, limit int) ([]RacerTaskOut, error) {
	reader := s.store.Reader()
	mode, err := core.ReadRuntimeMode(ctx, reader, s.mode)
	if err != nil {
		return nil, err
	}
	return listTasksForMode(ctx, reader, mode, limit)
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
		        CASE WHEN status IN ('pending', 'running') OR logs_tail_json = '' THEN logs_json ELSE logs_tail_json END,
		        mode, created_at, finished_at
		 FROM racer_tasks
		 WHERE mode = ?
		 ORDER BY created_at DESC LIMIT ?`,
		string(mode), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// 列表视图对历史任务的巨型日志数组执行尾部瘦身（运行中或最新第 1 条保留尾部 60 条，其余历史保留尾部 12 条），
	// 既保留轮次统计与胜出/报错终态供列表和终端回看，又杜绝几十 KB 历史日志拖慢跨国渲染。
	// 已结束任务直接读取落库时写好的尾部列，不再整列读出全量日志。
	items := make([]RacerTaskOut, 0)
	for rows.Next() {
		t, scanErr := scanRacerTask(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		capLogs := listHistoryTaskMaxLogs
		if len(items) == 0 || t.Status == "pending" || t.Status == "running" {
			capLogs = listRecentTaskMaxLogs
		}
		t.Logs = taskLogTail(t.Logs, capLogs)
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 最新一条若已结束，读到的是 12 条尾部，补读全量日志后截到 60 条供终端回看。
	if len(items) > 0 && items[0].Status != "pending" && items[0].Status != "running" && len(items[0].Logs) >= listHistoryTaskMaxLogs {
		var full string
		if err := reader.QueryRowContext(ctx, `SELECT logs_json FROM racer_tasks WHERE id = ?`, items[0].ID).Scan(&full); err != nil {
			return nil, err
		}
		var logs []RacerLogEntry
		if json.Unmarshal([]byte(full), &logs) == nil {
			items[0].Logs = taskLogTail(logs, listRecentTaskMaxLogs)
		}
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
		     COALESCE(SUM(CASE WHEN status IN `+ActiveTaskStatusesSQL+` THEN 1 ELSE 0 END), 0)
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
	return items, counts, tx.Commit()
}

// GetTask 查询单条抢卡任务详情。
func (s *Service) GetTask(ctx context.Context, taskID string) (RacerTaskOut, error) {
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, name, status, account_ids_json, gpu_priority_json,
		        min_vram_gb, max_attempts, interval_seconds, cli_backoff_mode,
		        region_codes_json, region_probe_concurrency, include_direct_region,
		        winner_account_id, winner_node_id,
		        winner_gpu_type, winner_vram_gb, cancelled_peers_count,
		        released_duplicates_count, downgrade_rejections, cooldown_skips,
		        auto_keep_alive, keep_alive_interval_seconds, zero_cu_t4, logs_json, mode, created_at, finished_at
		 FROM racer_tasks WHERE id = ? LIMIT 1`,
		strings.TrimSpace(taskID),
	)
	if err != nil {
		return RacerTaskOut{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return RacerTaskOut{}, ErrTaskNotFound
	}
	return scanRacerTask(rows)
}

func (s *Service) publishEvent(ctx context.Context, ev RacerLogEntry) RacerLogEntry {
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	}
	s.mu.Lock()
	s.eventSeq++
	ev.Seq = s.eventSeq
	if run := s.activeLogs[ev.TaskID]; run != nil {
		run.entries = append(run.entries, ev)
		if len(run.entries) > MaxTaskLogEntries {
			run.entries = run.entries[len(run.entries)-MaxTaskLogEntries:]
		}
	}
	if len(s.recentEvents) >= DefaultReplayBufferSize {
		copy(s.recentEvents, s.recentEvents[1:])
		s.recentEvents[len(s.recentEvents)-1] = ev
	} else {
		s.recentEvents = append(s.recentEvents, ev)
	}
	s.mu.Unlock()

	if s.bus != nil {
		if raw, err := json.Marshal(ev); err == nil {
			_ = s.bus.Publish(ctx, TopicRacerEvents, raw)
		}
	}
	return ev
}

// RecentEvents 返回最近 N 条抢卡过程事件快照，供新建 SSE 连接回放。
func (s *Service) RecentEvents(limit int) []RacerLogEntry {
	if limit <= 0 {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.recentEvents) == 0 {
		return nil
	}
	start := len(s.recentEvents) - limit
	if start < 0 {
		start = 0
	}
	out := make([]RacerLogEntry, len(s.recentEvents)-start)
	copy(out, s.recentEvents[start:])
	return out
}

func normalizeAccountIDSet(ids []string) map[string]struct{} {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		if clean := strings.TrimSpace(raw); clean != "" {
			out[clean] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *Service) runningAccountSets(ctx context.Context, mode string) ([]map[string]struct{}, error) {
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT account_ids_json FROM racer_tasks WHERE mode = ? AND status IN ('pending', 'running')`,
		mode,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sets []map[string]struct{}
	for rows.Next() {
		var rawJSON string
		if err := rows.Scan(&rawJSON); err != nil {
			return nil, err
		}
		var existing []string
		if err := json.Unmarshal([]byte(rawJSON), &existing); err != nil {
			return nil, err
		}
		sets = append(sets, normalizeAccountIDSet(existing))
	}
	return sets, rows.Err()
}

func findRunningAccountConflict(running []map[string]struct{}, requested map[string]struct{}, publicOnly map[string]bool) (string, bool) {
	for _, active := range running {
		if len(requested) == 0 && len(active) == 0 {
			return "", true
		}
		// 全池会在每轮重新收集账号。只有单选才可申请的公开授权账号始终排除在全池之外。
		explicit, other := requested, active
		if len(explicit) == 0 {
			explicit, other = active, requested
		}
		for id := range explicit {
			if _, listed := other[id]; listed || (len(other) == 0 && !publicOnly[id]) {
				return id, true
			}
		}
	}
	return "", false
}
