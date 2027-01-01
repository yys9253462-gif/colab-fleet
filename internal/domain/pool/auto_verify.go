// 本文件实现未定位云端实例零迁移全自动核对引擎：
// 按账号聚合待核对线索、五态收敛状态机、后台周期+事件双通道协程，以及一键复核/停机止费/纳管入池操作。
package pool

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// EventUnlocatedVerifyRequested 为事件总线 TopicPoolEvents 上即时唤醒自动核对协程的事件类型。
const EventUnlocatedVerifyRequested = "unlocated_verify_requested"

// autoVerifyConfig 定义自动核对的时间窗、重查间隔、退避策略与并发度上限（生产默认按方案常数，测试可注入）。
type autoVerifyConfig struct {
	pollInterval         time.Duration
	inFlightMaxAge       time.Duration
	realEndpointGrace    time.Duration
	labelGrace           time.Duration
	labelCheckInterval   time.Duration
	labelRequiredChecks  int
	publicIntentGrace    time.Duration
	publicCheckInterval  time.Duration
	publicRequiredChecks int
	busyRetryDelay       time.Duration
	recentReceiptWindow  time.Duration
	maxConcurrency       int
	errorBackoffSteps    []time.Duration
	maxConsecutiveErrors int
}

func defaultAutoVerifyConfig() autoVerifyConfig {
	return autoVerifyConfig{
		pollInterval:         15 * time.Second,
		inFlightMaxAge:       5 * time.Minute,
		realEndpointGrace:    45 * time.Second,
		labelGrace:           90 * time.Second,
		labelCheckInterval:   25 * time.Second,
		labelRequiredChecks:  3,
		publicIntentGrace:    120 * time.Second,
		publicCheckInterval:  30 * time.Second,
		publicRequiredChecks: 2,
		busyRetryDelay:       10 * time.Second,
		recentReceiptWindow:  10 * time.Minute,
		maxConcurrency:       3,
		errorBackoffSteps:    []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 300 * time.Second},
		maxConsecutiveErrors: 3,
	}
}

type accountAutoVerifyState struct {
	status              string
	attempts            int
	consecutiveErrors   int
	cleanObservations   []time.Time
	publicCleanObs      map[string][]time.Time
	lastVerifiedAt      time.Time
	nextRetryAt         time.Time
	verifyError         string
	summary             string
	discoveredInstances []DiscoveredCloudInstance
	recentOutcome       *AccountVerificationGroup
	recentOutcomeAt     time.Time
}

// nonBlockingRuntimeAbsenceChecker 为后台自动核对提供严格非阻塞的单端点离线确认接口（红线 2），
// 遇账号文件锁忙时必须立即返回 colab.ErrCLIProfileBusy 而非阻塞等待。
type nonBlockingRuntimeAbsenceChecker interface {
	TryConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error)
}

type autoVerifyManager struct {
	mu            sync.Mutex
	cfg           autoVerifyConfig
	states        map[string]*accountAutoVerifyState
	wakeCh        chan struct{}
	pendingWake   map[string]bool
	busSubscribed atomic.Bool
}

// pruneStaleStates 周期裁剪已脱离待核对队列且安心回执已过期的账号内存态，防止长期运行内存无限增长（红线 7）。
func (m *autoVerifyManager) pruneStaleStates(now time.Time, activeAccounts map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	window := m.cfg.recentReceiptWindow
	if window <= 0 {
		window = 10 * time.Minute
	}
	for accID, st := range m.states {
		if activeAccounts[accID] {
			continue
		}
		if st == nil {
			delete(m.states, accID)
			continue
		}
		outcomeFresh := st.recentOutcome != nil && !st.recentOutcomeAt.IsZero() && now.Sub(st.recentOutcomeAt) <= window
		verifiedFresh := !st.lastVerifiedAt.IsZero() && now.Sub(st.lastVerifiedAt) <= window
		if !outcomeFresh && !verifiedFresh {
			delete(m.states, accID)
		}
	}
}

func newAutoVerifyManager() *autoVerifyManager {
	return &autoVerifyManager{
		cfg:         defaultAutoVerifyConfig(),
		states:      make(map[string]*accountAutoVerifyState),
		wakeCh:      make(chan struct{}, 1),
		pendingWake: make(map[string]bool),
	}
}

func (s *Service) ensureAutoVerify() *autoVerifyManager {
	if s.autoVerify == nil {
		s.autoVerify = newAutoVerifyManager()
	}
	return s.autoVerify
}

// setAutoVerifyConfig 供单元测试按需注入可控时间窗与重查间隔，生产默认使用 defaultAutoVerifyConfig。
func (s *Service) setAutoVerifyConfig(cfg autoVerifyConfig) {
	mgr := s.ensureAutoVerify()
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	def := defaultAutoVerifyConfig()
	if cfg.pollInterval <= 0 {
		cfg.pollInterval = def.pollInterval
	}
	if cfg.inFlightMaxAge <= 0 {
		cfg.inFlightMaxAge = def.inFlightMaxAge
	}
	if cfg.realEndpointGrace <= 0 {
		cfg.realEndpointGrace = def.realEndpointGrace
	}
	if cfg.labelGrace <= 0 {
		cfg.labelGrace = def.labelGrace
	}
	if cfg.labelCheckInterval <= 0 {
		cfg.labelCheckInterval = def.labelCheckInterval
	}
	if cfg.labelRequiredChecks <= 0 {
		cfg.labelRequiredChecks = def.labelRequiredChecks
	}
	if cfg.publicIntentGrace <= 0 {
		cfg.publicIntentGrace = def.publicIntentGrace
	}
	if cfg.publicCheckInterval <= 0 {
		cfg.publicCheckInterval = def.publicCheckInterval
	}
	if cfg.publicRequiredChecks <= 0 {
		cfg.publicRequiredChecks = def.publicRequiredChecks
	}
	if cfg.busyRetryDelay <= 0 {
		cfg.busyRetryDelay = def.busyRetryDelay
	}
	if cfg.recentReceiptWindow <= 0 {
		cfg.recentReceiptWindow = def.recentReceiptWindow
	}
	if cfg.maxConcurrency <= 0 {
		cfg.maxConcurrency = def.maxConcurrency
	}
	if len(cfg.errorBackoffSteps) == 0 {
		cfg.errorBackoffSteps = def.errorBackoffSteps
	}
	if cfg.maxConsecutiveErrors <= 0 {
		cfg.maxConsecutiveErrors = def.maxConsecutiveErrors
	}
	mgr.cfg = cfg
}

func (m *autoVerifyManager) config() autoVerifyConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

func (m *autoVerifyManager) getOrCreateLocked(accountID string) *accountAutoVerifyState {
	st := m.states[accountID]
	if st == nil {
		st = &accountAutoVerifyState{
			status:         VerifyStatusVerifying,
			publicCleanObs: make(map[string][]time.Time),
		}
		m.states[accountID] = st
	}
	if st.publicCleanObs == nil {
		st.publicCleanObs = make(map[string][]time.Time)
	}
	return st
}

func (m *autoVerifyManager) enqueueWake(accountIDs []string) {
	m.mu.Lock()
	if len(accountIDs) == 0 {
		m.pendingWake["*"] = true
	} else {
		for _, id := range accountIDs {
			if clean := strings.TrimSpace(id); clean != "" {
				m.pendingWake[clean] = true
			}
		}
	}
	m.mu.Unlock()
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *autoVerifyManager) drainWake() (all bool, ids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pendingWake) == 0 {
		return false, nil
	}
	if m.pendingWake["*"] {
		clear(m.pendingWake)
		return true, nil
	}
	ids = make([]string, 0, len(m.pendingWake))
	for id := range m.pendingWake {
		ids = append(ids, id)
	}
	clear(m.pendingWake)
	slices.Sort(ids)
	return false, ids
}

// NotifyUnlocatedVerifyRequested 通过事件总线 TopicPoolEvents 即时触发未定位自动核对；
// 仅在无事件总线、本机尚未建立订阅或发布失败时回退至本机 wakeCh，杜绝单机下同事件双倍触发重复外联。
func (s *Service) NotifyUnlocatedVerifyRequested(ctx context.Context, accountIDs []string, reason string) {
	if s == nil {
		return
	}
	cleanIDs := make([]string, 0, len(accountIDs))
	seen := make(map[string]bool, len(accountIDs))
	for _, id := range accountIDs {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			cleanIDs = append(cleanIDs, id)
		}
	}
	mgr := s.ensureAutoVerify()
	published := false
	if s.bus != nil {
		payload := map[string]any{
			"type":        EventUnlocatedVerifyRequested,
			"account_ids": cleanIDs,
			"reason":      strings.TrimSpace(reason),
		}
		if len(cleanIDs) == 1 {
			payload["account_id"] = cleanIDs[0]
		}
		if raw, err := json.Marshal(payload); err == nil {
			pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			if err := s.bus.Publish(pubCtx, TopicPoolEvents, raw); err == nil {
				published = true
			}
		}
	}
	if !published || !mgr.busSubscribed.Load() {
		mgr.enqueueWake(cleanIDs)
	}
}

// StartUnlocatedVerifier 启动未定位云端实例全自动核对后台协程：
// 采用 15 秒周期兜底 + TopicPoolEvents（unlocated_verify_requested）秒级即时唤醒双通道，
// 演练模式零外联，单轮并发度上限 3，收到 ctx.Done() 立即优雅退出。
func (s *Service) StartUnlocatedVerifier(ctx context.Context) {
	if s == nil {
		return
	}
	mgr := s.ensureAutoVerify()
	cfg := mgr.config()

	var evCh <-chan bus.Event
	var unsub func()
	if s.bus != nil {
		ch, cancel, err := bus.SubscribeReady(ctx, s.bus, TopicPoolEvents)
		if err == nil {
			evCh = ch
			unsub = cancel
			mgr.busSubscribed.Store(true)
			defer mgr.busSubscribed.Store(false)
		}
	}
	if unsub != nil {
		defer unsub()
	}

	ticker := time.NewTicker(cfg.pollInterval)
	defer ticker.Stop()

	// 进程启动后立即扫描一次，从库内未核销告警与 pending_create=1 自动建态续跑。
	if ctx.Err() == nil {
		s.RunUnlocatedVerifyTick(ctx)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-evCh:
			if !ok {
				evCh = nil
				mgr.busSubscribed.Store(false)
				continue
			}
			ids := parseVerifyWakeEvent(ev.Payload)
			if len(ids) > 0 {
				s.runUnlocatedVerifyAccounts(ctx, ids, true)
			}
		case <-mgr.wakeCh:
			all, ids := mgr.drainWake()
			if all {
				s.RunUnlocatedVerifyTick(ctx)
			} else if len(ids) > 0 {
				s.runUnlocatedVerifyAccounts(ctx, ids, true)
			}
		case <-ticker.C:
			s.RunUnlocatedVerifyTick(ctx)
		}
	}
}

