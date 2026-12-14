// 本文件实现抢卡引擎服务入口、任务启停管控、任务查询与事件环形回放缓冲。
package racer

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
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
	eventSource         string
	eventSeq            int64
	activeCancels       map[string]context.CancelFunc
	activeLogs          map[string]*activeTaskLog
	recentEventsByMode  map[string][]RacerLogEntry
	recentStarts        map[string]time.Time
	recentAccountStarts map[string]time.Time

	shutdownOnce      sync.Once
	shutdownCh        chan struct{}
	shutdownCtx       context.Context
	shutdownCancel    context.CancelFunc
	onTasksStopped    func(taskIDs []string)
	onTaskFinished    func(accountIDs []string)
	onTaskFinishedCtx func(ctx context.Context, accountIDs []string)

	// nowFunc 允许单元测试推进时钟以验证代理冷却退避与心跳超时逻辑。
	nowFunc func() time.Time
	// encryptTokenFn 允许单元测试注入加密故障以验证胜出落库拒绝静默吞错。
	encryptTokenFn func(string) (string, error)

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
	s.onTaskFinishedCtx = nil
	s.mu.Unlock()
}

// SetOnTaskFinishedWithContext 注册带停机可取消上下文的抢卡结束后兜底扫卡回调。
// 当服务触发 Shutdown 或 CloseStreams 时传入的 ctx 会立即取消，避免耗时外网扫卡顶满 5 秒停机超时。
func (s *Service) SetOnTaskFinishedWithContext(fn func(ctx context.Context, accountIDs []string)) {
	s.mu.Lock()
	s.onTaskFinishedCtx = fn
	s.onTaskFinished = nil
	s.mu.Unlock()
}

func (s *Service) nowUTC() time.Time {
	s.mu.RLock()
	fn := s.nowFunc
	s.mu.RUnlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) encryptWinnerProxyToken(plain string) (string, error) {
	s.mu.RLock()
	fn := s.encryptTokenFn
	s.mu.RUnlock()
	if fn != nil {
		return fn(plain)
	}
	if s.vault == nil {
		return "", fmt.Errorf("未初始化凭据保险箱，无法加密代理令牌")
	}
	return s.vault.Encrypt(plain)
}

