// 包 mcp 的实时算力池、账号余额、在线模型、配方、账单与远程命令工具实现。
package mcp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	// maxClaimGPUPriorityItems 限制 claim_or_race_gpu 显卡优先级数组最大项数，防止读放大与任务表膨胀。
	maxClaimGPUPriorityItems = 16
	// maxClaimGPUPriorityItemRunes 限制单个显卡型号优先级项的最大字符数。
	maxClaimGPUPriorityItemRunes = 64
)

// requireReadStore 统一校验只读数据库句柄，避免无存储服务实例触发空指针崩溃。
func (s *Service) requireReadStore() (*db.Store, *sql.DB, error) {
	if s == nil || s.store == nil {
		return nil, nil, errors.New("当前 MCP 服务未挂载数据存储，只读查询暂不可用")
	}
	reader := s.store.Reader()
	if reader == nil {
		return nil, nil, errors.New("当前 MCP 服务未初始化只读数据库连接，只读查询暂不可用")
	}
	return s.store, reader, nil
}

// beginReadTx 在已校验的只读连接池上开启快照隔离级别的只读事务。
func (s *Service) beginReadTx(ctx context.Context) (*sql.Tx, error) {
	store, reader, err := s.requireReadStore()
	if err != nil {
		return nil, err
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if store.Dialect == db.DialectPostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := reader.BeginTx(ctx, opts)
	if err != nil {
		return nil, wrapToolStorageError("开启只读事务", err)
	}
	return tx, nil
}

func (s *Service) readToolMode(ctx context.Context, reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	mode, err := core.ReadRuntimeMode(ctx, reader, s.defaultMode)
	if err != nil {
		return "", fmt.Errorf("无法确认运行模式，请稍后重试")
	}
	return string(mode), nil
}

type depVRAMOverlay struct {
	depCount  int
	estVRAMGB float64
}

func loadActiveDeploymentVRAMOverlay(ctx context.Context, reader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, mode string) (map[string]depVRAMOverlay, error) {
	depOverlay := make(map[string]depVRAMOverlay)
	// 先独立完成只读聚合再打开节点主游标，严防 SQLite 单连接池嵌套游标引发死锁。
	depRows, err := reader.QueryContext(
		ctx,
		`SELECT d.node_id, COUNT(1), COALESCE(SUM(COALESCE(r.estimated_vram_gb, 4.0)), 0.0)
		 FROM recipe_deployments d
		 LEFT JOIN recipes r ON r.id = d.recipe_id
		 WHERE d.mode = ? AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`)
		 GROUP BY d.node_id`,
		mode,
	)
	if err != nil {
		return nil, wrapToolStorageError("读取活跃部署显存估算", err)
	}
	for depRows.Next() {
		var nid string
		var ov depVRAMOverlay
		if scanErr := depRows.Scan(&nid, &ov.depCount, &ov.estVRAMGB); scanErr != nil {
			_ = depRows.Close()
			return nil, wrapToolStorageError("扫描活跃部署显存估算", scanErr)
		}
		if nid != "" {
			depOverlay[nid] = ov
		}
	}
	_ = depRows.Close()
	if err := depRows.Err(); err != nil {
		return nil, wrapToolStorageError("读取活跃部署显存估算游标", err)
	}
	return depOverlay, nil
}

// applyNodeVRAMOverlay 对尚未完成首次遥测观测的活跃节点叠加活跃部署显存估算（上限 92%），已观测到的零值原样保留。
func applyNodeVRAMOverlay(nodeID, status string, vramTotal, vramUsed float64, vramObserved bool, depOverlay map[string]depVRAMOverlay) float64 {
	if (status != "running" && status != "warm") || vramObserved || vramUsed > 0.01 || vramTotal <= 0 {
		return vramUsed
	}
	ov, ok := depOverlay[nodeID]
	if !ok || ov.depCount <= 0 {
		return vramUsed
	}
	est := ov.estVRAMGB
	if est <= 0 {
		est = float64(ov.depCount) * 4.0
	}
	capVRAM := math.Round(vramTotal*0.92*10) / 10
	if est > capVRAM {
		est = capVRAM
	}
	return math.Round(est*10) / 10
}

func (s *Service) toolPoolOverview(ctx context.Context) (map[string]any, error) {
	reader, err := s.beginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	defer reader.Rollback()
	mode, err := s.readToolMode(ctx, reader)
	if err != nil {
		return nil, err
	}
	balances, err := ledger.ReadAccountBalances(ctx, reader, time.Now().UTC(), "")
	if err != nil {
		return nil, wrapToolStorageError("读取账号总览", err)
	}
	totalAccounts := len(balances)
	totalBalance, dispatchableBalance := ledger.SummarizeAccountBalances(balances)
	var activeAccounts, frozenAccounts int
	for _, account := range balances {
		switch account.Status {
		case "active":
			activeAccounts++
		case "frozen":
			frozenAccounts++
		}
	}

	depOverlay, err := loadActiveDeploymentVRAMOverlay(ctx, reader, mode)
	if err != nil {
		return nil, err
	}

	var totalNodes, retainedStoppedNodes, runningNodes, warmNodes, lockedNodes int
	var totalVRAM, usedVRAM float64
	nodeRows, err := reader.QueryContext(
		ctx,
		`SELECT id, COALESCE(source_type, 'colab'), status, COALESCE(verified_stopped, 0),
		        vram_total_gb, vram_used_gb, vram_used_observed, COALESCE(lock_holder, '')
		 FROM pool_nodes WHERE mode = ?`,
		mode,
	)
	if err != nil {
		return nil, wrapToolStorageError("读取算力节点总览", err)
	}
	for nodeRows.Next() {
		var nid, sourceType, st, holder string
		var verifiedInt int
		var vt, vu float64
		var vramObserved bool
		if scanErr := nodeRows.Scan(&nid, &sourceType, &st, &verifiedInt, &vt, &vu, &vramObserved, &holder); scanErr != nil {
			_ = nodeRows.Close()
			return nil, wrapToolStorageError("扫描算力节点总览", scanErr)
		}
		// 对齐显卡池 PoolStats 口径：72 小时对账留痕的已确认停机云卡单独计入 retained_stopped_nodes，不计入有效纳管总数。
		if strings.EqualFold(sourceType, "colab") && st == "stopped" && verifiedInt == 1 {
			retainedStoppedNodes++
			continue
		}
		totalNodes++
		if st == "running" || st == "warm" {
			vu = applyNodeVRAMOverlay(nid, st, vt, vu, vramObserved, depOverlay)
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
		return nil, wrapToolStorageError("读取显卡总览游标", err)
	}

	runwayOverview, err := ledger.ComputePoolRunwayOverview(ctx, reader, mode, time.Now().UTC())
	if err != nil {
		return nil, wrapToolStorageError("读取算力池四层统一续航指标", err)
	}

	var onlineModels int
	if err := reader.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM recipe_deployments d JOIN pool_nodes n ON n.id = d.node_id WHERE `+core.RoutableDeploymentSQL,
		mode,
	).Scan(&onlineModels); err != nil {
		return nil, wrapToolStorageError("读取在线模型数", err)
	}

	if err := reader.Commit(); err != nil {
		return nil, wrapToolStorageError("提交总览只读事务", err)
	}
	// 与账号列表及账本汇总口径保持 100% 同源（决策 2 方案 A）：
	// 主续航数字对齐最快断卡最短板，同时透传在跑池加权可续、闲置备用计算单元与排除无主/僵尸卡后的真实分母燃速。
	var estimatedRunway *float64
	if mode == string(core.ModeLive) && runwayOverview.RunwayNodeCount > 0 && runwayOverview.RunwayBurnRate > 0 {
		estimatedRunway = runwayOverview.MinActiveAccountRunwayHours
	}
	return map[string]any{
		"mode":                            mode,
		"total_accounts":                  totalAccounts,
		"active_accounts":                 activeAccounts,
		"frozen_accounts":                 frozenAccounts,
		"total_cu_balance":                math.Round(totalBalance*10000) / 10000,
		"dispatchable_cu_remaining":       math.Round(dispatchableBalance*10000) / 10000,
		"total_burn_rate_per_hour":        ledger.RoundFloat(runwayOverview.TotalBurnRate, 4),
		"estimated_runway_hours":          estimatedRunway,
		"min_active_account_runway_hours": runwayOverview.MinActiveAccountRunwayHours,
		"active_pool_runway_hours":        runwayOverview.ActivePoolRunwayHours,
		"idle_standby_cu_balance":         ledger.RoundFloat(runwayOverview.IdleStandbyCUBalance, 4),
		"runway_burn_rate_cu_per_hour":    ledger.RoundFloat(runwayOverview.RunwayBurnRate, 4),
		"total_nodes":                     totalNodes,
		"retained_stopped_nodes":          retainedStoppedNodes,
		"running_nodes":                   runningNodes,
		"warm_nodes":                      warmNodes,
		"locked_nodes":                    lockedNodes,
		"vram_total_gb":                   math.Round(totalVRAM*10) / 10,
		"vram_used_gb":                    math.Round(usedVRAM*10) / 10,
		"online_models_count":             onlineModels,
		"checked_at":                      core.UTCNowISO(),
	}, nil
}