func parseVerifyWakeEvent(payload []byte) []string {
	if len(payload) == 0 {
		return nil
	}
	var msg struct {
		Type       string   `json:"type"`
		AccountID  string   `json:"account_id"`
		AccountIDs []string `json:"account_ids"`
	}
	if json.Unmarshal(payload, &msg) != nil || msg.Type != EventUnlocatedVerifyRequested {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	if id := strings.TrimSpace(msg.AccountID); id != "" {
		seen[id] = true
		out = append(out, id)
	}
	for _, id := range msg.AccountIDs {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// RunUnlocatedVerifyTick 执行一轮待核对账号的后台周期自动核对（演练模式直接零外联短路）。
func (s *Service) RunUnlocatedVerifyTick(ctx context.Context) {
	if s == nil || s.store == nil || s.store.SQL == nil || ctx.Err() != nil {
		return
	}
	// 红线 7：演练模式绝对零外联。
	if s.effectiveMode(ctx) != core.ModeLive {
		return
	}
	accountIDs, err := s.listPendingVerificationAccountIDs(ctx)
	if err != nil {
		return
	}
	activeSet := make(map[string]bool, len(accountIDs))
	for _, id := range accountIDs {
		activeSet[id] = true
	}
	s.ensureAutoVerify().pruneStaleStates(s.nowUTC(), activeSet)
	if len(accountIDs) == 0 {
		return
	}
	s.runUnlocatedVerifyAccounts(ctx, accountIDs, false)
}

func (s *Service) listPendingVerificationAccountIDs(ctx context.Context) ([]string, error) {
	now := s.nowUTC()
	seen := make(map[string]bool)
	notices, err := pendingWinnerNotices(ctx, s.store.Reader(), string(core.ModeLive), "", now)
	if err != nil {
		return nil, err
	}
	for _, n := range notices {
		if acc := strings.TrimSpace(n.AccountID); acc != "" {
			seen[acc] = true
		}
	}
	intents, err := pendingPublicCreateIntents(ctx, s.store.Reader(), "", 200)
	if err != nil {
		return nil, err
	}
	for _, item := range intents {
		if acc := strings.TrimSpace(item.AccountID); acc != "" {
			seen[acc] = true
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

func (s *Service) runUnlocatedVerifyAccounts(ctx context.Context, accountIDs []string, ignoreNextRetry bool) {
	if s == nil || s.store == nil || s.store.SQL == nil || ctx.Err() != nil {
		return
	}
	if s.effectiveMode(ctx) != core.ModeLive {
		return
	}
	mgr := s.ensureAutoVerify()
	cfg := mgr.config()
	now := s.nowUTC()

	due := make([]string, 0, len(accountIDs))
	mgr.mu.Lock()
	for _, id := range accountIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		st := mgr.states[id]
		if !ignoreNextRetry && st != nil && !st.nextRetryAt.IsZero() && now.Before(st.nextRetryAt) {
			continue
		}
		due = append(due, id)
	}
	mgr.mu.Unlock()
	if len(due) == 0 {
		return
	}

	maxConc := cfg.maxConcurrency
	if maxConc <= 0 {
		maxConc = 3
	}
	sem := make(chan struct{}, maxConc)
	var wg sync.WaitGroup
dispatchLoop:
	for _, accID := range due {
		if ctx.Err() != nil {
			break dispatchLoop
		}
		select {
		case sem <- struct{}{}:
			if ctx.Err() != nil {
				<-sem
				break dispatchLoop
			}
		case <-ctx.Done():
			break dispatchLoop
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			_, _ = s.verifyAccountUnlocated(ctx, id, false)
		}(accID)
	}
	wg.Wait()
}

// acquireAutoVerifyLock 为单账号自动核对、一键停机与一键纳管统一抢占分布式互斥锁（pool:auto_verify:<account_id>）。
func (s *Service) acquireAutoVerifyLock(ctx context.Context, accountID string, maxTries int) (func(), bool, error) {
	if s.distLock == nil {
		return func() {}, true, nil
	}
	if maxTries <= 0 {
		maxTries = 1
	}
	lockKey := "pool:auto_verify:" + accountID
	for i := 0; i < maxTries; i++ {
		release, acquired, lockErr := bus.TryLockRenewing(ctx, s.distLock, lockKey, 45*time.Second, 5*time.Minute)
		if lockErr != nil || acquired {
			return release, acquired, lockErr
		}
		if i+1 < maxTries {
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
	}
	return nil, false, nil
}

// RecheckAccountVerification 立即打破退避执行指定账号一次去重云端自动核对，并返回最新分组状态。
func (s *Service) RecheckAccountVerification(ctx context.Context, accountID string) (AccountVerificationGroup, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountVerificationGroup{}, fmt.Errorf("%w: 缺少账号编号", ErrInvalidInput)
	}
	if s.effectiveMode(ctx) != core.ModeLive {
		return AccountVerificationGroup{}, fmt.Errorf("%w: 演练模式不支持云端实例自动核对", ErrNodeStateConflict)
	}
	// 立即打破退避重置下次核对时刻，允许立即复核。
	mgr := s.ensureAutoVerify()
	mgr.mu.Lock()
	if st := mgr.states[accountID]; st != nil {
		st.nextRetryAt = time.Time{}
	}
	mgr.mu.Unlock()
	return s.verifyAccountUnlocated(ctx, accountID, true)
}

// verifyAccountUnlocated 对单个账号执行一轮去重全自动云端核对（严格遵守 7 条防竞态红线）。
func (s *Service) verifyAccountUnlocated(ctx context.Context, accountID string, force bool) (AccountVerificationGroup, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountVerificationGroup{}, fmt.Errorf("%w: 缺少账号编号", ErrInvalidInput)
	}
	if s.effectiveMode(ctx) != core.ModeLive {
		return AccountVerificationGroup{AccountID: accountID, Status: VerifyStatusResolvedClear, Summary: "演练模式无需云端核对"}, nil
	}
	if ctx.Err() != nil {
		return AccountVerificationGroup{}, ctx.Err()
	}

	// 红线 7：多副本按账号抢占分布式互斥锁（pool:auto_verify:<account_id>）。
	maxTries := 1
	if force {
		maxTries = 3
	}
	releaseLock, acquired, lockErr := s.acquireAutoVerifyLock(ctx, accountID, maxTries)
	if lockErr != nil {
		return AccountVerificationGroup{}, lockErr
	}
	if !acquired {
		return s.snapshotAccountGroup(ctx, accountID)
	}
	defer releaseLock()

	mgr := s.ensureAutoVerify()
	cfg := mgr.config()
	// 红线 3：在任何外联请求之前冻结本轮核对截止时刻 observedAt。
	observedAt := s.nowUTC()

	notices, err := pendingWinnerNotices(ctx, s.store.Reader(), string(core.ModeLive), accountID, observedAt)
	if err != nil {
		return AccountVerificationGroup{}, err
	}
	intents, err := pendingPublicCreateIntents(ctx, s.store.Reader(), accountID, 100)
	if err != nil {
		return AccountVerificationGroup{}, err
	}
	if len(notices) == 0 && len(intents) == 0 {
		mgr.mu.Lock()
		if st := mgr.states[accountID]; st != nil {
			st.cleanObservations = nil
			clear(st.publicCleanObs)
			st.discoveredInstances = nil
			st.verifyError = ""
			st.consecutiveErrors = 0
			st.nextRetryAt = time.Time{}
		}
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}

	var accAlias, accEmail, accStatus string
	var accRevision int64
	accErr := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT COALESCE(alias,''), COALESCE(email,''), COALESCE(status,''), sync_applied_revision FROM accounts WHERE id = ?`,
		accountID,
	).Scan(&accAlias, &accEmail, &accStatus, &accRevision)
	if errors.Is(accErr, sql.ErrNoRows) || (accErr == nil && accStatus != "active") {
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accountID)
		st.status = VerifyStatusNeedsAttention
		st.verifyError = "账号已停用或不存在，无法自动外联核对"
		st.summary = "账号已停用或不存在，无法自动核对云端会话，请确认历史实例状态后手动归档"
		st.lastVerifiedAt = observedAt
		st.nextRetryAt = time.Time{}
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}
	if accErr != nil {
		return AccountVerificationGroup{}, accErr
	}
	cleanEmail := strings.TrimSpace(accEmail)
	if cleanEmail == "" {
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accountID)
		st.status = VerifyStatusNeedsAttention
		st.verifyError = "账号缺少登记邮箱，无法校验归属"
		st.summary = "账号缺少登记邮箱，已暂停自动关闭告警，请补全信息或手动核对"
		st.lastVerifiedAt = observedAt
		st.nextRetryAt = time.Time{}
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}

	// 红线 1（v2.2.76 保护）：外联前必查 AccountHasActiveLiveRaceInTx，活跃抢卡/显存探测窗内绝对零外联、零抢先纳管、零清 pending_create、零停机。
	raceActive, raceErr := AccountHasActiveLiveRaceInTx(ctx, s.store.Reader(), accountID)
	if raceErr != nil {
		return AccountVerificationGroup{}, raceErr
	}
	if raceActive {
		inFlight := isAccountInFlightWindow(notices, intents, observedAt, cfg.inFlightMaxAge)
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accountID)
		if inFlight {
			st.status = VerifyStatusInFlight
			st.summary = "正在建卡/等待云端回执（自动跟踪中），完成后将自动核对更新"
		} else {
			st.status = VerifyStatusVerifying
			st.summary = "该账号仍有进行中的抢卡任务，待任务结清后自动核对云端实例"
		}
		st.verifyError = ""
		st.nextRetryAt = observedAt.Add(cfg.pollInterval)
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}

	// 红线 4：预先核验邮箱归属摘要与换绑时间边界，换绑前原邮箱告警绝不自动关闭。
	ownerHash := core.HashToken(strings.ToLower(cleanEmail))
	needBoundary := slices.ContainsFunc(notices, func(n winnerNotice) bool { return n.Owner == "" })
	var emailChangedAt time.Time
	if needBoundary {
		emailChangedAt, err = loadEmailChangeBoundary(ctx, s.store.Reader(), accountID, observedAt)
		if err != nil {
			return AccountVerificationGroup{}, err
		}
	}
	var ownedNotices, foreignNotices []winnerNotice
	for _, n := range notices {
		stamp, ok := parseNoticeTimestamp(n.CreatedAt)
		if !ok {
			foreignNotices = append(foreignNotices, n)
			continue
		}
		if (n.Owner != "" && n.Owner != ownerHash) || (n.Owner == "" && !stamp.After(emailChangedAt)) {
			foreignNotices = append(foreignNotices, n)
			continue
		}
		ownedNotices = append(ownedNotices, n)
	}
	var ownedIntents, foreignIntents []pendingPublicCreateIntent
	for _, intent := range intents {
		if intent.OwnerHash != "" && intent.OwnerHash != ownerHash {
			foreignIntents = append(foreignIntents, intent)
			continue
		}
		ownedIntents = append(ownedIntents, intent)
	}
	if len(ownedNotices) == 0 && len(ownedIntents) == 0 && (len(foreignNotices) > 0 || len(foreignIntents) > 0) {
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accountID)
		st.status = VerifyStatusNeedsAttention
		st.cleanObservations = nil
		clear(st.publicCleanObs)
		st.verifyError = "账号登记邮箱已换绑，换绑前原邮箱遗留告警禁止自动关闭"
		st.summary = "检测到账号登记邮箱已换绑，为防误关原邮箱扣费提醒，请使用原邮箱核对后手动归档"
		st.lastVerifiedAt = observedAt
		st.nextRetryAt = time.Time{}
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}

	// 红线 2：每账号单次调用 ScanRemoteInventory（底层非阻塞 .nexus-operation.lock 租约）。
	var remotes []RemoteAssignment
	var info *colab.CCUInfo
	var scanErr error
	if scanner, ok := s.operator.(inventoryScanner); ok {
		remotes, info, scanErr = scanner.ScanRemoteInventory(ctx, accountID)
	} else {
		remotes, scanErr = s.operator.ScanRemoteAssignments(ctx, accountID)
	}
	if errors.Is(scanErr, colab.ErrCLIProfileBusy) {
		// 锁忙不递增错误计数，不清空已有干净观测，延迟 10 秒自动重试。
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accountID)
		st.status = VerifyStatusVerifying
		st.verifyError = ""
		st.nextRetryAt = s.nowUTC().Add(cfg.busyRetryDelay)
		st.summary = fmt.Sprintf("账号通道正在执行操作，%d 秒后自动复核", int(cfg.busyRetryDelay.Seconds()))
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}
	if scanErr != nil && remotes == nil {
		s.recordVerifyErrorState(accountID, observedAt, cfg, SanitizeLogError(scanErr.Error(), 180))
		return s.snapshotAccountGroup(ctx, accountID)
	}

	// 外联完成后复核账号仍活跃且邮箱未换绑（红线 4）。
	var afterStatus, afterEmail string
	var afterRevision int64
	if err := s.store.Reader().QueryRowContext(
		ctx, `SELECT COALESCE(status,''), COALESCE(email,''), sync_applied_revision FROM accounts WHERE id = ?`, accountID,
	).Scan(&afterStatus, &afterEmail, &afterRevision); err != nil || afterStatus != "active" || !strings.EqualFold(strings.TrimSpace(afterEmail), cleanEmail) {
		return s.snapshotAccountGroup(ctx, accountID)
	}
	accRevision = afterRevision

	// 读取当前在池活跃云端节点以及本地尚未确认停机（stopped + verified_stopped=0）的未决占用节点。
	activePoolByEP, activePoolBySess, pendingStopByEP, err := s.loadActivePoolMap(ctx, accountID)
	if err != nil {
		return AccountVerificationGroup{}, err
	}

	visible := endpointSet(remotes)
	nowAfterScan := s.nowUTC()
	adoptedCount := 0
	stoppedCount := 0
	clearedCount := 0
	lastResolvedEP := ""
	lastAdoptedGPU := ""

	// 处理遗留公开创建意向（pci-nexus-*）：优先核对是否已在池或可通过公开接口精确找回/连续 2 次 404 退场。
	publicDiscovered := make([]RemoteAssignment, 0)
	publicIntentByEP := make(map[string]pendingPublicCreateIntent)
	var publicProbeErr error
	var publicBusy bool
	if len(ownedIntents) > 0 {
		clearIntentObs := func(runtimeID string) {
			mgr.mu.Lock()
			if st := mgr.states[accountID]; st != nil {
				delete(st.publicCleanObs, runtimeID)
			}
			mgr.mu.Unlock()
		}
		pubVerifier, hasPubVerifier := s.operator.(PublicIntentVerifier)
		for _, intent := range ownedIntents {
			if ctx.Err() != nil {
				break
			}
			// 情况 1：库中已有同 runtime_id 的真实端点在活跃池中，或 runtime_id 本身已在活跃池中。
			mappedEP, alreadyInPool := s.findPooledEndpointForPublicIntent(ctx, accountID, intent.RuntimeID, activePoolByEP)
			if alreadyInPool {
				if activeNow, rErr := AccountHasActiveLiveRaceInTx(ctx, s.store.Reader(), accountID); rErr == nil && !activeNow {
					if err := s.completePublicIntentAdopted(ctx, pubVerifier, accountID, accAlias, mappedEP, intent.RuntimeID, nowAfterScan); err == nil {
						adoptedCount++
						lastResolvedEP = mappedEP
						clearIntentObs(intent.RuntimeID)
					}
				}
				continue
			}
			// 情况 2：在本次常规扫描清单中已可见该 runtime_id（确认在线，必须清空历史 404 连续计数）。
			if idx := slices.IndexFunc(remotes, func(rem RemoteAssignment) bool {
				return strings.TrimSpace(rem.ColabEndpoint) == intent.RuntimeID || strings.TrimSpace(rem.CLISessionName) == intent.RuntimeID
			}); idx >= 0 {
				clearIntentObs(intent.RuntimeID)
				ep := strings.TrimSpace(remotes[idx].ColabEndpoint)
				if ep != "" {
					publicIntentByEP[ep] = intent
				}
				continue
			}
			if !hasPubVerifier {
				// 无法探查证实缺失时，立即打断该意向的连续 404 计数，严禁跨未知轮次拼凑退场。
				clearIntentObs(intent.RuntimeID)
				continue
			}
			// 情况 3：通过 PublicIntentVerifier 探查公开运行时状态。
			probed, pErr := pubVerifier.ProbePublicCreateIntent(ctx, accountID, intent.RuntimeID)
			if errors.Is(pErr, colab.ErrCLIProfileBusy) {
				// 通道忙碌无法证明缺失，必须独立打断该意向的连续 404 计数。
				clearIntentObs(intent.RuntimeID)
				publicBusy = true
				continue
			}
			if pErr != nil {
				// 单项探查异常（如 500/超时）必须立即清空对应意向的连续 404 证据，防止混合核对时被其他意向成功掩盖并跨错拼凑退场。
				clearIntentObs(intent.RuntimeID)
				publicProbeErr = pErr
				continue
			}
			if probed != nil {
				// 探查到实例在线：立即清零该 runtime_id 的连续 404 计数（红线 5 严禁跨越在线记录拼凑 2 次 404）。
				clearIntentObs(intent.RuntimeID)
				ep := strings.TrimSpace(probed.ColabEndpoint)
				if ep == "" {
					ep = intent.RuntimeID
					probed.ColabEndpoint = ep
				}
				if activePoolByEP[ep] {
					if activeNow, rErr := AccountHasActiveLiveRaceInTx(ctx, s.store.Reader(), accountID); rErr == nil && !activeNow {
						if err := s.completePublicIntentAdopted(ctx, pubVerifier, accountID, accAlias, ep, intent.RuntimeID, nowAfterScan); err == nil {
							adoptedCount++
							lastResolvedEP = ep
						}
					}
					continue
				}
				if !visible[ep] {
					publicDiscovered = append(publicDiscovered, *probed)
					visible[ep] = true
				}
				publicIntentByEP[ep] = intent
				continue
			}
			// probed == nil：结构化 404，调用 ConfirmPublicIntentAbsent 非阻塞二次确认缺失。
			absent, absErr := pubVerifier.ConfirmPublicIntentAbsent(ctx, accountID, intent.RuntimeID)
			if errors.Is(absErr, colab.ErrCLIProfileBusy) {
				// 二次缺失确认遇通道忙碌不能证明缺失，独立打断该意向连续 404 计数。
				clearIntentObs(intent.RuntimeID)
				publicBusy = true
				continue
			}
			if absErr != nil {
				// 二次缺失确认异常同样必须立即清空该意向的连续 404 证据，严禁跨异常拼接 2 次 404 提前退场。
				clearIntentObs(intent.RuntimeID)
				publicProbeErr = absErr
				continue
			}
			if !absent {
				// 缺失确认未通过：立即清零连续 404 计数，防假安全拼凑。
				clearIntentObs(intent.RuntimeID)
				continue
			}
			// 红线 5：公开创建意向必须满 120 秒且连续 2 次（间隔 >= 30 秒）结构化 404 方可退场清零。
			updatedTS, hasUpdated := parseNoticeTimestamp(intent.UpdatedAt)
			mgr.mu.Lock()
			st := mgr.getOrCreateLocked(accountID)
			obsList := appendSpacedObservation(st.publicCleanObs[intent.RuntimeID], observedAt, cfg.publicCheckInterval)
			st.publicCleanObs[intent.RuntimeID] = obsList
			spacedCount := countSpacedObservationsAfter(obsList, intent.UpdatedAt, updatedTS, cfg.publicCheckInterval)
			mgr.mu.Unlock()

			if hasUpdated && observedAt.Sub(updatedTS) >= cfg.publicIntentGrace && spacedCount >= cfg.publicRequiredChecks {
				if activeNow, rErr := AccountHasActiveLiveRaceInTx(ctx, s.store.Reader(), accountID); rErr == nil && !activeNow {
					if err := pubVerifier.RetirePublicRuntimeIntent(ctx, accountID, intent.RuntimeID, intent.RuntimeID); err == nil {
						clearedCount++
						_ = s.recordPublicIntentVerifiedAudit(ctx, accountID, accAlias, intent.RuntimeID, "", VerifyStatusResolvedClear, "retire_public_intent",
							"已自动核对（2/2）：公开创建意向经结构化 404 确认无云端实例，已自动清零", nowAfterScan)
						clearIntentObs(intent.RuntimeID)
					}
				}
			}
		}
	}
	if publicBusy && len(publicDiscovered) == 0 {
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accountID)
		st.status = VerifyStatusVerifying
		st.verifyError = ""
		st.nextRetryAt = s.nowUTC().Add(cfg.busyRetryDelay)
		st.summary = fmt.Sprintf("账号通道正在执行操作，%d 秒后自动复核", int(cfg.busyRetryDelay.Seconds()))
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}
	if publicProbeErr != nil && len(publicDiscovered) == 0 {
		s.recordVerifyErrorState(accountID, observedAt, cfg, SanitizeLogError(publicProbeErr.Error(), 180))
		return s.snapshotAccountGroup(ctx, accountID)
	}

	// 同步写入账号官方库存观测，确保云端恢复完整一致时自动清零 accounts.inventory_observation（打通来源丙自动消警）。
	if info != nil && !info.BalanceUnavailable {
		listed := make([]string, 0, len(remotes)+len(publicDiscovered))
		for _, rem := range remotes {
			if ep := strings.TrimSpace(rem.ColabEndpoint); ep != "" {
				listed = append(listed, ep)
			}
		}
		for _, rem := range publicDiscovered {
			if ep := strings.TrimSpace(rem.ColabEndpoint); ep != "" {
				listed = append(listed, ep)
			}
		}
		_, _ = RecordInventoryCheck(ctx, s.store, s.bus, accountID, accRevision, false, info, listed, nowAfterScan)
	}

	// 分支 A1：若真实端点待核对告警或匹配会话名告警已在 pool_nodes 活跃登记，直接自动核销。
	var inPoolNoticeIDs []string
	for _, n := range ownedNotices {
		if !n.isLabelNotice() {
			if ep := strings.TrimSpace(n.Endpoint); ep != "" && activePoolByEP[ep] {
				inPoolNoticeIDs = append(inPoolNoticeIDs, n.NoticeID)
				lastResolvedEP = ep
			}
		} else if sess := noticeSessionName(n); sess != "" && activePoolBySess[sess] != "" {
			inPoolNoticeIDs = append(inPoolNoticeIDs, n.NoticeID)
			lastResolvedEP = activePoolBySess[sess]
		}
	}
	if len(inPoolNoticeIDs) > 0 {
		resolved, _ := s.resolveAccountNoticesTx(ctx, accountID, cleanEmail, inPoolNoticeIDs, observedAt, nowAfterScan,
			"自动核对确认对应云端实例已在显卡池活跃运行，自动关闭提示",
			map[string]any{
				"verify_outcome":    VerifyStatusResolvedAdopted,
				"resolved_endpoint": lastResolvedEP,
				"auto_action":       "already_in_pool",
				"summary":           "已自动核对：云端实例已在显卡池活跃运行，无需人工处理",
			}, true)
		adoptedCount += resolved
	}

	// 识别云端运行中但尚未入池的真实 GPU 实例（排除 CPU 会话与已在活跃池中的实例）。
	allRemotes := make([]RemoteAssignment, 0, len(remotes)+len(publicDiscovered))
	allRemotes = append(allRemotes, remotes...)
	allRemotes = append(allRemotes, publicDiscovered...)

	var unmanagedRemotes []RemoteAssignment
	seenUnmanaged := make(map[string]bool)
	for _, rem := range allRemotes {
		ep := strings.TrimSpace(rem.ColabEndpoint)
		if ep == "" || seenUnmanaged[ep] || activePoolByEP[ep] {
			continue
		}
		if gpu := strings.TrimSpace(rem.GPUType); gpu != "" && colab.IsCPUAccelerator(gpu) {
			continue
		}
		seenUnmanaged[ep] = true
		unmanagedRemotes = append(unmanagedRemotes, rem)
	}

	// 分支 A2：处理未入池的真实云端 GPU 实例（三路径：胜卡/公开意向自动纳管、精确败方自动双查停机、其余无名卡进 found_running）。
	var foundRunning []DiscoveredCloudInstance
	var stopRetryErr string
	if len(unmanagedRemotes) > 0 {
		// 一旦发现未入池真实云端运行实例，必须清零无扣费连续干净观测。
		mgr.mu.Lock()
		if st := mgr.states[accountID]; st != nil {
			st.cleanObservations = nil
		}
		mgr.mu.Unlock()

		// 再次复查红线 1：发任何纳管/停机操作前确认无活跃实机抢卡。
		if activeNow, rErr := AccountHasActiveLiveRaceInTx(ctx, s.store.Reader(), accountID); rErr == nil && activeNow {
			mgr.mu.Lock()
			st := mgr.getOrCreateLocked(accountID)
			st.status = VerifyStatusInFlight
			st.nextRetryAt = nowAfterScan.Add(cfg.pollInterval)
			st.summary = "检测到抢卡任务正在运行，已暂停自动操作并等待本轮结束"
			mgr.mu.Unlock()
			return s.snapshotAccountGroup(ctx, accountID)
		}

		pubVerifier, _ := s.operator.(PublicIntentVerifier)
		for _, rem := range unmanagedRemotes {
			ep := strings.TrimSpace(rem.ColabEndpoint)
			sess := strings.TrimSpace(rem.CLISessionName)

			// 情况①：归属「胜卡未完成登记」或「公开创建意向遗留」→ 自动安全纳管（若同端点存在未确认停机旧行则事务内原地复活，绝不重复插行双计燃速）。
			pubIntent, isPubIntent := publicIntentByEP[ep]
			winnerNoticeIDs := matchWinnerAdoptionNotices(ownedNotices, ep)
			if isPubIntent || len(winnerNoticeIDs) > 0 {
				nodeID, adoptErr := s.adoptRemoteAssignmentTx(ctx, accountID, accAlias, cleanEmail, accRevision, rem, observedAt, AutoVerifyActor)
				if adoptErr == nil && nodeID != "" {
					activePoolByEP[ep] = true
					delete(pendingStopByEP, ep)
					adoptedCount++
					lastResolvedEP = ep
					lastAdoptedGPU = strings.TrimSpace(rem.GPUType)
					if isPubIntent {
						_ = s.completePublicIntentAdopted(ctx, pubVerifier, accountID, accAlias, ep, pubIntent.RuntimeID, s.nowUTC())
					}
					if len(winnerNoticeIDs) > 0 {
						summaryMsg := formatAdoptedSummary(rem)
						_, _ = s.resolveAccountNoticesTx(ctx, accountID, cleanEmail, winnerNoticeIDs, observedAt, s.nowUTC(),
							summaryMsg,
							map[string]any{
								"verify_outcome":    VerifyStatusResolvedAdopted,
								"resolved_endpoint": ep,
								"resolved_node_id":  nodeID,
								"auto_action":       "auto_adopt_winner",
								"summary":           summaryMsg,
							}, true)
					}
					continue
				}
			}

			// 情况②：精确命中已知竞速败方/待释放线索（真实端点或精确 cli_session_name），且满足业务卡防误杀红线与循环内无活跃抢卡复核 → 自动双查停机止费。
			loserNoticeIDs := matchExactLoserNotices(ownedNotices, ep, sess)
			if len(loserNoticeIDs) > 0 {
				activeNow, rErr := AccountHasActiveLiveRaceInTx(ctx, s.store.Reader(), accountID)
				if rErr == nil && activeNow {
					mgr.mu.Lock()
					st := mgr.getOrCreateLocked(accountID)
					st.status = VerifyStatusInFlight
					st.nextRetryAt = s.nowUTC().Add(cfg.pollInterval)
					st.summary = "检测到抢卡任务正在运行，已中止自动停机并等待本轮结束"
					mgr.mu.Unlock()
					return s.snapshotAccountGroup(ctx, accountID)
				}
				safeToStop, guardErr := s.canAutoStopUnmanagedEndpoint(ctx, accountID, ep)
				if rErr == nil && guardErr == nil && safeToStop {
					pendingSnaps, snapErr := s.snapshotPendingStoppedNodesForEndpoint(ctx, accountID, ep)
					if snapErr != nil {
						stopRetryErr = SanitizeLogError(snapErr.Error(), 160)
					} else {
						verified, relErr := s.operator.ReleaseRuntime(ctx, ReleaseRuntimeRequest{
							AccountID:          accountID,
							ColabEndpoint:      ep,
							EndpointURL:        rem.EndpointURL,
							CLISessionName:     sess,
							EnforceDoubleCheck: true,
							Mode:               string(core.ModeLive),
						})
						if relErr == nil && verified {
							summaryMsg := fmt.Sprintf("已自动定位到竞速冗余实例（%s）并双查停机止费", formatInstanceSpecLabel(rem))
							upgradedIDs, persistErr := s.confirmVerifiedCloudEndpointStopTx(
								ctx, accountID, ep, cleanEmail, AutoVerifyActor, "auto_stop_loser", summaryMsg, pendingSnaps, s.nowUTC(),
							)
							if persistErr != nil {
								stopRetryErr = SanitizeLogError(persistErr.Error(), 160)
							} else {
								for _, nid := range upgradedIDs {
									s.invalidateNodeTunnel(nid)
									s.InvalidateRemoteNode(nid)
								}
								delete(pendingStopByEP, ep)
								resolved, _ := s.resolveAccountNoticesTx(ctx, accountID, cleanEmail, loserNoticeIDs, observedAt, s.nowUTC(),
									summaryMsg,
									map[string]any{
										"verify_outcome":    VerifyStatusResolvedStopped,
										"resolved_endpoint": ep,
										"auto_action":       "auto_stop_loser",
										"summary":           summaryMsg,
									}, true)
								if resolved == 0 {
									resolved = 1
								}
								stoppedCount += resolved
								lastResolvedEP = ep
								continue
							}
						} else if relErr != nil {
							stopRetryErr = SanitizeLogError(relErr.Error(), 160)
						} else {
							stopRetryErr = ErrStopNotVerified.Error()
						}
					}
				}
			}

			// 情况③：无法 100% 证明归属败方的云端未入池计费卡（含本地待核实停机但存在业务保护或来源不明的端点），
			// 严禁盲杀业务卡，一律进入 found_running 交由用户一键拍板（手动纳管时事务内原地复活旧行、单计燃速）。
			_ = pendingStopByEP[ep]
			foundRunning = append(foundRunning, toDiscoveredCloudInstance(rem))
		}
	}

	if len(foundRunning) > 0 {
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accountID)
		st.status = VerifyStatusFoundRunning
		st.attempts++
		st.consecutiveErrors = 0
		st.cleanObservations = nil
		st.discoveredInstances = foundRunning
		st.lastVerifiedAt = nowAfterScan
		st.nextRetryAt = nowAfterScan.Add(60 * time.Second)
		st.verifyError = stopRetryErr
		st.summary = formatFoundRunningSummary(foundRunning)
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}

	// 分支 B：当前零未入池 GPU 实例，先处理局部扫描错误（如 ListAssignments 返空但 GetCCUInfo 报 401/超时），
	// 严禁吞掉局部错误并错误清零 consecutiveErrors（红线 5）。
	if scanErr != nil {
		s.recordVerifyErrorState(accountID, observedAt, cfg, SanitizeLogError(scanErr.Error(), 180))
		return s.snapshotAccountGroup(ctx, accountID)
	}
	// 若官方用量报告存在未定位计费缺口（UnlocatedBilling != nil），严禁关闭任何标签型告警（红线 5）。
	if info != nil && !info.BalanceUnavailable && colab.UnlocatedBilling(info, len(visible)) != nil {
		s.recordVerifyErrorState(accountID, observedAt, cfg, "谷歌官方用量报告存在未定位计费缺口或燃速冲突，已暂停自动关闭并继续复核")
		return s.snapshotAccountGroup(ctx, accountID)
	}

	// B1：真实端点待核对告警（!isLabelNotice() 且不在云端可见清单中）：满 45 秒迟到宽限窗且获完整用量背书或非阻塞单查缺失确认后自动核销。
	completeInventory := isCompleteRemoteInventory(remotes, visible, info)
	var closableRealIDs []string
	var missingRealForCheck []winnerNotice
	for _, n := range ownedNotices {
		if n.isLabelNotice() {
			continue
		}
		ep := strings.TrimSpace(n.Endpoint)
		if ep == "" || visible[ep] || activePoolByEP[ep] {
			continue
		}
		stamp, ok := parseNoticeTimestamp(n.CreatedAt)
		if !ok || !noticeBeforeCutoff(n.CreatedAt, stamp, observedAt) {
			continue
		}
		if observedAt.Sub(stamp) < cfg.realEndpointGrace {
			continue
		}
		if completeInventory {
			closableRealIDs = append(closableRealIDs, n.NoticeID)
		} else {
			missingRealForCheck = append(missingRealForCheck, n)
		}
	}
	if len(missingRealForCheck) > 0 {
		var checkAbsentFn func(context.Context, string, string) (bool, error)
		if nbChecker, ok := s.operator.(nonBlockingRuntimeAbsenceChecker); ok {
			checkAbsentFn = nbChecker.TryConfirmRuntimeAbsent
		} else if checker, ok := s.operator.(runtimeAbsenceChecker); ok {
			checkAbsentFn = checker.ConfirmRuntimeAbsent
		}
		if checkAbsentFn != nil {
			checkedEP := make(map[string]bool)
			absentEP := make(map[string]bool)
			for _, n := range missingRealForCheck {
				ep := strings.TrimSpace(n.Endpoint)
				if !checkedEP[ep] {
					if ctx.Err() != nil {
						break
					}
					gone, absErr := checkAbsentFn(ctx, accountID, ep)
					if errors.Is(absErr, colab.ErrCLIProfileBusy) {
						mgr.mu.Lock()
						st := mgr.getOrCreateLocked(accountID)
						st.status = VerifyStatusVerifying
						st.verifyError = ""
						st.nextRetryAt = s.nowUTC().Add(cfg.busyRetryDelay)
						st.summary = fmt.Sprintf("账号通道正在执行操作，%d 秒后自动复核", int(cfg.busyRetryDelay.Seconds()))
						mgr.mu.Unlock()
						return s.snapshotAccountGroup(ctx, accountID)
					}
					checkedEP[ep] = true
					absentEP[ep] = absErr == nil && gone
				}
				if absentEP[ep] {
					closableRealIDs = append(closableRealIDs, n.NoticeID)
				}
			}
		}
	}
	if len(closableRealIDs) > 0 {
		meta := map[string]any{
			"verify_outcome":     VerifyStatusResolvedClear,
			"auto_action":        "auto_clear_missing_endpoint",
			"cloud_active_count": len(visible),
			"summary":            "已自动核对：云端无对应运行中实例，确认未扣费",
		}
		if info != nil && !info.BalanceUnavailable {
			meta["cloud_rate"] = info.ConsumptionRateHourly
		}
		resolved, _ := s.resolveAccountNoticesTx(ctx, accountID, cleanEmail, closableRealIDs, observedAt, s.nowUTC(),
			"已自动核对：云端无对应运行中实例，确认未扣费", meta, true)
		clearedCount += resolved
	}

	// B2：标签型/空端点待核对告警（彻底根治 A9 同秒 4 条 CLI 会话死挂 7 天）。
	var labelNotices []winnerNotice
	for _, n := range ownedNotices {
		if n.isLabelNotice() {
			labelNotices = append(labelNotices, n)
		}
	}
	hasMatchingSessionInCloud := false
	if len(labelNotices) > 0 {
		cloudSessions := make(map[string]bool, len(allRemotes))
		for _, rem := range allRemotes {
			if sess := strings.TrimSpace(rem.CLISessionName); sess != "" {
				cloudSessions[sess] = true
			}
		}
		for _, n := range labelNotices {
			if sess := noticeSessionName(n); sess != "" && cloudSessions[sess] {
				hasMatchingSessionInCloud = true
				break
			}
		}
	}
	if len(labelNotices) > 0 {
		if completeInventory && !hasMatchingSessionInCloud && len(unmanagedRemotes) == 0 {
			mgr.mu.Lock()
			st := mgr.getOrCreateLocked(accountID)
			st.cleanObservations = appendSpacedObservation(st.cleanObservations, observedAt, cfg.labelCheckInterval)
			obsSnap := slices.Clone(st.cleanObservations)
			mgr.mu.Unlock()

			var closableLabelIDs []string
			for _, n := range labelNotices {
				stamp, ok := parseNoticeTimestamp(n.CreatedAt)
				if !ok || !noticeBeforeCutoff(n.CreatedAt, stamp, observedAt) {
					continue
				}
				// 红线 5：必须同时满足距创建 >= 90 秒，且严格晚于该告警创建的连续完整用量背书 >= 3 次（间隔 >= 25 秒）。
				if observedAt.Sub(stamp) < cfg.labelGrace {
					continue
				}
				if countSpacedObservationsAfter(obsSnap, n.CreatedAt, stamp, cfg.labelCheckInterval) < cfg.labelRequiredChecks {
					continue
				}
				closableLabelIDs = append(closableLabelIDs, n.NoticeID)
			}
			if len(closableLabelIDs) > 0 {
				summaryMsg := fmt.Sprintf("已自动核对（%d/%d）：云端无对应运行中实例，确认未扣费", cfg.labelRequiredChecks, cfg.labelRequiredChecks)
				meta := map[string]any{
					"verify_outcome":     VerifyStatusResolvedClear,
					"auto_action":        "auto_clear_label_batch",
					"cloud_active_count": len(visible),
					"cloud_rate":         info.ConsumptionRateHourly,
					"summary":            summaryMsg,
				}
				resolved, _ := s.resolveAccountNoticesTx(ctx, accountID, cleanEmail, closableLabelIDs, observedAt, s.nowUTC(),
					summaryMsg, meta, true)
				clearedCount += resolved
			}
		} else {
			// 红线 5：中途出现缺少完整用量背书或同名会话残留时必须立即中断清零连续干净观测，严禁跨异常拼凑 3 次关警。
			mgr.mu.Lock()
			if st := mgr.states[accountID]; st != nil {
				st.cleanObservations = nil
			}
			mgr.mu.Unlock()
		}
	}

	// 步骤 9：回查该账号剩余未核销待核对项，更新内存状态机并返回最新分组。
	afterNow := s.nowUTC()
	remNotices, err := pendingWinnerNotices(ctx, s.store.Reader(), string(core.ModeLive), accountID, afterNow)
	if err != nil {
		return AccountVerificationGroup{}, err
	}
	remIntents, err := pendingPublicCreateIntents(ctx, s.store.Reader(), accountID, 100)
	if err != nil {
		return AccountVerificationGroup{}, err
	}

	mgr.mu.Lock()
	st := mgr.getOrCreateLocked(accountID)
	st.attempts++
	st.consecutiveErrors = 0
	st.discoveredInstances = nil
	st.verifyError = ""
	st.lastVerifiedAt = afterNow

	if len(remNotices) == 0 && len(remIntents) == 0 {
		outcome := VerifyStatusResolvedClear
		summary := fmt.Sprintf("已自动核对（%d/%d）：云端无对应运行中实例，确认未扣费", cfg.labelRequiredChecks, cfg.labelRequiredChecks)
		if adoptedCount > 0 {
			outcome = VerifyStatusResolvedAdopted
			if lastAdoptedGPU != "" {
				summary = fmt.Sprintf("已自动定位 %s 并纳管进显卡池", lastAdoptedGPU)
			} else {
				summary = "已自动核对：云端实例已定位并纳管进显卡池"
			}
		} else if stoppedCount > 0 {
			outcome = VerifyStatusResolvedStopped
			summary = "已自动定位竞速冗余实例并双查停机止费"
		} else if clearedCount == 0 {
			summary = "已自动核对：云端无对应运行中实例，确认未扣费"
		}
		tsISO := afterNow.UTC().Format(time.RFC3339)
		st.status = outcome
		st.cleanObservations = nil
		clear(st.publicCleanObs)
		st.nextRetryAt = time.Time{}
		st.summary = summary
		st.recentOutcome = &AccountVerificationGroup{
			AccountID:      accountID,
			AccountAlias:   accAlias,
			Status:         outcome,
			NoticeCount:    max(1, adoptedCount+stoppedCount+clearedCount),
			LastVerifiedAt: &tsISO,
			Summary:        summary,
		}
		st.recentOutcomeAt = afterNow
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}

	// 若剩余项全部属于外联期间新写入的告警，需要重新走满干净观测轮次。
	if len(remNotices) > 0 && clearedCount > 0 {
		// 仅保留晚于最老剩余告警的观测（保留精准历史，绝不借用旧批观测提前关闭新告警）。
		st.cleanObservations = pruneObservationsOlderThanNotices(st.cleanObservations, remNotices)
	}

	// 检查剩余项是否全属于换绑前原邮箱遗留。
	allRemForeign := true
	for _, n := range remNotices {
		stamp, ok := parseNoticeTimestamp(n.CreatedAt)
		if ok && !((n.Owner != "" && n.Owner != ownerHash) || (n.Owner == "" && !stamp.After(emailChangedAt))) {
			allRemForeign = false
			break
		}
	}
	if allRemForeign {
		for _, intent := range remIntents {
			if intent.OwnerHash == "" || intent.OwnerHash == ownerHash {
				allRemForeign = false
				break
			}
		}
	}
	if allRemForeign {
		st.status = VerifyStatusNeedsAttention
		st.verifyError = "账号登记邮箱已换绑，换绑前原邮箱遗留告警禁止自动关闭"
		st.summary = "检测到账号登记邮箱已换绑，换绑前原邮箱的待核对提示需由原邮箱核对后手动归档"
		st.nextRetryAt = time.Time{}
		mgr.mu.Unlock()
		return s.snapshotAccountGroup(ctx, accountID)
	}

	st.status = VerifyStatusVerifying
	st.nextRetryAt = computeNextVerifyTime(afterNow, remNotices, remIntents, st, cfg)
	if len(labelNotices) > 0 && !completeInventory {
		st.summary = "暂未取得完整谷歌官方用量背书，为防漏报继续等待自动复核"
	} else {
		done, req := computeCheckProgress(remNotices, remIntents, st, cfg)
		st.summary = fmt.Sprintf("后台自动核对中（%d/%d），确认无扣费后将自动消除提示", done, req)
	}
	mgr.mu.Unlock()
	return s.snapshotAccountGroup(ctx, accountID)
}

func (s *Service) recordVerifyErrorState(accountID string, observedAt time.Time, cfg autoVerifyConfig, errText string) {
	mgr := s.ensureAutoVerify()
	now := s.nowUTC()
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	st := mgr.getOrCreateLocked(accountID)
	st.attempts++
	st.consecutiveErrors++
	st.cleanObservations = nil
	clear(st.publicCleanObs)
	st.lastVerifiedAt = now
	if errText == "" {
		errText = "云端核对接口暂时异常，请稍后重试"
	}
	st.verifyError = errText
	backoffIdx := min(st.consecutiveErrors-1, len(cfg.errorBackoffSteps)-1)
	if backoffIdx < 0 {
		backoffIdx = 0
	}
	st.nextRetryAt = now.Add(cfg.errorBackoffSteps[backoffIdx])
	if st.consecutiveErrors >= cfg.maxConsecutiveErrors {
		st.status = VerifyStatusNeedsAttention
		st.summary = fmt.Sprintf("连续 %d 次自动核对失败：%s，可点击立即复核或前往官方会话核对", st.consecutiveErrors, errText)
	} else {
		st.status = VerifyStatusVerifyError
		st.summary = fmt.Sprintf("自动核对暂时受阻（第 %d 次）：%s，将按退避策略自动重试", st.consecutiveErrors, errText)
	}
}

// StopDiscoveredCloudInstance 对自动核对定位到的真实云端未入池实例执行一键双查停机止费，
// 全程持有账号分布式锁（pool:auto_verify:<account_id>）防与后台核对并发踩踏，
// 停机确认后推进账号同步版本号、重算燃速，并仅精确核销与该端点/会话匹配的早于停机前截止时刻的告警与公开意向，绝不连坐误关其他线索。
func (s *Service) StopDiscoveredCloudInstance(ctx context.Context, accountID string, req CloudVerifyStopInstanceRequest, actor string) (CloudVerifyStopInstanceResult, error) {
	accountID = strings.TrimSpace(accountID)
	ep := strings.TrimSpace(req.Endpoint)
	sess := strings.TrimSpace(req.CLISessionName)
	if accountID == "" || !isRealCloudEndpoint(ep) {
		return CloudVerifyStopInstanceResult{}, fmt.Errorf("%w: 缺少有效的账号编号或云端真实端点", ErrInvalidInput)
	}
	if s.effectiveMode(ctx) != core.ModeLive {
		return CloudVerifyStopInstanceResult{}, fmt.Errorf("%w: 演练模式不支持操作真实云端实例", ErrNodeStateConflict)
	}
	// 红线 7：与后台自动核对共享同一账号级分布式互斥锁，防并发回写踩踏 discoveredInstances。
	releaseLock, acquired, lockErr := s.acquireAutoVerifyLock(ctx, accountID, 5)
	if lockErr != nil {
		return CloudVerifyStopInstanceResult{}, lockErr
	}
	if !acquired {
		return CloudVerifyStopInstanceResult{}, fmt.Errorf("%w: 该账号正在执行后台自动核对，请 1 秒后重试", ErrNodeStateConflict)
	}
	defer releaseLock()

	var accAlias, accEmail, accStatus string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(alias,''), COALESCE(email,''), COALESCE(status,'') FROM accounts WHERE id=?`, accountID).Scan(&accAlias, &accEmail, &accStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CloudVerifyStopInstanceResult{}, ErrNodeNotFound
		}
		return CloudVerifyStopInstanceResult{}, err
	}
	if accStatus != "active" {
		return CloudVerifyStopInstanceResult{}, fmt.Errorf("%w: 所属账号未处于活跃状态，无法发起云端停机", ErrNodeStateConflict)
	}
	// 红线 1 & 6：活跃抢卡窗口或在池活跃节点禁止通过该旁路误杀。
	if activeRace, err := AccountHasActiveLiveRaceInTx(ctx, s.store.Reader(), accountID); err != nil {
		return CloudVerifyStopInstanceResult{}, err
	} else if activeRace {
		return CloudVerifyStopInstanceResult{}, fmt.Errorf("%w: 该账号当前正处于活跃抢卡窗口，请等待抢卡结束或先停止任务后再操作", ErrNodeStateConflict)
	}
	safe, err := s.canAutoStopUnmanagedEndpoint(ctx, accountID, ep)
	if err != nil {
		return CloudVerifyStopInstanceResult{}, err
	}
	if !safe {
		return CloudVerifyStopInstanceResult{}, fmt.Errorf("%w: 该端点已在显卡池活跃登记或存在在跑任务，请在显卡池节点卡片上操作释放", ErrNodeStateConflict)
	}
	pendingSnaps, snapErr := s.snapshotPendingStoppedNodesForEndpoint(ctx, accountID, ep)
	if snapErr != nil {
		return CloudVerifyStopInstanceResult{}, snapErr
	}

	// 冻结停机前截止时刻，严守红线 3。
	stopStarted := s.nowUTC()
	verified, relErr := s.operator.ReleaseRuntime(ctx, ReleaseRuntimeRequest{
		AccountID:          accountID,
		ColabEndpoint:      ep,
		CLISessionName:     sess,
		EnforceDoubleCheck: true,
		Mode:               string(core.ModeLive),
	})
	if relErr != nil {
		if errors.Is(relErr, ErrStopNotVerified) {
			return CloudVerifyStopInstanceResult{}, relErr
		}
		return CloudVerifyStopInstanceResult{}, fmt.Errorf("%w: %s", ErrStopNotVerified, SanitizeLogError(relErr.Error(), 180))
	}
	if !verified {
		return CloudVerifyStopInstanceResult{}, ErrStopNotVerified
	}

	now := s.nowUTC()
	summaryMsg := fmt.Sprintf("已对定位到的云端实例（%s）执行双查停机止费", ep)
	upgradedIDs, persistErr := s.confirmVerifiedCloudEndpointStopTx(
		ctx, accountID, ep, accEmail, actor, "manual_oneclick_stop", summaryMsg, pendingSnaps, now,
	)
	if persistErr != nil {
		// 事务落库失败、节点复活或账号换绑时，绝不可假宣称本站已收敛，保留未决证据并触发复核。
		mgr := s.ensureAutoVerify()
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accountID)
		st.status = VerifyStatusVerifying
		st.cleanObservations = nil
		st.nextRetryAt = now
		st.verifyError = SanitizeLogError(persistErr.Error(), 160)
		st.summary = fmt.Sprintf("云端实例（%s）双查停机回执落库受阻，已保留现场并触发自动复核", ep)
		mgr.mu.Unlock()
		s.NotifyUnlocatedVerifyRequested(ctx, []string{accountID}, "post_stop_persist_failed")
		return CloudVerifyStopInstanceResult{}, persistErr
	}
	for _, nid := range upgradedIDs {
		s.invalidateNodeTunnel(nid)
		s.InvalidateRemoteNode(nid)
	}

	// 从内存已发现列表中移除该端点。
	mgr := s.ensureAutoVerify()
	remainingDiscovered := 0
	mgr.mu.Lock()
	if st := mgr.states[accountID]; st != nil {
		kept := make([]DiscoveredCloudInstance, 0, len(st.discoveredInstances))
		for _, inst := range st.discoveredInstances {
			if strings.TrimSpace(inst.Endpoint) != ep {
				kept = append(kept, inst)
			}
		}
		st.discoveredInstances = kept
		remainingDiscovered = len(kept)
	}
	mgr.mu.Unlock()

	cleanEmail := strings.TrimSpace(accEmail)
	ownerHash := ""
	if cleanEmail != "" {
		ownerHash = core.HashToken(strings.ToLower(cleanEmail))
	}
	// 红线 3 & 5：仅精确核销与当前停机端点或会话名匹配的告警，绝不凭 remainingDiscovered==0 连坐关闭无关标签线索。
	notices, _ := pendingWinnerNotices(ctx, s.store.Reader(), string(core.ModeLive), accountID, stopStarted)
	var toResolve []string
	for _, n := range notices {
		if !n.isLabelNotice() && strings.TrimSpace(n.Endpoint) == ep {
			toResolve = append(toResolve, n.NoticeID)
			continue
		}
		if sess != "" && noticeSessionName(n) == sess {
			toResolve = append(toResolve, n.NoticeID)
		}
	}
	resolvedCnt := 0
	if len(toResolve) > 0 && cleanEmail != "" {
		resolvedCnt, _ = s.resolveAccountNoticesTx(ctx, accountID, cleanEmail, toResolve, stopStarted, now,
			summaryMsg,
			map[string]any{
				"verify_outcome":    VerifyStatusResolvedStopped,
				"resolved_endpoint": ep,
				"auto_action":       "manual_oneclick_stop",
				"operator":          actor,
				"summary":           summaryMsg,
			}, true)
	}
	// 仅清理精确匹配当前端点、归属一致且严格早于 stopStarted 的公开创建意向，绝不波及无关意向。
	if pubVerifier, ok := s.operator.(PublicIntentVerifier); ok && ownerHash != "" {
		intents, _ := pendingPublicCreateIntents(ctx, s.store.Reader(), accountID, 50)
		for _, intent := range intents {
			if intent.RuntimeID != ep && intent.Endpoint != ep {
				continue
			}
			if intent.OwnerHash != "" && intent.OwnerHash != ownerHash {
				continue
			}
			if ts, ok := parseNoticeTimestamp(intent.UpdatedAt); !ok || !noticeBeforeCutoff(intent.UpdatedAt, ts, stopStarted) {
				continue
			}
			if err := pubVerifier.RetirePublicRuntimeIntent(ctx, accountID, ep, intent.RuntimeID); err == nil {
				_ = s.recordPublicIntentVerifiedAudit(ctx, accountID, accAlias, intent.RuntimeID, ep, VerifyStatusResolvedStopped, "manual_oneclick_stop", summaryMsg, now)
			}
		}
	}

	remNotices, _ := pendingWinnerNotices(ctx, s.store.Reader(), string(core.ModeLive), accountID, now)
	remIntents, _ := pendingPublicCreateIntents(ctx, s.store.Reader(), accountID, 50)
	hasRemainingPending := len(remNotices) > 0 || len(remIntents) > 0

	mgr.mu.Lock()
	st := mgr.getOrCreateLocked(accountID)
	st.lastVerifiedAt = now
	st.verifyError = ""
	st.consecutiveErrors = 0
	if remainingDiscovered > 0 {
		st.status = VerifyStatusFoundRunning
		st.summary = formatFoundRunningSummary(st.discoveredInstances)
	} else if hasRemainingPending {
		// 若账号尚有其他未核销标签/意向线索，必须转回 verifying 并由后台按严格门禁复核收敛，绝不连坐关闭。
		st.status = VerifyStatusVerifying
		st.cleanObservations = nil
		st.nextRetryAt = now
		st.summary = fmt.Sprintf("已完成实例（%s）停机止费，正在自动复核该账号其余待核对线索", ep)
	} else {
		tsISO := now.UTC().Format(time.RFC3339)
		st.status = VerifyStatusResolvedStopped
		st.cleanObservations = nil
		clear(st.publicCleanObs)
		st.nextRetryAt = time.Time{}
		st.summary = summaryMsg
		st.recentOutcome = &AccountVerificationGroup{
			AccountID:      accountID,
			AccountAlias:   accAlias,
			Status:         VerifyStatusResolvedStopped,
			NoticeCount:    max(1, resolvedCnt),
			LastVerifiedAt: &tsISO,
			Summary:        summaryMsg,
		}
		st.recentOutcomeAt = now
	}
	mgr.mu.Unlock()

	if remainingDiscovered == 0 && hasRemainingPending {
		s.NotifyUnlocatedVerifyRequested(ctx, []string{accountID}, "post_stop_reverify")
	}

	group, err := s.snapshotAccountGroup(ctx, accountID)
	if err != nil {
		return CloudVerifyStopInstanceResult{}, err
	}
	return CloudVerifyStopInstanceResult{
		OK:              true,
		VerifiedStopped: true,
		Endpoint:        ep,
		Message:         summaryMsg,
		Group:           group,
	}, nil
}

// AdoptDiscoveredCloudInstance 将自动核对发现的真实云端未入池运行实例一键纳管进显卡池。
// 全程持有账号分布式互斥锁，并在写事务内严格调用 AccountHasActiveLiveRaceInTx 保护活跃抢卡与显存实测窗口（红线 1、7）。
func (s *Service) AdoptDiscoveredCloudInstance(ctx context.Context, accountID string, req CloudVerifyAdoptInstanceRequest, actor string) (CloudVerifyAdoptInstanceResult, error) {
	accountID = strings.TrimSpace(accountID)
	ep := strings.TrimSpace(req.Endpoint)
	if accountID == "" || !isRealCloudEndpoint(ep) {
		return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("%w: 缺少有效的账号编号或云端真实端点", ErrInvalidInput)
	}
	if s.effectiveMode(ctx) != core.ModeLive {
		return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("%w: 演练模式不支持纳管真实云端实例", ErrNodeStateConflict)
	}
	// 红线 7：与后台自动核对共享账号级分布式互斥锁，防并发回写踩踏 discoveredInstances。
	releaseLock, acquired, lockErr := s.acquireAutoVerifyLock(ctx, accountID, 5)
	if lockErr != nil {
		return CloudVerifyAdoptInstanceResult{}, lockErr
	}
	if !acquired {
		return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("%w: 该账号正在执行后台自动核对，请 1 秒后重试", ErrNodeStateConflict)
	}
	defer releaseLock()

	var accAlias, accEmail, accStatus string
	var accRevision int64
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(alias,''), COALESCE(email,''), COALESCE(status,''), sync_applied_revision FROM accounts WHERE id=?`, accountID).Scan(&accAlias, &accEmail, &accStatus, &accRevision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return CloudVerifyAdoptInstanceResult{}, ErrNodeNotFound
		}
		return CloudVerifyAdoptInstanceResult{}, err
	}
	if accStatus != "active" {
		return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("%w: 所属账号未处于活跃状态，无法纳管实例", ErrNodeStateConflict)
	}

	// 发现缓存仅作界面展示与非关键字段提示，严禁替代实时云端存在核验；
	// 每次手动纳管均须在冻结观察时刻后强制执行实时云端探测，防止将已释放实例凭陈旧缓存重新登记为运行中。
	var cachedHint *DiscoveredCloudInstance
	mgr := s.ensureAutoVerify()
	mgr.mu.Lock()
	if st := mgr.states[accountID]; st != nil {
		for _, inst := range st.discoveredInstances {
			if strings.TrimSpace(inst.Endpoint) == ep {
				cp := inst
				cachedHint = &cp
				break
			}
		}
	}
	mgr.mu.Unlock()

	observeStarted := s.nowUTC()
	var remotes []RemoteAssignment
	var scanErr error
	if scanner, ok := s.operator.(inventoryScanner); ok {
		remotes, _, scanErr = scanner.ScanRemoteInventory(ctx, accountID)
	} else {
		remotes, scanErr = s.operator.ScanRemoteAssignments(ctx, accountID)
	}
	if errors.Is(scanErr, colab.ErrCLIProfileBusy) {
		return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("%w: 账号通道正在执行操作，暂无法实时核验该云端实例，请稍后重试", ErrNodeStateConflict)
	}
	if scanErr != nil {
		return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("实时核验待纳管云端实例失败，请刷新后重试：%s", SanitizeLogError(scanErr.Error(), 160))
	}

	var target RemoteAssignment
	foundLive := false
	for _, rem := range remotes {
		if strings.TrimSpace(rem.ColabEndpoint) == ep {
			target = rem
			foundLive = true
			break
		}
	}
	// 若常规清单未见该端点但存在关联的未结清公开创建意向，通过公开探查接口实时复核存在性。
	if !foundLive {
		if pubVerifier, ok := s.operator.(PublicIntentVerifier); ok {
			intents, _ := pendingPublicCreateIntents(ctx, s.store.Reader(), accountID, 50)
			for _, intent := range intents {
				if strings.TrimSpace(intent.RuntimeID) != ep && strings.TrimSpace(intent.Endpoint) != ep {
					continue
				}
				probed, pErr := pubVerifier.ProbePublicCreateIntent(ctx, accountID, intent.RuntimeID)
				if errors.Is(pErr, colab.ErrCLIProfileBusy) {
					return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("%w: 账号通道正在执行操作，暂无法实时核验该公开运行时，请稍后重试", ErrNodeStateConflict)
				}
				if pErr != nil {
					return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("实时核验公开运行时失败，请刷新后重试：%s", SanitizeLogError(pErr.Error(), 160))
				}
				if probed != nil {
					probedEP := strings.TrimSpace(probed.ColabEndpoint)
					if probedEP == "" {
						probedEP = intent.RuntimeID
						probed.ColabEndpoint = probedEP
					}
					if probedEP == ep {
						target = *probed
						foundLive = true
						break
					}
				}
			}
		}
	}
	if !foundLive {
		// 实时核验确认该实例已不在云端：立即清理过期缓存项并拒绝写入，避免陈旧发现把已释放实例登记为运行中。
		mgr.mu.Lock()
		if st := mgr.states[accountID]; st != nil && len(st.discoveredInstances) > 0 {
			kept := make([]DiscoveredCloudInstance, 0, len(st.discoveredInstances))
			for _, inst := range st.discoveredInstances {
				if strings.TrimSpace(inst.Endpoint) != ep {
					kept = append(kept, inst)
				}
			}
			st.discoveredInstances = kept
			if len(kept) == 0 && st.status == VerifyStatusFoundRunning {
				st.status = VerifyStatusVerifying
				st.summary = "云端实例状态已变化，请刷新或等待自动复核"
			}
		}
		mgr.mu.Unlock()
		return CloudVerifyAdoptInstanceResult{}, fmt.Errorf("%w: 云端实时核验未发现端点 %s，可能已自动释放，请刷新后复核", ErrNodeNotFound, ep)
	}
	if cachedHint != nil {
		if strings.TrimSpace(target.CLISessionName) == "" {
			target.CLISessionName = strings.TrimSpace(cachedHint.CLISessionName)
		}
		if strings.TrimSpace(target.GPUType) == "" {
			target.GPUType = strings.TrimSpace(cachedHint.GPUType)
		}
		if target.VRAMTotalGB <= 0 && cachedHint.VRAMTotalGB > 0 {
			target.VRAMTotalGB = cachedHint.VRAMTotalGB
		}
		if target.CUPerHour <= 0 && cachedHint.CUPerHour > 0 {
			target.CUPerHour = cachedHint.CUPerHour
		}
	}

	adoptStarted := observeStarted
	nodeID, err := s.adoptRemoteAssignmentTx(ctx, accountID, accAlias, strings.TrimSpace(accEmail), accRevision, target, adoptStarted, actor)
	if err != nil {
		return CloudVerifyAdoptInstanceResult{}, err
	}

	now := s.nowUTC()
	remainingDiscovered := 0
	mgr.mu.Lock()
	if st := mgr.states[accountID]; st != nil {
		kept := make([]DiscoveredCloudInstance, 0, len(st.discoveredInstances))
		for _, inst := range st.discoveredInstances {
			if strings.TrimSpace(inst.Endpoint) != ep {
				kept = append(kept, inst)
			}
		}
		st.discoveredInstances = kept
		remainingDiscovered = len(kept)
	}
	mgr.mu.Unlock()

	cleanEmail := strings.TrimSpace(accEmail)
	ownerHash := ""
	if cleanEmail != "" {
		ownerHash = core.HashToken(strings.ToLower(cleanEmail))
	}
	// 红线 3 & 5：仅精确核销匹配当前纳管端点或会话名的历史告警，绝不连坐关闭或错绑无关公开意向。
	notices, _ := pendingWinnerNotices(ctx, s.store.Reader(), string(core.ModeLive), accountID, adoptStarted)
	var toResolve []string
	for _, n := range notices {
		if !n.isLabelNotice() && strings.TrimSpace(n.Endpoint) == ep {
			toResolve = append(toResolve, n.NoticeID)
			continue
		}
		if sess := strings.TrimSpace(target.CLISessionName); sess != "" && noticeSessionName(n) == sess {
			toResolve = append(toResolve, n.NoticeID)
		}
	}
	summaryMsg := formatAdoptedSummary(target)
	resolvedCnt := 0
	if len(toResolve) > 0 && cleanEmail != "" {
		resolvedCnt, _ = s.resolveAccountNoticesTx(ctx, accountID, cleanEmail, toResolve, adoptStarted, now,
			summaryMsg,
			map[string]any{
				"verify_outcome":    VerifyStatusResolvedAdopted,
				"resolved_endpoint": ep,
				"resolved_node_id":  nodeID,
				"auto_action":       "manual_oneclick_adopt",
				"operator":          actor,
				"summary":           summaryMsg,
			}, true)
	}
	if pubVerifier, ok := s.operator.(PublicIntentVerifier); ok && ownerHash != "" {
		intents, _ := pendingPublicCreateIntents(ctx, s.store.Reader(), accountID, 50)
		for _, intent := range intents {
			if intent.RuntimeID != ep && intent.Endpoint != ep {
				continue
			}
			if intent.OwnerHash != "" && intent.OwnerHash != ownerHash {
				continue
			}
			if ts, ok := parseNoticeTimestamp(intent.UpdatedAt); !ok || !noticeBeforeCutoff(intent.UpdatedAt, ts, adoptStarted) {
				continue
			}
			_ = s.completePublicIntentAdopted(ctx, pubVerifier, accountID, accAlias, ep, intent.RuntimeID, now)
		}
	}

	remNotices, _ := pendingWinnerNotices(ctx, s.store.Reader(), string(core.ModeLive), accountID, now)
	remIntents, _ := pendingPublicCreateIntents(ctx, s.store.Reader(), accountID, 50)
	hasRemainingPending := len(remNotices) > 0 || len(remIntents) > 0

	mgr.mu.Lock()
	st := mgr.getOrCreateLocked(accountID)
	st.lastVerifiedAt = now
	st.verifyError = ""
	st.consecutiveErrors = 0
	if remainingDiscovered > 0 {
		st.status = VerifyStatusFoundRunning
		st.summary = formatFoundRunningSummary(st.discoveredInstances)
	} else if hasRemainingPending {
		st.status = VerifyStatusVerifying
		st.cleanObservations = nil
		st.nextRetryAt = now
		st.summary = fmt.Sprintf("已将实例（%s）纳管进显卡池，正在自动复核该账号其余待核对线索", ep)
	} else {
		tsISO := now.UTC().Format(time.RFC3339)
		st.status = VerifyStatusResolvedAdopted
		st.cleanObservations = nil
		clear(st.publicCleanObs)
		st.nextRetryAt = time.Time{}
		st.summary = summaryMsg
		st.recentOutcome = &AccountVerificationGroup{
			AccountID:      accountID,
			AccountAlias:   accAlias,
			Status:         VerifyStatusResolvedAdopted,
			NoticeCount:    max(1, resolvedCnt),
			LastVerifiedAt: &tsISO,
			Summary:        summaryMsg,
		}
		st.recentOutcomeAt = now
	}
	mgr.mu.Unlock()

	if remainingDiscovered == 0 && hasRemainingPending {
		s.NotifyUnlocatedVerifyRequested(ctx, []string{accountID}, "post_adopt_reverify")
	}

	group, err := s.snapshotAccountGroup(ctx, accountID)
	if err != nil {
		return CloudVerifyAdoptInstanceResult{}, err
	}
	return CloudVerifyAdoptInstanceResult{
		OK:       true,
		NodeID:   nodeID,
		Endpoint: ep,
		Message:  summaryMsg,
		Group:    group,
	}, nil
}

// ListCloudVerifications 汇总当前待核对账号与近期 10 分钟已自动核对回执，按账号聚合返回，
// 同时向后兼容地为 winners 中每条记录回填只读 VerifyStatus。
func (s *Service) ListCloudVerifications(ctx context.Context, nodes []NodeOut, winners []UnlocatedWinner) ([]AccountVerificationGroup, error) {
	mode := string(s.effectiveMode(ctx))
	now := s.nowUTC()
	mgr := s.ensureAutoVerify()
	cfg := mgr.config()

	type accBucket struct {
		accountID string
		alias     string
		items     []UnlocatedWinner
		notices   []winnerNotice
		intents   []pendingPublicCreateIntent
	}
	buckets := make(map[string]*accBucket)
	ensureBucket := func(accID, alias string) *accBucket {
		b := buckets[accID]
		if b == nil {
			b = &accBucket{accountID: accID, alias: strings.TrimSpace(alias)}
			buckets[accID] = b
		}
		if b.alias == "" && strings.TrimSpace(alias) != "" {
			b.alias = strings.TrimSpace(alias)
		}
		return b
	}

	for _, w := range winners {
		accID := strings.TrimSpace(w.AccountID)
		if accID == "" {
			continue
		}
		b := ensureBucket(accID, w.AccountAlias)
		b.items = append(b.items, w)
	}

	rawNotices, err := pendingWinnerNotices(ctx, s.store.Reader(), mode, "", now)
	if err != nil {
		return nil, err
	}
	for _, n := range rawNotices {
		accID := strings.TrimSpace(n.AccountID)
		if accID == "" {
			continue
		}
		if b := buckets[accID]; b != nil {
			b.notices = append(b.notices, n)
		}
	}
	if mode == string(core.ModeLive) {
		rawIntents, err := pendingPublicCreateIntents(ctx, s.store.Reader(), "", 200)
		if err != nil {
			return nil, err
		}
		for _, intent := range rawIntents {
			if b := buckets[intent.AccountID]; b != nil {
				b.intents = append(b.intents, intent)
			}
		}
	}

	// 补查缺失的账号别名（兼容历史告警未写 account_alias 的记录）。
	for accID, b := range buckets {
		if b.alias == "" {
			var alias string
			if qErr := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(alias,'') FROM accounts WHERE id=?`, accID).Scan(&alias); qErr == nil {
				b.alias = strings.TrimSpace(alias)
			}
		}
	}

	groups := make([]AccountVerificationGroup, 0, len(buckets)+4)
	statusByAccount := make(map[string]string, len(buckets))

	for accID, b := range buckets {
		raceActive := false
		if mode == string(core.ModeLive) {
			raceActive, _ = AccountHasActiveLiveRaceInTx(ctx, s.store.Reader(), accID)
		}
		group := s.buildActiveGroupView(accID, b.alias, b.items, b.notices, b.intents, raceActive, now, cfg)
		groups = append(groups, group)
		statusByAccount[accID] = group.Status
	}

	// 向后兼容地给旧字段 winners 附加只读 verify_status。
	for i := range winners {
		if st, ok := statusByAccount[strings.TrimSpace(winners[i].AccountID)]; ok {
			winners[i].VerifyStatus = st
		}
	}

	// 合并最近 10 分钟内库内持久化的自动核对安心回执（重启不丢）以及内存兜底回执。
	recentDB, err := recentAutoVerifiedGroups(ctx, s.store.Reader(), mode, now, cfg.recentReceiptWindow)
	if err != nil {
		return nil, err
	}
	seenRecent := make(map[string]bool)
	for accID, rec := range recentDB {
		if _, active := buckets[accID]; active {
			continue
		}
		groups = append(groups, rec)
		seenRecent[accID] = true
	}
	activeBucketSet := make(map[string]bool, len(buckets))
	for accID := range buckets {
		activeBucketSet[accID] = true
	}
	mgr.pruneStaleStates(now, activeBucketSet)
	mgr.mu.Lock()
	for accID, st := range mgr.states {
		if _, active := buckets[accID]; active || seenRecent[accID] {
			continue
		}
		if st.recentOutcome != nil && now.Sub(st.recentOutcomeAt) <= cfg.recentReceiptWindow {
			cp := *st.recentOutcome
			groups = append(groups, cp)
		}
	}
	mgr.mu.Unlock()

	slices.SortFunc(groups, func(a, b AccountVerificationGroup) int {
		if c := cmp.Compare(verifyStatusRank(a.Status), verifyStatusRank(b.Status)); c != 0 {
			return c
		}
		return cmp.Compare(a.AccountID, b.AccountID)
	})
	return groups, nil
}

