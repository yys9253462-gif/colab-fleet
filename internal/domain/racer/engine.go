// 本文件实现多账号多区域并发抢卡核心状态机：显存防降级拦截、首胜即取消其余协程并释放重复卡。
package racer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// corruptCheckpointWaitInterval 不限轮任务遇检查点损坏后的长周期等待间隔（供单测缩短）。
var corruptCheckpointWaitInterval = 5 * time.Minute

type candidateAccount struct {
	gpuPriority      []string
	accelerators     []string
	id               string
	alias            string
	tier             string
	role             string
	status           string
	cuBalance        float64
	cooldownUntil    string
	nativeCLI        bool
	proG4Risk        bool
	requireVacantCLI bool
	vacancyOwner     string
	vacancyRows      []poolIdentity
}

type probeOutcome struct {
	attempt            int
	entered            bool
	invoked            bool
	dialStageErr       bool
	prepareStageErr    bool
	dialerGen          uint64
	wonRound           bool
	cancelledAtWin     int
	rejection          string
	released           *releaseOutcome
	target             DispatchTarget
	res                *AllocateResult
	err                error
	step               *AllocationAttempt
	slowRoute          bool
	reportedAttempts   bool
	upstreamReceipt    bool
	allCardsNoCapacity bool
	startedAt          time.Time
}

type releaseOutcome struct {
	card                *AllocateResult
	kind                string
	reason              string
	verified            bool
	localErr            error
	releaseErr          error
	postWinner          bool
	canClearUnconfirmed bool
}

type winnerEntry struct {
	delayedWeb         map[string]bool
	unresolvedReviews  []string
	bindFailedReviews  map[string]bool
	releaseFailedCards map[string][]restartFailedCard
	afterCommit        string
	rechecked          bool
	checkpointed       bool
	allocatedAt        time.Time
	account            candidateAccount
	res                *AllocateResult
}