func (s *Service) toolListAccounts(ctx context.Context, args map[string]any) (map[string]any, error) {
	_, reader, err := s.requireReadStore()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	statusFilter, _ := args["status"].(string)
	statusFilter = strings.TrimSpace(statusFilter)
	balances, err := ledger.ReadAccountBalances(ctx, reader, now, statusFilter)
	if err != nil {
		return nil, wrapToolStorageError("读取账号列表", err)
	}
	// 账号余额汇总不强依赖 system_settings 运行模式表；读取模式失败时安全回退默认模式，确保 list_accounts 不被模式表故障阻断。
	mode := string(core.ResolveRuntimeMode(ctx, reader, s.defaultMode))
	runwayOverview, runwayErr := ledger.ComputePoolRunwayOverview(ctx, reader, mode, now)
	sort.SliceStable(balances, func(i, j int) bool {
		if balances[i].CUBalanceReported != balances[j].CUBalanceReported {
			return balances[i].CUBalanceReported
		}
		return balances[i].CUBalance > balances[j].CUBalance
	})
	totalAccounts := len(balances)
	truncated := totalAccounts > 200
	if truncated {
		balances = balances[:200]
	}
	items := make([]map[string]any, 0, len(balances))
	for _, a := range balances {
		var detail ledger.AccountRunwayDetail
		if runwayErr == nil {
			detail = runwayOverview.AccountDetails[a.ID]
		}
		// 演练模式严格采用当前模式在跑节点燃速，绝不残留实机旧 burn_rate_per_hour。
		burnRate := detail.ActiveBurnRate
		if mode == string(core.ModeLive) && burnRate <= 0 {
			burnRate = math.Round(a.BurnRatePerHour*100) / 100
		}
		items = append(items, map[string]any{
			"id":                     a.ID,
			"alias":                  a.Alias,
			"tier":                   a.Tier,
			"role":                   a.Role,
			"status":                 a.Status,
			"cu_balance":             a.CUBalance,
			"cu_balance_reported":    a.CUBalanceReported,
			"burn_rate_per_hour":     ledger.RoundFloat(burnRate, 4),
			"current_runway_hours":   detail.CurrentRunwayHours,
			"has_unconfirmed_expiry": detail.HasUnconfirmedExpiry,
			"updated_at":             a.UpdatedAt,
		})
	}
	// 保留 total=len(items) 兼容既有契约，同时返回 total_accounts（截断前真实总数）与 truncated 标记。
	return map[string]any{
		"mode":           mode,
		"items":          items,
		"total":          len(items),
		"total_accounts": totalAccounts,
		"truncated":      truncated,
	}, nil
}

