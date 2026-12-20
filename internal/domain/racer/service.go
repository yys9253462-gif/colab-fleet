// 本文件实现抢卡引擎服务入口、任务启停管控、任务查询与事件环形回放缓冲。
package racer

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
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
	// ActiveTaskStatusesSQL 表示可继续派发或接收停止指令的状态，包含旧版 queued。
	ActiveTaskStatusesSQL = "('pending', 'running', 'queued')"
	// UnsettledTaskSQL 取消只停止派发，带执行者心跳的任务、挂起后被手停的待登记胜卡任务，
	// 以及所有含未闭合创建线索或人工核对端点的未结清已胜出/已取消任务（含同模式超时留置与写库失败留置），
	// 均须等待终态落盘后才释放名额与清理保护；跨模式已交权无心跳留置任务由面板升级门禁按当前激活模式豁免。
	// 兼容旧版没有心跳和结束时间的历史记录，不能把它们当成收尾任务。
	UnsettledTaskSQL = "(status IN " + ActiveTaskStatusesSQL +
		" OR (status='cancelled' AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')<>'')" +
		" OR (status='cancelled' AND " + PendingWinnerSQL + ")" +
		" OR (status IN ('cancelled','succeeded') AND " + PendingReviewClaimsSQL + ")" +
		" OR (status='succeeded' AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')<>''))"
	// defaultSSEHeartbeatInterval SSE 实时事件流心跳与周期会话复核默认间隔。
	defaultSSEHeartbeatInterval = 15 * time.Second
	// shutdownCLIReleaseGrace 停机时若仍有实机 CLI 运行时释放正在收尾，追加的额外保护宽限窗口。
	shutdownCLIReleaseGrace = 4 * time.Second
)

type activeSSEStream struct {
	id          uint64
	sessionHash string
	revokeOnce  sync.Once
	revokeCh    chan struct{}
}

func (st *activeSSEStream) revoke() {
	if st == nil {
		return
	}
	st.revokeOnce.Do(func() {
		close(st.revokeCh)
	})
}

type pendingReleaseRecord struct {
	id            uint64
	taskID        string
	accountID     string
	colabEndpoint string
	region        string
	isCLI         bool
	startedAt     time.Time
}

type historyClearBroadcast struct {
	EventSource string `json:"event_source"`
	Mode        string `json:"mode"`
	ClearedAt   string `json:"cleared_at"`
}

type winnerSettledBroadcast struct {
	EventSource string `json:"event_source"`
	TaskID      string `json:"task_id"`
}

// Service 管理抢卡任务生命周期、策略预设与事件流广播。
type Service struct {
	store            *db.Store
	vault            *core.Vault
	bus              bus.EventBus
	broadcastPending []RacerLogEntry
	broadcastClosed  bool
	broadcastDone    chan struct{}
	cancelBroadcast  context.CancelFunc
	broadcasting     bool
	mode             core.RuntimeMode
	allocator        RuntimeAllocator
	regionProvider   RegionDialerProvider

	// startMu 串行保护 StartTask 的并发上限核验、同参/同账号防重窗口与原子插库，彻底根治多路并发穿透刷卡竞态。
	startMu sync.Mutex
	// reviewRecheckMu 单飞保护未闭合线索的重启与周期补查，防止启动恢复、后台巡检与停止唤醒并发重复核对。
	reviewRecheckMu sync.Mutex
	reviewWakeCh    chan struct{}

	mu                   sync.RWMutex
	eventSource          string
	clustered            bool
	eventSeqBase         int64
	eventSeq             int64
	activeCancels        map[string]context.CancelFunc
	winnerCancels        map[string]*winnerCancelEntry
	activeLogs           map[string]*activeTaskLog
	activeReleases       map[uint64]*pendingReleaseRecord
	releaseNextID        uint64
	recentEventsByMode   map[string][]RacerLogEntry
	lastClearedSeqByMode map[string]int64
	evictedSeqByMode     map[string]int64
	lastSeqByMode        map[string]int64
	recentStarts         map[string]time.Time
	recentAccountStarts  map[string]time.Time

	sseMu                sync.Mutex
	sseNextID            uint64
	sseStreams           map[uint64]*activeSSEStream
	sseBySession         map[string]int
	sseMaxPerSession     int
	sseMaxGlobal         int
	sseHeartbeatInterval time.Duration

	shutdownOnce         sync.Once
	shutdownCh           chan struct{}
	shutdownCtx          context.Context
	shutdownCancel       context.CancelFunc
	shutdownBaseWait     time.Duration
	shutdownReleaseGrace time.Duration
	onTasksStopped       func(taskIDs []string)
	onNodeInvalidated    func(nodeID string)
	onHistoryCleared     func(mode string)
	onTaskFinished       func(accountIDs []string)
	onTaskFinishedCtx    func(ctx context.Context, accountIDs []string)
	permissionRefresh    func(context.Context, string) error
	permissionWarnings   map[permissionWarningKey]time.Time
	sessionValidator     func(ctx context.Context, sessionHash string) bool

	// nowFunc 允许单元测试推进时钟以验证代理冷却退避与心跳超时逻辑。
	nowFunc func() time.Time
	// encryptTokenFn 允许单元测试注入加密故障以验证胜出落库拒绝静默吞错。
	encryptTokenFn func(string) (string, error)
	// startupRecheckBudget 允许单元测试覆盖单机启动期重启补查总超时预算（默认 15 秒）。
	startupRecheckBudget time.Duration
	// staggerPipelineWindow 允许单元测试覆盖错峰流水线每段排空刷新窗口时长。
	staggerPipelineWindow time.Duration

	// tasksWG 跟踪后台执行中的抢卡协程，停机时等待其释放运行时并落库终态后再关闭存储与隧道。
	tasksWG sync.WaitGroup
	// subWG 跟踪 NewService 派生的总线订阅协程，停机时有限等待其安全退出并防协程泄漏。
	subWG sync.WaitGroup
}