func (s *Service) snapshotAccountGroup(ctx context.Context, accountID string) (AccountVerificationGroup, error) {
	items, _, err := s.ListNodes(ctx, "", "")
	if err != nil {
		return AccountVerificationGroup{}, err
	}
	winners, err := s.unlocatedWinners(ctx, items)
	if err != nil {
		return AccountVerificationGroup{}, err
	}
	groups, err := s.ListCloudVerifications(ctx, items, winners)
	if err != nil {
		return AccountVerificationGroup{}, err
	}
	for _, g := range groups {
		if g.AccountID == accountID {
			return g, nil
		}
	}
	var alias string
	_ = s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(alias,'') FROM accounts WHERE id=?`, accountID).Scan(&alias)
	tsISO := s.nowUTC().Format(time.RFC3339)
	return AccountVerificationGroup{
		AccountID:      accountID,
		AccountAlias:   strings.TrimSpace(alias),
		Status:         VerifyStatusResolvedClear,
		LastVerifiedAt: &tsISO,
		Summary:        "已自动核对：当前无未定位云端实例告警",
	}, nil
}

func (s *Service) buildActiveGroupView(
	accountID, alias string,
	items []UnlocatedWinner,
	notices []winnerNotice,
	intents []pendingPublicCreateIntent,
	raceActive bool,
	now time.Time,
	cfg autoVerifyConfig,
) AccountVerificationGroup {
	noticeIDs := make([]string, 0, len(items))
	for _, it := range items {
		if it.NoticeID != "" {
			noticeIDs = append(noticeIDs, it.NoticeID)
		}
	}
	group := AccountVerificationGroup{
		AccountID:    accountID,
		AccountAlias: alias,
		Status:       VerifyStatusVerifying,
		NoticeCount:  len(items),
		NoticeIDs:    noticeIDs,
		Items:        items,
	}

	// 活跃抢卡在途静默保护（图 1 根治）：即时判定 in_flight，绝不展示恐吓文案。
	if raceActive && isAccountInFlightWindow(notices, intents, now, cfg.inFlightMaxAge) {
		group.Status = VerifyStatusInFlight
		group.Summary = "正在建卡/等待云端回执（自动跟踪中），完成后将自动核对更新"
		nextISO := now.Add(cfg.pollInterval).UTC().Format(time.RFC3339)
		group.NextRetryAt = &nextISO
		return group
	}

	mgr := s.ensureAutoVerify()
	mgr.mu.Lock()
	st := mgr.states[accountID]
	var snap accountAutoVerifyState
	hasState := st != nil
	if st != nil {
		snap = *st
		snap.cleanObservations = slices.Clone(st.cleanObservations)
		snap.discoveredInstances = slices.Clone(st.discoveredInstances)
		if len(st.publicCleanObs) > 0 {
			snap.publicCleanObs = make(map[string][]time.Time, len(st.publicCleanObs))
			for k, v := range st.publicCleanObs {
				snap.publicCleanObs[k] = slices.Clone(v)
			}
		}
	}
	mgr.mu.Unlock()

	done, req := computeCheckProgress(notices, intents, &snap, cfg)
	group.ChecksCompleted = done
	group.ChecksRequired = req

	if hasState {
		switch snap.status {
		case VerifyStatusFoundRunning, VerifyStatusVerifyError, VerifyStatusNeedsAttention, VerifyStatusVerifying:
			group.Status = snap.status
		case VerifyStatusInFlight:
			// 合法 5 分钟内活跃抢卡静默态已在上方提前返回；超窗或抢卡结束统一收敛为 verifying。
			group.Status = VerifyStatusVerifying
		default:
			group.Status = VerifyStatusVerifying
		}
		if !snap.lastVerifiedAt.IsZero() {
			ts := snap.lastVerifiedAt.UTC().Format(time.RFC3339)
			group.LastVerifiedAt = &ts
		}
		if !snap.nextRetryAt.IsZero() && group.Status != VerifyStatusNeedsAttention {
			ts := snap.nextRetryAt.UTC().Format(time.RFC3339)
			group.NextRetryAt = &ts
		}
		group.VerifyError = snap.verifyError
		group.DiscoveredInstances = snap.discoveredInstances
		group.Summary = snap.summary
	}

	if group.Status == VerifyStatusVerifying && group.NextRetryAt == nil {
		nextISO := now.Add(cfg.pollInterval).UTC().Format(time.RFC3339)
		group.NextRetryAt = &nextISO
	}
	if strings.TrimSpace(group.Summary) == "" {
		if raceActive {
			group.Summary = "该账号仍有进行中的抢卡任务，待任务结清后自动核对云端实例"
		} else {
			group.Summary = fmt.Sprintf("后台自动核对中（%d/%d），确认无扣费后将自动消除提示", group.ChecksCompleted, group.ChecksRequired)
		}
	}
	return group
}

func verifyStatusRank(status string) int {
	switch status {
	case VerifyStatusFoundRunning:
		return 0
	case VerifyStatusNeedsAttention:
		return 1
	case VerifyStatusVerifyError:
		return 2
	case VerifyStatusVerifying:
		return 3
	case VerifyStatusInFlight:
		return 4
	case VerifyStatusResolvedAdopted:
		return 5
	case VerifyStatusResolvedStopped:
		return 6
	case VerifyStatusResolvedClear:
		return 7
	default:
		return 8
	}
}

// ---------- 内部事务与安全判定辅助函数 ----------

func (s *Service) resolveAccountNoticesTx(
	ctx context.Context,
	accountID, expectedEmail string,
	noticeIDs []string,
	observedAt, now time.Time,
	reason string,
	baseMeta map[string]any,
	requireNoActiveRace bool,
) (int, error) {
	var resolved int
	err := db.RunWithRetry(ctx, 4, func() error {
		resolved = 0
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		n, err := AutoResolveAccountNoticesInTx(ctx, tx, s.store.Dialect, string(core.ModeLive), accountID, expectedEmail, noticeIDs, observedAt, now, reason, baseMeta, requireNoActiveRace)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		resolved = n
		return nil
	})
	return resolved, err
}

func (s *Service) adoptRemoteAssignmentTx(
	ctx context.Context,
	accountID, accountAlias, expectedEmail string,
	expectedRevision int64,
	rem RemoteAssignment,
	observedAt time.Time,
	actor string,
) (string, error) {
	ep := strings.TrimSpace(rem.ColabEndpoint)
	if !isRealCloudEndpoint(ep) {
		return "", fmt.Errorf("%w: 无效的云端端点标识", ErrInvalidInput)
	}
	gpuType := strings.TrimSpace(rem.GPUType)
	if gpuType != "" && colab.IsCPUAccelerator(gpuType) {
		return "", fmt.Errorf("%w: CPU 会话不支持纳管进显卡池", ErrNodeStateConflict)
	}
	vram := math.Max(0, rem.VRAMTotalGB)
	if _, known := colab.LookupGPUSpec(gpuType); !known && gpuType == "" {
		gpuType = "未知型号"
	}
	rate := rem.CUPerHour
	if rate < 0 {
		rate = 0
	}
	defaultKeepAliveInterval := s.resolveDefaultKeepAliveInterval(ctx)
	itemNow := s.nowUTC()
	itemNowISO := itemNow.Format("2006-01-02T15:04:05Z")
	createdISO := itemNowISO
	var runtimeStart string
	newID := "node-adopt-" + uuid.NewString()[:10]
	start, validStart := parseISOUTC(strings.TrimSpace(rem.CreatedAt))
	if validStart && start.Unix() > 0 && !start.After(itemNow.Add(time.Minute)) {
		if start.After(itemNow) {
			start = itemNow
		}
		runtimeStart = start.UTC().Format(time.RFC3339)
		createdISO = runtimeStart
	} else {
		newID = "node-orphan-" + uuid.NewString()[:10]
	}
	region := RegionLabelFromEndpoint(ep)
	var regionArg any
	if region != "" {
		regionArg = region
	}
	nodeName := fmt.Sprintf("自动纳管 %s（%s）", gpuType, accountAlias)
	estRAMTotal := RoundFloat(colab.UsableRAMForGPU(gpuType), 2)

	var adoptedID string
	err := db.RunWithRetry(ctx, 4, func() error {
		adoptedID = ""
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		accSQL := `SELECT status, email, sync_applied_revision FROM accounts WHERE id = ?`
		if s.store.Dialect == db.DialectPostgres {
			accSQL += ` FOR UPDATE`
		}
		var curStatus, curEmail string
		var curRev int64
		if err := tx.QueryRowContext(ctx, accSQL, accountID).Scan(&curStatus, &curEmail, &curRev); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNodeNotFound
			}
			return err
		}
		if curStatus != "active" || (expectedEmail != "" && !strings.EqualFold(strings.TrimSpace(curEmail), expectedEmail)) {
			return fmt.Errorf("%w: 账号状态或绑定邮箱已变更，请刷新后重试", ErrNodeStateConflict)
		}

		// 红线 1：写事务内必查 AccountHasActiveLiveRaceInTx，严禁在活跃抢卡/显存探测窗抢先纳管。
		raceActive, raceErr := AccountHasActiveLiveRaceInTx(ctx, tx, accountID)
		if raceErr != nil {
			return raceErr
		}
		if raceActive {
			return fmt.Errorf("%w: 该账号当前正处于活跃抢卡或显存探测窗口，禁止抢先纳管新云端实例", ErrNodeStateConflict)
		}

		// 统一活跃态与未确认停机态（stopped + verified_stopped=0）查询谓词：
		// 已在运行态则直接幂等返回；处于未确认停机态则原地复活旧行，绝不插入第二条同端点计费节点导致账号燃速双计。
		var existingID, existingName, existingStatus string
		var existingPresenceRev int64
		qErr := tx.QueryRowContext(ctx, `SELECT id, name, status, colab_presence_revision FROM pool_nodes
			WHERE account_id=? AND TRIM(COALESCE(colab_endpoint,''))=? AND mode='live'
			  AND source_type='colab' AND (status IN ('running','warm','orphan') OR (status='stopped' AND verified_stopped=0))
			ORDER BY CASE WHEN status='stopped' THEN 1 ELSE 0 END, updated_at DESC, id
			LIMIT 1`, accountID, ep).Scan(&existingID, &existingName, &existingStatus, &existingPresenceRev)
		if qErr == nil && existingID != "" && existingStatus != "stopped" {
			adoptedID = existingID
			if err := BindNodeOwner(ctx, tx, accountID, ep, curEmail); err != nil {
				return err
			}
			return tx.Commit()
		}
		if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}

		// 72 小时旧端点复用防污染护栏。
		effRuntimeStart := runtimeStart
		effCreatedISO := createdISO
		effNewID := newID
		if effRuntimeStart != "" {
			polluted, guardErr := hasStoppedEndpointAtOrAfter(ctx, tx, accountID, string(core.ModeLive), ep, start)
			if guardErr != nil {
				return guardErr
			}
			if polluted {
				effRuntimeStart = ""
				effCreatedISO = itemNowISO
				effNewID = "node-orphan-" + uuid.NewString()[:10]
			}
		}
		if stoppedDuring, guardErr := hasStoppedEndpointAtOrAfter(ctx, tx, accountID, string(core.ModeLive), ep, observedAt.Truncate(time.Second)); guardErr != nil {
			return guardErr
		} else if stoppedDuring {
			return fmt.Errorf("%w: 该端点刚刚已确认停机，请刷新后复核", ErrNodeStateConflict)
		}
		if expectedRevision > 0 && curRev != expectedRevision {
			return fmt.Errorf("%w: 账号同步版本已推进，暂缓按旧快照纳管，请刷新后重试", ErrNodeStateConflict)
		}
		if effRuntimeStart != "" {
			if err := RecordRuntimeStart(ctx, tx, accountID, string(core.ModeLive), ep, start); err != nil {
				return err
			}
		}

		// 未确认停机的既有节点经可靠新鲜观察确认仍在云端运行时，按与巡检复活（actions.go）一致的语义原地恢复旧行：
		// 重置本地计费起点 itemNowISO 防重复结算、保留人工保活选择、保留已有实测显存与开卡时间并重算单计燃速。
		if qErr == nil && existingID != "" && existingStatus == "stopped" {
			var revivedID string
			revErr := tx.QueryRowContext(ctx, `UPDATE pool_nodes
				SET status='running', stopped_at='', created_at=?, updated_at=?,
				    last_heartbeat_at=?, keep_alive_enabled=COALESCE(keep_alive_manual, 1),
				    heartbeat_failed_at=NULL, last_keep_alive_error=NULL,
				    colab_presence_revision=colab_presence_revision+1,
				    cli_session_name=COALESCE(NULLIF(?, ''), cli_session_name),
				    runtime_started_at=COALESCE(runtime_started_at, NULLIF(?, '')),
				    vram_total_gb=CASE WHEN vram_total_gb>0 THEN vram_total_gb ELSE ? END,
				    cu_per_hour=CASE WHEN cu_per_hour>0 THEN cu_per_hour ELSE ? END,
				    endpoint_url=CASE WHEN ?<>'' THEN ? ELSE endpoint_url END
				WHERE id=? AND account_id=? AND source_type='colab' AND mode='live'
				  AND TRIM(COALESCE(colab_endpoint,''))=? AND status='stopped'
				  AND verified_stopped=0 AND colab_presence_revision=?
				RETURNING id`,
				itemNowISO, itemNowISO, itemNowISO,
				strings.TrimSpace(rem.CLISessionName), effRuntimeStart,
				vram, rate, rem.EndpointURL, rem.EndpointURL,
				existingID, accountID, ep, existingPresenceRev,
			).Scan(&revivedID)
			if errors.Is(revErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: 待复核节点状态已变化，请刷新后重试", ErrNodeStateConflict)
			}
			if revErr != nil {
				return revErr
			}
			adoptedID = revivedID
			if err := BindNodeOwner(ctx, tx, accountID, ep, curEmail); err != nil {
				return err
			}
			if err := RecalculateAccountBurnRateInTx(ctx, tx, accountID, string(core.ModeLive), itemNowISO); err != nil {
				return err
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.node_revived", adoptedID, "ok",
				fmt.Sprintf("云端核对确认待复核节点「%s」（%s）仍在运行，已原地复活并恢复自动保活", existingName, ep),
				map[string]any{"account_id": accountID, "colab_endpoint": ep, "gpu_type": gpuType, "mode": "live", "revived_from": "unverified_stopped"}, itemNowISO); err != nil {
				return err
			}
			return tx.Commit()
		}

		insertRes, execErr := tx.ExecContext(ctx, `INSERT INTO pool_nodes (
				id, name, note, source_type, account_id, gpu_type,
				vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
				ram_total_gb, ram_avail_gb, ram_observed,
				gpu_util_percent, cu_per_hour, status, endpoint_url, colab_endpoint, cli_session_name,
				keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, allocated_region,
				mode, verified_stopped, last_heartbeat_at, created_at, updated_at, runtime_started_at
			) SELECT ?, ?, '', 'colab', ?, ?, ?, 0.0, 195.0, 0.0, ?, 0.0, FALSE, 0.0, ?, 'running', ?, ?, ?, 1, ?, ?, ?, 'live', 0, ?, ?, ?, NULLIF(?, '')
			  FROM accounts WHERE id=? AND status='active' AND NOT EXISTS (
				SELECT 1 FROM pool_nodes WHERE account_id=? AND TRIM(COALESCE(colab_endpoint,''))=? AND mode='live'
				  AND source_type='colab' AND (status IN ('running','warm','orphan') OR (status='stopped' AND verified_stopped=0))
			  )`,
			effNewID, nodeName, accountID, gpuType, vram, estRAMTotal, rate, rem.EndpointURL, ep, strings.TrimSpace(rem.CLISessionName),
			defaultKeepAliveInterval, itemNowISO, regionArg, itemNowISO, effCreatedISO, itemNowISO, effRuntimeStart,
			accountID, accountID, ep)
		if execErr != nil {
			return execErr
		}
		aff, affErr := insertRes.RowsAffected()
		if affErr != nil {
			return affErr
		}
		if aff == 0 {
			var fallbackStatus string
			if err := tx.QueryRowContext(ctx, `SELECT id, status FROM pool_nodes
				WHERE account_id=? AND TRIM(COALESCE(colab_endpoint,''))=? AND mode='live'
				  AND source_type='colab' AND (status IN ('running','warm','orphan') OR (status='stopped' AND verified_stopped=0))
				ORDER BY CASE WHEN status='stopped' THEN 1 ELSE 0 END, updated_at DESC, id LIMIT 1`, accountID, ep).Scan(&adoptedID, &fallbackStatus); err != nil || fallbackStatus == "stopped" {
				return fmt.Errorf("%w: 纳管期间节点状态已变化，请刷新后重试", ErrNodeStateConflict)
			}
			return tx.Commit()
		}
		adoptedID = effNewID
		if err := BindNodeOwner(ctx, tx, accountID, ep, curEmail); err != nil {
			return err
		}
		if err := RecalculateAccountBurnRateInTx(ctx, tx, accountID, string(core.ModeLive), itemNowISO); err != nil {
			return err
		}
		if err := writeAuditInTx(ctx, tx, actor, "pool.node_adopted", adoptedID, "ok",
			fmt.Sprintf("已将云端核对发现的实例「%s」（%s）纳管进显卡池", nodeName, ep),
			map[string]any{"account_id": accountID, "colab_endpoint": ep, "gpu_type": gpuType, "mode": "live"}, itemNowISO); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return "", err
	}
	return adoptedID, nil
}

// canAutoStopUnmanagedEndpoint 核查业务卡防误杀红线：
// 结合 colab_public_runtime_links 双向端点映射，拦截在池活跃卡、人工独占锁卡（lock_holder）、胜卡、活跃部署与活跃训练。
func (s *Service) canAutoStopUnmanagedEndpoint(ctx context.Context, accountID, endpoint string) (bool, error) {
	ep := strings.TrimSpace(endpoint)
	if accountID == "" || ep == "" {
		return false, nil
	}
	var blocked bool
	err := s.store.Reader().QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pool_nodes n
			WHERE n.account_id = ?
			  AND n.source_type = 'colab'
			  AND n.mode = 'live'
			  AND (
				  TRIM(COALESCE(n.colab_endpoint, '')) = ?
				  OR LOWER(TRIM(COALESCE(n.colab_endpoint, ''))) = LOWER(?)
				  OR EXISTS (
					  SELECT 1 FROM colab_public_runtime_links l
					  WHERE l.account_id = n.account_id
					    AND (
							(TRIM(l.endpoint) = TRIM(COALESCE(n.colab_endpoint, '')) AND LOWER(TRIM(l.runtime_id)) = LOWER(?))
							OR
							(LOWER(TRIM(l.runtime_id)) = LOWER(TRIM(COALESCE(n.colab_endpoint, ''))) AND TRIM(l.endpoint) = ?)
						)
				  )
			  )
			  AND (
				  n.status IN ('running', 'warm', 'orphan')
				  OR TRIM(COALESCE(n.lock_holder, '')) <> ''
				  OR EXISTS(SELECT 1 FROM racer_tasks t WHERE t.winner_node_id = n.id AND n.status <> 'stopped')
				  OR EXISTS(SELECT 1 FROM recipe_deployments d WHERE d.node_id = n.id AND d.status NOT IN ('stopped', 'failed'))
				  OR EXISTS(SELECT 1 FROM training_jobs j WHERE j.node_id = n.id AND j.status IN ('preparing', 'training', 'saving') AND COALESCE(j.finished_at, '') = '')
			  )
		)`, accountID, ep, ep, ep, ep).Scan(&blocked)
	if err != nil {
		return false, err
	}
	return !blocked, nil
}