const (
	maxListPageSize   = 200
	maxListPageOffset = 100000
)

type listQuery struct {
	columns, from, orderBy string
	args                   []any
}

func parseListPagination(input map[string]any) (int64, int64, error) {
	limit, offset := int64(maxListPageSize), int64(0)
	if raw, present := input["limit"]; present {
		n, ok := raw.(float64)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) || n < 1 || n > maxListPageSize {
			return 0, 0, fmt.Errorf("limit 必须是 1 到 %d 之间的整数", maxListPageSize)
		}
		limit = int64(n)
	}
	if raw, present := input["offset"]; present {
		n, ok := raw.(float64)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) || n < 0 || n > maxListPageOffset {
			return 0, 0, fmt.Errorf("offset 必须是 0 到 %d 之间的整数", maxListPageOffset)
		}
		offset = int64(n)
	}
	return limit, offset, nil
}

func (s *Service) readListPage(ctx context.Context, mode string, input map[string]any, q listQuery, scan func(*sql.Rows) (map[string]any, error)) (map[string]any, error) {
	return s.readListPageWithBuilder(ctx, input, false, func(string) listQuery { return q }, mode, scan)
}

func (s *Service) readModeScopedListPage(ctx context.Context, input map[string]any, build func(mode string) listQuery, scan func(*sql.Rows) (map[string]any, error)) (map[string]any, error) {
	return s.readListPageWithBuilder(ctx, input, true, build, "", scan)
}