// shutdownTaskWait 停机时等待在途抢卡协程收尾的基础上限（与 7 秒 HTTP 排水合计需小于 systemd TimeoutStopSec=15）。
const shutdownTaskWait = 5 * time.Second

// SetOnTaskFinished 注册抢卡任务结束后的兜底回调：参数为本任务实际探测过的账号。
//
// Deprecated: 请改用 SetOnTaskFinishedWithContext，避免无上下文回调在停机时无法立即取消。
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

// SetPermissionRefresh 注册账号服务的权益补查。由账号服务在原账号锁内同步并更新权限缓存。
func (s *Service) SetPermissionRefresh(fn func(context.Context, string) error) {
	s.mu.Lock()
	s.permissionRefresh = fn
	s.mu.Unlock()
}

// SetOnHistoryCleared 注册清空实时事件流回放缓冲后的可选回调，供应用层接入集群控制广播。
func (s *Service) SetOnHistoryCleared(fn func(mode string)) {
	s.mu.Lock()
	s.onHistoryCleared = fn
	s.mu.Unlock()
}

// SetSessionValidator 注册 SSE 实时事件流周期复核管理员会话有效性的可选钩子函数（入参为会话哈希）。
// 未显式注入时，SSE 默认自动回退使用 auth.Service.VerifySessionHash 复核。
func (s *Service) SetSessionValidator(fn func(ctx context.Context, sessionHash string) bool) {
	s.mu.Lock()
	s.sessionValidator = fn
	s.mu.Unlock()
}

// SetSSEStreamLimits 配置单会话与全局 SSE 实时事件流最大并发连接上限（传入 <=0 表示沿用默认值）。
func (s *Service) SetSSEStreamLimits(maxPerSession, maxGlobal int) {
	s.sseMu.Lock()
	if maxPerSession > 0 {
		s.sseMaxPerSession = maxPerSession
	}
	if maxGlobal > 0 {
		s.sseMaxGlobal = maxGlobal
	}
	s.sseMu.Unlock()
}

// SetShutdownWait 配置停机基础等待时长及实机 CLI 运行时释放的额外宽限时长。
func (s *Service) SetShutdownWait(baseWait, releaseGrace time.Duration) {
	s.mu.Lock()
	if baseWait > 0 {
		s.shutdownBaseWait = baseWait
	}
	if releaseGrace >= 0 {
		s.shutdownReleaseGrace = releaseGrace
	}
	s.mu.Unlock()
}

// IsClustered 返回当前抢卡服务是否启用多副本集群保护（Redis 总线或外部 PostgreSQL 数据库）。
func (s *Service) IsClustered() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.clustered
}

// SetClustered 显式同步集群保护标记，确保与上层应用装配的集群判据保持一致。
func (s *Service) SetClustered(clustered bool) {
	s.mu.Lock()
	s.clustered = clustered
	s.mu.Unlock()
}

// DisconnectSessionStreams 立即主动断开属于指定会话哈希的全部在线 SSE 实时事件流，返回触发断开的流数量。
func (s *Service) DisconnectSessionStreams(sessionHash string) int {
	cleanHash := strings.TrimSpace(sessionHash)
	if cleanHash == "" {
		return 0
	}
	s.sseMu.Lock()
	var targets []*activeSSEStream
	for _, st := range s.sseStreams {
		if st.sessionHash == cleanHash {
			targets = append(targets, st)
		}
	}
	s.sseMu.Unlock()
	for _, st := range targets {
		st.revoke()
	}
	return len(targets)
}

// DisconnectOtherSessionStreams 立即主动断开除 keepSessionHash 外的全部在线 SSE 实时事件流（空串断开全部），返回断开数量。
func (s *Service) DisconnectOtherSessionStreams(keepSessionHash string) int {
	keep := strings.TrimSpace(keepSessionHash)
	s.sseMu.Lock()
	var targets []*activeSSEStream
	for _, st := range s.sseStreams {
		if keep == "" || st.sessionHash != keep {
			targets = append(targets, st)
		}
	}
	s.sseMu.Unlock()
	for _, st := range targets {
		st.revoke()
	}
	return len(targets)
}

