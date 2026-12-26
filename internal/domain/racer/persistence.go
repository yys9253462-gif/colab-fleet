// 本文件封装抢卡胜出节点落库、任务状态持久化、候选账号筛选、冷却标记与默认零依赖仿真分配器。
package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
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
		var taskCreatedAt string
		if mode == "" || w.allocatedAt.IsZero() {
			// 旧分配器不返回模式或测试未显式填 allocatedAt 时，同步查任务模式与创建时间作为历史 72 小时停机留痕分界下界。
			var dbMode string
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(mode,''), COALESCE(created_at,'') FROM racer_tasks WHERE id=?", taskID).Scan(&dbMode, &taskCreatedAt); err != nil {
				return err
			}
			if mode == "" {
				mode = dbMode
			}
		}
		winnerSince := w.allocatedAt
		if winnerSince.IsZero() {
			if ts, ok := core.ParseUTCTimestamp(taskCreatedAt); ok {
				winnerSince = ts
			}
		}
		// 不限轮数任务的停止只禁止继续派发。已经获得的胜卡允许在收尾期原子入池；
		// 必须仍是原执行者，不能覆盖已经结束或已交出执行权的任务。
		commitWinner := func(id string) error {
			guard := "status IN " + ActiveTaskStatusesSQL
			if req.MaxAttempts == 0 && !req.ZeroCUT4 {
				guard = "(" + guard + " OR (status='cancelled' AND finished_at IS NULL AND max_attempts=0 AND zero_cu_t4=0 AND owner_id<>''))"
			}
			// 若首胜后仍有被中断创建请求待延迟补查，或已存在未决复核、绑定失败、释放失败卡片待写入未定位计费审计，
			// 保留 finished_at 为 NULL 以维持集群执行权续租、跨副本清理保护、终态日志更新与重启补查兜底，
			// 待补查释放、未定位审计与终态日志全部落盘后再由最终 persistTaskState 写入结束时间。
			var winnerFinishedAt any = nowISO
			if len(w.delayedWeb) > 0 || len(w.unresolvedReviews) > 0 || len(w.bindFailedReviews) > 0 || len(w.releaseFailedCards) > 0 {
				winnerFinishedAt = nil
			}
			result, err := tx.ExecContext(ctx, `UPDATE racer_tasks SET status='succeeded', winner_account_id=?, winner_node_id=?, winner_gpu_type=?, winner_vram_gb=?, finished_at=?,review_json=COALESCE(NULLIF(?,''),review_json)
				WHERE id=? AND owner_id=? AND `+guard, w.account.id, id, w.res.GPUType, w.res.VerifiedVRAMGB, winnerFinishedAt, w.afterCommit, taskID, s.eventSource)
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
		if trimmedEP := strings.TrimSpace(w.res.ColabEndpoint); trimmedEP != "" {
			if s.store.Dialect == db.DialectPostgres {
				var lockedID string
				if err := tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=? FOR UPDATE", w.account.id).Scan(&lockedID); err != nil {
					return err
				}
			}
			find := `SELECT id, status, COALESCE(verified_stopped,0), COALESCE(stopped_at,'')
				FROM pool_nodes
				WHERE account_id=? AND TRIM(COALESCE(colab_endpoint,''))=? AND mode=? AND source_type='colab'
				ORDER BY CASE WHEN status='stopped' THEN 1 ELSE 0 END, COALESCE(stopped_at,'') DESC`
			if s.store.Dialect == db.DialectPostgres {
				find += " FOR UPDATE"
			}
			rows, qErr := tx.QueryContext(ctx, find, w.account.id, trimmedEP, mode)
			if qErr != nil {
				return qErr
			}
			var activeExisting string
			hasCurrentStopped := false
			for rows.Next() {
				var rowID, rowStatus, rowStoppedAt string
				var rowVerified int
				if scanErr := rows.Scan(&rowID, &rowStatus, &rowVerified, &rowStoppedAt); scanErr != nil {
					rows.Close()
					return scanErr
				}
				if rowStatus != "stopped" {
					if activeExisting == "" {
						activeExisting = rowID
					}
					continue
				}
				// 严格区分 72 小时历史已确认停机留痕（stopped_at 早于本轮分配/任务创建时间）与本轮释放：
				// 仅当存在未确认停机或停机时刻不早于本轮起点的记录时才拒绝重复登记。
				if !isHistoricVerifiedStoppedRetention(rowVerified, rowStoppedAt, winnerSince) {
					hasCurrentStopped = true
				}
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				rows.Close()
				return rowsErr
			}
			rows.Close()

			if activeExisting == "" && hasCurrentStopped {
				return errWinnerStopped
			}
			if activeExisting != "" {
				// 同步可能已按 A100 的目录默认规格登记，胜出入池必须采用本轮核对的实测档位；
				// 对游离扫描抢先纳管的非 A100 未知规格/零显存/零费率/默认磁盘行同样自动补齐。
				var measuredLabel, measuredGB any
				if strings.HasPrefix(w.res.GPUType, "A100-") && w.res.VerifiedVRAMGB > 0 {
					measuredLabel, measuredGB = w.res.GPUType, w.res.VerifiedVRAMGB
				}
				fallbackGPU := strings.TrimSpace(w.res.GPUType)
				fallbackVRAM := w.res.VerifiedVRAMGB
				fallbackRate := 0.0
				if !req.ZeroCUT4 && w.res.CUPerHour > 0 {
					fallbackRate = w.res.CUPerHour
				}
				fallbackDisk := 0.0
				if w.res.DiskTotalGB > 0 {
					fallbackDisk = math.Max(100, w.res.DiskTotalGB)
				}
				// 合并已扫描节点时：
				// 1. 仅当本次携带新令牌（encToken != ""）时才同步覆盖密文与过期时间（新令牌无过期时间时清空旧过期时间，防止错配）；
				// 2. 无新令牌时保留既有密文与过期时间；
				// 3. 绝不以空备注、空归属锁或空区域覆写既有有效元数据；
				// 4. 自动保活关闭且未人工锁定（keep_alive_manual IS NULL && kaFlag==0）时清空 last_keep_alive_at。
				result, err := tx.ExecContext(ctx, `UPDATE pool_nodes
					SET name=?,
					    zero_cu_t4=?,
					    cu_per_hour=CASE WHEN ? IS NOT NULL THEN ? WHEN COALESCE(cu_per_hour, 0) <= 0 AND ? > 0 THEN ? ELSE cu_per_hour END,
					    gpu_type=CASE WHEN ? IS NOT NULL THEN ? WHEN LOWER(COALESCE(NULLIF(TRIM(gpu_type), ''), '未知型号')) IN ('未知型号', 'unknown') AND ? <> '' THEN ? ELSE gpu_type END,
					    vram_total_gb=CASE WHEN ? IS NOT NULL THEN ? WHEN COALESCE(vram_total_gb, 0) <= 0 AND ? > 0 THEN ? ELSE vram_total_gb END,
					    disk_total_gb=CASE WHEN (COALESCE(disk_total_gb, 0) <= 0 OR disk_total_gb = 195.0) AND ? > 0 THEN ? ELSE disk_total_gb END,
					    status='running',
					    keep_alive_enabled=COALESCE(keep_alive_manual, ?),
					    keep_alive_interval_seconds=CASE WHEN keep_alive_manual IS NULL AND ? > 0 THEN ? ELSE keep_alive_interval_seconds END,
					    last_keep_alive_at=CASE
					        WHEN keep_alive_manual IS NULL AND ? = 0 THEN NULL
					        WHEN keep_alive_manual IS NULL AND ? = 1 AND COALESCE(last_keep_alive_at, '') = '' THEN ?
					        ELSE last_keep_alive_at
					    END,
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
					nodeName, zeroCUFlag,
					refreshedRate, refreshedRate, fallbackRate, fallbackRate,
					measuredLabel, measuredLabel, fallbackGPU, fallbackGPU,
					measuredGB, measuredGB, fallbackVRAM, fallbackVRAM,
					fallbackDisk, fallbackDisk,
					kaFlag, kaInterval, kaInterval,
					kaFlag, kaFlag, nowISO,
					holderArg, lockedAtArg, regionArg,
					w.res.EndpointURL, w.res.ProxyURL,
					encToken, encToken, encToken, tokenExpiresAt,
					w.res.JupyterKernelID, w.res.NotebookHash, w.res.CLISessionName,
					nowISO, activeExisting,
				)
				if err != nil {
					return err
				}
				if n, err := result.RowsAffected(); err != nil {
					return err
				} else if n != 1 {
					return errWinnerStopped
				}
				nodeID = activeExisting
				return commitWinner(nodeID)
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
		  AND owner_id=?`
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
	// 与 flushRunningLog / persistSucceededLogs 保持完全一致的锁序（先读 s.mu 再持 run.flushMu），
	// 防止活跃运行期日志刷盘与终态持久化并发交错覆盖告警留痕。
	s.mu.RLock()
	run := s.activeLogs[taskID]
	s.mu.RUnlock()
	if run != nil {
		run.flushMu.Lock()
		defer run.flushMu.Unlock()
	}
	rawLogs, _ := json.Marshal(logs)
	rawTail, _ := json.Marshal(taskLogTail(logs, listHistoryTaskMaxLogs))
	hasTimeoutMarker := slices.ContainsFunc(logs, func(e RacerLogEntry) bool {
		return e.Type == "release_unconfirmed" && strings.Contains(e.Message, "服务停机排水超时")
	})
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
	timeoutGuard := ""
	if !hasTimeoutMarker {
		timeoutGuard = ` AND logs_json NOT LIKE '%服务停机排水超时%'`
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
				 WHERE id = ? AND owner_id = ? AND (status IN `+ActiveTaskStatusesSQL+` OR status=? OR (status='cancelled' AND ?='failed'))
                    AND NOT (status='cancelled' AND `+PendingWinnerSQL+`)
                    AND NOT (status='cancelled' AND finished_at IS NOT NULL AND logs_json LIKE '%"type":"release_unconfirmed"%')`+timeoutGuard,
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
			waitCtx := ctx
			if waitCtx == nil {
				waitCtx = context.Background()
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-waitCtx.Done():
				timer.Stop()
			}
			retryCtx := ctx
			var cancel context.CancelFunc
			if retryCtx == nil || retryCtx.Err() != nil {
				retryCtx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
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
	t.CLIBackoffMode = normalizeCLIBackoffMode(t.CLIBackoffMode)
	if probeConcurrency <= 0 {
		probeConcurrency = 3
	}
	t.RegionProbeConcurrency = probeConcurrency
	incDirect := includeDirectInt != 0
	t.IncludeDirectRegion = &incDirect
	t.UntilSuccess = t.MaxAttempts == 0
	if err := json.Unmarshal([]byte(accJSON), &t.AccountIDs); err != nil && strings.TrimSpace(accJSON) != "" {
		log.Printf("[星穹二代] 抢卡任务 %s 的账号列表字段解析失败：%v", t.ID, err)
	}
	if err := json.Unmarshal([]byte(gpuJSON), &t.GPUPriority); err != nil && strings.TrimSpace(gpuJSON) != "" {
		log.Printf("[星穹二代] 抢卡任务 %s 的显卡优先级字段解析失败：%v", t.ID, err)
	}
	if err := json.Unmarshal([]byte(regJSON), &t.RegionCodes); err != nil && strings.TrimSpace(regJSON) != "" {
		log.Printf("[星穹二代] 抢卡任务 %s 的区域列表字段解析失败：%v", t.ID, err)
	}
	logsCorrupt := false
	if err := json.Unmarshal([]byte(logsJSON), &t.Logs); err != nil {
		// 主日志损坏时回退读取 logs_tail_json，并显式标记 Truncated 提示前端历史日志存在截断。
		logsCorrupt = true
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
	t.Truncated = logsCorrupt || logsTruncated(t.Logs, MaxTaskLogEntries)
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
	for _, ev := range t.Logs {
		t.applyConcurrency(ev)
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

// isAccountEligibleForStaggerWave 在 3 分钟错峰窗口内发波前对单账号做轻量化按主键资格复核，
// 防止窗口运行期被管理员停用/冻结/改角色、余额归零或同步新纳管持卡的账号继续被派发新申请。
func (s *Service) isAccountEligibleForStaggerWave(ctx context.Context, mode, accID string, zeroCUT4, explicitAccounts bool) bool {
	if s == nil || s.store == nil || accID == "" {
		return true
	}
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var (
		role, status                             string
		cuBalance                                float64
		balanceReported, cli, pub, pendingPublic bool
		occupiedGPUs                             int
	)
	err := s.store.Reader().QueryRowContext(
		qCtx,
		`SELECT role, status, cu_balance, `+accounts.BalanceReportedSQL+`, `+accounts.ManagedCLIAccountSQL+`,
		        EXISTS (SELECT 1 FROM google_account_bindings gb WHERE gb.account_id=accounts.id AND gb.mode=?),
		        `+accounts.OccupiedGPUCountSQL+`,
            EXISTS(SELECT 1 FROM colab_public_runtime_links l WHERE l.account_id=accounts.id AND l.pending_create=1)
         FROM accounts WHERE id=?`,
		mode, mode, accID,
	).Scan(&role, &status, &cuBalance, &balanceReported, &cli, &pub, &occupiedGPUs, &pendingPublic)
	if err != nil {
		// Live 必须取得最新账户及未决创建闸门；读库失败时不继续真实申请。
		return mode != string(core.ModeLive) && !errors.Is(err, sql.ErrNoRows)
	}
	if status != "active" || role == "storage" || (mode == string(core.ModeLive) && pendingPublic) {
		return false
	}
	if occupiedGPUs > 0 && (!explicitAccounts || !cli || pub) {
		return false
	}
	if zeroCUT4 {
		if !balanceReported || cuBalance != 0 || pub || (mode == string(core.ModeLive) && !cli) {
			return false
		}
	} else if balanceReported && cuBalance <= 0 {
		return false
	}
	return true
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
	skipped := accountAvailability{}
	rows, err := reader.QueryContext(
		ctx,
		`SELECT id, alias, tier, role, status, cu_balance, COALESCE(cooldown_until, ''), `+accounts.BalanceReportedSQL+`, `+accounts.ManagedCLIAccountSQL+`,
		        EXISTS (SELECT 1 FROM google_account_bindings gb WHERE gb.account_id=accounts.id AND gb.mode=?),
		        `+accounts.OccupiedGPUCountSQL+`, colab_entitlements,
               EXISTS(SELECT 1 FROM colab_public_runtime_links l WHERE l.account_id=accounts.id AND l.pending_create=1)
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

	now := s.nowUTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	requested := req.GPUPriority
	if mode == string(core.ModeLive) && len(requested) > 0 {
		requested = dispatchableGPUChoices(requested)
	}
	eligible := make([]candidateAccount, 0)

	for rows.Next() {
		var a candidateAccount
		var balanceReported, managedCLI, publicGrant, pendingPublic bool
		var occupiedGPUs int
		var entitlements string
		if scanErr := rows.Scan(&a.id, &a.alias, &a.tier, &a.role, &a.status, &a.cuBalance, &a.cooldownUntil, &balanceReported, &managedCLI, &publicGrant, &occupiedGPUs, &entitlements, &pendingPublic); scanErr != nil {
			return nil, skipped, scanErr
		}
		if len(filterSet) > 0 {
			if _, ok := filterSet[a.id]; !ok {
				continue
			}
		}
		if mode == string(core.ModeLive) && pendingPublic {
			skipped.occupied = true
			skipped.skip(a.alias, "存在未确认的公开异步创建请求，请先在显卡池核对实例")
			continue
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
				cooling := false
				if a.cooldownUntil != "" {
					if until, ok := core.ParseUTCTimestamp(a.cooldownUntil); ok {
						cooling = until.After(now)
					} else {
						cooling = a.cooldownUntil > nowISO
					}
				}
				if occupiedGPUs == 0 && !cooling {
					skipped.deniedIDs = append(skipped.deniedIDs, a.id)
				}
				continue
			}
		}
		if a.cooldownUntil != "" {
			if until, ok := core.ParseUTCTimestamp(a.cooldownUntil); ok && until.After(now) {
				skipped.cooling++
				skipped.skip(a.alias, "处于限流冷却期")
				if d := until.Sub(now); d > 0 && (skipped.nextReady == 0 || d < skipped.nextReady) {
					skipped.nextReady = d
				}
				*cooldownSkips++
				emit("account_cooldown_skip", fmt.Sprintf("账号「%s」处于限流冷却期，已自动跳过", a.alias), a.id, "", "", attempt)
				continue
			} else if !ok && a.cooldownUntil > nowISO {
				skipped.cooling++
				skipped.skip(a.alias, "处于限流冷却期")
				*cooldownSkips++
				emit("account_cooldown_skip", fmt.Sprintf("账号「%s」处于限流冷却期，已自动跳过", a.alias), a.id, "", "", attempt)
				continue
			}
		}
		a.nativeCLI = managedCLI && !publicGrant
		a.proG4Risk = isProTierG4Risk(a.tier, entitlements)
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

// isProTierG4Risk 判断账号是否属于 Pro 档（或无 H100 权限且非 Pro+/Ultra），
// 供单选 G4-Blackwell-96GB 时发射清晰的非阻断风险提示，帮助用户识别潜在长期无货。
func isProTierG4Risk(accountTier, entitlementsRaw string) bool {
	tier := strings.ToLower(strings.TrimSpace(accountTier))
	if tier == "pro_plus" || tier == "pro+" || tier == "ultra" {
		return false
	}
	if strings.TrimSpace(entitlementsRaw) != "" {
		var ent struct {
			SubscriptionTier string   `json:"subscription_tier"`
			IneligibleGPUs   []string `json:"ineligible_gpus"`
		}
		if json.Unmarshal([]byte(entitlementsRaw), &ent) == nil {
			subTier := strings.ToLower(strings.TrimSpace(ent.SubscriptionTier))
			if subTier == "pro_plus" || subTier == "pro+" || subTier == "ultra" {
				return false
			}
			if subTier == "pro" {
				return true
			}
			for _, g := range ent.IneligibleGPUs {
				if strings.EqualFold(strings.TrimSpace(g), "H100") {
					return true
				}
			}
		}
	}
	return tier == "pro"
}

func (s *Service) markAccountCooldown(ctx context.Context, accountID string, cooldownSec int) {
	if cooldownSec < 5 {
		cooldownSec = 30
	}
	now := s.nowUTC()
	targetUntil := now.Add(time.Duration(cooldownSec) * time.Second).Truncate(time.Second)
	untilISO := targetUntil.Format("2006-01-02T15:04:05Z")
	nowISO := now.Format("2006-01-02T15:04:05Z")
	if err := db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		lockClause := ""
		if s.store.Dialect == db.DialectPostgres {
			lockClause = " FOR UPDATE"
		}
		var curRaw string
		if qErr := tx.QueryRowContext(ctx, `SELECT COALESCE(cooldown_until,'') FROM accounts WHERE id = ?`+lockClause, accountID).Scan(&curRaw); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return nil
			}
			return qErr
		}
		if curTS, ok := core.ParseUTCTimestamp(curRaw); ok && !targetUntil.After(curTS) {
			// 已有不短于目标时刻的冷却期时绝不覆写缩短，规避带小数秒文本字典序误判。
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE accounts SET cooldown_until = ?, updated_at = ? WHERE id = ?`,
			untilISO, nowISO, accountID); err != nil {
			return err
		}
		return tx.Commit()
	}); err != nil {
		log.Printf("[星穹二代] 写入账号 %s 冷却截止时间失败：%s", accountID, SanitizeErrorText(err.Error(), 160))
	}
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
	if len(req.GPUPriority) > 0 && strings.TrimSpace(req.GPUPriority[0]) != "" {
		gpu = strings.TrimSpace(req.GPUPriority[0])
	}
	spec, ok := colab.LookupGPUSpec(gpu)
	if !ok {
		spec, _ = colab.LookupGPUSpec("L4-24GB")
	}
	vram := spec.VRAMGB
	disk := spec.DiskGB
	if disk <= 0 {
		disk = 195.0
	}
	rate := colab.DefaultCURateForGPU(spec.CanonicalTier)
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
		DiskTotalGB:     disk,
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
