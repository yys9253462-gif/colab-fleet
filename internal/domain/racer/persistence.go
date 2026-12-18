// 本文件封装抢卡胜出节点落库、任务状态持久化、候选账号筛选、冷却标记与默认零依赖仿真分配器。
package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func (s *Service) persistWinnerNode(
	ctx context.Context,
	taskID string,
	w *winnerEntry,
	req StartRacerRequest,
	autoKeepAlive bool,
	kaInterval int,
	nowISO string,
) (string, error) {
	freshNodeID := "node-race-" + uuid.NewString()[:10]
	nodeID := freshNodeID
	nodeName := fmt.Sprintf("竞速胜出 %s（%s）", w.res.GPUType, w.account.alias)
	holder := strings.TrimSpace(req.AutoLockHolder)
	var holderArg, lockedAtArg any
	if holder != "" {
		holderArg = holder
		lockedAtArg = nowISO
	}
	encToken := ""
	tokenExpiresAt := ""
	var encErr error
	if w.res.ProxyToken != "" {
		// 先尝试加密并暂存错误：若胜卡已被同步纳管进 pool_nodes，合并更新可直接保留既有密文，不因保险箱故障阻断已入池节点。
		enc, err := s.encryptWinnerProxyToken(w.res.ProxyToken)
		if err != nil {
			encErr = fmt.Errorf("%w: %w", errWinnerEncryption, err)
		} else {
			encToken = enc
			tokenExpiresAt = w.res.ProxyTokenExpiresAt
		}
	}
	zeroCUFlag := 0
	var refreshedRate any
	if req.ZeroCUT4 {
		zeroCUFlag = 1
		refreshedRate = w.res.CUPerHour
	}
	kaFlag := 0
	var kaInit any
	if autoKeepAlive {
		kaFlag = 1
		kaInit = nowISO
	}
	var regionArg any
	if r := strings.TrimSpace(w.res.AllocatedRegion); r != "" {
		if len([]rune(r)) > 64 {
			r = string([]rune(r)[:64])
		}
		regionArg = r
	}
	err := db.RunWithRetry(ctx, 5, func() error {
		// 上次已回滚事务找到的节点未必仍可复用。
		nodeID = freshNodeID
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		mode := w.res.Mode
		if mode == "" {
			// 旧分配器不返回模式。胜卡属于已经登记的任务，面板可在等待分配期间切换。
			if err := tx.QueryRowContext(ctx, "SELECT mode FROM racer_tasks WHERE id=?", taskID).Scan(&mode); err != nil {
				return err
			}
		}
		// 不限轮数任务的停止只禁止继续派发。已经获得的胜卡允许在收尾期原子入池；
		// 必须仍是原执行者，不能覆盖已经结束或已交出执行权的任务。
		commitWinner := func(id string) error {
			guard := "status IN " + ActiveTaskStatusesSQL
			if req.MaxAttempts == 0 && !req.ZeroCUT4 {
				guard = "(" + guard + " OR (status='cancelled' AND finished_at IS NULL AND max_attempts=0 AND zero_cu_t4=0 AND owner_id<>''))"
			}
			// 若首胜后仍有被中断创建请求待延迟补查，保留 finished_at 为 NULL 以维持集群执行权续租与跨副本清理保护，
			// 待补查释放与告警日志全部落盘后再由最终 persistTaskState 写入结束时间。
			var winnerFinishedAt any = nowISO
			if len(w.delayedWeb) > 0 {
				winnerFinishedAt = nil
			}
			result, err := tx.ExecContext(ctx, `UPDATE racer_tasks SET status='succeeded', winner_account_id=?, winner_node_id=?, winner_gpu_type=?, winner_vram_gb=?, finished_at=?,review_json=COALESCE(NULLIF(?,''),review_json)
				WHERE id=? AND (owner_id=? OR (owner_id='' AND suspend_requested=0)) AND `+guard, w.account.id, id, w.res.GPUType, w.res.VerifiedVRAMGB, winnerFinishedAt, w.afterCommit, taskID, s.eventSource)
			if err != nil {
				return err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if affected == 0 {
				return context.Canceled
			}
			if mode == string(core.ModeLive) {
				if err := pool.BindNodeOwner(ctx, tx, w.account.id, w.res.ColabEndpoint, ""); err != nil {
					return err
				}
				if err := pool.RecalculateAccountBurnRateInTx(ctx, tx, w.account.id, mode, nowISO); err != nil {
					return err
				}
			}
			return tx.Commit()
		}
		// 任何分配路径在等待多余卡释放期间都可能已被账号同步纳管。空端点不具备查重依据。
		if strings.TrimSpace(w.res.ColabEndpoint) != "" {
			if s.store.Dialect == db.DialectPostgres {
				var lockedID string
				if err := tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=? FOR UPDATE", w.account.id).Scan(&lockedID); err != nil {
					return err
				}
			}
			var existing, status string
			find := `SELECT id,status FROM pool_nodes WHERE account_id=? AND colab_endpoint=? AND mode=? AND source_type='colab' ORDER BY CASE WHEN status='stopped' THEN 1 ELSE 0 END LIMIT 1`
			if s.store.Dialect == db.DialectPostgres {
				find += " FOR UPDATE"
			}
			err := tx.QueryRowContext(ctx, find, w.account.id, w.res.ColabEndpoint, mode).Scan(&existing, &status)
			if err == nil {
				// 已由用户释放的端点不能因迟到的分配回执再生成节点。
				if status == "stopped" {
					return errWinnerStopped
				}
				// 同步可能已按 A100 的目录默认规格登记，胜出入池必须采用本轮核对的实测档位。
				var measuredLabel, measuredGB any
				if strings.HasPrefix(w.res.GPUType, "A100-") && w.res.VerifiedVRAMGB > 0 {
					measuredLabel, measuredGB = w.res.GPUType, w.res.VerifiedVRAMGB
				}
				// 合并已扫描节点时：
				// 1. 仅当本次携带新令牌（encToken != ""）时才同步覆盖密文与过期时间（新令牌无过期时间时清空旧过期时间，防止错配）；
				// 2. 无新令牌时保留既有密文与过期时间；
				// 3. 绝不以空备注、空归属锁或空区域覆写既有有效元数据。
				result, err := tx.ExecContext(ctx, `UPDATE pool_nodes
					SET name=?,
					    zero_cu_t4=?,
					    cu_per_hour=COALESCE(?, cu_per_hour),
					    gpu_type=COALESCE(?, gpu_type),
					    vram_total_gb=COALESCE(?, vram_total_gb),
					    status='running',
					    keep_alive_enabled=COALESCE(keep_alive_manual, ?),
					    keep_alive_interval_seconds=CASE WHEN keep_alive_manual IS NULL AND ? > 0 THEN ? ELSE keep_alive_interval_seconds END,
					    last_keep_alive_at=CASE WHEN keep_alive_manual IS NULL AND ? = 1 AND COALESCE(last_keep_alive_at, '') = '' THEN ? ELSE last_keep_alive_at END,
					    lock_holder=COALESCE(?, lock_holder),
					    locked_at=COALESCE(?, locked_at),
					    allocated_region=COALESCE(?, allocated_region),
					    endpoint_url=COALESCE(NULLIF(?, ''), endpoint_url),
					    proxy_url=COALESCE(NULLIF(?, ''), proxy_url),
					    proxy_token_encrypted=CASE WHEN ? <> '' THEN ? ELSE proxy_token_encrypted END,
					    proxy_token_expires_at=CASE WHEN ? <> '' THEN ? ELSE proxy_token_expires_at END,
					    jupyter_kernel_id=COALESCE(NULLIF(?, ''), jupyter_kernel_id),
					    notebook_hash=COALESCE(NULLIF(?, ''), notebook_hash),
					    cli_session_name=COALESCE(NULLIF(?, ''), cli_session_name),
					    verified_stopped=0,
					    updated_at=?
					WHERE id=? AND status!='stopped'`,
					nodeName, zeroCUFlag, refreshedRate, measuredLabel, measuredGB,
					kaFlag, kaInterval, kaInterval, kaFlag, nowISO, holderArg, lockedAtArg, regionArg,
					w.res.EndpointURL, w.res.ProxyURL,
					encToken, encToken, encToken, tokenExpiresAt,
					w.res.JupyterKernelID, w.res.NotebookHash, w.res.CLISessionName,
					nowISO, existing,
				)
				if err != nil {
					return err
				}
				if n, err := result.RowsAffected(); err != nil {
					return err
				} else if n != 1 {
					return errWinnerStopped
				}
				nodeID = existing
				return commitWinner(nodeID)
			}
			if err != sql.ErrNoRows {
				return err
			}
		}
		if encErr != nil {
			return encErr
		}
		_, execErr := tx.ExecContext(
			ctx,
			`INSERT INTO pool_nodes (
				id, name, note, source_type, account_id, gpu_type,
				vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
				gpu_util_percent, cu_per_hour, zero_cu_t4, status, lock_holder, locked_at,
				endpoint_url, colab_endpoint, proxy_url, proxy_token_encrypted,
				proxy_token_expires_at, jupyter_kernel_id, notebook_hash, cli_session_name,
				keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at,
				allocated_region, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES (
				?, ?, '', 'colab', ?, ?,
				?, 0.0, ?, 0.0,
				0.0, ?, ?, 'running', ?, ?,
				?, ?, ?, ?,
				?, ?, ?, ?,
				?, ?, ?,
				?, ?, 0, ?, ?, ?
			)`,
			nodeID, nodeName, w.account.id, w.res.GPUType,
			w.res.VerifiedVRAMGB, math.Max(100, w.res.DiskTotalGB),
			w.res.CUPerHour, zeroCUFlag, holderArg, lockedAtArg,
			w.res.EndpointURL, w.res.ColabEndpoint, w.res.ProxyURL, encToken,
			tokenExpiresAt, w.res.JupyterKernelID, w.res.NotebookHash, w.res.CLISessionName,
			kaFlag, kaInterval, kaInit,
			regionArg, mode, nowISO, nowISO, nowISO,
		)
		if execErr != nil {
			return execErr
		}
		return commitWinner(nodeID)
	})
	return nodeID, err
}