func (s *Service) executeTask(taskCtx context.Context, taskID string, req StartRacerRequest, regionCodes []string, actor, mode string) {
	defer s.unregisterActiveTask(taskID)
	taskCtx = colab.WithCLIAllocationTracking(taskCtx)
	taskStarted := time.Now().UTC()
	runLog := &activeTaskLog{mode: mode}
	if old := req.ResumeFrom; old != nil {
		runLog.entries = slices.Clone(old.Logs)
		if ts, ok := core.ParseUTCTimestamp(old.CreatedAt); ok {
			taskStarted = ts
		}
	}
	s.mu.Lock()
	s.activeLogs[taskID] = runLog
	s.mu.Unlock()

	dPool := newDialerPool()
	defer func() { dPool.closeAll() }()

	priorities := req.GPUPriority
	if len(priorities) == 0 {
		priorities = defaultGPUPriority(req.MinVRAMGB)
	}
	// 恢复的旧任务可能保存了未改写的档位，派发与验收按同一份映射核对。
	priorities = acceptableGPUChoices(priorities, req.MinVRAMGB)
	req.GPUPriority = priorities
	cards := AcceleratorPriority(priorities)
	var permissionSkips map[string]string
	untilSuccess := req.MaxAttempts == 0 && !req.ZeroCUT4
	staggerEnabled := untilSuccess && req.StaggerAccounts != nil && *req.StaggerAccounts
	var continuous *continuousRun
	if untilSuccess {
		continuous = newContinuousRun(taskCtx, s, taskID, mode, req.OwnerID)
		continuous.staggerAccounts = staggerEnabled
		defer continuous.close()
	}
	interval := time.Duration(req.IntervalSeconds * float64(time.Second))
	// 实机 live 模式强制轮询间隔不低于 1 秒以防高频探测触发谷歌风控封号；仅演练模式允许下探至 50ms 加速演示与单测。
	minInterval := 50 * time.Millisecond
	if mode == string(core.ModeLive) {
		minInterval = time.Second
	}
	if interval < minInterval {
		interval = minInterval
	}
	includeDirect := true
	if req.IncludeDirectRegion != nil {
		includeDirect = *req.IncludeDirectRegion
	}
	autoKeepAlive := true
	if req.AutoKeepAlive != nil {
		autoKeepAlive = *req.AutoKeepAlive
	}
	kaInterval := req.KeepAliveIntervalSec
	if kaInterval < 60 || kaInterval > 1800 {
		kaInterval = s.resolveDefaultKeepAliveInterval(taskCtx)
	}
	concurrency := req.RegionProbeConcurrency
	if concurrency < 1 {
		concurrency = 3
	}
	if concurrency > 6 {
		concurrency = 6
	}

	var (
		cancelledPeers     int
		releasedDuplicates int
		downgradeRejects   int
		cooldownSkips      int
		breaker            = newProxyCircuitBreaker()
		regionCursor       = 0
		accRegionRotation  = make(map[string]int)
		staggerCursor      = 0
		staggerEMA         time.Duration
		staggerEMASamples  = 0
		staggerNextReady   map[string]time.Time
	)

	inFlight, peak := 0, 0
	attempt := 0
	if old := req.ResumeFrom; old != nil {
		peak = old.PeakConcurrency
		cancelledPeers = old.CancelledPeersCount
		releasedDuplicates = old.ReleasedDuplicatesCount
		downgradeRejects = old.DowngradeRejections
		cooldownSkips = old.CooldownSkips
		for _, e := range old.Logs {
			attempt = max(attempt, e.Attempt)
		}
	}
	emitWithCtx := func(pubCtx context.Context, evType, msg, accID, nodeID, region string, attempt int) {
		// 隔离与恢复是账号状态事件，不能限频丢弃，否则日志聚合后最新状态会停在「已恢复」。
		// 重复的同因隔离由日志合并去重，外部提醒另有 review/unlocated 键限频。
		n := inFlight
		s.publishEvent(pubCtx, RacerLogEntry{
			InFlight: &n, PeakConcurrency: peak,
			Mode:      mode,
			Type:      evType,
			TaskID:    taskID,
			AccountID: accID,
			NodeID:    nodeID,
			Region:    region,
			Attempt:   attempt,
			Message:   msg,
		})
	}
	emit := func(evType, msg, accID, nodeID, region string, attempt int) {
		emitWithCtx(taskCtx, evType, msg, accID, nodeID, region, attempt)
	}
	emitFinal := func(evType, msg, accID, nodeID, region string, attempt int) {
		pubCtx, cancel := context.WithTimeout(context.WithoutCancel(taskCtx), 3*time.Second)
		defer cancel()
		emitWithCtx(pubCtx, evType, msg, accID, nodeID, region, attempt)
	}

	rawSlots := s.resolveRegionSlots(taskCtx, req.MultiRegionEnabled, regionCodes, includeDirect)
	slots, selfLoopSkipped, selfLoopClosers := filterSelfLoopSlots(rawSlots, includeDirect)
	for _, cl := range selfLoopClosers {
		_ = cl()
	}
	dPool.registerSlotClosers(slots)
	multiRegionActive := req.MultiRegionEnabled && len(slots) > 0
	lastSlotsRefresh := s.nowUTC()
	slotsSig := regionSlotsSignature(slots)
	selfLoopNotified := make(map[string]bool)

	modeText := "实机"
	if strings.EqualFold(mode, string(core.ModeSimulation)) {
		modeText = "演练"
	}
	multiRegionText := "关闭"
	if multiRegionActive {
		multiRegionText = "开启"
	}
	minVRAMPart := ""
	if req.MinVRAMGB > 0 {
		minVRAMPart = fmt.Sprintf("，最低显存：%gGB", req.MinVRAMGB)
	}
	snapshotRunLogs := func() []RacerLogEntry {
		s.mu.RLock()
		cp := append([]RacerLogEntry(nil), runLog.entries...)
		s.mu.RUnlock()
		return cp
	}
	staggerText := ""
	if staggerEnabled {
		staggerText = "，多账号错峰：开启"
	}
	if req.ResumeFrom != nil && req.ResumeFrom.Status == "cancelled" {
		emitFinal("winner_pending", "恢复已停止任务的胜卡登记，不再发起申请。", "", "", "", attempt)
	} else if req.ResumeFrom != nil {
		emit("task_resumed", "原任务已恢复，先核对重启前的云端申请和计费。", "", "", "", attempt)
	} else {
		emit("task_started",
			fmt.Sprintf("启动多账号并发抢卡任务「%s」（模式：%s，显卡优先级：%s%s，多区域：%s%s）",
				req.Name, modeText, strings.Join(priorities, " > "), minVRAMPart, multiRegionText, staggerText),
			"", "", "", 0)
	}
	for _, lbl := range selfLoopSkipped {
		selfLoopNotified[lbl] = true
		emit("info", fmt.Sprintf("区域 %s 代理出口与服务器本机直连地址一致，已自动去重避免同出口重复探测。", lbl), "", "", lbl, attempt)
	}
	if req.ResumeFrom == nil || req.ResumeFrom.Status != "cancelled" {
		if err := s.persistTaskState(context.Background(), taskID, "running", snapshotRunLogs(), nil, cancelledPeers, releasedDuplicates, downgradeRejects, cooldownSkips, ""); err != nil {
			log.Printf("[星穹二代] 写入抢卡任务 %s 运行态失败：%v", taskID, err)
		}
	}

	var winner *winnerEntry
	finalStatus := "failed"
	var cleanupWarning, failureReason string
	var unconfirmed int
	waitFor := func(key, reason string, delay time.Duration) bool {
		if delay <= 0 {
			delay = continuous.pause(key)
		}
		emit("round_waiting", fmt.Sprintf("%s，%d 秒后复查。", reason, max(1, int(delay.Seconds()))), "", "", "", attempt)
		if key != "review" && key != "cooldown" && continuous.dueAlert(key) {
			emit("racer_wait_alert", reason, "", "", "", attempt)
		}
		if key == "permissions" {
			return continuous.waitForUpdate(delay, continuous.permissionReady)
		}
		return continuous.wait(delay)
	}
	announceReview := func(id, reason string) {
		label := continuous.accountLabel(id)
		emitFinal("account_isolated", "账号「"+label+"」等待核对："+reason, id, "", "", attempt)
		if continuous.dueAlert("review:" + id) {
			emitFinal("review_alert", fmt.Sprintf("账号「%s」等待核对，暂停新申请。%s。请在 Colab 管理会话核对计费。", label, reason), id, "", "", attempt)
		}
	}
	notifyInventory := func(id, label string, f inventoryFailures) {
		reason := fmt.Sprintf("账号「%s」%s", label, f.message())
		if !f.isolated() {
			return
		}
		emit("account_isolated", reason, id, "", "", attempt)
		if f.unlocated() {
			if continuous.dueAlert("unlocated:" + id) {
				emit("review_alert", reason, id, "", "", attempt)
			}
		} else if continuous.dueAlert("usage:" + id) {
			emit("racer_wait_alert", reason, id, "", "", attempt)
		}
	}
	// 后台补查、派发前清单和正式申请按同一账号粒度处理上游限流及授权失败。
	handleAccountGate := func(err error, target DispatchTarget, slow, allowHealthy bool, dialerGen uint64, region string, roundBlocked map[string]bool, round int) bool {
		if round <= 0 {
			round = attempt
		}
		id := target.Account.id
		alreadyBlocked := roundBlocked != nil && roundBlocked[id]
		if continuous != nil && (errors.Is(err, colab.ErrAuth) || errors.Is(err, colab.ErrBillingRestricted)) {
			if roundBlocked != nil {
				roundBlocked[id] = true
			}
			if alreadyBlocked {
				return true
			}
			gate := "auth"
			reason := "账号需要重新授权，暂停该账号 10 分钟，其他账号继续。"
			if errors.Is(err, colab.ErrBillingRestricted) {
				gate = "billing"
				reason = "账号存在账单限制，请检查订阅和余额，暂停该账号 10 分钟。"
			}
			continuous.cooldownFor(id, 10*time.Minute, gate)
			emit("account_isolated", reason, id, "", region, round)
			if continuous.dueAlert("auth:" + id) {
				emit("racer_wait_alert", fmt.Sprintf("账号「%s」%s", target.Account.alias, reason), id, "", region, round)
			}
			return true
		}
		var rl *RateLimitError
		if !errors.As(err, &rl) {
			return false
		}
		if roundBlocked != nil {
			roundBlocked[id] = true
		}
		if allowHealthy && !slow && target.Candidate != nil && !target.Candidate.IsDirect {
			breaker.recordHealthy(target.Candidate.NodeID, round, dialerGen, s.nowUTC())
		}
		if alreadyBlocked {
			// 同号本轮多出口同时触发限流时仅首路累加冷却计数、写库并记日志，防止 N 路并发放大 N 倍。
			return true
		}
		cooldownSkips++
		s.markAccountCooldown(context.Background(), id, rl.CooldownSeconds)
		if continuous != nil {
			continuous.cooldown(id, time.Duration(rl.CooldownSeconds)*time.Second)
		}
		emit("rate_limited", fmt.Sprintf("账号「%s」触发限流（HTTP %d），已独立冷却 %d 秒", target.Account.alias, rl.StatusCode, rl.CooldownSeconds), id, "", region, round)
		return true
	}
	var cancelPending context.CancelFunc
	unconfirmedAccounts := map[string]bool{}
	unconfirmedAccountCounts := map[string]int{}
	// 重启恢复时按与前端同口径重建历史尚未被更晚 account_resumed 核销的待核对账号集合，
	// 供二次释卡对称核销隔离态与补发 account_resumed，绝不污染 ErrCLIProxyIdle 的非待核对语义。
	resumedUnconfirmed := map[string]bool{}
	if old := req.ResumeFrom; old != nil {
		for _, entry := range old.Logs {
			accID := strings.TrimSpace(entry.AccountID)
			if accID == "" {
				continue
			}
			switch entry.Type {
			case "release_unconfirmed":
				resumedUnconfirmed[accID] = true
			case "account_resumed":
				delete(resumedUnconfirmed, accID)
			}
		}
	}
	clearUnconfirmedAccount := func(accID string) {
		delete(unconfirmedAccounts, accID)
		delete(resumedUnconfirmed, accID)
		if n := unconfirmedAccountCounts[accID]; n > 0 {
			delete(unconfirmedAccountCounts, accID)
			unconfirmed = max(0, unconfirmed-n)
		}
		if unconfirmed == 0 && len(unconfirmedAccounts) == 0 && len(resumedUnconfirmed) == 0 {
			cleanupWarning = ""
		} else {
			cleanupWarning = fmt.Sprintf("本次有 %d 条分配或释放回执需要核对，请查看账号和显卡池。", max(unconfirmed, max(len(unconfirmedAccounts), len(resumedUnconfirmed))))
		}
	}
	recordUnconfirmed := func(detail, accID, endpoint, region string) {
		unconfirmed++
		unconfirmedAccounts[accID] = true
		unconfirmedAccountCounts[accID]++
		if continuous != nil {
			continuous.isolate(accID, time.Time{})
			cleanupWarning = fmt.Sprintf("本次有 %d 条分配或释放回执需要核对，请查看账号和显卡池。", unconfirmed)
			emitFinal("release_unconfirmed", detail, accID, endpoint, region, attempt)
			announceReview(accID, "云端分配或释放回执尚未确认")
			return
		}
		untilSuccess = false
		req.MaxAttempts = attempt
		if cancelPending != nil {
			cancelPending()
		}
		cleanupWarning = fmt.Sprintf("有 %d 次云端申请或释放尚待核对。请在「账号」同步涉及的账号，再到「显卡池」扫描游离卡，核对后再重试。", unconfirmed)
		emitFinal("release_unconfirmed", detail, accID, endpoint, region, attempt)
	}
	var roundStarted time.Time
	// releaseAllocatedIn 统一登记活跃释放、双查停卡并推进账号同步版本；started 为本地清理时的时间下界。
	releaseAllocatedIn := func(relCtx context.Context, started time.Time, result *AllocateResult, reviewed, downgradeReclaim bool) (bool, error, error) {
		if continuous != nil && s.clustered {
			// 远端停卡无法随事务回滚。先用同一条件更新续租，失权或写库异常时交给接管者核对。
			check, done := context.WithTimeout(context.WithoutCancel(relCtx), 4*time.Second)
			n, err := s.touchOwnerHeartbeat(check, taskID)
			done()
			if err != nil || n != 1 {
				return false, nil, errors.New("无法确认当前任务执行权，暂缓释放并等待核对")
			}
		}
		if continuous != nil {
			held, err := continuous.registered(relCtx, result)
			if err != nil {
				return false, nil, err
			}
			if held {
				canReclaim := false
				if downgradeReclaim && mode == string(core.ModeLive) && !started.IsZero() && s.store != nil {
					probe, cancel := context.WithTimeout(context.WithoutCancel(relCtx), 3*time.Second)
					okReclaim, reclaimErr := pool.CanReclaimAutoAdoptedDowngradeNode(probe, s.store.Reader(), result.AccountID, result.ColabEndpoint, result.RuntimeID, started)
					cancel()
					if reclaimErr != nil {
						return false, nil, reclaimErr
					}
					canReclaim = okReclaim
				}
				if !canReclaim {
					return false, nil, ErrInPool
				}
			}
		}
		isCLI := (result.CLISessionName != "" || result.ManagedCLI) && mode == string(core.ModeLive)
		relID := s.trackActiveRelease(taskID, result.AccountID, result.ColabEndpoint, result.AllocatedRegion, isCLI)
		defer s.untrackActiveRelease(relID)
		verified, err := s.releaseWithGuard(relCtx, ReleaseRequest{
			Reviewed: reviewed || (continuous != nil && result.ManagedCLI && result.CLISessionName == ""), AccountID: result.AccountID, RuntimeID: result.RuntimeID, ColabEndpoint: result.ColabEndpoint,
			EndpointURL: result.EndpointURL, CLISessionName: result.CLISessionName, EnforceDoubleCheck: true, Mode: mode,
			ManagedCLI: result.ManagedCLI, DowngradeReclaim: downgradeReclaim, RoundStarted: started,
		})
		if !verified || err != nil {
			return false, nil, err
		}
		return true, s.reconcileReleasedPeerWithMode(relCtx, started, result, downgradeReclaim), nil
	}
	releaseAllocated := func(result *AllocateResult, reviewed, downgradeReclaim bool) (bool, error, error) {
		started := roundStarted
		if started.IsZero() {
			started = taskStarted
		}
		return releaseAllocatedIn(taskCtx, started, result, reviewed, downgradeReclaim)
	}
	reportRelease := func(done releaseOutcome) {
		card := done.card
		if errors.Is(done.releaseErr, ErrInPool) {
			clearedIsolation := false
			if continuous != nil && !done.postWinner && card.AccountID != "" {
				continuous.released(card.AccountID, card.ColabEndpoint)
				wasUnconfirmed := unconfirmedAccounts[card.AccountID] || resumedUnconfirmed[card.AccountID]
				if done.canClearUnconfirmed && continuous.clearSettledIsolation(card.AccountID, wasUnconfirmed) {
					clearUnconfirmedAccount(card.AccountID)
					clearedIsolation = true
				}
			}
			emitFinal("account_cooldown_skip", ErrInPool.Error()+"。", card.AccountID, "", card.AllocatedRegion, attempt)
			if clearedIsolation {
				emitFinal("account_resumed", "迟到实例已由显卡池纳管，没有其他新增计费，解除该账号待核对隔离。", card.AccountID, "", card.AllocatedRegion, attempt)
			}
			return
		}
		if !done.verified {
			detail := fmt.Sprintf("Google 尚未确认释放运行时 %s。", card.ColabEndpoint)
			if done.releaseErr != nil {
				detail = fmt.Sprintf("Google 尚未确认释放运行时 %s（原因：%s）。", card.ColabEndpoint, formatProbeError(done.releaseErr))
			}
			if done.postWinner {
				// 胜出后延迟补查阶段任务已进入 succeeded，跳过写回 review_json，直接落盘告警。
				unconfirmed++
				cleanupWarning = fmt.Sprintf("本次有 %d 条分配或释放回执需要核对，请查看账号和显卡池。", unconfirmed)
				emitFinal("release_unconfirmed", detail, card.AccountID, card.ColabEndpoint, card.AllocatedRegion, attempt)
				emitFinal("review_alert", fmt.Sprintf("账号「%s」首胜后补查到的实例释放结果尚未确认（%s）。请在 Colab 管理会话核对计费。", continuous.accountLabel(card.AccountID), card.ColabEndpoint), card.AccountID, "", card.AllocatedRegion, attempt)
				return
			}
			if continuous != nil {
				if err := continuous.rememberEndpoint(card); err != nil {
					detail += fmt.Sprintf("（检查点写库失败：%s，已保留内存线索并落盘兜底审计）", SanitizeErrorText(err.Error(), 80))
				}
			}
			recordUnconfirmed(detail, card.AccountID, card.ColabEndpoint, card.AllocatedRegion)
			return
		}
		clearedIsolation := false
		if continuous != nil && !done.postWinner && card.AccountID != "" {
			continuous.finishEndpoint(card.AccountID, card.ColabEndpoint, true)
			wasUnconfirmed := unconfirmedAccounts[card.AccountID] || resumedUnconfirmed[card.AccountID]
			if done.canClearUnconfirmed && continuous.clearSettledIsolation(card.AccountID, wasUnconfirmed) {
				clearUnconfirmedAccount(card.AccountID)
				clearedIsolation = true
			}
		}
		if done.localErr != nil {
			emitFinal("reconcile_failed", "云端已确认释放，本地记录核对失败。请在显卡池核对并清理。", card.AccountID, card.ColabEndpoint, card.AllocatedRegion, attempt)
		}
		if done.kind == "duplicate_released" {
			releasedDuplicates++
		}
		if done.kind != "" {
			emitFinal(done.kind, done.reason, card.AccountID, card.ColabEndpoint, card.AllocatedRegion, attempt)
		}
		if clearedIsolation {
			// 对称补发 account_resumed，确保前端待核对横幅与实时隔离状态按账号正确核销。
			emitFinal("account_resumed", "迟到实例已双重核对释放，没有其他新增计费，解除该账号待核对隔离。", card.AccountID, "", card.AllocatedRegion, attempt)
		}
	}

	// 每个账号连续"全部区域都未分配到卡"的轮数：达到阈值时给出一次明确原因提示，
	// 避免日志里只有一长串同样的 503 而看不出是新号未接受服务条款还是真没库存。
	probedAccounts := make(map[string]bool) // 本任务实际发起过分配请求的账号，任务结束后做兜底核对
	proG4RiskHinted := make(map[string]bool)
	capacity := newCapacityHistory()

	// 显存无法核实时优先轮换出口。六小时内没有再次失败的出口不再累计惩罚。
	hardwarePenalty := func(card *AllocateResult, region string, target *DispatchTarget, why string) (penalized, isolated bool) {
		p := continuous.coolUnknown(card, target, breaker, slots, includeDirect, attempt)
		if p.delay <= 0 {
			return false, false
		}
		id := card.AccountID
		scope := "该出口"
		if p.account {
			scope = "该账号"
		}
		reason := fmt.Sprintf("账号「%s」%s，暂停%s %d 秒。", continuous.accountLabel(id), why, scope, int(p.delay.Seconds()))
		emit("account_cooldown_skip", reason, id, "", region, attempt)
		if continuous.dueAlert("hardware:" + id) {
			emit("racer_wait_alert", reason, id, "", region, attempt)
		}
		if p.count >= 3 {
			continuous.isolate(id, s.nowUTC().Add(p.delay))
			announceReview(id, "连续多次无法核实显卡型号或显存")
			return true, true
		}
		return true, false
	}
	alertWinner := func(id, msg string) {
		emitFinal("review_alert", msg, id, "", "", attempt)
	}
	// poolRejectWait 胜卡登记被持久化约束拒绝后的退避：30 秒、5 分钟，之后每 30 分钟复查并告警。返回 false 表示等待被停止。
	poolRejectWait := func() bool {
		rejects := continuous.recordPoolReject()
		delay := 30 * time.Second
		switch {
		case rejects == 2:
			delay = 5 * time.Minute
		case rejects >= 3:
			delay = 30 * time.Minute
			if continuous.dueAlert("pool-reject") {
				emitFinal("racer_wait_alert", "等待人工处理：胜卡登记连续被数据库约束拒绝，已释放或转人工核对原卡，暂停新申请，30 分钟后重试。", "", "", "", attempt)
			}
		}
		return waitFor("pool", "等待重试入池，重新加载可用账号", delay)
	}
	rememberWinner := func(w *winnerEntry) {
		if continuous != nil {
			if err := continuous.pinWinner(w); err != nil {
				emitFinal("racer_wait_alert", "暂未保存胜卡归属，将继续尝试登记，不派发新申请。", w.account.id, "", "", attempt)
			} else {
				w.checkpointed = true
			}
		}
	}
	isStoppedResume := req.ResumeFrom != nil && req.ResumeFrom.Status == "cancelled"
	skipDispatchLoop := false
	corruptCheckpoint := false
	holdCorruptCheckpoint := func(corruptErr error) {
		corruptCheckpoint = true
		emitFinal("review_alert", "原任务核对记录损坏，已暂停派发等待人工核对账号与显卡池并手动停止。", "", "", "", attempt)
		s.writeAudit(context.Background(), "system", "racer.restore_corrupt", taskID, "warning", corruptErr.Error(), core.UTCNowISO())
		if isStoppedResume {
			return
		}
		for {
			if !waitFor("corrupt-checkpoint", "原任务核对记录损坏，已暂停派发等待人工核对并手动停止", corruptCheckpointWaitInterval) {
				finalStatus = "cancelled"
				break
			}
		}
	}
	if continuous != nil && req.ResumeFrom != nil {
		waitCtx := continuous.winnerContext()
		maxRestoreRetries := 20
		if !isStoppedResume {
			maxRestoreRetries = 10
		}
		var restoreCancel context.CancelFunc
		if !isStoppedResume {
			// 非手停恢复同时响应 taskCtx（停止/挂起）与进程停机，避免重试期间卡死忽略停止指令。
			waitCtx, restoreCancel = context.WithCancel(taskCtx)
			stopShutdown := context.AfterFunc(continuous.winnerContext(), restoreCancel)
			defer func() {
				stopShutdown()
				restoreCancel()
			}()
		}
		for retries := 0; ; retries++ {
			rErr := continuous.restore(req)
			if rErr == nil {
				if continuous.staggerAccounts {
					staggerEnabled = true
				}
				break
			}
			if errors.Is(rErr, errRestoreOwnerLost) {
				return
			}
			if errors.Is(rErr, errRestoreCorrupt) {
				holdCorruptCheckpoint(rErr)
				if isStoppedResume {
					return
				}
				skipDispatchLoop = true
				break
			}
			if retries >= maxRestoreRetries {
				log.Printf("[星穹二代] 抢卡任务 %s 连续 %d 次恢复核对记录失败，退出等待后续巡检重试：%v", taskID, retries+1, rErr)
				if !isStoppedResume {
					_ = s.suspendIfNeeded(taskID, snapshotRunLogs())
				}
				return
			}
			if !sleepWithCancel(waitCtx, continuous.pause("restore-winner")) {
				if !isStoppedResume && taskCtx.Err() != nil && !s.suspendIfNeeded(taskID, snapshotRunLogs()) {
					// 尚未完成 restore 时，若数据库中存在未闭合线索（或无法确认无未闭合线索），严禁提前写死 finished_at，
					// 留空交由 settleRestartedReviews 自动补查与释卡。
					finAt := core.UTCNowISO()
					var hasPendingClaims bool
					qCtx, qCancel := context.WithTimeout(context.Background(), 2*time.Second)
					qErr := s.store.Reader().QueryRowContext(qCtx, `SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE id=? AND (`+PendingReviewClaimsSQL+`))`, taskID).Scan(&hasPendingClaims)
					qCancel()
					if qErr != nil || hasPendingClaims {
						finAt = ""
					}
					if err := s.persistTaskState(context.Background(), taskID, "cancelled", snapshotRunLogs(), nil, cancelledPeers, releasedDuplicates, downgradeRejects, cooldownSkips, finAt); err != nil {
						log.Printf("[星穹二代] 恢复中断任务 %s 写入取消终态失败：%v", taskID, err)
					}
				}
				return
			}
		}
		breaker.restoreHardware(continuous, s.nowUTC())
		continuous.mu.Lock()
		hasOwned := continuous.owned != nil
		continuous.mu.Unlock()
		if hasOwned {
			var proceed bool
			winner, proceed = continuous.recoverWinner(alertWinner)
			if !proceed {
				return
			}
		}
		if winner == nil && isStoppedResume {
			// 已停止任务无论如何都不能重新派发；仍须汇入统一停止收尾，自动核对并释放同检查点同伴账号的迟到卡。
			finalStatus = "cancelled"
			skipDispatchLoop = true
		}
	}
	// 仅保留已绑定、尚在等待实测的实例。其他出口可能先胜出，收尾补查也可能临时失联。
	measurementPeers := make(map[string][]*AllocateResult)
	var vaultRetryAt time.Time
	inPoolRetries := 0
	var nowISO string
	for !skipDispatchLoop && (winner != nil || untilSuccess || attempt < req.MaxAttempts) {
		if winner != nil {
			if continuous == nil {
				break
			}
			// 申请回执和核对回执可能交错到达。第一张合格卡保留，其他已经确认归属的实例双查释放。
			seen := map[[2]string]bool{{winner.account.id, winner.res.ColabEndpoint}: true}
			outcomes, unresolvedReviews, clearedReviews := continuous.finishReviews(taskCtx, winner, winner.delayedWeb)
			for _, id := range clearedReviews {
				clearUnconfirmedAccount(id)
				emitFinal("account_resumed", "已连续三次确认实例与计费无新增，恢复该账号申请。", id, "", "", attempt)
			}
			winner.unresolvedReviews = unresolvedReviews
			// 重入收尾循环顶部时合并此前已继承的 bindFailedReviews，防止被本轮 finishReviews 整片覆写丢弃。
			for _, id := range slices.Sorted(maps.Keys(winner.bindFailedReviews)) {
				if winner.bindFailedReviews[id] && !slices.Contains(winner.unresolvedReviews, id) {
					winner.unresolvedReviews = append(winner.unresolvedReviews, id)
				}
			}
			// 优先使用最新回执，未能补查的候选也必须走同一套显卡池保护和双查退卡。
			for id, cards := range measurementPeers {
				outcomes = append(outcomes, reviewOutcome{id: id, cards: cards})
			}
			clear(measurementPeers)
			unresolvedSet := make(map[string]bool, len(winner.unresolvedReviews))
			for _, id := range winner.unresolvedReviews {
				unresolvedSet[id] = true
			}
			for _, item := range outcomes {
				if !continuous.bind(item) && item.id != "" {
					// 即使检查点绑定写库失败，也严禁跳过释放已查实的非胜卡；同时补记未决列表触发胜出收尾告警。
					if !unresolvedSet[item.id] {
						unresolvedSet[item.id] = true
						winner.unresolvedReviews = append(winner.unresolvedReviews, item.id)
					}
					if winner.bindFailedReviews == nil {
						winner.bindFailedReviews = make(map[string]bool)
					}
					winner.bindFailedReviews[item.id] = true
				}
				for _, card := range item.cards {
					if card == nil || card.AccountID != item.id || card.ColabEndpoint == "" {
						continue
					}
					key := [2]string{item.id, card.ColabEndpoint}
					if seen[key] {
						continue
					}
					seen[key] = true
					ok, localErr, relErr := releaseAllocatedIn(taskCtx, taskStarted, card, true, false)
					if !ok && !errors.Is(relErr, ErrInPool) {
						if !unresolvedSet[item.id] {
							unresolvedSet[item.id] = true
							winner.unresolvedReviews = append(winner.unresolvedReviews, item.id)
						}
						if winner.releaseFailedCards == nil {
							winner.releaseFailedCards = make(map[string][]restartFailedCard)
						}
						fc := restartFailedCard{
							endpoint:    strings.TrimSpace(card.ColabEndpoint),
							kind:        cardClaimKind(card),
							sessionName: strings.TrimSpace(card.CLISessionName),
							accelerator: strings.TrimSpace(card.GPUType),
						}
						if fc.endpoint != "" && !slices.ContainsFunc(winner.releaseFailedCards[item.id], func(e restartFailedCard) bool { return e.endpoint == fc.endpoint }) {
							winner.releaseFailedCards[item.id] = append(winner.releaseFailedCards[item.id], fc)
						}
					}
					reportRelease(releaseOutcome{card: card, kind: "duplicate_released", reason: "已双重核对并释放另一账号的迟到重复卡。", verified: ok, localErr: localErr, releaseErr: relErr, canClearUnconfirmed: !item.uncertain && !item.usageLagged && item.inventory.Kind == "" && !unresolvedSet[item.id]})
				}
			}
			slices.Sort(winner.unresolvedReviews)
			// 归属写入失败时仍要收齐同轮回执，但不能越过持久化直接尝试入池。
			for !winner.checkpointed {
				if err := continuous.pinWinner(winner); err == nil {
					winner.checkpointed = true
				} else if errors.Is(err, context.Canceled) || !sleepWithCancel(continuous.winnerContext(), continuous.pause("winner-claim")) {
					return
				}
			}
			if continuous.recoveryRemaining() <= 0 {
				if !continuous.finishUnlocated("补登记已达 30 分钟上限") {
					return
				}
				winner = nil
				inPoolRetries = 0
				if isStoppedResume || taskCtx.Err() != nil {
					finalStatus = "cancelled"
					break
				}
				continue
			}
			winner.afterCommit = continuous.afterWinnerCommit(winner.delayedWeb)
			// 挂起、用户停止和临时心跳故障均只停止派发，不打断已取得的胜卡入池；但管理员放弃补登记会取消 winnerContext。
			settleCtx, stopSettlement := context.WithTimeout(continuous.winnerContext(), min(30*time.Second, continuous.recoveryRemaining()))
			var saveErr error
			var node string
			for i := 0; i < 3; i++ {
				if i > 0 {
					emit("winner_retry", fmt.Sprintf("等待重试入池，第 %d 次尝试。", i+1), winner.account.id, "", "", attempt)
					if !sleepWithCancel(settleCtx, time.Duration(i)*time.Second) {
						saveErr = settleCtx.Err()
						break
					}
				}
				saveCtx, stop := context.WithTimeout(settleCtx, 8*time.Second)
				nowISO = core.UTCNowISO()
				node, saveErr = s.persistWinnerNode(saveCtx, taskID, winner, req, autoKeepAlive, kaInterval, nowISO)
				stop()
				if saveErr == nil || errors.Is(saveErr, context.Canceled) || errors.Is(saveErr, errWinnerStopped) {
					break
				}
			}
			stopSettlement()
			if saveErr == nil {
				continuous.resetPoolRejects()
				continuous.clearCommittedWinnerClaim(winner.account.id, winner.res.ColabEndpoint)
				winner.res.RuntimeID = node
				finalStatus = "succeeded"
				break
			}
			// 先核对任务是否已提交成功或已失权/被放弃，避免对已放弃任务误发 racer_wait_alert 告警。
			committed, ownerLost, stopped, checkErr := continuous.checkWinner(taskCtx)
			if checkErr == nil {
				if committed != "" {
					continuous.clearCommittedWinnerClaim(winner.account.id, winner.res.ColabEndpoint)
					winner.res.RuntimeID = committed
					finalStatus = "succeeded"
					break
				}
				if ownerLost {
					return
				}
			}
			if continuous.dueAlert("pool") {
				emitFinal("racer_wait_alert", "等待重试入池：显卡登记失败，将核对释放结果后再申请。", winner.account.id, "", "", attempt)
			}
			if checkErr != nil {
				// 一次核对窗口失败后不能把未知结果当作易主，下一次仍尝试登记同一张卡。
				// 服务整体退出或管理员放弃补登记时立即唤醒退出。
				emitFinal("round_waiting", "等待数据库恢复，保留已取得的胜卡并重新核对入池结果。", winner.account.id, "", "", attempt)
				if !sleepWithCancel(continuous.winnerContext(), min(continuous.pause("winner-db"), continuous.recoveryRemaining())) {
					return
				}
				continue
			}
			if errors.Is(saveErr, errWinnerStopped) {
				continuous.released(winner.account.id, winner.res.ColabEndpoint)
				if continuous.clearWinner() != nil {
					return
				}
				alertWinner(winner.account.id, errWinnerStopped.Error())
				winner = nil
				inPoolRetries = 0
				if stopped || taskCtx.Err() != nil {
					finalStatus = "cancelled"
					break
				}
				continue
			}
			if s.IsShuttingDown() || continuous.winnerContext().Err() != nil {
				// 保留胜卡线索和未完成状态。重启后先恢复登记，手动停止的任务也不能漏掉；被放弃则直接退出。
				return
			}
			if stopped && !winner.rechecked {
				if !sleepWithCancel(continuous.winnerContext(), time.Second) {
					return
				}
				prevDelayed := winner.delayedWeb
				prevBindFailed := winner.bindFailedReviews
				var proceed bool
				winner, proceed = continuous.recoverWinner(alertWinner)
				if !proceed {
					return
				}
				if winner == nil {
					finalStatus = "cancelled"
					break
				}
				if len(winner.delayedWeb) == 0 && len(prevDelayed) > 0 {
					winner.delayedWeb = prevDelayed
				}
				if len(winner.bindFailedReviews) == 0 && len(prevBindFailed) > 0 {
					winner.bindFailedReviews = prevBindFailed
				}
				continue
			}
			if !winnerRegistrationRejected(saveErr) {
				if !sleepWithCancel(continuous.winnerContext(), min(continuous.pause("winner-db"), continuous.recoveryRemaining())) {
					return
				}
				continue
			}
			// 退卡与管理员放弃只能有一个先取得处置权。
			if err := continuous.setWinnerReleasing(true); err != nil {
				if errors.Is(err, context.Canceled) || !sleepWithCancel(continuous.winnerContext(), time.Second) {
					return
				}
				continue
			}
			reason := "入池失败，已确认释放原卡，将继续抢卡。"
			if winner.rechecked {
				alertWinner(winner.account.id, "已复核胜卡归属，重试仍无法入池，将双重核对退卡结果。")
				reason = "复核后仍无法入池，已确认释放原卡。"
			}
			ok, localErr, relErr := releaseAllocatedIn(taskCtx, taskStarted, winner.res, winner.rechecked, false)
			for {
				if err := continuous.setWinnerReleasing(false); err == nil {
					break
				} else if errors.Is(err, context.Canceled) || !sleepWithCancel(continuous.winnerContext(), time.Second) {
					return
				}
			}
			// 显式区分 ErrInPool：胜卡已被显卡池纳管，既不得当作退卡未确认陷入 30 分钟死循环，也不得清空 Owned 误弃已入池卡。
			if errors.Is(relErr, ErrInPool) {
				inPoolRetries++
				emitFinal("winner_retry", "检测到胜卡已由显卡池同步纳管，将重新合并登记并结束任务。", winner.account.id, "", winner.res.AllocatedRegion, attempt)
				if inPoolRetries <= 3 {
					continue
				}
				alertWinner(winner.account.id, "胜卡已由显卡池纳管，但任务状态多次未能合并提交，请人工核对任务与显卡池。")
				// 直接返回会留下 Owned 且未结束的行，单机巡检每 10 秒重新恢复、再次失败，任务永不结束并拦住升级。
				// 卡已在显卡池中计费管理，这里转人工核对并结束本张胜卡的登记：已停止的任务据此结清，运行中的任务继续抢其他账号。
				if !continuous.finishUnlocated("胜卡已由显卡池纳管但任务未能合并登记") {
					return
				}
				winner = nil
				inPoolRetries = 0
				if isStoppedResume || stopped || taskCtx.Err() != nil {
					finalStatus = "cancelled"
					break
				}
				// 同一持久化故障会让下一张胜卡同样登记失败，按入池拒绝退避，避免反复抢卡计费。
				if !poolRejectWait() {
					finalStatus = "cancelled"
					break
				}
				continue
			}
			reportRelease(releaseOutcome{card: winner.res, kind: "winner_released", reason: reason, verified: ok, localErr: localErr, releaseErr: relErr})
			if !ok && winner.rechecked {
				// 释放未确认，保持原端点待核对，不能把未知结果写成已结束。
				if !sleepWithCancel(continuous.winnerContext(), 30*time.Second) {
					return
				}
				prevDelayed := winner.delayedWeb
				prevBindFailed := winner.bindFailedReviews
				var proceed bool
				winner, proceed = continuous.recoverWinner(alertWinner)
				if !proceed {
					return
				}
				if winner != nil {
					if len(winner.delayedWeb) == 0 && len(prevDelayed) > 0 {
						winner.delayedWeb = prevDelayed
					}
					if len(winner.bindFailedReviews) == 0 && len(prevBindFailed) > 0 {
						winner.bindFailedReviews = prevBindFailed
					}
					continue
				}
			}
			if continuous.clearWinner() != nil {
				return
			}
			winner = nil
			inPoolRetries = 0
			if stopped || taskCtx.Err() != nil {
				finalStatus = "cancelled"
				break
			}
			// 加密失败是配置问题，不会自行恢复。退卡后持久化故障等待标记并回到主循环顶部：
			// 既在派发前按独立 5 分钟周期自检保险箱，又允许主循环持续消费后台 review 事件释放其他账号多余卡。
			if errors.Is(saveErr, errWinnerEncryption) {
				continuous.setVaultBlocked(true)
				vaultRetryAt = s.nowUTC().Add(5 * time.Minute)
				reason := "等待人工处理：凭据保险箱或密钥配置错误，胜卡无法登记，已暂停新申请"
				emit("round_waiting", fmt.Sprintf("%s，%d 秒后复查。", reason, int((5*time.Minute).Seconds())), "", "", "", attempt)
				if continuous.dueAlert("vault") {
					emit("racer_wait_alert", reason, "", "", "", attempt)
				}
				continue
			}
			// 非加密的永久数据库约束拒绝：避免每 2 秒反复抢卡计费→拒入池→退卡，按跨轮持久计数退避。
			// 不限轮数任务不能因此失败结束，连续拒绝后改为长间隔等待并告警，等人工处理数据库后自动继续。
			if !poolRejectWait() {
				finalStatus = "cancelled"
				break
			}
			continue
		}
		if taskCtx.Err() != nil {
			finalStatus = "cancelled"
			break
		}
		// 有限轮数任务直接失败；不限轮数任务只能以胜卡入池或手动停止结束，改在下方等待。
		if len(priorities) == 0 && continuous == nil {
			failureReason = "所选档位的标称显存均达不到下限，抢到也会被释放，已停止申请。请调整档位或显存下限后重新创建任务。"
			break
		}
		if continuous != nil {
			stopped, err := continuous.checkStatus()
			if err == nil && !stopped {
				err = continuous.restore(req)
				if err == nil && continuous.staggerAccounts {
					staggerEnabled = true
				}
			}
			if errors.Is(err, errRestoreOwnerLost) {
				return
			}
			if errors.Is(err, errRestoreCorrupt) {
				holdCorruptCheckpoint(err)
				break
			}
			if err != nil {
				if !waitFor("db", "等待数据库恢复，暂不派发新申请", 0) {
					finalStatus = "cancelled"
					break
				}
				continue
			}
			if stopped {
				finalStatus = "cancelled"
				break
			}
			continuous.startReviews()
			for _, id := range continuous.expireCooldowns() {
				emit("account_resumed", "账号冷却已结束，重新核对可用性。", id, "", "", attempt)
			}
			for _, item := range continuous.collect() {
				id := item.id
				if item.clear || len(item.cards) > 0 {
					continuous.clearChecking(id)
				}
				if !continuous.bind(item) {
					announceReview(id, "暂未能保存实例归属，等待数据库恢复")
					continuous.delayAccount(id, 30*time.Second)
					continue
				}
				if item.clear || len(item.cards) > 0 {
					delete(measurementPeers, id)
				}
				continuous.trackReviewInventory(item)
				if item.gate != nil {
					handleAccountGate(item.gate, DispatchTarget{Account: candidateAccount{id: id, alias: continuous.accountLabel(id)}}, false, false, 0, "", nil, attempt)
					continue
				}
				if item.clear {
					if !continuous.closeReview(item) {
						continue
					}
					// 运行期已三次核清，同步移出待核对集合并按账号扣减未确认计数，避免停止或胜出时残留或误清警告。
					clearUnconfirmedAccount(id)
					emit("account_resumed", "已连续三次确认实例与计费无新增，恢复该账号申请。", id, "", "", attempt)
				} else if item.stable > 0 {
					// 正常累积的稳定读数只展示进度，不能据此断言有未定位扣费。
					emit("round_waiting", item.reason, id, "", "", attempt)
				} else if len(item.cards) == 0 && item.inventory.Kind != "" {
					notifyInventory(id, continuous.accountLabel(id), item.inventory)
				} else if len(item.cards) == 0 {
					announceReview(id, item.reason)
				}
				var expired map[string]bool
				if len(item.cards) > 0 {
					expired = continuous.queueMeasurements(id, item.cards)
				}
				seenCards := map[string]bool{}
				for _, card := range item.cards {
					if card == nil || card.AccountID != id || card.ColabEndpoint == "" {
						continue
					}
					if seenCards[card.ColabEndpoint] {
						continue
					}
					seenCards[card.ColabEndpoint] = true
					if held, err := continuous.registered(taskCtx, card); err != nil || held {
						if err != nil {
							announceReview(id, "显卡池状态暂不可读，稍后再核对")
						} else {
							continuous.released(id, card.ColabEndpoint)
							emit("account_cooldown_skip", "已由显卡池纳管的实例不再认领或释放。", id, "", card.AllocatedRegion, attempt)
							wasUnconfirmed := unconfirmedAccounts[id] || resumedUnconfirmed[id]
							if !item.uncertain && !item.usageLagged && item.inventory.Kind == "" && continuous.clearSettledIsolation(id, wasUnconfirmed) {
								clearUnconfirmedAccount(id)
								emit("account_resumed", "迟到实例已由显卡池纳管，没有其他新增计费，解除该账号待核对隔离。", id, "", card.AllocatedRegion, attempt)
							}
						}
						continue
					}
					limitReached := expired[card.ColabEndpoint]
					if winner == nil && card.MeasurementDeferred && !limitReached && !anonymousCLICard(card) {
						measurementPeers[id] = append(measurementPeers[id], card)
						emit("round_waiting", "本轮实测时间不足，已保留该实例，下轮优先测量。", id, "", card.AllocatedRegion, attempt)
						continue
					}
					hardwareIsolated := false
					if winner == nil && limitReached {
						_, hardwareIsolated = hardwarePenalty(card, card.AllocatedRegion, nil, "A100 实测已累计延期 5 次或等待满 10 分钟，核对后退卡")
					} else if winner == nil && cannotIdentify(card) {
						if penalized, _ := hardwarePenalty(card, card.AllocatedRegion, nil, "复核时暂未测得显卡型号或容量"); penalized {
							// 首次实测失败时保留候选，下一次只重测该端点。
							measurementPeers[id] = append(measurementPeers[id], card)
							continue
						}
					}
					if winner == nil && !limitReached && allocationRejection(priorities, req.MinVRAMGB, card) == "" {
						allocAt := continuous.claimObservedAt(id, card.ColabEndpoint)
						nowUTC := s.nowUTC()
						if allocAt.IsZero() || allocAt.After(nowUTC) {
							allocAt = nowUTC
						}
						winner = &winnerEntry{account: candidateAccount{id: id, alias: continuous.accountLabel(id)}, res: card, allocatedAt: allocAt}
						rememberWinner(winner)
						emitFinal("winner_pending", "已找回本任务的达标实例，正在核对入池。", id, "", card.AllocatedRegion, attempt)
						continue
					}
					kind := "duplicate_released"
					if winner == nil {
						kind = "downgrade_rejected"
						downgradeRejects++
					}
					ok, localErr, relErr := releaseAllocatedIn(taskCtx, taskStarted, card, true, kind == "downgrade_rejected")
					reportRelease(releaseOutcome{card: card, kind: kind, reason: "已核对并释放不达标或重复的迟到实例。", verified: ok, localErr: localErr, releaseErr: relErr, canClearUnconfirmed: !hardwareIsolated && !item.uncertain && !item.usageLagged && item.inventory.Kind == ""})
					if !ok {
						continuous.delayAccount(id, 30*time.Second)
					}
				}
			}
			if winner != nil {
				continue
			}
			continuous.startReviews()
			// 若本任务处于保险箱故障暂停期（含重启恢复后），派发前按独立 5 分钟周期自检，
			// 等待期间若后台 review 找回多余卡会唤醒回到主循环顶部立即释放，既不积压 c.ready 也不提前打断自检周期。
			if continuous.isVaultBlocked() {
				now := s.nowUTC()
				if !vaultRetryAt.IsZero() && now.Before(vaultRetryAt) {
					if !continuous.wait(vaultRetryAt.Sub(now)) {
						finalStatus = "cancelled"
						break
					}
					continue
				}
				if _, vErr := s.encryptWinnerProxyToken("nexus-vault-self-check"); vErr != nil {
					vaultRetryAt = s.nowUTC().Add(5 * time.Minute)
					if !waitFor("vault", "等待人工处理：凭据保险箱或密钥配置错误，胜卡无法登记，已暂停新申请", 5*time.Minute) {
						finalStatus = "cancelled"
						break
					}
					continue
				}
				continuous.setVaultBlocked(false)
				vaultRetryAt = time.Time{}
			}
			// 恢复的旧任务档位全部无效：不发申请，保持运行并按每小时限频告警，直到用户手动停止。
			if len(priorities) == 0 {
				if !waitFor("gpu-tiers", "所选显卡档位都达不到显存下限，请停止任务后修改档位或下限", 0) {
					finalStatus = "cancelled"
					break
				}
				continue
			}
		} else {
			var storedStatus string
			if err := s.store.Reader().QueryRowContext(taskCtx, "SELECT status FROM racer_tasks WHERE id=?", taskID).Scan(&storedStatus); err != nil {
				if taskCtx.Err() != nil {
					finalStatus = "cancelled"
				} else {
					failureReason = "读取申请任务状态失败。"
				}
				break
			}
			if storedStatus == "cancelled" {
				finalStatus = "cancelled"
				break
			}
		}
		attempt++
		eligible, skipped, loadErr := s.loadEligibleAccountsWithReader(taskCtx, s.store.Reader(), mode, req, &cooldownSkips, emit, attempt, s.cliVacancyCheck(mode, req, continuous))
		if loadErr != nil && continuous != nil {
			attempt--
			if !waitFor("db", "等待数据库恢复，暂时无法加载账号", 0) {
				finalStatus = "cancelled"
				break
			}
			continue
		}
		if loadErr != nil {
			if taskCtx.Err() != nil {
				finalStatus = "cancelled"
			} else {
				failureReason = "加载候选算力账号异常：" + formatProbeError(loadErr)
			}
			break
		}
		for id, reason := range skipped.permissionSkips {
			if permissionSkips[id] != reason {
				delete(capacity.streak, id)
				emit("gpu_skipped", reason, id, "", "", attempt)
			}
		}
		permissionSkips = skipped.permissionSkips
		if continuous != nil {
			inventoryWait, inventoryDelay := continuous.waitingInventory(eligible)
			// 若全部为临时冷却或复核，沿用各自的提醒周期。混合原因仍须在等待提醒中逐一说明。
			onlyTemporary := len(skipped.reasons) == skipped.cooling
			eligible = slices.DeleteFunc(eligible, func(a candidateAccount) bool {
				if reason := continuous.blockReason(a.id); reason != "" {
					skipped.skip(a.alias, reason)
					return true
				}
				return false
			})
			if len(eligible) == 0 {
				attempt--
				key, reason := "accounts", "等待可用账号"
				if onlyTemporary && (continuous.pending() || inventoryWait != "") {
					key, reason = "review", "等待核对，相关账号正在复查实例与计费"
				} else if onlyTemporary && len(skipped.reasons) > 0 {
					key, reason = "cooldown", "等待账号冷却结束"
				} else if len(skipped.deniedIDs) > 0 {
					key = "permissions"
					if len(skipped.deniedIDs) == len(skipped.reasons) {
						reason = "等待账号权限更新"
					}
				}
				delay := continuous.pause(key)
				if inventoryWait != "" {
					reason = inventoryWait
					if inventoryDelay > 0 {
						delay = inventoryDelay
					}
				}
				if len(skipped.reasons) > 0 {
					reason += "。" + strings.Join(skipped.reasons, "。")
				}
				if skipped.nextReady > 0 {
					delay = min(delay, skipped.nextReady)
				}
				delay = continuous.limitDelay(delay)
				if key == "permissions" {
					delay = continuous.refreshPermissions(skipped.deniedIDs, delay)
				}
				if !waitFor(key, reason, delay) {
					finalStatus = "cancelled"
					break
				}
				continue
			}
		}
		if len(eligible) == 0 {
			if skipped.cooling > 0 && (untilSuccess || attempt < req.MaxAttempts) {
				emit("round_waiting", fmt.Sprintf("第 %d 轮：%s。等待下一轮", attempt, strings.Join(skipped.reasons, "。")), "", "", "", attempt)
				if !sleepWithCancel(taskCtx, interval) {
					finalStatus = "cancelled"
					break
				}
				continue
			}
			failureReason = skipped.reason(req.ZeroCUT4)
			break
		}

		// Pro 档（或无 H100 资格）单独指定 G4 时不阻断启动，但按账号每任务发射一次清晰的中文风险提示。
		for _, acc := range eligible {
			if acc.proG4Risk && !proG4RiskHinted[acc.id] && isSingleG4Priority(acc.gpuPriority) {
				proG4RiskHinted[acc.id] = true
				emit("info", fmt.Sprintf(
					"风险提示：账号「%s」为 Pro 订阅档位（或无 H100 资格），单独指定 %s 可能长期无可用库存；任务已放行继续探测，如持续无货建议改用 Pro+/Ultra 账号或补充 L4-24GB / A100-40GB 备选档位。",
					acc.alias, acc.gpuPriority[0]), acc.id, "", "", attempt)
			}
		}

		if continuous != nil && req.MultiRegionEnabled && s.nowUTC().Sub(lastSlotsRefresh) >= regionSlotsRefreshInterval {
			// 不限轮多区域任务（含默认开启补充本机直连）按周期重读代理槽位快照；
			// 仅当查询成功且槽位结构或候选集合发生真实变化时按节点差量驱逐变更/消失的旧拨号器，保留未变节点的健康连接。
			lastSlotsRefresh = s.nowUTC()
			freshRawSlots, refreshErr := s.resolveRegionSlotsChecked(taskCtx, req.MultiRegionEnabled, regionCodes, includeDirect)
			if refreshErr != nil {
				log.Printf("[星穹二代] 抢卡任务 %s 周期刷新代理槽位失败，保留现有健康槽位与拨号器池：%v", taskID, refreshErr)
			} else {
				freshSlots, skippedLoop, loopClosers := filterSelfLoopSlots(freshRawSlots, includeDirect)
				for _, cl := range loopClosers {
					_ = cl()
				}
				for _, lbl := range skippedLoop {
					if !selfLoopNotified[lbl] {
						selfLoopNotified[lbl] = true
						emit("info", fmt.Sprintf("区域 %s 代理出口与服务器本机直连地址一致，已自动去重避免同出口重复探测。", lbl), "", "", lbl, attempt)
					}
				}
				if freshSig := regionSlotsSignature(freshSlots); freshSig != slotsSig {
					syncDialerPoolForRefreshedSlots(dPool, slots, freshSlots)
					slots = freshSlots
					slotsSig = freshSig
					multiRegionActive = req.MultiRegionEnabled && len(slots) > 0
				} else {
					// 槽位指纹未变时不采纳新快照，但必须回收回退路径 PickRegionDialer 预建的拨号器句柄防泄漏。
					for _, sl := range freshSlots {
						for _, c := range sl.Candidates {
							if c.Close != nil {
								_ = c.Close()
							}
						}
					}
				}
			}
		}

		staggerActive := continuous != nil && staggerEnabled && len(eligible) >= 2
		pipelineStart := s.nowUTC()
		var (
			stagger    *staggerScheduler
			initialDec staggerWaveDecision
			targets    []DispatchTarget
		)
		if staggerActive {
			stagger = newStaggerScheduler(
				eligible,
				interval,
				mode,
				priorities,
				pipelineStart,
				s.staggerPipelineWindow,
				staggerCursor,
				staggerEMA,
				staggerEMASamples,
			)
			stagger.restoreReadyTimes(staggerNextReady, pipelineStart)
			initialDec = stagger.nextWave(pipelineStart, func(string) bool { return true })
			breaker.setWaveScale(max(1, initialDec.totalWaves))
			if multiRegionActive && len(initialDec.picked) > 0 {
				targets, regionCursor = planRegionDispatchWithBreakerForRound(initialDec.picked, slots, concurrency, regionCursor, breaker, attempt, pipelineStart)
			}
		} else {
			breaker.setWaveScale(1)
			if multiRegionActive {
				targets, regionCursor = planRegionDispatchWithBreakerForRound(eligible, slots, concurrency, regionCursor, breaker, attempt, s.nowUTC())
			}
		}
		staggerWaitingInitial := staggerActive && len(initialDec.picked) == 0 && initialDec.wait > 0
		if len(targets) == 0 && !staggerWaitingInitial && includeDirect && continuous != nil && breaker.isTripped(hardwareDirect, s.nowUTC()) {
			attempt--
			delay := breaker.hardware[hardwareDirect].until.Sub(s.nowUTC())
			if earliest := nextProxyRetry(slots, breaker, s.nowUTC()); earliest > 0 && earliest < delay {
				delay = earliest
			}
			if !waitFor("hardware", "显卡测量失败，等待可用出口", delay) {
				finalStatus = "cancelled"
				break
			}
			continue
		}
		if len(targets) == 0 && !staggerWaitingInitial && !includeDirect && continuous != nil {
			attempt--
			delay := continuous.pause("proxy")
			if earliest := nextProxyRetry(slots, breaker, s.nowUTC()); earliest > 0 {
				delay = earliest
			}
			// 禁直连全代理冷却时等待时长封顶为槽位刷新周期，确保运行期间新增或恢复的代理节点在 60 秒内及时切入。
			if delay > regionSlotsRefreshInterval {
				delay = regionSlotsRefreshInterval
			}
			if !waitFor("proxy", "等待可用代理，所选地区暂时没有可用出口", delay) {
				finalStatus = "cancelled"
				break
			}
			if freshRawSlots, refreshErr := s.resolveRegionSlotsChecked(taskCtx, req.MultiRegionEnabled, regionCodes, includeDirect); refreshErr != nil {
				log.Printf("[星穹二代] 抢卡任务 %s 代理等待后刷新槽位失败，保留现有槽位等待重试：%v", taskID, refreshErr)
			} else {
				freshSlots, skippedLoop, loopClosers := filterSelfLoopSlots(freshRawSlots, includeDirect)
				for _, cl := range loopClosers {
					_ = cl()
				}
				for _, lbl := range skippedLoop {
					if !selfLoopNotified[lbl] {
						selfLoopNotified[lbl] = true
						emit("info", fmt.Sprintf("区域 %s 代理出口与服务器本机直连地址一致，已自动去重避免同出口重复探测。", lbl), "", "", lbl, attempt)
					}
				}
				if freshSig := regionSlotsSignature(freshSlots); freshSig != slotsSig {
					syncDialerPoolForRefreshedSlots(dPool, slots, freshSlots)
					slots = freshSlots
					multiRegionActive = req.MultiRegionEnabled && len(slots) > 0
					slotsSig = freshSig
				} else {
					for _, sl := range freshSlots {
						for _, c := range sl.Candidates {
							if c.Close != nil {
								_ = c.Close()
							}
						}
					}
				}
			}
			lastSlotsRefresh = s.nowUTC()
			continue
		}
		if len(targets) == 0 && !staggerWaitingInitial && !includeDirect {
			failureReason = "所选地区当前没有可用代理，已按设置停止申请。请在「代理节点池」检查线路，或重新选择可用地区。"
			break
		}
		if len(targets) == 0 && !staggerWaitingInitial {
			directAccounts := eligible
			if stagger != nil {
				directAccounts = initialDec.picked
			}
			for _, acc := range directAccounts {
				targets = append(targets, DispatchTarget{Account: acc})
			}
		}

		if continuous != nil {
			continuous.lastWait = ""
		}
		// 错峰新一轮开窗全员尚在冷却时，不白耗轮次计数也不输出空目标派发日志，直接交由波次定时器唤醒发车。
		if staggerWaitingInitial {
			attempt--
		}
		roundStarted = time.Now().UTC()
		formatRouteSummary := func(waveTargets []DispatchTarget) string {
			routeSummaries := make([]string, 0, min(len(waveTargets), 4))
			for i, tg := range waveTargets {
				if i >= 4 {
					routeSummaries = append(routeSummaries, fmt.Sprintf("等共 %d 路", len(waveTargets)))
					break
				}
				channel := "服务器直连"
				if tg.Slot != nil && !tg.Slot.IsDirect {
					channel = tg.Slot.DisplayLabel()
				}
				routeSummaries = append(routeSummaries, fmt.Sprintf("%s·%s → %s", tg.Account.alias, channel, tg.Account.gpuPriority[0]))
			}
			return strings.Join(routeSummaries, " / ")
		}
		if !staggerWaitingInitial {
			if stagger != nil {
				emit("probe", fmt.Sprintf("第 %d 轮（错峰第 %d/%d 波，波距约 %s）：派发 %d 路申请（%s）",
					attempt, initialDec.waveSlot, initialDec.totalWaves, formatWaveStepCN(initialDec.step), len(targets), formatRouteSummary(targets)),
					"", "", "", attempt)
			} else {
				emit("probe", fmt.Sprintf("第 %d 轮：派发 %d 路申请（%s）", attempt, len(targets), formatRouteSummary(targets)), "", "", "", attempt)
			}
		}

		roundCtx, roundCancel := context.WithCancel(taskCtx)
		cancelPending = roundCancel
		chanTargets := len(targets)
		if stagger != nil {
			chanTargets = max(chanTargets, len(eligible)*max(1, concurrency))
		}
		outcomeCh := make(chan probeOutcome, chanTargets*(3+2*len(cards))+16)
		var wg sync.WaitGroup
		usedBySlotAcc := make(map[string]map[string]struct{})
		accWaveConcurrent := make(map[string]bool, len(eligible))
		dispatchedTargets := make([]DispatchTarget, 0, chanTargets)
		remaining, pendingReleases := 0, 0
		roundCancelledPeers := 0
		roundCancelled := false
		roundBlockedAccounts := make(map[string]bool)
		roundGatedAccounts := make(map[string]bool)
		prepareHandled := make(map[string]bool)
		accInFlight := make(map[string]int)
		accPendingReleases := make(map[string]int)
		accUnconfirmedInRound := make(map[string]bool)
		staggerWindowIneligible := make(map[string]bool)
		type deferredProxyIdleInfo struct {
			alias      string
			region     string
			nodeName   string
			skipRounds int
			attempt    int
		}
		deferredProxyIdle := make(map[string][]deferredProxyIdleInfo)
		var inFlightWorkers atomic.Int32
		var roundWon atomic.Bool
		var preparations sync.Map
		var roundRecheckBlocked sync.Map
		var webRound *WebRound
		var interrupted map[string]bool
		if continuous != nil {
			webRound = &WebRound{}
		}

		// flushDeferredProxyIdle 仅在同账号本轮全部在途探测与异步降级释卡均结束后统一收口：
		// 1）若同账号已被选定为本轮胜卡，或全部在途/释卡结束后已无未闭合线索，逐条补发坏节点熔断日志，绝不误写 Isolated=true 污损检查点或误冻降级卡 94 秒；
		// 2）仅当仍真实残留未闭合线索且未进待核对分支时，再按原语义隔离复查。
		flushDeferredProxyIdle := func(accID string) {
			if continuous == nil || accID == "" || accInFlight[accID] > 0 || accPendingReleases[accID] > 0 {
				return
			}
			infos, ok := deferredProxyIdle[accID]
			if !ok || len(infos) == 0 {
				return
			}
			delete(deferredProxyIdle, accID)
			if accUnconfirmedInRound[accID] {
				return
			}
			isWinnerAcc := winner != nil && winner.account.id == accID
			if isWinnerAcc || !continuous.hasOpenClaims(accID) {
				for _, info := range infos {
					if info.nodeName != "" {
						if info.skipRounds > 0 {
							emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」断流且已连续三次核清无新增，已熔断冷却（至少跳过 %d 轮），账号不冻结继续探测。",
								info.region, info.nodeName, info.skipRounds), accID, "", info.region, info.attempt)
						} else {
							emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」断流且已连续三次核清无新增，已熔断冷却，账号不冻结继续探测。",
								info.region, info.nodeName), accID, "", info.region, info.attempt)
						}
					} else {
						emit("probe_error", fmt.Sprintf("账号「%s」代理中断，已连续三次核对未见新增实例或计费，账号不冻结继续下轮。", info.alias),
							accID, "", info.region, info.attempt)
					}
				}
				return
			}
			continuous.isolate(accID, time.Time{})
			lastInfo := infos[len(infos)-1]
			emit("account_isolated", fmt.Sprintf("账号「%s」代理中断，已连续三次核对未见新增实例或计费，后台再复查一轮后自动恢复。", lastInfo.alias),
				accID, "", lastInfo.region, lastInfo.attempt)
		}

		// 退卡不能阻塞首胜取消或其他出口的回执。所有释放结束后才保存任务终态。
		reap := func(card *AllocateResult, kind, reason string, downgradeReclaim bool) {
			pendingReleases++
			if card != nil && card.AccountID != "" {
				accPendingReleases[card.AccountID]++
			}
			if stagger != nil && card != nil && card.AccountID != "" {
				stagger.noteReleaseStart(card.AccountID)
			}
			snapStarted := roundStarted
			if snapStarted.IsZero() {
				snapStarted = taskStarted
			}
			isDowngrade := downgradeReclaim || kind == "downgrade_rejected"
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if rec := recover(); rec != nil {
						log.Printf("[星穹二代] 任务 %s 异步退卡协程异常已恢复：%v", taskID, rec)
						outcomeCh <- probeOutcome{released: &releaseOutcome{card: card, kind: kind, reason: reason, verified: false, releaseErr: fmt.Errorf("退卡协程异常：%v", rec)}}
					}
				}()
				ok, localErr, relErr := releaseAllocatedIn(taskCtx, snapStarted, card, false, isDowngrade)
				outcomeCh <- probeOutcome{released: &releaseOutcome{card: card, kind: kind, reason: reason, verified: ok, localErr: localErr, releaseErr: relErr}}
			}()
		}
		launchTarget := func(target DispatchTarget, waveAttempt int, concurrentCLI bool) bool {
			// 本轮一旦由首胜协程取消、出现待核对告警、同伴刚报断流/不完整回执或该账号已在本轮触发限流冷却，
			// 前置严禁再派发任何备胎协程，避免冗余拨号与日志自相矛盾。
			_, peerRechecking := roundRecheckBlocked.Load(target.Account.id)
			if roundCancelled || roundWon.Load() || roundCtx.Err() != nil || taskCtx.Err() != nil ||
				roundBlockedAccounts[target.Account.id] || peerRechecking || (webRound != nil && webRound.Blocked(target.Account.id)) ||
				(continuous == nil && cleanupWarning != "") || (continuous != nil && continuous.blocked(target.Account.id)) {
				return false
			}
			remaining++
			accInFlight[target.Account.id]++
			inFlightWorkers.Add(1)
			probedAccounts[target.Account.id] = true
			dispatchedTargets = append(dispatchedTargets, target)
			if stagger != nil {
				stagger.noteTargetStart(target.Account.id, s.nowUTC())
			}
			if target.Slot != nil && target.Candidate != nil {
				key := target.Account.id + "|" + target.Slot.RegionCode
				if usedBySlotAcc[key] == nil {
					usedBySlotAcc[key] = make(map[string]struct{})
				}
				usedBySlotAcc[key][target.Candidate.NodeID] = struct{}{}
			}
			wg.Add(1)
			go func(tg DispatchTarget, waveAttempt int, concurrentCLI bool) {
				defer wg.Done()
				cards := tg.Account.accelerators
				workerDone := false
				finishWorker := func() int32 {
					if !workerDone {
						workerDone = true
						return inFlightWorkers.Add(-1)
					}
					return inFlightWorkers.Load()
				}
				defer finishWorker()
				sentEntered := false
				sentFinal := false
				defer func() {
					if rec := recover(); rec != nil {
						log.Printf("[星穹二代] 任务 %s 账号 %s 探测协程异常已恢复：%v", taskID, tg.Account.id, rec)
						if !sentFinal {
							finishWorker()
							outcomeCh <- probeOutcome{attempt: waveAttempt, target: tg, invoked: sentEntered, err: fmt.Errorf("探测协程内部异常：%v", rec)}
						}
					}
				}()

				lease, dialerGen, dialErr := dPool.acquireLeaseWithGen(roundCtx, tg.Candidate)
				if lease != nil {
					defer lease.release()
				}
				var dial DialFunc
				if lease != nil {
					dial = lease.dial
				}
				if dialErr != nil {
					reason := "出口连接未就绪，尚未发起申请"
					if roundCtx.Err() != nil {
						reason = "出口连接时本轮已取消，尚未发起申请"
					}
					finishWorker()
					outcomeCh <- probeOutcome{attempt: waveAttempt, target: tg, step: &AllocationAttempt{
						Outcome: "skipped", Accelerator: cards[0], Position: 1, Total: len(cards), Remaining: cards[1:], Detail: reason,
					}}
					sentFinal = true
					outcomeCh <- probeOutcome{attempt: waveAttempt, target: tg, err: dialErr, dialStageErr: true, dialerGen: dialerGen, reportedAttempts: true}
					return
				}
				allocReq := AllocateRequest{
					Shutdown:       s.shutdownContext(),
					ConcurrentCLI:  concurrentCLI,
					ZeroCUT4:       req.ZeroCUT4,
					IsDirect:       req.ZeroCUT4,
					AccountID:      tg.Account.id,
					AccountAlias:   tg.Account.alias,
					AccountTier:    tg.Account.tier,
					GPUPriority:    slices.Clone(tg.Account.gpuPriority),
					MinVRAMGB:      req.MinVRAMGB,
					AttemptIndex:   waveAttempt,
					CLIBackoffMode: req.CLIBackoffMode,
					Mode:           mode,
				}
				// 逐卡回执与最终结果共用通道，只有调度协程写日志；同一出口的序号和先后次序保持一致。
				// 拆分 reportedAttempts（日志去重）与 upstreamReceipt（仅真实收到谷歌上游 HTTP 状态或明确无货/分配回执才置真）。
				reportedAttempts, upstreamReceipt, slowRoute := false, false, false
				capacityReceipts := 0
				allocReq.OnAttempt = func(step AllocationAttempt) {
					reportedAttempts = true
					if step.HTTPStatus > 0 || step.Outcome == "no_capacity" || step.Outcome == "allocated" {
						upstreamReceipt = true
					}
					slowRoute = slowRoute || step.SlowRoute
					if step.Outcome == "no_capacity" {
						capacityReceipts++
					}
					outcomeCh <- probeOutcome{attempt: waveAttempt, target: tg, step: &step}
				}
				if tg.Slot != nil {
					allocReq.RegionCode = tg.Slot.RegionCode
					allocReq.RegionLabel = tg.Slot.DisplayLabel()
					allocReq.IsDirect = tg.Slot.IsDirect
				}
				if tg.Candidate != nil {
					allocReq.CandidateID = tg.Candidate.NodeID
					allocReq.RouteLatencyMs = tg.Candidate.LatencyMs
					allocReq.DialContext = dial
				}
				if err := roundCtx.Err(); err != nil {
					finishWorker()
					outcomeCh <- probeOutcome{attempt: waveAttempt, target: tg, err: err, dialerGen: dialerGen, step: &AllocationAttempt{Outcome: "skipped", Accelerator: cards[0], Position: 1, Total: len(cards), Remaining: cards[1:], Detail: "已有其他出口完成或本轮已取消"}}
					sentFinal = true
					outcomeCh <- probeOutcome{attempt: waveAttempt, target: tg, err: err, dialerGen: dialerGen, reportedAttempts: true}
					return
				}
				sentEntered = true
				outcomeCh <- probeOutcome{attempt: waveAttempt, entered: true}
				var res *AllocateResult
				var err error
				prepareStageErr := false
				if continuous != nil {
					id := tg.Account.id
					action, _ := preparations.LoadOrStore(id, sync.OnceValue(func() error { return continuous.prepare(roundCtx, id) }))
					err = action.(func() error)()
					if err != nil {
						prepareStageErr = true
					}
					allocReq.WebRound = webRound
					allocReq.ReviewBaseline = continuous.request(id).Baseline
					allocReq.OnReviewClaim = func(x ReviewClaim) error {
						if !allocReq.IsDirect {
							x.ExitID = allocReq.CandidateID
						}
						// 同账号本轮已有不完整回执、同伴刚返回代理断流/待核对或账号已进入隔离复查时，
						// 在同一把 c.mu 锁内原子拦截未发出新申请并返回 ErrAccountRechecking，仅放行已有线索的补写或闭合。
						_, peerRechecking := roundRecheckBlocked.Load(id)
						return continuous.claimForRound(id, x, webRound.Blocked(id) || peerRechecking)
					}
					if b := allocReq.ReviewBaseline; err == nil && tg.Account.requireVacantCLI {
						if !tg.Account.vacantSnapshot(b) {
							prepareStageErr = true
							if b != nil && b.Owner != tg.Account.vacancyOwner {
								err = errVacancyChangedOwner
								if continuous.dueAlert("owner:" + id) {
									s.warnVacancyOwner(roundCtx, id)
								}
							} else {
								err = errVacancyOccupied
							}
						} else {
							continuous.resetVacancyBackoff(id)
						}
					}
					if err == nil && continuous.blocked(id) {
						prepareStageErr = true
						err = context.Canceled
					}
				}
				allocStarted := s.nowUTC()
				if err == nil {
					allocStarted = s.nowUTC()
					res, err = s.allocator.Allocate(roundCtx, allocReq)
					if continuous != nil && err != nil && (errors.Is(err, colab.ErrCLIProxyIdle) || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed)) {
						roundRecheckBlocked.Store(tg.Account.id, true)
					}
				}
				out := probeOutcome{
					attempt:            waveAttempt,
					target:             tg,
					res:                res,
					err:                err,
					prepareStageErr:    prepareStageErr,
					dialerGen:          dialerGen,
					invoked:            true,
					reportedAttempts:   reportedAttempts,
					upstreamReceipt:    upstreamReceipt,
					slowRoute:          slowRoute,
					allCardsNoCapacity: capacityReceipts == len(cards),
					startedAt:          allocStarted,
				}
				owned := err == nil && res != nil && res.AccountID == tg.Account.id && strings.TrimSpace(res.ColabEndpoint) != ""
				if owned {
					webRound.Assigned(tg.Account.id, res.ColabEndpoint)
					out.rejection = allocationRejection(priorities, req.MinVRAMGB, res)
				}
				stillInFlight := finishWorker()
				won := owned && out.rejection == "" && roundWon.CompareAndSwap(false, true)
				if won {
					out.wonRound = true
					if stillInFlight > 0 {
						out.cancelledAtWin = int(stillInFlight)
					}
				}
				// 回执先入队，随后直接取消。即使主循环正在发布日志或更新冷却，也不能再派新申请。
				sentFinal = true
				outcomeCh <- out
				if owned && out.rejection == "" {
					roundCancel()
				}
			}(target, waveAttempt, concurrentCLI)
			return true
		}

		launchOrderedTargets := func(waveTargets []DispatchTarget, waveAttempt int) {
			waveByAcc := make(map[string]int, len(waveTargets))
			for _, tg := range waveTargets {
				waveByAcc[tg.Account.id]++
			}
			for _, tg := range waveTargets {
				accWaveConcurrent[tg.Account.id] = tg.Account.nativeCLI && waveByAcc[tg.Account.id] > 1 && !req.ZeroCUT4
			}
			// 同轮并发起飞时第 1 轮优先启动直连与低延迟出口，后续轮次按账号轻量旋转多区域顺序，
			// 使同号在异步限流配额下轮流覆盖各出口区域而不死磕首区域。
			launchOrder := orderTargetsForLaunch(waveTargets, accRegionRotation)
			for _, tg := range launchOrder {
				launchTarget(tg, waveAttempt, accWaveConcurrent[tg.Account.id])
			}
		}
		launchOrderedTargets(targets, attempt)

		roundNoCapacity := make(map[string]bool) // 账号 -> 本轮是否均已确认无卡
		type allocationKey struct{ accountID, endpoint string }
		acknowledged := make(map[allocationKey]bool)

		staggerDraining := stagger == nil
		var waveTimer *time.Timer
		var waveTimerC <-chan time.Time
		var waveDeadline time.Time
		stopWaveTimer := func() {
			if waveTimer != nil {
				waveTimer.Stop()
				waveTimer = nil
			}
			waveTimerC = nil
			waveDeadline = time.Time{}
		}
		armWaveTimer := func(d time.Duration) {
			if d < 0 {
				d = 0
			}
			targetAt := s.nowUTC().Add(d)
			if waveTimer != nil && !waveDeadline.IsZero() {
				diff := targetAt.Sub(waveDeadline)
				if diff < 0 {
					diff = -diff
				}
				if diff < 50*time.Millisecond {
					return
				}
				waveTimer.Stop()
			}
			waveDeadline = targetAt
			waveTimer = time.NewTimer(d)
			waveTimerC = waveTimer.C
		}
		defer stopWaveTimer()

		canStaggerDispatch := func(accID string) bool {
			if staggerWindowIneligible[accID] {
				return false
			}
			if roundBlockedAccounts[accID] {
				return false
			}
			if _, peerRechecking := roundRecheckBlocked.Load(accID); peerRechecking {
				return false
			}
			if webRound != nil && webRound.Blocked(accID) {
				return false
			}
			if continuous != nil && continuous.blocked(accID) {
				return false
			}
			return true
		}
		planWaveTargets := func(waveAccounts []candidateAccount, waveAttempt int, now time.Time) []DispatchTarget {
			var planned []DispatchTarget
			if multiRegionActive {
				planned, regionCursor = planRegionDispatchWithBreakerForRound(waveAccounts, slots, concurrency, regionCursor, breaker, waveAttempt, now)
			}
			if len(planned) == 0 && !includeDirect {
				return nil
			}
			if len(planned) == 0 && includeDirect && continuous != nil && breaker.isTripped(hardwareDirect, now) {
				return nil
			}
			if len(planned) == 0 {
				for _, acc := range waveAccounts {
					planned = append(planned, DispatchTarget{Account: acc})
				}
			}
			return planned
		}
		onStaggerAccountIdle := func(accID string) {
			if stagger == nil || accID == "" {
				return
			}
			if noCap, seen := roundNoCapacity[accID]; seen {
				if acc, ok := stagger.accountByID(accID); ok {
					capacity.update([]candidateAccount{acc}, map[string]bool{accID: noCap}, func(account candidateAccount, rounds int) {
						emit("no_capacity_hint", buildNoCapacityHintMessage(account, rounds), account.id, "", "", attempt)
					})
				}
				delete(roundNoCapacity, accID)
			}
			if roundWon.Load() || roundCancelled {
				return
			}
			cleanWeb := webRound.finishAccount(accID, continuous)
			if cleanWeb {
				// 账号本波全部在途与释放结束后，无论当前是否仍在短冷却，均须立即清理本波准备缓存与已用节点表，
				// 避免 30 秒短冷却到期重派时复用旧 sync.OnceValue 缓存零网络复读旧错、假递增隔离并拖慢整轮。
				preparations.Delete(accID)
				delete(prepareHandled, accID)
				prefix := accID + "|"
				for k := range usedBySlotAcc {
					if strings.HasPrefix(k, prefix) {
						delete(usedBySlotAcc, k)
					}
				}
				// 无未闭合线索时收窄并解除本轮临时阻塞标记（真实限流/授权/隔离由 continuous.blocked 持续拦截），
				// 避免方案 B 三次核清的账号被白白冻结整段 3 分钟错峰窗口。
				if !continuous.hasOpenClaims(accID) {
					roundRecheckBlocked.Delete(accID)
					delete(roundBlockedAccounts, accID)
					delete(roundGatedAccounts, accID)
				}
			}
			if !cleanWeb || !canStaggerDispatch(accID) {
				continuous.startReviews()
			}
		}
		stepStaggerWave := func() {
			if stagger == nil || staggerDraining {
				return
			}
			now := s.nowUTC()
			if roundWon.Load() || roundCancelled || roundCtx.Err() != nil || taskCtx.Err() != nil || s.IsShuttingDown() || !now.Before(stagger.deadline()) {
				staggerDraining = true
				stopWaveTimer()
				return
			}
			for {
				dec := stagger.nextWave(now, canStaggerDispatch)
				if dec.noUsable {
					staggerDraining = true
					stopWaveTimer()
					return
				}
				if len(dec.picked) > 0 {
					// 3 分钟错峰窗口内发波前按主键复核账号活跃资格与持卡占用，立即踢出已停用/冻结/持卡账号。
					activePicked := make([]candidateAccount, 0, len(dec.picked))
					for _, acc := range dec.picked {
						if !s.isAccountEligibleForStaggerWave(taskCtx, mode, acc.id, req.ZeroCUT4, len(req.AccountIDs) > 0) {
							staggerWindowIneligible[acc.id] = true
							continue
						}
						activePicked = append(activePicked, acc)
					}
					if len(activePicked) == 0 {
						continue
					}
					attempt++
					waveAttempt := attempt
					breaker.setWaveScale(max(1, dec.totalWaves))
					waveTargets := planWaveTargets(activePicked, waveAttempt, now)
					if len(waveTargets) == 0 {
						attempt--
						staggerDraining = true
						stopWaveTimer()
						return
					}
					emit("probe", fmt.Sprintf("第 %d 轮（错峰第 %d/%d 波，波距约 %s）：派发 %d 路申请（%s）",
						waveAttempt, dec.waveSlot, dec.totalWaves, formatWaveStepCN(dec.step), len(waveTargets), formatRouteSummary(waveTargets)),
						"", "", "", waveAttempt)
					launchOrderedTargets(waveTargets, waveAttempt)
					now = s.nowUTC()
					if !now.Before(stagger.deadline()) {
						staggerDraining = true
						stopWaveTimer()
						return
					}
					continue
				}
				if dec.wait > 0 {
					remToDeadline := stagger.deadline().Sub(now)
					if remToDeadline <= 0 {
						staggerDraining = true
						stopWaveTimer()
						return
					}
					armWaveTimer(min(dec.wait, remToDeadline))
					return
				}
				if remToDeadline := stagger.deadline().Sub(now); remToDeadline > 0 && continuous != nil {
					if wakeCool := continuous.limitDelay(remToDeadline); wakeCool > 0 && wakeCool < remToDeadline {
						armWaveTimer(wakeCool)
						return
					}
				}
				stopWaveTimer()
				if remaining == 0 && pendingReleases == 0 {
					staggerDraining = true
				}
				return
			}
		}

		processTargetOutcome := func(out probeOutcome, outAttempt int) {
			regionLabel := ""
			if out.target.Slot != nil {
				regionLabel = out.target.Slot.DisplayLabel()
			}

			if out.err != nil && isUnproxiedPrepareErr(out.err) {
				// 未经区域代理的账号准备阶段限流/鉴权错（跨组契约 M01-04）：
				// 延迟到主循环收下回执后再解包判定，既避免工作协程在 finishWorker 前触发错误链 Unwrap，
				// 又保证后续 prepareHandled 去重与禁止洗白代理分支一致生效。
				out.prepareStageErr = true
			}
			if out.target.Account.id != "" && !(out.prepareStageErr && errors.Is(out.err, context.Canceled)) {
				// 分配器可对预检失败与创建失败返回同一错误；有逐卡明细时，统计只认实际创建回执；
				// 准备阶段已被同轮冷却/隔离取消的未发车回执不污染连续无货统计。
				isNoCap := isNoCapacityErr(out.err) && (!out.reportedAttempts || out.allCardsNoCapacity)
				if prev, seen := roundNoCapacity[out.target.Account.id]; !seen {
					roundNoCapacity[out.target.Account.id] = isNoCap
				} else {
					roundNoCapacity[out.target.Account.id] = prev && isNoCap
				}
			}
			if continuous != nil && out.invoked {
				id := out.target.Account.id
				if issue := inventoryIssue(out.err); issue != "" {
					failures, first := continuous.deferInventory(id, issue)
					if first {
						reason := fmt.Sprintf("账号「%s」%s", out.target.Account.alias, failures.message())
						emit("round_waiting", fmt.Sprintf("%s，%d 秒后复查。", reason, int(failures.delay().Seconds())), id, "", regionLabel, outAttempt)
						notifyInventory(id, out.target.Account.alias, failures)
					}
					return
				}
				// 只有本轮 prepare 预检真正成功读通清单与用量（且非申请前预检失败、非同伴未拨号跳过、非核清取消），
				// 才允许清除此前的库存/用量隔离并广播恢复事件。
				if !out.prepareStageErr && !errors.Is(out.err, context.Canceled) && !errors.Is(out.err, colab.ErrAllocationPreflight) && !isPeerPreflightSkipped(out.err) && !isVerifiedNoExtra(out.err) && continuous.clearInventory(id) {
					emit("account_resumed", "已恢复读取账号清单与用量。", id, "", regionLabel, outAttempt)
				}
			}
			if out.err != nil {
				if isPeerPreflightSkipped(out.err) {
					// 同批首路预检失败导致非首路未拨号跳过：不冷却账号、不发等待告警、
					// 不累加限流统计、不熔断也不标代理健康，保障首路故障后的同国备胎热切；
					// 若尝试观测器已通过 OnAttempt 输出 skipped 明细，则不再重复补发第二条 gpu_skipped。
					if !out.reportedAttempts {
						emit("gpu_skipped", "同批首个出口预检未通过，本出口未拨号跳过。", out.target.Account.id, "", regionLabel, outAttempt)
					}
					return
				}
				if out.prepareStageErr && !errors.Is(out.err, context.Canceled) {
					// 同一账号多路并发共享一次 continuous.prepare 或空置预检失败，每账号每轮只处理一次，
					// 防止 cooldownSkips/unconfirmed/告警按并发路数虚增 N 倍，且严禁洗白未拨号的代理节点。
					if prepareHandled[out.target.Account.id] {
						return
					}
					prepareHandled[out.target.Account.id] = true
				}
				if req.ZeroCUT4 {
					failureReason = SanitizeErrorText(out.err.Error(), 280)
				}
				if continuous != nil && errors.Is(out.err, errVacancyChangedOwner) {
					id := out.target.Account.id
					roundBlockedAccounts[id] = true
					continuous.cooldown(id, 30*time.Minute)
					reason := fmt.Sprintf("账号「%s」%s，已暂停该账号申请，请使用旧账号在 Colab 管理会话核对。", out.target.Account.alias, changedOwner)
					emit("account_isolated", reason, id, "", regionLabel, outAttempt)
					if continuous.dueAlert("vacancy-owner:" + id) {
						emit("review_alert", reason, id, "", regionLabel, outAttempt)
					}
					return
				}
				if continuous != nil && errors.Is(out.err, errVacancyOccupied) {
					id := out.target.Account.id
					roundBlockedAccounts[id] = true
					delay := continuous.nextVacancyBackoff(id)
					continuous.cooldown(id, delay)
					emit("round_waiting", fmt.Sprintf("账号「%s」%s，%d 秒后复查。", out.target.Account.alias, errVacancyOccupied.Error(), int(delay.Seconds())), id, "", regionLabel, outAttempt)
					return
				}
				if continuous != nil && errors.Is(out.err, ErrAccountRechecking) {
					emitFinal("gpu_skipped", "同账号本轮有创建回执不完整，等待核对，本次申请未发出。", out.target.Account.id, "", regionLabel, outAttempt)
					return
				}
				if continuous != nil && errors.Is(out.err, colab.ErrAllocationSuspended) {
					emitFinal("gpu_skipped", "任务挂起中，本次申请未发出。", out.target.Account.id, "", regionLabel, outAttempt)
					return
				}
				if continuous != nil && errors.Is(out.err, colab.ErrAllocationPreflight) {
					id := out.target.Account.id
					// 此错误只允许在登记创建之前返回。同批其他出口已隔离的线索仍由原复核流程处理。
					if !continuous.blocked(id) {
						continuous.cooldown(id, 30*time.Second)
						reason := fmt.Sprintf("账号「%s」暂时无法确认派发前的清单或用量，本次未申请，30 秒后重新核对。", out.target.Account.alias)
						emit("round_waiting", reason, id, "", regionLabel, outAttempt)
						if continuous.dueAlert("preflight:" + id) {
							emit("racer_wait_alert", reason, id, "", regionLabel, outAttempt)
						}
					}
					return
				}
				if continuous != nil && errors.Is(out.err, colab.ErrAllocationClaimBusy) {
					continuous.cooldown(out.target.Account.id, continuous.pause("db"))
					emit("round_waiting", "等待数据库恢复，创建许可尚未保存，本次未申请。", out.target.Account.id, "", regionLabel, outAttempt)
					return
				}
				if errors.Is(out.err, colab.ErrRuntimeCleanupUnconfirmed) {
					roundBlockedAccounts[out.target.Account.id] = true
					accUnconfirmedInRound[out.target.Account.id] = true
					// 代理转发后断流且复核未通过落入待核对分支时，同步熔断坏代理并驱逐坏拨号器，
					// 避免后续轮次其他健康账号继续踩中同一坏节点。
					if isProxyFailedErr(out.err) {
						if c := out.target.Candidate; c != nil && !c.IsDirect && !roundCancelled && roundCtx.Err() == nil && taskCtx.Err() == nil {
							_, newlyTripped := breaker.trip(c.NodeID, out.target.Slot, outAttempt, out.dialerGen, s.nowUTC())
							if newlyTripped || out.dialerGen > 0 {
								dPool.evict(c.NodeID, out.dialerGen)
							}
						}
					}
					// The provider may still be provisioning a billable runtime. Do not
					// start another attempt until the original ID has been reconciled.
					recordUnconfirmed(fmt.Sprintf("账号「%s」：%s", out.target.Account.alias, out.err), out.target.Account.id, "", regionLabel)
					return
				}
				if errors.Is(out.err, colab.ErrCLIProxyIdle) {
					if continuous != nil {
						id := out.target.Account.id
						roundBlockedAccounts[id] = true
						// 断流的代理出口立即进入时间 + 轮数双门槛熔断冷却并驱逐坏拨号器，后续轮次真实跳过坏节点。
						skipRounds := 0
						if c := out.target.Candidate; c != nil && !c.IsDirect && !roundCancelled && roundCtx.Err() == nil && taskCtx.Err() == nil {
							_, newlyTripped := breaker.trip(c.NodeID, out.target.Slot, outAttempt, out.dialerGen, s.nowUTC())
							skipRounds = breaker.skipRoundsFor(c.NodeID)
							if newlyTripped || out.dialerGen > 0 {
								dPool.evict(c.NodeID, out.dialerGen)
							}
						}
						// 若该账号已无未闭合线索（官方命令行批组已连续三次核清且应用层已闭合线索）：
						// 按方案 B（极致提速）跳过冗余二次 94 秒隔离，直接继续下轮并由下轮开场预检兜底；
						// 若同账号仍有在途出口或在途异步降级释卡，推迟至全部在途出口与释卡回齐后再复判。
						if !continuous.hasOpenClaims(id) && accPendingReleases[id] == 0 {
							if c := out.target.Candidate; c != nil && !c.IsDirect {
								if skipRounds > 0 {
									emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」断流且已连续三次核清无新增，已熔断冷却（至少跳过 %d 轮），账号不冻结继续探测。",
										regionLabel, c.NodeName, skipRounds), id, "", regionLabel, outAttempt)
								} else {
									emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」断流且已连续三次核清无新增，已熔断冷却，账号不冻结继续探测。",
										regionLabel, c.NodeName), id, "", regionLabel, outAttempt)
								}
							} else {
								emit("probe_error", fmt.Sprintf("账号「%s」代理中断，已连续三次核对未见新增实例或计费，账号不冻结继续下轮。", out.target.Account.alias),
									id, "", regionLabel, outAttempt)
							}
							return
						}
						if (accInFlight[id] > 0 || accPendingReleases[id] > 0) && !accUnconfirmedInRound[id] {
							nodeName := ""
							if c := out.target.Candidate; c != nil && !c.IsDirect {
								nodeName = c.NodeName
							}
							deferredProxyIdle[id] = append(deferredProxyIdle[id], deferredProxyIdleInfo{
								alias:      out.target.Account.alias,
								region:     regionLabel,
								nodeName:   nodeName,
								skipRounds: skipRounds,
								attempt:    outAttempt,
							})
							return
						}
						if winner != nil && winner.account.id == id {
							return
						}
						continuous.isolate(id, time.Time{})
						emit("account_isolated", fmt.Sprintf("账号「%s」代理中断，已连续三次核对未见新增实例或计费，后台再复查一轮后自动恢复。", out.target.Account.alias),
							id, "", regionLabel, outAttempt)
						return
					}
					// 有限轮数模式下代理断流且已三次核清无新增：按坏代理熔断驱逐并尝试热切同国备胎，不误报「探测被提前中断」。
					if roundCancelled || roundCtx.Err() != nil || taskCtx.Err() != nil {
						return
					}
					if c := out.target.Candidate; c != nil && !c.IsDirect {
						now := s.nowUTC()
						_, newlyTripped := breaker.trip(c.NodeID, out.target.Slot, outAttempt, out.dialerGen, now)
						if newlyTripped || out.dialerGen > 0 {
							dPool.evict(c.NodeID, out.dialerGen)
						}
						if out.target.Slot != nil && !isNoFailover(out.err) {
							usedKey := out.target.Account.id + "|" + out.target.Slot.RegionCode
							if backup := breaker.pickCandidateForRound(*out.target.Slot, usedBySlotAcc[usedKey], outAttempt, now); backup != nil {
								nextTarget := DispatchTarget{Account: out.target.Account, Slot: out.target.Slot, Candidate: backup}
								if launchTarget(nextTarget, outAttempt, accWaveConcurrent[out.target.Account.id]) {
									emit("region_failover",
										fmt.Sprintf("区域 %s 代理「%s」断流且已核清无新增，已熔断并立即热切同国备胎「%s」",
											regionLabel, c.NodeName, backup.NodeName),
										out.target.Account.id, "", regionLabel, outAttempt)
								}
								return
							}
						}
						emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」断流且已核清无新增，已熔断冷却",
							regionLabel, c.NodeName),
							out.target.Account.id, "", regionLabel, outAttempt)
						return
					}
					emit("probe_error", fmt.Sprintf("账号「%s」代理中断，已连续三次核对未见新增实例或计费", out.target.Account.alias),
						out.target.Account.id, "", regionLabel, outAttempt)
					return
				}
				if isVerifiedNoExtra(out.err) && errors.Is(out.err, context.Canceled) {
					// 仅对他路胜出取消且已连续三次核清无新增实例（跨组契约 P1-01）静默返回：
					// 不计入 interrupted、不误报待核对或探测中断；非取消错误（超时/畸形回复等）必须继续流转熔断与告警。
					return
				}
				if handleAccountGate(out.err, out.target, out.slowRoute, !out.prepareStageErr, out.dialerGen, regionLabel, roundGatedAccounts, outAttempt) {
					roundBlockedAccounts[out.target.Account.id] = true
					return
				}
				if continuous == nil && cleanupWarning != "" {
					// 其余已发出的申请仍需收取结果，但本轮不可再派发替补。
					return
				}
				if errors.Is(out.err, context.Canceled) {
					if out.prepareStageErr {
						// 账号在派发前准备阶段已被同轮冷却/隔离拦截，尚未调用 Allocate，不计入 interrupted 也不误报探测中断。
						return
					}
					if out.invoked {
						if interrupted == nil {
							interrupted = make(map[string]bool)
						}
						interrupted[out.target.Account.id] = true
					}
					if roundCancelled || roundCtx.Err() != nil || taskCtx.Err() != nil {
						return
					}
					emit("probe_error", fmt.Sprintf("账号「%s」探测被提前中断：%s",
						out.target.Account.alias, formatProbeError(out.err)),
						out.target.Account.id, "", regionLabel, outAttempt)
					return
				}
				// 已收到真实谷歌云端操作业务回执（*colab.RuntimeOperationError）时，代理通道本身完整连通：
				// 绝不因错误链或原文夹带 context deadline exceeded 而误判为代理拨号超时或熔断健康代理。
				var opErr *colab.RuntimeOperationError
				if errors.As(out.err, &opErr) {
					if roundCancelled || roundCtx.Err() != nil || taskCtx.Err() != nil {
						return
					}
					if !out.prepareStageErr && !out.dialStageErr && !out.slowRoute && out.target.Candidate != nil && !out.target.Candidate.IsDirect {
						breaker.recordHealthy(out.target.Candidate.NodeID, outAttempt, out.dialerGen, s.nowUTC())
					}
					if !out.reportedAttempts || !isNoCapacityErr(out.err) {
						emit("probe_error", fmt.Sprintf("账号「%s」探测失败：%s",
							out.target.Account.alias, formatProbeError(out.err)),
							out.target.Account.id, "", regionLabel, outAttempt)
					}
					return
				}
				// 上游等待超时不直接熔断，已标记慢出口的线路也不能清除之前的退避记录。
				if errors.Is(out.err, colab.ErrCLIAllocationTimeout) {
					if roundCancelled || roundCtx.Err() != nil || taskCtx.Err() != nil {
						return
					}
					if !out.prepareStageErr && !out.slowRoute && out.target.Candidate != nil && !out.target.Candidate.IsDirect {
						breaker.recordHealthy(out.target.Candidate.NodeID, outAttempt, out.dialerGen, s.nowUTC())
					}
					emit("probe_error", fmt.Sprintf("账号「%s」探测失败：%s",
						out.target.Account.alias, formatProbeError(out.err)),
						out.target.Account.id, "", regionLabel, outAttempt)
					return
				}
				if errors.Is(out.err, context.DeadlineExceeded) {
					if roundCancelled || roundCtx.Err() != nil || taskCtx.Err() != nil {
						return
					}
					// 仅当收到真实谷歌上游 HTTP 尝试回执（HTTPStatus>0 / no_capacity / allocated）且非拨号/预检阶段超时，
					// 才说明代理通道健康、超时源自谷歌上游响应缓慢，绝不将 started/skipped 误判为代理正常。
					if !out.prepareStageErr && !out.dialStageErr && out.upstreamReceipt {
						if !out.slowRoute && out.target.Candidate != nil && !out.target.Candidate.IsDirect {
							breaker.recordHealthy(out.target.Candidate.NodeID, outAttempt, out.dialerGen, s.nowUTC())
						}
						emit("probe_error", fmt.Sprintf("账号「%s」谷歌上游响应超时（代理通道正常）",
							out.target.Account.alias),
							out.target.Account.id, "", regionLabel, outAttempt)
						return
					}
					if out.target.Candidate != nil && !out.target.Candidate.IsDirect {
						now := s.nowUTC()
						_, newlyTripped := breaker.trip(out.target.Candidate.NodeID, out.target.Slot, outAttempt, out.dialerGen, now)
						if newlyTripped || out.dialerGen > 0 {
							dPool.evict(out.target.Candidate.NodeID, out.dialerGen)
						}
						if out.target.Slot != nil {
							usedKey := out.target.Account.id + "|" + out.target.Slot.RegionCode
							if backup := breaker.pickCandidateForRound(*out.target.Slot, usedBySlotAcc[usedKey], outAttempt, now); backup != nil {
								nextTarget := DispatchTarget{Account: out.target.Account, Slot: out.target.Slot, Candidate: backup}
								if launchTarget(nextTarget, outAttempt, accWaveConcurrent[out.target.Account.id]) {
									emit("region_failover",
										fmt.Sprintf("区域 %s 代理「%s」请求超时，已熔断并立即热切同国备胎「%s」",
											regionLabel, out.target.Candidate.NodeName, backup.NodeName),
										out.target.Account.id, "", regionLabel, outAttempt)
								}
								return
							}
						}
						emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」探测超时已熔断冷却",
							regionLabel, out.target.Candidate.NodeName),
							out.target.Account.id, "", regionLabel, outAttempt)
						return
					}
					emit("probe_error", fmt.Sprintf("账号「%s」单路探测超时",
						out.target.Account.alias),
						out.target.Account.id, "", regionLabel, outAttempt)
					return
				}
				var proxyErr *ProxyRouteError
				if errors.As(out.err, &proxyErr) && out.target.Candidate != nil && !out.target.Candidate.IsDirect {
					if roundCancelled || roundCtx.Err() != nil || taskCtx.Err() != nil {
						return
					}
					now := s.nowUTC()
					_, newlyTripped := breaker.trip(out.target.Candidate.NodeID, out.target.Slot, outAttempt, out.dialerGen, now)
					if newlyTripped || out.dialerGen > 0 {
						dPool.evict(out.target.Candidate.NodeID, out.dialerGen)
					}
					if out.target.Slot != nil && !isNoFailover(out.err) {
						usedKey := out.target.Account.id + "|" + out.target.Slot.RegionCode
						if backup := breaker.pickCandidateForRound(*out.target.Slot, usedBySlotAcc[usedKey], outAttempt, now); backup != nil {
							nextTarget := DispatchTarget{Account: out.target.Account, Slot: out.target.Slot, Candidate: backup}
							if launchTarget(nextTarget, outAttempt, accWaveConcurrent[out.target.Account.id]) {
								emit("region_failover",
									fmt.Sprintf("区域 %s 代理「%s」异常（%s），已熔断并立即热切同国备胎「%s」",
										regionLabel, out.target.Candidate.NodeName, FormatProbeErrorCN("代理出口："+proxyErr.Error()), backup.NodeName),
									out.target.Account.id, "", regionLabel, outAttempt)
							}
							return
						}
					}
					// 无备用节点时只记录本轮结果，该节点已进入冷却期并延迟驱逐坏拨号器。
					tripNote := "已熔断冷却"
					if out.target.Slot != nil && len(out.target.Slot.Candidates) <= 1 {
						tripNote = "该地区无备用节点"
					}
					emit("region_node_tripped", fmt.Sprintf("区域 %s 代理节点「%s」本轮连接失败（%s）：%s",
						regionLabel, out.target.Candidate.NodeName, tripNote, FormatProbeErrorCN("代理出口："+proxyErr.Error())),
						out.target.Account.id, "", regionLabel, outAttempt)
					return
				}
				if !out.prepareStageErr && !out.slowRoute && out.target.Candidate != nil && !out.target.Candidate.IsDirect && isUpstreamBusinessResponseErr(out.err, !out.dialStageErr && out.upstreamReceipt) {
					breaker.recordHealthy(out.target.Candidate.NodeID, outAttempt, out.dialerGen, s.nowUTC())
				}
				if !out.reportedAttempts || !isNoCapacityErr(out.err) {
					emit("probe_error", fmt.Sprintf("账号「%s」探测失败：%s",
						out.target.Account.alias, formatProbeError(out.err)),
						out.target.Account.id, "", regionLabel, outAttempt)
				}
				return
			}

			if out.res == nil {
				return
			}
			if !out.prepareStageErr && !out.slowRoute && out.target.Candidate != nil && !out.target.Candidate.IsDirect {
				breaker.recordHealthy(out.target.Candidate.NodeID, outAttempt, out.dialerGen, s.nowUTC())
			}
			// Only the account and endpoint acknowledged by this allocation can
			// be claimed or released. Parallel probes can report the same handle.
			key := allocationKey{out.res.AccountID, strings.TrimSpace(out.res.ColabEndpoint)}
			if key.accountID != out.target.Account.id || key.endpoint == "" {
				recordUnconfirmed("Google 返回的分配结果缺少可核对的账号或运行时标识。", out.target.Account.id, "", regionLabel)
				return
			}
			if out.res.CleanupWarning != "" {
				recordUnconfirmed(out.res.CleanupWarning, key.accountID, "", regionLabel)
			}
			if acknowledged[key] {
				return
			}
			acknowledged[key] = true
			if regionLabel != "" && out.res.AllocatedRegion == "" {
				out.res.AllocatedRegion = regionLabel
			}
			if taskCtx.Err() != nil && (continuous == nil || out.rejection != "") {
				reap(out.res, "cancelled_runtime_released", "已确认释放取消时刚创建的运行时。", out.rejection != "")
				return
			}

			// 首胜后的回执只按重复卡回收，不能让迟到卡的型号或显存验证结果改变本轮终态。
			if roundCancelled {
				reap(out.res, "duplicate_released", fmt.Sprintf("账号「%s」迟到的多余显卡已自动释放并复核", out.target.Account.alias), false)
				return
			}
			if unconfirmed > 0 && roundCtx.Err() != nil && out.res.GPUType == "A100" && out.res.VerifiedVRAMGB == 0 {
				reap(out.res, "duplicate_released", fmt.Sprintf("账号「%s」的迟到 A100 已自动释放并复核", out.target.Account.alias), false)
				return
			}
			if continuous != nil && !cannotIdentify(out.res) {
				route := hardwareDirect
				if c := out.target.Candidate; c != nil && !c.IsDirect && c.NodeID != "" {
					route = c.NodeID
				}
				delete(breaker.hardware, route)
				continuous.mu.Lock()
				rec := continuous.record(key.accountID)
				rec.Unknown = 0
				rec.Hardware = nil
				continuous.mu.Unlock()
			}
			if reason := out.rejection; reason != "" {
				downgradeRejects++
				if req.ZeroCUT4 || cannotIdentify(out.res) {
					if continuous == nil {
						untilSuccess = false
						req.MaxAttempts = attempt
						failureReason = reason + "，本次实例已确认释放。请检查云端运行时连接后重试。"
					} else {
						_, _ = hardwarePenalty(out.res, regionLabel, &out.target, "显卡型号或显存暂时无法核实")
					}
				}
				reap(out.res, "downgrade_rejected", fmt.Sprintf("账号「%s」%s，已确认释放本次实例", out.target.Account.alias, reason), true)
				return
			}

			allocAt := out.startedAt
			if allocAt.IsZero() {
				allocAt = s.nowUTC()
			}
			winner = &winnerEntry{account: out.target.Account, res: out.res, allocatedAt: allocAt}
			rememberWinner(winner)
			// 仅统计首胜发出取消瞬间真正处于在途未结束状态的路数，并累加至任务总计，避免重启或重抢覆盖历史统计。
			if out.wonRound {
				roundCancelledPeers = out.cancelledAtWin
			} else {
				roundCancelledPeers = min(remaining, int(max(0, inFlightWorkers.Load())))
			}
			cancelledPeers += roundCancelledPeers
			roundCancelled = true
			roundCancel()
			if roundCancelledPeers > 0 {
				emitFinal("winner_pending", "已抢到达标显卡，已取消其他申请，正在核对在途回执。", winner.account.id, "", regionLabel, attempt)
			}
		}

		for remaining > 0 || pendingReleases > 0 || (stagger != nil && !staggerDraining) {
			if stagger != nil && !staggerDraining {
				stepStaggerWave()
				if staggerDraining && remaining == 0 && pendingReleases == 0 {
					break
				}
			}
			var (
				selWaveC  <-chan time.Time
				selEventC <-chan reviewOutcome
				selDoneC  <-chan struct{}
			)
			if stagger != nil && !staggerDraining {
				selWaveC = waveTimerC
				selEventC = continuous.events
				selDoneC = taskCtx.Done()
			}
			var out probeOutcome
			select {
			case out = <-outcomeCh:
			case <-selWaveC:
				waveTimer = nil
				waveTimerC = nil
				waveDeadline = time.Time{}
				continue
			case ev := <-selEventC:
				// 仅在核清恢复、查获迟到卡或遇到限流/鉴权门禁时触发整管排空回外层处理；
				// 无动作的 1/3、2/3 进度读数或无卡等待读数直接原地记录状态与日志，绝不打断其余健康账号错峰发车。
				if ev.clear || len(ev.cards) > 0 || ev.gate != nil {
					continuous.ready = append(continuous.ready, ev)
					staggerDraining = true
					stopWaveTimer()
					continue
				}
				continuous.trackReviewInventory(ev)
				if ev.stable > 0 {
					emit("round_waiting", ev.reason, ev.id, "", "", attempt)
				} else if ev.inventory.Kind != "" {
					notifyInventory(ev.id, continuous.accountLabel(ev.id), ev.inventory)
				} else {
					announceReview(ev.id, ev.reason)
				}
				continue
			case <-selDoneC:
				staggerDraining = true
				stopWaveTimer()
				continue
			}

			if out.released != nil {
				pendingReleases--
				reportRelease(*out.released)
				if out.released.card != nil && out.released.card.AccountID != "" {
					relAccID := out.released.card.AccountID
					if accPendingReleases[relAccID] > 0 {
						accPendingReleases[relAccID]--
					}
					flushDeferredProxyIdle(relAccID)
					if stagger != nil {
						if stagger.noteReleaseDone(relAccID, s.nowUTC(), !roundCancelled && !roundWon.Load()) {
							onStaggerAccountIdle(relAccID)
						}
					}
				}
				continue
			}
			outAttempt := out.attempt
			if outAttempt <= 0 {
				outAttempt = attempt
			}
			if out.entered || out.invoked {
				if out.entered {
					inFlight++
					peak = max(peak, inFlight)
				} else {
					inFlight--
				}
				emit("concurrency", "", "", "", "", outAttempt)
				if out.entered {
					continue
				}
			}
			if out.step != nil && out.step.LateRelease != nil {
				// 申请前快照已核实并释放同一任务较早轮次的迟到卡，不再二次请求停机。
				card := out.step.LateRelease
				localErr := s.reconcileReleasedPeer(taskCtx, taskStarted, card)
				// 仅在本地复核使用端点，不向事件流暴露真实标识。
				reportRelease(releaseOutcome{card: &AllocateResult{AccountID: card.AccountID, AllocatedRegion: card.AllocatedRegion}, kind: "duplicate_released", reason: "已核实并释放前次超时后迟到的多余显卡", verified: true, localErr: localErr})
				continue
			}
			if out.step != nil {
				if c := out.target.Candidate; out.step.SlowRoute && c != nil && !c.IsDirect {
					breaker.advanceCandidate(c.NodeID, out.target.Slot, outAttempt)
				}
				logAllocationAttempt(emit, out.target, outAttempt, *out.step)
				continue
			}
			remaining--
			if accID := out.target.Account.id; accID != "" && accInFlight[accID] > 0 {
				accInFlight[accID]--
			}
			processTargetOutcome(out, outAttempt)
			flushDeferredProxyIdle(out.target.Account.id)
			if roundCancelled || roundWon.Load() {
				staggerDraining = true
				stopWaveTimer()
			}
			if stagger != nil && out.target.Account.id != "" {
				// 仅将真实走完上游排队或分配的耗时计入自适应 EMA，剔除准备/拨号快错与未拨号跳过，防止塌缩波距。
				countEMA := !roundCancelled && !roundWon.Load() &&
					!out.prepareStageErr && !out.dialStageErr &&
					!errors.Is(out.err, context.Canceled) && !isPeerPreflightSkipped(out.err) &&
					(out.upstreamReceipt || out.err == nil || isNoCapacityErr(out.err) || errors.Is(out.err, colab.ErrCLIAllocationTimeout))
				if stagger.noteTargetDone(out.target.Account.id, s.nowUTC(), countEMA) {
					onStaggerAccountIdle(out.target.Account.id)
				}
			}
		}

		stopWaveTimer()
		wg.Wait()
		var staggerNextDelay *time.Duration
		if stagger != nil {
			staggerCursor, staggerEMA, staggerEMASamples, staggerNextReady = stagger.snapshotState()
			d := stagger.remainingReadyDelay(s.nowUTC(), canStaggerDispatch)
			staggerNextDelay = &d
		}
		if winner != nil && continuous != nil {
			winner.delayedWeb = continuous.pendingWebReceipts(webRound, winner, interrupted)
		}
		webRound.finishWithWinner(continuous, winner)
		roundCancel()
		cancelPending = nil

		if winner != nil && multiRegionActive {
			logUnscheduledWinnerExits(emitFinal, attempt, eligible, slots, dispatchedTargets, cards, regionCodes)
		}

		capacity.update(eligible, roundNoCapacity, func(account candidateAccount, rounds int) {
			emit("no_capacity_hint", buildNoCapacityHintMessage(account, rounds), account.id, "", "", attempt)
		})

		if winner != nil {
			if roundCancelledPeers > 0 {
				emit("peer_cancelled", fmt.Sprintf("首张达标显卡胜出时，已向其余 %d 路在途申请发出取消信号", roundCancelledPeers), "", "", "", attempt)
			}
			if continuous != nil {
				continue
			}
			finalStatus = "succeeded"
			break
		}

		if taskCtx.Err() != nil {
			finalStatus = "cancelled"
			break
		}
		if untilSuccess || attempt < req.MaxAttempts {
			if continuous != nil {
				continuous.startReviews()
				waitDur := interval
				if staggerNextDelay != nil {
					waitDur = *staggerNextDelay
				}
				if waitDur > 0 && len(continuous.ready) == 0 && !continuous.wait(continuous.limitDelay(waitDur)) {
					finalStatus = "cancelled"
					break
				}
				continue
			}
			if !sleepWithCancel(taskCtx, interval) {
				finalStatus = "cancelled"
				break
			}
		}
	}

	if continuous != nil && winner == nil && finalStatus != "failed" && s.suspendIfNeeded(taskID, snapshotRunLogs()) {
		return
	}
	nowISO = core.UTCNowISO()
	keepRestartRecheck := false
	auditWriteFailed := false
	if continuous != nil && winner != nil && finalStatus == "succeeded" {
		var extraUnresolved []string
		pendingSet := make(map[string]bool, len(winner.delayedWeb)+len(winner.unresolvedReviews))
		for id := range winner.delayedWeb {
			pendingSet[id] = true
		}
		for _, id := range winner.unresolvedReviews {
			pendingSet[id] = true
			if _, inDelayed := winner.delayedWeb[id]; !inDelayed || winner.bindFailedReviews[id] {
				extraUnresolved = append(extraUnresolved, id)
			}
		}
		for _, id := range slices.Sorted(maps.Keys(winner.bindFailedReviews)) {
			if !winner.bindFailedReviews[id] {
				continue
			}
			pendingSet[id] = true
			if !slices.Contains(extraUnresolved, id) {
				extraUnresolved = append(extraUnresolved, id)
			}
		}
		if totalPending := len(pendingSet); totalPending > 0 {
			cleanupWarning += fmt.Sprintf("另有 %d 个账号的部分出口未取得完整回执，请稍后同步相关账号并在显卡池扫描游离卡。", totalPending)
		}
		emitFinal("winner_locked", fmt.Sprintf("第 %d 轮抢卡成功！账号「%s」锁定 %s（%.1fGB）", attempt, winner.account.alias, winner.res.GPUType, winner.res.VerifiedVRAMGB)+cleanupWarning, winner.account.id, winner.res.RuntimeID, winner.res.AllocatedRegion, attempt)
		postUnresolved := make(map[string]*restartUnresolvedAccount)
		addPostUnresolved := func(id string, fc *restartFailedCard) {
			if id == "" {
				return
			}
			entry := postUnresolved[id]
			if entry == nil {
				entry = &restartUnresolvedAccount{accountID: id}
				postUnresolved[id] = entry
			}
			if fc != nil && fc.endpoint != "" {
				if !slices.ContainsFunc(entry.failedCards, func(existing restartFailedCard) bool { return existing.endpoint == fc.endpoint }) {
					entry.failedCards = append(entry.failedCards, *fc)
				}
			}
		}
		for _, id := range extraUnresolved {
			alertWinner(id, fmt.Sprintf("账号「%s」存在未闭合的创建回执，胜出收尾核对未能确认云端空闲，可能已建出计费实例。请到 Colab 管理会话核对，或在显卡池扫描游离卡。", continuous.accountLabel(id)))
			addPostUnresolved(id, nil)
		}
		for _, id := range slices.Sorted(maps.Keys(winner.releaseFailedCards)) {
			for i := range winner.releaseFailedCards[id] {
				fc := winner.releaseFailedCards[id][i]
				addPostUnresolved(id, &fc)
			}
		}
		// 胜卡已入池。首胜时被中断或回执不完整的创建请求可能仍在云端完成，任务结束前补查一次：
		// 查到就双查释放，查不到或账号在冷却中就发重要告警并落盘持久化未定位审计，不能只留一句提示。
		if len(winner.delayedWeb) > 0 {
			found, left := continuous.recheckDelayed(winner.delayedWeb, winner)
			delayedUnconfirmed := false
			// 任务已写入成功终态，检查点不再接受新线索，这里直接双查释放并跳过写回 review_json。
			for _, item := range found {
				for _, card := range item.cards {
					if card == nil || card.AccountID != item.id || card.ColabEndpoint == "" ||
						card.AccountID == winner.account.id && card.ColabEndpoint == winner.res.ColabEndpoint {
						continue
					}
					ok, localErr, relErr := releaseAllocatedIn(taskCtx, taskStarted, card, true, false)
					if !ok && !errors.Is(relErr, ErrInPool) {
						delayedUnconfirmed = true
						fc := restartFailedCard{
							endpoint:    strings.TrimSpace(card.ColabEndpoint),
							kind:        cardClaimKind(card),
							sessionName: strings.TrimSpace(card.CLISessionName),
							accelerator: strings.TrimSpace(card.GPUType),
						}
						addPostUnresolved(card.AccountID, &fc)
					}
					reportRelease(releaseOutcome{card: card, kind: "duplicate_released", reason: "首胜时被中断的创建请求已在云端建出实例，已双重核对并释放。", verified: ok, localErr: localErr, releaseErr: relErr, postWinner: true})
				}
			}
			for _, id := range left {
				alertWinner(id, fmt.Sprintf("账号「%s」有创建请求在首胜时被中断或回执不完整，云端可能已建出实例并计费。请到 Colab 管理会话核对，或在显卡池扫描游离卡。", continuous.accountLabel(id)))
				addPostUnresolved(id, nil)
			}
			if s.IsShuttingDown() && (len(left) > 0 || delayedUnconfirmed) {
				keepRestartRecheck = true
			}
		}
		if !keepRestartRecheck && len(postUnresolved) > 0 {
			unresolvedList := make([]restartUnresolvedAccount, 0, len(postUnresolved))
			for _, id := range slices.Sorted(maps.Keys(postUnresolved)) {
				unresolvedList = append(unresolvedList, *postUnresolved[id])
			}
			continuous.mu.Lock()
			cpSnap := continuous.cloneReviewCheckpointLocked()
			continuous.mu.Unlock()
			if err := s.writePostWinnerUnlocatedAudits(context.Background(), taskID, mode, cpSnap, unresolvedList); err != nil {
				log.Printf("[星穹二代] 抢卡任务 %s 胜出后未定位审计落盘失败：%v", taskID, err)
				auditWriteFailed = true
			}
		}
	} else if winner != nil && finalStatus == "succeeded" {
		saveCtx := context.Background()
		if winner.res.PublicV1Beta || winner.res.ManagedCLI {
			saveCtx = taskCtx
		}
		nodeID, saveErr := s.persistWinnerNode(saveCtx, taskID, winner, req, autoKeepAlive, kaInterval, nowISO)
		if errors.Is(saveErr, errWinnerStopped) {
			finalStatus = "failed"
			emitFinal("task_failed", errWinnerStopped.Error(), winner.account.id, winner.res.ColabEndpoint, winner.res.AllocatedRegion, attempt)
			winner = nil
		} else if saveErr != nil {
			finalStatus = "failed"
			if errors.Is(saveErr, context.Canceled) || saveCtx.Err() != nil {
				finalStatus = "cancelled"
			}
			message := "显卡未入池，已释放云端运行时。" + formatProbeError(saveErr)
			ok, localErr, relErr := releaseAllocated(winner.res, false, false)
			reportRelease(releaseOutcome{card: winner.res, verified: ok, localErr: localErr, releaseErr: relErr})
			if !ok {
				message = cleanupWarning
			}
			emitFinal("task_"+finalStatus, message, winner.account.id, winner.res.ColabEndpoint, winner.res.AllocatedRegion, attempt)
			winner = nil
		} else {
			winner.res.RuntimeID = nodeID
			regionDisplay := strings.TrimSpace(winner.res.AllocatedRegion)
			if regionDisplay == "" {
				regionDisplay = "本机直连"
			}
			emitFinal("winner_locked",
				fmt.Sprintf("第 %d 轮抢卡成功！账号「%s」锁定 %s（%.1fGB，区域：%s）",
					attempt, winner.account.alias, winner.res.GPUType, winner.res.VerifiedVRAMGB, regionDisplay)+cleanupWarning,
				winner.account.id, nodeID, regionDisplay, attempt)
		}
	} else if finalStatus == "cancelled" {
		if corruptCheckpoint {
			cleanupWarning = "原任务核对记录损坏，未自动核销历史线索，请人工核对账号与显卡池。"
		}
		openBefore := []string(nil)
		if continuous != nil {
			openBefore = continuous.openClaimAccounts()
		}
		// 门禁以检查点中的真实未闭合线索为准，不能只看本进程的待核对计数：代理中断、网页不完整回执、
		// 升级恢复的线索以及暂存待实测的实例都不计入 unconfirmed，却同样可能已在云端计费。
		if continuous != nil && (unconfirmed > 0 || len(openBefore) > 0 || len(measurementPeers) > 0) {
			// 停止后后台复查也随之结束。在写入终态前对仍待核对的账号再自动核对一次，核对干净就关闭提示，
			// 查到本任务的实例就双查释放，只有确实读不清的账号才保留人工核对提示。
			clean, found := continuous.settleOpenReviews()
			settledAccounts := make(map[string]bool, len(clean))
			for _, id := range clean {
				settledAccounts[id] = true
				delete(unconfirmedAccounts, id)
				emitFinal("account_resumed", "任务停止后已自动核对：没有新增实例或计费。", id, "", "", attempt)
			}
			foundIdxByID := make(map[string]int, len(found))
			for i, item := range found {
				if item.id != "" {
					foundIdxByID[item.id] = i
				}
			}
			// 迟到卡可能来自较早轮次，本地清理以任务开始时间为下界；统一走 releaseAllocatedIn
			// 登记活跃释放并推进账号同步版本，防止在途旧扫描把已停的卡重新纳管。
			for _, id := range slices.Sorted(maps.Keys(measurementPeers)) {
				cards := measurementPeers[id]
				if settledAccounts[id] {
					// 该账号已在 clean 中核清消失，跳过待实测副本，严禁重复释放或误发假告警。
					continue
				}
				if idx, ok := foundIdxByID[id]; ok {
					// 与 settleOpenReviews 已查回的同账号条目按端点去重合并，保留原 uncertain 与 expected 判定。
					mergeOutcomeCardsAndBound(&found[idx], cards, nil, false)
					continue
				}
				// 仅对既未在 clean 核清也未被 settleOpenReviews 查回的兜底待实测实例单独以 uncertain=true 追加。
				foundIdxByID[id] = len(found)
				found = append(found, reviewOutcome{id: id, cards: cards, uncertain: true})
			}
			clear(measurementPeers)
			seen := map[[2]string]bool{}
			unsettledFound := map[string]bool{}
			cancelFailedCards := map[string][]restartFailedCard{}
			for _, item := range found {
				settled := continuous.bind(item)
				released := map[string]bool{}
				for _, card := range item.cards {
					if card == nil || card.AccountID != item.id || card.ColabEndpoint == "" {
						continue
					}
					key := [2]string{item.id, card.ColabEndpoint}
					if seen[key] {
						released[card.ColabEndpoint] = true
						continue
					}
					seen[key] = true
					ok, localErr, relErr := releaseAllocatedIn(s.shutdownContext(), taskStarted, card, true, false)
					reportRelease(releaseOutcome{card: card, kind: "duplicate_released", reason: "任务停止后自动核对发现本任务的迟到实例，已双重核对并释放。", verified: ok, localErr: localErr, releaseErr: relErr})
					if ok || errors.Is(relErr, ErrInPool) {
						released[card.ColabEndpoint] = true
					} else {
						settled = false
						fc := restartFailedCard{
							endpoint:    strings.TrimSpace(card.ColabEndpoint),
							kind:        cardClaimKind(card),
							sessionName: strings.TrimSpace(card.CLISessionName),
							accelerator: strings.TrimSpace(card.GPUType),
						}
						if fc.endpoint != "" && !slices.ContainsFunc(cancelFailedCards[item.id], func(e restartFailedCard) bool { return e.endpoint == fc.endpoint }) {
							cancelFailedCards[item.id] = append(cancelFailedCards[item.id], fc)
						}
					}
				}
				// 只有释放（或已入池）的端点数覆盖全部未闭合线索、且其余端点符合基线时才闭合，
				// 否则同账号尚未建出的线索必须保留，交由人工核对或下次恢复继续核对。
				if settled && !item.uncertain && len(released) >= item.expected &&
					continuous.closeReview(reviewOutcome{id: item.id, clear: true, covered: continuous.request(item.id).Claims}) {
					settledAccounts[item.id] = true
					delete(unconfirmedAccounts, item.id)
					delete(unsettledFound, item.id)
					emitFinal("account_resumed", "任务停止后已自动核对：迟到实例已释放，没有其他新增计费。", item.id, "", "", attempt)
				} else if item.id != "" && !settledAccounts[item.id] {
					unsettledFound[item.id] = true
				}
			}
			left := maps.Clone(unconfirmedAccounts)
			for id := range unsettledFound {
				left[id] = true
			}
			for _, id := range continuous.openClaimAccounts() {
				left[id] = true
			}
			if len(left) > 0 {
				leftIDs := slices.Sorted(maps.Keys(left))
				if s.IsShuttingDown() {
					// 停机打断停止自动核对时任务将保持未结清状态，由新进程重启后的 settleRestartedReviews 接力完成，
					// 不因停机取消误发虚假的 release_unconfirmed / review_alert 告警。
					cleanupWarning = fmt.Sprintf("服务正在停机，剩余 %d 个账号的回执将在服务重启后自动补查核对。", len(leftIDs))
				} else {
					cancelUnresolved := make([]restartUnresolvedAccount, 0, len(leftIDs))
					for _, id := range leftIDs {
						label := continuous.accountLabel(id)
						if !unconfirmedAccounts[id] {
							emitFinal("release_unconfirmed", fmt.Sprintf("账号「%s」停止任务后自动核对未能确认，可能仍存在计费实例，请核对账号与显卡池。", label), id, "", "", attempt)
						}
						alertWinner(id, fmt.Sprintf("账号「%s」停止任务后自动核对未能确认，云端可能仍存在计费实例。请到 Colab 管理会话核对，或在显卡池扫描游离卡。", label))
						cancelUnresolved = append(cancelUnresolved, restartUnresolvedAccount{
							accountID:   id,
							failedCards: cancelFailedCards[id],
						})
					}
					continuous.mu.Lock()
					cpSnap := continuous.cloneReviewCheckpointLocked()
					continuous.mu.Unlock()
					if err := s.writePostWinnerUnlocatedAudits(context.Background(), taskID, mode, cpSnap, cancelUnresolved); err != nil {
						log.Printf("[星穹二代] 抢卡任务 %s 停止后未定位审计落盘失败：%v", taskID, err)
						auditWriteFailed = true
					}
					cleanupWarning = fmt.Sprintf("仍有 %d 个账号的回执自动核对未能确认，请查看账号和显卡池。", len(leftIDs))
				}
			} else if unconfirmed > 0 || len(openBefore) > 0 {
				cleanupWarning = "已自动核对全部待核对回执，没有新增计费。"
			}
		}
		emitFinal("task_cancelled", fmt.Sprintf("抢卡任务「%s」已停止。%s", req.Name, cleanupWarning), "", "", "", attempt)
	} else if cleanupWarning != "" {
		emitFinal("task_failed", cleanupWarning, "", "", "", attempt)
	} else if failureReason != "" {
		emitFinal("task_failed", failureReason, "", "", "", attempt)
	} else {
		emitFinal("task_failed", fmt.Sprintf("抢卡任务「%s」完成 %d 轮探测后暂未抢到达标显卡", req.Name, attempt), "", "", "", attempt)
	}

	finalLogs := snapshotRunLogs()
	hasShutdownTimeout := slices.ContainsFunc(finalLogs, func(e RacerLogEntry) bool {
		return e.Type == "release_unconfirmed" && strings.Contains(e.Message, "服务停机排水超时")
	})
	if continuous != nil && finalStatus == "succeeded" && (auditWriteFailed || (s.IsShuttingDown() && (keepRestartRecheck || hasShutdownTimeout))) {
		// 停机打断延迟补查、已落盘停机排水超时或未定位审计写库失败时，仅追加日志并保持 finished_at 为空，
		// 交由新进程重启或周期巡检的 settleRestartedReviews 继续核对并补写告警。
		if err := s.persistSucceededLogs(context.Background(), taskID, finalLogs); err != nil {
			log.Printf("[星穹二代] 停机期间刷新已胜出任务 %s 补查日志失败：%v", taskID, err)
		}
	} else if continuous != nil && finalStatus == "cancelled" && (corruptCheckpoint || auditWriteFailed || (s.IsShuttingDown() && (len(continuous.openClaimAccounts()) > 0 || hasShutdownTimeout))) {
		// 损坏检查点人工介入留置、停机打断停止自动核对分支、已落盘停机排水超时或未定位审计写库失败时，
		// 刷新日志并保持 finished_at 为空，避免绕过损坏留置或丢失未结清补查。
		if err := s.persistTaskState(context.Background(), taskID, finalStatus, finalLogs, winner, cancelledPeers, releasedDuplicates, downgradeRejects, cooldownSkips, ""); err != nil {
			log.Printf("[星穹二代] 停机期间保存未结清已停止任务 %s 日志失败：%v", taskID, err)
		}
	} else if err := s.persistTaskState(context.Background(), taskID, finalStatus, finalLogs, winner, cancelledPeers, releasedDuplicates, downgradeRejects, cooldownSkips, nowISO); err != nil {
		log.Printf("[星穹二代] 持久化抢卡任务 %s 终态（%s）失败：%v", taskID, finalStatus, err)
	}
	if mode == string(core.ModeLive) && len(probedAccounts) > 0 && !s.IsShuttingDown() {
		ids := make([]string, 0, len(probedAccounts))
		for id := range probedAccounts {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		// 实机任务结清后秒级唤醒显卡池未定位自动核对协程，让活跃建卡在途态（in_flight）立即转入核对闭环。
		s.publishUnlocatedVerifyRequested(context.Background(), ids, taskID, "racer_task_finished")
		s.mu.RLock()
		hookCtxFn := s.onTaskFinishedCtx
		hookFn := s.onTaskFinished
		s.mu.RUnlock()
		if hookCtxFn != nil || hookFn != nil {
			hookCtx := s.shutdownContext()
			// 兜底：任何一路"已在谷歌侧建出但本站没锁住"的运行时，都会在这里被发现并纳管为正常卡，不会悄悄计费。
			// 全部在 tasksWG 监管下执行，绝不再派生脱离 tasksWG 的匿名协程。
			s.tasksWG.Go(func() {
				defer func() {
					if rec := recover(); rec != nil {
						log.Printf("[星穹二代] 抢卡任务 %s 结束后兜底同步回调异常已恢复：%v", taskID, rec)
					}
				}()
				if hookCtx.Err() != nil {
					return
				}
				if hookCtxFn != nil {
					hookCtxFn(hookCtx, ids)
					return
				}
				hookFn(ids)
			})
		}
	}
	s.writeAudit(context.Background(), actor, "racer."+finalStatus, taskID, finalStatus,
		fmt.Sprintf("抢卡任务「%s」结束（状态：%s，轮次：%d，取消并发：%d，释放重复：%d，降级拦截：%d）",
			req.Name, finalStatus, attempt, cancelledPeers, releasedDuplicates, downgradeRejects), nowISO)

}

