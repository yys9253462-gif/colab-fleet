// 本文件实现算力节点自动保活开关与基于 bus.DistLock 互斥锁的后台周期保活心跳协程（含失败退避与失联级联下线）。
package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const keepAliveMaxConcurrency = 4

var (
	// keepAliveNodeTimeout 单节点保活探测硬超时兜底，防止上游或 CLI 文件锁挂死拖垮整轮并发槽。
	keepAliveNodeTimeout = 90 * time.Second
	// keepAliveTickTimeout 整轮后台保活硬上限，避免单机场景下单轮长期占用后台保活协程。
	keepAliveTickTimeout = 10 * time.Minute
)

// ToggleKeepAlive 开启或关闭指定节点的自动保活心跳，并可同步调整保活周期（60~1800 秒）。
func (s *Service) ToggleKeepAlive(
	ctx context.Context,
	nodeID string,
	req KeepAliveToggleRequest,
	actor string,
) (KeepAliveToggleResult, error) {
	node, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return KeepAliveToggleResult{}, err
	}
	activeMode := string(s.effectiveMode(ctx))
	if node.Mode != activeMode {
		return KeepAliveToggleResult{}, fmt.Errorf("%w: 节点属于 %s 模式，与当前运行模式（%s）不一致，已拒绝跨模式调整保活", ErrNodeStateConflict, node.Mode, activeMode)
	}
	if req.Enabled && node.Status != "running" && node.Status != "warm" {
		return KeepAliveToggleResult{}, fmt.Errorf("%w: 仅运行中或热池节点支持开启自动保活", ErrNodeStateConflict)
	}
	var explicitInterval int
	var defaultInterval int
	if req.IntervalSeconds != nil {
		if *req.IntervalSeconds < MinKeepAliveIntervalSec || *req.IntervalSeconds > MaxKeepAliveIntervalSec {
			return KeepAliveToggleResult{}, fmt.Errorf("%w: 保活周期必须在 %d~%d 秒之间", ErrInvalidInput, MinKeepAliveIntervalSec, MaxKeepAliveIntervalSec)
		}
		explicitInterval = *req.IntervalSeconds
	} else {
		// 在开启写事务前预读系统默认周期，避免单连接数据库在事务内嵌套读取引发阻塞。
		defaultInterval = s.resolveDefaultKeepAliveInterval(ctx)
	}

	enabledInt := 0
	if req.Enabled {
		enabledInt = 1
	}
	nowISO := s.nowISO()
	var appliedInterval int
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		var scanErr error
		if req.IntervalSeconds != nil {
			scanErr = tx.QueryRowContext(
				ctx,
				`UPDATE pool_nodes
				 SET keep_alive_enabled = ?, keep_alive_interval_seconds = ?, keep_alive_manual = ?, updated_at = ?
				 WHERE id = ? AND mode = ? AND (? = 0 OR status IN ('running', 'warm'))
				 RETURNING keep_alive_interval_seconds`,
				enabledInt, explicitInterval, enabledInt, nowISO, node.ID, activeMode, enabledInt,
			).Scan(&appliedInterval)
		} else {
			// 未显式传周期时保留库内合法原值（仅原值越界时回退默认值），防止并发纯开关请求把新周期覆写回旧值。
			scanErr = tx.QueryRowContext(
				ctx,
				`UPDATE pool_nodes
				 SET keep_alive_enabled = ?,
				     keep_alive_interval_seconds = CASE
				         WHEN keep_alive_interval_seconds >= ? AND keep_alive_interval_seconds <= ? THEN keep_alive_interval_seconds
				         ELSE ?
				     END,
				     keep_alive_manual = ?, updated_at = ?
				 WHERE id = ? AND mode = ? AND (? = 0 OR status IN ('running', 'warm'))
				 RETURNING keep_alive_interval_seconds`,
				enabledInt, MinKeepAliveIntervalSec, MaxKeepAliveIntervalSec, defaultInterval, enabledInt, nowISO, node.ID, activeMode, enabledInt,
			).Scan(&appliedInterval)
		}
		if errors.Is(scanErr, sql.ErrNoRows) {
			var exists bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE id = ?)", node.ID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return ErrNodeNotFound
			}
			return fmt.Errorf("%w: 节点状态已变更，无法开启自动保活", ErrNodeStateConflict)
		}
		if scanErr != nil {
			return scanErr
		}
		actionMsg := "关闭"
		if req.Enabled {
			actionMsg = fmt.Sprintf("开启（周期 %d 秒）", appliedInterval)
		}
		if err := writeAuditInTx(ctx, tx, actor, "pool.keep_alive_updated", node.ID, "ok",
			fmt.Sprintf("已为节点「%s」%s自动保活心跳", node.Name, actionMsg),
			map[string]any{"enabled": req.Enabled, "interval_seconds": appliedInterval}, nowISO); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return KeepAliveToggleResult{}, err
	}

	updated, err := s.GetNode(ctx, node.ID)
	if err != nil {
		return KeepAliveToggleResult{}, err
	}
	msg := fmt.Sprintf("节点「%s」已关闭自动保活", updated.Name)
	if req.Enabled {
		msg = fmt.Sprintf("节点「%s」已开启每 %d 秒自动保活心跳", updated.Name, appliedInterval)
	}
	return KeepAliveToggleResult{OK: true, Node: updated, Message: msg}, nil
}