// persistSucceededLogs 只刷新已胜出且尚未结束任务的日志，不触碰胜卡字段、计数与结束时间；
// 严格校验当前执行权归属并防止较早快照并发覆写抹掉“服务停机排水超时”留痕。
func (s *Service) persistSucceededLogs(ctx context.Context, taskID string, logs []RacerLogEntry) error {
	if s.store == nil || s.store.SQL == nil {
		return nil
	}
	s.mu.RLock()
	run := s.activeLogs[taskID]
	s.mu.RUnlock()
	if run != nil {
		run.flushMu.Lock()
		defer run.flushMu.Unlock()
		s.mu.RLock()
		if cur := s.activeLogs[taskID]; cur == run && len(cur.entries) >= len(logs) {
			logs = append([]RacerLogEntry(nil), cur.entries...)
		}
		s.mu.RUnlock()
	}
	rawLogs, _ := json.Marshal(logs)
	rawTail, _ := json.Marshal(taskLogTail(logs, listHistoryTaskMaxLogs))
	hasTimeoutMarker := slices.ContainsFunc(logs, func(e RacerLogEntry) bool {
		return e.Type == "release_unconfirmed" && strings.Contains(e.Message, "服务停机排水超时")
	})
	query := `UPDATE racer_tasks SET logs_json=?, logs_tail_json=?
		WHERE id=? AND status='succeeded' AND finished_at IS NULL
		  AND (owner_id=? OR (owner_id='' AND suspend_requested=0))`
	if !hasTimeoutMarker {
		query += ` AND logs_json NOT LIKE '%服务停机排水超时%'`
	}
	return db.RunWithRetry(ctx, 5, func() error {
		_, err := s.store.SQL.ExecContext(ctx, query, string(rawLogs), string(rawTail), taskID, s.eventSource)
		return err
	})
}