type capacityHistory struct {
	streak   map[string]int
	lastGPUs map[string][]string
	hinted   map[string]bool
}

func newCapacityHistory() capacityHistory {
	return capacityHistory{streak: make(map[string]int), lastGPUs: make(map[string][]string), hinted: make(map[string]bool)}
}

func (h capacityHistory) update(eligible []candidateAccount, roundNoCapacity map[string]bool, report func(candidateAccount, int)) {
	positions := make(map[string]int, len(eligible))
	for i := range eligible {
		positions[eligible[i].id] = i
	}
	// 没有回执的账号本轮未派发。只有已派发且收到其他结果才会中断无货连计。
	var hints []int
	for id, noCapacity := range roundNoCapacity {
		if !noCapacity {
			delete(h.streak, id)
			continue
		}
		index, ok := positions[id]
		if !ok || len(eligible[index].gpuPriority) == 0 {
			continue
		}
		priority := eligible[index].gpuPriority
		if !slices.Equal(h.lastGPUs[id], priority) {
			h.lastGPUs[id] = priority
			h.streak[id] = 0
		}
		h.streak[id]++
		if h.streak[id] >= noCapacityHintRounds && !h.hinted[id] {
			h.hinted[id] = true
			hints = append(hints, index)
		}
	}
	// 提示沿用候选账号顺序，避免日志随 map 遍历顺序抖动。
	slices.Sort(hints)
	for _, i := range hints {
		report(eligible[i], h.streak[eligible[i].id])
	}
}