func (s *Service) readListPageWithBuilder(ctx context.Context, input map[string]any, resolveModeInTx bool, build func(mode string) listQuery, fixedMode string, scan func(*sql.Rows) (map[string]any, error)) (map[string]any, error) {
	limit, offset, err := parseListPagination(input)
	if err != nil {
		return nil, err
	}
	tx, err := s.beginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	mode := fixedMode
	if resolveModeInTx {
		mode, err = s.readToolMode(ctx, tx)
		if err != nil {
			return nil, err
		}
	}
	q := build(mode)
	rows, err := tx.QueryContext(ctx, "SELECT "+q.columns+q.from+" ORDER BY "+q.orderBy+" LIMIT ? OFFSET ?", append(q.args, limit, offset)...)
	if err != nil {
		return nil, wrapToolStorageError("查询分页列表", err)
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, wrapToolStorageError("扫描分页行记录", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapToolStorageError("读取分页游标", err)
	}
	// 不满一页且末项存在时，偏移加实际行数就是总数。满页或越过末尾要在同一快照计数。
	total := offset + int64(len(items))
	if int64(len(items)) == limit || (len(items) == 0 && offset > 0) {
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*)"+q.from, q.args...).Scan(&total); err != nil {
			return nil, wrapToolStorageError("统计分页总数", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, wrapToolStorageError("提交分页只读事务", err)
	}
	return map[string]any{"mode": mode, "items": items, "total": total}, nil
}

func (s *Service) toolListNodes(ctx context.Context, args map[string]any) (map[string]any, error) {
	statusFilter, _ := args["status"].(string)
	sourceFilter, _ := args["source_type"].(string)
	gpuFilter, _ := args["gpu_type"].(string)
	includeRetained, _ := args["include_retained_stopped"].(bool)
	limit, offset, err := parseListPagination(args)
	if err != nil {
		return nil, err
	}
	tx, err := s.beginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	mode, err := s.readToolMode(ctx, tx)
	if err != nil {
		return nil, err
	}
	// 与 pool_overview / PoolStats 同口径：先聚合活跃部署显存估算与账号四层续航，再扫描节点列表。
	now := time.Now().UTC()
	serverNowISO := now.Format(time.RFC3339)
	depOverlay, err := loadActiveDeploymentVRAMOverlay(ctx, tx, mode)
	if err != nil {
		return nil, err
	}
	runwayOverview, err := ledger.ComputePoolRunwayOverview(ctx, tx, mode, now)
	if err != nil {
		return nil, wrapToolStorageError("读取节点单卡续航指标", err)
	}
	clauses := []string{"mode = ?"}
	qArgs := []any{mode}
	cleanStatus := strings.TrimSpace(statusFilter)
	if cleanStatus != "" {
		clauses = append(clauses, "status = ?")
		qArgs = append(qArgs, cleanStatus)
	}
	// 与 pool_overview / PoolStats 同口径：默认排除 72 小时对账留痕的已确认停机云卡，除非显式查询 stopped 或传 include_retained_stopped=true。
	if cleanStatus != "stopped" && !includeRetained {
		clauses = append(clauses, "NOT (LOWER(COALESCE(source_type, 'colab')) = 'colab' AND status = 'stopped' AND COALESCE(verified_stopped, 0) = 1)")
	}
	if v := strings.TrimSpace(sourceFilter); v != "" {
		clauses = append(clauses, "source_type = ?")
		qArgs = append(qArgs, v)
	}
	if v := strings.TrimSpace(gpuFilter); v != "" {
		clauses = append(clauses, "gpu_type = ?")
		qArgs = append(qArgs, v)
	}
	fromClause := " FROM pool_nodes WHERE " + strings.Join(clauses, " AND ")
	columns := `id, name, source_type, COALESCE(account_id, ''), gpu_type,
	            vram_total_gb, vram_used_gb, vram_used_observed, gpu_util_percent, cu_per_hour,
	            status, COALESCE(verified_stopped, 0), COALESCE(lock_holder, ''), updated_at`
	rows, err := tx.QueryContext(ctx, "SELECT "+columns+fromClause+" ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?", append(qArgs, limit, offset)...)
	if err != nil {
		return nil, wrapToolStorageError("查询算力节点分页列表", err)
	}
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, name, src, accID, gpu, st, holder, updatedAt string
		var verifiedInt int
		var vt, vu, util, rate float64
		var vramObserved bool
		if scanErr := rows.Scan(&id, &name, &src, &accID, &gpu, &vt, &vu, &vramObserved, &util, &rate, &st, &verifiedInt, &holder, &updatedAt); scanErr != nil {
			_ = rows.Close()
			return nil, wrapToolStorageError("扫描算力节点行记录", scanErr)
		}
		vu = applyNodeVRAMOverlay(id, st, vt, vu, vramObserved, depOverlay)
		var estRunway *float64
		if strings.EqualFold(src, "colab") && (st == "running" || st == "warm" || st == "orphan") && rate > 0 && accID != "" {
			if detail, ok := runwayOverview.AccountDetails[accID]; ok && detail.CurrentRunwayHours != nil {
				v := *detail.CurrentRunwayHours
				estRunway = &v
			}
		}
		items = append(items, map[string]any{
			"id":                     id,
			"name":                   name,
			"source_type":            src,
			"account_id":             accID,
			"gpu_type":               gpu,
			"vram_total_gb":          vt,
			"vram_used_gb":           vu,
			"gpu_util_percent":       util,
			"cu_per_hour":            rate,
			"status":                 st,
			"verified_stopped":       verifiedInt == 1,
			"lock_holder":            holder,
			"estimated_runway_hours": estRunway,
			"server_now":             serverNowISO,
			"updated_at":             updatedAt,
		})
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapToolStorageError("读取算力节点游标", err)
	}
	total := offset + int64(len(items))
	if int64(len(items)) == limit || (len(items) == 0 && offset > 0) {
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*)"+fromClause, qArgs...).Scan(&total); err != nil {
			return nil, wrapToolStorageError("统计算力节点总数", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, wrapToolStorageError("提交节点列表只读事务", err)
	}
	return map[string]any{"mode": mode, "items": items, "total": total}, nil
}

