package racer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// StartTask 校验并创建一条新的并发抢卡任务（带 0 账号拦截 400、负参防呆、3 秒短窗防双击 409 与并发上限护栏）。
func (s *Service) StartTask(ctx context.Context, req StartRacerRequest, actor string) (RacerTaskOut, error) {
	return s.startTask(ctx, req, actor, false)
}

// 事务前后使用相同的拒绝条件与逐账号说明。占用冲突仍优先返回原错误类型。
func (a accountAvailability) startError(req StartRacerRequest, eligible int) error {
	selected := len(req.AccountIDs)
	if a.occupied && (selected > 0 || eligible == 0 && a.cooling == 0) {
		return fmt.Errorf("%w: %s。请到显卡池查看，或选择其他空闲账号", ErrTaskConflict, a.reason(req.ZeroCUT4))
	}
	if eligible == 0 {
		return fmt.Errorf("%w: %s", ErrInvalidRacerInput, a.reason(req.ZeroCUT4))
	}
	return nil
}

func (s *Service) startTask(ctx context.Context, req StartRacerRequest, actor string, retried bool) (RacerTaskOut, error) {
	select {
	case <-s.ShutdownCh():
		// 停机后不再接新任务：其执行协程不会被取消，会在存储关闭后继续运行。
		return RacerTaskOut{}, fmt.Errorf("%w: 服务正在停机，请稍后重试", ErrInvalidRacerInput)
	default:
	}
	if validatingUpgrade() {
		return RacerTaskOut{}, fmt.Errorf("%w: 面板升级正在验证，暂不接受新申请", ErrTaskConflict)
	}
	if req.MaxAttempts < 0 {
		return RacerTaskOut{}, fmt.Errorf("%w: 最大探测轮数不能为负数", ErrInvalidRacerInput)
	}
	if math.IsNaN(req.MinVRAMGB) || math.IsInf(req.MinVRAMGB, 0) || req.MinVRAMGB < 0 {
		return RacerTaskOut{}, fmt.Errorf("%w: 最低显存门槛必须为非负有限数值", ErrInvalidRacerInput)
	}
	if math.IsNaN(req.IntervalSeconds) || math.IsInf(req.IntervalSeconds, 0) {
		return RacerTaskOut{}, fmt.Errorf("%w: 轮间等待秒数必须为有限数值", ErrInvalidRacerInput)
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
		// 未指定档位时按显存下限选默认档位；下限超过最大显卡时给出明确提示，不套用所选档位的报错。
		req.GPUPriority = defaultGPUPriority(req.MinVRAMGB)
		if len(req.GPUPriority) == 0 {
			return RacerTaskOut{}, fmt.Errorf("%w: 显存下限 %g GB 超过可申请显卡的最大显存 %g GB，请调低显存下限", ErrInvalidRacerInput, req.MinVRAMGB, maxDefaultTierVRAMGB())
		}
	}
	// 派发与验收共用同一份档位：先按实际会发出的型号改写，再去掉显存必不达标的档位。
	choices := acceptableGPUChoices(req.GPUPriority, req.MinVRAMGB)
	if len(choices) == 0 {
		if req.MinVRAMGB > 0 {
			return RacerTaskOut{}, fmt.Errorf("%w: 所选档位 %s 的标称显存均低于下限 %g GB，抢到也会被释放。请调低显存下限或加选更大显存的档位", ErrInvalidRacerInput, strings.Join(req.GPUPriority, " / "), req.MinVRAMGB)
		}
		return RacerTaskOut{}, fmt.Errorf("%w: 所选档位 %s 没有可申请的显卡", ErrInvalidRacerInput, strings.Join(req.GPUPriority, " / "))
	}
	req.GPUPriority = choices
	if req.IntervalSeconds <= 0 {
		req.IntervalSeconds = 2.0
	}
	req.CLIBackoffMode = normalizeCLIBackoffMode(req.CLIBackoffMode)
	if req.RegionProbeConcurrency <= 0 {
		req.RegionProbeConcurrency = 3
	} else if req.RegionProbeConcurrency > 6 {
		req.RegionProbeConcurrency = 6
	}
	includeDirectFlag := 1
	if req.IncludeDirectRegion != nil && !*req.IncludeDirectRegion {
		if !req.MultiRegionEnabled {
			return RacerTaskOut{}, fmt.Errorf("%w: 已禁止直连，请开启多地区并选择代理出口", ErrInvalidRacerInput)
		}
		includeDirectFlag = 0
	}

	var normRegions []string
	if req.MultiRegionEnabled {
		var err error
		normRegions, err = NormalizeRegionCodes(req.RegionCodes)
		if err != nil {
			return RacerTaskOut{}, fmt.Errorf("%w: %s", ErrInvalidRacerInput, err.Error())
		}
		if includeDirectFlag == 0 && slices.ContainsFunc(normRegions, func(code string) bool { return strings.EqualFold(code, "DIRECT") }) {
			return RacerTaskOut{}, fmt.Errorf("%w: 已禁止直连，区域列表不能包含本机直连（DIRECT）", ErrInvalidRacerInput)
		}
	} else {
		normRegions = []string{}
	}

	reqAccSet := normalizeAccountIDSet(req.AccountIDs)
	if len(req.AccountIDs) > 0 {
		if len(reqAccSet) == 0 {
			return RacerTaskOut{}, fmt.Errorf("%w: 未选择有效账号", ErrInvalidRacerInput)
		}
		req.AccountIDs = make([]string, 0, len(reqAccSet))
		for id := range reqAccSet {
			req.AccountIDs = append(req.AccountIDs, id)
		}
		sort.Strings(req.AccountIDs)
	}

	// 锁外纯本地只读快速拦截：在拉起持卡原生 CLI 外部空置联网预检及争抢 startMu 前，
	// 提前拦下必返 409 的并发上限满载、3 秒防双击与在途账号/全池冲突，锁内与事务内仍保留完整原子复核。
	preMode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return RacerTaskOut{}, fmt.Errorf("读取抢卡运行模式失败: %w", err)
	}
	preModeStr := string(preMode)
	if req.ExpectedMode != "" && req.ExpectedMode != preModeStr {
		return RacerTaskOut{}, racerModeConflict()
	}
	preRunningSets, err := s.runningAccountSets(ctx, preModeStr)
	if err != nil {
		return RacerTaskOut{}, fmt.Errorf("检查运行中抢卡任务失败: %w", err)
	}
	if len(preRunningSets) >= maxConcurrentRacerTasks {
		return RacerTaskOut{}, fmt.Errorf("%w: 当前运行中的抢卡任务已达并发上限（%d 个），请等待旧任务停止并完成核对后再启动", ErrTaskConflict, maxConcurrentRacerTasks)
	}
	if !req.ExecuteSync && !retried {
		preFP := buildRacerStartFingerprint(preModeStr, req, normRegions, includeDirectFlag)
		if err := s.checkRecentStartConflict(preModeStr, preFP, reqAccSet, time.Now(), false); err != nil {
			return RacerTaskOut{}, err
		}
	}
	if len(preRunningSets) > 0 {
		if conflictAcc, conflict := findRunningAccountConflict(preRunningSets, reqAccSet); conflict {
			if conflictAcc != "" {
				return RacerTaskOut{}, fmt.Errorf("%w: 账号 %s 已有正在执行中的抢卡任务，请等待当前任务结束或停止后完成核对再启动", ErrTaskConflict, conflictAcc)
			}
			return RacerTaskOut{}, fmt.Errorf("%w: 全池已有正在执行中的抢卡任务，请等待当前任务结束或停止后完成核对再启动", ErrTaskConflict)
		}
	}

	// 将持卡原生 CLI 的外部 ReviewAllocation 空置预检严格移至 startMu 锁外执行，
	// 防止最长 25s×N 的云端网络探测阻塞无关账号的 StartTask 与 resumeTask。
	vacancy := s.cliVacancyCheck(preModeStr, req, nil)
	if vacancy != nil {
		preCooldownSkips := 0
		if _, _, preErr := s.loadEligibleAccountsWithReader(ctx, s.store.Reader(), preModeStr, req, &preCooldownSkips, func(string, string, string, string, string, int) {}, 0, vacancy); preErr != nil {
			return RacerTaskOut{}, fmt.Errorf("检查候选算力账号失败: %w", preErr)
		}
		// 外部网络探测已在锁外完成；后续入锁与入事务仅凭 vacancy.verified / vacancy.failed 做零网络一致性复核。
		vacancy.provider = nil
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
	if mode != preMode {
		return RacerTaskOut{}, racerModeConflict()
	}
	runningSets, err := s.runningAccountSets(ctx, activeMode)
	if err != nil {
		return RacerTaskOut{}, fmt.Errorf("检查运行中抢卡任务失败: %w", err)
	}
	if len(runningSets) >= maxConcurrentRacerTasks {
		return RacerTaskOut{}, fmt.Errorf("%w: 当前运行中的抢卡任务已达并发上限（%d 个），请等待旧任务停止并完成核对后再启动", ErrTaskConflict, maxConcurrentRacerTasks)
	}

	now := time.Now()
	fp := ""
	if !req.ExecuteSync {
		fp = buildRacerStartFingerprint(activeMode, req, normRegions, includeDirectFlag)
		if !retried {
			if err := s.checkRecentStartConflict(activeMode, fp, reqAccSet, now, true); err != nil {
				return RacerTaskOut{}, err
			}
		} else {
			s.pruneRecentStarts(now)
		}
	}

	// 先检查在途任务，再查其可能刚入池的赢家。任务结束与赢家节点入库在同一事务中提交。
	tmpCooldownSkips := 0
	eligible, skipped, err := s.loadEligibleAccountsWithReader(ctx, s.store.Reader(), activeMode, req, &tmpCooldownSkips, func(string, string, string, string, string, int) {}, 0, vacancy)
	if err != nil {
		return RacerTaskOut{}, fmt.Errorf("检查候选算力账号失败: %w", err)
	}
	if err := skipped.startError(req, len(eligible)); err != nil {
		return RacerTaskOut{}, err
	}
	if conflictAcc, conflict := findRunningAccountConflict(runningSets, reqAccSet); conflict {
		if conflictAcc != "" {
			return RacerTaskOut{}, fmt.Errorf("%w: 账号 %s 已有正在执行中的抢卡任务，请等待当前任务结束或停止后完成核对再启动", ErrTaskConflict, conflictAcc)
		}
		return RacerTaskOut{}, fmt.Errorf("%w: 全池已有正在执行中的抢卡任务，请等待当前任务结束或停止后完成核对再启动", ErrTaskConflict)
	}

	taskID := "race-" + uuid.NewString()[:10]
	nowISO := core.UTCNowISO()
	accJSON, _ := json.Marshal(nonNilStrings(req.AccountIDs))
	gpuJSON, _ := json.Marshal(req.GPUPriority)
	regJSON, _ := json.Marshal(normRegions)
	req.OwnerID = s.eventSource
	multiFlag := 0
	if req.MultiRegionEnabled {
		multiFlag = 1
	}
	zeroCUFlag := 0
	if req.ZeroCUT4 {
		zeroCUFlag = 1
	}
	initialReviewJSON := "{}"
	if req.MaxAttempts == 0 && !req.ZeroCUT4 && req.StaggerAccounts != nil && *req.StaggerAccounts {
		initialReviewJSON = `{"StaggerAccounts":true}`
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
		if s.IsShuttingDown() {
			return fmt.Errorf("%w: 服务正在停机，请稍后重试", ErrInvalidRacerInput)
		}
		if s.store.Dialect == db.DialectPostgres {
			// 模式可能来自旧键或进程默认值，单个设置行不一定存在。
			// 只在登记的短事务内阻止设置写入；SQLite 写事务已串行。
			if _, err := tx.ExecContext(ctx, "LOCK TABLE system_settings IN SHARE MODE"); err != nil {
				return err
			}
			// 集群多副本启动抢卡时按运行模式获取事务级咨询锁，串行化并发上限、单账号防重与任务登记，事务结束自动释放。
			if _, err := tx.ExecContext(ctx, pgRacerStartAdvisoryLockSQL(activeMode)); err != nil {
				return err
			}
		}
		var upgrading bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE suspend_requested>? AND `+resumableSQL+`)`, s.nowUTC().Unix()).Scan(&upgrading); err != nil {
			return err
		}
		if upgrading {
			return fmt.Errorf("%w: 面板升级正在等待抢卡收尾，请稍后再试", ErrTaskConflict)
		}
		current, err := core.ReadRuntimeMode(ctx, tx, s.mode)
		if err != nil {
			return err
		}
		if current != mode {
			return racerModeConflict()
		}
		// 事务内复查并发上限、账号占用显卡与准入资格、以及单账号/全池防重（含历史 queued 状态），杜绝跨副本并发穿透。
		txRunningSets, err := s.runningAccountSetsWithReader(ctx, tx, activeMode)
		if err != nil {
			return fmt.Errorf("检查运行中抢卡任务失败: %w", err)
		}
		if len(txRunningSets) >= maxConcurrentRacerTasks {
			return fmt.Errorf("%w: 当前运行中的抢卡任务已达并发上限（%d 个），请等待旧任务停止并完成核对后再启动", ErrTaskConflict, maxConcurrentRacerTasks)
		}
		txCooldownSkips := 0
		txEligible, txSkipped, err := s.loadEligibleAccountsWithReader(ctx, tx, activeMode, req, &txCooldownSkips, func(string, string, string, string, string, int) {}, 0, vacancy)
		if err != nil {
			return fmt.Errorf("事务内复核候选算力账号失败: %w", err)
		}
		if err := txSkipped.startError(req, len(txEligible)); err != nil {
			return err
		}
		if conflictAcc, conflict := findRunningAccountConflict(txRunningSets, reqAccSet); conflict {
			if conflictAcc != "" {
				return fmt.Errorf("%w: 账号 %s 已有正在执行中的抢卡任务，请等待当前任务结束或停止后完成核对再启动", ErrTaskConflict, conflictAcc)
			}
			return fmt.Errorf("%w: 全池已有正在执行中的抢卡任务，请等待当前任务结束或停止后完成核对再启动", ErrTaskConflict)
		}
		_, err = tx.ExecContext(
			ctx,
			`INSERT INTO racer_tasks (
				id, name, status, account_ids_json, gpu_priority_json,
				min_vram_gb, max_attempts, interval_seconds, cli_backoff_mode,
				region_codes_json, region_probe_concurrency, include_direct_region,
				auto_keep_alive, keep_alive_interval_seconds, zero_cu_t4, logs_json, review_json, mode, created_at,owner_heartbeat_at,owner_id,auto_lock_holder,multi_region_enabled
			) VALUES (?, ?, 'pending', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', ?, ?, ?, ?, ?, ?, ?)`,
			taskID, name, string(accJSON), string(gpuJSON),
			req.MinVRAMGB, req.MaxAttempts, req.IntervalSeconds, req.CLIBackoffMode,
			string(regJSON), req.RegionProbeConcurrency, includeDirectFlag, autoKeepAliveFlag, req.KeepAliveIntervalSec, zeroCUFlag, initialReviewJSON, activeMode, nowISO, nowISO, req.OwnerID, req.AutoLockHolder, multiFlag,
		)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		if errors.Is(err, ErrTaskConflict) || errors.Is(err, ErrInvalidRacerInput) {
			return RacerTaskOut{}, err
		}
		return RacerTaskOut{}, fmt.Errorf("创建抢卡任务记录失败: %w", err)
	}

	parent := context.Background()
	if req.ExecuteSync {
		parent = ctx
	}
	taskCtx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	if s.IsShuttingDown() {
		s.mu.Unlock()
		cancel()
		if req.MaxAttempts == 0 && !req.ZeroCUT4 && s.suspendIfNeeded(taskID, nil) {
			return s.GetTask(ctx, taskID)
		}
		rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer rollbackCancel()
		if rbErr := db.RunWithRetry(rollbackCtx, 5, func() error {
			_, execErr := s.store.SQL.ExecContext(rollbackCtx, "UPDATE racer_tasks SET status='cancelled',finished_at=? WHERE id=? AND status='pending'", core.UTCNowISO(), taskID)
			return execErr
		}); rbErr != nil {
			log.Printf("[星穹二代] 停机临界回滚新建抢卡任务 %s 失败：%v", taskID, rbErr)
			return RacerTaskOut{}, rbErr
		}
		return RacerTaskOut{}, fmt.Errorf("%w: 服务正在停机，请稍后重试", ErrInvalidRacerInput)
	}
	s.tasksWG.Add(2)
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

	execute := s.taskExecution(taskCtx, cancel, taskID, req, normRegions, actor, activeMode)
	if req.ExecuteSync {
		execute()
		// 同步请求取消后保留短暂的独立只读窗口，回传真实终态。
		resultCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer done()
		return s.GetTask(resultCtx, taskID)
	}

	go execute()
	return s.GetTask(ctx, taskID)
}