// noCapacityHintRounds 连续多少轮均无可用显卡 后提示可能原因。
const noCapacityHintRounds = 3

// 判断机房库存只采用分配驱动的分类，代理 503 和无回执的申请单独核对。
func isNoCapacityErr(err error) bool {
	return errors.Is(err, colab.ErrNoCapacity) && !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed)
}

// regionSlotsRefreshInterval 不限轮多区域任务运行期重读代理槽位快照的周期。
const regionSlotsRefreshInterval = 60 * time.Second

// regionSlotsSignature 生成多区域槽位快照的结构指纹，用于判断槽位或候选代理集合是否发生真实变化。
// 槽内候选集合按节点指纹排序后拼接，避免同国健康代理仅因 latency_ms 排名微幅互换就每 60 秒销毁重建全部活跃连接。
func regionSlotsSignature(slots []RegionExitSlot) string {
	if len(slots) == 0 {
		return ""
	}
	var b strings.Builder
	for _, sl := range slots {
		fmt.Fprintf(&b, "[%s:%t|", sl.RegionCode, sl.IsDirect)
		parts := make([]string, 0, len(sl.Candidates))
		for _, c := range sl.Candidates {
			parts = append(parts, fmt.Sprintf("%s/%s/%s/%t", c.NodeID, c.NodeName, c.RegionCode, c.IsDirect))
		}
		slices.Sort(parts)
		for _, p := range parts {
			b.WriteString(p)
			b.WriteByte(',')
		}
		b.WriteByte(']')
	}
	return b.String()
}