func (s *Service) persistTaskState(
	ctx context.Context,
	taskID, status string,
	logs []RacerLogEntry,
	winner *winnerEntry,
	cancelledPeers, releasedDuplicates, downgradeRejects, cooldownSkips int,
	finishedAt string,
) error {
	if s.store == nil || s.store.SQL == nil {
		return nil
	}
	rawLogs, _ := json.Marshal(logs)
	rawTail, _ := json.Marshal(taskLogTail(logs, listHistoryTaskMaxLogs))
	var winAcc, winNode, winGPU, finArg any
	var winVRAM any
	if winner != nil && winner.res != nil {
		winAcc = winner.account.id
		winNode = winner.res.RuntimeID
		winGPU = winner.res.GPUType
		winVRAM = winner.res.VerifiedVRAMGB
	}
	if finishedAt != "" {
		finArg = finishedAt
	}
	// 已入池胜卡的关联字段与统计不可被缺少胜卡信息的写入倒退覆盖（例如停机收尾或恢复补写）。
	keepWinner := 0
	if winner == nil && status == "succeeded" {
		keepWinner = 1
	}
	execUpdate := func(runCtx context.Context) error {
		return db.RunWithRetry(runCtx, 5, func() error {
			result, err := s.store.SQL.ExecContext(
				runCtx,
				`UPDATE racer_tasks
				 SET status = CASE WHEN status='cancelled' THEN status ELSE ? END,
				     winner_account_id = CASE WHEN ?=1 AND status='succeeded' THEN winner_account_id ELSE ? END,
				     winner_node_id = CASE WHEN ?=1 AND status='succeeded' THEN winner_node_id ELSE ? END,
				     winner_gpu_type = CASE WHEN ?=1 AND status='succeeded' THEN winner_gpu_type ELSE ? END,
				     winner_vram_gb = CASE WHEN ?=1 AND status='succeeded' THEN winner_vram_gb ELSE ? END,
				     cancelled_peers_count = CASE WHEN ?=1 AND status='succeeded' AND cancelled_peers_count > ? THEN cancelled_peers_count ELSE ? END,
				     released_duplicates_count = CASE WHEN ?=1 AND status='succeeded' AND released_duplicates_count > ? THEN released_duplicates_count ELSE ? END,
				     downgrade_rejections = CASE WHEN ?=1 AND status='succeeded' AND downgrade_rejections > ? THEN downgrade_rejections ELSE ? END,
				     cooldown_skips = CASE WHEN ?=1 AND status='succeeded' AND cooldown_skips > ? THEN cooldown_skips ELSE ? END,
				     logs_json = ?, logs_tail_json = ?, finished_at = ?
				 WHERE id = ? AND (owner_id=? OR (owner_id='' AND suspend_requested=0)) AND (status IN `+ActiveTaskStatusesSQL+` OR status=? OR (status='cancelled' AND ?='failed'))
                    AND NOT (status='cancelled' AND `+PendingWinnerSQL+`)
                    AND NOT (status='cancelled' AND finished_at IS NOT NULL AND logs_json LIKE '%"type":"release_unconfirmed"%')`,
				status, keepWinner, winAcc, keepWinner, winNode, keepWinner, winGPU, keepWinner, winVRAM,
				keepWinner, cancelledPeers, cancelledPeers, keepWinner, releasedDuplicates, releasedDuplicates,
				keepWinner, downgradeRejects, downgradeRejects, keepWinner, cooldownSkips, cooldownSkips,
				string(rawLogs), string(rawTail), finArg, taskID, s.eventSource, status, status,
			)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err == nil && n == 0 {
				// 状态保护（含停机排水告警）也可能拒绝迟到回执。留下可检索的线索，不反复重试覆盖它。
				log.Printf("[星穹二代] 抢卡任务 %s 未写入目标状态 %s，记录不存在或已被终态保护", taskID, status)
			}
			return err
		})
	}

	err := execUpdate(ctx)
	if err == nil {
		return nil
	}
	// 关键终态（或包含待核对释放告警）绝不静默丢弃：额外执行短退避重试并在最终失败时记录结构化中文告警。
	isCritical := finishedAt != "" || !isActiveTaskStatus(status)
	if !isCritical {
		for _, entry := range logs {
			if entry.Type == "release_unconfirmed" {
				isCritical = true
				break
			}
		}
	}
	if isCritical {
		backoffs := []time.Duration{80 * time.Millisecond, 160 * time.Millisecond, 320 * time.Millisecond}
		for _, delay := range backoffs {
			retryCtx := ctx
			var cancel context.CancelFunc
			if retryCtx == nil || retryCtx.Err() != nil {
				retryCtx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-retryCtx.Done():
				timer.Stop()
			}
			err = execUpdate(retryCtx)
			if cancel != nil {
				cancel()
			}
			if err == nil {
				return nil
			}
		}
	}
	log.Printf("[星穹二代] 持久化抢卡任务状态失败（任务=%s，目标状态=%s，关键终态=%t）：%s",
		taskID, status, isCritical, SanitizeErrorText(err.Error(), 240))
	return err
}