type pendingStoppedNodeSnapshot struct {
	ID               string
	PresenceRevision int64
}

// endpointMatchesPoolNodeSQL 统一匹配同账号下与给定云端端点（或经公开运行时双向映射）对应的实机云卡记录。
const endpointMatchesPoolNodeSQL = `(
	TRIM(COALESCE(n.colab_endpoint, '')) = ?
	OR LOWER(TRIM(COALESCE(n.colab_endpoint, ''))) = LOWER(?)
	OR EXISTS (
		SELECT 1 FROM colab_public_runtime_links l
		WHERE l.account_id = n.account_id
		  AND (
			  (TRIM(l.endpoint) = TRIM(COALESCE(n.colab_endpoint, '')) AND LOWER(TRIM(l.runtime_id)) = LOWER(?))
			  OR
			  (LOWER(TRIM(l.runtime_id)) = LOWER(TRIM(COALESCE(n.colab_endpoint, ''))) AND TRIM(l.endpoint) = ?)
		  )
	)
)`

// snapshotPendingStoppedNodesForEndpoint 在发起云端双查释放前冻结同账号同端点下尚未确认停机的旧行及其存在性修订号，
// 防止停机在途期间被并发复活或新实例替换后发生误确认（#47）。
func (s *Service) snapshotPendingStoppedNodesForEndpoint(ctx context.Context, accountID, endpoint string) ([]pendingStoppedNodeSnapshot, error) {
	ep := strings.TrimSpace(endpoint)
	if accountID == "" || ep == "" {
		return nil, nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT n.id, n.colab_presence_revision
		FROM pool_nodes n
		WHERE n.account_id = ?
		  AND n.source_type = 'colab'
		  AND n.mode = 'live'
		  AND n.status = 'stopped'
		  AND n.verified_stopped = 0
		  AND `+endpointMatchesPoolNodeSQL+`
		ORDER BY n.id ASC`, accountID, ep, ep, ep, ep)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var snaps []pendingStoppedNodeSnapshot
	for rows.Next() {
		var snap pendingStoppedNodeSnapshot
		if scanErr := rows.Scan(&snap.ID, &snap.PresenceRevision); scanErr != nil {
			return nil, scanErr
		}
		snaps = append(snaps, snap)
	}
	return snaps, rows.Err()
}

// confirmVerifiedCloudEndpointStopTx 统一自动精准败方停机与手动一键停机的双查成功回执落库流程（#47）：
// 1）先锁账号核对状态与登记邮箱一致，防停机期间账号换绑或停用；
// 2）拦截停机期间该端点已复活或存在业务占用的活跃行，绝不盲确认覆盖；
// 3）按停机前冻结的存在性修订号，仅将同端点未确认停机历史行原地升级为 verified_stopped=1 并清理风险字段（保留原有结算历史，零重复补扣）；
// 4）同事务推进账号同步修订、重算燃速（燃速即时收敛归零）并写入可供 hasStoppedEndpointAtOrAfter 认可的停机证据。
func (s *Service) confirmVerifiedCloudEndpointStopTx(
	ctx context.Context,
	accountID, endpoint, expectedEmail, actor, autoAction, summaryMsg string,
	pendingSnaps []pendingStoppedNodeSnapshot,
	now time.Time,
) ([]string, error) {
	accountID = strings.TrimSpace(accountID)
	ep := strings.TrimSpace(endpoint)
	expectedEmail = strings.TrimSpace(expectedEmail)
	nowISO := now.UTC().Format("2006-01-02T15:04:05Z")

	var upgradedIDs []string
	err := db.RunWithRetry(ctx, 4, func() error {
		upgradedIDs = nil
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		if err := lockSettlementAccount(ctx, tx, s.store.Dialect, accountID); err != nil {
			return err
		}
		var curStatus, curEmail string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(status,''), COALESCE(email,'') FROM accounts WHERE id=?`, accountID).Scan(&curStatus, &curEmail); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNodeNotFound
			}
			return err
		}
		if curStatus != "active" || (expectedEmail != "" && !strings.EqualFold(strings.TrimSpace(curEmail), expectedEmail)) {
			return fmt.Errorf("%w: 停机期间账号状态或绑定邮箱已变更，已保留未决证据请重新核对", ErrNodeStateConflict)
		}

		// 核查停机期间是否发生节点复活、新实例纳管或业务占用。
		var hasActiveConflict bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pool_nodes n
			WHERE n.account_id = ?
			  AND n.source_type = 'colab'
			  AND n.mode = 'live'
			  AND `+endpointMatchesPoolNodeSQL+`
			  AND (
				  n.status IN ('running', 'warm', 'orphan')
				  OR TRIM(COALESCE(n.lock_holder, '')) <> ''
				  OR EXISTS(SELECT 1 FROM racer_tasks t WHERE t.winner_node_id = n.id AND n.status <> 'stopped')
				  OR EXISTS(SELECT 1 FROM recipe_deployments d WHERE d.node_id = n.id AND d.status NOT IN ('stopped', 'failed'))
				  OR EXISTS(SELECT 1 FROM training_jobs j WHERE j.node_id = n.id AND j.status IN ('preparing', 'training', 'saving') AND COALESCE(j.finished_at, '') = '')
			  )
		)`, accountID, ep, ep, ep, ep).Scan(&hasActiveConflict); err != nil {
			return err
		}
		if hasActiveConflict {
			return fmt.Errorf("%w: 停机期间该端点已恢复运行或存在活跃占用，已拒绝假收敛并转入复核", ErrNodeStateConflict)
		}

		// 核对事务内当前同端点所有未确认停机行，确保与停机前冻结快照完全吻合，防并发冒出新代际停机行被误确认。
		snapByID := make(map[string]int64, len(pendingSnaps))
		for _, snap := range pendingSnaps {
			snapByID[snap.ID] = snap.PresenceRevision
		}
		curRows, err := tx.QueryContext(ctx, `SELECT n.id, n.colab_presence_revision
			FROM pool_nodes n
			WHERE n.account_id = ?
			  AND n.source_type = 'colab'
			  AND n.mode = 'live'
			  AND n.status = 'stopped'
			  AND n.verified_stopped = 0
			  AND `+endpointMatchesPoolNodeSQL+`
			ORDER BY n.id ASC`, accountID, ep, ep, ep, ep)
		if err != nil {
			return err
		}
		var livePending []pendingStoppedNodeSnapshot
		for curRows.Next() {
			var cur pendingStoppedNodeSnapshot
			if scanErr := curRows.Scan(&cur.ID, &cur.PresenceRevision); scanErr != nil {
				_ = curRows.Close()
				return scanErr
			}
			livePending = append(livePending, cur)
		}
		if err := curRows.Err(); err != nil {
			_ = curRows.Close()
			return err
		}
		_ = curRows.Close()

		for _, cur := range livePending {
			wantRev, ok := snapByID[cur.ID]
			if !ok || cur.PresenceRevision != wantRev {
				return fmt.Errorf("%w: 停机期间待复核节点身份或修订已变化，已保留现场并触发复核", ErrNodeStateConflict)
			}
		}

		// 对冻结快照中每条仍处于未确认停机态的旧行执行原地确认升级（不重复结算）。
		for _, snap := range pendingSnaps {
			var curStatus string
			var curVerified int
			var curRev int64
			qErr := tx.QueryRowContext(ctx, `SELECT status, verified_stopped, colab_presence_revision
				FROM pool_nodes
				WHERE id = ? AND account_id = ? AND source_type = 'colab' AND mode = 'live'`,
				snap.ID, accountID).Scan(&curStatus, &curVerified, &curRev)
			if errors.Is(qErr, sql.ErrNoRows) {
				// 已被并发清理，幂等跳过。
				continue
			}
			if qErr != nil {
				return qErr
			}
			if curStatus == "stopped" && curVerified == 1 {
				// 已被并发二次确认，幂等跳过且不重复结算。
				continue
			}
			if curStatus != "stopped" || curRev != snap.PresenceRevision {
				return fmt.Errorf("%w: 停机期间待复核节点状态或修订已变更，已拒绝覆盖并触发复核", ErrNodeStateConflict)
			}

			var nodeName, stoppedAtISO, nodeEp string
			upErr := tx.QueryRowContext(ctx, `UPDATE pool_nodes
				SET verified_stopped = 1,
				    stopped_at = COALESCE(NULLIF(stopped_at, ''), ?),
				    lock_holder = NULL, locked_at = NULL,
				    proxy_token_encrypted = '', jupyter_kernel_id = NULL,
				    gpu_temperature_c = NULL, heartbeat_failed_at = NULL, last_keep_alive_error = NULL,
				    updated_at = ?
				WHERE id = ? AND account_id = ? AND source_type = 'colab' AND mode = 'live'
				  AND status = 'stopped' AND verified_stopped = 0
				  AND colab_presence_revision = ?
				RETURNING name, COALESCE(NULLIF(stopped_at, ''), updated_at), TRIM(COALESCE(colab_endpoint, ''))`,
				nowISO, nowISO, snap.ID, accountID, snap.PresenceRevision,
			).Scan(&nodeName, &stoppedAtISO, &nodeEp)
			if errors.Is(upErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: 待复核节点在更新确认态时发生并发冲突", ErrNodeStateConflict)
			}
			if upErr != nil {
				return upErr
			}
			if strings.TrimSpace(stoppedAtISO) == "" {
				stoppedAtISO = nowISO
			}
			if strings.TrimSpace(nodeEp) == "" {
				nodeEp = ep
			}
			nodeMeta := map[string]any{
				"settled_cu":           0.0,
				"already_synced_cu":    0.0,
				"dedup_skipped":        false,
				"verified_stopped":     true,
				"recheck_upgrade":      true,
				"cascaded_deployments": 0,
				"mode":                 string(core.ModeLive),
				"stopped_at":           stoppedAtISO,
				"account_id":           accountID,
				"colab_endpoint":       nodeEp,
				"auto_action":          autoAction,
			}
			detail := fmt.Sprintf("云端核对停机完成未核实停机节点「%s」的停费二次复核确认（无重复结算）", nodeName)
			if err := writeAuditInTx(ctx, tx, actor, "pool.node_stopped", snap.ID, "ok", detail, nodeMeta, nowISO); err != nil {
				return err
			}
			upgradedIDs = append(upgradedIDs, snap.ID)
		}

		if _, _, err := advanceAccountSyncRevisionInTx(ctx, tx, accountID); err != nil {
			return err
		}
		if err := RecalculateAccountBurnRateInTx(ctx, tx, accountID, string(core.ModeLive), nowISO); err != nil {
			return err
		}
		stopAuditMeta := map[string]any{
			"account_id":       accountID,
			"endpoint":         ep,
			"colab_endpoint":   ep,
			"mode":             string(core.ModeLive),
			"stopped_at":       nowISO,
			"verified_stopped": true,
			"auto_action":      autoAction,
		}
		if len(upgradedIDs) > 0 {
			stopAuditMeta["upgraded_node_ids"] = upgradedIDs
		}
		if err := writeAuditInTx(ctx, tx, actor, "pool.cloud_verify_stopped", ep, "ok", summaryMsg, stopAuditMeta, nowISO); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}
	return upgradedIDs, nil
}

func (s *Service) advanceRevisionAndRecalcBurn(ctx context.Context, accountID string, now time.Time) error {
	nowISO := now.UTC().Format("2006-01-02T15:04:05Z")
	return db.RunWithRetry(ctx, 4, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, _, err := advanceAccountSyncRevisionInTx(ctx, tx, accountID); err != nil {
			return err
		}
		if err := RecalculateAccountBurnRateInTx(ctx, tx, accountID, string(core.ModeLive), nowISO); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (s *Service) loadActivePoolMap(ctx context.Context, accountID string) (byEndpoint map[string]bool, bySession map[string]string, pendingStopByEP map[string]bool, err error) {
	byEndpoint = make(map[string]bool)
	bySession = make(map[string]string)
	pendingStopByEP = make(map[string]bool)
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT TRIM(COALESCE(colab_endpoint,'')), TRIM(COALESCE(cli_session_name,'')), status
		FROM pool_nodes
		WHERE account_id = ? AND source_type = 'colab' AND mode = 'live'
		  AND (status IN ('running','warm','orphan') OR (status = 'stopped' AND verified_stopped = 0))`, accountID)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ep, sess, status string
		if scanErr := rows.Scan(&ep, &sess, &status); scanErr != nil {
			return nil, nil, nil, scanErr
		}
		if status == "stopped" {
			if ep != "" {
				pendingStopByEP[ep] = true
			}
			continue
		}
		if ep != "" {
			byEndpoint[ep] = true
		}
		if sess != "" && ep != "" {
			bySession[sess] = ep
		}
	}
	return byEndpoint, bySession, pendingStopByEP, rows.Err()
}