// isSingleG4Priority 判断候选显卡优先级是否单独指定了 G4 档位。
func isSingleG4Priority(priorities []string) bool {
	if len(priorities) != 1 {
		return false
	}
	u := strings.ToUpper(strings.TrimSpace(priorities[0]))
	return strings.Contains(u, "G4") || strings.Contains(u, "BLACKWELL")
}

// buildNoCapacityHintMessage 组装连续无货提示文案；针对 Pro 档单选 G4 场景追加明确的档位切换建议。
func buildNoCapacityHintMessage(account candidateAccount, rounds int) string {
	base := fmt.Sprintf(
		"账号「%s」已连续 %d 轮在所有区域均未分配到 %s。如果是新绑定或首次用于抢卡的 Colab 账号，"+
			"请先用该账号在浏览器打开 colab.research.google.com 接受服务条款并运行一次代码单元。"+
			"已使用过的账号可稍后再试，或在显卡优先级中选择其他可用档位。",
		account.alias, rounds, account.gpuPriority[0])
	if account.proG4Risk && isSingleG4Priority(account.gpuPriority) {
		base += " 检测到该账号为 Pro 档位且单选 G4，建议切换 Pro+/Ultra 账号或改选 L4-24GB / A100-40GB 档位。"
	}
	return base
}

