package recipes

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type deploymentRawRecord struct {
	out                                    RecipeDeploymentOut
	paramsRaw                              string
	accessURL                              sql.NullString
	logsRaw                                string
	baseURL                                string
	endpointURL                            string
	protocol                               string
	apiKeyID                               sql.NullString
	apiKeyPref                             string
	apiKeyEnc                              string
	apiKeyHash                             string
	apiKeyEnabled                          int
	apiKeyExpires, apiKeyMode, apiKeyModel string
	tuningRaw                              string
}

func scanDeploymentRaw(scanner interface{ Scan(dest ...any) error }) (deploymentRawRecord, error) {
	var r deploymentRawRecord
	err := scanner.Scan(
		&r.out.ID, &r.out.RecipeID, &r.out.RecipeName, &r.out.NodeID, &r.out.NodeName, &r.out.Status,
		&r.paramsRaw, &r.accessURL, &r.logsRaw, &r.out.ModelName,
		&r.baseURL, &r.endpointURL, &r.protocol,
		&r.apiKeyID, &r.apiKeyPref, &r.tuningRaw, &r.out.Mode, &r.out.CreatedAt,
		&r.out.ReadyAt, &r.apiKeyEnc, &r.apiKeyHash, &r.apiKeyEnabled, &r.apiKeyExpires, &r.apiKeyMode, &r.apiKeyModel,
	)
	return r, err
}

// getRecipesByIDs 单条 SQL 批量拉取去重后的模型配方集合，彻底根除列表接口 1+N 查询风暴。
func (s *Service) getRecipesByIDs(ctx context.Context, ids []string) (map[string]RecipeOut, error) {
	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, raw := range ids {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		unique = append(unique, clean)
	}
	res := make(map[string]RecipeOut, len(unique))
	if len(unique) == 0 {
		return res, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(unique)), ",")
	args := make([]any, len(unique))
	for i, id := range unique {
		args[i] = id
	}
	query := fmt.Sprintf(`
SELECT id, name, category, description, builtin, default_gpu,
       estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
       params_b, default_quant, release_label, source_url,
       workflow_json, extracted_params_json, created_at, updated_at
FROM recipes WHERE id IN (%s)`, placeholders)
	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("批量查询模型配方失败: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		item, scanErr := scanRecipeRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		res[item.ID] = item
	}
	return res, rows.Err()
}

// buildDeploymentStatusFilter 解析并校验部署列表的可选状态筛选条件，返回 SQL 片段、绑定参数与统计口径桶名。
func buildDeploymentStatusFilter(raw string) (clause string, args []any, bucket string, err error) {
	clean := strings.ToLower(strings.TrimSpace(raw))
	switch clean {
	case "", "all":
		return "", nil, "all", nil
	case "active", "running":
		return "status IN (" + core.ActiveDeploymentStatusSQLIn + ")", nil, "running", nil
	case "failed":
		return "status = ?", []any{"failed"}, "failed", nil
	case "stopped":
		return "status NOT IN (" + core.ActiveDeploymentStatusSQLIn + ") AND status <> 'failed'", nil, "stopped", nil
	case "ended":
		return "status NOT IN (" + core.ActiveDeploymentStatusSQLIn + ")", nil, "ended", nil
	case "deployed", "deploying", "starting", "loading", "downloading":
		return "status = ?", []any{clean}, "exact", nil
	default:
		return "", nil, "", fmt.Errorf("%w: 不支持的部署状态筛选值 %q（可选 all/active/running/failed/stopped/ended）", ErrBadRequest, strings.TrimSpace(raw))
	}
}