func scanRacerTask(rows *sql.Rows) (RacerTaskOut, error) {
	var (
		t                                                 RacerTaskOut
		accJSON, gpuJSON, regJSON, logsJSON, logsTailJSON string
		probeConcurrency, includeDirectInt, staggerInt    int
		winAcc, winNode, winGPU, finAt                    sql.NullString
		winVRAM                                           sql.NullFloat64
	)
	err := rows.Scan(
		&t.ID, &t.Name, &t.Status, &accJSON, &gpuJSON,
		&t.MinVRAMGB, &t.MaxAttempts, &t.IntervalSeconds, &t.CLIBackoffMode,
		&regJSON, &probeConcurrency, &includeDirectInt,
		&winAcc, &winNode, &winGPU, &winVRAM,
		&t.CancelledPeersCount, &t.ReleasedDuplicatesCount,
		&t.DowngradeRejections, &t.CooldownSkips,
		&t.autoKeepAlive, &t.keepAliveIntervalSec, &t.ZeroCUT4, &logsJSON, &logsTailJSON, &t.Mode, &t.CreatedAt, &finAt, &t.PendingWinner, &staggerInt,
	)
	if err != nil {
		return RacerTaskOut{}, err
	}
	t.StaggerAccounts = staggerInt != 0
	if probeConcurrency <= 0 {
		probeConcurrency = 3
	}
	t.RegionProbeConcurrency = probeConcurrency
	incDirect := includeDirectInt != 0
	t.IncludeDirectRegion = &incDirect
	t.UntilSuccess = t.MaxAttempts == 0
	_ = json.Unmarshal([]byte(accJSON), &t.AccountIDs)
	_ = json.Unmarshal([]byte(gpuJSON), &t.GPUPriority)
	_ = json.Unmarshal([]byte(regJSON), &t.RegionCodes)
	if err := json.Unmarshal([]byte(logsJSON), &t.Logs); err != nil {
		// 主日志损坏时回退读取 logs_tail_json，防止重启恢复丢失最后时间戳与尾部日志并在刷库时覆盖销毁。
		t.Logs = nil
		if strings.TrimSpace(logsTailJSON) != "" {
			_ = json.Unmarshal([]byte(logsTailJSON), &t.Logs)
		}
	}
	if t.AccountIDs == nil {
		t.AccountIDs = []string{}
	}
	if t.GPUPriority == nil {
		t.GPUPriority = []string{}
	}
	if t.RegionCodes == nil {
		t.RegionCodes = []string{}
	}
	t.Truncated = logsTruncated(t.Logs, MaxTaskLogEntries)
	if t.Logs == nil {
		t.Logs = []RacerLogEntry{}
	}
	if winAcc.Valid && winAcc.String != "" {
		v := winAcc.String
		t.WinnerAccountID = &v
	}
	if winNode.Valid && winNode.String != "" {
		v := winNode.String
		t.WinnerNodeID = &v
	}
	if winGPU.Valid && winGPU.String != "" {
		v := winGPU.String
		t.WinnerGPUType = &v
	}
	if winVRAM.Valid {
		v := winVRAM.Float64
		t.WinnerVRAMGB = &v
	}
	if finAt.Valid && finAt.String != "" {
		v := finAt.String
		t.FinishedAt = &v
	}
	if len(t.Logs) > 0 {
		t.applyConcurrency(t.Logs[len(t.Logs)-1])
	}
	return t, nil
}