// syncDialerPoolForRefreshedSlots 按节点指纹差量更新拨号器池：
// 仅驱逐已移除或配置发生变更的旧节点拨号器，保留未变化节点的健康共享连接与单调代际号。
func syncDialerPoolForRefreshedSlots(dPool *dialerPool, oldSlots, freshSlots []RegionExitSlot) {
	if dPool == nil {
		return
	}
	fingerprint := func(c RegionCandidate) string {
		return fmt.Sprintf("%s/%s/%t", c.NodeName, c.RegionCode, c.IsDirect)
	}
	oldNodes := make(map[string]string)
	for _, sl := range oldSlots {
		for _, c := range sl.Candidates {
			if id := strings.TrimSpace(c.NodeID); id != "" && !c.IsDirect {
				oldNodes[id] = fingerprint(c)
			}
		}
	}
	newNodes := make(map[string]string)
	for _, sl := range freshSlots {
		for _, c := range sl.Candidates {
			if id := strings.TrimSpace(c.NodeID); id != "" && !c.IsDirect {
				newNodes[id] = fingerprint(c)
			}
		}
	}
	for id, oldFP := range oldNodes {
		if newFP, ok := newNodes[id]; !ok || newFP != oldFP {
			dPool.evictForRefresh(id)
		}
	}
	// 对指纹完全一致的未变节点，回收本次刷新回退路径可能预建的多余静态 Closer，避免句柄泄漏。
	for _, sl := range freshSlots {
		for _, c := range sl.Candidates {
			id := strings.TrimSpace(c.NodeID)
			if id == "" || c.IsDirect || c.Close == nil {
				continue
			}
			if oldFP, ok := oldNodes[id]; ok && oldFP == fingerprint(c) {
				_ = c.Close()
			}
		}
	}
	dPool.registerSlotClosers(freshSlots)
}