func (s *Service) taskExecution(taskCtx context.Context, cancel context.CancelFunc, taskID string, req StartRacerRequest, normRegions []string, actor, activeMode string) func() {
	// 停止申请后仍可能长时间等待云端回执与退卡。心跳和日志检查点随执行者退出而停止。
	ownerCtx, stopOwner := context.WithCancel(context.WithoutCancel(taskCtx))
	go func() { defer s.tasksWG.Done(); s.watchOwner(ownerCtx, taskID, cancel) }()
	return func() {
		defer s.tasksWG.Done()
		defer cancel()
		defer stopOwner()
		s.executeTask(taskCtx, taskID, req, normRegions, actor, activeMode)
	}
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
	req := previousRequest(orig)
	// 从数据库补回原任务的归属锁与多区域开关标记，避免重试丢失 AutoLockHolder 或显式多区域设置。
	if s.store != nil && s.store.Reader() != nil {
		var autoLockHolder string
		var multiFlag int
		if qErr := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(auto_lock_holder,''), multi_region_enabled FROM racer_tasks WHERE id = ?`, orig.ID).Scan(&autoLockHolder, &multiFlag); qErr == nil {
			req.AutoLockHolder = strings.TrimSpace(autoLockHolder)
			if multiFlag != 0 {
				req.MultiRegionEnabled = true
			}
		}
	}
	req.Name = name
	return s.startTask(ctx, req, actor, !isActiveTaskStatus(orig.Status))
}

func previousRequest(orig RacerTaskOut) StartRacerRequest {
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
		Name:                   orig.Name,
		AccountIDs:             orig.AccountIDs,
		GPUPriority:            orig.GPUPriority,
		MinVRAMGB:              orig.MinVRAMGB,
		MaxAttempts:            orig.MaxAttempts,
		IntervalSeconds:        orig.IntervalSeconds,
		CLIBackoffMode:         orig.CLIBackoffMode,
		MultiRegionEnabled:     !includeDirect || len(orig.RegionCodes) > 0,
		RegionCodes:            orig.RegionCodes,
		IncludeDirectRegion:    &includeDirect,
		RegionProbeConcurrency: concurrency,
		AutoKeepAlive:          &orig.autoKeepAlive,
		KeepAliveIntervalSec:   orig.keepAliveIntervalSec,
	}
	if orig.StaggerAccounts && orig.MaxAttempts == 0 && !orig.ZeroCUT4 {
		stagger := true
		req.StaggerAccounts = &stagger
	}
	req.ExpectedMode = orig.Mode
	return req
}

func racerModeConflict() error {
	return fmt.Errorf("%w: 面板运行模式已切换，请刷新页面并确认当前模式后再申请", ErrTaskConflict)
}

func buildRacerStartFingerprint(mode string, req StartRacerRequest, normRegions []string, includeDirectFlag int) string {
	accs := append([]string(nil), req.AccountIDs...)
	sort.Strings(accs)
	regs := append([]string(nil), normRegions...)
	sort.Strings(regs)
	staggerFlag := req.MaxAttempts == 0 && !req.ZeroCUT4 && req.StaggerAccounts != nil && *req.StaggerAccounts
	return fmt.Sprintf("%s|%s|%s|%s|%s|%.1f|%d|%d|%d|%t|%t",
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
		staggerFlag,
	)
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

func pgRacerStartAdvisoryLockSQL(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), string(core.ModeSimulation)) {
		return "SELECT pg_advisory_xact_lock(1852143734, 2)"
	}
	return "SELECT pg_advisory_xact_lock(1852143734, 1)"
}

func (s *Service) runningAccountSets(ctx context.Context, mode string) ([]map[string]struct{}, error) {
	return s.runningAccountSetsWithReader(ctx, s.store.Reader(), mode)
}

func (s *Service) runningAccountSetsWithReader(ctx context.Context, reader taskHistoryReader, mode string) ([]map[string]struct{}, error) {
	guard, ids := s.executionGuard()
	rows, err := reader.QueryContext(
		ctx,
		`SELECT id, COALESCE(account_ids_json, '') FROM racer_tasks WHERE mode = ? AND `+guard,
		append([]any{mode}, ids...)...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sets []map[string]struct{}
	for rows.Next() {
		var taskID, rawJSON string
		if err := rows.Scan(&taskID, &rawJSON); err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(rawJSON)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			sets = append(sets, nil)
			continue
		}
		var existing []string
		if err := json.Unmarshal([]byte(trimmed), &existing); err != nil {
			// 单条脏数据的 account_ids_json 损坏时不得以解析错误阻断整个模式发起新任务；
			// 记录脱敏告警并按保守全池占用语义处理，防止同账号并发双扣。
			log.Printf("[星穹二代] 未结清抢卡任务 %s 的 account_ids_json 损坏，已按保守全池占用处理防止并发冲突", taskID)
			sets = append(sets, nil)
			continue
		}
		sets = append(sets, normalizeAccountIDSet(existing))
	}
	return sets, rows.Err()
}

func (s *Service) checkRecentStartConflict(mode, fp string, reqAccSet map[string]struct{}, now time.Time, prune bool) error {
	if prune {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.recentStarts == nil {
			s.recentStarts = make(map[string]time.Time)
		}
		for k, ts := range s.recentStarts {
			if now.Sub(ts) > racerDuplicateStartWindow*2 {
				delete(s.recentStarts, k)
			}
		}
		if len(reqAccSet) > 0 {
			if s.recentAccountStarts == nil {
				s.recentAccountStarts = make(map[string]time.Time)
			}
			for k, ts := range s.recentAccountStarts {
				if now.Sub(ts) > racerDuplicateStartWindow*2 {
					delete(s.recentAccountStarts, k)
				}
			}
		}
	} else {
		s.mu.RLock()
		defer s.mu.RUnlock()
	}
	if prevAt, ok := s.recentStarts[fp]; ok && now.Sub(prevAt) < racerDuplicateStartWindow {
		return fmt.Errorf("%w: 检测到重复提交，请勿短时间内连续双击启动相同抢卡任务", ErrTaskConflict)
	}
	if len(reqAccSet) > 0 {
		for accID := range reqAccSet {
			if prevAt, ok := s.recentAccountStarts[mode+"|"+accID]; ok && now.Sub(prevAt) < racerDuplicateStartWindow {
				return fmt.Errorf("%w: 账号 %s 正在处理并发抢卡请求，请勿短时间内重复触发", ErrTaskConflict, accID)
			}
		}
	}
	return nil
}

func (s *Service) pruneRecentStarts(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, ts := range s.recentStarts {
		if now.Sub(ts) > racerDuplicateStartWindow*2 {
			delete(s.recentStarts, k)
		}
	}
	for k, ts := range s.recentAccountStarts {
		if now.Sub(ts) > racerDuplicateStartWindow*2 {
			delete(s.recentAccountStarts, k)
		}
	}
}

func findRunningAccountConflict(running []map[string]struct{}, requested map[string]struct{}) (string, bool) {
	for _, active := range running {
		if len(requested) == 0 && len(active) == 0 {
			return "", true
		}
		// 公开授权账号现已纳入全池与多账号并发调度，全池任务与任意显式指定账号均存在重叠风险，必须严格互斥防双扣。
		explicit, other := requested, active
		if len(explicit) == 0 {
			explicit, other = active, requested
		}
		for id := range explicit {
			if _, listed := other[id]; listed || len(other) == 0 {
				return id, true
			}
		}
	}
	return "", false
}