func (s *Service) acquireSSEStream(sessionHash string) (*activeSSEStream, bool, string) {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	if s.sseStreams == nil {
		s.sseStreams = make(map[uint64]*activeSSEStream)
	}
	if s.sseBySession == nil {
		s.sseBySession = make(map[string]int)
	}
	maxPerSession := s.sseMaxPerSession
	if maxPerSession <= 0 {
		maxPerSession = DefaultMaxSSEStreamsPerSession
	}
	maxGlobal := s.sseMaxGlobal
	if maxGlobal <= 0 {
		maxGlobal = DefaultMaxSSEStreamsGlobal
	}
	if len(s.sseStreams) >= maxGlobal {
		return nil, false, fmt.Sprintf("实时事件流全局并发连接已达上限（%d 条），请关闭闲置页面后重试", maxGlobal)
	}
	if sessionHash != "" && s.sseBySession[sessionHash] >= maxPerSession {
		return nil, false, fmt.Sprintf("当前登录会话的实时事件流并发连接已达上限（%d 条），请关闭多余标签页后重试", maxPerSession)
	}
	s.sseNextID++
	st := &activeSSEStream{
		id:          s.sseNextID,
		sessionHash: sessionHash,
		revokeCh:    make(chan struct{}),
	}
	s.sseStreams[st.id] = st
	if sessionHash != "" {
		s.sseBySession[sessionHash]++
	}
	return st, true, ""
}

func (s *Service) releaseSSEStream(streamID uint64) {
	s.sseMu.Lock()
	st, ok := s.sseStreams[streamID]
	if ok {
		delete(s.sseStreams, streamID)
		if st.sessionHash != "" {
			if cur := s.sseBySession[st.sessionHash]; cur <= 1 {
				delete(s.sseBySession, st.sessionHash)
			} else {
				s.sseBySession[st.sessionHash] = cur - 1
			}
		}
	}
	s.sseMu.Unlock()
}

func (s *Service) sseHeartbeatPeriod() time.Duration {
	s.sseMu.Lock()
	d := s.sseHeartbeatInterval
	s.sseMu.Unlock()
	if d <= 0 {
		return defaultSSEHeartbeatInterval
	}
	return d
}

// ClearLocalEventBuffer 仅清空本副本指定运行模式的事件回放缓冲（不触发二次广播防回环），返回清除的事件条数。
func (s *Service) ClearLocalEventBuffer(mode string) int {
	return s.clearLocalEventBufferBefore(mode, time.Time{})
}

// clearLocalEventBufferBefore 按指定截断时间清理本副本对应模式的旧事件缓冲；cutoff 为零值时清空整段缓冲。
func (s *Service) clearLocalEventBufferBefore(mode string, cutoff time.Time) int {
	modeKey := normalizeEventMode(mode, s.mode)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recentEventsByMode == nil {
		return 0
	}
	buf := s.recentEventsByMode[modeKey]
	if len(buf) == 0 {
		if s.lastClearedSeqByMode == nil {
			s.lastClearedSeqByMode = make(map[string]int64)
		}
		if cutoff.IsZero() && s.eventSeq > s.lastClearedSeqByMode[modeKey] {
			s.lastClearedSeqByMode[modeKey] = s.eventSeq
		}
		return 0
	}
	if cutoff.IsZero() {
		cleared := len(buf)
		delete(s.recentEventsByMode, modeKey)
		if s.lastClearedSeqByMode == nil {
			s.lastClearedSeqByMode = make(map[string]int64)
		}
		if s.eventSeq > s.lastClearedSeqByMode[modeKey] {
			s.lastClearedSeqByMode[modeKey] = s.eventSeq
		}
		return cleared
	}
	kept := make([]RacerLogEntry, 0, len(buf))
	var maxClearedSeq int64
	cleared := 0
	for _, ev := range buf {
		ts, ok := core.ParseUTCTimestamp(ev.Timestamp)
		if !ok || !ts.After(cutoff) {
			cleared++
			if ev.Seq > maxClearedSeq {
				maxClearedSeq = ev.Seq
			}
			continue
		}
		kept = append(kept, ev)
	}
	if len(kept) == 0 {
		delete(s.recentEventsByMode, modeKey)
	} else {
		s.recentEventsByMode[modeKey] = kept
	}
	if s.lastClearedSeqByMode == nil {
		s.lastClearedSeqByMode = make(map[string]int64)
	}
	if maxClearedSeq > s.lastClearedSeqByMode[modeKey] {
		s.lastClearedSeqByMode[modeKey] = maxClearedSeq
	}
	return cleared
}