// cloneNextGenPool 在重载代理槽位前创建新一代拨号器池，
// 完整继承并严格递增旧池中全部节点的代际号 gens，确保全任务周期内同节点 dialerGen 单调递增，
// 避免熔断器因代际回退为 1 导致同代去重死磕坏节点或忽略健康恢复。
func (p *dialerPool) cloneNextGenPool() *dialerPool {
	next := newDialerPool()
	if p == nil {
		return next
	}
	p.mu.Lock()
	for id, g := range p.gens {
		next.gens[id] = g + 1
	}
	p.mu.Unlock()
	return next
}

// isUnproxiedPrepareErr 识别未拨号代理即在账号准备阶段返回的限流/鉴权错误（跨组契约 M01-04）。
func isUnproxiedPrepareErr(err error) bool {
	var up interface{ UnproxiedPrepare() bool }
	return errors.As(err, &up) && up.UnproxiedPrepare()
}

// isNoFailover 识别要求熔断驱逐死代理但禁止本轮立即热切同国备胎的错误（跨组契约 REV1-03）。
func isNoFailover(err error) bool {
	var nf interface{ NoFailover() bool }
	return errors.As(err, &nf) && nf.NoFailover()
}

// isVerifiedNoExtra 识别他路胜出取消且已连续三次核清无新增实例的同伴回执（跨组契约 P1-01）。
func isVerifiedNoExtra(err error) bool {
	var v interface{ VerifiedNoExtra() bool }
	return errors.As(err, &v) && v.VerifiedNoExtra()
}

