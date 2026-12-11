// 包 mcp 的实时算力池、账号余额、在线模型、配方、账单与远程命令工具实现。
package mcp

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
)

const mcpBalanceReportedSQL = `NOT EXISTS (SELECT 1 FROM google_account_bindings gb WHERE gb.account_id=accounts.id AND gb.mode='live')
  AND NOT EXISTS (SELECT 1 FROM cli_account_environments e WHERE e.result_status='registered' AND e.id=accounts.cli_profile_dir AND e.account_id=accounts.id AND e.balance_synced=0)`

func (s *Service) toolPoolOverview(ctx context.Context) (map[string]any, error) {
	mode := string(s.RuntimeMode(ctx))
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	var totalAccounts, activeAccounts, frozenAccounts int
	var totalBalance, dispatchableBalance float64
	reader := s.store.Reader()

	// 与账本汇总、账号列表严格保持 100% 同源口径：排除冻结/暂停/禁用/过期、未上报余额账号及已过期批次。
	accRows, err := reader.QueryContext(ctx, `
		SELECT status, role,
		       CASE
		         WHEN EXISTS (SELECT 1 FROM cu_batches b WHERE b.account_id = accounts.id)
		         THEN COALESCE((SELECT SUM(b.remaining_cu) FROM cu_batches b WHERE b.account_id = accounts.id AND b.remaining_cu > 0 AND b.expires_at > ?), 0.0)
		         ELSE CASE WHEN accounts.cu_balance > 0 THEN accounts.cu_balance ELSE 0.0 END
		       END AS eff_cu,
		       `+mcpBalanceReportedSQL+` AS balance_reported
		FROM accounts`,
		nowISO,
	)
	if err != nil {
		return nil, fmt.Errorf("读取账号总览失败: %w", err)
	}
	for accRows.Next() {
		var st, role string
		var effCU float64
		var balanceReported bool
		if scanErr := accRows.Scan(&st, &role, &effCU, &balanceReported); scanErr != nil {
			_ = accRows.Close()
			return nil, scanErr
		}
		totalAccounts++
		isDisabled := st == "frozen" || st == "paused" || st == "disabled" || st == "expired"
		if !isDisabled && balanceReported {
			totalBalance += effCU
			if role == "compute" || role == "hybrid" {
				dispatchableBalance += effCU
			}
		}
		switch st {
		case "active":
			activeAccounts++
		case "frozen":
			frozenAccounts++
		}
	}
	_ = accRows.Close()
	if err := accRows.Err(); err != nil {
		return nil, fmt.Errorf("读取账号总览失败: %w", err)
	}

	var totalNodes, runningNodes, warmNodes, lockedNodes int
	var totalVRAM, usedVRAM, nodeBurnRate float64
	nodeRows, err := reader.QueryContext(
		ctx,
		`SELECT status, vram_total_gb, vram_used_gb, COALESCE(lock_holder, ''),
		        CASE WHEN `+ledger.BillablePoolNodeSQL+` THEN cu_per_hour ELSE 0 END
		 FROM pool_nodes WHERE mode = ?`,
		mode,
	)
	if err != nil {
		return nil, fmt.Errorf("读取算力节点总览失败: %w", err)
	}
	for nodeRows.Next() {
		var st, holder string
		var vt, vu, rate float64
		if scanErr := nodeRows.Scan(&st, &vt, &vu, &holder, &rate); scanErr != nil {
			_ = nodeRows.Close()
			return nil, scanErr
		}
		totalNodes++
		nodeBurnRate += rate
		if st == "running" || st == "warm" {
			totalVRAM += vt
			usedVRAM += vu
			if st == "running" {
				runningNodes++
			} else {
				warmNodes++
			}
		}
		if holder != "" {
			lockedNodes++
		}
	}
	_ = nodeRows.Close()
	if err := nodeRows.Err(); err != nil {
		return nil, fmt.Errorf("读取显卡总览失败: %w", err)
	}

	var onlineModels int
	if err := reader.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM recipe_deployments WHERE mode = ? AND status IN ('running', 'deployed')`,
		mode,
	).Scan(&onlineModels); err != nil {
		return nil, fmt.Errorf("读取在线模型数失败: %w", err)
	}

	return map[string]any{
		"mode":                      mode,
		"total_accounts":            totalAccounts,
		"active_accounts":           activeAccounts,
		"frozen_accounts":           frozenAccounts,
		"total_cu_balance":          math.Round(totalBalance*10000) / 10000,
		"dispatchable_cu_remaining": math.Round(dispatchableBalance*10000) / 10000,
		"total_burn_rate_per_hour":  ledger.RoundFloat(nodeBurnRate, 4),
		"estimated_runway_hours":    ledger.EstimateRunwayHours(dispatchableBalance, nodeBurnRate),
		"total_nodes":              totalNodes,
		"running_nodes":            runningNodes,
		"warm_nodes":               warmNodes,
		"locked_nodes":             lockedNodes,
		"vram_total_gb":            math.Round(totalVRAM*10) / 10,
		"vram_used_gb":             math.Round(usedVRAM*10) / 10,
		"online_models_count":      onlineModels,
		"checked_at":               core.UTCNowISO(),
	}, nil
}

func (s *Service) toolListAccounts(ctx context.Context, args map[string]any) (map[string]any, error) {
	statusFilter, _ := args["status"].(string)
	statusFilter = strings.TrimSpace(statusFilter)
	q := `SELECT id, alias, tier, role, status, cu_balance, burn_rate_per_hour, updated_at FROM accounts`
	var qArgs []any
	if statusFilter != "" {
		q += ` WHERE status = ?`
		qArgs = append(qArgs, statusFilter)
	}
	q += ` ORDER BY cu_balance DESC LIMIT 200` // 智能体上下文有限，列表封顶 200 条

	rows, err := s.store.Reader().QueryContext(ctx, q, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, alias, tier, role, status, updatedAt string
		var bal, burn float64
		if scanErr := rows.Scan(&id, &alias, &tier, &role, &status, &bal, &burn, &updatedAt); scanErr != nil {
			return nil, scanErr
		}
		items = append(items, map[string]any{
			"id":                 id,
			"alias":              alias,
			"tier":               tier,
			"role":               role,
			"status":             status,
			"cu_balance":         math.Round(bal*100) / 100,
			"burn_rate_per_hour": math.Round(burn*100) / 100,
			"updated_at":         updatedAt,
		})
	}
	return map[string]any{"items": items, "total": len(items)}, rows.Err()
}

func (s *Service) toolListNodes(ctx context.Context, args map[string]any) (map[string]any, error) {
	mode := string(s.RuntimeMode(ctx))
	clauses := []string{"mode = ?"}
	qArgs := []any{mode}
	if v, _ := args["status"].(string); strings.TrimSpace(v) != "" {
		clauses = append(clauses, "status = ?")
		qArgs = append(qArgs, strings.TrimSpace(v))
	}
	if v, _ := args["source_type"].(string); strings.TrimSpace(v) != "" {
		clauses = append(clauses, "source_type = ?")
		qArgs = append(qArgs, strings.TrimSpace(v))
	}
	if v, _ := args["gpu_type"].(string); strings.TrimSpace(v) != "" {
		clauses = append(clauses, "gpu_type = ?")
		qArgs = append(qArgs, strings.TrimSpace(v))
	}

	q := `SELECT id, name, source_type, COALESCE(account_id, ''), gpu_type,
	             vram_total_gb, vram_used_gb, gpu_util_percent, cu_per_hour,
	             status, COALESCE(lock_holder, ''), updated_at
	      FROM pool_nodes WHERE ` + strings.Join(clauses, " AND ") + ` ORDER BY updated_at DESC LIMIT 200`
	rows, err := s.store.Reader().QueryContext(ctx, q, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, name, src, accID, gpu, st, holder, updatedAt string
		var vt, vu, util, rate float64
		if scanErr := rows.Scan(&id, &name, &src, &accID, &gpu, &vt, &vu, &util, &rate, &st, &holder, &updatedAt); scanErr != nil {
			return nil, scanErr
		}
		items = append(items, map[string]any{
			"id":               id,
			"name":             name,
			"source_type":      src,
			"account_id":       accID,
			"gpu_type":         gpu,
			"vram_total_gb":    vt,
			"vram_used_gb":     vu,
			"gpu_util_percent": util,
			"cu_per_hour":      rate,
			"status":           st,
			"lock_holder":      holder,
			"updated_at":       updatedAt,
		})
	}
	return map[string]any{"mode": mode, "items": items, "total": len(items)}, rows.Err()
}

func (s *Service) toolListModels(ctx context.Context, args map[string]any) (map[string]any, error) {
	mode := string(s.RuntimeMode(ctx))
	protoFilter, _ := args["protocol"].(string)
	protoFilter = strings.TrimSpace(protoFilter)

	q := `SELECT d.id, d.model_name, d.recipe_name, d.node_id, COALESCE(n.gpu_type, ''),
	             d.status, d.gateway_protocol, COALESCE(d.gateway_endpoint_url, ''), d.created_at
	      FROM recipe_deployments d
	      LEFT JOIN pool_nodes n ON n.id = d.node_id
	      WHERE d.mode = ? AND d.status IN ('running', 'deployed')`
	qArgs := []any{mode}
	if protoFilter != "" {
		q += ` AND d.gateway_protocol = ?`
		qArgs = append(qArgs, protoFilter)
	}
	q += ` ORDER BY d.created_at DESC LIMIT 200`

	rows, err := s.store.Reader().QueryContext(ctx, q, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, model, rname, nid, gpu, st, proto, ep, createdAt string
		if scanErr := rows.Scan(&id, &model, &rname, &nid, &gpu, &st, &proto, &ep, &createdAt); scanErr != nil {
			return nil, scanErr
		}
		items = append(items, map[string]any{
			"deployment_id":    id,
			"model_name":       model,
			"recipe_name":      rname,
			"node_id":          nid,
			"gpu_type":         gpu,
			"status":           st,
			"gateway_protocol": proto,
			"endpoint_url":     ep,
			"created_at":       createdAt,
		})
	}
	return map[string]any{"mode": mode, "items": items, "total": len(items)}, rows.Err()
}

func (s *Service) toolListRecipes(ctx context.Context, args map[string]any) (map[string]any, error) {
	cat, _ := args["category"].(string)
	cat = strings.TrimSpace(cat)
	q := `SELECT id, name, category, default_gpu, estimated_vram_gb, estimated_disk_gb, model_repo FROM recipes`
	var qArgs []any
	if cat != "" {
		q += ` WHERE category = ?`
		qArgs = append(qArgs, cat)
	}
	q += ` ORDER BY category ASC, name ASC LIMIT 100`

	rows, err := s.store.Reader().QueryContext(ctx, q, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, name, category, gpu, repo string
		var vram, disk float64
		if scanErr := rows.Scan(&id, &name, &category, &gpu, &vram, &disk, &repo); scanErr != nil {
			return nil, scanErr
		}
		items = append(items, map[string]any{
			"id":                id,
			"name":              name,
			"category":          category,
			"default_gpu":       gpu,
			"estimated_vram_gb": vram,
			"estimated_disk_gb": disk,
			"model_repo":        repo,
		})
	}
	tiers := recipes.DefaultGPUTiers()
	matrix := make([]map[string]any, 0, len(tiers))
	for _, t := range tiers {
		matrix = append(matrix, map[string]any{
			"gpu_type":     t.GPUType,
			"label":        t.Label,
			"vram_gb":      t.VRAMGB,
			"cu_per_hour":  t.CUPerHour,
			"architecture": t.Architecture,
		})
	}
	return map[string]any{
		"items":                items,
		"total":                len(items),
		"gpu_reference_matrix": matrix,
	}, rows.Err()
}

func (s *Service) toolBillingSummary(ctx context.Context, args map[string]any) (map[string]any, error) {
	days := 30
	if rawDays, ok := args["days"].(float64); ok && int(rawDays) >= 1 && int(rawDays) <= 365 {
		days = int(rawDays)
	}
	mode := string(s.RuntimeMode(ctx))
	now := time.Now().UTC()
	todayPrefix := now.Format("2006-01-02")
	cutoff := now.AddDate(0, 0, -days).Format("2006-01-02T15:04:05Z")

	nowISO := now.Format("2006-01-02T15:04:05Z")
	var todaySpent, windowSpent, totalBalance, dispatchableBalance, totalBurn float64
	if err := s.store.Reader().QueryRowContext(
		ctx,
		// 用时间范围代替 substr(created_at)，才能命中 (mode, created_at) 索引。
		`SELECT COALESCE(SUM(cu_consumed), 0.0) FROM ledger_records WHERE mode = ? AND created_at >= ? AND created_at < ? AND balance_adjustment_cu = 0`,
		mode, todayPrefix+"T00:00:00Z", now.AddDate(0, 0, 1).Format("2006-01-02")+"T00:00:00Z",
	).Scan(&todaySpent); err != nil {
		return nil, fmt.Errorf("查询今日算力消耗失败: %w", err)
	}
	if err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT COALESCE(SUM(cu_consumed), 0.0) FROM ledger_records WHERE mode = ? AND created_at >= ? AND balance_adjustment_cu = 0`,
		mode, cutoff,
	).Scan(&windowSpent); err != nil {
		return nil, fmt.Errorf("查询统计窗口算力消耗失败: %w", err)
	}
	if err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT
		     COALESCE(SUM(eff_cu), 0.0),
		     COALESCE(SUM(CASE WHEN role IN ('compute', 'hybrid') THEN eff_cu ELSE 0.0 END), 0.0),
		     COALESCE((SELECT SUM(cu_per_hour) FROM pool_nodes WHERE mode = ? AND `+ledger.BillablePoolNodeSQL+`), 0.0)
		 FROM (
		     SELECT role,
		            CASE
		              WHEN EXISTS (SELECT 1 FROM cu_batches b WHERE b.account_id = accounts.id)
		              THEN COALESCE((SELECT SUM(b.remaining_cu) FROM cu_batches b WHERE b.account_id = accounts.id AND b.remaining_cu > 0 AND b.expires_at > ?), 0.0)
		              ELSE CASE WHEN accounts.cu_balance > 0 THEN accounts.cu_balance ELSE 0.0 END
		            END AS eff_cu
		     FROM accounts
		     WHERE status NOT IN ('frozen', 'paused', 'disabled', 'expired') AND `+mcpBalanceReportedSQL+`
		 ) AS active_accounts`,
		mode, nowISO,
	).Scan(&totalBalance, &dispatchableBalance, &totalBurn); err != nil {
		return nil, fmt.Errorf("查询全池有效算力余额与燃速失败: %w", err)
	}

	return map[string]any{
		"mode":                      mode,
		"window_days":               days,
		"today_cu_spent":            math.Round(todaySpent*10000) / 10000,
		"window_cu_spent":           math.Round(windowSpent*10000) / 10000,
		"total_cu_balance":          math.Round(totalBalance*10000) / 10000,
		"dispatchable_cu_remaining": math.Round(dispatchableBalance*10000) / 10000,
		"burn_rate_per_hour":        ledger.RoundFloat(totalBurn, 4),
		"checked_at":                core.UTCNowISO(),
	}, nil
}

func (s *Service) toolExecCode(ctx context.Context, args map[string]any) (map[string]any, error) {
	nodeID, _ := args["node_id"].(string)
	code, _ := args["code"].(string)
	lang, _ := args["language"].(string)
	if strings.TrimSpace(nodeID) == "" || strings.TrimSpace(code) == "" {
		return nil, fmt.Errorf("exec_code 必须提供非空 node_id 与 code 参数")
	}
	if lang == "" {
		lang = "bash"
	}
	timeoutSec := 30
	if v, ok := args["timeout_seconds"].(float64); ok && int(v) > 0 {
		timeoutSec = int(v)
	}
	if s.runCode == nil {
		return nil, fmt.Errorf("当前未挂载远程命令执行器，请联系管理员启用工作台执行通道")
	}
	return s.runCode(ctx, strings.TrimSpace(nodeID), lang, code, timeoutSec)
}

func (s *Service) toolClaimOrRaceGPU(ctx context.Context, args map[string]any) (map[string]any, error) {
	if s.claimGPU == nil {
		return nil, fmt.Errorf("当前服务未挂载智能领卡/并发抢卡回调（claim_or_race_gpu 不可用）")
	}
	minVRAM := 16.0
	if v, ok := args["min_vram_gb"].(float64); ok && v > 0 {
		minVRAM = v
	}
	var gpuPriority []string
	if rawList, ok := args["gpu_priority"].([]any); ok {
		for _, item := range rawList {
			if gs, ok := item.(string); ok && strings.TrimSpace(gs) != "" {
				gpuPriority = append(gpuPriority, strings.TrimSpace(gs))
			}
		}
	}
	holder, _ := args["holder"].(string)
	return s.claimGPU(ctx, minVRAM, gpuPriority, strings.TrimSpace(holder))
}

func (s *Service) toolReleaseNode(ctx context.Context, args map[string]any) (map[string]any, error) {
	nodeID, _ := args["node_id"].(string)
	if strings.TrimSpace(nodeID) == "" {
		return nil, fmt.Errorf("release_node 必须提供非空 node_id 参数")
	}
	if s.releaseNode == nil {
		return nil, fmt.Errorf("当前服务未挂载算力节点释放/停机回调（release_node 不可用）")
	}
	force, _ := args["force"].(bool)
	reason, _ := args["reason"].(string)
	return s.releaseNode(ctx, strings.TrimSpace(nodeID), force, strings.TrimSpace(reason))
}

func (s *Service) toolDeployRecipe(ctx context.Context, args map[string]any) (map[string]any, error) {
	recipeID, _ := args["recipe_id"].(string)
	if strings.TrimSpace(recipeID) == "" {
		return nil, fmt.Errorf("deploy_recipe 必须提供非空 recipe_id 参数")
	}
	if s.deployRecipe == nil {
		return nil, fmt.Errorf("当前服务未挂载模型配方部署回调（deploy_recipe 不可用）")
	}
	var nodeIDPtr *string
	if nid, ok := args["node_id"].(string); ok && strings.TrimSpace(nid) != "" {
		clean := strings.TrimSpace(nid)
		nodeIDPtr = &clean
	}
	params, _ := args["params"].(map[string]any)
	forceOverride, _ := args["force_override"].(bool)
	return s.deployRecipe(ctx, strings.TrimSpace(recipeID), nodeIDPtr, params, forceOverride)
}

func (s *Service) toolListRemoteFiles(ctx context.Context, args map[string]any) (map[string]any, error) {
	nodeID, _ := args["node_id"].(string)
	if strings.TrimSpace(nodeID) == "" {
		return nil, fmt.Errorf("list_remote_files 必须提供非空 node_id 参数")
	}
	if s.listFiles == nil {
		return nil, fmt.Errorf("当前服务未挂载远端文件浏览回调（list_remote_files 不可用）")
	}
	relPath, _ := args["path"].(string)
	return s.listFiles(ctx, strings.TrimSpace(nodeID), strings.TrimSpace(relPath))
}