func (s *Service) publishHistoryCleared(ctx context.Context, modeKey string) {
	s.mu.RLock()
	cb := s.onHistoryCleared
	origin := s.eventSource
	s.mu.RUnlock()
	if s.bus != nil {
		payload, err := json.Marshal(historyClearBroadcast{
			EventSource: origin,
			Mode:        modeKey,
			ClearedAt:   s.nowUTC().Format(time.RFC3339Nano),
		})
		if err == nil {
			pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			if pubErr := s.bus.Publish(pubCtx, TopicRacerHistoryCleared, payload); pubErr != nil {
				log.Printf("[星穹二代] 广播清空抢卡历史回放缓冲失败（模式=%s）：%s", modeKey, SanitizeErrorText(pubErr.Error(), 160))
			}
			cancel()
		}
	}
	if cb != nil {
		cb(modeKey)
	}
}

func (s *Service) trackActiveRelease(taskID, accountID, endpoint, region string, isCLI bool) uint64 {
	now := s.nowUTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeReleases == nil {
		s.activeReleases = make(map[uint64]*pendingReleaseRecord)
	}
	s.releaseNextID++
	id := s.releaseNextID
	s.activeReleases[id] = &pendingReleaseRecord{
		id:            id,
		taskID:        taskID,
		accountID:     accountID,
		colabEndpoint: endpoint,
		region:        region,
		isCLI:         isCLI,
		startedAt:     now,
	}
	return id
}

func (s *Service) untrackActiveRelease(id uint64) {
	if id == 0 {
		return
	}
	s.mu.Lock()
	delete(s.activeReleases, id)
	s.mu.Unlock()
}

func (s *Service) hasActiveCLIReleases() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, rec := range s.activeReleases {
		if rec != nil && rec.isCLI {
			return true
		}
	}
	return false
}

func (s *Service) hasActiveReleases() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.activeReleases) > 0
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

// SetOnNodeInvalidated 注册清理提前纳管多余同伴卡并提交事务后的节点隧道与跨副本缓存失效回调。
func (s *Service) SetOnNodeInvalidated(fn func(nodeID string)) {
	s.mu.Lock()
	s.onNodeInvalidated = fn
	s.mu.Unlock()
}

type winnerCancelEntry struct {
	cancel context.CancelFunc
}

func (s *Service) registerWinnerCancel(taskID string, cancel context.CancelFunc) *winnerCancelEntry {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" || cancel == nil {
		return nil
	}
	entry := &winnerCancelEntry{cancel: cancel}
	s.mu.Lock()
	if s.winnerCancels == nil {
		s.winnerCancels = make(map[string]*winnerCancelEntry)
	}
	s.winnerCancels[cleanID] = entry
	s.mu.Unlock()
	return entry
}

func (s *Service) unregisterWinnerCancel(taskID string, entry *winnerCancelEntry) {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" || entry == nil {
		return
	}
	s.mu.Lock()
	if s.winnerCancels[cleanID] == entry {
		delete(s.winnerCancels, cleanID)
	}
	s.mu.Unlock()
}

func (s *Service) cancelLocalWinner(taskID string) {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return
	}
	s.mu.Lock()
	entry := s.winnerCancels[cleanID]
	s.mu.Unlock()
	if entry != nil && entry.cancel != nil {
		entry.cancel()
	}
}