func (s *Service) queryDeploymentItems(
	ctx context.Context,
	mode string,
	allModes bool,
	statusClause string,
	statusArgs []any,
	limit, offset int,
	publicOrigin string,
) ([]RecipeDeploymentOut, int64, error) {
	query := `
SELECT d.id, d.recipe_id, d.recipe_name, d.node_id, d.node_name, d.status,
       d.params_json, d.access_url, d.logs_json, d.model_name,
       d.gateway_base_url, d.gateway_endpoint_url, d.gateway_protocol,
       d.api_key_id, d.api_key_prefix, d.runtime_tuning_json, d.mode, d.created_at,
       COALESCE(d.ready_at, ''), CASE WHEN k.enabled=1 THEN k.key_encrypted ELSE '' END,
       COALESCE(k.key_hash,''), COALESCE(k.enabled,0), COALESCE(k.expires_at,''),
       COALESCE(k.fixed_mode,''), COALESCE(k.fixed_model,'')
FROM recipe_deployments d
LEFT JOIN gateway_keys k ON k.id = d.api_key_id`
	var conds []string
	var args []any
	if !allModes {
		conds = append(conds, "d.mode = ?")
		args = append(args, mode)
	}
	if statusClause != "" {
		conds = append(conds, statusClause)
		args = append(args, statusArgs...)
	}
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	// 与 0044 复合索引 recipe_deployments(mode, created_at DESC, id DESC) 对齐，避免分页列表排序产生临时树。
	query += ` ORDER BY d.created_at DESC, d.id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	var sqlCount int64 = 1
	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, sqlCount, fmt.Errorf("查询部署列表失败: %w", err)
	}
	defer rows.Close()

	rawRecords := make([]deploymentRawRecord, 0, min(limit, 50))
	recipeIDs := make([]string, 0, min(limit, 50))
	for rows.Next() {
		rec, scanErr := scanDeploymentRaw(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, sqlCount, scanErr
		}
		rawRecords = append(rawRecords, rec)
		recipeIDs = append(recipeIDs, rec.out.RecipeID)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, sqlCount, rowsErr
	}
	if len(rawRecords) == 0 {
		return []RecipeDeploymentOut{}, sqlCount, nil
	}

	sqlCount++
	recipeMap, err := s.getRecipesByIDs(ctx, recipeIDs)
	if err != nil {
		return nil, sqlCount, err
	}

	out := make([]RecipeDeploymentOut, 0, len(rawRecords))
	for _, raw := range rawRecords {
		var recPtr *RecipeOut
		if rec, ok := recipeMap[raw.out.RecipeID]; ok {
			recCopy := rec
			recPtr = &recCopy
		}
		out = append(out, s.assembleDeploymentOut(raw, recPtr, publicOrigin, nil))
	}
	return out, sqlCount, nil
}

// ListDeployments 按恒定 <=3 条批量 SQL 查询当前模式（或全模式）部署列表，彻底消除 1+2N 串行查询瓶颈；
// 管理态会对活跃部署已加密落盘的专属密钥安全解密以供直接复制（历史空密文或停用/失败部署仅返回前缀）。
func (s *Service) ListDeployments(ctx context.Context, limit int, allModes bool, publicOrigin string) ([]RecipeDeploymentOut, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var sqlCount int64
	var mode string
	if !allModes {
		mode = s.currentMode(ctx)
		sqlCount++
	}
	items, queryCount, err := s.queryDeploymentItems(ctx, mode, allModes, "", nil, limit, 0, publicOrigin)
	sqlCount += queryCount
	if err != nil {
		return nil, err
	}
	s.lastListDeploySQLCount.Store(sqlCount)
	return items, nil
}

// ListDeploymentsPage 分页查询部署列表并同步返回库内该模式（或全模式）精准全量统计，彻底根除 limit 截断导致的累计总数失真。
func (s *Service) ListDeploymentsPage(ctx context.Context, q DeploymentListQuery, publicOrigin string) (DeploymentListResponse, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > 100000 {
		offset = 100000
	}
	statusClause, statusArgs, bucket, err := buildDeploymentStatusFilter(q.Status)
	if err != nil {
		return DeploymentListResponse{}, err
	}

	var sqlCount int64
	var mode string
	if !q.AllModes {
		mode = s.currentMode(ctx)
		sqlCount++
	}

	// 单条轻量聚合 SQL 一次性精准汇总全库总数与三态互斥分组计数（恒有 running + failed + stopped == total）
	statsQuery := fmt.Sprintf(`
SELECT COUNT(*),
       COALESCE(SUM(CASE WHEN status IN (%s) THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status NOT IN (%s) AND status <> 'failed' THEN 1 ELSE 0 END), 0)
FROM recipe_deployments`, core.ActiveDeploymentStatusSQLIn, core.ActiveDeploymentStatusSQLIn)
	var statsArgs []any
	if !q.AllModes {
		statsQuery += ` WHERE mode = ?`
		statsArgs = append(statsArgs, mode)
	}
	var total, runningCount, failedCount, stoppedCount int
	sqlCount++
	if scanErr := s.store.Reader().QueryRowContext(ctx, statsQuery, statsArgs...).Scan(&total, &runningCount, &failedCount, &stoppedCount); scanErr != nil {
		return DeploymentListResponse{}, fmt.Errorf("统计模型部署全量概览失败: %w", scanErr)
	}

	var filteredTotal int
	switch bucket {
	case "all":
		filteredTotal = total
	case "running":
		filteredTotal = runningCount
	case "failed":
		filteredTotal = failedCount
	case "stopped":
		filteredTotal = stoppedCount
	case "ended":
		filteredTotal = failedCount + stoppedCount
	default:
		cntQuery := `SELECT COUNT(*) FROM recipe_deployments WHERE `
		var cntConds []string
		var cntArgs []any
		if !q.AllModes {
			cntConds = append(cntConds, "mode = ?")
			cntArgs = append(cntArgs, mode)
		}
		cntConds = append(cntConds, statusClause)
		cntArgs = append(cntArgs, statusArgs...)
		cntQuery += strings.Join(cntConds, " AND ")
		sqlCount++
		if cntErr := s.store.Reader().QueryRowContext(ctx, cntQuery, cntArgs...).Scan(&filteredTotal); cntErr != nil {
			return DeploymentListResponse{}, fmt.Errorf("统计筛选后部署条数失败: %w", cntErr)
		}
	}

	items, queryCount, err := s.queryDeploymentItems(ctx, mode, q.AllModes, statusClause, statusArgs, limit, offset, publicOrigin)
	sqlCount += queryCount
	if err != nil {
		return DeploymentListResponse{}, err
	}
	s.lastListDeploySQLCount.Store(sqlCount)

	return DeploymentListResponse{
		Items:         items,
		Total:         total,
		RunningCount:  runningCount,
		FailedCount:   failedCount,
		StoppedCount:  stoppedCount,
		FilteredTotal: filteredTotal,
		Limit:         limit,
		Offset:        offset,
	}, nil
}

// PruneDeployments 按正向白名单在单事务内原子清理超期已停用或失败的历史部署，铁血保护全部活跃状态并回收过期内存状态。
func (s *Service) PruneDeployments(ctx context.Context, olderThanDays int, actor string) (DeploymentsPruneResponse, error) {
	if olderThanDays < 1 || olderThanDays > 3650 {
		return DeploymentsPruneResponse{}, fmt.Errorf("%w: older_than_days 必须在 1~3650 之间", ErrBadRequest)
	}
	mode := s.currentMode(ctx)
	cutoff := s.nowUTC().Add(-time.Duration(olderThanDays) * 24 * time.Hour).Format("2006-01-02T15:04:05Z")

	var protectedActive, remaining int
	var deleted int64
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		activeSQL := fmt.Sprintf(`
SELECT COUNT(*) FROM recipe_deployments
WHERE mode = ? AND status IN (%s)`, core.ActiveDeploymentStatusSQLIn)
		if scanErr := tx.QueryRowContext(ctx, activeSQL, mode).Scan(&protectedActive); scanErr != nil {
			return scanErr
		}

		res, execErr := tx.ExecContext(ctx, `
DELETE FROM recipe_deployments
WHERE mode = ? AND status IN ('stopped', 'failed') AND created_at < ?`, mode, cutoff)
		if execErr != nil {
			return execErr
		}
		aff, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		deleted = aff
		if scanErr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipe_deployments WHERE mode = ?`, mode).Scan(&remaining); scanErr != nil {
			return scanErr
		}
		return tx.Commit()
	})
	if err != nil {
		return DeploymentsPruneResponse{}, fmt.Errorf("清理历史部署记录失败: %w", err)
	}
	s.pruneStaleMemoryMaps(ctx)
	s.writeAudit(ctx, actor, "deployment.prune", mode, "ok", fmt.Sprintf("清理 %d 条超期停用/失败部署，保护 %d 条活跃部署", deleted, protectedActive))
	return DeploymentsPruneResponse{
		OK:                   true,
		Mode:                 mode,
		OlderThanDays:        olderThanDays,
		DeletedCount:         int(deleted),
		ProtectedActiveCount: protectedActive,
		RemainingCount:       remaining,
		Message:              fmt.Sprintf("已清理 %d 条早于 %d 天的历史停用记录（已保护 %d 条活跃部署）", deleted, olderThanDays, protectedActive),
	}, nil
}

