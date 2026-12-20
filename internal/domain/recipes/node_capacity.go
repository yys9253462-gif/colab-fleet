package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// VRAMNodeCapacity 对应单卡在共存或替换部署后仍需保留的显存。
type VRAMNodeCapacity struct {
	NodeID                string  `json:"node_id"`
	TotalVRAMGB           float64 `json:"total_vram_gb"`
	OccupiedVRAMGB        float64 `json:"occupied_vram_gb"`
	ReplaceOccupiedVRAMGB float64 `json:"replace_occupied_vram_gb"`
	ActiveDeployments     int     `json:"active_deployments"`
	LockHolder            string  `json:"lock_holder"`
}

func (s *Service) withNodeCapacities(ctx context.Context, req VRAMMatrixRequest, resp VRAMMatrixResponse) (VRAMMatrixResponse, error) {
	if !req.IncludeNodeCapacity {
		return resp, nil
	}
	req.RecipeID = strings.TrimSpace(req.RecipeID)
	req.ReconfigureDeploymentID = strings.TrimSpace(req.ReconfigureDeploymentID)
	mode := s.currentMode(ctx)
	if req.ReconfigureDeploymentID != "" {
		var recipeID, depNodeID, depStatus string
		err := s.store.Reader().QueryRowContext(ctx, "SELECT recipe_id, node_id, status FROM recipe_deployments WHERE id = ? AND mode = ?", req.ReconfigureDeploymentID, mode).Scan(&recipeID, &depNodeID, &depStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return VRAMMatrixResponse{}, ErrNotFound
		}
		if err != nil {
			return VRAMMatrixResponse{}, err
		}
		if !core.IsActiveDeploymentStatus(depStatus) {
			return VRAMMatrixResponse{}, fmt.Errorf("%w: 重配目标部署当前为 %s 状态，已结束无法原地重配", ErrConflict, depStatus)
		}
		if req.RecipeID != "" && req.RecipeID != recipeID {
			return VRAMMatrixResponse{}, fmt.Errorf("%w: 重配部署与所选配方不匹配", ErrBadRequest)
		}
		var nodeStatus string
		nErr := s.store.Reader().QueryRowContext(ctx, "SELECT status FROM pool_nodes WHERE id = ? AND mode = ?", depNodeID, mode).Scan(&nodeStatus)
		if errors.Is(nErr, sql.ErrNoRows) {
			return VRAMMatrixResponse{}, fmt.Errorf("%w: 原目标算力节点 %s 已不存在", ErrNotFound, depNodeID)
		}
		if nErr != nil {
			return VRAMMatrixResponse{}, nErr
		}
		if nodeStatus != "running" && nodeStatus != "warm" {
			return VRAMMatrixResponse{}, fmt.Errorf("%w: 原目标算力节点 %s 当前为 %s 状态，已离线无法原地重配", ErrConflict, depNodeID, nodeStatus)
		}
	}
	nodes, err := s.capacityNodes(ctx, mode, "", req.ReconfigureDeploymentID)
	if err != nil {
		return VRAMMatrixResponse{}, err
	}
	for _, n := range nodes {
		resp.NodeCapacities = append(resp.NodeCapacities, VRAMNodeCapacity{
			NodeID: n.ID, TotalVRAMGB: n.VRAMTotalGB, OccupiedVRAMGB: n.OccupiedVRAMGB,
			ReplaceOccupiedVRAMGB: n.ReplaceOccupiedVRAMGB, ActiveDeployments: n.ActiveDepCount,
			LockHolder: n.LockHolder,
		})
	}
	return resp, nil
}

// capacityNodes 在同一份读快照上核算部署预留和节点遥测，供选卡、原地重配与网页预检共用。
func (s *Service) capacityNodes(ctx context.Context, mode, nodeID, excludeID string) ([]candidateNode, error) {
	return s.queryCapacityNodes(ctx, mode, nodeID, excludeID, false)
}