// DuplicateEndpointAuditItem 描述旧数据库中同一账号、同一云端端点同时存在多条计费占用行的保守审计结果。
type DuplicateEndpointAuditItem struct {
	AccountID           string
	ColabEndpoint       string
	ActiveNodeIDs       []string
	UnverifiedStopIDs   []string
	CurrentBurnRateSum  float64
	ExpectedSingleRate  float64
	CanConservativelyFix bool
}

// AuditDuplicateActiveEndpoints 只读巡检旧数据库中是否存在同账号同端点的重复计费占用行
// （涵盖 running/warm/orphan 与 stopped+verified_stopped=0 并发重叠），绝不执行云端释放或账本退款修改。
func (s *Service) AuditDuplicateActiveEndpoints(ctx context.Context) ([]DuplicateEndpointAuditItem, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id, COALESCE(account_id,''), TRIM(COALESCE(colab_endpoint,'')), status, cu_per_hour
		FROM pool_nodes
		WHERE source_type = 'colab' AND mode = 'live'
		  AND TRIM(COALESCE(account_id,'')) <> '' AND TRIM(COALESCE(colab_endpoint,'')) <> ''
		  AND (status IN ('running','warm','orphan') OR (status = 'stopped' AND verified_stopped = 0))
		ORDER BY account_id, colab_endpoint, CASE WHEN status='stopped' THEN 1 ELSE 0 END, updated_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type groupKey struct {
		accountID string
		endpoint  string
	}
	groups := make(map[groupKey]*DuplicateEndpointAuditItem)
	order := make([]groupKey, 0)
	for rows.Next() {
		var id, accID, ep, status string
		var rate float64
		if scanErr := rows.Scan(&id, &accID, &ep, &status, &rate); scanErr != nil {
			return nil, scanErr
		}
		k := groupKey{accountID: accID, endpoint: ep}
		g := groups[k]
		if g == nil {
			g = &DuplicateEndpointAuditItem{AccountID: accID, ColabEndpoint: ep}
			groups[k] = g
			order = append(order, k)
		}
		if status == "stopped" {
			g.UnverifiedStopIDs = append(g.UnverifiedStopIDs, id)
		} else {
			g.ActiveNodeIDs = append(g.ActiveNodeIDs, id)
			if rate > g.ExpectedSingleRate {
				g.ExpectedSingleRate = rate
			}
		}
		g.CurrentBurnRateSum = RoundFloat(g.CurrentBurnRateSum+math.Max(0, rate), 4)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]DuplicateEndpointAuditItem, 0)
	for _, k := range order {
		g := groups[k]
		if len(g.ActiveNodeIDs)+len(g.UnverifiedStopIDs) < 2 {
			continue
		}
		g.CanConservativelyFix = len(g.ActiveNodeIDs) >= 1 && len(g.UnverifiedStopIDs) >= 1
		out = append(out, *g)
	}
	return out, nil
}