func (s *Service) toolListModels(ctx context.Context, args map[string]any) (map[string]any, error) {
	protoFilter, _ := args["protocol"].(string)
	protoFilter = strings.TrimSpace(protoFilter)
	return s.readModeScopedListPage(ctx, args, func(mode string) listQuery {
		q := listQuery{
			columns: `d.id, d.model_name, d.recipe_name, d.node_id, COALESCE(n.gpu_type, ''),
	             d.status, d.gateway_protocol, COALESCE(d.gateway_endpoint_url, ''), d.created_at`,
			from: ` FROM recipe_deployments d
	      JOIN pool_nodes n ON n.id = d.node_id
	      WHERE ` + core.RoutableDeploymentSQL,
			orderBy: "d.created_at DESC, d.id DESC",
			args:    []any{mode},
		}
		if protoFilter == "openai-audio" {
			q.from += " AND d.gateway_protocol IN ('openai-audio','audio-speech','audio-transcriptions','openai-transcription','openai-audio-transcriptions')"
		} else if protoFilter != "" {
			q.from += ` AND d.gateway_protocol = ?`
			q.args = append(q.args, protoFilter)
		}
		return q
	}, func(rows *sql.Rows) (map[string]any, error) {
		var id, model, rname, nid, gpu, st, proto, ep, createdAt string
		if scanErr := rows.Scan(&id, &model, &rname, &nid, &gpu, &st, &proto, &ep, &createdAt); scanErr != nil {
			return nil, scanErr
		}
		if origin := RequestOrigin(ctx); origin != "" {
			if proto == "openai-transcription" || proto == "openai-audio-transcriptions" {
				ep = origin + "/v1/audio/transcriptions"
			} else {
				ep = origin + recipes.EndpointPath(proto)
			}
		}
		return map[string]any{
			"deployment_id":    id,
			"model_name":       model,
			"recipe_name":      rname,
			"node_id":          nid,
			"gpu_type":         gpu,
			"status":           st,
			"gateway_protocol": proto,
			"endpoint_url":     ep,
			"created_at":       createdAt,
		}, nil
	})
}