// StartKeepAliveWorker 启动基于分布式互斥锁的后台周期保活心跳协程，收到上下文取消时立即优雅退出。
func (s *Service) StartKeepAliveWorker(ctx context.Context, tickInterval time.Duration) {
	if tickInterval <= 0 {
		tickInterval = 30 * time.Second
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = s.RunKeepAliveTick(ctx)
		}
	}
}

// RunKeepAliveTick 执行一轮到期保活扫描：先抢占 bus.DistLock（90 秒租约防多卡探测重入），杜绝多实例并发重复心跳。
func (s *Service) RunKeepAliveTick(ctx context.Context) (int, error) {
	if s.distLock != nil {
		// 多卡保活一轮可能超过 90 秒租期，持有期间自动续租（最长 30 分钟），防止另一实例重入重复心跳。
		release, acquired, lockErr := bus.TryLockRenewing(ctx, s.distLock, KeepAliveLockKey, 90*time.Second, 30*time.Minute)
		if lockErr != nil {
			return 0, lockErr
		}
		if !acquired {
			return 0, nil
		}
		defer release()
	}

	tickCtx := ctx
	var tickCancel context.CancelFunc
	if keepAliveTickTimeout > 0 {
		tickCtx, tickCancel = context.WithTimeout(ctx, keepAliveTickTimeout)
		defer tickCancel()
	}

	activeMode := string(s.effectiveMode(tickCtx))
	now := s.nowUTC()
	rows, err := s.store.Reader().QueryContext(
		tickCtx,
		`SELECT n.id, n.name, n.source_type, n.account_id, (a.id IS NOT NULL), n.colab_endpoint, n.cli_session_name,
		        n.keep_alive_interval_seconds, n.keep_alive_count,
		        COALESCE(NULLIF(n.last_keep_alive_at, ''), CASE WHEN n.zero_cu_t4=1 THEN n.created_at ELSE NULLIF(n.last_heartbeat_at, '') END, n.created_at), n.mode,
		        COALESCE(n.heartbeat_failed_at,''), COALESCE(n.last_keep_alive_error,'')
		 FROM pool_nodes n
		 LEFT JOIN accounts a ON a.id = n.account_id
		 WHERE n.mode = ? AND n.source_type IN ('colab', 'ssh')
		   AND n.status IN ('running', 'warm') AND n.keep_alive_enabled = 1`,
		activeMode,
	)
	if err != nil {
		return 0, err
	}
	type dueCandidate struct {
		id, name, sourceType, accountID, colabEp, cliSess, lastAt, mode, failedAt, lastErr string
		accountExists                                                                      bool
		intervalSec, count                                                                 int
	}
	const danglingAccountHint = "所属账号已不存在，已跳过自动保活重试，请人工核对或强制移除"
	var due []dueCandidate
	var dangling []dueCandidate
	for rows.Next() {
		var c dueCandidate
		var accID, ep, sess *string
		if scanErr := rows.Scan(&c.id, &c.name, &c.sourceType, &accID, &c.accountExists, &ep, &sess, &c.intervalSec, &c.count, &c.lastAt, &c.mode, &c.failedAt, &c.lastErr); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		c.accountID = strings.TrimSpace(derefStr(accID))
		c.colabEp = derefStr(ep)
		c.cliSess = derefStr(sess)
		// 实机模式下无主或所属账号已删除的悬空云卡不再反复进并发槽死循环重试，仅保留一次性脱敏提示；
		// 演练模式不依赖真实谷歌账号记录，照常放行保活模拟。
		if c.mode == string(core.ModeLive) && c.sourceType == "colab" && (c.accountID == "" || !c.accountExists) {
			if c.lastErr != danglingAccountHint {
				dangling = append(dangling, c)
			}
			continue
		}
		if c.intervalSec < MinKeepAliveIntervalSec {
			c.intervalSec = DefaultKeepAliveIntervalSec
		}
		if lastTime, ok := parseISOUTC(c.lastAt); ok {
			if now.Sub(lastTime) < time.Duration(c.intervalSec)*time.Second {
				continue
			}
		}
		if failed, ok := parseISOUTC(c.failedAt); ok && now.Sub(failed) < min(time.Duration(c.intervalSec)*time.Second, 5*time.Minute) {
			continue
		}
		due = append(due, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	if len(dangling) > 0 {
		hintNow := now.Format(time.RFC3339)
		for _, d := range dangling {
			if tickCtx.Err() != nil {
				break
			}
			_ = db.RunWithRetry(tickCtx, 2, func() error {
				_, execErr := s.store.SQL.ExecContext(tickCtx,
					`UPDATE pool_nodes SET last_keep_alive_error=?, heartbeat_failed_at=?, updated_at=?
					 WHERE id=? AND mode=? AND source_type='colab' AND status IN ('running','warm') AND COALESCE(last_keep_alive_error,'')<>?`,
					danglingAccountHint, hintNow, hintNow, d.id, d.mode, danglingAccountHint)
				return execErr
			})
		}
	}

	// 受控并发（并发度 4）执行多卡保活心跳，避免原生 CLI 冷启 25 秒×多卡串行击穿 90 秒分布式锁租约。
	var processed atomic.Int64
	sem := make(chan struct{}, keepAliveMaxConcurrency)
	var wg sync.WaitGroup
dispatch:
	for _, item := range due {
		if tickCtx.Err() != nil {
			break
		}
		// 只有真正拿到名额才继续；取消分支不得从 sem 取走正在运行协程的名额，否则其 defer 归还会永久阻塞。
		select {
		case sem <- struct{}{}:
		case <-tickCtx.Done():
			break dispatch
		}
		if tickCtx.Err() != nil {
			<-sem
			break
		}
		cand := item
		processed.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			_, _ = s.executeKeepAliveForNode(tickCtx, cand.id, cand.name, cand.accountID, cand.colabEp, cand.cliSess, cand.mode, cand.count, true, "keepalive-worker")
		}()
	}
	wg.Wait()
	// 保活过程中发现会话已被回收的卡会被标记为已停止，这里顺带自动删除记录。
	s.PurgeStoppedCloudNodes(ctx, "keepalive-worker")
	return int(processed.Load()), nil
}

// HeartbeatNode 立即对指定节点执行一次真实保活探活：刷新代理令牌、采集显存/利用率/磁盘/温度、递增保活计数并更新最近心跳时间。
func (s *Service) HeartbeatNode(ctx context.Context, nodeID, actor string) (HeartbeatResult, error) {
	node, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return HeartbeatResult{}, err
	}
	activeMode := string(s.effectiveMode(ctx))
	if node.Mode != activeMode {
		return HeartbeatResult{}, fmt.Errorf("%w: 节点属于 %s 模式，与当前运行模式（%s）不一致，已拒绝跨模式心跳探测", ErrNodeStateConflict, node.Mode, activeMode)
	}
	if node.Status != "running" && node.Status != "warm" {
		return HeartbeatResult{}, fmt.Errorf("%w: 仅运行中或热池节点支持立即执行心跳探测", ErrNodeStateConflict)
	}
	res, execErr := s.executeKeepAliveForNode(
		ctx,
		node.ID,
		node.Name,
		derefStr(node.AccountID),
		derefStr(node.ColabEndpoint),
		derefStr(node.CLISessionName),
		node.Mode,
		node.KeepAliveCount,
		false,
		actor,
	)
	if execErr != nil {
		return HeartbeatResult{}, execErr
	}
	statusText := "ok"
	if !res.OK {
		statusText = "warning"
	}
	if auditErr := writeAuditInTx(ctx, s.store.SQL, actor, "pool.node_heartbeat", node.ID, statusText, res.Message,
		map[string]any{
			"alive":           res.Alive,
			"session_gone":    res.SessionGone,
			"token_refreshed": res.TokenRefreshed,
			"keep_alive_cnt":  res.KeepAliveCount,
		}, s.nowISO()); auditErr != nil {
		log.Printf("[星穹二代] 写入手动心跳审计失败（节点=%s）：%s", node.ID, SanitizeLogError(auditErr.Error(), 160))
	}
	return res, nil
}