func (s *Service) publishWinnerSettled(ctx context.Context, taskID string) {
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" || s.bus == nil {
		return
	}
	s.mu.RLock()
	origin := s.eventSource
	s.mu.RUnlock()
	payload, err := json.Marshal(winnerSettledBroadcast{
		EventSource: origin,
		TaskID:      cleanID,
	})
	if err != nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	if pubErr := s.bus.Publish(pubCtx, TopicRacerWinnerSettled, payload); pubErr != nil {
		log.Printf("[星穹二代] 广播待登记胜卡已结清通知失败（任务=%s）：%s", cleanID, SanitizeErrorText(pubErr.Error(), 160))
	}
	cancel()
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
	initSeq := int64(binary.BigEndian.Uint64(source[:8]) >> 12)
	_, isRedis := eventBus.(*bus.RedisBus)
	clustered := isRedis || (store != nil && store.Dialect == db.DialectPostgres)
	svc := &Service{
		clustered:            clustered,
		eventSource:          source.String(),
		eventSeqBase:         initSeq,
		eventSeq:             initSeq,
		store:                store,
		vault:                vault,
		bus:                  eventBus,
		mode:                 mode,
		allocator:            allocator,
		regionProvider:       regionProvider,
		activeCancels:        make(map[string]context.CancelFunc),
		winnerCancels:        make(map[string]*winnerCancelEntry),
		activeLogs:           make(map[string]*activeTaskLog),
		activeReleases:       make(map[uint64]*pendingReleaseRecord),
		recentEventsByMode:   make(map[string][]RacerLogEntry),
		lastClearedSeqByMode: make(map[string]int64),
		evictedSeqByMode:     make(map[string]int64),
		lastSeqByMode:        make(map[string]int64),
		recentStarts:         make(map[string]time.Time),
		recentAccountStarts:  make(map[string]time.Time),
		sseStreams:           make(map[uint64]*activeSSEStream),
		sseBySession:         make(map[string]int),
		sseMaxPerSession:     DefaultMaxSSEStreamsPerSession,
		sseMaxGlobal:         DefaultMaxSSEStreamsGlobal,
		sseHeartbeatInterval: defaultSSEHeartbeatInterval,
		shutdownCh:           make(chan struct{}),
		shutdownCtx:          shutdownCtx,
		shutdownCancel:       shutdownCancel,
		shutdownBaseWait:     shutdownTaskWait,
		shutdownReleaseGrace: shutdownCLIReleaseGrace,
		reviewWakeCh:         make(chan struct{}, 1),
	}
	if eventBus != nil {
		ch, unsub := eventBus.Subscribe(shutdownCtx, TopicRacerHistoryCleared)
		svc.subWG.Add(1)
		go func() {
			defer svc.subWG.Done()
			defer unsub()
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("[星穹二代] 抢卡历史清空广播监听协程异常已恢复：%v", rec)
				}
			}()
			for {
				select {
				case <-shutdownCtx.Done():
					return
				case ev, ok := <-ch:
					if !ok {
						return
					}
					var msg historyClearBroadcast
					if json.Unmarshal(ev.Payload, &msg) != nil {
						continue
					}
					if msg.EventSource != "" && msg.EventSource == svc.eventSource {
						continue
					}
					cutoff, _ := core.ParseUTCTimestamp(msg.ClearedAt)
					svc.clearLocalEventBufferBefore(msg.Mode, cutoff)
				}
			}
		}()
		settledCh, unsubSettled := eventBus.Subscribe(shutdownCtx, TopicRacerWinnerSettled)
		svc.subWG.Add(1)
		go func() {
			defer svc.subWG.Done()
			defer unsubSettled()
			defer func() {
				if rec := recover(); rec != nil {
					log.Printf("[星穹二代] 待登记胜卡结清广播监听协程异常已恢复：%v", rec)
				}
			}()
			for {
				select {
				case <-shutdownCtx.Done():
					return
				case ev, ok := <-settledCh:
					if !ok {
						return
					}
					var msg winnerSettledBroadcast
					if json.Unmarshal(ev.Payload, &msg) != nil {
						continue
					}
					if msg.EventSource != "" && msg.EventSource == svc.eventSource {
						continue
					}
					svc.cancelLocalWinner(msg.TaskID)
				}
			}
		}()
	}
	return svc
}

func (s *Service) wakeReviewRecovery() {
	if s == nil || s.reviewWakeCh == nil {
		return
	}
	select {
	case s.reviewWakeCh <- struct{}{}:
	default:
	}
}