// isProxyFailedErr 识别附带代理断流语义的错误（含跨组鸭子类型 ProxyFailed() bool、ErrCLIProxyFailed 与 *ProxyRouteError）。
func isProxyFailedErr(err error) bool {
	var pf interface{ ProxyFailed() bool }
	if errors.As(err, &pf) && pf.ProxyFailed() {
		return true
	}
	var proxyErr *ProxyRouteError
	return errors.Is(err, colab.ErrCLIProxyFailed) || errors.As(err, &proxyErr)
}

// isPeerPreflightSkipped 识别同批非首路出口因首路预检失败而未拨号跳过（跨组契约 X3-05 / P1-06 / P2-16）。
func isPeerPreflightSkipped(err error) bool {
	return errors.Is(err, colab.ErrAllocationPeerPreflightSkipped)
}

// isUpstreamBusinessResponseErr 判断本次报错是否已经证实收到了谷歌业务侧 HTTP 响应（说明代理通道本身连通健康）。
func isUpstreamBusinessResponseErr(err error, hasAttemptReceipt bool) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || isProxyFailedErr(err) || errors.Is(err, colab.ErrGeoRestricted) {
		return false
	}
	var rlErr *RateLimitError
	if errors.As(err, &rlErr) {
		return true
	}
	var opErr *colab.RuntimeOperationError
	if errors.As(err, &opErr) {
		return true
	}
	if isNoCapacityErr(err) ||
		errors.Is(err, colab.ErrAuth) ||
		errors.Is(err, colab.ErrBillingRestricted) ||
		errors.Is(err, colab.ErrCLIAllocationTimeout) {
		return true
	}
	return hasAttemptReceipt
}