// pruneStaleMemoryMaps 清理已非活跃部署残留的 probeFails/watcherLastProbed 及已删除节点的 nodeEpochs，消除长驻进程内存慢泄漏。
func (s *Service) pruneStaleMemoryMaps(ctx context.Context) {
	if s.store == nil || s.store.Reader() == nil {
		return
	}
	activeDeps := make(map[string]struct{})
	if rows, err := s.store.Reader().QueryContext(ctx, `SELECT id FROM recipe_deployments WHERE status IN (`+core.ActiveDeploymentStatusSQLIn+`)`); err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				activeDeps[id] = struct{}{}
			}
		}
		_ = rows.Close()
		s.probeMu.Lock()
		for depID := range s.probeFails {
			if _, ok := activeDeps[depID]; !ok {
				delete(s.probeFails, depID)
			}
		}
		for depID := range s.watcherLastProbed {
			if _, ok := activeDeps[depID]; !ok {
				delete(s.watcherLastProbed, depID)
			}
		}
		s.probeMu.Unlock()
	}

	liveNodes := make(map[string]struct{})
	if rows, err := s.store.Reader().QueryContext(ctx, `SELECT id FROM pool_nodes`); err == nil {
		for rows.Next() {
			var nid string
			if rows.Scan(&nid) == nil {
				liveNodes[nid] = struct{}{}
			}
		}
		_ = rows.Close()
		s.nodeEpochMu.Lock()
		for nid := range s.nodeEpochs {
			if _, ok := liveNodes[nid]; !ok {
				delete(s.nodeEpochs, nid)
			}
		}
		s.nodeEpochMu.Unlock()
	}
}