// StopTask 立即取消指定抢卡任务；若 taskID 为空则取消当前模式下的全部在途任务。
// 无论是否指定 taskID，均严格校验当前运行模式隔离，避免跨标签页切换模式后误停另一模式的在途抢卡任务。
func (s *Service) StopTask(ctx context.Context, taskID, actor string) (StopRacerResult, error) {
	cleanID := strings.TrimSpace(taskID)
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return StopRacerResult{}, fmt.Errorf("核对停止任务的运行模式失败：%w", err)
	}
	activeMode := string(mode)
	var stopped []string
	var pending bool
	var recheckPending bool
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		stopNow := core.UTCNowISO()
		const openHintSQL = `(max_attempts=0 AND zero_cu_t4=0 AND (review_json LIKE '%"Claims":[{%' OR review_json LIKE '%"ManualEndpoint":"%' OR review_json LIKE '%"PostCreateReview":true%' OR review_json LIKE '%"ReleasedAt":"%' OR review_json LIKE '%"release-grace"%'))`
		const setClause = `SET status='cancelled',finished_at=CASE WHEN COALESCE(owner_heartbeat_at,'')='' AND NOT (` + PendingWinnerSQL + `) AND NOT ` + openHintSQL + ` THEN ? ELSE NULL END`
		const retClause = ` RETURNING id, CASE WHEN ` + PendingWinnerSQL + ` THEN 1 ELSE 0 END, COALESCE(owner_heartbeat_at,''), COALESCE(review_json,''), finished_at IS NULL`
		var (
			rows *sql.Rows
			qErr error
		)
		if cleanID == "" {
			rows, qErr = tx.QueryContext(ctx, `UPDATE racer_tasks `+setClause+` WHERE mode = ? AND status IN `+ActiveTaskStatusesSQL+retClause, stopNow, activeMode)
		} else {
			rows, qErr = tx.QueryContext(ctx, `UPDATE racer_tasks `+setClause+` WHERE id = ? AND mode = ? AND status IN `+ActiveTaskStatusesSQL+retClause, stopNow, cleanID, activeMode)
		}
		if qErr != nil {
			return qErr
		}
		stopped = make([]string, 0)
		pending = false
		recheckPending = false
		var falsePositiveIDs []string
		for rows.Next() {
			var (
				id        string
				hasWinner bool
				hb        string
				reviewRaw string
				finNull   bool
			)
			if scanErr := rows.Scan(&id, &hasWinner, &hb, &reviewRaw, &finNull); scanErr != nil {
				rows.Close()
				return scanErr
			}
			stopped = append(stopped, id)
			pending = pending || hasWinner
			if finNull && hb == "" && !hasWinner {
				// 反序列化 review_json 精确核实是否存在真实未闭合线索或人工核对端点；
				// 全已闭合的假阳性记录在同一事务内立即补写 finished_at，不误留未结清态。
				if hasOpenReviewState(reviewRaw) {
					recheckPending = true
				} else {
					falsePositiveIDs = append(falsePositiveIDs, id)
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, id := range falsePositiveIDs {
			if _, execErr := tx.ExecContext(ctx, `UPDATE racer_tasks SET finished_at=? WHERE id=? AND status='cancelled' AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')='' AND NOT (`+PendingWinnerSQL+`)`, stopNow, id); execErr != nil {
				return execErr
			}
		}
		return tx.Commit()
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
	onStopped := s.onTasksStopped
	s.mu.Unlock()
	if len(stopped) > 0 && onStopped != nil {
		onStopped(append([]string(nil), stopped...))
	}
	if recheckPending {
		s.wakeReviewRecovery()
	}

	msg := fmt.Sprintf("已向 %d 个任务下发停止指令。", len(stopped))
	if pending {
		msg += "停止前已抢到的卡会入池。保活优先沿用显卡池的手动设置，未手动调整时按任务设置执行。如不需要请到显卡池释放。"
	}
	if recheckPending {
		msg += "部分挂起任务仍有待核对的云端创建线索，后台将自动核对并释放迟到实例后再结清。"
	}
	if len(stopped) == 0 {
		msg = "当前没有正在运行中的抢卡任务"
		if cleanID != "" {
			task, err := s.GetTask(ctx, cleanID)
			if err != nil {
				return StopRacerResult{}, err
			}
			if !strings.EqualFold(task.Mode, activeMode) {
				return StopRacerResult{}, racerModeConflict()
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
// 若基础等待窗口到期时仍有实机 CLI 释放收尾，自动追加宽限时间；若宽限到期仍未完成，明确落盘 release_unconfirmed 告警。
func (s *Service) Shutdown() {
	s.CloseStreams()
	defer s.waitSubscribersShutdown()
	defer s.finishBroadcasts()
	s.mu.Lock()
	activeIDs := make([]string, 0, len(s.activeCancels))
	for id, cancel := range s.activeCancels {
		activeIDs = append(activeIDs, id)
		if cancel != nil {
			cancel()
		}
	}
	clear(s.activeCancels)
	baseWait := s.shutdownBaseWait
	releaseGrace := s.shutdownReleaseGrace
	s.mu.Unlock()

	if baseWait <= 0 {
		baseWait = shutdownTaskWait
	}
	if releaseGrace < 0 {
		releaseGrace = 0
	}

	done := make(chan struct{})
	go func() {
		s.tasksWG.Wait()
		close(done)
	}()

	baseTimer := time.NewTimer(baseWait)
	select {
	case <-done:
		baseTimer.Stop()
		return
	case <-baseTimer.C:
	}

	if releaseGrace > 0 && s.hasActiveReleases() {
		log.Printf("[星穹二代] 抢卡引擎停机排水：仍有在途云端运行时释放尚未完成，追加宽限 %v 等待收尾", releaseGrace)
		graceTimer := time.NewTimer(releaseGrace)
		select {
		case <-done:
			graceTimer.Stop()
			return
		case <-graceTimer.C:
		}
	}

	s.finalizeTimedOutTasksOnShutdown(activeIDs)
}

func (s *Service) waitSubscribersShutdown() {
	subDone := make(chan struct{})
	go func() {
		s.subWG.Wait()
		close(subDone)
	}()
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-subDone:
	case <-timer.C:
	}
}

func (s *Service) finalizeTimedOutTasksOnShutdown(initialActiveIDs []string) {
	if s.store == nil || s.store.SQL == nil {
		return
	}
	nowISO := core.UTCNowISO()
	s.mu.Lock()
	seen := make(map[string]struct{}, len(initialActiveIDs)+len(s.activeLogs))
	for _, id := range initialActiveIDs {
		if id != "" {
			seen[id] = struct{}{}
		}
	}
	for id := range s.activeLogs {
		if id != "" {
			seen[id] = struct{}{}
		}
	}
	releasesByTask := make(map[string][]pendingReleaseRecord)
	for _, rec := range s.activeReleases {
		if rec == nil {
			continue
		}
		if rec.taskID != "" {
			seen[rec.taskID] = struct{}{}
			releasesByTask[rec.taskID] = append(releasesByTask[rec.taskID], *rec)
		}
	}
	type taskSnapshot struct {
		id       string
		logs     []RacerLogEntry
		releases []pendingReleaseRecord
		inActive bool
	}
	snapshots := make([]taskSnapshot, 0, len(seen))
	for id := range seen {
		run := s.activeLogs[id]
		rels := releasesByTask[id]
		if run == nil && len(rels) == 0 {
			continue
		}
		var entries []RacerLogEntry
		if run != nil {
			entries = append([]RacerLogEntry(nil), run.entries...)
		}
		snapshots = append(snapshots, taskSnapshot{
			id:       id,
			logs:     entries,
			releases: rels,
			inActive: run != nil,
		})
	}
	for id, rec := range s.activeReleases {
		if rec != nil {
			if _, ok := seen[rec.taskID]; ok {
				delete(s.activeReleases, id)
			}
		}
	}
	s.mu.Unlock()

	if len(snapshots) == 0 {
		return
	}

	totalDeadline := time.Now().Add(3 * time.Second)
	for i, snap := range snapshots {
		// 按剩余任务均摊总预算并保证每任务至少 400ms 独立写库窗口，避免首个慢任务耗尽公共上下文拖死其余任务。
		rem := time.Until(totalDeadline)
		if rem < 400*time.Millisecond {
			rem = 400 * time.Millisecond
		}
		perTask := rem / time.Duration(len(snapshots)-i)
		if perTask < 400*time.Millisecond {
			perTask = 400 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(context.Background(), perTask)
		// 已确认的胜卡由执行者继续登记或重启后按端点恢复，不得抢先盖上结束时间。
		var pending bool
		if err := s.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE id=? AND "+PendingWinnerSQL+")", snap.id).Scan(&pending); err != nil || pending {
			cancel()
			continue
		}
		logs := snap.logs
		// 先核对任务是否属于不限轮数可续跑任务：若可续跑且无在途未确认释卡，直接优雅挂起等待重启续跑，
		// 严禁先向可续跑任务写入无账号归属的「已强制终止」release_unconfirmed 与 racer.shutdown_timeout 审计。
		var resumable bool
		if err := s.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE id=? AND "+resumableSQL+")", snap.id).Scan(&resumable); err != nil {
			log.Printf("[星穹二代] 暂无法核对任务 %s 是否可续跑，保留现场", snap.id)
			cancel()
			continue
		}
		if resumable && len(snap.releases) == 0 && s.suspendIfNeeded(snap.id, logs) {
			cancel()
			continue
		}
		if len(snap.releases) > 0 {
			for _, rec := range snap.releases {
				detail := fmt.Sprintf("服务停机排水超时，云端运行时 %s 的释放结果尚未确认。请在服务恢复后前往「账号」同步并到「显卡池」扫描核对游离卡。", rec.colabEndpoint)
				logs = append(logs, RacerLogEntry{
					Type:      "release_unconfirmed",
					TaskID:    snap.id,
					AccountID: rec.accountID,
					NodeID:    rec.colabEndpoint,
					Region:    rec.region,
					Message:   detail,
					Timestamp: nowISO,
				})
				log.Printf("[星穹二代] 停机排水超时告警：任务 %s 账号 %s 运行时 %s 释放尚未确认，已落盘 release_unconfirmed 留痕", snap.id, rec.accountID, rec.colabEndpoint)
				s.writeAudit(ctx, "system", "racer.shutdown_release_unconfirmed", snap.id, "warning", detail, nowISO)
			}
		} else if snap.inActive {
			detail := "服务停机排水超时，抢卡任务已强制终止。若当时有在途云端申请，请在重启后同步账号并核对显卡池。"
			logs = append(logs, RacerLogEntry{
				Type:      "release_unconfirmed",
				TaskID:    snap.id,
				Message:   detail,
				Timestamp: nowISO,
			})
			log.Printf("[星穹二代] 停机排水超时告警：任务 %s 未能在停机窗口内收尾，已强制落盘终止并标记待核对", snap.id)
			s.writeAudit(ctx, "system", "racer.shutdown_timeout", snap.id, "warning", detail, nowISO)
		}
		// 仍更新活动日志、回放缓冲和跨实例告警。紧接着保存完整终态，不再额外同步写检查点。
		for j := len(snap.logs); j < len(logs); j++ {
			logs[j] = s.publishTaskEvent(ctx, logs[j], false)
		}
		s.mu.RLock()
		if run := s.activeLogs[snap.id]; run != nil {
			logs = append([]RacerLogEntry(nil), run.entries...)
		}
		s.mu.RUnlock()
		if resumable && s.suspendIfNeeded(snap.id, logs) {
			cancel()
			continue
		}
		var curStatus, reviewRaw string
		if err := s.store.Reader().QueryRowContext(ctx, "SELECT COALESCE(status,''), COALESCE(review_json,'') FROM racer_tasks WHERE id=?", snap.id).Scan(&curStatus, &reviewRaw); err != nil {
			// 读态失败时绝不盲目写死 finished_at 丢弃未闭合线索，保留现场交由重启恢复核对。
			log.Printf("[星穹二代] 停机超时核对任务 %s 当前状态与检查点失败，保留未结清现场：%v", snap.id, err)
			cancel()
			continue
		}
		if curStatus == "succeeded" {
			// 胜卡已入池、仍在首胜后延迟补查：只追加停机告警日志，保留胜卡字段、统计计数和空的结束时间，
			// 由新进程启动时的重启补查继续核对并释放其余账号的迟到卡。
			if err := s.persistSucceededLogs(ctx, snap.id, logs); err != nil {
				log.Printf("[星穹二代] 停机超时写入已胜出任务 %s 告警日志失败：%v", snap.id, err)
			}
			cancel()
			continue
		}
		if curStatus == "cancelled" && hasOpenReviewState(reviewRaw) {
			// 停机排水超时打断已停止且仍有未闭合线索任务的自动核对/释卡：保留 finished_at IS NULL 交由重启补查结清。
			if err := s.persistTaskState(ctx, snap.id, "cancelled", logs, nil, 0, 0, 0, 0, ""); err != nil {
				log.Printf("[星穹二代] 停机超时保存未结清已停止任务 %s 告警日志失败：%v", snap.id, err)
			}
			cancel()
			continue
		}
		if err := s.persistTaskState(ctx, snap.id, "cancelled", logs, nil, 0, 0, 0, 0, nowISO); err != nil {
			log.Printf("[星穹二代] 停机超时落盘任务 %s 终态失败：%v", snap.id, err)
		}
		cancel()
	}
}

func (s *Service) unregisterActiveTask(taskID string) {
	s.mu.Lock()
	delete(s.activeCancels, taskID)
	delete(s.winnerCancels, taskID)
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
	return s.publishTaskEvent(ctx, ev, true)
}

func (s *Service) publishTaskEvent(ctx context.Context, ev RacerLogEntry, checkpoint bool) RacerLogEntry {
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
			ev = run.appendReadable(ev)
		}
	}
	if s.recentEventsByMode == nil {
		s.recentEventsByMode = make(map[string][]RacerLogEntry)
	}
	if s.evictedSeqByMode == nil {
		s.evictedSeqByMode = make(map[string]int64)
	}
	if s.lastSeqByMode == nil {
		s.lastSeqByMode = make(map[string]int64)
	}
	buf := s.recentEventsByMode[ev.Mode]
	if len(buf) >= DefaultReplayBufferSize {
		if buf[0].Seq > s.evictedSeqByMode[ev.Mode] {
			s.evictedSeqByMode[ev.Mode] = buf[0].Seq
		}
		copy(buf, buf[1:])
		buf[len(buf)-1] = ev
	} else {
		buf = append(buf, ev)
	}
	s.recentEventsByMode[ev.Mode] = buf
	s.lastSeqByMode[ev.Mode] = ev.Seq
	// 在序号锁内入队，跨进程广播不占用抢卡、取消及多余卡释放路径。
	local, _ := s.bus.(*bus.MemoryBus)
	if local == nil && s.bus != nil && !s.broadcastClosed && (s.shutdownContext().Err() == nil || terminalBroadcast(ev.Type)) {
		s.enqueueBroadcastLocked(ev)
	}
	s.mu.Unlock()
	if checkpoint && criticalTaskLog(ev.Type) && ev.RepeatCount == 0 {
		s.flushRunningLog(ctx, ev.TaskID)
	}
	if local != nil {
		if raw, err := json.Marshal(ev); err == nil {
			_ = local.Publish(ctx, TopicRacerEvents, raw)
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
	return s.recentEventsForModeLocked(targetMode, limit)
}

func (s *Service) recentEventsForModeLocked(targetMode string, limit int) []RacerLogEntry {
	if limit <= 0 {
		return nil
	}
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

// RecentEventsSince 返回指定运行模式下序号严格大于 sinceSeq 的缓冲事件（最多返回最新的 limit 条；limit <= 0 时返回 nil；
// 当 sinceSeq <= 0 时退化为最近 limit 条），供 SSE 断点续传与订阅去重游标衔接使用。
func (s *Service) RecentEventsSince(mode string, sinceSeq int64, limit int) []RacerLogEntry {
	if limit <= 0 {
		return nil
	}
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
	out := make([]RacerLogEntry, 0, min(len(buf), limit))
	for _, ev := range buf {
		if ev.Seq > sinceSeq {
			out = append(out, ev)
		}
	}
	if len(out) == 0 {
		return nil
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	res := make([]RacerLogEntry, len(out))
	copy(res, out)
	return res
}