func (s *Service) shutdownContext() context.Context {
	if s.shutdownCtx != nil {
		return s.shutdownCtx
	}
	if s.IsShuttingDown() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	return context.Background()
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
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	// 兼容旧客户端的数值 SSE 游标。每次启动使用不同的初始序号，控制在
	// JavaScript 安全整数范围内，另用完整来源标识隔离同时运行的控制面。
	source := uuid.New()
	return &Service{
		eventSource:         source.String(),
		eventSeq:            int64(binary.BigEndian.Uint64(source[:8]) >> 12),
		store:               store,
		vault:               vault,
		bus:                 eventBus,
		mode:                mode,
		allocator:           allocator,
		regionProvider:      regionProvider,
		activeCancels:       make(map[string]context.CancelFunc),
		activeLogs:          make(map[string]*activeTaskLog),
		recentEventsByMode:  make(map[string][]RacerLogEntry),
		recentStarts:        make(map[string]time.Time),
		recentAccountStarts: make(map[string]time.Time),
		shutdownCh:          make(chan struct{}),
		shutdownCtx:         shutdownCtx,
		shutdownCancel:      shutdownCancel,
	}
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

// CloseStreams 立即广播关闭全部抢卡 SSE 实时长连接，并取消停机上下文，确保 http.Server.Shutdown 秒级完成。
func (s *Service) CloseStreams() {
	s.shutdownOnce.Do(func() {
		if s.shutdownCancel != nil {
			s.shutdownCancel()
		}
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

func (s *Service) unregisterActiveTask(taskID string) {
	s.mu.Lock()
	delete(s.activeCancels, taskID)
	delete(s.activeLogs, taskID)
	s.mu.Unlock()
}

func normalizeEventMode(raw string, fallback core.RuntimeMode) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(core.ModeLive):
		return string(core.ModeLive)
	case string(core.ModeSimulation):
		return string(core.ModeSimulation)
	}
	if fallback == core.ModeSimulation {
		return string(core.ModeSimulation)
	}
	return string(core.ModeLive)
}

func (s *Service) publishEvent(ctx context.Context, ev RacerLogEntry) RacerLogEntry {
	if ev.Timestamp == "" {
		ev.Timestamp = s.nowUTC().Format("2006-01-02T15:04:05.000Z")
	}
	evMode := strings.ToLower(strings.TrimSpace(ev.Mode))
	if evMode != string(core.ModeLive) && evMode != string(core.ModeSimulation) {
		s.mu.RLock()
		if run := s.activeLogs[ev.TaskID]; run != nil && run.mode != "" {
			evMode = run.mode
		}
		s.mu.RUnlock()
		if evMode != string(core.ModeLive) && evMode != string(core.ModeSimulation) {
			if s.store != nil {
				evMode = string(core.ResolveRuntimeMode(ctx, s.store.Reader(), s.mode))
			} else {
				evMode = string(s.mode)
			}
		}
	}
	ev.Mode = normalizeEventMode(evMode, s.mode)

	s.mu.Lock()
	s.eventSeq++
	ev.EventSource = s.eventSource
	ev.Seq = s.eventSeq
	if run := s.activeLogs[ev.TaskID]; run != nil {
		if ev.InFlight != nil {
			run.latest = ev
		}
		// 单纯的计数变化只实时推送，不挤占任务的 500 条可读日志。
		if ev.Type != "concurrency" {
			run.entries = append(run.entries, ev)
			if len(run.entries) > MaxTaskLogEntries {
				run.entries = run.entries[len(run.entries)-MaxTaskLogEntries:]
			}
		}
	}
	if s.recentEventsByMode == nil {
		s.recentEventsByMode = make(map[string][]RacerLogEntry)
	}
	buf := s.recentEventsByMode[ev.Mode]
	if len(buf) >= DefaultReplayBufferSize {
		copy(buf, buf[1:])
		buf[len(buf)-1] = ev
	} else {
		buf = append(buf, ev)
	}
	s.recentEventsByMode[ev.Mode] = buf
	s.mu.Unlock()

	if s.bus != nil {
		if raw, err := json.Marshal(ev); err == nil {
			_ = s.bus.Publish(ctx, TopicRacerEvents, raw)
		}
	}
	return ev
}

// RecentEvents 返回跨模式合并后按序号排列的最近 N 条抢卡过程事件快照，兼容既有调用方。
func (s *Service) RecentEvents(limit int) []RacerLogEntry {
	if limit <= 0 {
		return nil
	}
	s.mu.RLock()
	total := 0
	for _, buf := range s.recentEventsByMode {
		total += len(buf)
	}
	if total == 0 {
		s.mu.RUnlock()
		return nil
	}
	merged := make([]RacerLogEntry, 0, total)
	for _, buf := range s.recentEventsByMode {
		merged = append(merged, buf...)
	}
	s.mu.RUnlock()
	slices.SortFunc(merged, func(a, b RacerLogEntry) int {
		if a.Seq < b.Seq {
			return -1
		}
		if a.Seq > b.Seq {
			return 1
		}
		return 0
	})
	if len(merged) > limit {
		merged = merged[len(merged)-limit:]
	}
	out := make([]RacerLogEntry, len(merged))
	copy(out, merged)
	return out
}

// RecentEventsForMode 返回指定运行模式下最近 N 条抢卡过程事件快照，严格按运行模式隔离缓冲。
func (s *Service) RecentEventsForMode(mode string, limit int) []RacerLogEntry {
	if limit <= 0 {
		return nil
	}
	targetMode := normalizeEventMode(mode, s.mode)
	s.mu.RLock()
	defer s.mu.RUnlock()
	buf := s.recentEventsByMode[targetMode]
	if len(buf) == 0 {
		return nil
	}
	start := len(buf) - limit
	if start < 0 {
		start = 0
	}
	out := make([]RacerLogEntry, len(buf)-start)
	copy(out, buf[start:])
	return out
}

// RecentEventsSince 返回指定运行模式下序号严格大于 sinceSeq 的缓冲事件（当 sinceSeq <= 0 时退化为最近 limit 条），
// 供 SSE 断点续传与订阅去重游标衔接使用。
func (s *Service) RecentEventsSince(mode string, sinceSeq int64, limit int) []RacerLogEntry {
	if sinceSeq <= 0 {
		return s.RecentEventsForMode(mode, limit)
	}
	targetMode := normalizeEventMode(mode, s.mode)
	s.mu.RLock()
	defer s.mu.RUnlock()
	buf := s.recentEventsByMode[targetMode]
	if len(buf) == 0 {
		return nil
	}
	out := make([]RacerLogEntry, 0, len(buf))
	for _, ev := range buf {
		if ev.Seq > sinceSeq {
			out = append(out, ev)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