func (s *Service) toolListRecipes(ctx context.Context, args map[string]any) (map[string]any, error) {
	result, err := s.readRecipePage(ctx, args)
	if err != nil {
		return nil, err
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
	result["gpu_reference_matrix"] = matrix
	return result, nil
}

func (s *Service) toolBillingSummary(ctx context.Context, args map[string]any) (map[string]any, error) {
	days := 30
	if raw, provided := args["days"]; provided {
		rawDays, ok := raw.(float64)
		if !ok || rawDays != math.Trunc(rawDays) || rawDays < 1 || rawDays > 365 {
			return nil, fmt.Errorf("days 必须是 1 到 365 之间的整数")
		}
		days = int(rawDays)
	}
	now := time.Now().UTC()
	startDay, endDay := ledger.UTCDayWindow(now, days)

	nowISO := now.Format("2006-01-02T15:04:05Z")
	// 结算同时写入流水、扣减余额，账单的两次读取必须看到同一份提交。
	tx, err := s.beginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	mode, err := s.readToolMode(ctx, tx)
	if err != nil {
		return nil, err
	}
	// 统一调用主账本 QueryWindowSpend，确保标准 Z、空格分隔与带时区偏移时间戳与主账本 GetSummary 100% 一致。
	todayStart, todayEnd := ledger.UTCDayWindow(now, 1)
	todaySpent, err := ledger.QueryWindowSpend(ctx, tx, mode, todayStart, todayEnd)
	if err != nil {
		return nil, wrapToolStorageError("查询今日算力消耗", err)
	}
	windowSpent, err := ledger.QueryWindowSpend(ctx, tx, mode, startDay, endDay)
	if err != nil {
		return nil, wrapToolStorageError("查询统计窗口算力消耗", err)
	}
	runwayOverview, err := ledger.ComputePoolRunwayOverview(ctx, tx, mode, now)
	if err != nil {
		return nil, wrapToolStorageError("查询统计窗口四层续航指标", err)
	}
	balances, err := ledger.ReadAccountBalances(ctx, tx, now, "")
	if err != nil {
		return nil, wrapToolStorageError("查询全池有效算力余额", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, wrapToolStorageError("结束读取账单快照", err)
	}
	totalBalance, dispatchableBalance := ledger.SummarizeAccountBalances(balances)
	// 与账号列表及账本汇总口径保持 100% 同源（决策 2 方案 A）。
	var estimatedRunway *float64
	if mode == string(core.ModeLive) && runwayOverview.RunwayNodeCount > 0 && runwayOverview.RunwayBurnRate > 0 {
		estimatedRunway = runwayOverview.MinActiveAccountRunwayHours
	}

	return map[string]any{
		"mode":                            mode,
		"window_days":                     days,
		"today_cu_spent":                  math.Round(todaySpent*10000) / 10000,
		"window_cu_spent":                 math.Round(windowSpent*10000) / 10000,
		"total_cu_balance":                math.Round(totalBalance*10000) / 10000,
		"dispatchable_cu_remaining":       math.Round(dispatchableBalance*10000) / 10000,
		"burn_rate_per_hour":              ledger.RoundFloat(runwayOverview.TotalBurnRate, 4),
		"estimated_runway_hours":          estimatedRunway,
		"min_active_account_runway_hours": runwayOverview.MinActiveAccountRunwayHours,
		"active_pool_runway_hours":        runwayOverview.ActivePoolRunwayHours,
		"idle_standby_cu_balance":         ledger.RoundFloat(runwayOverview.IdleStandbyCUBalance, 4),
		"runway_burn_rate_cu_per_hour":    ledger.RoundFloat(runwayOverview.RunwayBurnRate, 4),
		"checked_at":                      nowISO,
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
	res, err := s.runCode(ctx, strings.TrimSpace(nodeID), lang, code, timeoutSec)
	if err != nil || res == nil {
		return res, err
	}
	// 对远端命令超长输出按 UTF-8 边界安全截断至 256 KiB，避免在 MCP JSON-RPC 层双份序列化膨胀。
	const truncSuffix = "\n…（输出过长，MCP 响应已截断）"
	out := make(map[string]any, len(res)+1)
	truncated := false
	for k, v := range res {
		if (k == "stdout" || k == "stderr") && v != nil {
			if s, ok := v.(string); ok {
				if cut, did := truncateUTF8Bytes(s, maxMCPToolFieldBytes, truncSuffix); did {
					out[k] = cut
					truncated = true
					continue
				}
			}
		}
		out[k] = v
	}
	if truncated {
		out["truncated"] = true
	}
	return out, nil
}

func (s *Service) toolClaimOrRaceGPU(ctx context.Context, args map[string]any) (map[string]any, error) {
	if s.claimGPU == nil {
		return nil, fmt.Errorf("当前服务未挂载智能领卡/并发抢卡回调（claim_or_race_gpu 不可用）")
	}
	minVRAM := 16.0
	if raw, exists := args["min_vram_gb"]; exists && raw != nil {
		v, ok := raw.(float64)
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 2048 {
			return nil, fmt.Errorf("min_vram_gb 必须是大于 0 且不超过 2048 的有限数字")
		}
		minVRAM = v
	}
	var gpuPriority []string
	if rawList, exists := args["gpu_priority"]; exists && rawList != nil {
		items, ok := rawList.([]any)
		if !ok {
			return nil, fmt.Errorf("claim_or_race_gpu 的 gpu_priority 必须为字符串数组")
		}
		if len(items) > maxClaimGPUPriorityItems {
			return nil, fmt.Errorf("claim_or_race_gpu 的 gpu_priority 最多允许 %d 项", maxClaimGPUPriorityItems)
		}
		seen := make(map[string]struct{}, len(items))
		gpuPriority = make([]string, 0, len(items))
		for _, item := range items {
			gs, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("claim_or_race_gpu 的 gpu_priority 每项必须为非空字符串")
			}
			clean := strings.TrimSpace(gs)
			if clean == "" {
				return nil, fmt.Errorf("claim_or_race_gpu 的 gpu_priority 不允许包含空白项")
			}
			if utf8.RuneCountInString(clean) > maxClaimGPUPriorityItemRunes || len(gs) > maxClaimGPUPriorityItemRunes*4 {
				return nil, fmt.Errorf("claim_or_race_gpu 的 gpu_priority 单项长度不能超过 %d 个字符", maxClaimGPUPriorityItemRunes)
			}
			dedupKey := strings.ToLower(clean)
			if _, dup := seen[dedupKey]; dup {
				continue
			}
			seen[dedupKey] = struct{}{}
			gpuPriority = append(gpuPriority, clean)
		}
	}
	holder, _ := args["holder"].(string)
	return s.claimGPU(ctx, minVRAM, gpuPriority, strings.TrimSpace(holder))
}

func (s *Service) toolUnlockNode(ctx context.Context, args map[string]any) (map[string]any, error) {
	nodeID, ok := args["node_id"].(string)
	if !ok || strings.TrimSpace(nodeID) == "" {
		return nil, fmt.Errorf("unlock_node 必须提供非空字符串参数 node_id")
	}
	var holder string
	if raw, exists := args["holder"]; exists && raw != nil {
		v, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("unlock_node 的 holder 参数必须为字符串")
		}
		holder = strings.TrimSpace(v)
	}
	var reason string
	if raw, exists := args["reason"]; exists && raw != nil {
		v, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("unlock_node 的 reason 参数必须为字符串")
		}
		reason = strings.TrimSpace(v)
	}
	if s.unlockNode == nil {
		return nil, fmt.Errorf("当前服务未挂载算力节点仅解锁回调（unlock_node 不可用）")
	}
	// VER-P2-07：严格要求明确持有人语义，绝不允许因省略 holder 强行解除他人独占锁。
	if holder == "" {
		return nil, fmt.Errorf("unlock_node 必须明确提供非空 holder（当前独占锁持有人标识），禁止省略持有人强行解除他人锁")
	}
	return s.unlockNode(ctx, strings.TrimSpace(nodeID), holder, reason)
}

