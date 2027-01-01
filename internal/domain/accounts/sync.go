// 包 accounts 实现单账号实时云端同步、活跃节点对齐与谷歌官方燃速动态反写。
package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// lockAccountSync 串行化同一账号的同步，等待者可在其上下文取消时退出。
func (s *Service) lockAccountSync(ctx context.Context, accountID string) (func(), error) {
	done := make(chan struct{})
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		active, loaded := s.accountSyncs.LoadOrStore(accountID, done)
		if !loaded {
			return func() {
				s.accountSyncs.Delete(accountID)
				close(done)
			}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-active.(chan struct{}):
		}
	}
}

// truncateRunes 按字符截断并保证结果为合法 UTF-8（按字节截断中文会切出非法字节，PostgreSQL 会拒绝写入）。
func truncateRunes(s string, max int) string {
	s = strings.ToValidUTF8(s, "")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// accountEgressProxy 返回账号访问谷歌的有效出口：账号专属代理优先，其次系统默认代理；任一代理解密或校验失败时报错而不是静默直连。
func (s *Service) accountEgressProxy(ctx context.Context, accountID string) (string, error) {
	var proxyEnc string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(proxy_encrypted, '') FROM accounts WHERE id = ?`, accountID).Scan(&proxyEnc); err != nil {
		return "", fmt.Errorf("读取账号 %s 出口代理失败: %w", accountID, err)
	}
	if strings.TrimSpace(proxyEnc) != "" {
		plain, err := s.vault.Decrypt(proxyEnc)
		if err != nil {
			return "", fmt.Errorf("账号 %s 专属出口代理解密失败，已拒绝直连谷歌: %w", accountID, err)
		}
		if clean := strings.TrimSpace(plain); clean != "" {
			validated, err := validateProxyURL(clean)
			if err != nil {
				return "", fmt.Errorf("账号 %s 专属出口代理未通过安全校验，已拒绝直连谷歌: %w", accountID, err)
			}
			return validated, nil
		}
	}
	return s.resolveSystemDefaultProxy(ctx)
}

func (s *Service) resolveSystemDefaultProxy(ctx context.Context) (string, error) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return "", nil
	}
	var raw string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'default_proxy_encrypted'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		slog.Warn("读取系统默认出口代理配置失败，已拒绝退回直连谷歌", "error", colab.RedactSecrets(err.Error()))
		return "", fmt.Errorf("读取系统默认出口代理配置失败，已拒绝直连谷歌: %w", err)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == `""` || trimmed == "null" {
		return "", nil
	}
	var enc string
	if err := json.Unmarshal([]byte(trimmed), &enc); err != nil {
		slog.Warn("解析系统默认出口代理配置失败，已拒绝退回直连谷歌", "error", colab.RedactSecrets(err.Error()))
		return "", fmt.Errorf("系统默认出口代理配置已损坏（无法解析），已拒绝直连谷歌: %w", err)
	}
	enc = strings.TrimSpace(enc)
	if enc == "" {
		return "", nil
	}
	if s.vault == nil {
		slog.Warn("主密钥保险箱未初始化，无法解密系统默认出口代理，已拒绝退回直连谷歌")
		return "", errors.New("主密钥保险箱未初始化，无法解密系统默认出口代理，已拒绝直连谷歌")
	}
	plain, err := s.vault.Decrypt(enc)
	if err != nil {
		slog.Warn("系统默认出口代理解密失败，已拒绝退回直连谷歌", "error", colab.RedactSecrets(err.Error()))
		return "", fmt.Errorf("系统默认出口代理解密失败，已拒绝直连谷歌: %w", err)
	}
	clean := strings.TrimSpace(plain)
	if clean == "" {
		return "", nil
	}
	validated, err := validateProxyURL(clean)
	if err != nil {
		slog.Warn("系统默认出口代理未通过安全校验，已拒绝退回直连谷歌", "error", colab.RedactSecrets(err.Error()))
		return "", fmt.Errorf("系统默认出口代理未通过安全校验，已拒绝直连谷歌: %w", err)
	}
	return validated, nil
}

// SyncAccount 同步指定账号的谷歌官方计算单元余额、小时燃速与活跃云端协作实例。
func (s *Service) SyncAccount(ctx context.Context, accountID, actor string) (*SyncAccountResult, error) {
	return s.syncAccount(ctx, accountID, actor, false)
}

func (s *Service) syncAccount(ctx context.Context, accountID, actor string, manual bool) (result *SyncAccountResult, resultErr error) {
	if s.perAccountTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.perAccountTimeout)
		defer cancel()
	}
	var alias, status, email string
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT alias, status,email FROM accounts WHERE id = ?`,
		accountID,
	).Scan(&alias, &status, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "active" {
		return nil, fmt.Errorf("%w（当前状态：%s）", ErrAccountFrozen, status)
	}
	if manual {
		if err := s.manualSyncs.begin(accountID, s.now()); err != nil {
			return nil, err
		}
	}

	mode := s.ResolveRuntimeMode(ctx)
	if mode == core.ModeSimulation {
		accOut, err := s.GetAccount(ctx, accountID)
		if err != nil {
			return nil, err
		}
		nodes, err := s.listAccountColabNodes(ctx, accountID, string(core.ModeSimulation))
		if err != nil {
			return nil, err
		}
		return &SyncAccountResult{
			OK:      true,
			Mode:    string(core.ModeSimulation),
			Account: *accOut,
			CCUInfo: CCUInfoSummary{
				CurrentBalance:        accOut.CUBalance,
				ConsumptionRateHourly: accOut.BurnRatePerHour,
				LoggedCUConsumed:      0,
				AssignmentsCount:      len(nodes),
			},
			SyncedNodes: nodes,
			Message:     "已完成账号余额与节点快照刷新（离线演练模式）",
		}, nil
	}

	// 同一账号的手动同步、批量同步、绑定后同步与后台对账必须串行：两次快照交错提交会让旧快照把余额回补，
	// 下一轮再按新余额扣一次，同一笔消耗被记两次。
	unlockSync, err := s.lockAccountSync(ctx, accountID)
	if err != nil {
		return nil, err
	}
	defer unlockSync()

	// 拿锁后复核账号最新状态、别名与邮箱，防止等待前次同步期间账号被冻结或修改后仍继续同步。
	err = s.store.Reader().QueryRowContext(
		ctx,
		`SELECT alias, status, email FROM accounts WHERE id = ?`,
		accountID,
	).Scan(&alias, &status, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if status != "active" {
		return nil, fmt.Errorf("%w（当前状态：%s）", ErrAccountFrozen, status)
	}

	// 短写操作预订请求顺序，跨进程也有序；访问上游时不占用数据库写连接。
	var revision int64
	var previousRights string
	err = db.RunWithRetry(ctx, 5, func() error {
		return s.store.SQL.QueryRowContext(ctx, `UPDATE accounts SET sync_revision=sync_revision+1
			WHERE id=? AND status='active' RETURNING sync_revision,colab_entitlements`, accountID).Scan(&revision, &previousRights)
	})
	if errors.Is(err, sql.ErrNoRows) {
		var curStatus string
		if checkErr := s.store.Reader().QueryRowContext(ctx, `SELECT status FROM accounts WHERE id = ?`, accountID).Scan(&curStatus); errors.Is(checkErr, sql.ErrNoRows) {
			return nil, ErrNotFound
		} else if checkErr == nil && curStatus != "active" {
			return nil, fmt.Errorf("%w（当前状态：%s）", ErrAccountFrozen, curStatus)
		}
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	prior := decodeEntitlements(previousRights)
	activeQuota, _, _ := s.ResolveAccountQuotaProject(ctx, accountID)
	probe := prior.subscriptionDueForProject(s.now(), activeQuota)
	var nextRights string
	defer func() {
		if resultErr == nil || errors.Is(ctx.Err(), context.Canceled) ||
			errors.Is(resultErr, ErrAccountFrozen) || errors.Is(resultErr, ErrNotFound) {
			return
		}
		// 遇到 45 秒单账号同步超时（context.DeadlineExceeded）时仍需使用独立短超时上下文落盘 last_error，避免吞掉故障诊断。
		writeCtx := ctx
		var cancel context.CancelFunc
		if writeCtx.Err() != nil {
			writeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
		}
		if nextRights == "" {
			nextRights = prior.observeWithQuotaProject(nil, s.now(), probe, activeQuota)
		}
		s.recordAccountLastErrorWithProbe(writeCtx, accountID, revision, resultErr, previousRights, nextRights, probe)
	}()
	source, err := s.accountSource(ctx, accountID, email, prior.VerifyOwner)
	if err != nil {
		return nil, err
	}
	defer source.closeIdle()
	profileDir, publicV1Beta := source.profileDir, source.publicV1Beta
	colabClient, accessToken := source.client, source.access

	snapshotAt := s.now()
	snapshotStarted := formatISOUTC(snapshotAt)
	var cutoff string
	if publicV1Beta || profileDir != "" {
		cutoff = snapshotStarted
	}
	observed, err := activeReconcileNodes(ctx, s.store.Reader(), accountID)
	if err != nil {
		return nil, err
	}
	// 同秒新登记的实例不能因清单遗漏而停机，但仍要记住它，以识别请求期间的清理。
	byEndpoint := make(map[string]reconcileNode, len(observed))
	candidates := make([]reconcileNode, 0, len(observed))
	for _, node := range observed {
		if old, ok := byEndpoint[node.ep]; !ok || old.pendingStop && !node.pendingStop {
			byEndpoint[node.ep] = node
		}
		if cutoff == "" || node.createdAt < cutoff {
			candidates = append(candidates, node)
		}
	}
	notices, err := pool.WinnerNoticesForSync(ctx, s.store.Reader(), accountID, email, snapshotAt)
	if err != nil {
		return nil, err
	}
	// 在公开接口路径剔除在线端点前，先记录本轮已过邮箱与换绑边界校验的待核销端点集合，
	// 供写事务内纳管或复活在线端点时对称写入确认记录（避免无告警时的多余查库及误关旧身份告警）。
	syncNoticeEndpoints := make(map[string]bool, len(notices))
	for _, n := range notices {
		if ep := strings.TrimSpace(n.Endpoint); ep != "" {
			syncNoticeEndpoints[ep] = true
		}
	}
	usageCtx := ctx
	if probe {
		usageCtx = colab.WithSubscriptionProbe(ctx)
	}
	usageCtx = colab.WithSyncInventory(usageCtx)
	ccuInfo, err := colabClient.GetCCUInfo(usageCtx, accessToken)
	if err != nil {
		return nil, err
	}
	// 用量与硬件是同一份官方回执，即使随后会话清单失败也保留新权限。
	// 仍由原有版本条件保护写入，不能提前改变账本余额和节点状态。
	receivedAt := s.now()
	usedQuota := source.quotaProject
	if usedQuota == "" {
		usedQuota = activeQuota
	}
	nextRights = s.observeEntitlementsWithQuotaProject(ctx, accountID, prior, ccuInfo, receivedAt, probe, usedQuota)
	assignments, err := colabClient.ListAssignments(ctx, accessToken)
	if err != nil {
		return nil, s.recordIncompleteInventory(ctx, accountID, revision, ccuInfo, nil, err)
	}
	if publicV1Beta {
		assignments, err = confirmPublicListOmissions(ctx, colabClient, accessToken, assignments, candidates)
		if err == nil && len(notices) > 0 {
			notices = confirmMissingPublicNotices(ctx, colabClient, accessToken, assignments, candidates, notices)
		}
	} else {
		var endpoints map[string]bool
		endpoints, err = colab.LegacyInventoryEndpoints(ccuInfo, assignments)
		if err == nil {
			for _, n := range candidates {
				if n.ep != "" && !endpoints[n.ep] {
					err = colab.ConfirmLegacyInventory(ctx, accessToken, ccuInfo, endpoints, colabClient.ListAssignments)
					break
				}
			}
		}
	}
	if err != nil {
		return nil, s.recordIncompleteInventory(ctx, accountID, revision, ccuInfo, assignments, err)
	}

	now := s.now()
	nowISO := formatISOUTC(now)
	// 新登记和重新纳管的计费窗口应包含本轮实扣，清单返回时间可能晚于余额采样。
	billingStartISO := formatISOUTC(receivedAt)
	var starts map[string]time.Time
	if cli, ok := colabClient.(cliSyncAPI); ok {
		starts = cli.runtimeStarts(ctx, assignments, candidates, now)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	officialRate := round2(math.Max(0, ccuInfo.ConsumptionRateHourly))
	officialZeroRate := !ccuInfo.BalanceUnavailable && ccuInfo.ConsumptionRateHourly == 0
	loggedConsumed := 0.0
	superseded := false
	unavailable := ccuInfo.BalanceUnavailable
	// 统计计费/入池有效实例数（剔除旧网页与原生命令行中不入池的纯 CPU 无卡会话），
	// 避免仅有免费无卡纯处理器会话的零燃速空闲号持续触发每 15 分钟后台对账循环。
	billableCount := 0
	for _, rt := range assignments {
		if strings.TrimSpace(rt.Endpoint) == "" {
			continue
		}
		if !publicV1Beta && colab.IsCPUAccelerator(rt.Accelerator) {
			continue
		}
		billableCount++
	}
	var stopped []string
	observation := pool.InventoryObservation{Count: billableCount, Rate: ccuInfo.ConsumptionRateHourly, ObservedAt: nowISO}
	err = db.RunWithRetry(ctx, 5, func() error {
		stopped = nil
		loggedConsumed = 0
		superseded = false
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		// 在触碰节点、余额、批次或账本前确认账号仍处于活跃态、登记邮箱未变更且这是最新的成功快照。
		// 更新的请求若只取得失败回执，仍可接纳这里的成功数据，但保留它的诊断；
		// colab_entitlements 遇异步配额并发更新时执行字段级合并，避免丢弃本轮硬件/订阅/月度证据。
		var curRev int64
		var curRights string
		claimErr := tx.QueryRowContext(ctx, `UPDATE accounts SET sync_applied_revision=?, sync_balance_unavailable=?,
			inventory_observation=CASE WHEN sync_revision=? THEN ? ELSE inventory_observation END,
			last_error=CASE WHEN sync_revision=? THEN NULL ELSE last_error END, updated_at=?
			WHERE id=? AND status='active' AND sync_applied_revision<? AND LOWER(TRIM(email))=LOWER(TRIM(?))
			RETURNING sync_revision, colab_entitlements`, revision, unavailable, revision, observation.JSON(), revision, nowISO, accountID, revision, email).Scan(&curRev, &curRights)
		if errors.Is(claimErr, sql.ErrNoRows) {
			var curStatus string
			var appliedRev int64
			checkErr := tx.QueryRowContext(ctx, `SELECT status, sync_applied_revision FROM accounts WHERE id=?`, accountID).Scan(&curStatus, &appliedRev)
			if errors.Is(checkErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			if checkErr != nil {
				return checkErr
			}
			if curStatus != "active" {
				return fmt.Errorf("%w（当前状态：%s）", ErrAccountFrozen, curStatus)
			}
			superseded = true
			return nil
		}
		if claimErr != nil {
			return claimErr
		}
		if curRev == revision {
			if mergedRights, ok := mergeObservedEntitlements(previousRights, curRights, nextRights, probe); ok && mergedRights != curRights {
				if _, err := tx.ExecContext(ctx, `UPDATE accounts SET colab_entitlements=? WHERE id=?`, mergedRights, accountID); err != nil {
					return err
				}
			}
		}
		hasStoppedAt := hasPoolStoppedAtCol(ctx, tx)
		activeLiveRaceChecked := false
		activeLiveRace := false
		deferredRaceAdoption := 0
		deferredBillableRaceAdoption := 0

		remoteEndpoints := make(map[string]bool, len(assignments))
		for _, rt := range assignments {
			ep := strings.TrimSpace(rt.Endpoint)
			if ep == "" {
				continue
			}
			// 旧网页与原生命令行清单里加速器为 NONE/CPU/空的是普通无卡会话，不登记进显卡池。
			// 官方计数已在上面用完整清单核对过；公开接口的 CPU 会话按既有约定以 CPU 型号入池。
			if !publicV1Beta && colab.IsCPUAccelerator(rt.Accelerator) {
				continue
			}
			remoteEndpoints[ep] = true
			spec := colab.GetGPUSpec(rt.Accelerator)
			if publicV1Beta || profileDir != "" {
				spec = rt.PublicHardwareSpec()
			}
			gpuLabel := spec.Label
			proxyURL := strings.TrimSpace(rt.RuntimeProxyInfo.URL)
			pTokenEnc := ""
			if tok := strings.TrimSpace(rt.RuntimeProxyInfo.Token); tok != "" {
				pTokenEnc, err = s.vault.Encrypt(tok)
				if err != nil {
					return err
				}
			}
			var pTokenExp any
			if profileDir == "" {
				pTokenExp = formatISOUTC(rt.RuntimeProxyInfo.ExpiresAt(now))
			}

			var existingID string
			var nodeStatus, updatedAt string
			var verified bool
			legacyID := ""
			if !publicV1Beta && profileDir == "" {
				legacyID = ep
			}
			scanErr := tx.QueryRowContext(ctx, `SELECT id,status,updated_at,verified_stopped FROM pool_nodes WHERE account_id=? AND mode='live' AND source_type='colab'
				AND (TRIM(COALESCE(colab_endpoint,''))=? OR (id=? AND COALESCE(colab_endpoint,'')=''))
				ORDER BY CASE WHEN status='stopped' THEN 1 ELSE 0 END,verified_stopped,updated_at DESC,id LIMIT 1`, accountID, ep, legacyID).Scan(&existingID, &nodeStatus, &updatedAt, &verified)
			if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
			// 清理可能已经物理删除记录。旧清单不能重新纳管它，也不能覆盖停机后的余额和燃速。
			prior, seen := byEndpoint[ep]
			if seen && (prior.id != existingID || nodeStatus == "stopped" && (!prior.pendingStop || verified)) {
				superseded = true
				return nil // defer 回滚整份快照
			}
			if scanErr == nil && nodeStatus == "stopped" && (verified || !seen) {
				uAt, ok := parseISOUTC(updatedAt)
				if (ok && !uAt.Before(snapshotAt.UTC().Truncate(time.Second))) || (!ok && updatedAt >= snapshotStarted) {
					superseded = true
					return nil // 并发新纳管并停机说明本轮快照已陈旧，整体回滚避免倒灌旧燃速与误冲回停机估算
				}
				scanErr = sql.ErrNoRows
			}
			if scanErr == nil && existingID != "" {
				// 待复核卡仍在云端时复活为 running，恢复用户的保活选择并清空历史心跳失败标记（与扫描复活一致）；
				// 上次停机可能已经结算，重新纳管只重置本地计费起点，真实开卡时间 runtime_started_at 仍沿用。
				stoppedAtClearSQL := ""
				if hasStoppedAt {
					stoppedAtClearSQL = "stopped_at = CASE WHEN status='stopped' THEN '' ELSE stopped_at END,\n\t\t\t\t\t     "
				}
				// 常规账号同步仅携带卡型名义显存规格，严禁用名义容量（如 24.0 GB）覆盖已实测或同卡型已有物理显存（如 22.49 GB）；
				// 仅在无卡 CPU 会话、原显存 <= 0，或未实测且明确跨型号变更时才写入静态参考显存。
				isCPU := colab.IsCPUAccelerator(rt.Accelerator)
				isA100 := rt.Accelerator == "A100"
				preserveUnknownVRAM := spec.VRAMGB <= 0 && !isCPU
				// 对所有非无卡（非 CPU）且处于运行态的在池卡保留既有已校准 cu_per_hour，避免单次官方 officialRate==0 将常规 GPU 抹回静态表；
				// 从 stopped 复活的新会话仍重置为当前权威参考费率，随后若收到有效 officialRate>0 再统一反写校准。
				preserveCalibratedRate := !isCPU
				update, execErr := tx.ExecContext(
					ctx,
					`UPDATE pool_nodes
					 SET account_id = ?, gpu_type = CASE WHEN ? AND gpu_type IN ('A100-40GB','A100-80GB') THEN gpu_type ELSE ? END,
					     vram_total_gb = CASE
					         WHEN ? THEN ?
					         WHEN vram_total_gb > 0 AND (
					             (? AND gpu_type IN ('A100-40GB','A100-80GB'))
					             OR vram_used_observed
					             OR gpu_type = ?
					             OR gpu_type = ''
					             OR ?
					         ) THEN vram_total_gb
					         ELSE ? END,
					     created_at = CASE WHEN status='stopped' THEN ? ELSE created_at END,
					     status = CASE WHEN status='stopped' THEN 'running' ELSE status END,
					     keep_alive_enabled = CASE WHEN status='stopped' THEN COALESCE(keep_alive_manual,1) ELSE keep_alive_enabled END,
					     heartbeat_failed_at = CASE WHEN status='stopped' THEN NULL ELSE heartbeat_failed_at END,
					     `+stoppedAtClearSQL+`cu_per_hour = CASE
					         WHEN zero_cu_t4=0 AND ? AND (status<>'stopped' OR verified_stopped=0) AND cu_per_hour>0 THEN cu_per_hour
					         WHEN zero_cu_t4=0 THEN ?
					         WHEN ? THEN 0
					         ELSE cu_per_hour END,
					     colab_presence_revision = colab_presence_revision + 1,
					     colab_endpoint = ?,
					     cli_session_name = COALESCE(NULLIF(?,''),cli_session_name),
					     proxy_url = CASE WHEN ? != '' THEN ? ELSE proxy_url END,
					     endpoint_url = CASE WHEN ? != '' THEN ? ELSE endpoint_url END,
					     proxy_token_encrypted = CASE WHEN ? != '' THEN ? ELSE proxy_token_encrypted END,
					     proxy_token_expires_at = CASE WHEN ?<>'' THEN ? ELSE proxy_token_expires_at END,
					     mode = 'live', verified_stopped = 0,
					     last_heartbeat_at = ?, updated_at = ?
					 WHERE id = ? AND account_id=? AND mode='live' AND source_type='colab' AND status=? AND (status<>'stopped' OR verified_stopped=0)`,
					accountID, isA100, gpuLabel, isCPU, spec.VRAMGB, isA100, gpuLabel, preserveUnknownVRAM, spec.VRAMGB, billingStartISO, preserveCalibratedRate, spec.CUPerHour, officialZeroRate,
					ep, rt.CLISessionName,
					proxyURL, proxyURL,
					proxyURL, proxyURL,
					pTokenEnc, pTokenEnc,
					pTokenEnc, pTokenExp,
					nowISO, nowISO, existingID, accountID, nodeStatus,
				)
				if execErr != nil {
					return execErr
				}
				if changed, err := update.RowsAffected(); err != nil {
					return err
				} else if changed == 0 {
					superseded = true
					return nil
				}
			} else if errors.Is(scanErr, sql.ErrNoRows) {
				// 账号正处于活跃实机抢卡在途或 A100 显存实测窗口时，严禁定时同步抢先纳管未入池新实例，
				// 防止抢卡引擎在测出 40G 降级卡准备自动退卡时因被提前写入 pool_nodes 而遭 ErrInPool 拦截。
				if !activeLiveRaceChecked {
					raceActive, raceErr := pool.AccountHasActiveLiveRaceInTx(ctx, tx, accountID)
					if raceErr != nil {
						return raceErr
					}
					activeLiveRace = raceActive
					activeLiveRaceChecked = true
				}
				if activeLiveRace {
					deferredRaceAdoption++
					if !colab.IsCPUAccelerator(rt.Accelerator) {
						deferredBillableRaceAdoption++
					}
					continue
				}
				nodeID := "node-colab-" + uuid.NewString()[:10]
				nodeName := fmt.Sprintf("云端实例 %s（%s）", gpuLabel, alias)
				if _, execErr := tx.ExecContext(
					ctx,
					`INSERT INTO pool_nodes (
						id, name, source_type, account_id, gpu_type,
						vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
						gpu_util_percent, cu_per_hour, status,
						endpoint_url, colab_endpoint, proxy_url, proxy_token_encrypted, proxy_token_expires_at,cli_session_name,
						keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, allocated_region,
						mode, verified_stopped, last_heartbeat_at, created_at, updated_at
					) VALUES (?, ?, 'colab', ?, ?, ?, 0.0, ?, 0.0, 0.0, ?, 'running', ?, ?, ?, ?, ?, NULLIF(?,''), 1, 300, ?, NULLIF(?, ''), 'live', 0, ?, ?, ?)`,
					nodeID, nodeName, accountID, gpuLabel,
					spec.VRAMGB, spec.DiskGB, spec.CUPerHour,
					proxyURL, ep, proxyURL, pTokenEnc, pTokenExp, rt.CLISessionName,
					// 同步发现的实例与抢卡胜出的卡一致：默认开启保活，并按机房标注区域。
					nowISO, pool.RegionLabelFromEndpoint(ep),
					nowISO, billingStartISO, nowISO,
				); execErr != nil {
					return execErr
				}
			} else {
				return scanErr
			}
			if err := pool.BindNodeOwner(ctx, tx, accountID, ep, email); err != nil {
				return err
			}
			// 账号同步纳管、复活或刷新在线云卡时，对称持久化关闭本轮冻结的同端点未定位胜卡告警。
			if syncNoticeEndpoints[ep] {
				if err := pool.ResolveWinnerNoticesForEndpoint(ctx, tx, string(core.ModeLive), accountID, ep, "账号同步确认该端点已在显卡池登记，自动关闭提示", snapshotAt); err != nil {
					return err
				}
			}
			if start, ok := starts[ep]; ok {
				if err := pool.RecordRuntimeStart(ctx, tx, accountID, string(core.ModeLive), ep, start); err != nil {
					return err
				}
			}
		}

		// 将云端已终止消失的本地活跃节点标记停机并级联下线其模型部署。
		// 若同步在途期间有更晚的在线证据（存在性版本号或计费起点推进），须回滚整份陈旧快照。
		vanishedSuperseded, err := markVanishedNodesStoppedWithSupersedeTx(ctx, tx, accountID, remoteEndpoints, candidates, nowISO, hasStoppedAt, &stopped)
		if err != nil {
			return err
		}
		if vanishedSuperseded {
			superseded = true
			return nil
		}

		if err := pool.CloseMissingWinnerNotices(ctx, tx, accountID, email, notices, remoteEndpoints, now); err != nil {
			return err
		}
		if ccuInfo.BalanceUnavailable {
			if err := pool.RecalculateAccountBurnRateInTx(ctx, tx, accountID, string(core.ModeLive), nowISO); err != nil {
				return err
			}
			auditDetail := fmt.Sprintf("已同步 %d 个云端实例；Colab 公开接口未提供 CU 余额或实时费率。", len(assignments))
			auditMeta := map[string]any{"assignments_count": len(assignments), "balance_unavailable": true}
			if err := writeAuditLogInTx(ctx, tx, actor, "account.sync_live", accountID, "ok", auditDetail, auditMeta, now); err != nil {
				return err
			}
			return tx.Commit()
		}
		// 用谷歌官方 consumptionRateHourly 动态校准本轮官方清单内活跃节点的 cu_per_hour 与账号总燃速（保留在途未入清单新卡既有费率）。
		// 若本轮因活跃实机抢卡窗口延后纳管了新实例，跳过以整号官方燃速反推存量节点单价，避免将未入池瞬态卡燃速错摊到旧卡。
		effectiveOfficialRate := officialRate
		if deferredRaceAdoption > 0 {
			effectiveOfficialRate = 0
		}
		if err := calibrateAccountBurnRatesTx(ctx, tx, accountID, effectiveOfficialRate, remoteEndpoints, nowISO); err != nil {
			return err
		}

		// 余额对齐与真实降幅 > 0.005 CU 自动记账（前缀「谷歌官方账单余额同步实扣」）。
		// 扣费与审计必须使用同一个余额采样时刻。会话清单可能在数秒后才返回。
		// 若本轮因活跃抢卡延后纳管了可计费云端新卡，余额下降同样保守落余额调整，绝不错摊给存量单卡。
		loggedConsumed, err = reconcileSampledCUBalanceWithGuardTx(ctx, tx, accountID, ccuInfo.CurrentBalance, officialRate, true, now, receivedAt, remoteEndpoints, deferredBillableRaceAdoption > 0)
		if err != nil {
			return err
		}
		if profileDir != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE cli_account_environments SET balance_synced=1 WHERE account_id=? AND result_status='registered'`, accountID); err != nil {
				return err
			}
		}
		var activeSynced int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM pool_nodes WHERE account_id = ? AND source_type = 'colab' AND mode = 'live' AND (status != 'stopped' OR verified_stopped=0)`,
			accountID,
		).Scan(&activeSynced); err != nil {
			return err
		}
		targetBal := round4(math.Max(0, ccuInfo.CurrentBalance))
		auditDetail := fmt.Sprintf("同步账号「%s」官方余额 %.2f 单元，活跃云端实例 %d 个", alias, targetBal, activeSynced)
		if loggedConsumed > 0 {
			auditDetail += fmt.Sprintf("，自动记录账单实扣 %.2f 单元", loggedConsumed)
		}
		auditMeta := map[string]any{
			"assignments_count":       billableCount,
			"raw_assignments_count":   len(assignments),
			"balance_unavailable":     false,
			"current_balance":         ccuInfo.CurrentBalance,
			"observed_at":             formatSampleUTC(receivedAt),
			"consumption_rate_hourly": officialRate,
			"logged_cu_consumed":      loggedConsumed,
		}
		if deferredRaceAdoption > 0 {
			auditMeta["deferred_race_adoptions"] = deferredRaceAdoption
		}
		// 将 account.sync_live 审计放入同一写事务，采用固定 9 位小数 UTC 时间保序，避免提交后断连丢失同步边界审计。
		if err := writeAuditLogInTx(ctx, tx, actor, "account.sync_live", accountID, "ok", auditDetail, auditMeta, now); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}

	if !superseded && len(stopped) > 0 {
		s.mutateCbMu.RLock()
		fn := s.onNodeInvalidated
		s.mutateCbMu.RUnlock()
		if fn != nil {
			for _, id := range stopped {
				fn(id)
			}
		}
	}
	if superseded {
		err := s.store.Reader().QueryRowContext(ctx, `SELECT sync_balance_unavailable FROM accounts WHERE id=?`, accountID).Scan(&unavailable)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
	}
	if !superseded && profileDir != "" {
		s.maybeSilentEnsureAsyncQuota(ctx, accountID)
	}
	accOut, err := s.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	syncedNodes, err := s.listAccountColabNodes(ctx, accountID, string(core.ModeLive))
	if err != nil {
		return nil, err
	}

	count := billableCount
	detail := fmt.Sprintf("同步账号「%s」官方余额 %.2f 单元，活跃云端实例 %d 个", accOut.Alias, accOut.CUBalance, len(syncedNodes))
	if superseded {
		detail = "已返回该账号更新的同步结果"
		count, loggedConsumed = len(syncedNodes), 0
	} else if unavailable {
		detail = fmt.Sprintf("已同步 %d 个云端实例；Colab 公开接口未提供 CU 余额或实时费率。", billableCount)
	}
	if loggedConsumed > 0 {
		detail += fmt.Sprintf("，自动记录账单实扣 %.2f 单元", loggedConsumed)
	}
	if !superseded {
		if (profileDir != "" || publicV1Beta) && len(syncedNodes) > 0 {
			s.mutateCbMu.RLock()
			fn := s.onRuntimeSync
			s.mutateCbMu.RUnlock()
			if fn != nil {
				for _, n := range syncedNodes {
					if n.Status == "running" || n.Status == "warm" {
						fn(accountID)
						break
					}
				}
			}
		}
	}

	return &SyncAccountResult{
		OK:      true,
		Mode:    string(core.ModeLive),
		Account: *accOut,
		CCUInfo: CCUInfoSummary{
			BalanceUnavailable:    unavailable,
			CurrentBalance:        accOut.CUBalance,
			ConsumptionRateHourly: accOut.BurnRatePerHour,
			LoggedCUConsumed:      round4(loggedConsumed),
			AssignmentsCount:      count,
		},
		SyncedNodes: syncedNodes,
		Message:     detail,
	}, nil
}

type reconcileNode struct {
	id, ep, updatedAt, createdAt string
	revision                     int64
	startKnown, pendingStop      bool
}

func activeReconcileNodes(ctx context.Context, store sqlExecutor, accountID string) ([]reconcileNode, error) {
	rows, err := store.QueryContext(
		ctx,
		`SELECT id, colab_endpoint, updated_at,colab_presence_revision,runtime_started_at IS NOT NULL,created_at,status='stopped' FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = 'live'
		 AND (status IN ('running', 'warm', 'orphan') OR (status='stopped' AND verified_stopped=0))
		 ORDER BY updated_at DESC,id`,
		accountID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var locals []reconcileNode
	for rows.Next() {
		var item reconcileNode
		var ep sql.NullString
		if scanErr := rows.Scan(&item.id, &ep, &item.updatedAt, &item.revision, &item.startKnown, &item.createdAt, &item.pendingStop); scanErr != nil {
			return nil, scanErr
		}
		item.ep = strings.TrimSpace(ep.String)
		locals = append(locals, item)
	}
	return locals, rows.Err()
}

// 未入池的公开运行时没有可用的官方计费计数。列表漏列时必须再按端点核实一次，
// 只有明确返回不存在才可关闭提示。暂时无法核对不应阻塞其他节点同步。
func confirmMissingPublicNotices(ctx context.Context, client ColabAPI, token string, assignments []colab.ListedAssignment, candidates []reconcileNode, notices []pool.UnlocatedWinner) []pool.UnlocatedWinner {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	absent := make(map[string]bool)
	// confirmPublicListOmissions 已逐个核实候选端点，可见的都已补回清单。
	for _, n := range candidates {
		absent[n.ep] = true
	}
	for _, item := range assignments {
		absent[item.Endpoint] = false
	}
	getter, ok := client.(interface {
		GetAssignment(context.Context, string, string) (*colab.ListedAssignment, error)
	})
	var confirmed []pool.UnlocatedWinner
	for _, n := range notices {
		if _, checked := absent[n.Endpoint]; !checked && ok && ctx.Err() == nil {
			item, err := getter.GetAssignment(ctx, token, n.Endpoint)
			absent[n.Endpoint] = err == nil && item == nil
		}
		if absent[n.Endpoint] {
			confirmed = append(confirmed, n)
		}
	}
	return confirmed
}

// A partial public list cannot establish that a billable runtime was deleted.
// Resolve omissions using its owner's GetRuntime before the write transaction.
func confirmPublicListOmissions(ctx context.Context, client ColabAPI, token string, assignments []colab.ListedAssignment, candidates []reconcileNode) ([]colab.ListedAssignment, error) {
	checked := make(map[string]bool, len(assignments))
	for _, item := range assignments {
		checked[item.Endpoint] = true
	}
	getter, ok := client.(interface {
		GetAssignment(context.Context, string, string) (*colab.ListedAssignment, error)
	})
	for _, node := range candidates {
		if node.ep == "" || checked[node.ep] {
			continue
		}
		if !ok {
			return nil, errors.New("当前 Colab 公开客户端无法核验单个运行时")
		}
		item, err := getter.GetAssignment(ctx, token, node.ep)
		if err != nil {
			return nil, err
		}
		checked[node.ep] = true
		if item != nil {
			if item.Endpoint != node.ep {
				return nil, errors.New("Colab 公开接口返回的运行时与查询不符")
			}
			assignments = append(assignments, *item)
		}
	}
	return assignments, nil
}

func markVanishedNodesStoppedTx(ctx context.Context, tx *sql.Tx, accountID string, remoteEndpoints map[string]bool, locals []reconcileNode, nowISO string, hasStoppedAt bool, stopped *[]string) error {
	_, err := markVanishedNodesStoppedWithSupersedeTx(ctx, tx, accountID, remoteEndpoints, locals, nowISO, hasStoppedAt, stopped)
	return err
}

func markVanishedNodesStoppedWithSupersedeTx(ctx context.Context, tx *sql.Tx, accountID string, remoteEndpoints map[string]bool, locals []reconcileNode, nowISO string, hasStoppedAt bool, stopped *[]string) (bool, error) {
	for _, ln := range locals {
		if ln.ep != "" && !remoteEndpoints[ln.ep] {
			var result sql.Result
			var execErr error
			stamp := ""
			// 仅以存在性版本号与计费起点作为乐观锁，避免保活瞬时超时等非存在性 updated_at 刷新阻断消失云卡停机。
			args := []any{nowISO, ln.id, accountID, ln.ep, ln.pendingStop, ln.pendingStop, ln.createdAt, ln.revision}
			if hasStoppedAt {
				stamp = "stopped_at = CASE WHEN COALESCE(stopped_at,'')='' THEN ? ELSE stopped_at END,"
				args = append([]any{nowISO}, args...)
			}
			result, execErr = tx.ExecContext(ctx, `UPDATE pool_nodes
                     SET status='stopped',lock_holder=NULL,locked_at=NULL,
                         gpu_revision=gpu_revision+1,gpu_sample_revision=gpu_revision+1,
                         vram_used_gb=0,gpu_util_percent=0,gpu_temperature_c=NULL,
                         vram_used_observed=FALSE,gpu_util_observed=FALSE,
                         proxy_token_encrypted='',jupyter_kernel_id=NULL,
                         verified_stopped=1,keep_alive_enabled=0,`+stamp+`updated_at=?
                     WHERE id=? AND account_id=? AND TRIM(colab_endpoint)=? AND mode='live' AND source_type='colab'
                     AND ((status IN ('running','warm','orphan') AND NOT ?) OR (status='stopped' AND verified_stopped=0 AND ?))
                     AND created_at=? AND colab_presence_revision=?`, args...)
			if execErr != nil {
				return false, execErr
			}
			count, err := result.RowsAffected()
			if err != nil {
				return false, err
			}
			if count == 0 {
				var curStatus, curCreatedAt string
				var curVerified bool
				var curRev int64
				qErr := tx.QueryRowContext(
					ctx,
					`SELECT status, verified_stopped, created_at, colab_presence_revision
					 FROM pool_nodes WHERE id=? AND account_id=? AND mode='live' AND source_type='colab'`,
					ln.id, accountID,
				).Scan(&curStatus, &curVerified, &curCreatedAt, &curRev)
				if errors.Is(qErr, sql.ErrNoRows) {
					continue
				}
				if qErr != nil {
					return false, qErr
				}
				// 存在性版本号推进、计费起点变更或待复核卡已复活，说明同步期间已有更新在线证据，整份陈旧快照须回滚。
				if curRev > ln.revision || curCreatedAt != ln.createdAt || (ln.pendingStop && curStatus != "stopped") {
					return true, nil
				}
				continue
			}
			// 与保活发现会话消失相同：级联停止部署，并在同一事务停用不再被活跃部署使用的专属密钥及补写单卡消失审计。
			if _, execErr := pool.CascadeStopNodeDeploymentsInTx(ctx, tx, ln.id, "账号同步确认云端实例已不存在", nowISO); execErr != nil {
				return false, execErr
			}
			auditAt := time.Now().UTC()
			if parsed, ok := parseISOUTC(nowISO); ok {
				auditAt = parsed
			}
			if auditErr := writeAuditLogInTx(ctx, tx, "system", "pool.node_vanished", ln.id, "ok",
				fmt.Sprintf("账号同步确认云端实例 %s 已不存在，已标记停机", ln.ep),
				map[string]any{
					"account_id":       accountID,
					"endpoint":         ln.ep,
					"stopped_at":       nowISO,
					"verified_stopped": true,
					"source":           "account.sync_live",
				}, auditAt); auditErr != nil {
				return false, auditErr
			}
			*stopped = append(*stopped, ln.id)
		}
	}
	return false, nil
}

func calibrateAccountBurnRatesTx(ctx context.Context, tx *sql.Tx, accountID string, officialRate float64, remoteEndpoints map[string]bool, nowISO string) error {
	nowUTC, hasNow := parseISOUTC(nowISO)
	if !hasNow {
		nowUTC = time.Now().UTC()
	}
	lagCutoff := nowUTC.Add(-10 * time.Minute)

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, gpu_type, cu_per_hour, COALESCE(zero_cu_t4, 0) != 0, COALESCE(colab_endpoint, ''), created_at FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = 'live' AND (status IN ('running', 'warm', 'orphan') OR (status='stopped' AND verified_stopped=0))
		 ORDER BY id ASC`,
		accountID,
	)
	if err != nil {
		return err
	}
	observed := make([]rateNode, 0)
	unobserved := make([]rateNode, 0)
	recentOpenCount := 0
	olderOpenCount := 0
	for rows.Next() {
		var n rateNode
		var ep, createdRaw string
		if scanErr := rows.Scan(&n.ID, &n.GPUType, &n.CUPerHour, &n.ZeroCUT4, &ep, &createdRaw); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if createdAt, ok := parseISOUTC(createdRaw); ok && !createdAt.Before(lagCutoff) && !createdAt.After(nowUTC) {
			recentOpenCount++
		} else {
			olderOpenCount++
		}
		if remoteEndpoints == nil || remoteEndpoints[strings.TrimSpace(ep)] {
			observed = append(observed, n)
		} else {
			unobserved = append(unobserved, n)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// 检测最近 10 分钟内是否存在停机节点，用于停/开卡滞后过渡围栏保护（防止停高阶卡后残余低阶卡被滞后燃速污染）。
	hasRecentStop := false
	stopExpr := poolNodeStopTimeColumnExpr(ctx, tx)
	stopRows, stopErr := tx.QueryContext(
		ctx,
		`SELECT gpu_type, `+stopExpr+` FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = 'live' AND status = 'stopped'`,
		accountID,
	)
	if stopErr != nil {
		return stopErr
	}
	for stopRows.Next() {
		var gpuType, rawStop string
		if scanErr := stopRows.Scan(&gpuType, &rawStop); scanErr != nil {
			_ = stopRows.Close()
			return scanErr
		}
		if colab.IsCPUAccelerator(gpuType) {
			continue
		}
		if stAt, ok := parseISOUTC(rawStop); ok && !stAt.Before(lagCutoff) && !stAt.After(nowUTC) {
			hasRecentStop = true
			break
		}
	}
	_ = stopRows.Close()
	if err := stopRows.Err(); err != nil {
		return err
	}

	// 触发滞后围栏的条件：最近 10 分钟内刚停过卡，或账号已有存量老卡并在最近 10 分钟内新开加卡（排除同秒冷启动多卡的稳态初检）。
	hasRecentTopologyChange := hasRecentStop || (recentOpenCount > 0 && olderOpenCount > 0)

	if officialRate > 0 && !shouldSkipBurnRateCalibration(observed, officialRate, hasRecentTopologyChange) {
		// 仅按本轮官方清单内活跃节点分摊官方燃速（混跑时自动排除 zero_cu_t4=1 免费 T4，TPU 仍按约定参与分摊）；
		// 未入清单的同秒/在途新卡保留既有费率并计入账号总燃速。
		if len(observed) > 0 {
			allocated := DistributeOfficialBurnRate(observed, officialRate)
			for nid, rate := range allocated {
				if _, execErr := tx.ExecContext(ctx, `UPDATE pool_nodes SET cu_per_hour = ?, updated_at = ? WHERE id = ?`, rate, nowISO, nid); execErr != nil {
					return execErr
				}
			}
		}
		totalBurn := officialRate
		for _, n := range unobserved {
			totalBurn += math.Max(0, n.CUPerHour)
		}
		_, err = tx.ExecContext(
			ctx,
			`UPDATE accounts SET burn_rate_per_hour = ?, updated_at = ? WHERE id = ?`,
			round4(totalBurn), nowISO, accountID,
		)
		return err
	}

	fallbackRate := 0.0
	for _, n := range observed {
		fallbackRate += math.Max(0, n.CUPerHour)
	}
	for _, n := range unobserved {
		fallbackRate += math.Max(0, n.CUPerHour)
	}
	_, err = tx.ExecContext(
		ctx,
		`UPDATE accounts SET burn_rate_per_hour = ?, updated_at = ? WHERE id = ?`,
		round4(fallbackRate), nowISO, accountID,
	)
	return err
}

func (s *Service) listAccountColabNodes(ctx context.Context, accountID, mode string) ([]SyncedNodeItem, error) {
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, name, account_id, gpu_type, vram_total_gb, cu_per_hour, status, COALESCE(colab_endpoint, ''), COALESCE(proxy_url, '')
		 FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = ? AND (status != 'stopped' OR verified_stopped=0)
		 ORDER BY id ASC`,
		accountID, mode,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SyncedNodeItem, 0)
	for rows.Next() {
		var item SyncedNodeItem
		if scanErr := rows.Scan(&item.ID, &item.Name, &item.AccountID, &item.GPUType, &item.VRAMTotalGB, &item.CUPerHour, &item.Status, &item.ColabEndpoint, &item.ProxyURL); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// writeAuditLogInTx 在既有写事务内原子写入审计日志，采用固定 9 位小数 UTC 时间戳保证同秒顺序严格单调。
func writeAuditLogInTx(ctx context.Context, tx *sql.Tx, actor, action, resource, status, detail string, meta map[string]any, at time.Time) error {
	if strings.TrimSpace(actor) == "" {
		actor = "admin"
	}
	metaJSON := "{}"
	if len(meta) > 0 {
		b, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		metaJSON = string(b)
	}
	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"aud-"+uuid.NewString()[:12],
		actor,
		action,
		resource,
		status,
		detail,
		metaJSON,
		at.UTC().Format("2006-01-02T15:04:05.000000000Z"),
	)
	return err
}

// writeAuditLogDetached 在事务外写入辅助审计（如后台对账失败记录）时使用脱离取消的短超时上下文并记录告警日志，避免静默吞错。
func (s *Service) writeAuditLogDetached(ctx context.Context, actor, action, resource, status, detail string, meta map[string]any) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return
	}
	if strings.TrimSpace(actor) == "" {
		actor = "admin"
	}
	metaJSON := "{}"
	if len(meta) > 0 {
		if b, err := json.Marshal(meta); err == nil {
			metaJSON = string(b)
		}
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := db.RunWithRetry(writeCtx, 3, func() error {
		_, execErr := s.store.SQL.ExecContext(
			writeCtx,
			`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			"aud-"+uuid.NewString()[:12], actor, action, resource, status, detail, metaJSON,
			s.now().UTC().Format("2006-01-02T15:04:05.000000000Z"),
		)
		return execErr
	})
	if err != nil {
		slog.Warn("写入事务外审计日志失败", "action", action, "resource", resource, "error", colab.RedactSecrets(err.Error()))
	}
}

func (s *Service) recordAccountLastError(ctx context.Context, accountID string, revision int64, syncErr error, previousRights, rights string) {
	s.recordAccountLastErrorWithProbe(ctx, accountID, revision, syncErr, previousRights, rights, false)
}

func (s *Service) recordAccountLastErrorWithProbe(ctx context.Context, accountID string, revision int64, syncErr error, previousRights, rights string, probe bool) {
	if syncErr == nil {
		return
	}
	msg := formatAccountSyncError(syncErr)
	msg = truncateRunes(msg, 280)
	_ = db.RunWithRetry(ctx, 3, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		var curRights string
		var curRev, curApplied int64
		q := `SELECT sync_revision, sync_applied_revision, colab_entitlements FROM accounts WHERE id=? AND status='active'`
		if s.store.Dialect == db.DialectPostgres {
			q += ` FOR UPDATE`
		}
		if err := tx.QueryRowContext(ctx, q, accountID).Scan(&curRev, &curApplied, &curRights); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if curRev != revision || curApplied >= revision {
			return nil
		}
		next := curRights
		if merged, ok := mergeObservedEntitlements(previousRights, curRights, rights, probe); ok {
			next = merged
		}
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET last_error=?, updated_at=?, colab_entitlements=?
			WHERE id=? AND status='active' AND sync_revision=? AND sync_applied_revision<?`,
			msg, formatISOUTC(s.now()), next, accountID, revision, revision); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// 余额和端点快照必须作为整体拒收，但计费缺口不能随失败一起丢失。
func (s *Service) recordIncompleteInventory(ctx context.Context, id string, revision int64, info *colab.CCUInfo, list []colab.ListedAssignment, cause error) error {
	if info == nil || info.BalanceUnavailable || info.AssignmentsCount == 0 && info.ConsumptionRateHourly <= 0 {
		return cause
	}
	endpoints := make([]string, 0, len(list))
	for _, item := range list {
		endpoints = append(endpoints, item.Endpoint)
	}
	pub, _ := s.lock.(bus.EventBus)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	warning, err := pool.RecordInventoryCheck(writeCtx, s.store, pub, id, revision, true, info, endpoints, s.now())
	if err != nil {
		// 复核结果写库失败仅写入内部告警日志，严禁经 errors.Join 将底层数据库原始错误混入对外业务返回错误。
		slog.Warn("记录实例复核结果失败", "account_id", id, "revision", revision, "error", colab.RedactSecrets(err.Error()))
		return cause
	}
	if warning != "" {
		return fmt.Errorf("%s %w", warning, cause)
	}
	return cause
}
