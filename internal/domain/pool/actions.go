// 本文件实现算力节点停机释放（含防双重记账与停费二次复核）、跨账号游离卡扫描与默认零依赖操作器。
package pool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// StopNode 安全停机并释放节点：执行云端停费二次复核、防双重记账结算尾差、同事务级联下线关联推理部署。
func (s *Service) StopNode(ctx context.Context, nodeID string, req StopNodeRequest, actor string) (StopNodeResult, error) {
	node, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return StopNodeResult{}, err
	}
	activeMode := string(s.effectiveMode(ctx))
	if node.Mode != activeMode {
		return StopNodeResult{}, fmt.Errorf("%w: 节点属于 %s 模式，与当前运行模式（%s）不一致，已拒绝跨模式停机操作", ErrNodeStateConflict, node.Mode, activeMode)
	}
	if node.Status == "stopped" && node.VerifiedStopped {
		return existingStopReceipt(node, true), nil
	}
	if node.LockHolder != nil && *node.LockHolder != "" && !req.Force {
		return StopNodeResult{}, fmt.Errorf("%w: 节点当前被「%s」独占锁定，请先解锁或传入 force=true 强制释放", ErrNodeStateConflict, *node.LockHolder)
	}
	ctx, unguard, err := s.store.GuardTrainingReservation(ctx, node.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return StopNodeResult{}, ErrNodeNotFound
	}
	if err != nil {
		return StopNodeResult{}, err
	}
	defer unguard()
	// 保护登记前可能已有其他请求认领。主库复查后再执行远端操作，并核对归属账号与端点一致防漂移。
	snapAccountID := strings.TrimSpace(derefStr(node.AccountID))
	snapColabEp := strings.TrimSpace(derefStr(node.ColabEndpoint))
	var holder, mode, created, curAccID, curEp string
	if err := s.store.SQL.QueryRowContext(ctx, "SELECT COALESCE(lock_holder,''),mode,created_at,COALESCE(account_id,''),TRIM(COALESCE(colab_endpoint,'')) FROM pool_nodes WHERE id=?", node.ID).Scan(&holder, &mode, &created, &curAccID, &curEp); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StopNodeResult{}, ErrNodeNotFound
		}
		return StopNodeResult{}, err
	}
	if mode != activeMode || created != node.CreatedAt || strings.TrimSpace(curAccID) != snapAccountID || curEp != snapColabEp {
		return StopNodeResult{}, fmt.Errorf("%w: 节点已重新登记、归属已变更或运行模式已变化，请刷新后重试", ErrNodeStateConflict)
	}
	if !req.Force {
		if strings.TrimSpace(holder) != "" {
			return StopNodeResult{}, ErrNodeStateConflict
		}
		if err := s.checkActiveTrainingOnNode(ctx, node.ID); err != nil {
			return StopNodeResult{}, err
		}
	}

	enforceCheck := true
	if req.EnforceDoubleCheck != nil {
		enforceCheck = *req.EnforceDoubleCheck
	}

	verifiedStopped := true
	// 在发起云端释放外联之前冻结未定位胜卡告警核销截止时刻，避免释卡耗时期间同端点复用新产生的告警被滞后 now 误关。
	releaseStarted := s.nowUTC()
	if node.SourceType == "colab" {
		relReq := ReleaseRuntimeRequest{
			NodeID:             node.ID,
			AccountID:          derefStr(node.AccountID),
			ColabEndpoint:      derefStr(node.ColabEndpoint),
			EndpointURL:        derefStr(node.EndpointURL),
			CLISessionName:     derefStr(node.CLISessionName),
			EnforceDoubleCheck: enforceCheck,
			Mode:               node.Mode,
		}
		verified, relErr := s.operator.ReleaseRuntime(ctx, relReq)
		if relErr != nil {
			if errors.Is(relErr, ErrStopNotVerified) {
				return StopNodeResult{}, relErr
			}
			return StopNodeResult{}, fmt.Errorf("远端云主机释放失败: %s", SanitizeLogError(relErr.Error(), 200))
		}
		if enforceCheck && !verified {
			return StopNodeResult{}, ErrStopNotVerified
		}
		verifiedStopped = verified
		if node.Mode == string(core.ModeLive) {
			// 云端已返回本次策略所需的释放回执。浏览器断线后仍应关闭路由并完成本地结算。
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
		}
	} else {
		// 停用自有 SSH 节点时同步断开底层持久隧道与本机端口转发，根治连接与监听端口泄漏。
		s.invalidateNodeTunnel(node.ID)
	}

	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "手动释放停机"
	}
	now := s.nowUTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")

	var plan SettlementPlan
	var cascaded int
	var alreadyRecorded bool
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		alreadyRecorded = false
		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		if err := lockSettlementAccount(ctx, tx, s.store.Dialect, snapAccountID); err != nil {
			return err
		}
		verifiedFlag := 0
		if verifiedStopped {
			verifiedFlag = 1
		}
		const stopGuard = ` AND created_at=? AND COALESCE(account_id,'')=? AND TRIM(COALESCE(colab_endpoint,''))=? AND (? OR (TRIM(COALESCE(lock_holder,''))='' AND NOT EXISTS(
 SELECT 1 FROM training_jobs WHERE node_id=pool_nodes.id AND status IN ('preparing','training','saving') AND finished_at='')))`
		var liveName, liveGPUType, stoppedAtISO string
		var liveCUPerHour float64
		var changed int64
		scanErr := tx.QueryRowContext(ctx,
			`UPDATE pool_nodes
			 SET status = 'stopped',
			     stopped_at = COALESCE(NULLIF(stopped_at, ''), ?),
			     lock_holder = NULL, locked_at = NULL,
			     keep_alive_enabled = 0, verified_stopped = ?,
			     proxy_token_encrypted = CASE WHEN ? = 1 THEN '' ELSE proxy_token_encrypted END,
			     jupyter_kernel_id = CASE WHEN ? = 1 THEN NULL ELSE jupyter_kernel_id END,
			     gpu_revision=gpu_revision+1, gpu_sample_revision=gpu_revision+1,
			     heartbeat_revision=heartbeat_revision+1, heartbeat_sample_revision=heartbeat_revision+1, heartbeat_result_revision=heartbeat_revision+1,
			     vram_used_gb = 0.0, gpu_util_percent = 0.0, vram_used_observed = FALSE, gpu_util_observed = FALSE,
			     ram_avail_gb = 0.0, ram_observed = FALSE,
			     gpu_temperature_c = NULL, heartbeat_failed_at = NULL, last_keep_alive_error = NULL,
			     updated_at = ?
			 WHERE id = ? AND mode = ? AND status <> 'stopped'`+stopGuard+`
			 RETURNING name, gpu_type, cu_per_hour, COALESCE(NULLIF(stopped_at, ''), updated_at)`,
			nowISO, verifiedFlag, verifiedFlag, verifiedFlag, nowISO, node.ID, activeMode, node.CreatedAt, snapAccountID, snapColabEp, req.Force,
		).Scan(&liveName, &liveGPUType, &liveCUPerHour, &stoppedAtISO)
		if scanErr == nil {
			changed = 1
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}
		plan = SettlementPlan{}
		cascaded = 0
		var confirmed int64
		if changed == 0 {
			var conflict bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE id=? AND NOT (mode=? `+stopGuard+`))`, node.ID, activeMode, node.CreatedAt, snapAccountID, snapColabEp, req.Force).Scan(&conflict); err != nil {
				return err
			}
			if conflict {
				return ErrNodeStateConflict
			}
			if verifiedStopped {
				upErr := tx.QueryRowContext(ctx, `UPDATE pool_nodes
					SET verified_stopped = 1,
					    stopped_at = COALESCE(NULLIF(stopped_at, ''), ?),
					    lock_holder = NULL, locked_at = NULL,
					    proxy_token_encrypted = '', jupyter_kernel_id = NULL,
					    gpu_temperature_c = NULL, heartbeat_failed_at = NULL, last_keep_alive_error = NULL,
					    updated_at = ?
					WHERE id = ? AND mode = ? AND status = 'stopped' AND verified_stopped = 0`+stopGuard+`
					RETURNING COALESCE(NULLIF(stopped_at, ''), updated_at)`, nowISO, nowISO, node.ID, activeMode, node.CreatedAt, snapAccountID, snapColabEp, req.Force).Scan(&stoppedAtISO)
				if upErr == nil {
					confirmed = 1
				} else if !errors.Is(upErr, sql.ErrNoRows) {
					return upErr
				}
			}
			if confirmed == 0 {
				// 并发停机或自动清理已经完成，迟到的回执不能再次结算、下线模型或降低确认级别。
				var stored bool
				err := tx.QueryRowContext(ctx, `SELECT verified_stopped FROM pool_nodes WHERE id=? AND mode=? AND status='stopped'`, node.ID, activeMode).Scan(&stored)
				if errors.Is(err, sql.ErrNoRows) {
					if !verifiedStopped {
						return ErrNodeNotFound
					}
				} else if err != nil {
					return err
				}
				verifiedStopped = verifiedStopped || stored
				alreadyRecorded = true
				return nil
			}
		}
		if changed == 1 && node.SourceType == "colab" && node.AccountID != nil && *node.AccountID != "" {
			var calcErr error
			plan, calcErr = settleCloudNodeStopInTx(
				ctx, tx, s.store.Dialect, node.ID, *node.AccountID, node.AccountAlias,
				liveName, liveGPUType, node.Mode, liveCUPerHour, node.CreatedAt, reason, now,
			)
			if calcErr != nil {
				return calcErr
			}
		}

		if changed == 1 {
			cascaded, err = CascadeStopNodeDeploymentsInTx(ctx, tx, node.ID, reason, nowISO)
			if err != nil {
				return err
			}

		}
		if (changed == 1 || confirmed == 1) && node.Mode == string(core.ModeLive) && node.AccountID != nil && *node.AccountID != "" {
			if err := RecalculateAccountBurnRateInTx(ctx, tx, *node.AccountID, node.Mode, nowISO); err != nil {
				return err
			}
		}

		if (changed == 1 || confirmed == 1) && node.Mode == string(core.ModeLive) && node.SourceType == "colab" && strings.TrimSpace(derefStr(node.AccountID)) != "" {
			if _, _, err := advanceAccountSyncRevisionInTx(ctx, tx, derefStr(node.AccountID)); err != nil {
				return err
			}
		}
		if verifiedStopped && (changed == 1 || confirmed == 1) && node.SourceType == "colab" {
			if err := ResolveWinnerNoticesForEndpoint(ctx, tx, node.Mode, derefStr(node.AccountID), derefStr(node.ColabEndpoint), "显卡池已确认该端点停机，自动关闭提示", releaseStarted); err != nil {
				return err
			}
		}
		auditName := node.Name
		if changed == 1 && strings.TrimSpace(liveName) != "" {
			auditName = liveName
		}
		auditDetail := fmt.Sprintf("停用节点「%s」（本地账本补记 %.4f CU，防重扣跳过=%v，级联下线部署 %d 个）",
			auditName, plan.SettledCU, plan.DedupSkipped, cascaded)
		if changed == 0 && confirmed == 1 {
			auditDetail = fmt.Sprintf("完成未核实停机节点「%s」的云端停费二次复核确认（无重复结算）", node.Name)
		}
		if strings.TrimSpace(stoppedAtISO) == "" {
			stoppedAtISO = nowISO
		}
		auditMeta := map[string]any{
			"settled_cu":           plan.SettledCU,
			"already_synced_cu":    plan.AlreadySyncedCU,
			"dedup_skipped":        plan.DedupSkipped,
			"verified_stopped":     verifiedStopped,
			"recheck_upgrade":      changed == 0 && confirmed == 1,
			"cascaded_deployments": cascaded,
			"mode":                 node.Mode,
			"stopped_at":           stoppedAtISO,
		}
		if accID := strings.TrimSpace(derefStr(node.AccountID)); accID != "" {
			auditMeta["account_id"] = accID
		}
		if ep := strings.TrimSpace(derefStr(node.ColabEndpoint)); ep != "" {
			auditMeta["colab_endpoint"] = ep
		}
		if err := writeAuditInTx(ctx, tx, actor, "pool.node_stopped", node.ID, "ok",
			auditDetail, auditMeta, nowISO); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return StopNodeResult{}, err
	}
	if alreadyRecorded {
		return existingStopReceipt(node, verifiedStopped), nil
	}
	s.invalidateNodeTunnel(node.ID)
	s.InvalidateRemoteNode(node.ID)

	msg := nodeStopMessage(node, verifiedStopped)
	// 演练模式不涉及谷歌官方对账，确认停用后立即清除记录；
	// 实机云端卡停机确认后保留 72 小时对账结算窗（status='stopped', verified_stopped=1），
	// 用于保护延迟官方出账归属、多卡分摊与旧端点复用防污染卫兵，超窗后自动清理，用户亦可手动清除。
	if node.SourceType == "colab" && verifiedStopped {
		if node.Mode != string(core.ModeLive) {
			if cleared, cErr := s.ClearStoppedNodes(ctx, []string{node.ID}, actor); cErr == nil && cleared.Removed > 0 {
				msg += "，记录已自动清除"
			}
		} else {
			msg += "，停机记录将保留 72 小时用于对账保护（也可手动清除）"
		}
	}
	if plan.DedupSkipped {
		msg += fmt.Sprintf("（该时段已有 %.4f CU 官方同步流水，本地账本无需补记）", plan.AlreadySyncedCU)
	} else if plan.SettledCU > 0 {
		msg += fmt.Sprintf("，本地账本按估算补记 %.4f CU", plan.SettledCU)
	}
	return StopNodeResult{
		OK:                  true,
		NodeID:              node.ID,
		Status:              "stopped",
		VerifiedStopped:     verifiedStopped,
		SettledCU:           plan.SettledCU,
		AlreadySyncedCU:     plan.AlreadySyncedCU,
		SettledMinutes:      plan.SettledMinutes,
		DedupSkipped:        plan.DedupSkipped,
		CascadedDeployments: cascaded,
		Message:             msg,
	}, nil
}

func existingStopReceipt(node NodeOut, verified bool) StopNodeResult {
	return StopNodeResult{
		OK: true, NodeID: node.ID, Status: "stopped", VerifiedStopped: verified,
		Message: nodeStopMessage(node, verified) + "，本次未重复结算",
	}
}

// StartNode 重新启用已停用的自有 SSH 显卡节点（非 SSH 节点拒绝 400；已运行幂等返回；实机模式先执行短超时探活）。
func (s *Service) StartNode(ctx context.Context, nodeID, actor string) (NodeOut, error) {
	node, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return NodeOut{}, err
	}
	activeMode := string(s.effectiveMode(ctx))
	if node.Mode != activeMode {
		return NodeOut{}, fmt.Errorf("%w: 节点属于 %s 模式，与当前运行模式（%s）不一致，已拒绝跨模式启用操作", ErrNodeStateConflict, node.Mode, activeMode)
	}
	if node.SourceType != "ssh" {
		return NodeOut{}, fmt.Errorf("%w: 仅自有安全外壳（SSH）节点支持重新启用，云端显卡释放后请重新抢卡", ErrInvalidInput)
	}
	if node.Status == "running" {
		return node, nil
	}

	nowISO := s.nowISO()
	var host, user, authType, credEnc string
	var port int
	probedLive := false
	if node.Mode == string(core.ModeLive) {
		probedLive = true
		if qErr := s.store.SQL.QueryRowContext(
			ctx,
			`SELECT COALESCE(ssh_host, ''), COALESCE(ssh_port, 22), COALESCE(ssh_user, ''), COALESCE(ssh_auth_type, 'password'), COALESCE(ssh_credential_encrypted, '')
			 FROM pool_nodes WHERE id = ? AND mode = ? AND source_type = 'ssh'`,
			node.ID, activeMode,
		).Scan(&host, &port, &user, &authType, &credEnc); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return NodeOut{}, ErrNodeNotFound
			}
			return NodeOut{}, fmt.Errorf("读取自有 SSH 节点配置失败: %w", qErr)
		}
		var probeErr error
		if s.sshReachabilityProbe != nil {
			cred, decErr := s.vault.Decrypt(credEnc)
			if decErr != nil {
				return NodeOut{}, fmt.Errorf("%w: 解密自有 SSH 节点凭据失败，请先编辑更新口令或私钥", ErrInvalidInput)
			}
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			probeErr = s.sshReachabilityProbe(probeCtx, colab.SSHDirectOptions{
				NodeID:           node.ID,
				Host:             host,
				Port:             port,
				User:             user,
				AuthType:         authType,
				Credential:       cred,
				HandshakeTimeout: 5 * time.Second,
			})
			cancel()
		} else {
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			kaRes, kaErr := s.operator.PingKeepAlive(probeCtx, KeepAliveRequest{
				NodeID: node.ID,
				Mode:   node.Mode,
			})
			cancel()
			if kaErr != nil {
				probeErr = kaErr
			} else if !kaRes.Alive || strings.TrimSpace(kaRes.ErrorMessage) != "" {
				msg := strings.TrimSpace(kaRes.ErrorMessage)
				if msg == "" {
					msg = "目标主机无响应"
				}
				probeErr = errors.New(msg)
			}
		}
		if probeErr != nil {
			safeErr := SanitizeLogError(probeErr.Error(), 200)
			if safeErr == "" {
				safeErr = "连通探活超时或认证失败"
			}
			failNowISO := s.nowISO()
			// 写回探活失败报错时同步校验五列连接配置快照，避免探活窗口内用户修正配置后仍被旧超时报错覆写。
			if persistErr := db.RunWithRetry(ctx, 3, func() error {
				_, execErr := s.store.SQL.ExecContext(
					ctx,
					`UPDATE pool_nodes SET last_keep_alive_error = ?, updated_at = ?
					 WHERE id = ? AND mode = ? AND source_type = 'ssh' AND status <> 'running'
					   AND COALESCE(ssh_host, '') = ? AND COALESCE(ssh_port, 22) = ?
					   AND COALESCE(ssh_user, '') = ? AND COALESCE(ssh_auth_type, 'password') = ?
					   AND COALESCE(ssh_credential_encrypted, '') = ?`,
					safeErr, failNowISO, node.ID, activeMode, host, port, user, authType, credEnc,
				)
				return execErr
			}); persistErr != nil {
				log.Printf("[星穹二代] 写回自有节点探活失败报错受阻（节点=%s）：%s", node.ID, SanitizeLogError(persistErr.Error(), 160))
			}
			return NodeOut{}, fmt.Errorf("%w: 自有主机当前不可连通，无法重新启用：%s", ErrInvalidInput, safeErr)
		}
	}

	nowISO = s.nowISO()
	if err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		var execRes sql.Result
		var execErr error
		if probedLive {
			// 重新启用时同步推进心跳与遥测修订号，彻底作废停机前遗留的旧在途心跳回执。
			execRes, execErr = tx.ExecContext(
				ctx,
				`UPDATE pool_nodes
				 SET status = 'running', verified_stopped = 0, stopped_at = '', last_keep_alive_error = NULL, heartbeat_failed_at = NULL,
				     heartbeat_revision = heartbeat_revision + 1,
				     heartbeat_sample_revision = heartbeat_revision + 1,
				     heartbeat_result_revision = heartbeat_revision + 1,
				     gpu_revision = gpu_revision + 1,
				     gpu_sample_revision = gpu_revision + 1,
				     last_heartbeat_at = ?, updated_at = ?
				 WHERE id = ? AND source_type = 'ssh' AND mode = ? AND status <> 'running'
				   AND COALESCE(ssh_host, '') = ? AND COALESCE(ssh_port, 22) = ?
				   AND COALESCE(ssh_user, '') = ? AND COALESCE(ssh_auth_type, 'password') = ?
				   AND COALESCE(ssh_credential_encrypted, '') = ?`,
				nowISO, nowISO, node.ID, activeMode, host, port, user, authType, credEnc,
			)
		} else {
			execRes, execErr = tx.ExecContext(
				ctx,
				`UPDATE pool_nodes
				 SET status = 'running', verified_stopped = 0, stopped_at = '', last_keep_alive_error = NULL, heartbeat_failed_at = NULL,
				     heartbeat_revision = heartbeat_revision + 1,
				     heartbeat_sample_revision = heartbeat_revision + 1,
				     heartbeat_result_revision = heartbeat_revision + 1,
				     gpu_revision = gpu_revision + 1,
				     gpu_sample_revision = gpu_revision + 1,
				     last_heartbeat_at = ?, updated_at = ?
				 WHERE id = ? AND source_type = 'ssh' AND mode = ? AND status <> 'running'`,
				nowISO, nowISO, node.ID, activeMode,
			)
		}
		if execErr != nil {
			return execErr
		}
		affected, affErr := execRes.RowsAffected()
		if affErr != nil {
			return affErr
		}
		if affected == 0 {
			var curStatus, curMode string
			qErr := tx.QueryRowContext(ctx, `SELECT status, mode FROM pool_nodes WHERE id = ?`, node.ID).Scan(&curStatus, &curMode)
			if errors.Is(qErr, sql.ErrNoRows) {
				return ErrNodeNotFound
			}
			if qErr != nil {
				return qErr
			}
			return fmt.Errorf("%w: 启用探活期间节点状态或连接配置已变更，请刷新后重试", ErrNodeStateConflict)
		}
		if err := writeAuditInTx(ctx, tx, actor, "pool.ssh_node_started", node.ID, "ok",
			fmt.Sprintf("重新启用自有安全外壳节点「%s」", node.Name), nil, nowISO); err != nil {
			return err
		}
		return tx.Commit()
	}); err != nil {
		if errors.Is(err, ErrNodeNotFound) || errors.Is(err, ErrNodeStateConflict) {
			return NodeOut{}, err
		}
		return NodeOut{}, fmt.Errorf("重新启用自有 SSH 节点失败: %w", err)
	}
	return s.GetNode(ctx, node.ID)
}

func nodeStopMessage(node NodeOut, verified bool) string {
	switch {
	case node.Mode == string(core.ModeSimulation):
		return fmt.Sprintf("演练节点「%s」已在站内停用", node.Name)
	case node.SourceType != "colab":
		return fmt.Sprintf("自有节点「%s」已在站内停用", node.Name)
	case verified:
		return fmt.Sprintf("已确认节点「%s」的 Google Colab 运行时已释放", node.Name)
	default:
		return fmt.Sprintf("已提交节点「%s」的 Google Colab 释放请求，尚待确认运行时状态", node.Name)
	}
}

// ScanOrphans 跨所有活跃计算账号扫描云端游离运行时，将本地未纳管的活跃实例登记为 orphan 告警态防幽灵扣费。
func (s *Service) ScanOrphans(ctx context.Context, actor string) (OrphanScanResult, error) {
	return s.ScanAccountsForUntracked(ctx, nil, actor)
}

// ScanAccountsForUntracked 扫描指定账号（为空则全部活跃计算账号）在谷歌侧的运行时，把本站未登记的实例
// 直接纳管为正常运行卡（开启保活、尽量取得真实开卡时间），并把历史遗留的游离卡升级为正常卡。
func (s *Service) ScanAccountsForUntracked(ctx context.Context, accountIDs []string, actor string) (OrphanScanResult, error) {
	activeMode := string(s.effectiveMode(ctx))
	onlyAccounts := map[string]bool{}
	for _, id := range accountIDs {
		if id = strings.TrimSpace(id); id != "" {
			onlyAccounts[id] = true
		}
	}
	res := OrphanScanResult{
		Items:     make([]OrphanNodeItem, 0),
		Errors:    make([]string, 0),
		ScannedAt: s.nowISO(),
	}
	// 演练模式严禁外联真实谷歌云端或混入真实计费卡，立即安全短路返回空结果。
	if activeMode != string(core.ModeLive) {
		return res, nil
	}

	// 外层仅读取目标账号编号清单；单账号迭代开始时实时重查活跃状态、最新邮箱、同步修订号与当前时刻，
	// 避免前序账号扫描耗时期间后序账号换绑邮箱或推进同步修订号导致错绑归属或静默丢单。
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id FROM accounts WHERE status = 'active' AND role IN ('compute', 'hybrid') ORDER BY created_at ASC`,
	)
	if err != nil {
		return res, fmt.Errorf("查询活跃计算账号失败: %w", err)
	}
	var targetAccountIDs []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			_ = rows.Close()
			return res, scanErr
		}
		if len(onlyAccounts) > 0 && !onlyAccounts[id] {
			continue
		}
		targetAccountIDs = append(targetAccountIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return res, fmt.Errorf("遍历活跃计算账号失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return res, err
	}

	type accPair struct {
		id       string
		alias    string
		email    string
		revision int64
	}
	successfulChecks := 0
	for _, accID := range targetAccountIDs {
		var acc accPair
		acc.id = accID
		qErr := s.store.Reader().QueryRowContext(
			ctx,
			`SELECT alias, email, sync_applied_revision FROM accounts WHERE id = ? AND status = 'active' AND role IN ('compute', 'hybrid')`,
			accID,
		).Scan(&acc.alias, &acc.email, &acc.revision)
		if errors.Is(qErr, sql.ErrNoRows) {
			// 扫描前序账号期间该账号已被停用、变更角色或删除，跳过即可。
			continue
		}
		if qErr != nil {
			return res, fmt.Errorf("重读活跃计算账号信息失败: %w", qErr)
		}
		defaultKeepAliveInterval := s.resolveDefaultKeepAliveInterval(ctx)
		candidates, err := s.scanCandidates(ctx, acc.id, activeMode)
		if err != nil {
			return res, err
		}
		known := make(map[string]scanCandidate, len(candidates))
		for _, c := range candidates {
			if prev, ok := known[c.ep]; !ok || prev.status == "stopped" {
				known[c.ep] = c
			}
		}
		var remotes []RemoteAssignment
		var info *colab.CCUInfo
		var scanErr error
		// 冻结云端读取开始前时刻：精确纳秒时刻用于本轮未定位告警冻结与核销截止，
		// 截断到秒的 scanStarted 与 stopped_at 精度对齐并偏保守，入库时据此拒绝期间已确认停机的端点。
		scanObservedAt := s.nowUTC()
		// 与账号同步一致：云端请求前一次性冻结本账号可核实的未定位胜卡提示（同时按端点索引供写事务 O(1) 命中，消除 N+1 查库）。
		noticeSnap, noticeErr := loadWinnerNoticesForScan(ctx, s.store.Reader(), acc.id, acc.email, scanObservedAt)
		noticeSnapLoaded := noticeErr == nil
		notices := noticeSnap.forMissing
		if !noticeSnapLoaded {
			notices = nil
		}
		scanStarted := scanObservedAt.Truncate(time.Second)
		if scanner, ok := s.operator.(inventoryScanner); ok {
			remotes, info, scanErr = scanner.ScanRemoteInventory(ctx, acc.id)
		} else {
			remotes, scanErr = s.operator.ScanRemoteAssignments(ctx, acc.id)
		}
		if errors.Is(scanErr, colab.ErrCLIProfileBusy) {
			res.BusyAccounts++
			continue
		}
		res.ScannedAccounts++
		if scanErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」扫描未完成：%s", acc.alias, SanitizeLogError(scanErr.Error(), 120)))
			if remotes == nil {
				continue
			}
		}
		// 远端拉取结束后先复核账号仍活跃且邮箱未换绑，防止拿旧邮箱清单污染新邮箱的独立观测或离线判定。
		var afterStatus, afterEmail string
		checkErr := s.store.Reader().QueryRowContext(ctx, `SELECT status, email FROM accounts WHERE id = ?`, acc.id).Scan(&afterStatus, &afterEmail)
		if errors.Is(checkErr, sql.ErrNoRows) || (checkErr == nil && (afterStatus != "active" || !strings.EqualFold(strings.TrimSpace(afterEmail), strings.TrimSpace(acc.email)))) {
			continue
		}
		if checkErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」复核邮箱归属失败：%s", acc.alias, SanitizeLogError(checkErr.Error(), 120)))
			continue
		}
		visible := endpointSet(remotes)
		// 先对谷歌侧已消失的本地旧卡执行二次复核并标停，避免旧卡在随后的库存观测中被计入 known 抵消未定位计数。
		vanishOut := s.markVanishedCloudNodesForScan(ctx, acc.id, activeMode, candidates, visible, &vanishedScanSnapshot{
			remotes:    remotes,
			info:       info,
			scanErr:    scanErr,
			observedAt: scanObservedAt,
		}, actor, &acc.revision)
		if vanishOut.err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」未完成离线复核，请同步账号后重试", acc.alias))
		}
		// 若离线二次复核已取得更新的官方用量与清单，优先采用最新快照记录库存观测；
		// 若无最新二次快照但离线复核出错或已反证发现首轮漏列的在线端点，跳过以陈旧首轮快照覆写已有观测。
		obsInfo := info
		obsRemotes := remotes
		if vanishOut.hasSecondInventory {
			obsInfo = vanishOut.secondInfo
			obsRemotes = vanishOut.secondRemotes
		} else if vanishOut.err != nil || vanishOut.discoveredOnline {
			obsInfo = nil
		}
		if obsInfo != nil {
			// markVanishedCloudNodes 存在外联窗口，写库存观测前再复核账号仍活跃且邮箱未换绑。
			var obsStatus, obsEmail string
			obsCheckErr := s.store.Reader().QueryRowContext(ctx, `SELECT status, email FROM accounts WHERE id = ?`, acc.id).Scan(&obsStatus, &obsEmail)
			if obsCheckErr == nil && obsStatus == "active" && strings.EqualFold(strings.TrimSpace(obsEmail), strings.TrimSpace(acc.email)) {
				listed := make([]string, 0, len(obsRemotes))
				for _, rem := range obsRemotes {
					listed = append(listed, rem.ColabEndpoint)
				}
				warning, err := RecordInventoryCheck(ctx, s.store, s.bus, acc.id, acc.revision, false, obsInfo, listed, s.nowUTC())
				if err != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」计费复核结果保存失败", acc.alias))
				} else if warning != "" {
					res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」%s", acc.alias, warning))
				}
			}
		}
		// 仅当首轮扫描无错、离线二次复核无错且未发现首轮漏列的在线端点时，才允许按缺失清单自动关闭未定位胜卡告警。
		if scanErr == nil && vanishOut.err == nil && !vanishOut.discoveredOnline && len(notices) > 0 {
			var closable []UnlocatedWinner
			if info != nil && !info.BalanceUnavailable {
				// 有官方用量背书时：必须严格校验实例数与燃速完整一致，绝不凭残缺清单误关真实计费告警。
				if isCompleteRemoteInventory(remotes, visible, info) {
					closable = notices
				}
			} else if checker, ok := s.operator.(runtimeAbsenceChecker); ok {
				// 无可用官方用量背书（例如公开 v1beta 接口）时：逐端点经 ConfirmRuntimeAbsent 核实缺失后再关闭。
				closable = confirmMissingWinnerNotices(ctx, checker, acc.id, notices, visible)
			}
			if len(closable) > 0 {
				if err := db.RunWithRetry(ctx, 3, func() error {
					tx, err := s.store.SQL.BeginTx(ctx, nil)
					if err != nil {
						return err
					}
					defer tx.Rollback()
					if err := CloseMissingWinnerNotices(ctx, tx, acc.id, acc.email, closable, visible, s.nowUTC()); err != nil {
						return err
					}
					return tx.Commit()
				}); err != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」未定位胜卡提示核对结果保存失败", acc.alias))
				}
			}
		}
		// 若离线二次复核取得了更新的清单，将首轮未列且本地尚未登记的新游离在线卡一并纳入本轮纳管；
		// 首轮漏列但本地已有记录的老卡保持不触发陈旧冻结告警核销，恪守 S55-M1602 防误关契约。
		adoptRemotes := remotes
		if vanishOut.hasSecondInventory && len(vanishOut.secondRemotes) > 0 {
			seenAdopt := make(map[string]bool, len(remotes))
			for _, rem := range remotes {
				if ep := strings.TrimSpace(rem.ColabEndpoint); ep != "" {
					seenAdopt[ep] = true
				}
			}
			for _, rem := range vanishOut.secondRemotes {
				ep := strings.TrimSpace(rem.ColabEndpoint)
				if ep == "" || seenAdopt[ep] {
					continue
				}
				if _, existsLocally := known[ep]; existsLocally {
					continue
				}
				seenAdopt[ep] = true
				adoptRemotes = append(adoptRemotes, rem)
			}
		}
		if len(adoptRemotes) == 0 {
			successfulChecks++
		}
		for _, rem := range adoptRemotes {
			ep := strings.TrimSpace(rem.ColabEndpoint)
			if ep == "" {
				res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」返回的云端实例缺少端点，无法登记", acc.alias))
				continue
			}
			// 实时取当前时刻，避免长循环后的复活或无开卡时间纳管写入早于停机时刻的旧时间戳。
			itemNow := s.nowUTC()
			itemNowISO := itemNow.Format("2006-01-02T15:04:05Z")
			// 能从官方 CLI 历史取到真实分配时间时用 node-adopt- 前缀（开卡时间准确），否则 node-orphan-（按发现时间）。
			createdISO := itemNowISO
			var runtimeStart string
			newID := "node-orphan-" + uuid.NewString()[:10]
			start, validStart := parseISOUTC(strings.TrimSpace(rem.CreatedAt))
			if validStart && start.Unix() > 0 && !start.After(itemNow.Add(time.Minute)) {
				// 容忍最多 60 秒时钟微小偏差，但落库时间严禁超前于当前时刻，避免与延迟出账上界及副卡清理条件冲突。
				if start.After(itemNow) {
					start = itemNow
				}
				runtimeStart = start.UTC().Format(time.RFC3339)
				createdISO = runtimeStart
				newID = "node-adopt-" + uuid.NewString()[:10]
			}
			region := RegionLabelFromEndpoint(ep)
			var regionArg any
			if region != "" {
				regionArg = region
			}
			gpuType := strings.TrimSpace(rem.GPUType)
			// CPU 会话没有显卡，不纳管进显卡池；端点已计入官方分配核对，本条清单项视为核对完成。
			if gpuType != "" && colab.IsCPUAccelerator(gpuType) {
				successfulChecks++
				continue
			}
			// 未知型号不再回退成 16 GB T4：按上报显存（缺失为 0）登记，并提示人工核对。
			vram := math.Max(0, rem.VRAMTotalGB)
			_, knownHardware := colab.LookupGPUSpec(gpuType)
			if !knownHardware && gpuType == "" {
				gpuType = "未知型号"
			}
			rate := rem.CUPerHour
			if rate < 0 {
				rate = 0
			}
			nodeName := fmt.Sprintf("自动纳管 %s（%s）", gpuType, acc.alias)
			before := known[ep]
			var registeredID string
			writeErr := db.RunWithRetry(ctx, 3, func() error {
				registeredID = ""
				tx, txErr := s.store.SQL.BeginTx(ctx, nil)
				if txErr != nil {
					return txErr
				}
				defer tx.Rollback()
				// 写事务内先按账号行锁复核活跃态与邮箱未换绑（严格保持先 accounts 后 pool_nodes 的锁序），
				// 若扫描期间已换绑邮箱或停用，直接放弃按旧快照写库。
				accCheckSQL := "SELECT status, email FROM accounts WHERE id = ?"
				if s.store.Dialect == db.DialectPostgres {
					accCheckSQL += " FOR UPDATE"
				}
				var curStatus, curEmail string
				if err := tx.QueryRowContext(ctx, accCheckSQL, acc.id).Scan(&curStatus, &curEmail); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return nil
					}
					return err
				}
				if curStatus != "active" || !strings.EqualFold(strings.TrimSpace(curEmail), strings.TrimSpace(acc.email)) {
					return nil
				}
				effRuntimeStart := runtimeStart
				effCreatedISO := createdISO
				effNewID := newID
				if effRuntimeStart != "" {
					// 72 小时旧端点复用防污染卫兵：若同账号同端点存在停机时刻不早于 rem.CreatedAt 的已确认停机留痕，
					// 判定该历史开卡时间属于旧会话，禁止用于新卡纳管 created_at 回拨或未核实停机复活。
					polluted, guardErr := hasStoppedEndpointAtOrAfter(ctx, tx, acc.id, activeMode, ep, start)
					if guardErr != nil {
						return guardErr
					}
					if polluted {
						effRuntimeStart = ""
						effCreatedISO = itemNowISO
						effNewID = "node-orphan-" + uuid.NewString()[:10]
					}
				}
				if effRuntimeStart != "" {
					if err := RecordRuntimeStart(ctx, tx, acc.id, activeMode, ep, start); err != nil {
						return err
					}
				}
				// 未核实的停机可能已做过本地结算。云端仍在线时恢复原卡，从这次确认开始计费，保留手动保活选择且不伪刷最近保活时间。
				if before.status == "stopped" {
					err := tx.QueryRowContext(ctx, `UPDATE pool_nodes SET status='running', stopped_at='', created_at=?, updated_at=?,
						last_heartbeat_at=?, keep_alive_enabled=COALESCE(keep_alive_manual,1),
						heartbeat_failed_at=NULL, last_keep_alive_error=NULL,
						colab_presence_revision=colab_presence_revision+1, cli_session_name=COALESCE(NULLIF(?, ''), cli_session_name),
						runtime_started_at=COALESCE(runtime_started_at, NULLIF(?, '')) WHERE id=? AND account_id=?
						AND source_type='colab' AND mode=? AND TRIM(colab_endpoint)=? AND status='stopped'
						AND verified_stopped=0 AND colab_presence_revision=? RETURNING id`,
						itemNowISO, itemNowISO, itemNowISO, strings.TrimSpace(rem.CLISessionName), effRuntimeStart, before.id, acc.id, activeMode, ep, before.revision).Scan(&registeredID)
					if errors.Is(err, sql.ErrNoRows) {
						return tx.Commit()
					}
					if err != nil {
						return err
					}
					if activeMode == string(core.ModeLive) {
						if err := BindNodeOwner(ctx, tx, acc.id, ep, acc.email); err != nil {
							return err
						}
						if err := RecalculateAccountBurnRateInTx(ctx, tx, acc.id, activeMode, itemNowISO); err != nil {
							return err
						}
					}
					if noticeSnapLoaded {
						if hits := noticeSnap.byEndpoint[ep]; len(hits) > 0 {
							if err := resolveFrozenWinnerNoticesInTx(ctx, tx, acc.id, hits, "游离扫描确认该端点已在显卡池登记，自动关闭提示", scanObservedAt); err != nil {
								return err
							}
						}
					} else if err := ResolveWinnerNoticesForEndpoint(ctx, tx, activeMode, acc.id, ep, "游离扫描确认该端点已在显卡池登记，自动关闭提示", scanObservedAt); err != nil {
						return err
					}
					if err := writeAuditInTx(ctx, tx, actor, "pool.node_revived", registeredID, "ok",
						fmt.Sprintf("云端巡检确认待复核节点「%s」仍在运行，已复活并恢复自动保活", before.name),
						map[string]any{"account_id": acc.id, "colab_endpoint": ep}, itemNowISO); err != nil {
						return err
					}
					return tx.Commit()
				}
				// 历史遗留的游离卡仍采用原有升级逻辑，回执引用其已登记的节点，不伪刷最近保活时间。
				var upgradedID string
				upErr := tx.QueryRowContext(ctx, `UPDATE pool_nodes
					SET status = 'running', stopped_at = '', keep_alive_enabled = COALESCE(keep_alive_manual,1), note = '',
					    name = CASE WHEN name LIKE '游离实例%' THEN ? ELSE name END,
					    allocated_region = COALESCE(NULLIF(allocated_region, ''), ?),
					    cli_session_name = COALESCE(NULLIF(cli_session_name, ''), NULLIF(?, '')),
					    created_at = CASE WHEN ? < created_at THEN ? ELSE created_at END, updated_at = ?
					WHERE account_id = ? AND TRIM(COALESCE(colab_endpoint, '')) = ? AND mode = ? AND source_type='colab' AND status = 'orphan'
					RETURNING id`,
					nodeName, regionArg, strings.TrimSpace(rem.CLISessionName), effCreatedISO, effCreatedISO, itemNowISO,
					acc.id, ep, activeMode).Scan(&upgradedID)
				if upErr != nil && !errors.Is(upErr, sql.ErrNoRows) {
					return upErr
				}
				// 上游响应晚于本地清理时，不能把之前见过的端点当作新显卡；既有活跃老卡趁本次实机清单核验顺带补齐归属哈希。
				if before.id != "" && upgradedID == "" {
					if activeMode == string(core.ModeLive) {
						if err := BindNodeOwner(ctx, tx, acc.id, ep, acc.email); err != nil {
							return err
						}
					}
					if before.status != "stopped" {
						hits := noticeSnap.byEndpoint[ep]
						if !noticeSnapLoaded || len(hits) > 0 {
							// 慢扫描在途期间本地节点可能已被并发删除或停机：写事务内必须实时复查库中仍存在活跃云卡，
							// 且以云端读取前冻结的 scanObservedAt 为截止时刻，绝不凭陈旧内存或滞后 itemNow 误关告警。
							var stillActive bool
							if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
								SELECT 1 FROM pool_nodes
								WHERE account_id = ? AND TRIM(colab_endpoint) = ? AND mode = ?
								  AND source_type = 'colab' AND status IN ('running', 'warm', 'orphan')
							)`, acc.id, ep, activeMode).Scan(&stillActive); err != nil {
								return err
							}
							if stillActive {
								if noticeSnapLoaded {
									if err := resolveFrozenWinnerNoticesInTx(ctx, tx, acc.id, hits, "游离扫描确认该端点已在显卡池登记，自动关闭提示", scanObservedAt); err != nil {
										return err
									}
								} else if err := ResolveWinnerNoticesForEndpoint(ctx, tx, activeMode, acc.id, ep, "游离扫描确认该端点已在显卡池登记，自动关闭提示", scanObservedAt); err != nil {
									return err
								}
							}
						}
					}
					return tx.Commit()
				}
				// 清单读取期间同端点可能已被另一轮扫描纳管、随后被释放并确认停机。
				// 这份清单早于停机证据，不能据此重新登记；端点真被复用时由下一轮扫描重新读取后纳管。
				if stoppedDuringScan, err := hasStoppedEndpointAtOrAfter(ctx, tx, acc.id, activeMode, ep, scanStarted); err != nil {
					return err
				} else if stoppedDuringScan {
					return tx.Commit()
				}
				// 本地此前没有记录时，扫描返回前也可能已收到同账号的退卡回执或正处于活跃实机抢卡在途/显存实测窗口。
				// 实机抢卡窗口内严禁游离扫描抢先新建 pool_nodes 记录，把新实例的入池或降级退卡交由抢卡引擎闭环决定。
				if activeMode == string(core.ModeLive) && before.id == "" && upgradedID == "" {
					raceActive, raceErr := AccountHasActiveLiveRaceInTx(ctx, tx, acc.id)
					if raceErr != nil {
						return raceErr
					}
					if raceActive {
						return tx.Commit()
					}
				}
				// 插入时核对序号，避免旧清单把已退的副卡作为新实例再次纳管；已知云卡同步写入保守可用内存规格基线（ram_observed=FALSE，待首次实测覆写）。
				estRAMTotal := RoundFloat(colab.UsableRAMForGPU(gpuType), 2)
				insert, execErr := tx.ExecContext(
					ctx,
					`INSERT INTO pool_nodes (
						id, name, note, source_type, account_id, gpu_type,
						vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
						ram_total_gb, ram_avail_gb, ram_observed,
						gpu_util_percent, cu_per_hour, status, endpoint_url, colab_endpoint, cli_session_name,
						keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, allocated_region,
						mode, verified_stopped, last_heartbeat_at, created_at, updated_at, runtime_started_at
					) SELECT ?, ?, '', 'colab', ?, ?, ?, 0.0, 195.0, 0.0, ?, 0.0, FALSE, 0.0, ?, 'running', ?, ?, ?, 1, ?, ?, ?, ?, 0, ?, ?, ?, NULLIF(?, '')
					  FROM accounts WHERE id=? AND status='active' AND (? OR sync_applied_revision=?) AND NOT EXISTS (
						SELECT 1 FROM pool_nodes WHERE account_id = ? AND TRIM(COALESCE(colab_endpoint, '')) = ? AND mode = ?
						AND source_type='colab' AND status IN ('running', 'warm', 'orphan')
					  )`,
					effNewID, nodeName, acc.id, gpuType, vram, estRAMTotal, rate, rem.EndpointURL, ep, strings.TrimSpace(rem.CLISessionName),
					defaultKeepAliveInterval, itemNowISO, regionArg, activeMode, itemNowISO, effCreatedISO, itemNowISO, effRuntimeStart,
					acc.id, activeMode != string(core.ModeLive), acc.revision, acc.id, ep, activeMode,
				)
				if execErr != nil {
					return execErr
				}
				count, err := insert.RowsAffected()
				if err != nil {
					return err
				}
				if count == 0 && upgradedID == "" {
					return tx.Commit()
				}
				if noticeSnapLoaded {
					if hits := noticeSnap.byEndpoint[ep]; len(hits) > 0 {
						if err := resolveFrozenWinnerNoticesInTx(ctx, tx, acc.id, hits, "游离扫描已将该端点纳管入显卡池，自动关闭提示", scanObservedAt); err != nil {
							return err
						}
					}
				} else if err := ResolveWinnerNoticesForEndpoint(ctx, tx, activeMode, acc.id, ep, "游离扫描已将该端点纳管入显卡池，自动关闭提示", scanObservedAt); err != nil {
					return err
				}
				if activeMode == string(core.ModeLive) {
					if err := BindNodeOwner(ctx, tx, acc.id, ep, acc.email); err != nil {
						return err
					}
					if err := RecalculateAccountBurnRateInTx(ctx, tx, acc.id, activeMode, itemNowISO); err != nil {
						return err
					}
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				registeredID = upgradedID
				if count > 0 {
					registeredID = effNewID
				}
				return nil
			})
			if writeErr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」登记游离实例失败：%s", acc.alias, SanitizeLogError(writeErr.Error(), 120)))
				continue
			}
			successfulChecks++
			if registeredID == "" {
				continue
			}
			if !knownHardware {
				res.Warnings = append(res.Warnings, fmt.Sprintf("账号「%s」的云端实例 %s 显卡型号无法识别（%s），已按 %.0f GB 显存登记，请核对", acc.alias, ep, gpuType, vram))
			}
			res.OrphansFound++
			res.Items = append(res.Items, OrphanNodeItem{
				AccountID:     acc.id,
				AccountAlias:  acc.alias,
				ColabEndpoint: ep,
				GPUType:       gpuType,
				VRAMTotalGB:   vram,
				CUPerHour:     rate,
				RegisteredID:  registeredID,
			})
		}
	}

	s.PurgeStoppedCloudNodes(ctx, actor)

	status := "ok"
	if len(res.Errors) > 0 {
		status = "warning"
		if successfulChecks == 0 {
			status = "error"
		}
	}
	err = writeAuditInTx(ctx, s.store.SQL, actor, "pool.orphan_scanned", "pool_nodes", status,
		fmt.Sprintf("游离实例巡检已扫描 %d 个账号，暂缓 %d 个，实际登记 %d 个实例，出现 %d 项错误", res.ScannedAccounts, res.BusyAccounts, res.OrphansFound, len(res.Errors)),
		map[string]any{"scanned_accounts": res.ScannedAccounts, "busy_accounts": res.BusyAccounts, "orphans_found": res.OrphansFound, "error_count": len(res.Errors)}, s.nowISO())
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("写入巡检审计失败：%s", SanitizeLogError(err.Error(), 120)))
	}
	return res, nil
}

// RecordRuntimeStart 仅补充已登记节点的显示证据，不回拨 created_at 或产生新的保活、费用和状态变更。
func RecordRuntimeStart(ctx context.Context, tx *sql.Tx, account, mode, endpoint string, start time.Time) error {
	// 同一账号可能再次分到旧端点，不能拿上次停机前的会话历史补本次开卡时间（使用不可变 stopped_at，与 updated_at 解耦）。
	polluted, err := hasStoppedEndpointAtOrAfter(ctx, tx, account, mode, endpoint, start)
	if err != nil || polluted {
		return err
	}
	cleanEndpoint := strings.TrimSpace(endpoint)
	if cleanEndpoint == "" {
		return nil
	}
	const matches = `source_type='colab' AND account_id=? AND mode=? AND TRIM(COALESCE(colab_endpoint,''))=?
		AND status IN ('running','warm','orphan') AND runtime_started_at IS NULL`
	rows, err := tx.QueryContext(ctx, "SELECT id,created_at FROM pool_nodes AS n WHERE "+matches+`
		AND NOT EXISTS (SELECT 1 FROM pool_nodes AS old
			WHERE old.account_id=n.account_id AND old.mode=n.mode AND old.source_type='colab'
			  AND TRIM(COALESCE(old.colab_endpoint,''))=TRIM(COALESCE(n.colab_endpoint,'')) AND old.status='stopped' AND old.verified_stopped=1
			  AND COALESCE(NULLIF(old.stopped_at,''), old.updated_at)>=?)`,
		account, mode, cleanEndpoint, start.UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id, created string
		if err := rows.Scan(&id, &created); err != nil {
			return err
		}
		// 已经看到节点运行之后才发生的“创建”不能归属这份历史记录。允许一分钟时钟偏差。
		if firstSeen, known := parseISOUTC(created); known && start.After(firstSeen.Add(time.Minute)) {
			continue
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE pool_nodes SET runtime_started_at=? WHERE id=? AND "+matches, start.UTC().Format(time.RFC3339), id, account, mode, cleanEndpoint); err != nil {
			return err
		}
	}
	return nil
}

// confirmMissingWinnerNotices 在无可用官方用量背书时逐端点复核不在清单里的未定位告警，
// 按端点去重调用 ConfirmRuntimeAbsent，仅放行明确确认已不在云端的告警。
func confirmMissingWinnerNotices(ctx context.Context, checker runtimeAbsenceChecker, accountID string, notices []UnlocatedWinner, visible map[string]bool) []UnlocatedWinner {
	checked := make(map[string]bool, len(notices))
	absent := make(map[string]bool, len(notices))
	var confirmed []UnlocatedWinner
	for _, n := range notices {
		ep := strings.TrimSpace(n.Endpoint)
		if !isRealCloudEndpoint(ep) || visible[ep] {
			continue
		}
		if !checked[ep] {
			if ctx.Err() != nil {
				break
			}
			gone, err := checker.ConfirmRuntimeAbsent(ctx, accountID, ep)
			checked[ep] = true
			absent[ep] = err == nil && gone
		}
		if absent[ep] {
			confirmed = append(confirmed, n)
		}
	}
	return confirmed
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil
	}
	v := ns.String
	return &v
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// defaultLocalOperator 是未注入真实谷歌驱动时的默认零外部依赖安全操作器。
type defaultLocalOperator struct{}

func (defaultLocalOperator) ReleaseRuntime(_ context.Context, req ReleaseRuntimeRequest) (bool, error) {
	if req.Mode != "simulation" {
		return false, ErrStopNotVerified
	}
	return true, nil
}

func (defaultLocalOperator) PingKeepAlive(_ context.Context, req KeepAliveRequest) (KeepAliveResult, error) {
	if req.Mode != "simulation" {
		return KeepAliveResult{}, errors.New("云端状态查询通道未配置")
	}
	temp := 42.0
	// 默认本地演练操作器不覆盖节点既有显存与磁盘总量（传 0 由 keepalive.go 保留原值，BUG-V2-P3-03）。
	return KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB:     0.0,
			VRAMUsedGB:      1.2,
			GPUUtilPercent:  4.0,
			GPUTemperatureC: &temp,
			DiskTotalGB:     0.0,
			DiskUsedGB:      24.0,
		},
	}, nil
}

func (defaultLocalOperator) ScanRemoteAssignments(_ context.Context, _ string) ([]RemoteAssignment, error) {
	return nil, nil
}