func (s *Service) toolReleaseNode(ctx context.Context, args map[string]any) (map[string]any, error) {
	nodeID, ok := args["node_id"].(string)
	if !ok || strings.TrimSpace(nodeID) == "" {
		return nil, fmt.Errorf("release_node 必须提供非空字符串参数 node_id")
	}
	var action string
	if raw, exists := args["action"]; exists && raw != nil {
		v, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("release_node 的 action 参数必须为字符串（unlock 或 stop）")
		}
		action = strings.ToLower(strings.TrimSpace(v))
	}
	if action != "" && action != "unlock" && action != "stop" {
		return nil, fmt.Errorf("release_node 的 action 仅支持 unlock（仅释放独占锁）或 stop（高危停机回收）")
	}
	var confirmStop bool
	var confirmProvided bool
	if raw, exists := args["confirm_stop"]; exists && raw != nil {
		v, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("release_node 的 confirm_stop 参数必须为布尔值")
		}
		confirmStop = v
		confirmProvided = true
	}
	var force bool
	if raw, exists := args["force"]; exists && raw != nil {
		v, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("release_node 的 force 参数必须为布尔值")
		}
		force = v
	}
	var holder string
	if raw, exists := args["holder"]; exists && raw != nil {
		v, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("release_node 的 holder 参数必须为字符串")
		}
		holder = strings.TrimSpace(v)
	}
	var reason string
	if raw, exists := args["reason"]; exists && raw != nil {
		v, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("release_node 的 reason 参数必须为字符串")
		}
		reason = strings.TrimSpace(v)
	}
	if action == "unlock" {
		if confirmStop {
			return nil, fmt.Errorf("release_node 不能同时传入 action=unlock 与 confirm_stop=true，请明确选择仅解锁或停机回收")
		}
		if force {
			return nil, fmt.Errorf("release_node 在 action=unlock 仅解锁模式下不支持 force=true，请改用 unlock_node 并传入明确 holder")
		}
		return s.toolUnlockNode(ctx, args)
	}
	// VER-P2-07：显式拒绝反向冲突参数 action="stop" 搭配 confirm_stop=false，防止意外停机毁卡。
	if action == "stop" && confirmProvided && !confirmStop {
		return nil, fmt.Errorf("release_node 参数冲突：不能同时传入 action=stop 与 confirm_stop=false，请明确是否确认停机回收")
	}
	// 防止智能体误以为 release_node 仅释放独占锁而无条件销毁在线显卡及全部在线模型。
	if action != "stop" && !confirmStop {
		return nil, fmt.Errorf("安全拦截：release_node 会停机回收算力节点并级联下线该节点上的全部在线模型；若仅需解除独占锁并保留节点，请改用 unlock_node 工具（或显式传 action=\"unlock\"）；如确认执行停机回收，请显式传入 confirm_stop=true 或 action=\"stop\"")
	}
	if holder != "" {
		return nil, fmt.Errorf("release_node 停机回收模式不支持 holder 参数；如仅需按持有人解除独占锁，请改用 unlock_node 工具")
	}
	if s.releaseNode == nil {
		return nil, fmt.Errorf("当前服务未挂载算力节点停机回收回调（release_node 不可用）")
	}
	return s.releaseNode(ctx, strings.TrimSpace(nodeID), force, reason)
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
	var forceOverride bool
	if raw, exists := args["force_override"]; exists && raw != nil {
		v, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("deploy_recipe 的 force_override 参数必须为布尔值")
		}
		forceOverride = v
	}
	var confirmLockedNode bool
	var confirmProvided bool
	if raw, exists := args["confirm_locked_node"]; exists && raw != nil {
		v, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("deploy_recipe 的 confirm_locked_node 参数必须为布尔值")
		}
		confirmLockedNode = v
		confirmProvided = true
	}
	// S55-P2-31（M12-04/M25-01）：显式拦截反向冲突参数 force_override=true 搭配 confirm_locked_node=false，
	// 防止服务端为兼容旧版 force_override 覆锁而静默推翻调用方显式拒绝覆盖独占锁的声明（对齐 release_node 契约）。
	if forceOverride && confirmProvided && !confirmLockedNode {
		return nil, fmt.Errorf("deploy_recipe 参数冲突：不能同时传入 force_override=true 与 confirm_locked_node=false，请明确是否允许覆盖独占锁（若仅确认覆盖独占锁请传 confirm_locked_node=true）")
	}
	// 始终显式写入上下文以覆盖可能残留的外层 ConfirmLockedNode 值，杜绝跨层污染。
	ctx = WithConfirmLockedNode(ctx, confirmLockedNode)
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