type accountAvailability struct {
	permissionSkips map[string]string
	deniedIDs       []string
	reasons         []string
	nextReady       time.Duration
	zeroBalance     int
	cooling         int
	occupied        bool
	publicOnly      map[string]bool
}

func (a *accountAvailability) skip(alias, cause string) {
	a.reasons = append(a.reasons, fmt.Sprintf("账号「%s」%s", alias, cause))
}

func (s *Service) loadEligibleAccounts(
	ctx context.Context,
	mode string,
	filterIDs []string,
	zeroCUT4 bool,
	cooldownSkips *int,
	emit func(string, string, string, string, string, int),
	attempt int,
) ([]candidateAccount, accountAvailability, error) {
	return s.loadEligibleAccountsWithReader(ctx, s.store.Reader(), mode, StartRacerRequest{AccountIDs: filterIDs, ZeroCUT4: zeroCUT4}, cooldownSkips, emit, attempt, nil)
}

func (s *Service) loadEligibleAccountsWithReader(
	ctx context.Context,
	reader taskHistoryReader,
	mode string,
	req StartRacerRequest,
	cooldownSkips *int,
	emit func(string, string, string, string, string, int),
	attempt int,
	vacancy *cliVacancyCheck,
) ([]candidateAccount, accountAvailability, error) {
	skipped := accountAvailability{publicOnly: make(map[string]bool)}
	rows, err := reader.QueryContext(
		ctx,
		`SELECT id, alias, tier, role, status, cu_balance, COALESCE(cooldown_until, ''), `+accounts.BalanceReportedSQL+`, `+accounts.ManagedCLIAccountSQL+`,
		        EXISTS (SELECT 1 FROM google_account_bindings gb WHERE gb.account_id=accounts.id AND gb.mode=?),
		        `+accounts.OccupiedGPUCountSQL+`, colab_entitlements
			 FROM accounts ORDER BY created_at ASC, id`, mode, mode,
	)
	if err != nil {
		return nil, skipped, err
	}
	defer rows.Close()

	filterIDs, zeroCUT4 := req.AccountIDs, req.ZeroCUT4
	filterSet := make(map[string]struct{}, len(filterIDs))
	for _, id := range filterIDs {
		if c := strings.TrimSpace(id); c != "" {
			filterSet[c] = struct{}{}
		}
	}

	nowISO := core.UTCNowISO()
	now := s.nowUTC()
	requested := req.GPUPriority
	if mode == string(core.ModeLive) && len(requested) > 0 {
		requested = dispatchableGPUChoices(requested)
	}
	eligible := make([]candidateAccount, 0)

	for rows.Next() {
		var a candidateAccount
		var balanceReported, managedCLI, publicGrant bool
		var occupiedGPUs int
		var entitlements string
		if scanErr := rows.Scan(&a.id, &a.alias, &a.tier, &a.role, &a.status, &a.cuBalance, &a.cooldownUntil, &balanceReported, &managedCLI, &publicGrant, &occupiedGPUs, &entitlements); scanErr != nil {
			return nil, skipped, scanErr
		}
		if len(filterSet) > 0 {
			if _, ok := filterSet[a.id]; !ok {
				continue
			}
		}
		if publicGrant {
			skipped.publicOnly[a.id] = true
			if len(filterSet) != 1 || req.MultiRegionEnabled {
				skipped.skip(a.alias, "为公开授权账号，需关闭多地区并发并单独选择")
				continue
			}
		}
		if occupiedGPUs > 0 {
			if len(filterSet) == 0 || vacancy == nil || !managedCLI || publicGrant {
				skipped.occupied = true
				skipped.skip(a.alias, "已持有显卡")
				continue
			}
			a.requireVacantCLI = true
		}
		if a.role == "storage" {
			if len(filterSet) > 0 {
				skipped.skip(a.alias, "是存储账号，不能申请显卡")
			}
			continue
		}
		if a.status != "active" {
			reason := "当前不可用"
			switch a.status {
			case "expired":
				reason = "需重新授权"
			case "paused", "disabled":
				reason = "已停用"
			case "frozen":
				reason = "已冻结"
			}
			skipped.skip(a.alias, reason)
			continue
		}
		if zeroCUT4 {
			if !balanceReported || a.cuBalance != 0 || publicGrant || (mode == string(core.ModeLive) && !managedCLI) {
				skipped.skip(a.alias, "不符合 0 CU 档位要求，请确认已通过官方 CLI 接入并已同步余额为 0 CU")
				continue
			}
		} else if balanceReported && a.cuBalance <= 0 {
			if a.cuBalance == 0 {
				skipped.zeroBalance++
				skipped.skip(a.alias, "余额为 0 CU")
			} else {
				skipped.skip(a.alias, "余额不足")
			}
			continue
		}
		// 原生命令行账号尚未首次同步余额时，仍允许参加普通抢卡。
		if !balanceReported && !managedCLI && !publicGrant && (mode != string(core.ModeSimulation) || a.cuBalance <= 0) {
			skipped.skip(a.alias, "尚未同步余额")
			continue
		}
		// 在角色、状态与余额资格检查通过之后、云端空置预检之前过滤无权档位，
		// 避免 0 CU 等无资格账号混入权限补查队列、污染 gpu_skipped 日志或吞掉零余额引导。
		a.gpuPriority = requested
		if mode == string(core.ModeLive) && len(requested) > 0 {
			a.gpuPriority = accounts.FilterAllowedGPUs(entitlements, requested, now)
		}
		if len(a.gpuPriority) > 0 {
			a.accelerators = AcceleratorPriority(a.gpuPriority)
		}
		if !slices.Equal(a.gpuPriority, requested) {
			if skipped.permissionSkips == nil {
				skipped.permissionSkips = make(map[string]string)
			}
			dropped := slices.DeleteFunc(AcceleratorPriority(requested), func(card string) bool {
				return slices.Contains(a.accelerators, card)
			})
			skipped.permissionSkips[a.id] = fmt.Sprintf("账号「%s」没有 %s 申请权限，已跳过这些档位", a.alias, strings.Join(dropped, "、"))
			if len(a.gpuPriority) == 0 {
				skipped.skip(a.alias, "没有 "+strings.Join(dropped, "、")+" 申请权限")
				if occupiedGPUs == 0 && a.cooldownUntil <= nowISO {
					skipped.deniedIDs = append(skipped.deniedIDs, a.id)
				}
				continue
			}
		}
		if a.cooldownUntil != "" && a.cooldownUntil > nowISO {
			skipped.cooling++
			skipped.skip(a.alias, "处于限流冷却期")
			if until, err := time.Parse(time.RFC3339, a.cooldownUntil); err == nil {
				if d := time.Until(until); d > 0 && (skipped.nextReady == 0 || d < skipped.nextReady) {
					skipped.nextReady = d
				}
			}
			*cooldownSkips++
			emit("account_cooldown_skip", fmt.Sprintf("账号「%s」处于限流冷却期，已自动跳过", a.alias), a.id, "", "", attempt)
			continue
		}
		a.nativeCLI = managedCLI && !publicGrant
		eligible = append(eligible, a)
	}
	if err := rows.Err(); err != nil {
		return nil, skipped, err
	}
	// 已读完并关闭查询游标，再取池记录及云端清单。
	kept := eligible[:0]
	for _, a := range eligible {
		if a.requireVacantCLI {
			owner, reason := vacancy.verify(ctx, reader, a.id)
			if reason != "" {
				skipped.occupied = true
				skipped.skip(a.alias, "核对未通过，"+reason)
				if reason == changedOwner && vacancy.provider != nil && (vacancy.run == nil || vacancy.run.dueAlert("owner:"+a.id)) {
					s.warnVacancyOwner(ctx, a.id)
				}
				continue
			}
			a.vacancyOwner = owner
			a.vacancyRows = vacancy.verified[a.id]
		}
		kept = append(kept, a)
	}
	return kept, skipped, nil
}

