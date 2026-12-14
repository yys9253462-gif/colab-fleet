// 本文件实现算力节点停机释放（含防双重记账与停费二次复核）、跨账号游离卡扫描与默认零依赖操作器。
package pool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	if node.Status == "stopped" && node.VerifiedStopped {
		return existingStopReceipt(node, true), nil
	}
	if node.LockHolder != nil && *node.LockHolder != "" && !req.Force {
		return StopNodeResult{}, fmt.Errorf("%w: 节点当前被「%s」独占锁定，请先解锁或传入 force=true 强制释放", ErrNodeStateConflict, *node.LockHolder)
	}
	ctx, unguard, err := s.store.GuardTrainingReservation(ctx, node.ID)
	if err != nil {
		return StopNodeResult{}, err
	}
	defer unguard()
	if !req.Force {
		if err := s.checkActiveTrainingOnNode(ctx, node.ID); err != nil {
			return StopNodeResult{}, err
		}
	}

	enforceCheck := true
	if req.EnforceDoubleCheck != nil {
		enforceCheck = *req.EnforceDoubleCheck
	}

	verifiedStopped := true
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

		verifiedFlag := 0
		if verifiedStopped {
			verifiedFlag = 1
		}
		transition, err := tx.ExecContext(ctx,
			`UPDATE pool_nodes
			 SET status = 'stopped', lock_holder = NULL, locked_at = NULL,
			     keep_alive_enabled = 0, verified_stopped = ?,
			     proxy_token_encrypted = CASE WHEN ? = 1 THEN '' ELSE proxy_token_encrypted END,
			     jupyter_kernel_id = CASE WHEN ? = 1 THEN NULL ELSE jupyter_kernel_id END,
			     vram_used_gb = 0.0, gpu_util_percent = 0.0, vram_used_observed = FALSE, gpu_util_observed = FALSE, updated_at = ?
			 WHERE id = ? AND status <> 'stopped'`, verifiedFlag, verifiedFlag, verifiedFlag, nowISO, node.ID)
		if err != nil {
			return err
		}
		changed, err := transition.RowsAffected()
		if err != nil {
			return err
		}
		plan = SettlementPlan{}
		cascaded = 0
		if changed == 0 {
			var confirmed int64
			if verifiedStopped {
				upgrade, err := tx.ExecContext(ctx, `UPDATE pool_nodes
					SET verified_stopped = 1, proxy_token_encrypted = '', jupyter_kernel_id = NULL, updated_at = ?
					WHERE id = ? AND status = 'stopped' AND verified_stopped = 0`, nowISO, node.ID)
				if err != nil {
					return err
				}
				confirmed, err = upgrade.RowsAffected()
				if err != nil {
					return err
				}
			}
			if confirmed == 0 {
				// 并发停机或自动清理已经完成，迟到的回执不能再次结算、下线模型或降低确认级别。
				var stored bool
				err := tx.QueryRowContext(ctx, `SELECT verified_stopped FROM pool_nodes WHERE id=? AND status='stopped'`, node.ID).Scan(&stored)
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
			if s.store.Dialect == db.DialectPostgres && node.Mode == string(core.ModeLive) {
				// PostgreSQL 读已提交下停机结算"先读批次后整体写回"会与同账号并发停机或余额同步互相覆盖，先按账号行锁串行。
				var lockedID string
				if err := tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id = ? FOR UPDATE", *node.AccountID).Scan(&lockedID); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			var calcErr error
			plan, calcErr = ComputeStopSettlement(
				ctx, tx, *node.AccountID, node.ID, node.Mode, node.CUPerHour, node.CreatedAt, now,
			)
			if calcErr != nil {
				return calcErr
			}
			if plan.SettledCU > 0 && !plan.DedupSkipped {
				note := fmt.Sprintf("节点停机估算补记：%s（%s）", node.Name, reason)
				if plan.AlreadySyncedCU > 0 {
					note = fmt.Sprintf("节点停机估算尾差补记（已扣除同步流水 %.4f CU）：%s", plan.AlreadySyncedCU, reason)
				}
				if err := WriteLedgerRecordInTx(
					ctx, tx, *node.AccountID, node.AccountAlias, node.ID, node.GPUType, node.Mode, note,
					plan.SettledMinutes, plan.SettledCU, nowISO,
				); err != nil {
					return err
				}
				// 仅实机模式扣减真实账号的 90 天算力批次与余额，严禁演练模式动用真实账务。
				if node.Mode == string(core.ModeLive) {
					// 账本按秒记录，批次是否到期必须按本次结算的完整时刻判断。
					if err := DeductAccountCUBatchesInTx(ctx, tx, *node.AccountID, plan.SettledCU, now.Format(time.RFC3339Nano)); err != nil {
						return err
					}
				}
			}
		}

		if changed == 1 {
			cascaded, err = CascadeStopNodeDeploymentsInTx(ctx, tx, node.ID, reason, nowISO)
			if err != nil {
				return err
			}

			if node.Mode == string(core.ModeLive) && node.AccountID != nil && *node.AccountID != "" {
				if err := RecalculateAccountBurnRateInTx(ctx, tx, *node.AccountID, node.Mode, nowISO); err != nil {
					return err
				}
			}
		}

		writeAuditInTx(ctx, tx, actor, "pool.node_stopped", node.ID, "ok",
			fmt.Sprintf("停用节点「%s」（本地账本补记 %.4f CU，防重扣跳过=%v，级联下线部署 %d 个）",
				node.Name, plan.SettledCU, plan.DedupSkipped, cascaded),
			map[string]any{
				"settled_cu":           plan.SettledCU,
				"already_synced_cu":    plan.AlreadySyncedCU,
				"dedup_skipped":        plan.DedupSkipped,
				"verified_stopped":     verifiedStopped,
				"cascaded_deployments": cascaded,
			}, nowISO)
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
	if node.SourceType != "ssh" {
		return NodeOut{}, fmt.Errorf("%w: 仅自有安全外壳（SSH）节点支持重新启用，云端显卡释放后请重新抢卡", ErrInvalidInput)
	}
	if node.Status == "running" {
		return node, nil
	}

	nowISO := s.nowISO()
	if node.Mode == string(core.ModeLive) {
		var host, user, authType, credEnc string
		var port int
		if qErr := s.store.SQL.QueryRowContext(
			ctx,
			`SELECT COALESCE(ssh_host, ''), COALESCE(ssh_port, 22), COALESCE(ssh_user, ''), COALESCE(ssh_auth_type, 'password'), COALESCE(ssh_credential_encrypted, '')
			 FROM pool_nodes WHERE id = ?`,
			node.ID,
		).Scan(&host, &port, &user, &authType, &credEnc); qErr != nil {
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
			_ = db.RunWithRetry(ctx, 3, func() error {
				_, execErr := s.store.SQL.ExecContext(
					ctx,
					`UPDATE pool_nodes SET last_keep_alive_error = ?, updated_at = ? WHERE id = ?`,
					safeErr, nowISO, node.ID,
				)
				return execErr
			})
			return NodeOut{}, fmt.Errorf("%w: 自有主机当前不可连通，无法重新启用：%s", ErrInvalidInput, safeErr)
		}
	}

	if err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		if _, execErr := tx.ExecContext(
			ctx,
			`UPDATE pool_nodes
			 SET status = 'running', verified_stopped = 0, last_keep_alive_error = NULL, heartbeat_failed_at=NULL,
			     last_heartbeat_at = ?, updated_at = ?
			 WHERE id = ? AND source_type = 'ssh'`,
			nowISO, nowISO, node.ID,
		); execErr != nil {
			return execErr
		}
		writeAuditInTx(ctx, tx, actor, "pool.ssh_node_started", node.ID, "ok",
			fmt.Sprintf("重新启用自有安全外壳节点「%s」", node.Name), nil, nowISO)
		return tx.Commit()
	}); err != nil {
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
	nowISO := s.nowISO()
	res := OrphanScanResult{
		Items:     make([]OrphanNodeItem, 0),
		Errors:    make([]string, 0),
		ScannedAt: nowISO,
	}

	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, alias, sync_applied_revision FROM accounts WHERE status = 'active' AND role IN ('compute', 'hybrid') ORDER BY created_at ASC`,
	)
	if err != nil {
		return res, fmt.Errorf("查询活跃计算账号失败: %w", err)
	}
	type accPair struct {
		id       string
		alias    string
		revision int64
	}
	var accs []accPair
	for rows.Next() {
		var a accPair
		if scanErr := rows.Scan(&a.id, &a.alias, &a.revision); scanErr != nil {
			_ = rows.Close()
			return res, scanErr
		}
		if len(onlyAccounts) > 0 && !onlyAccounts[a.id] {
			continue
		}
		accs = append(accs, a)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return res, fmt.Errorf("遍历活跃计算账号失败: %w", err)
	}
	if err := rows.Close(); err != nil {
		return res, err
	}

	successfulChecks := 0
	for _, acc := range accs {
		res.ScannedAccounts++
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
		remotes, scanErr := s.operator.ScanRemoteAssignments(ctx, acc.id)
		if scanErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」扫描失败：%s", acc.alias, SanitizeLogError(scanErr.Error(), 120)))
			continue
		}
		if len(remotes) == 0 {
			successfulChecks++
		}
		// 谷歌侧已不存在的卡（被收回或已在别处停掉）：二次复核后标记停止，随后统一自动删除记录。
		if err := s.markVanishedCloudNodes(ctx, acc.id, activeMode, candidates, endpointSet(remotes), actor); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」未完成离线复核，请同步账号后重试", acc.alias))
		}
		for _, rem := range remotes {
			ep := strings.TrimSpace(rem.ColabEndpoint)
			if ep == "" {
				res.Errors = append(res.Errors, fmt.Sprintf("账号「%s」返回的云端实例缺少端点，无法登记", acc.alias))
				continue
			}
			// 能从官方 CLI 历史取到真实分配时间时用 node-adopt- 前缀（开卡时间准确），否则 node-orphan-（按发现时间）。
			createdISO := nowISO
			var runtimeStart string
			newID := "node-orphan-" + uuid.NewString()[:10]
			start, validStart := parseISOUTC(strings.TrimSpace(rem.CreatedAt))
			if validStart && start.Unix() > 0 && !start.After(s.nowUTC().Add(time.Minute)) {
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
			if gpuType == "" {
				gpuType = "T4-16GB"
			}
			vram := rem.VRAMTotalGB
			if vram <= 0 {
				vram = 16.0
			}
			rate := rem.CUPerHour
			if rate < 0 {
				rate = 0
			}
			nodeName := fmt.Sprintf("自动纳管 %s（%s）", gpuType, acc.alias)
			before := known[ep]
			var registeredID string
			writeErr := db.RunWithRetry(ctx, 3, func() error {
				tx, txErr := s.store.SQL.BeginTx(ctx, nil)
				if txErr != nil {
					return txErr
				}
				defer tx.Rollback()
				if s.store.Dialect == db.DialectPostgres {
					// PostgreSQL 的并发写入使用各自的快照。按账号互斥后再判断端点是否已登记。
					var lockedID string
					if err := tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id = ? FOR UPDATE", acc.id).Scan(&lockedID); err != nil {
						return err
					}
				}
				if runtimeStart != "" {
					if err := RecordRuntimeStart(ctx, tx, acc.id, activeMode, ep, start); err != nil {
						return err
					}
				}
				// 未核实的停机可能已做过本地结算。云端仍在线时恢复原卡，从这次确认开始计费并重新开启自动保活。
				if before.status == "stopped" {
					err := tx.QueryRowContext(ctx, `UPDATE pool_nodes SET status='running',created_at=?,updated_at=?,
						keep_alive_enabled=1,last_keep_alive_at=?,
						colab_presence_revision=colab_presence_revision+1,cli_session_name=COALESCE(NULLIF(?, ''), cli_session_name),
						runtime_started_at=COALESCE(runtime_started_at,NULLIF(?,'')) WHERE id=? AND account_id=?
						AND source_type='colab' AND mode=? AND TRIM(colab_endpoint)=? AND status='stopped'
						AND verified_stopped=0 AND colab_presence_revision=? RETURNING id`,
						nowISO, nowISO, nowISO, strings.TrimSpace(rem.CLISessionName), runtimeStart, before.id, acc.id, activeMode, ep, before.revision).Scan(&registeredID)
					if errors.Is(err, sql.ErrNoRows) {
						return tx.Commit()
					}
					if err != nil {
						return err
					}
					if activeMode == string(core.ModeLive) {
						if err := RecalculateAccountBurnRateInTx(ctx, tx, acc.id, activeMode, nowISO); err != nil {
							return err
						}
					}
					return tx.Commit()
				}
				// 历史遗留的游离卡仍采用原有升级逻辑，回执引用其已登记的节点。
				var upgradedID string
				upErr := tx.QueryRowContext(ctx, `UPDATE pool_nodes
					SET status = 'running', keep_alive_enabled = 1, last_keep_alive_at = ?, note = '',
					    name = CASE WHEN name LIKE '游离实例%' THEN ? ELSE name END,
					    allocated_region = COALESCE(NULLIF(allocated_region, ''), ?),
					    cli_session_name = COALESCE(NULLIF(cli_session_name, ''), NULLIF(?, '')),
					    created_at = CASE WHEN ? < created_at THEN ? ELSE created_at END, updated_at = ?
					WHERE account_id = ? AND colab_endpoint = ? AND mode = ? AND source_type='colab' AND status = 'orphan'
					RETURNING id`,
					nowISO, nodeName, regionArg, strings.TrimSpace(rem.CLISessionName), createdISO, createdISO, nowISO,
					acc.id, ep, activeMode).Scan(&upgradedID)
				if upErr != nil && !errors.Is(upErr, sql.ErrNoRows) {
					return upErr
				}
				// 上游响应晚于本地清理时，不能把之前见过的端点当作新显卡。
				if before.id != "" && upgradedID == "" {
					return tx.Commit()
				}
				// 本地此前没有记录时，扫描返回前也可能已收到同账号的退卡回执。
				// 插入时核对序号，避免旧清单把已退的副卡作为新实例再次纳管。
				insert, execErr := tx.ExecContext(
					ctx,
					`INSERT INTO pool_nodes (
						id, name, note, source_type, account_id, gpu_type,
						vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
						gpu_util_percent, cu_per_hour, status, endpoint_url, colab_endpoint, cli_session_name,
						keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, allocated_region,
						mode, verified_stopped, last_heartbeat_at, created_at, updated_at, runtime_started_at
					) SELECT ?, ?, '', 'colab', ?, ?, ?, 0.0, 195.0, 0.0, 0.0, ?, 'running', ?, ?, ?, 1, 300, ?, ?, ?, 0, ?, ?, ?, NULLIF(?, '')
					  FROM accounts WHERE id=? AND (? OR sync_applied_revision=?) AND NOT EXISTS (
						SELECT 1 FROM pool_nodes WHERE account_id = ? AND colab_endpoint = ? AND mode = ?
						AND source_type='colab' AND status IN ('running', 'warm', 'orphan')
					  )`,
					newID, nodeName, acc.id, gpuType, vram, rate, rem.EndpointURL, ep, strings.TrimSpace(rem.CLISessionName),
					nowISO, regionArg, activeMode, nowISO, createdISO, nowISO, runtimeStart,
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
				if activeMode == string(core.ModeLive) {
					if err := RecalculateAccountBurnRateInTx(ctx, tx, acc.id, activeMode, nowISO); err != nil {
						return err
					}
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				registeredID = upgradedID
				if count > 0 {
					registeredID = newID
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
		fmt.Sprintf("游离实例巡检已扫描 %d 个账号，实际登记 %d 个实例，出现 %d 项错误", res.ScannedAccounts, res.OrphansFound, len(res.Errors)),
		map[string]any{"scanned_accounts": res.ScannedAccounts, "orphans_found": res.OrphansFound, "error_count": len(res.Errors)}, nowISO)
	if err != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("写入巡检审计失败：%s", SanitizeLogError(err.Error(), 120)))
	}
	return res, nil
}

// RecordRuntimeStart 仅补充已登记节点的显示证据，不回拨 created_at 或产生新的保活、费用和状态变更。
func RecordRuntimeStart(ctx context.Context, tx *sql.Tx, account, mode, endpoint string, start time.Time) error {
	const matches = `source_type='colab' AND account_id=? AND mode=? AND colab_endpoint=?
		AND status IN ('running','warm','orphan') AND runtime_started_at IS NULL`
	// 同一账号可能再次分到旧端点，不能拿上次停机前的会话历史补本次开卡时间。
	rows, err := tx.QueryContext(ctx, "SELECT id,created_at FROM pool_nodes AS n WHERE "+matches+`
		AND NOT EXISTS (SELECT 1 FROM pool_nodes AS old
			WHERE old.account_id=n.account_id AND old.mode=n.mode AND old.source_type='colab'
			  AND old.colab_endpoint=n.colab_endpoint AND old.status='stopped' AND old.verified_stopped=1
			  AND old.updated_at>=?)`,
		account, mode, endpoint, start.UTC().Format(time.RFC3339))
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
		if _, err := tx.ExecContext(ctx, "UPDATE pool_nodes SET runtime_started_at=? WHERE id=? AND "+matches, start.UTC().Format(time.RFC3339), id, account, mode, endpoint); err != nil {
			return err
		}
	}
	return nil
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
