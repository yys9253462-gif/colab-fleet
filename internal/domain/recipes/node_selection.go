package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

type candidateNode struct {
	ID             string
	Name           string
	GPUType        string
	VRAMTotalGB    float64
	VRAMUsedGB     float64
	DiskTotalGB    float64
	Status         string
	Mode           string
	CreatedAt      string
	ActiveDepCount int
	OccupiedVRAMGB float64
}

// calcNodeOccupiedVRAMGB 按活跃部署实际参数合计显存，排除待替换的实例。
func (s *Service) calcNodeOccupiedVRAMGB(ctx context.Context, nodeID, mode, excludeDepID string) (float64, error) {
	rows, err := s.store.SQL.QueryContext(ctx, `
SELECT d.recipe_id, COALESCE(d.params_json, '{}'), COALESCE(r.estimated_vram_gb, 0)
FROM recipe_deployments d
LEFT JOIN recipes r ON r.id = d.recipe_id
WHERE d.node_id = ? AND d.mode = ? AND d.id != ?
  AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, nodeID, mode, excludeDepID)
	if err != nil {
		return 0, err
	}
	type depItem struct {
		recipeID  string
		paramsRaw string
		staticGB  float64
	}
	var items []depItem
	for rows.Next() {
		var it depItem
		if scanErr := rows.Scan(&it.recipeID, &it.paramsRaw, &it.staticGB); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		items = append(items, it)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return 0, rowsErr
	}

	var total float64
	if len(items) == 0 {
		return 0, nil
	}
	recipeIDs := make([]string, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.recipeID) != "" {
			recipeIDs = append(recipeIDs, it.recipeID)
		}
	}
	recMap, _ := s.getRecipesByIDs(ctx, recipeIDs)
	for _, it := range items {
		rec, ok := recMap[it.recipeID]
		if !ok {
			total += it.staticGB
			continue
		}
		var params map[string]any
		_ = json.Unmarshal([]byte(it.paramsRaw), &params)
		total += EstimateDynamicVRAMGB(rec, params)
	}
	return roundTo(total, 2), nil
}

// selectTargetNode 按「空闲卡绝对优先 → 扣除已占显存后 92% 显存安全够用 → 最小够用显存 → 最新上线卡」精准选卡。
func (s *Service) selectTargetNode(ctx context.Context, rec RecipeOut, params map[string]any, requestedNodeID *string, mode string, forceOverride, replaceExisting bool, requiredVRAMGB float64, port int) (candidateNode, error) {
	query := fmt.Sprintf(`
SELECT n.id, n.name, n.gpu_type, n.vram_total_gb, COALESCE(n.vram_used_gb, 0), n.disk_total_gb, n.status, n.mode, n.created_at,
       (SELECT COUNT(*) FROM recipe_deployments d
        WHERE d.node_id = n.id AND d.mode = n.mode
          AND d.status IN (%s)) AS active_dep_count,
       COALESCE((SELECT SUM(COALESCE(r.estimated_vram_gb, 0))
        FROM recipe_deployments d
        LEFT JOIN recipes r ON r.id = d.recipe_id
        WHERE d.node_id = n.id AND d.mode = n.mode
          AND d.status IN (%s)), 0) AS occupied_vram_gb
FROM pool_nodes n
WHERE n.mode = ? AND n.status IN ('running', 'warm')`, core.ActiveDeploymentStatusSQLIn, core.ActiveDeploymentStatusSQLIn)
	rows, err := s.store.SQL.QueryContext(ctx, query, mode)
	if err != nil {
		return candidateNode{}, fmt.Errorf("查询可用算力节点失败: %w", err)
	}
	defer rows.Close()

	var nodes []candidateNode
	for rows.Next() {
		var n candidateNode
		if scanErr := rows.Scan(&n.ID, &n.Name, &n.GPUType, &n.VRAMTotalGB, &n.VRAMUsedGB, &n.DiskTotalGB, &n.Status, &n.Mode, &n.CreatedAt, &n.ActiveDepCount, &n.OccupiedVRAMGB); scanErr != nil {
			_ = rows.Close()
			return candidateNode{}, scanErr
		}
		// 综合同卡活跃部署预计显存与 nvidia-smi 实测已占显存，取较大值严防混部爆显存
		if n.VRAMUsedGB > n.OccupiedVRAMGB {
			n.OccupiedVRAMGB = n.VRAMUsedGB
		}
		nodes = append(nodes, n)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return candidateNode{}, rowsErr
	}
	for i := range nodes {
		if nodes[i].ActiveDepCount > 0 {
			if dynOcc, occErr := s.calcNodeOccupiedVRAMGB(ctx, nodes[i].ID, mode, ""); occErr == nil {
				nodes[i].OccupiedVRAMGB = dynOcc
				if nodes[i].VRAMUsedGB > nodes[i].OccupiedVRAMGB {
					nodes[i].OccupiedVRAMGB = nodes[i].VRAMUsedGB
				}
			}
		}
	}
	if len(nodes) == 0 {
		return candidateNode{}, ErrNoAvailableNode
	}

	// 若用户显式指定节点，直接校验该节点显存与磁盘阈值
	if requestedNodeID != nil && strings.TrimSpace(*requestedNodeID) != "" {
		wantID := strings.TrimSpace(*requestedNodeID)
		for _, n := range nodes {
			if n.ID == wantID {
				evalNode := n
				if replaceExisting && evalNode.ActiveDepCount > 0 {
					// 替换模式下将清掉该节点全部活跃旧部署，核算时扣除其占用的显存，且放行同端口替换
					evalNode.OccupiedVRAMGB = 0
				}
				if err := checkNodeResourceGuard(evalNode, rec, params, requiredVRAMGB, forceOverride); err != nil {
					return candidateNode{}, err
				}
				if replaceExisting {
					return n, nil
				}
				return n, s.checkNodePort(ctx, n.ID, mode, "", port)
			}
		}
		return candidateNode{}, fmt.Errorf("%w: 指定算力节点 %s 不在线或不属于当前模式", ErrNotFound, wantID)
	}

	// 自动选卡：先筛选满足显存 92% 与磁盘安全线的候选卡（若全部超限且未强行覆盖则明确拦截）
	suitable := make([]candidateNode, 0, len(nodes))
	for _, n := range nodes {
		evalNode := n
		if replaceExisting && evalNode.ActiveDepCount > 0 {
			evalNode.OccupiedVRAMGB = 0
		}
		if checkNodeResourceGuard(evalNode, rec, params, requiredVRAMGB, forceOverride) == nil {
			suitable = append(suitable, n)
		}
	}
	if len(suitable) == 0 {
		return candidateNode{}, fmt.Errorf("%w: 当前在线显卡显存或磁盘均不足以安全运行「%s」（动态预计显存 %.2f GB、磁盘 %.1f GB）",
			ErrVRAMBlocked, rec.Name, requiredVRAMGB, rec.EstimatedDiskGB)
	}

	// 铁律排序：空闲卡绝对优先（active_dep_count ASC）→ 最小够用显存（VRAMTotalGB ASC）→ 最新上线卡（CreatedAt DESC）
	sort.SliceStable(suitable, func(i, j int) bool {
		if suitable[i].ActiveDepCount != suitable[j].ActiveDepCount {
			return suitable[i].ActiveDepCount < suitable[j].ActiveDepCount
		}
		if suitable[i].VRAMTotalGB != suitable[j].VRAMTotalGB {
			return suitable[i].VRAMTotalGB < suitable[j].VRAMTotalGB
		}
		return suitable[i].CreatedAt > suitable[j].CreatedAt
	})
	for _, n := range suitable {
		if replaceExisting {
			return n, nil
		}
		if err := s.checkNodePort(ctx, n.ID, mode, "", port); err != nil {
			if errors.Is(err, ErrConflict) {
				continue
			}
			return candidateNode{}, err
		}
		return n, nil
	}
	return candidateNode{}, fmt.Errorf("%w: 可用节点的端口 %d 均有活跃部署，请指定其他端口或勾选替换已有部署", ErrConflict, port)
}

func (s *Service) checkNodePort(ctx context.Context, nodeID, mode, excludeID string, port int) error {
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT params_json, gateway_protocol, access_url
		FROM recipe_deployments WHERE node_id = ? AND mode = ? AND id != ?
		AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, nodeID, mode, excludeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw, protocol string
		var access sql.NullString
		if err := rows.Scan(&raw, &protocol, &access); err != nil {
			return err
		}
		var params map[string]any
		_ = json.Unmarshal([]byte(raw), &params)
		fallback := defaultPortForProtocol(protocol)
		if u, err := url.Parse(access.String); err == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
			if n, err := strconv.Atoi(u.Port()); err == nil && n > 0 && n <= 65535 {
				fallback = n
			}
		}
		if extractPort(params, nil, fallback) == port {
			return fmt.Errorf("%w: 节点端口 %d 已有活跃部署，请使用其他端口或先停止原部署", ErrConflict, port)
		}
	}
	return rows.Err()
}

func checkNodeResourceGuard(node candidateNode, rec RecipeOut, params map[string]any, requiredVRAMGB float64, forceOverride bool) error {
	if usesQwen4NativeKV(rec, params) && (!supportsQwen4NativeKVRecipe(rec, params) || !supportsQwen4NativeKVGPU(node.GPUType)) {
		return fmt.Errorf("%w: NVFP4 缓存档仅支持 %s 的 vLLM 配方和 G4（RTX PRO 6000 Blackwell）显卡", ErrBadRequest, runtimes.Qwen4NativeKVModel)
	}
	if forceOverride {
		return nil
	}
	needVRAM := requiredVRAMGB
	if needVRAM <= 0 {
		needVRAM = rec.EstimatedVRAMGB
	}
	safeVRAM := node.VRAMTotalGB * VRAMHardLimitRatio
	occupied := maxFloat(0, node.OccupiedVRAMGB)
	availableVRAM := maxFloat(0, safeVRAM-occupied)
	if needVRAM > availableVRAM {
		if occupied > 0 {
			return fmt.Errorf("%w: 模型预计显存 %.2f GB 超过节点 %s 扣除同卡已占显存 %.1f GB 后的剩余安全显存 %.1f GB（总 %.1f GB × 92%%）",
				ErrVRAMBlocked, needVRAM, node.Name, occupied, availableVRAM, node.VRAMTotalGB)
		}
		return fmt.Errorf("%w: 模型预计显存 %.2f GB 超过节点 %s 安全上限 %.1f GB（总 %.1f GB × 92%%）",
			ErrVRAMBlocked, needVRAM, node.Name, safeVRAM, node.VRAMTotalGB)
	}
	diskCap := node.DiskTotalGB
	if diskCap <= 0 {
		diskCap = DiskLimitGB
	}
	if rec.EstimatedDiskGB > diskCap {
		return fmt.Errorf("%w: 模型预计磁盘 %.1f GB 超过节点 %s 容量上限 %.1f GB",
			ErrVRAMBlocked, rec.EstimatedDiskGB, node.Name, diskCap)
	}
	return nil
}