func (s *Service) getDeploymentOut(ctx context.Context, depID, publicOrigin string, oneTimeRawKey *string) (RecipeDeploymentOut, error) {
	row := s.store.Reader().QueryRowContext(ctx, `
SELECT d.id, d.recipe_id, d.recipe_name, d.node_id, d.node_name, d.status,
       d.params_json, d.access_url, d.logs_json, d.model_name,
       d.gateway_base_url, d.gateway_endpoint_url, d.gateway_protocol,
       d.api_key_id, d.api_key_prefix, d.runtime_tuning_json, d.mode, d.created_at,
       COALESCE(d.ready_at, ''), CASE WHEN k.enabled=1 THEN k.key_encrypted ELSE '' END,
       COALESCE(k.key_hash,''), COALESCE(k.enabled,0), COALESCE(k.expires_at,''),
       COALESCE(k.fixed_mode,''), COALESCE(k.fixed_model,'')
FROM recipe_deployments d
LEFT JOIN gateway_keys k ON k.id = d.api_key_id
WHERE d.id = ?`, strings.TrimSpace(depID))
	raw, err := scanDeploymentRaw(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return RecipeDeploymentOut{}, ErrNotFound
		}
		return RecipeDeploymentOut{}, fmt.Errorf("查询部署详情失败: %w", err)
	}
	var recPtr *RecipeOut
	if rec, recErr := s.GetRecipe(ctx, raw.out.RecipeID); recErr == nil {
		recPtr = &rec
	}
	return s.assembleDeploymentOut(raw, recPtr, publicOrigin, oneTimeRawKey), nil
}