// queryCapacityNodes 的 excludeLocked 为 true 时（自动选卡）排除已被独占认领（lock_holder 非空）的节点。
func (s *Service) queryCapacityNodes(ctx context.Context, mode, nodeID, excludeID string, excludeLocked bool) ([]candidateNode, error) {
	query := `SELECT n.id, n.name, n.gpu_type, COALESCE(n.source_type, 'colab'), n.vram_total_gb, COALESCE(n.vram_used_gb,0),
	n.disk_total_gb, n.status, n.mode, n.created_at, TRIM(COALESCE(n.lock_holder,'')),
	COALESCE(d.id,''), COALESCE(d.params_json,'{}'), COALESCE(r.id,''), COALESCE(r.category,''),
	COALESCE(r.builtin,0), COALESCE(r.estimated_vram_gb,0), COALESCE(r.model_repo,''),
	COALESCE(r.params_b,0), COALESCE(r.default_quant,''), COALESCE(r.workflow_json,'{}'), COALESCE(r.extracted_params_json,'[]')
	FROM pool_nodes n
	LEFT JOIN recipe_deployments d ON d.node_id = n.id AND d.mode = n.mode AND d.status IN (` + core.ActiveDeploymentStatusSQLIn + `)
	LEFT JOIN recipes r ON r.id = d.recipe_id
	WHERE n.mode = ?`
	args := []any{mode}
	if nodeID != "" {
		query += " AND n.id = ?"
		args = append(args, nodeID)
	} else {
		query += " AND n.status IN ('running','warm')"
	}
	if excludeLocked {
		query += " AND TRIM(COALESCE(n.lock_holder,'')) = ''"
	}
	rows, err := s.store.Reader().QueryContext(ctx, query+" ORDER BY n.id, d.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []candidateNode
	var acc nodeCapAccum
	for rows.Next() {
		var n candidateNode
		var rec RecipeOut
		var depID, paramsJSON, workflowJSON, defaultsJSON string
		if err := rows.Scan(&n.ID, &n.Name, &n.GPUType, &n.SourceType, &n.VRAMTotalGB, &n.VRAMUsedGB,
			&n.DiskTotalGB, &n.Status, &n.Mode, &n.CreatedAt, &n.LockHolder, &depID, &paramsJSON, &rec.ID, &rec.Category,
			&rec.Builtin, &rec.EstimatedVRAMGB, &rec.ModelRepo, &rec.ParamsB, &rec.DefaultQuant, &workflowJSON, &defaultsJSON); err != nil {
			return nil, err
		}
		if len(nodes) == 0 || nodes[len(nodes)-1].ID != n.ID {
			if len(nodes) > 0 {
				finalizeNodeCapacity(&nodes[len(nodes)-1], acc)
			}
			nodes = append(nodes, n)
			acc = nodeCapAccum{}
		}
		current := &nodes[len(nodes)-1]
		if depID != "" {
			acc.totalActiveDeps++
			var params map[string]any
			if rec.ID != "" && json.Unmarshal([]byte(paramsJSON), &params) == nil && json.Unmarshal([]byte(workflowJSON), &rec.WorkflowJSON) == nil &&
				json.Unmarshal([]byte(defaultsJSON), &rec.ExtractedParams) == nil {
				gb := EstimateDynamicVRAMGB(rec, params)
				isPoolReserve := isPoolReservingEngine(rec)
				if isPoolReserve {
					acc.anyVLLM = true
				}
				acc.knownTotal += gb
				if depID == excludeID {
					acc.excludedFound = true
					acc.excludedKnown += gb
					acc.excludedIsVLLM = isPoolReserve
					if isPoolReserve {
						acc.excludedPoolCap += estimatePoolReserveCapGB(rec, params, gb, current.VRAMTotalGB)
					}
				} else {
					acc.remainingKnown += gb
					if isPoolReserve {
						acc.remainingHasVLLM = true
					}
				}
			} else {
				acc.anyUnknown = true
				if depID == excludeID {
					acc.excludedFound = true
					acc.excludedUnknown = true
				} else {
					acc.remainingHasUnknown = true
				}
			}
			if depID != excludeID {
				current.ActiveDepCount++
			}
		}
	}
	if len(nodes) > 0 {
		finalizeNodeCapacity(&nodes[len(nodes)-1], acc)
	}
	return nodes, rows.Err()
}

// isPoolReservingEngine 识别按整卡比例预留显存缓存池的引擎（vLLM 默认预留 ~90%、drama3_sglang_omni 预留 62%+20%=82%）。
// 这类引擎实测显存常高于静态 estimated_vram_gb，全量替换或唯一部署重配时不得将预留池差额误判为自有主机外部占用。
func isPoolReservingEngine(rec RecipeOut) bool {
	if ResolveAdapter(rec).EngineKind() == string(catalog.EngineVLLM) {
		return true
	}
	return isDrama3SM80Only(rec, nil)
}

// estimatePoolReserveCapGB 估算整卡预留池引擎（vLLM/Drama-3）单实例在显卡上的最大可回收预留上限（GB）。
func estimatePoolReserveCapGB(rec RecipeOut, params map[string]any, knownGB, totalVRAMGB float64) float64 {
	if totalVRAMGB <= 0 {
		return knownGB
	}
	if isDrama3SM80Only(rec, params) {
		return maxFloat(knownGB, totalVRAMGB*0.82)
	}
	util := 0.90
	if raw, ok := params["gpu_memory_utilization"]; ok {
		if f, okF := toFloat(raw); okF && f > 0.05 && f <= 0.99 {
			util = f
		}
	} else if rec.WorkflowJSON != nil {
		if raw, ok := rec.WorkflowJSON["gpu_memory_utilization"]; ok {
			if f, okF := toFloat(raw); okF && f > 0.05 && f <= 0.99 {
				util = f
			}
		}
	}
	return maxFloat(knownGB, totalVRAMGB*util)
}

type nodeCapAccum struct {
	totalActiveDeps     int
	knownTotal          float64
	remainingKnown      float64
	excludedKnown       float64
	excludedPoolCap     float64
	excludedFound       bool
	excludedIsVLLM      bool
	excludedUnknown     bool
	remainingHasVLLM    bool
	remainingHasUnknown bool
	anyVLLM             bool
	anyUnknown          bool
}

// finalizeNodeCapacity 汇总节点在共存、原地重配与全量替换三种场景下的不可回收显存占用：
//  1. 节点无活跃本站部署时，遥测显存均视为外部未归属占用，共存与替换模式一律保留；
//  2. 自有 SSH 主机上若所有活跃本站部署均为已知非 vLLM 引擎，实测显存超出本站理论总占用的部分视为非本站外部程序占用，
//     在替换部署或唯一部署原地重配时严格保留，严禁直接归零导致真机爆显存；
//  3. Colab 专享卡（或含 vLLM 默认 90% 预留缓存池/未知历史部署）在全量替换或唯一部署原地重配时完整回收本站显存；
//  4. 多模型共存或同卡保留其他部署时，严格依据剩余实测与动态预估显存把关，防止超配爆显存。
func finalizeNodeCapacity(node *candidateNode, acc nodeCapAccum) {
	measured := maxFloat(0, node.VRAMUsedGB)
	if acc.totalActiveDeps == 0 {
		node.OccupiedVRAMGB = measured
		node.ReplaceOccupiedVRAMGB = measured
		node.KnownActiveVRAMGB = 0
		node.HasUnknownActiveDep = false
		return
	}
	if acc.excludedFound {
		node.KnownActiveVRAMGB = acc.remainingKnown
		node.HasUnknownActiveDep = acc.remainingHasUnknown
	} else {
		node.KnownActiveVRAMGB = acc.knownTotal
		node.HasUnknownActiveDep = acc.anyUnknown
	}
	isSSH := strings.EqualFold(strings.TrimSpace(node.SourceType), "ssh")
	externalReserve := 0.0
	if isSSH && !acc.anyVLLM && !acc.anyUnknown {
		externalReserve = roundTo(maxFloat(0, measured-acc.knownTotal), 2)
	}
	// 全量替换会清理节点上全部活跃本站部署；自有主机保留非本站外部程序显存占用。
	node.ReplaceOccupiedVRAMGB = externalReserve

	// 原地重配该节点上唯一的活跃部署：自有主机保留非本站外部显存占用，Colab 云卡或 vLLM 整卡缓存池可完整回收。
	if acc.excludedFound && node.ActiveDepCount == 0 {
		node.OccupiedVRAMGB = externalReserve
		return
	}

	// 不替换模式（多模型共存）：保留全部活跃部署占用，并与显卡实时遥测取较大值严格预检。
	if !acc.excludedFound {
		if acc.anyUnknown {
			// 存在缺失配方或参数损坏的历史部署无法估算，禁止自动与其混部。
			node.OccupiedVRAMGB = maxFloat(measured, acc.knownTotal+node.VRAMTotalGB)
			return
		}
		node.OccupiedVRAMGB = maxFloat(acc.knownTotal, measured)
		return
	}

	// 同卡多部署共存下的原地重配（仍保留 node.ActiveDepCount 个其他活跃部署继续运行）。
	if acc.remainingHasUnknown {
		node.OccupiedVRAMGB = maxFloat(measured, acc.remainingKnown+node.VRAMTotalGB)
		return
	}
	if (acc.excludedIsVLLM || acc.excludedUnknown) && !acc.remainingHasVLLM {
		// 被重配部署为高吞吐引擎或损坏旧部署且其余部署非高吞吐引擎，重启后释放预留池；
		// 自有 SSH 主机上仍需保守核算超出被重配实例预留上限的非本站外部进程显存占用，防止真机爆显存。
		base := maxFloat(0, acc.remainingKnown)
		if isSSH {
			releaseCap := acc.excludedPoolCap
			if acc.excludedUnknown || releaseCap <= 0 {
				releaseCap = maxFloat(acc.excludedKnown, node.VRAMTotalGB*0.90)
			}
			sshExternal := maxFloat(0, measured-base-releaseCap)
			node.OccupiedVRAMGB = roundTo(base+sshExternal, 2)
			return
		}
		node.OccupiedVRAMGB = base
		return
	}
	node.OccupiedVRAMGB = maxFloat(acc.remainingKnown, maxFloat(0, measured-acc.excludedKnown))
}

// NodeOccupiedVRAM 返回当前模式下节点在多模型共存口径下不可再分配的显存（GB）：
// 取实测已用与全部活跃部署动态预估之和的较大值，含无法估算的未知部署时视为整卡占满。
// nodeID 为空时返回全部在线节点。
func (s *Service) NodeOccupiedVRAM(ctx context.Context, nodeID string) (map[string]float64, error) {
	nodes, err := s.capacityNodes(ctx, s.currentMode(ctx), strings.TrimSpace(nodeID), "")
	if err != nil {
		return nil, err
	}
	out := make(map[string]float64, len(nodes))
	for _, n := range nodes {
		out[n.ID] = n.OccupiedVRAMGB
	}
	return out, nil
}

func (s *Service) loadNodeForReconfigureGuard(ctx context.Context, nodeID, mode, excludeID string) (candidateNode, error) {
	nodes, err := s.capacityNodes(ctx, mode, nodeID, excludeID)
	if err != nil {
		return candidateNode{}, err
	}
	if len(nodes) == 0 {
		return candidateNode{}, fmt.Errorf("%w: 原目标算力节点 %s 已不存在", ErrNotFound, nodeID)
	}
	node := nodes[0]
	if node.Status != "running" && node.Status != "warm" {
		return candidateNode{}, fmt.Errorf("%w: 原目标算力节点 %s 当前为 %s 状态，已离线无法原地重配", ErrConflict, node.Name, node.Status)
	}
	return node, nil
}
