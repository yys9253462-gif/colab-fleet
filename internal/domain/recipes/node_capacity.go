package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// VRAMNodeCapacity 对应单卡在共存或替换部署后仍需保留的显存。
type VRAMNodeCapacity struct {
	NodeID                string  `json:"node_id"`
	TotalVRAMGB           float64 `json:"total_vram_gb"`
	OccupiedVRAMGB        float64 `json:"occupied_vram_gb"`
	ReplaceOccupiedVRAMGB float64 `json:"replace_occupied_vram_gb"`
	ActiveDeployments     int     `json:"active_deployments"`
}

func (s *Service) withNodeCapacities(ctx context.Context, req VRAMMatrixRequest, resp VRAMMatrixResponse) (VRAMMatrixResponse, error) {
	if !req.IncludeNodeCapacity {
		return resp, nil
	}
	mode := s.currentMode(ctx)
	if req.ReconfigureDeploymentID != "" {
		var recipeID string
		err := s.store.Reader().QueryRowContext(ctx, "SELECT recipe_id FROM recipe_deployments WHERE id = ? AND mode = ?", req.ReconfigureDeploymentID, mode).Scan(&recipeID)
		if errors.Is(err, sql.ErrNoRows) {
			return VRAMMatrixResponse{}, ErrNotFound
		}
		if err != nil {
			return VRAMMatrixResponse{}, err
		}
		if req.RecipeID != recipeID {
			return VRAMMatrixResponse{}, fmt.Errorf("%w: 重配部署与所选配方不匹配", ErrBadRequest)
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
		})
	}
	return resp, nil
}

// capacityNodes 在同一份读快照上核算部署预留和节点遥测，供选卡、原地重配与网页预检共用。
func (s *Service) capacityNodes(ctx context.Context, mode, nodeID, excludeID string) ([]candidateNode, error) {
	query := `SELECT n.id, n.name, n.gpu_type, n.vram_total_gb, COALESCE(n.vram_used_gb,0),
	n.disk_total_gb, n.status, n.mode, n.created_at,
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
	rows, err := s.store.Reader().QueryContext(ctx, query+" ORDER BY n.id, d.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var nodes []candidateNode
	var total, reclaimable, excluded float64
	for rows.Next() {
		var n candidateNode
		var rec RecipeOut
		var depID, paramsJSON, workflowJSON, defaultsJSON string
		if err := rows.Scan(&n.ID, &n.Name, &n.GPUType, &n.VRAMTotalGB, &n.VRAMUsedGB,
			&n.DiskTotalGB, &n.Status, &n.Mode, &n.CreatedAt, &depID, &paramsJSON, &rec.ID, &rec.Category,
			&rec.Builtin, &rec.EstimatedVRAMGB, &rec.ModelRepo, &rec.ParamsB, &rec.DefaultQuant, &workflowJSON, &defaultsJSON); err != nil {
			return nil, err
		}
		if len(nodes) == 0 || nodes[len(nodes)-1].ID != n.ID {
			nodes = append(nodes, n)
			total, reclaimable, excluded = 0, 0, 0
		}
		current := &nodes[len(nodes)-1]
		if depID != "" {
			var params map[string]any
			if rec.ID != "" && json.Unmarshal([]byte(paramsJSON), &params) == nil && json.Unmarshal([]byte(workflowJSON), &rec.WorkflowJSON) == nil &&
				json.Unmarshal([]byte(defaultsJSON), &rec.ExtractedParams) == nil {
				gb := EstimateDynamicVRAMGB(rec, params)
				total += gb
				reclaimable += gb
				if depID == excludeID {
					excluded += gb
				}
			} else if depID != excludeID {
				// 缺失配方或损坏的历史参数无法估算，禁止自动与它混部。
				total += n.VRAMTotalGB
			}
			if depID != excludeID {
				current.ActiveDepCount++
			}
		}
		current.OccupiedVRAMGB = max(0, max(total, n.VRAMUsedGB)-excluded)
		current.ReplaceOccupiedVRAMGB = max(0, n.VRAMUsedGB-reclaimable)
	}
	return nodes, rows.Err()
}

func (s *Service) loadNodeForReconfigureGuard(ctx context.Context, nodeID, mode, excludeID string) (candidateNode, error) {
	nodes, err := s.capacityNodes(ctx, mode, nodeID, excludeID)
	if err != nil {
		return candidateNode{}, err
	}
	if len(nodes) == 0 {
		return candidateNode{}, fmt.Errorf("%w: 原目标算力节点 %s 已不存在", ErrNotFound, nodeID)
	}
	return nodes[0], nil
}