func (s *Service) resolveDefaultKeepAliveInterval(ctx context.Context) int {
	if s.store != nil && s.store.SQL != nil {
		var raw string
		if err := s.store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'keep_alive_default_interval_seconds'`).Scan(&raw); err == nil {
			var v int
			if json.Unmarshal([]byte(raw), &v) == nil && v >= MinKeepAliveIntervalSec && v <= MaxKeepAliveIntervalSec {
				return v
			}
		}
	}
	return DefaultKeepAliveIntervalSec
}

func (s *Service) executeKeepAliveForNode(
	ctx context.Context,
	nodeID, nodeName, accountID, colabEp, cliSess, mode string,
	prevCount int,
	automatic bool,
	actor string,
) (HeartbeatResult, error) {
	now := s.nowUTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")

	var sourceType string
	type observedRoute struct{ created, alias, url, token string }
	var before observedRoute
	var presence, ticket, gpuBaseline int64
	var zeroCUT4 bool
	// 数据库签发心跳序号在不同服务和同一秒内也唯一；普通保活仅读取 gpu_revision 基线而不递增显卡修订号，
	// 避免推进部署实时探活共享栅栏列 gpu_sample_revision 误杀在途模型状态跃迁（S64-A16-03）。
	if err := db.RunWithRetry(ctx, 5, func() error {
		return s.store.SQL.QueryRowContext(ctx, `UPDATE pool_nodes SET heartbeat_revision=heartbeat_revision+1
			WHERE id=? AND mode=? AND (NOT ? OR keep_alive_enabled=1)
			AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=? AND status IN ('running','warm')
			RETURNING source_type, colab_presence_revision, heartbeat_revision, gpu_revision, zero_cu_t4, keep_alive_count,
				created_at,COALESCE(cli_session_name,''),COALESCE(proxy_url,''),COALESCE(proxy_token_encrypted,'')`,
			nodeID, mode, automatic, accountID, colabEp).Scan(&sourceType, &presence, &ticket, &gpuBaseline, &zeroCUT4, &prevCount, &before.created, &before.alias, &before.url, &before.token)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			var exists bool
			if qErr := s.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE id=?)", nodeID).Scan(&exists); qErr == nil && !exists {
				if !automatic {
					return HeartbeatResult{}, ErrNodeNotFound
				}
				return heartbeatSaveFailure(nodeID, prevCount, ErrNodeNotFound), nil
			}
			conflictErr := fmt.Errorf("%w: 节点状态已变更，无法执行心跳探测", ErrNodeStateConflict)
			if !automatic {
				return HeartbeatResult{}, conflictErr
			}
			return heartbeatSaveFailure(nodeID, prevCount, conflictErr), nil
		}
		return heartbeatSaveFailure(nodeID, prevCount, err), nil
	}
	// 每个成功心跳将 presence 与计数各加一。两者之差变化表示另外的账号同步已经确认会话。
	externalAtStart := presence - int64(prevCount)
	sessionOnly := automatic && zeroCUT4 && mode == string(core.ModeLive)
	// 在发起远端保活探针前冻结告警核销截止时刻，避免探针耗时期间复用同端点产生的新未定位告警被滞后 now 误关。
	probeStarted := s.nowUTC()
	pingCtx := ctx
	var pingCancel context.CancelFunc
	if keepAliveNodeTimeout > 0 {
		pingCtx, pingCancel = context.WithTimeout(ctx, keepAliveNodeTimeout)
	}
	res, err := s.operator.PingKeepAlive(pingCtx, KeepAliveRequest{
		CheckCLISessionOnly: sessionOnly,
		NodeID:              nodeID,
		AccountID:           accountID,
		ColabEndpoint:       colabEp,
		CLISessionName:      cliSess,
		Mode:                mode,
	})
	if pingCancel != nil {
		pingCancel()
	}
	now = s.nowUTC()
	nowISO = now.Format(time.RFC3339)
	if err != nil {
		res.SessionGone = false
		res.ErrorMessage = err.Error()
	}

	// 场景 A：云端明确确认会话已终止回收 → 自动置 stopped + 写入不可变 stopped_at + 清锁清令牌 + 补做停机结算 + 级联下线关联推理部署 + 广播告警。
	if res.SessionGone {
		saveErr := db.RunWithRetry(ctx, 5, func() error {
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()
			if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
				return err
			}
			if err := lockSettlementAccount(ctx, tx, s.store.Dialect, accountID); err != nil {
				return err
			}
			var dbNodeName, gpuType, dbCreatedAt, stoppedAtISO string
			var cuPerHour float64
			err := tx.QueryRowContext(
				ctx,
				`UPDATE pool_nodes
				 SET status = 'stopped',
				     stopped_at = COALESCE(NULLIF(stopped_at, ''), ?),
				     keep_alive_enabled = 0, verified_stopped = 1,
				     lock_holder = NULL, locked_at = NULL,
				     proxy_token_encrypted = '', jupyter_kernel_id = NULL,
				     gpu_revision=gpu_revision+1,gpu_sample_revision=gpu_revision+1,
				     vram_used_gb = 0.0, gpu_util_percent = 0.0, vram_used_observed = FALSE, gpu_util_observed = FALSE,
				     ram_avail_gb = 0.0, ram_observed = FALSE,
				     last_keep_alive_error = '云端会话已终止回收', heartbeat_failed_at=NULL, gpu_temperature_c=NULL, updated_at = ?
				 WHERE id = ? AND mode=? AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=?
				   AND status IN ('running','warm') AND heartbeat_revision=? AND colab_presence_revision-keep_alive_count=?
				 RETURNING keep_alive_count, name, gpu_type, cu_per_hour, created_at, COALESCE(NULLIF(stopped_at, ''), updated_at)`,
				nowISO, nowISO, nodeID, mode, accountID, colabEp, ticket, externalAtStart,
			).Scan(&prevCount, &dbNodeName, &gpuType, &cuPerHour, &dbCreatedAt, &stoppedAtISO)
			if errors.Is(err, sql.ErrNoRows) {
				return errHeartbeatNotApplied
			}
			if err != nil {
				return err
			}
			if sourceType == "colab" && accountID != "" {
				if _, err := settleCloudNodeStopInTx(
					ctx, tx, s.store.Dialect, nodeID, accountID, "", dbNodeName, gpuType, mode, cuPerHour,
					dbCreatedAt, "保活心跳确认云端会话已终止回收", now,
				); err != nil {
					return err
				}
			}
			if _, err := CascadeStopNodeDeploymentsInTx(ctx, tx, nodeID, "云端会话已终止回收", nowISO); err != nil {
				return err
			}
			if err := RecalculateAccountBurnRateInTx(ctx, tx, accountID, mode, nowISO); err != nil {
				return err
			}
			if sourceType == "colab" {
				if mode == string(core.ModeLive) && accountID != "" {
					if _, _, err := advanceAccountSyncRevisionInTx(ctx, tx, accountID); err != nil {
						return err
					}
				}
				if err := ResolveWinnerNoticesForEndpoint(ctx, tx, mode, accountID, colabEp, "保活确认该端点云端会话已回收，自动关闭提示", probeStarted); err != nil {
					return err
				}
			}
			if strings.TrimSpace(stoppedAtISO) == "" {
				stoppedAtISO = nowISO
			}
			var goneMeta map[string]any
			if sourceType == "colab" {
				goneMeta = map[string]any{
					"mode":             mode,
					"stopped_at":       strings.TrimSpace(stoppedAtISO),
					"verified_stopped": true,
				}
				if cleanAcc := strings.TrimSpace(accountID); cleanAcc != "" {
					goneMeta["account_id"] = cleanAcc
				}
				if cleanEp := strings.TrimSpace(colabEp); cleanEp != "" {
					goneMeta["colab_endpoint"] = cleanEp
				}
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.keep_alive_session_gone", nodeID, "warning",
				fmt.Sprintf("保活心跳发现节点「%s」云端会话已回收，已自动停机并级联下线关联模型", nodeName), goneMeta, nowISO); err != nil {
				return err
			}
			return tx.Commit()
		})
		if saveErr != nil {
			if errors.Is(saveErr, errHeartbeatNotApplied) {
				if readErr := s.store.Reader().QueryRowContext(ctx, "SELECT keep_alive_count FROM pool_nodes WHERE id=?", nodeID).Scan(&prevCount); errors.Is(readErr, sql.ErrNoRows) {
					if !automatic {
						return HeartbeatResult{}, ErrNodeNotFound
					}
					saveErr = ErrNodeNotFound
				} else if readErr != nil {
					saveErr = readErr
				}
			}
			return heartbeatSaveFailure(nodeID, prevCount, saveErr), nil
		}
		s.invalidateNodeTunnel(nodeID)
		s.publishPoolEvent(ctx, map[string]any{
			"type":      "keep_alive_session_gone",
			"node_id":   nodeID,
			"node_name": nodeName,
			"message":   fmt.Sprintf("节点「%s」云端会话已终止回收，已自动停机并下线关联部署", nodeName),
			"timestamp": nowISO,
		})
		return HeartbeatResult{
			OK:             false,
			Alive:          false,
			SessionGone:    true,
			NodeID:         nodeID,
			KeepAliveCount: prevCount,
			ErrorMessage:   "云端会话已终止回收",
			Message:        fmt.Sprintf("节点「%s」云端会话已终止回收，已自动标记停机并级联下线关联部署", nodeName),
		}, nil
	}

	// 场景 B：瞬时网络抖动或临时报错 → 写入脱敏告警并记录退避（绝不篡改 last_keep_alive_at 与 status）。
	if res.ErrorMessage != "" || !res.Alive {
		safeErr := SanitizeLogError(res.ErrorMessage, 200)
		if safeErr == "" {
			safeErr = "保活探测瞬时超时，将在退避后自动重试"
		}
		saveErr := db.RunWithRetry(ctx, 3, func() error {
			err := s.store.SQL.QueryRowContext(ctx, `UPDATE pool_nodes
				SET last_keep_alive_error=?, heartbeat_result_revision=?, heartbeat_failed_at=?, updated_at=?
				WHERE id=? AND mode=? AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=? AND status IN ('running','warm')
				AND colab_presence_revision-keep_alive_count=? AND heartbeat_result_revision<? RETURNING keep_alive_count`,
				safeErr, ticket, nowISO, nowISO, nodeID, mode, accountID, colabEp, externalAtStart, ticket).Scan(&prevCount)
			if errors.Is(err, sql.ErrNoRows) {
				readErr := s.store.Reader().QueryRowContext(ctx, "SELECT keep_alive_count FROM pool_nodes WHERE id=?", nodeID).Scan(&prevCount)
				if errors.Is(readErr, sql.ErrNoRows) {
					return ErrNodeNotFound
				}
				return readErr
			}
			return err
		})
		if saveErr != nil {
			if errors.Is(saveErr, ErrNodeNotFound) && !automatic {
				return HeartbeatResult{}, ErrNodeNotFound
			}
			return heartbeatSaveFailure(nodeID, prevCount, saveErr), nil
		}
		aliveOnFailure := sourceType != "ssh"
		msg := fmt.Sprintf("节点「%s」本次心跳探测失败：%s", nodeName, safeErr)
		if sourceType == "ssh" {
			msg = fmt.Sprintf("自有主机节点「%s」连通探活失败：%s", nodeName, safeErr)
		}
		return HeartbeatResult{
			OK:             false,
			Alive:          aliveOnFailure,
			NodeID:         nodeID,
			KeepAliveCount: prevCount,
			ErrorMessage:   safeErr,
			Message:        msg,
		}, nil
	}

	// 场景 C：保活成功 → 无论有无 Telemetry 均强制落库刷新后的 proxy_url / proxy_token_encrypted / proxy_token_expires_at（BUG-V2-03）。
	encProxyToken := ""
	if res.ProxyToken != "" && s.vault != nil {
		enc, err := s.vault.Encrypt(res.ProxyToken)
		if err != nil {
			return heartbeatSaveFailure(nodeID, prevCount, err), nil
		}
		encProxyToken = enc
	}

	hb := HeartbeatResult{NodeID: nodeID}
	saveErr := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var externalPresence, applied int64
		var after observedRoute
		var times heartbeatTimes
		err = tx.QueryRowContext(ctx, `UPDATE pool_nodes
			SET keep_alive_count=keep_alive_count+1, colab_presence_revision=colab_presence_revision+1
			WHERE id=? AND mode=? AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=? AND status IN ('running','warm')
			  AND created_at=? AND COALESCE(cli_session_name,'')=?
			RETURNING keep_alive_count,colab_presence_revision-keep_alive_count,heartbeat_sample_revision,
				COALESCE(last_keep_alive_at,''), last_heartbeat_at, updated_at,
				created_at,COALESCE(cli_session_name,''),COALESCE(proxy_url,''),COALESCE(proxy_token_encrypted,'')`,
			nodeID, mode, accountID, colabEp, before.created, before.alias).Scan(&hb.KeepAliveCount, &externalPresence, &applied, &times.keepAlive, &times.heartbeat, &times.updated, &after.created, &after.alias, &after.url, &after.token)
		if errors.Is(err, sql.ErrNoRows) {
			return errHeartbeatNotApplied
		}
		if err != nil {
			return err
		}
		// 已确认的迟到成功也计数。采样仅在同一云端状态下按签发序号推进。
		// 清单重复确认存活不应丢掉新采样；路由或凭据已更新时，仅允许同一实例的遥测入库。
		adopt := ticket > applied && before.created == after.created && before.alias == after.alias
		sample, token := res, encProxyToken
		if externalPresence != externalAtStart && before != after {
			sample.ProxyURL, sample.ProxyTokenExpiresAt, token = "", "", ""
		}
		if adopt {
			times.advance(now)
			if err := saveHeartbeatSample(ctx, tx, nodeID, ticket, gpuBaseline, times, sessionOnly, sample, token); err != nil {
				return err
			}
		}
		hb.TokenRefreshed = adopt && token != ""
		var rowSourceType, rowGPUType string
		err = tx.QueryRowContext(ctx, `SELECT source_type, gpu_type, last_keep_alive_at, vram_total_gb, vram_used_gb, gpu_util_percent,
			gpu_temperature_c, disk_total_gb, disk_used_gb, ram_total_gb, ram_avail_gb, ram_observed FROM pool_nodes WHERE id=?`, nodeID).Scan(
			&rowSourceType, &rowGPUType, &hb.LastKeepAliveAt, &hb.VRAMTotalGB, &hb.VRAMUsedGB, &hb.GPUUtilPercent,
			&hb.GPUTemperatureC, &hb.DiskTotalGB, &hb.DiskUsedGB, &hb.RAMTotalGB, &hb.RAMAvailGB, &hb.RAMObserved)
		if err != nil {
			return err
		}
		if rowSourceType == "colab" && !hb.RAMObserved && hb.RAMTotalGB <= 0 {
			if usableRAM := colab.UsableRAMForGPU(rowGPUType); usableRAM > 0 {
				hb.RAMTotalGB = usableRAM
			}
		}
		return tx.Commit()
	})
	if saveErr != nil {
		if errors.Is(saveErr, errHeartbeatNotApplied) && !automatic {
			var exists bool
			if qErr := s.store.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE id=?)", nodeID).Scan(&exists); qErr == nil && !exists {
				return HeartbeatResult{}, ErrNodeNotFound
			}
		}
		return heartbeatSaveFailure(nodeID, prevCount, saveErr), nil
	}
	hb.OK, hb.Alive = true, true
	hb.VRAMPercent = CalcVRAMPercent(hb.VRAMUsedGB, hb.VRAMTotalGB)
	hb.Message = fmt.Sprintf("节点「%s」保活心跳成功（累计 %d 次）", nodeName, hb.KeepAliveCount)
	return hb, nil
}

type heartbeatTimes struct{ keepAlive, heartbeat, updated string }

func (times *heartbeatTimes) advance(now time.Time) {
	// 新心跳沿用秒精度；历史值可能有小数秒、时区偏移或 SQLite 空格分隔符。
	now = now.UTC().Truncate(time.Second)
	later := func(stored string) string {
		if at, ok := parseISOUTC(stored); ok && at.After(now) {
			return at.Format(time.RFC3339Nano)
		}
		return now.Format(time.RFC3339)
	}
	times.keepAlive = later(times.keepAlive)
	times.heartbeat = later(times.heartbeat)
	times.updated = later(times.updated)
}

func saveHeartbeatSample(ctx context.Context, tx *sql.Tx, nodeID string, ticket, gpuBaseline int64, times heartbeatTimes, sessionOnly bool, res KeepAliveResult, encProxyToken string) error {
	// df 与系统内存可独立成功。缺少 GPU 总量或未观测到系统内存时用 NULL 保留已有观测，绝不用 0 覆盖已有观测值；完整采样的零值照常写入。
	var gpuTotal, gpuUsed, gpuUtil, temp, diskTotal, ramTotal, ramAvail any
	var diskUsed float64
	ramObserved := false
	if sample := res.Telemetry; sample != nil {
		if total := RoundFloat(sample.VRAMTotalGB, 2); total > 0 {
			gpuTotal = total
			gpuUsed = min(RoundFloat(sample.VRAMUsedGB, 2), total)
			gpuUtil = RoundFloat(sample.GPUUtilPercent, 1)
			if sample.GPUTemperatureC != nil {
				temp = RoundFloat(*sample.GPUTemperatureC, 1)
			}
		}
		diskUsed = RoundFloat(sample.DiskUsedGB, 2)
		if total := RoundFloat(sample.DiskTotalGB, 2); total > 0 {
			diskTotal = total
			diskUsed = min(diskUsed, total)
		}
		if sample.RAMObserved {
			if total := RoundFloat(sample.RAMTotalGB, 2); total > 0 {
				avail := RoundFloat(sample.RAMAvailGB, 2)
				if avail < 0 {
					avail = 0
				}
				if avail > total {
					avail = total
				}
				ramTotal = total
				ramAvail = avail
				ramObserved = true
			}
		}
	}
	if gpuTotal != nil {
		// 仅核对发起心跳以来是否存在更新的生命周期变更或部署探活样本（gpu_sample_revision > gpuBaseline）；
		// 不主动推进 gpu_sample_revision，既拒绝重置/停服后的迟到显存回写，又不干扰在途部署状态跃迁栅栏。
		var curSampleRev int64
		if err := tx.QueryRowContext(ctx, "SELECT gpu_sample_revision FROM pool_nodes WHERE id=?", nodeID).Scan(&curSampleRev); err != nil {
			return err
		}
		if curSampleRev > gpuBaseline {
			gpuTotal, gpuUsed, gpuUtil, temp = nil, nil, nil, nil
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE pool_nodes SET heartbeat_sample_revision=?, last_keep_alive_at=?, last_heartbeat_at=?,
		last_keep_alive_error=CASE WHEN heartbeat_result_revision<? THEN NULL ELSE last_keep_alive_error END,
		heartbeat_failed_at=CASE WHEN heartbeat_result_revision<? THEN NULL ELSE heartbeat_failed_at END,
		updated_at=CASE WHEN heartbeat_result_revision<? THEN ? ELSE updated_at END,
		heartbeat_result_revision=CASE WHEN heartbeat_result_revision<? THEN ? ELSE heartbeat_result_revision END,
		idle_seconds=CASE WHEN ? THEN idle_seconds ELSE 0 END,
		vram_total_gb=COALESCE(?,vram_total_gb), vram_used_gb=COALESCE(?,vram_used_gb),
		gpu_util_percent=COALESCE(?,gpu_util_percent), gpu_temperature_c=COALESCE(?,gpu_temperature_c),
		vram_used_observed=vram_used_observed OR ?, gpu_util_observed=gpu_util_observed OR ?,
		disk_total_gb=COALESCE(?,disk_total_gb),
		disk_used_gb=CASE WHEN ? THEN ? WHEN ? THEN CASE WHEN disk_total_gb>0 AND disk_total_gb<? THEN disk_total_gb ELSE ? END ELSE disk_used_gb END,
		ram_total_gb=COALESCE(?,ram_total_gb), ram_avail_gb=COALESCE(?,ram_avail_gb),
		ram_observed=ram_observed OR ?,
		proxy_url=CASE WHEN ?<>'' THEN ? ELSE proxy_url END,
		proxy_token_encrypted=CASE WHEN ?<>'' THEN ? ELSE proxy_token_encrypted END,
		proxy_token_expires_at=CASE WHEN ?<>'' THEN ? ELSE proxy_token_expires_at END
		WHERE id=?`, ticket, times.keepAlive, times.heartbeat,
		ticket, ticket, ticket, times.updated, ticket, ticket, sessionOnly && res.Telemetry == nil,
		gpuTotal, gpuUsed, gpuUtil, temp, gpuUsed != nil, gpuUtil != nil,
		diskTotal, diskTotal != nil, diskUsed, diskUsed > 0, diskUsed, diskUsed,
		ramTotal, ramAvail, ramObserved,
		res.ProxyURL, res.ProxyURL, encProxyToken, encProxyToken, res.ProxyTokenExpiresAt, res.ProxyTokenExpiresAt, nodeID)
	return err
}

var errHeartbeatNotApplied = errors.New("节点状态已被其他云端观测更新，本次心跳结果未应用")

func heartbeatSaveFailure(nodeID string, count int, err error) HeartbeatResult {
	var message string
	switch {
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, ErrNodeNotFound):
		message = "节点记录已不存在或状态已变更，本次心跳结果未保存"
	case errors.Is(err, errHeartbeatNotApplied):
		message = errHeartbeatNotApplied.Error()
	case errors.Is(err, ErrNodeStateConflict):
		message = err.Error()
	default:
		message = "心跳结果未保存：" + core.HumanizeInternalError("数据库暂不可用，请稍后重试", err)
	}
	return HeartbeatResult{NodeID: nodeID, KeepAliveCount: count, Message: message, ErrorMessage: message}
}

func (s *Service) publishPoolEvent(ctx context.Context, payload map[string]any) {
	if s.bus == nil {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = s.bus.Publish(ctx, TopicPoolEvents, raw)
}