// RepairDuplicateUnverifiedStoppedRows 对旧库中已产生「同账号同端点既有活跃运行行，又残留未确认停机旧行」的重复记录执行保守收敛：
// 仅在同账号同端点已明确存在 running/warm/orphan 活跃行时，将冗余的旧 stopped+verified_stopped=0 行标记为已归档（verified_stopped=1）
// 并重算账号燃速与记录审计；严禁直接释放云端实例、严禁删除历史记录或凭本地状态推断供应商退款。
func (s *Service) RepairDuplicateUnverifiedStoppedRows(ctx context.Context, actor string) (int, error) {
	items, err := s.AuditDuplicateActiveEndpoints(ctx)
	if err != nil {
		return 0, err
	}
	if actor == "" {
		actor = "system_repair"
	}
	repaired := 0
	nowISO := s.nowISO()
	for _, item := range items {
		if !item.CanConservativelyFix {
			continue
		}
		err := db.RunWithRetry(ctx, 4, func() error {
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()
			if err := lockSettlementAccount(ctx, tx, s.store.Dialect, item.AccountID); err != nil {
				return err
			}
			var hasActive bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM pool_nodes
				WHERE account_id=? AND TRIM(COALESCE(colab_endpoint,''))=? AND mode='live'
				  AND source_type='colab' AND status IN ('running','warm','orphan')
			)`, item.AccountID, item.ColabEndpoint).Scan(&hasActive); err != nil {
				return err
			}
			if !hasActive {
				return tx.Commit()
			}
			res, execErr := tx.ExecContext(ctx, `UPDATE pool_nodes
				SET verified_stopped = 1, updated_at = ?
				WHERE account_id=? AND TRIM(COALESCE(colab_endpoint,''))=? AND mode='live'
				  AND source_type='colab' AND status = 'stopped' AND verified_stopped = 0`,
				nowISO, item.AccountID, item.ColabEndpoint)
			if execErr != nil {
				return execErr
			}
			aff, _ := res.RowsAffected()
			if aff == 0 {
				return tx.Commit()
			}
			if err := RecalculateAccountBurnRateInTx(ctx, tx, item.AccountID, string(core.ModeLive), nowISO); err != nil {
				return err
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.duplicate_endpoint_reconciled", item.ColabEndpoint, "ok",
				fmt.Sprintf("已保守收敛端点 %s 的 %d 条历史重复未确认停机记录（保留原记录，未触碰云端实例与历史账本）", item.ColabEndpoint, aff),
				map[string]any{
					"account_id":          item.AccountID,
					"colab_endpoint":      item.ColabEndpoint,
					"active_node_ids":     item.ActiveNodeIDs,
					"reconciled_stop_ids": item.UnverifiedStopIDs,
					"reconciled_count":    aff,
				}, nowISO); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			repaired += int(aff)
			return nil
		})
		if err != nil {
			return repaired, err
		}
	}
	return repaired, nil
}

func (s *Service) findPooledEndpointForPublicIntent(ctx context.Context, accountID, runtimeID string, activePoolByEP map[string]bool) (string, bool) {
	if activePoolByEP[runtimeID] {
		return runtimeID, true
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT TRIM(endpoint) FROM colab_public_runtime_links
		WHERE account_id = ? AND runtime_id = ? AND released = 0`, accountID, runtimeID)
	if err != nil {
		return "", false
	}
	defer rows.Close()
	for rows.Next() {
		var ep string
		if rows.Scan(&ep) == nil && ep != "" && activePoolByEP[ep] {
			return ep, true
		}
	}
	return "", false
}

func (s *Service) completePublicIntentAdopted(ctx context.Context, pubVerifier PublicIntentVerifier, accountID, accountAlias, endpoint, runtimeID string, now time.Time) error {
	if pubVerifier != nil {
		if err := pubVerifier.PersistPublicRuntimeMapping(ctx, accountID, endpoint, runtimeID); err != nil {
			return err
		}
	} else {
		if err := db.RunWithRetry(ctx, 3, func() error {
			_, err := s.store.SQL.ExecContext(ctx, `UPDATE colab_public_runtime_links SET pending_create=0, updated_at=? WHERE account_id=? AND runtime_id=? AND pending_create=1`,
				now.UTC().Format(time.RFC3339Nano), accountID, runtimeID)
			return err
		}); err != nil {
			return err
		}
	}
	return s.recordPublicIntentVerifiedAudit(ctx, accountID, accountAlias, runtimeID, endpoint, VerifyStatusResolvedAdopted, "persist_public_intent",
		fmt.Sprintf("已自动核对：公开创建意向 %s 已定位对应在池实例并清零待创建标记", runtimeID), now)
}

func (s *Service) recordPublicIntentVerifiedAudit(ctx context.Context, accountID, accountAlias, runtimeID, endpoint, outcome, autoAction, summary string, now time.Time) error {
	meta := map[string]any{
		"mode":              string(core.ModeLive),
		"account_id":        accountID,
		"account_alias":     accountAlias,
		"notice_id":         "pci-" + runtimeID,
		"runtime_id":        runtimeID,
		"verify_outcome":    outcome,
		"auto_action":       autoAction,
		"verified_at":       now.UTC().Format(time.RFC3339),
		"summary":           summary,
		"resolved_endpoint": endpoint,
	}
	return db.RunWithRetry(ctx, 3, func() error {
		return writeAuditInTx(ctx, s.store.SQL, AutoVerifyActor, "pool.public_create_intent_verified", runtimeID, "ok", summary, meta, now.UTC().Format(time.RFC3339Nano))
	})
}

// ---------- 纯函数归类、时间窗与文案辅助 ----------

func isAccountInFlightWindow(notices []winnerNotice, intents []pendingPublicCreateIntent, now time.Time, maxAge time.Duration) bool {
	if len(notices) == 0 && len(intents) == 0 {
		return false
	}
	hasEligible := false
	for _, intent := range intents {
		ts, ok := parseNoticeTimestamp(intent.UpdatedAt)
		if !ok || now.Sub(ts) > maxAge {
			return false
		}
		hasEligible = true
	}
	for _, n := range notices {
		ts, ok := parseNoticeTimestamp(n.CreatedAt)
		if !ok || now.Sub(ts) > maxAge {
			return false
		}
		hasEligible = true
	}
	return hasEligible
}

func parseNoticeTimestamp(raw string) (time.Time, bool) {
	if ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err == nil {
		return ts.UTC(), true
	}
	return core.ParseUTCTimestamp(raw)
}

func appendSpacedObservation(obs []time.Time, at time.Time, minInterval time.Duration) []time.Time {
	at = at.UTC()
	if len(obs) == 0 {
		return []time.Time{at}
	}
	last := obs[len(obs)-1]
	if at.Sub(last) < minInterval {
		return obs
	}
	obs = append(obs, at)
	if len(obs) > 8 {
		obs = obs[len(obs)-8:]
	}
	return obs
}

func countSpacedObservationsAfter(obs []time.Time, rawCreatedAt string, createdAt time.Time, minInterval time.Duration) int {
	count := 0
	var lastAccepted time.Time
	for _, at := range obs {
		if !noticeBeforeCutoff(rawCreatedAt, createdAt, at) {
			continue
		}
		if count == 0 || at.Sub(lastAccepted) >= minInterval {
			count++
			lastAccepted = at
		}
	}
	return count
}

func pruneObservationsOlderThanNotices(obs []time.Time, notices []winnerNotice) []time.Time {
	if len(obs) == 0 || len(notices) == 0 {
		return nil
	}
	var earliest time.Time
	for _, n := range notices {
		if ts, ok := parseNoticeTimestamp(n.CreatedAt); ok {
			if earliest.IsZero() || ts.Before(earliest) {
				earliest = ts
			}
		}
	}
	if earliest.IsZero() {
		return nil
	}
	kept := make([]time.Time, 0, len(obs))
	for _, at := range obs {
		if at.After(earliest) {
			kept = append(kept, at)
		}
	}
	return kept
}

func computeCheckProgress(notices []winnerNotice, intents []pendingPublicCreateIntent, st *accountAutoVerifyState, cfg autoVerifyConfig) (done, required int) {
	hasLabel := slices.ContainsFunc(notices, func(n winnerNotice) bool { return n.isLabelNotice() })
	if hasLabel {
		required = cfg.labelRequiredChecks
		if st != nil && len(st.cleanObservations) > 0 {
			minDone := required
			for _, n := range notices {
				if !n.isLabelNotice() {
					continue
				}
				if ts, ok := parseNoticeTimestamp(n.CreatedAt); ok {
					c := countSpacedObservationsAfter(st.cleanObservations, n.CreatedAt, ts, cfg.labelCheckInterval)
					if c < minDone {
						minDone = c
					}
				} else {
					minDone = 0
				}
			}
			done = minDone
		}
		return min(done, required), required
	}
	if len(intents) > 0 {
		required = cfg.publicRequiredChecks
		if st != nil && len(st.publicCleanObs) > 0 {
			minDone := required
			for _, intent := range intents {
				if ts, ok := parseNoticeTimestamp(intent.UpdatedAt); ok {
					c := countSpacedObservationsAfter(st.publicCleanObs[intent.RuntimeID], intent.UpdatedAt, ts, cfg.publicCheckInterval)
					if c < minDone {
						minDone = c
					}
				} else {
					minDone = 0
				}
			}
			done = minDone
		}
		return min(done, required), required
	}
	return 0, 1
}

func computeNextVerifyTime(now time.Time, notices []winnerNotice, intents []pendingPublicCreateIntent, st *accountAutoVerifyState, cfg autoVerifyConfig) time.Time {
	var earliest time.Time
	consider := func(t time.Time) {
		if t.Before(now.Add(cfg.pollInterval)) {
			t = now.Add(cfg.pollInterval)
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	for _, n := range notices {
		ts, ok := parseNoticeTimestamp(n.CreatedAt)
		if !ok {
			consider(now.Add(cfg.pollInterval))
			continue
		}
		if n.isLabelNotice() {
			nextObs := now.Add(cfg.labelCheckInterval)
			if st != nil && len(st.cleanObservations) > 0 {
				nextObs = st.cleanObservations[len(st.cleanObservations)-1].Add(cfg.labelCheckInterval)
			}
			graceReady := ts.Add(cfg.labelGrace)
			if st != nil && countSpacedObservationsAfter(st.cleanObservations, n.CreatedAt, ts, cfg.labelCheckInterval) >= cfg.labelRequiredChecks && graceReady.After(now) {
				consider(graceReady)
			} else {
				consider(nextObs)
			}
		} else {
			graceReady := ts.Add(cfg.realEndpointGrace)
			if graceReady.After(now) {
				consider(graceReady)
			} else {
				consider(now.Add(cfg.pollInterval))
			}
		}
	}
	for _, intent := range intents {
		ts, ok := parseNoticeTimestamp(intent.UpdatedAt)
		if !ok {
			consider(now.Add(cfg.publicCheckInterval))
			continue
		}
		nextObs := now.Add(cfg.publicCheckInterval)
		if st != nil {
			if obs := st.publicCleanObs[intent.RuntimeID]; len(obs) > 0 {
				nextObs = obs[len(obs)-1].Add(cfg.publicCheckInterval)
			}
		}
		graceReady := ts.Add(cfg.publicIntentGrace)
		if st != nil && countSpacedObservationsAfter(st.publicCleanObs[intent.RuntimeID], intent.UpdatedAt, ts, cfg.publicCheckInterval) >= cfg.publicRequiredChecks && graceReady.After(now) {
			consider(graceReady)
		} else {
			consider(nextObs)
		}
	}
	if earliest.IsZero() {
		return now.Add(cfg.pollInterval)
	}
	return earliest
}

func noticeSessionName(n winnerNotice) string {
	if s := strings.TrimSpace(n.CLISessionName); s != "" {
		return s
	}
	if s := strings.TrimSpace(n.SessionName); s != "" {
		return s
	}
	if strings.HasPrefix(n.Endpoint, "CLI 会话 ") {
		return strings.TrimSpace(strings.TrimPrefix(n.Endpoint, "CLI 会话 "))
	}
	if strings.HasPrefix(n.ClaimLabel, "CLI 会话 ") {
		return strings.TrimSpace(strings.TrimPrefix(n.ClaimLabel, "CLI 会话 "))
	}
	return ""
}

func isLoserNotice(n winnerNotice) bool {
	switch strings.TrimSpace(n.SourceType) {
	case "post_winner_recheck", "restart_peer_recheck", "restart_stop_recheck":
		return true
	}
	switch strings.TrimSpace(n.Phase) {
	case "post_winner_recheck", "restart_peer_recheck", "restart_stop_recheck", "unconfirmed_release_checkpoint_failed":
		return true
	}
	switch strings.TrimSpace(n.AutoVerifyHint) {
	case "release_failed", "post_cancel_grace":
		return true
	}
	return false
}

func isWinnerRegistrationNotice(n winnerNotice) bool {
	if n.isLabelNotice() {
		return false
	}
	if isLoserNotice(n) {
		return false
	}
	if strings.TrimSpace(n.SourceType) == "force_delete" || strings.TrimSpace(n.Phase) == "pool_force_delete" {
		return false
	}
	return true
}

func matchWinnerAdoptionNotices(notices []winnerNotice, endpoint string) []string {
	var ids []string
	for _, n := range notices {
		if isWinnerRegistrationNotice(n) && strings.TrimSpace(n.Endpoint) == endpoint {
			ids = append(ids, n.NoticeID)
		}
	}
	return ids
}

func matchExactLoserNotices(notices []winnerNotice, endpoint, sessionName string) []string {
	var ids []string
	for _, n := range notices {
		if !isLoserNotice(n) {
			continue
		}
		if !n.isLabelNotice() && strings.TrimSpace(n.Endpoint) == endpoint {
			ids = append(ids, n.NoticeID)
			continue
		}
		if sessionName != "" && noticeSessionName(n) == sessionName {
			ids = append(ids, n.NoticeID)
		}
	}
	return ids
}

func toDiscoveredCloudInstance(rem RemoteAssignment) DiscoveredCloudInstance {
	ep := strings.TrimSpace(rem.ColabEndpoint)
	gpu := strings.TrimSpace(rem.GPUType)
	if gpu == "" {
		gpu = "未知型号"
	}
	return DiscoveredCloudInstance{
		Endpoint:       ep,
		GPUType:        gpu,
		VRAMTotalGB:    math.Max(0, rem.VRAMTotalGB),
		CUPerHour:      math.Max(0, rem.CUPerHour),
		Region:         RegionLabelFromEndpoint(ep),
		CLISessionName: strings.TrimSpace(rem.CLISessionName),
	}
}

func formatInstanceSpecLabel(rem RemoteAssignment) string {
	gpu := strings.TrimSpace(rem.GPUType)
	if gpu == "" {
		gpu = "云端显卡"
	}
	if rem.VRAMTotalGB > 0 {
		return fmt.Sprintf("%s %.0fGB", gpu, rem.VRAMTotalGB)
	}
	return gpu
}

func formatAdoptedSummary(rem RemoteAssignment) string {
	return fmt.Sprintf("已自动定位 %s 并纳管进显卡池", formatInstanceSpecLabel(rem))
}

func formatFoundRunningSummary(instances []DiscoveredCloudInstance) string {
	if len(instances) == 1 {
		inst := instances[0]
		if inst.CUPerHour > 0 {
			return fmt.Sprintf("已自动定位到 1 台未入池云端实例（%s · %.2f 计算单元/时），请选择停机止费或纳管进显卡池", inst.GPUType, inst.CUPerHour)
		}
		return fmt.Sprintf("已自动定位到 1 台未入池云端实例（%s），请选择停机止费或纳管进显卡池", inst.GPUType)
	}
	return fmt.Sprintf("已自动定位到 %d 台未入池云端运行中实例，请选择停机止费或纳管进显卡池", len(instances))
}

// suppressUnusedAutoVerifyLog 预留日志导入用于未来扩展。
var _ = log.Printf
