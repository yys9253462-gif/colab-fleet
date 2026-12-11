// 本文件实现算力节点自动保活开关与基于 bus.DistLock 互斥锁的后台周期保活心跳协程（含失败退避与失联级联下线）。
package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const keepAliveMaxConcurrency = 4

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
	if req.Enabled && node.Status != "running" && node.Status != "warm" {
		return KeepAliveToggleResult{}, fmt.Errorf("%w: 仅运行中或热池节点支持开启自动保活", ErrNodeStateConflict)
	}
	interval := node.KeepAliveIntervalSeconds
	if interval < MinKeepAliveIntervalSec || interval > MaxKeepAliveIntervalSec {
		interval = s.resolveDefaultKeepAliveInterval(ctx)
	}
	if req.IntervalSeconds != nil {
		if *req.IntervalSeconds < MinKeepAliveIntervalSec || *req.IntervalSeconds > MaxKeepAliveIntervalSec {
			return KeepAliveToggleResult{}, fmt.Errorf("%w: 保活周期必须在 %d~%d 秒之间", ErrInvalidInput, MinKeepAliveIntervalSec, MaxKeepAliveIntervalSec)
		}
		interval = *req.IntervalSeconds
	}

	enabledInt := 0
	if req.Enabled {
		enabledInt = 1
	}
	nowISO := s.nowISO()
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		updated, execErr := tx.ExecContext(
			ctx,
			`UPDATE pool_nodes
			 SET keep_alive_enabled = ?, keep_alive_interval_seconds = ?, updated_at = ?
			 WHERE id = ? AND (? = 0 OR status IN ('running', 'warm'))`,
			enabledInt, interval, nowISO, node.ID, enabledInt,
		)
		if execErr != nil {
			return execErr
		}
		count, execErr := updated.RowsAffected()
		if execErr != nil {
			return execErr
		}
		if count == 0 {
			var exists bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE id = ?)", node.ID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return ErrNodeNotFound
			}
			return fmt.Errorf("%w: 节点状态已变更，无法开启自动保活", ErrNodeStateConflict)
		}
		actionMsg := "关闭"
		if req.Enabled {
			actionMsg = fmt.Sprintf("开启（周期 %d 秒）", interval)
		}
		writeAuditInTx(ctx, tx, actor, "pool.keep_alive_updated", node.ID, "ok",
			fmt.Sprintf("已为节点「%s」%s自动保活心跳", node.Name, actionMsg),
			map[string]any{"enabled": req.Enabled, "interval_seconds": interval}, nowISO)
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
		msg = fmt.Sprintf("节点「%s」已开启每 %d 秒自动保活心跳", updated.Name, interval)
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

	activeMode := string(s.effectiveMode(ctx))
	now := s.nowUTC()
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, name, account_id, colab_endpoint, cli_session_name,
		        keep_alive_interval_seconds, keep_alive_count,
		        COALESCE(last_keep_alive_at, CASE WHEN zero_cu_t4=1 THEN created_at ELSE last_heartbeat_at END, created_at), mode
		 FROM pool_nodes
		 WHERE mode = ? AND source_type IN ('colab', 'ssh')
		   AND status IN ('running', 'warm') AND keep_alive_enabled = 1`,
		activeMode,
	)
	if err != nil {
		return 0, err
	}
	type dueCandidate struct {
		id, name, accountID, colabEp, cliSess, lastAt, mode string
		intervalSec, count                                  int
	}
	var due []dueCandidate
	for rows.Next() {
		var c dueCandidate
		var accID, ep, sess *string
		if scanErr := rows.Scan(&c.id, &c.name, &accID, &ep, &sess, &c.intervalSec, &c.count, &c.lastAt, &c.mode); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		c.accountID = derefStr(accID)
		c.colabEp = derefStr(ep)
		c.cliSess = derefStr(sess)
		if c.intervalSec < MinKeepAliveIntervalSec {
			c.intervalSec = DefaultKeepAliveIntervalSec
		}
		if lastTime, ok := parseISOUTC(c.lastAt); ok {
			if now.Sub(lastTime) < time.Duration(c.intervalSec)*time.Second {
				continue
			}
		}
		if s.isKeepAliveCoolingDown(c.id, c.intervalSec, now) {
			continue
		}
		due = append(due, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	// 受控并发（并发度 4）执行多卡保活心跳，避免原生 CLI 冷启 25 秒×多卡串行击穿 90 秒分布式锁租约。
	var processed atomic.Int64
	sem := make(chan struct{}, keepAliveMaxConcurrency)
	var wg sync.WaitGroup
dispatch:
	for _, item := range due {
		if ctx.Err() != nil {
			break
		}
		// 只有真正拿到名额才继续；取消分支不得从 sem 取走正在运行协程的名额，否则其 defer 归还会永久阻塞。
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break dispatch
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		cand := item
		processed.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			_ = s.executeKeepAliveForNode(ctx, cand.id, cand.name, cand.accountID, cand.colabEp, cand.cliSess, cand.mode, cand.count, true)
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
	if node.Status != "running" && node.Status != "warm" {
		return HeartbeatResult{}, fmt.Errorf("%w: 仅运行中或热池节点支持立即执行心跳探测", ErrNodeStateConflict)
	}
	res := s.executeKeepAliveForNode(
		ctx,
		node.ID,
		node.Name,
		derefStr(node.AccountID),
		derefStr(node.ColabEndpoint),
		derefStr(node.CLISessionName),
		node.Mode,
		node.KeepAliveCount,
		false,
	)
	statusText := "ok"
	if !res.OK {
		statusText = "warning"
	}
	writeAuditInTx(ctx, s.store.SQL, actor, "pool.node_heartbeat", node.ID, statusText, res.Message,
		map[string]any{
			"alive":           res.Alive,
			"session_gone":    res.SessionGone,
			"token_refreshed": res.TokenRefreshed,
			"keep_alive_cnt":  res.KeepAliveCount,
		}, s.nowISO())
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

func (s *Service) isKeepAliveCoolingDown(nodeID string, intervalSec int, now time.Time) bool {
	s.mu.RLock()
	lastFail, exists := s.keepAliveFailAt[nodeID]
	s.mu.RUnlock()
	if !exists {
		return false
	}
	backoff := time.Duration(intervalSec) * time.Second
	if backoff > 5*time.Minute {
		backoff = 5 * time.Minute
	}
	return now.Sub(lastFail) < backoff
}

func (s *Service) markKeepAliveFailed(nodeID string, now time.Time) {
	s.mu.Lock()
	if len(s.keepAliveFailAt) >= 512 {
		clear(s.keepAliveFailAt)
	}
	s.keepAliveFailAt[nodeID] = now
	s.mu.Unlock()
}

func (s *Service) clearKeepAliveFailure(nodeID string) {
	s.mu.Lock()
	delete(s.keepAliveFailAt, nodeID)
	s.mu.Unlock()
}

func (s *Service) executeKeepAliveForNode(
	ctx context.Context,
	nodeID, nodeName, accountID, colabEp, cliSess, mode string,
	prevCount int,
	automatic bool,
) HeartbeatResult {
	now := s.nowUTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")

	var sourceType string
	var revision int64
	var zeroCUT4 bool
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT source_type, colab_presence_revision, zero_cu_t4 FROM pool_nodes WHERE id=? AND mode=?
		AND (NOT ? OR keep_alive_enabled=1)
		AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=? AND status IN ('running','warm')`,
		nodeID, mode, automatic, accountID, colabEp).Scan(&sourceType, &revision, &zeroCUT4); err != nil {
		return heartbeatSaveFailure(nodeID, prevCount, err)
	}
	sessionOnly := automatic && zeroCUT4 && mode == string(core.ModeLive)
	res, err := s.operator.PingKeepAlive(ctx, KeepAliveRequest{
		CheckCLISessionOnly: sessionOnly,
		NodeID:              nodeID,
		AccountID:           accountID,
		ColabEndpoint:       colabEp,
		CLISessionName:      cliSess,
		Mode:                mode,
	})
	if err != nil {
		res.SessionGone = false
		res.ErrorMessage = err.Error()
	}

	// 场景 A：云端明确确认会话已终止回收 → 自动置 stopped + 关闭保活 + 级联下线关联推理部署 + 广播告警。
	if res.SessionGone {
		s.clearKeepAliveFailure(nodeID)
		saveErr := db.RunWithRetry(ctx, 5, func() error {
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()
			row, execErr := tx.ExecContext(
				ctx,
				`UPDATE pool_nodes
				 SET status = 'stopped', keep_alive_enabled = 0, verified_stopped = 1,
				     vram_used_gb = 0.0, gpu_util_percent = 0.0,
				     last_keep_alive_error = '云端会话已终止回收', updated_at = ?
				 WHERE id = ? AND mode=? AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=?
				   AND status IN ('running','warm') AND colab_presence_revision=?`,
				nowISO, nodeID, mode, accountID, colabEp, revision,
			)
			if execErr != nil {
				return execErr
			}
			if err := heartbeatRowChanged(row); err != nil {
				return err
			}
			if _, err := CascadeStopNodeDeploymentsInTx(ctx, tx, nodeID, "云端会话已终止回收", nowISO); err != nil {
				return err
			}
			if err := RecalculateAccountBurnRateInTx(ctx, tx, accountID, mode, nowISO); err != nil {
				return err
			}
			writeAuditInTx(ctx, tx, "keepalive-worker", "pool.keep_alive_session_gone", nodeID, "warning",
				fmt.Sprintf("保活心跳发现节点「%s」云端会话已回收，已自动停机并级联下线关联模型", nodeName), nil, nowISO)
			return tx.Commit()
		})
		if saveErr != nil {
			return heartbeatSaveFailure(nodeID, prevCount, saveErr)
		}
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
		}
	}

	// 场景 B：瞬时网络抖动或临时报错 → 写入脱敏告警并记录退避（绝不篡改 last_keep_alive_at 与 status）。
	if res.ErrorMessage != "" || !res.Alive {
		safeErr := SanitizeLogError(res.ErrorMessage, 200)
		if safeErr == "" {
			safeErr = "保活探测瞬时超时，将在退避后自动重试"
		}
		s.markKeepAliveFailed(nodeID, now)
		_ = db.RunWithRetry(ctx, 3, func() error {
			_, execErr := s.store.SQL.ExecContext(
				ctx,
				`UPDATE pool_nodes SET last_keep_alive_error = ?, updated_at = ? WHERE id = ? AND mode=?
				 AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=? AND status IN ('running','warm') AND colab_presence_revision=?`,
				safeErr, nowISO, nodeID, mode, accountID, colabEp, revision,
			)
			return execErr
		})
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
		}
	}

	// 场景 C：保活成功 → 无论有无 Telemetry 均强制落库刷新后的 proxy_url / proxy_token_encrypted / proxy_token_expires_at（BUG-V2-03）。
	s.clearKeepAliveFailure(nodeID)
	encProxyToken := ""
	if res.ProxyToken != "" && s.vault != nil {
		if enc, encErr := s.vault.Encrypt(res.ProxyToken); encErr == nil {
			encProxyToken = enc
		}
	}
	if res.Telemetry != nil && res.Telemetry.VRAMTotalGB > 0 && res.Telemetry.GPUTemperatureC != nil {
		s.SetNodeTemperature(nodeID, *res.Telemetry.GPUTemperatureC)
	}
	nextCount := prevCount + 1
	var saved TelemetrySnapshot

	saveErr := db.RunWithRetry(ctx, 5, func() error {
		const returningReadings = " RETURNING vram_total_gb, vram_used_gb, gpu_util_percent, disk_total_gb, disk_used_gb"
		var row *sql.Row
		if res.Telemetry != nil {
			// df 可以单独成功。缺少 GPU 总量时用 NULL 保留库中的 GPU 观测，完整采样的零值照常保存。
			var gpuTotal, gpuUsed, gpuUtil any
			if total := RoundFloat(res.Telemetry.VRAMTotalGB, 2); total > 0 {
				gpuTotal = total
				gpuUsed = min(RoundFloat(res.Telemetry.VRAMUsedGB, 2), total)
				gpuUtil = RoundFloat(res.Telemetry.GPUUtilPercent, 1)
			}
			diskTot := RoundFloat(res.Telemetry.DiskTotalGB, 2)
			diskUsed := RoundFloat(res.Telemetry.DiskUsedGB, 2)
			row = s.store.SQL.QueryRowContext(
				ctx,
				`UPDATE pool_nodes
				 SET keep_alive_count = ?, last_keep_alive_at = ?, last_heartbeat_at = ?,
				     last_keep_alive_error = NULL, idle_seconds = 0,
				     vram_total_gb = COALESCE(?, vram_total_gb),
				     vram_used_gb = COALESCE(?, vram_used_gb),
				     gpu_util_percent = COALESCE(?, gpu_util_percent),
				     disk_total_gb = CASE WHEN ? > 0 THEN ? ELSE disk_total_gb END,
				     disk_used_gb = CASE
				       WHEN ? > 0 AND ? > ? THEN ?
				       WHEN ? <= 0 AND disk_total_gb > 0 AND ? > disk_total_gb THEN disk_total_gb
				       ELSE ?
				     END,
				     proxy_url = CASE WHEN ? <> '' THEN ? ELSE proxy_url END,
				     proxy_token_encrypted = CASE WHEN ? <> '' THEN ? ELSE proxy_token_encrypted END,
				     proxy_token_expires_at = CASE WHEN ? <> '' THEN ? ELSE proxy_token_expires_at END,
				     updated_at = ?,colab_presence_revision=colab_presence_revision+1
				 WHERE id = ? AND mode=? AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=? AND status IN ('running','warm')`+returningReadings,
				nextCount, nowISO, nowISO,
				gpuTotal, gpuUsed, gpuUtil,
				diskTot, diskTot,
				diskTot, diskUsed, diskTot, diskTot,
				diskTot, diskUsed,
				diskUsed,
				res.ProxyURL, res.ProxyURL,
				encProxyToken, encProxyToken,
				res.ProxyTokenExpiresAt, res.ProxyTokenExpiresAt,
				nowISO, nodeID, mode, accountID, colabEp,
			)
		} else {
			row = s.store.SQL.QueryRowContext(
				ctx,
				`UPDATE pool_nodes
				 SET keep_alive_count = ?, last_keep_alive_at = ?, last_heartbeat_at = ?,
				     last_keep_alive_error = NULL, idle_seconds = CASE WHEN ? THEN idle_seconds ELSE 0 END,
				     proxy_url = CASE WHEN ? <> '' THEN ? ELSE proxy_url END,
				     proxy_token_encrypted = CASE WHEN ? <> '' THEN ? ELSE proxy_token_encrypted END,
				     proxy_token_expires_at = CASE WHEN ? <> '' THEN ? ELSE proxy_token_expires_at END,
				     updated_at = ?,colab_presence_revision=colab_presence_revision+1
				 WHERE id = ? AND mode=? AND COALESCE(account_id,'')=? AND COALESCE(colab_endpoint,'')=? AND status IN ('running','warm')`+returningReadings,
				nextCount, nowISO, nowISO, sessionOnly,
				res.ProxyURL, res.ProxyURL,
				encProxyToken, encProxyToken,
				res.ProxyTokenExpiresAt, res.ProxyTokenExpiresAt,
				nowISO, nodeID, mode, accountID, colabEp,
			)
		}
		err := row.Scan(&saved.VRAMTotalGB, &saved.VRAMUsedGB, &saved.GPUUtilPercent, &saved.DiskTotalGB, &saved.DiskUsedGB)
		if errors.Is(err, sql.ErrNoRows) {
			return errHeartbeatNotApplied
		}
		return err
	})

	if saveErr != nil {
		return heartbeatSaveFailure(nodeID, prevCount, saveErr)
	}
	hb := HeartbeatResult{
		OK:              true,
		Alive:           true,
		NodeID:          nodeID,
		TokenRefreshed:  encProxyToken != "",
		KeepAliveCount:  nextCount,
		LastKeepAliveAt: &nowISO,
		Message:         fmt.Sprintf("节点「%s」保活心跳成功（累计 %d 次）", nodeName, nextCount),
	}
	if updated, getErr := s.GetNode(ctx, nodeID); getErr == nil {
		hb.VRAMTotalGB = updated.VRAMTotalGB
		hb.VRAMUsedGB = updated.VRAMUsedGB
		hb.VRAMPercent = updated.VRAMPercent
		hb.GPUUtilPercent = updated.GPUUtilPercent
		hb.GPUTemperatureC = updated.GPUTemperatureC
		hb.DiskTotalGB = updated.DiskTotalGB
		hb.DiskUsedGB = updated.DiskUsedGB
	} else {
		hb.VRAMTotalGB = saved.VRAMTotalGB
		hb.VRAMUsedGB = saved.VRAMUsedGB
		hb.VRAMPercent = CalcVRAMPercent(hb.VRAMUsedGB, hb.VRAMTotalGB)
		hb.GPUUtilPercent = saved.GPUUtilPercent
		hb.GPUTemperatureC = s.getNodeTemperature(nodeID)
		hb.DiskTotalGB = saved.DiskTotalGB
		hb.DiskUsedGB = saved.DiskUsedGB
	}
	return hb
}

var errHeartbeatNotApplied = errors.New("节点状态已被其他云端观测更新，本次心跳结果未应用")

func heartbeatRowChanged(row sql.Result) error {
	n, err := row.RowsAffected()
	if err == nil && n == 0 {
		return errHeartbeatNotApplied
	}
	return err
}

func heartbeatSaveFailure(nodeID string, count int, err error) HeartbeatResult {
	message := "心跳结果未保存：" + SanitizeLogError(err.Error(), 200)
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
