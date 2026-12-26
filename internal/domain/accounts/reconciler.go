// 包 accounts 实现多账号并发限流批量同步与基于 bus.DistLock 的后台定时自动对账协程。
package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const batchSyncMaxConcurrency = 3

// SyncAllAccounts 并发限流一键批量同步多个账号（单号异常与超时严格隔离）。
func (s *Service) SyncAllAccounts(ctx context.Context, input SyncAllInputBody, actor string) (*SyncAllResult, error) {
	return s.syncAllAccounts(ctx, input, actor, false)
}

func (s *Service) syncAllAccounts(ctx context.Context, input SyncAllInputBody, actor string, manual bool) (*SyncAllResult, error) {
	start := time.Now()
	mode := string(s.ResolveRuntimeMode(ctx))

	type targetRow struct {
		id     string
		alias  string
		role   string
		status string
		bal    float64
		exists bool
	}
	targets := make([]targetRow, 0)

	if len(input.AccountIDs) > 0 {
		seen := make(map[string]bool, len(input.AccountIDs))
		for _, raw := range input.AccountIDs {
			id := strings.TrimSpace(raw)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			var r targetRow
			r.id = id
			err := s.store.Reader().QueryRowContext(ctx, `SELECT alias, role, status, cu_balance FROM accounts WHERE id = ?`, id).
				Scan(&r.alias, &r.role, &r.status, &r.bal)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			r.exists = err == nil
			targets = append(targets, r)
		}
	} else {
		rows, err := s.store.Reader().QueryContext(ctx, `SELECT id, alias, role, status, cu_balance FROM accounts ORDER BY created_at ASC`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r targetRow
			r.exists = true
			if scanErr := rows.Scan(&r.id, &r.alias, &r.role, &r.status, &r.bal); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			targets = append(targets, r)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	items := make([]SyncAllItem, len(targets))
	sem := make(chan struct{}, batchSyncMaxConcurrency)
	var wg sync.WaitGroup

	for idx, t := range targets {
		wg.Add(1)
		go func(i int, row targetRow) {
			defer wg.Done()
			if !row.exists {
				items[i] = SyncAllItem{AccountID: row.id, Alias: row.id, Status: "not_found", Error: "未找到账号"}
				return
			}
			// 非活跃账号同步必然因冻结被拒，即使 include_disabled 也只能如实跳过，不再记为失败。
			if row.status != "active" {
				bal := round4(row.bal)
				items[i] = SyncAllItem{AccountID: row.id, Alias: row.alias, OK: true, Skipped: true, CUBalance: &bal, Status: row.status, Error: "账号非活跃状态，已自动跳过"}
				return
			}
			if !input.IncludeDisabled && row.role == "storage" {
				bal := round4(row.bal)
				items[i] = SyncAllItem{AccountID: row.id, Alias: row.alias, OK: true, Skipped: true, CUBalance: &bal, Status: row.status, Error: "纯存储角色账号无需同步云端算力，已跳过"}
				return
			}

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				bal := round4(row.bal)
				items[i] = SyncAllItem{
					AccountID: row.id,
					Alias:     row.alias,
					CUBalance: &bal,
					Status:    row.status,
					Error:     formatAccountSyncError(ctx.Err()),
				}
				return
			}
			defer func() { <-sem }()

			callCtx, cancel := context.WithTimeout(ctx, s.perAccountTimeout)
			defer cancel()

			res, syncErr := s.syncAccount(callCtx, row.id, actor, manual)
			if syncErr != nil {
				bal := round4(row.bal)
				_, cooling := syncErr.(manualSyncCooldown)
				items[i] = SyncAllItem{
					AccountID: row.id,
					Alias:     row.alias,
					OK:        cooling,
					Skipped:   cooling,
					CUBalance: &bal,
					Status:    row.status,
					Error:     formatAccountSyncError(syncErr),
				}
				return
			}
			bal := round4(res.Account.CUBalance)
			items[i] = SyncAllItem{
				AccountID:        row.id,
				Alias:            res.Account.Alias,
				OK:               true,
				CUBalance:        &bal,
				Status:           res.Account.Status,
				SyncedNodesCount: len(res.SyncedNodes),
				LoggedCUConsumed: res.CCUInfo.LoggedCUConsumed,
			}
		}(idx, t)
	}
	wg.Wait()

	succeeded, failed, skipped := 0, 0, 0
	now := s.now()
	for i, item := range items {
		if manual {
			// 等最后一个账号完成后统一计算，避免把长批次中的等待时间重复加给前面的账号。
			items[i].RetryAfterSeconds = s.manualSyncs.remaining(item.AccountID, now)
		}
		switch {
		case item.Skipped:
			skipped++
		case item.OK:
			succeeded++
		default:
			failed++
		}
	}
	return &SyncAllResult{
		OK:         failed == 0,
		Mode:       mode,
		Total:      len(items),
		Succeeded:  succeeded,
		Failed:     failed,
		Skipped:    skipped,
		DurationMS: time.Since(start).Milliseconds(),
		Items:      items,
		Message:    fmt.Sprintf("批量同步完成：共 %d 个账号，成功 %d，跳过 %d，失败 %d", len(items), succeeded, skipped, failed),
	}, nil
}

// ListActiveColabAccountIDsForReconcile 筛选仍有本地节点或上次官方观测仍有实例、消耗的活跃计算账号。
// 离线演练（simulation）模式恒返回空列表，非 active 账号（frozen/paused/cooldown/expired）严格排除。
func (s *Service) ListActiveColabAccountIDsForReconcile(ctx context.Context) ([]string, error) {
	if s.ResolveRuntimeMode(ctx) != core.ModeLive {
		return []string{}, nil
	}
	ids, _, err := s.reconcileSchedule(ctx, 0)
	return ids, err
}

// isRealCloudEndpointForReconcile 与 pool.isRealCloudEndpoint 同口径：仅接受可用于云端精确比对的真实 ASCII 端点标识。
func isRealCloudEndpointForReconcile(ep string) bool {
	ep = strings.TrimSpace(ep)
	if len(ep) == 0 || len(ep) > 201 {
		return false
	}
	first := ep[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9')) {
		return false
	}
	for i := 1; i < len(ep); i++ {
		c := ep[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// pendingUnlocatedWinnerAccounts 收集近 7 天内存在未核销实机未定位胜卡告警（racer.winner_unlocated）且可由同步闭环的账号编号：
// 对齐 pool.WinnerNoticesForSync 核销边界，排除空邮箱账号、旧邮箱归属与换绑前无主旧告警；
// 对无真实云端端点的标签型/空端点告警，仅在账号尚无晚于告警创建时刻的成功同步记录时安排一次兜底核对，避免空闲账号连续 7 天盲同步。
func (s *Service) pendingUnlocatedWinnerAccounts(ctx context.Context, now time.Time) (map[string]bool, error) {
	cutoff := now.UTC().Add(-7 * 24 * time.Hour)
	// 额外预留一天兼容历史非标准时间格式，最终按精确解析后的 UTC 时刻判断 7 天窗口。
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT a.metadata_json, a.created_at FROM audit_logs a
		WHERE a.action = 'racer.winner_unlocated' AND a.created_at >= ?
		  AND NOT EXISTS (SELECT 1 FROM audit_logs r WHERE r.id = 'wack-' || a.id)
		  AND a.metadata_json LIKE '%"mode":"live"%'
		ORDER BY a.created_at DESC, a.id DESC LIMIT 500`,
		cutoff.Add(-24*time.Hour).Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	type candidateNotice struct {
		accountID       string
		endpoint        string
		endpointIsLabel bool
		owner           string
		createdAt       time.Time
	}
	var notices []candidateNotice
	for rows.Next() {
		var raw, createdAt string
		if err := rows.Scan(&raw, &createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		at, ok := parseISOUTC(createdAt)
		if !ok || at.Before(cutoff) {
			continue
		}
		var meta struct {
			Mode            string `json:"mode"`
			AccountID       string `json:"account_id"`
			Endpoint        string `json:"endpoint"`
			EndpointIsLabel bool   `json:"endpoint_is_label"`
			Owner           string `json:"owner"`
		}
		if json.Unmarshal([]byte(raw), &meta) != nil || meta.Mode != string(core.ModeLive) {
			continue
		}
		aid := strings.TrimSpace(meta.AccountID)
		if aid == "" {
			continue
		}
		notices = append(notices, candidateNotice{
			accountID:       aid,
			endpoint:        strings.TrimSpace(meta.Endpoint),
			endpointIsLabel: meta.EndpointIsLabel,
			owner:           strings.TrimSpace(meta.Owner),
			createdAt:       at,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	out := make(map[string]bool)
	if len(notices) == 0 {
		return out, nil
	}

	type accountIdentity struct {
		ownerHash string
		valid     bool
	}
	reader := s.store.Reader()
	syncSince := cutoff.Add(-24 * time.Hour).Format("2006-01-02")

	// 收集去重账号集合，使用分批 IN 查询彻底消除 N+1 查库，并在 Go 层精确解析 UTC 时刻排序，
	// 避免 SQL 原文字典序（'.' < 'Z'）造成同自然秒整秒与纳秒换绑/同步记录错排。
	const inChunkSize = 200
	makePlaceholders := func(ids []string) (string, []any) {
		ph := strings.Repeat("?,", len(ids))
		ph = ph[:len(ph)-1]
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		return ph, args
	}

	uniqueAccIDs := make([]string, 0, len(notices))
	seenAcc := make(map[string]bool, len(notices))
	for _, n := range notices {
		if !seenAcc[n.accountID] {
			seenAcc[n.accountID] = true
			uniqueAccIDs = append(uniqueAccIDs, n.accountID)
		}
	}

	// 批量查询 1：账号邮箱归属哈希。
	identities := make(map[string]accountIdentity, len(uniqueAccIDs))
	for start := 0; start < len(uniqueAccIDs); start += inChunkSize {
		chunk := uniqueAccIDs[start:min(start+inChunkSize, len(uniqueAccIDs))]
		ph, args := makePlaceholders(chunk)
		aRows, qErr := reader.QueryContext(ctx, `SELECT id, COALESCE(email, '') FROM accounts WHERE id IN (`+ph+`)`, args...)
		if qErr != nil {
			return nil, qErr
		}
		for aRows.Next() {
			var aid, email string
			if scanErr := aRows.Scan(&aid, &email); scanErr != nil {
				_ = aRows.Close()
				return nil, scanErr
			}
			cleanEmail := strings.TrimSpace(email)
			if cleanEmail != "" {
				identities[aid] = accountIdentity{
					ownerHash: core.HashToken(strings.ToLower(cleanEmail)),
					valid:     true,
				}
			}
		}
		if err := aRows.Err(); err != nil {
			_ = aRows.Close()
			return nil, err
		}
		_ = aRows.Close()
	}

	// 批量查询 2：仅对存在无主告警（owner==""）的有效账号，一次性拉取全部邮箱换绑审计并按解析后的 UTC 时刻取最新值。
	needEmailChange := make([]string, 0)
	seenEmailChange := make(map[string]bool)
	for _, n := range notices {
		if n.owner == "" && identities[n.accountID].valid && !seenEmailChange[n.accountID] {
			seenEmailChange[n.accountID] = true
			needEmailChange = append(needEmailChange, n.accountID)
		}
	}
	emailChanges := make(map[string]time.Time, len(needEmailChange))
	for start := 0; start < len(needEmailChange); start += inChunkSize {
		chunk := needEmailChange[start:min(start+inChunkSize, len(needEmailChange))]
		ph, args := makePlaceholders(chunk)
		cRows, qErr := reader.QueryContext(ctx, `
			SELECT resource, created_at FROM audit_logs
			WHERE action = 'account.registered_email_changed' AND status = 'ok' AND resource IN (`+ph+`)`, args...)
		if qErr != nil {
			return nil, qErr
		}
		for cRows.Next() {
			var aid, rawChanged string
			if scanErr := cRows.Scan(&aid, &rawChanged); scanErr != nil {
				_ = cRows.Close()
				return nil, scanErr
			}
			parsed, ok := parseISOUTC(rawChanged)
			if !ok {
				parsed = now
			}
			if prev, exists := emailChanges[aid]; !exists || parsed.After(prev) {
				emailChanges[aid] = parsed
			}
		}
		if err := cRows.Err(); err != nil {
			_ = cRows.Close()
			return nil, err
		}
		_ = cRows.Close()
	}

	// 第一轮过滤：确认有效归属的真实端点告警直接纳入，记录剩余需要核对最新同步时间的标签型/空端点告警。
	var labelNotices []candidateNotice
	needLastSync := make([]string, 0)
	seenLastSync := make(map[string]bool)
	for _, n := range notices {
		if out[n.accountID] {
			continue
		}
		ident := identities[n.accountID]
		// 空邮箱账号在同步核销路径中会被严格跳过，不纳入后台自动对账。
		if !ident.valid {
			continue
		}
		if n.owner != "" {
			if n.owner != ident.ownerHash {
				continue
			}
		} else {
			if changed := emailChanges[n.accountID]; !n.createdAt.After(changed) {
				continue
			}
		}
		// 真实云端端点告警可由同步核销，直接纳入后台对账。
		if !n.endpointIsLabel && isRealCloudEndpointForReconcile(n.endpoint) {
			out[n.accountID] = true
			continue
		}
		labelNotices = append(labelNotices, n)
		if !seenLastSync[n.accountID] {
			seenLastSync[n.accountID] = true
			needLastSync = append(needLastSync, n.accountID)
		}
	}

	// 批量查询 3：仅对尚未纳入且存在标签型/空端点告警的账号，批量拉取近期成功同步时间并按解析后 UTC 时刻取最大值。
	filteredSyncIDs := needLastSync[:0]
	for _, aid := range needLastSync {
		if !out[aid] {
			filteredSyncIDs = append(filteredSyncIDs, aid)
		}
	}
	lastSyncOKs := make(map[string]time.Time, len(filteredSyncIDs))
	for start := 0; start < len(filteredSyncIDs); start += inChunkSize {
		chunk := filteredSyncIDs[start:min(start+inChunkSize, len(filteredSyncIDs))]
		ph, idArgs := makePlaceholders(chunk)
		args := make([]any, 0, len(idArgs)+1)
		args = append(args, syncSince)
		args = append(args, idArgs...)
		sRows, qErr := reader.QueryContext(ctx, `
			SELECT resource, created_at FROM audit_logs
			WHERE action = 'account.sync_live' AND status = 'ok' AND created_at >= ? AND resource IN (`+ph+`)`, args...)
		if qErr != nil {
			return nil, qErr
		}
		for sRows.Next() {
			var aid, rawSync string
			if scanErr := sRows.Scan(&aid, &rawSync); scanErr != nil {
				_ = sRows.Close()
				return nil, scanErr
			}
			if parsed, ok := parseISOUTC(rawSync); ok {
				if prev, exists := lastSyncOKs[aid]; !exists || parsed.After(prev) {
					lastSyncOKs[aid] = parsed
				}
			}
		}
		if err := sRows.Err(); err != nil {
			_ = sRows.Close()
			return nil, err
		}
		_ = sRows.Close()
	}

	for _, n := range labelNotices {
		if out[n.accountID] {
			continue
		}
		lastOK := lastSyncOKs[n.accountID]
		if lastOK.IsZero() || !lastOK.After(n.createdAt) {
			out[n.accountID] = true
		}
	}
	return out, nil
}

// stoppedDelayBackoffStep 按节点已停机时长返回 72 小时延迟出账追踪队列的退避间隔。
// 覆盖谷歌停机后 5 分钟～72 小时内的异步结算延迟，超过 72 小时自动退出。
func stoppedDelayBackoffStep(age time.Duration) (time.Duration, bool) {
	switch {
	case age < 0 || age > stoppedNodeSettlementWindow:
		return 0, false
	case age < 15*time.Minute:
		return 5 * time.Minute, true
	case age < time.Hour:
		return 12 * time.Minute, true
	case age < 4*time.Hour:
		return 30 * time.Minute, true
	case age < 16*time.Hour:
		return 90 * time.Minute, true
	default:
		return 4 * time.Hour, true
	}
}

// pendingStoppedDelayedAccounts 收集 72 小时停机保护窗内仍需退避跟踪谷歌延迟出账的活跃计算/混合账号，
// 返回各账号对应的最晚有效停机时刻。严格排除未填 stopped_at 或 cu_per_hour<=0 的静态记录及余额不可用账号。
func (s *Service) pendingStoppedDelayedAccounts(ctx context.Context, now time.Time) (map[string]time.Time, error) {
	cutoff := now.UTC().Add(-stoppedNodeSettlementWindow)
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT p.account_id, p.stopped_at
		FROM pool_nodes p
		INNER JOIN accounts a ON a.id = p.account_id
		WHERE a.status = 'active'
		  AND a.role IN ('compute', 'hybrid')
		  AND COALESCE(a.sync_balance_unavailable, FALSE) = FALSE
		  AND p.source_type = 'colab'
		  AND p.mode = 'live'
		  AND p.status = 'stopped'
		  AND p.verified_stopped = 1
		  AND p.cu_per_hour > 0
		  AND COALESCE(p.stopped_at, '') <> ''`)
	if err != nil {
		return nil, err
	}
	latestStop := make(map[string]time.Time)
	for rows.Next() {
		var accID, rawStoppedAt string
		if scanErr := rows.Scan(&accID, &rawStoppedAt); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		stopAt, ok := parseISOUTC(rawStoppedAt)
		if !ok || stopAt.After(now.UTC()) || stopAt.Before(cutoff) {
			continue
		}
		if prev, exists := latestStop[accID]; !exists || stopAt.After(prev) {
			latestStop[accID] = stopAt
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	return latestStop, nil
}

// reconcileSchedule 只将到期的账号交给后台；返回距下一账号到期的时间。interval=0 列出所有符合条件的账号。
func (s *Service) reconcileSchedule(ctx context.Context, interval time.Duration) ([]string, time.Duration, error) {
	now := s.now()
	pendingWinners, err := s.pendingUnlocatedWinnerAccounts(ctx, now)
	if err != nil {
		return nil, interval, err
	}
	pendingStopped, err := s.pendingStoppedDelayedAccounts(ctx, now)
	if err != nil {
		return nil, interval, err
	}
	// 只需读取近期证据；额外保留一天兼容迁移记录的日期格式和时区，同时覆盖停机 4 小时最大退避周期。
	lookback := max(interval, 4*time.Hour)
	since := now.Add(-lookback - 24*time.Hour).UTC().Format("2006-01-02")
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT a.id, COALESCE(recent.last_checked, ''), COALESCE(a.inventory_observation,''),
			a.last_cu_observed_rate, a.burn_rate_per_hour,
			EXISTS (SELECT 1 FROM pool_nodes p WHERE p.account_id = a.id
				AND p.source_type = 'colab' AND p.mode = 'live'
				AND (p.status IN ('running', 'warm', 'orphan') OR (p.status = 'stopped' AND p.verified_stopped = 0))),
			COALESCE(a.last_error,'') LIKE '%活跃实例数或燃速与清单不一致%'
		FROM accounts a
		LEFT JOIN (
			SELECT resource, MAX(created_at) AS last_checked FROM audit_logs
			WHERE created_at >= ? AND ((action = 'account.sync_live' AND status = 'ok')
				OR (action = 'account.reconcile_failed' AND status = 'error'))
			GROUP BY resource
		) recent ON recent.resource = a.id
		WHERE a.status = 'active' AND a.role IN ('compute', 'hybrid')
		ORDER BY a.id`, since)
	if err != nil {
		return nil, interval, err
	}
	defer rows.Close()

	ids := make([]string, 0)
	next := interval
	for rows.Next() {
		var id, lastChecked, raw string
		var priorRate, localRate float64
		var active, legacyMismatch bool
		if err := rows.Scan(&id, &lastChecked, &raw, &priorRate, &localRate, &active, &legacyMismatch); err != nil {
			return nil, interval, err
		}
		observation := pool.ReadInventoryObservation(raw)
		// 旧库可能只保存了余额快照中的官方燃速或清单不一致的失败原因。下一次有效观测覆盖旧证据。
		legacy := observation.ObservedAt == "" && (priorRate > 0 || localRate > 0 || legacyMismatch)
		primaryActive := active || pendingWinners[id] || legacy || observation.Count > 0 || observation.Rate > 0
		stopAt, hasStoppedDelay := pendingStopped[id]
		if !primaryActive && !hasStoppedDelay {
			continue
		}
		effInterval := interval
		if !primaryActive && hasStoppedDelay && interval > 0 {
			if step, ok := stoppedDelayBackoffStep(now.UTC().Sub(stopAt)); ok {
				effInterval = max(step, min(interval, step))
			} else {
				continue
			}
		}
		if last, ok := parseISOUTC(lastChecked); ok && effInterval > 0 {
			if remaining := last.Add(effInterval).Sub(now); remaining > 0 {
				if next <= 0 || remaining < next {
					next = remaining
				}
				continue
			}
		}
		ids = append(ids, id)
	}
	return ids, next, rows.Err()
}

// ReconcileActiveAccountsOnce 通过 bus.DistLock 互斥执行一轮活跃云端账号账单自动对账。
func (s *Service) ReconcileActiveAccountsOnce(ctx context.Context) (*ReconcileRunResult, error) {
	result, _, err := s.runReconcile(ctx, 0)
	return result, err
}

func (s *Service) runReconcile(ctx context.Context, interval time.Duration) (*ReconcileRunResult, time.Duration, error) {
	mode := s.ResolveRuntimeMode(ctx)
	if mode != core.ModeLive {
		return &ReconcileRunResult{OK: true, Skipped: true, Mode: string(mode), AccountIDs: []string{}}, interval, nil
	}

	if s.lock != nil {
		ttl := s.reconcileInterval
		if ttl < 30*time.Second {
			ttl = 30 * time.Second
		}
		// 账号逐个同步（单个最长 45 秒），账号多时一轮会超过租期，持有期间自动续租（最长 2 小时）。
		release, acquired, err := bus.TryLockRenewing(ctx, s.lock, BillingReconcileLockKey, ttl, 2*time.Hour)
		if err != nil {
			return nil, interval, fmt.Errorf("获取后台账单对账分布式锁失败: %w", err)
		}
		if !acquired {
			return &ReconcileRunResult{OK: true, Skipped: true, SkippedLocked: true, Mode: string(mode), AccountIDs: []string{}}, interval, nil
		}
		defer release()
	}

	if err := s.cleanupCLIEnvironments(ctx); err != nil {
		slog.Warn("后台定时账单对账前置清理过期 CLI 环境部分失败，继续执行全池账单对账", "error", colab.RedactSecrets(err.Error()))
	}
	targetIDs, next, err := s.reconcileSchedule(ctx, interval)
	if err != nil {
		return nil, interval, err
	}
	if len(targetIDs) == 0 {
		return &ReconcileRunResult{OK: true, Mode: string(mode), AccountIDs: []string{}}, next, nil
	}

	succeeded, failed := 0, 0
	for _, aid := range targetIDs {
		if ctx.Err() != nil {
			break
		}
		callCtx, cancel := context.WithTimeout(ctx, s.perAccountTimeout)
		_, syncErr := s.SyncAccount(callCtx, aid, "system_billing_reconcile")
		cancel()
		if syncErr != nil {
			if interval > 0 && ctx.Err() == nil {
				// 后台失败也保留重试间隔，避免服务反复重启时反复请求同一账号；使用脱离取消的短超时写审计并记录失败告警。
				s.writeAuditLogDetached(ctx, "system_billing_reconcile", "account.reconcile_failed", aid, "error", "后台云端对账失败，将在下个周期重试", nil)
			}
			failed++
			slog.Warn("后台定时账单对账同步账号失败已跳过", "account_id", aid, "error", colab.RedactSecrets(syncErr.Error()))
		} else {
			succeeded++
		}
	}
	return &ReconcileRunResult{
		OK:         failed == 0,
		Mode:       string(mode),
		Checked:    len(targetIDs),
		Succeeded:  succeeded,
		Failed:     failed,
		AccountIDs: targetIDs,
	}, next, nil
}

func (s *Service) resolveReconcileInterval(ctx context.Context) time.Duration {
	fallback := s.reconcileInterval
	if fallback <= 0 {
		fallback = DefaultBillingReconcileInterval
	}
	if s.store != nil && s.store.SQL != nil {
		var raw string
		if err := s.store.Reader().QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'billing_reconcile_interval_seconds'`).Scan(&raw); err == nil {
			var sec int
			if json.Unmarshal([]byte(raw), &sec) == nil && sec >= 60 && sec <= 86400 {
				return time.Duration(sec) * time.Second
			}
		}
	}
	return fallback
}

// StartBillingReconciler 启动基于 bus.DistLock 的后台定时自动对账协程（支持热读取系统设置的对账周期，ctx 取消即优雅退出）。
func (s *Service) StartBillingReconciler(ctx context.Context) {
	slog.Info("谷歌官方账单定时自动对账协程已启动", "interval_seconds", s.resolveReconcileInterval(ctx).Seconds())

	for {
		if ctx.Err() != nil {
			return
		}
		interval := s.resolveReconcileInterval(ctx)
		started := time.Now()
		_, next, err := s.runReconcile(ctx, interval)
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("后台定时账单对账执行异常，将在下个周期重试", "error", colab.RedactSecrets(err.Error()))
		}
		waitDur := max(0, next-time.Since(started))
		// 单次休眠上限 60 秒以便及时感知系统设置里的对账周期热变更。
		if waitDur > 60*time.Second {
			waitDur = 60 * time.Second
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			slog.Info("谷歌官方账单定时自动对账协程已收到停止信号并优雅退出")
			return
		case <-timer.C:
		}
	}
}