func (s *Service) markAccountCooldown(ctx context.Context, accountID string, cooldownSec int) {
	if cooldownSec < 5 {
		cooldownSec = 30
	}
	until := time.Now().UTC().Add(time.Duration(cooldownSec) * time.Second).Format("2006-01-02T15:04:05Z")
	_ = db.RunWithRetry(ctx, 3, func() error {
		_, err := s.store.SQL.ExecContext(ctx, `UPDATE accounts SET cooldown_until = ?, updated_at = ? WHERE id = ?`, until, core.UTCNowISO(), accountID)
		return err
	})
}

func (s *Service) writeAudit(ctx context.Context, actor, action, resource, status, detail, nowISO string) {
	if actor == "" {
		actor = "admin"
	}
	_, _ = s.store.SQL.ExecContext(
		ctx,
		`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, '{}', ?)`,
		"aud-"+uuid.NewString()[:12], actor, action, resource, status, detail, nowISO,
	)
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// defaultSimulationAllocator 为未注入外部驱动时的内置安全仿真分配器（零外部网络请求）。
type defaultSimulationAllocator struct{}

func (defaultSimulationAllocator) Allocate(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
	gpu := "L4-24GB"
	if len(req.GPUPriority) > 0 {
		gpu = req.GPUPriority[0]
	}
	vram := 24.0
	rate := 4.82
	upper := strings.ToUpper(gpu)
	switch {
	case strings.Contains(upper, "H100"):
		vram, rate = 80.0, 22.0
	case strings.Contains(upper, "G4"), strings.Contains(upper, "BLACKWELL"):
		vram, rate = 96.0, 12.35
	case strings.Contains(upper, "A100") && strings.Contains(upper, "80"):
		vram, rate = 80.0, 13.08
	case strings.Contains(upper, "A100"):
		vram, rate = 40.0, 13.08
	case strings.Contains(upper, "T4"):
		vram, rate = 16.0, 1.96
	}
	if req.ZeroCUT4 {
		rate = 0
	}
	rtID := "sim-rt-" + uuid.NewString()[:8]
	req.ReportSimulatedAllocation(gpu, gpu)
	return &AllocateResult{
		RuntimeID:       rtID,
		AccountID:       req.AccountID,
		GPUType:         gpu,
		VRAMTotalGB:     vram,
		VerifiedVRAMGB:  vram,
		DiskTotalGB:     195.0,
		CUPerHour:       rate,
		EndpointURL:     "http://127.0.0.1:8765/sim/" + rtID,
		ColabEndpoint:   "m-s-" + rtID,
		CLISessionName:  "sim-" + rtID,
		AllocatedRegion: req.RegionLabel,
		Mode:            string(core.ModeSimulation),
	}, nil
}

func (defaultSimulationAllocator) Release(_ context.Context, _ ReleaseRequest) (bool, error) {
	return true, nil
}
