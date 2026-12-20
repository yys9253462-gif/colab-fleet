package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

type candidateNode struct {
	ID                    string
	Name                  string
	GPUType               string
	SourceType            string
	VRAMTotalGB           float64
	VRAMUsedGB            float64
	DiskTotalGB           float64
	Status                string
	Mode                  string
	CreatedAt             string
	LockHolder            string // 独占认领持有人，空串表示未被认领
	ActiveDepCount        int
	OccupiedVRAMGB        float64
	ReplaceOccupiedVRAMGB float64
	KnownActiveVRAMGB     float64
	HasUnknownActiveDep   bool
}

type nodeSelectionPlan struct {
	node           candidateNode
	params         map[string]any
	precisionNote  string
	requiredVRAMGB float64
}

func cloneParamsMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// evaluateCandidateForDeploy 在不污染原始参数的前提下，按与原地重配完全一致的顺序执行候选卡评估：
// 先做 T4 硬件架构兼容性检查与动态量化自动降级试算，再核算动态显存并校验 92% 显存与磁盘安全红线。
func evaluateCandidateForDeploy(node candidateNode, rec RecipeOut, baseParams map[string]any, forceOverride, replaceExisting bool, explicitRequiredVRAMGB float64) (nodeSelectionPlan, error) {
	trialParams := cloneParamsMap(baseParams)
	precisionNote, err := adaptT4Precision(node.GPUType, rec, trialParams, forceOverride)
	if err != nil {
		return nodeSelectionPlan{}, err
	}
	requiredVRAMGB := explicitRequiredVRAMGB
	if requiredVRAMGB <= 0 || precisionNote != "" {
		requiredVRAMGB = EstimateDynamicVRAMGB(rec, trialParams)
	}
	evalNode := node
	if replaceExisting {
		// 替换模式下将清掉该节点全部活跃旧部署，核算时采用替换后保留占用，且放行同端口替换
		evalNode.OccupiedVRAMGB = node.ReplaceOccupiedVRAMGB
	}
	if err := checkNodeResourceGuard(evalNode, rec, trialParams, requiredVRAMGB, forceOverride); err != nil {
		return nodeSelectionPlan{}, err
	}
	return nodeSelectionPlan{
		node:           node,
		params:         trialParams,
		precisionNote:  precisionNote,
		requiredVRAMGB: requiredVRAMGB,
	}, nil
}

// selectTargetNode 按「空闲卡绝对优先 → 架构兼容与降级试算 → 扣除已占显存后 92% 显存安全够用 → 最小够用显存 → 最新上线卡」精准选卡。
func (s *Service) selectTargetNode(ctx context.Context, rec RecipeOut, params map[string]any, requestedNodeID *string, mode string, forceOverride, replaceExisting bool, requiredVRAMGB float64, port int) (candidateNode, error) {
	plan, err := s.selectTargetNodePlan(ctx, rec, params, requestedNodeID, mode, forceOverride, replaceExisting, requiredVRAMGB, port, nil)
	if err != nil {
		return candidateNode{}, err
	}
	return plan.node, nil
}

func (s *Service) selectTargetNodePlan(ctx context.Context, rec RecipeOut, params map[string]any, requestedNodeID *string, mode string, forceOverride, replaceExisting bool, explicitRequiredVRAMGB float64, port int, skipped map[string]bool) (nodeSelectionPlan, error) {
	// 显式指定节点保留管理员例外；自动选卡只在未被独占认领的节点里挑。
	autoPick := requestedNodeID == nil || strings.TrimSpace(*requestedNodeID) == ""
	nodes, err := s.queryCapacityNodes(ctx, mode, "", "", autoPick)
	if err != nil {
		return nodeSelectionPlan{}, fmt.Errorf("查询可用算力节点失败: %w", err)
	}
	if len(nodes) == 0 {
		return nodeSelectionPlan{}, ErrNoAvailableNode
	}

	// 若用户显式指定节点，直接校验训练占用、架构兼容/降级、显存与磁盘阈值
	if requestedNodeID != nil && strings.TrimSpace(*requestedNodeID) != "" {
		wantID := strings.TrimSpace(*requestedNodeID)
		for _, n := range nodes {
			if n.ID == wantID {
				if s.hasActiveTraining != nil {
					busy, tErr := s.hasActiveTraining(ctx, n.ID)
					if tErr != nil {
						return nodeSelectionPlan{}, fmt.Errorf("检查目标节点活跃训练状态失败: %w", tErr)
					}
					if busy {
						return nodeSelectionPlan{}, fmt.Errorf("%w: 目标节点 %s 当前正在执行模型训练任务，已拦截部署以避免显存争抢（请等待训练结束）", ErrConflict, n.Name)
					}
				}
				plan, evalErr := evaluateCandidateForDeploy(n, rec, params, forceOverride, replaceExisting, explicitRequiredVRAMGB)
				if evalErr != nil {
					return nodeSelectionPlan{}, evalErr
				}
				if replaceExisting {
					return plan, nil
				}
				if err := s.checkNodePort(ctx, n.ID, mode, "", port); err != nil {
					return nodeSelectionPlan{}, err
				}
				return plan, nil
			}
		}
		return nodeSelectionPlan{}, fmt.Errorf("%w: 指定算力节点 %s 不在线或不属于当前模式", ErrNotFound, wantID)
	}

	// 自动选卡：先过滤正在训练的卡与架构不兼容卡（如跳过 T4 改选 L4/A100/G4），并对 T4 动态量化先试算降级再检显存
	suitable := make([]nodeSelectionPlan, 0, len(nodes))
	var firstArchErr error
	var hasResourceErr bool
	skippedTraining := 0
	for _, n := range nodes {
		if skipped[n.ID] {
			continue
		}
		if s.hasActiveTraining != nil {
			busy, tErr := s.hasActiveTraining(ctx, n.ID)
			if tErr != nil {
				return nodeSelectionPlan{}, fmt.Errorf("检查候选节点活跃训练状态失败: %w", tErr)
			}
			if busy {
				// 核实该训练卡是否架构与显存兼容：剔除训练进程产生的临时实测显存占用，仅保留非训练的共存推理部署占用，
				// 避免真机训练推高 vram_used_gb 时把 409 训练冲突误判为 400 显存不足，也避免被池中其他不兼容卡的 400 错误覆盖。
				trainEval := n
				trainEval.VRAMUsedGB = 0
				if n.ActiveDepCount == 0 {
					trainEval.OccupiedVRAMGB = 0
					trainEval.ReplaceOccupiedVRAMGB = 0
				} else {
					trainEval.ReplaceOccupiedVRAMGB = 0
					if n.HasUnknownActiveDep {
						trainEval.OccupiedVRAMGB = n.KnownActiveVRAMGB + n.VRAMTotalGB
					} else {
						trainEval.OccupiedVRAMGB = n.KnownActiveVRAMGB
					}
				}
				if _, evalErr := evaluateCandidateForDeploy(trainEval, rec, params, forceOverride, replaceExisting, explicitRequiredVRAMGB); evalErr == nil {
					skippedTraining++
				} else if errors.Is(evalErr, ErrBadRequest) {
					if firstArchErr == nil {
						firstArchErr = evalErr
					}
				} else {
					hasResourceErr = true
				}
				continue
			}
		}
		plan, evalErr := evaluateCandidateForDeploy(n, rec, params, forceOverride, replaceExisting, explicitRequiredVRAMGB)
		if evalErr == nil {
			suitable = append(suitable, plan)
			continue
		}
		if errors.Is(evalErr, ErrBadRequest) {
			if firstArchErr == nil {
				firstArchErr = evalErr
			}
		} else {
			hasResourceErr = true
		}
	}
	if len(suitable) == 0 {
		if skippedTraining > 0 {
			return nodeSelectionPlan{}, fmt.Errorf("%w: 当前兼容显卡均存在进行中的训练任务，暂无法自动分配部署（请等待训练完成）", ErrConflict)
		}
		if firstArchErr != nil && !hasResourceErr {
			return nodeSelectionPlan{}, firstArchErr
		}
		displayVRAM := explicitRequiredVRAMGB
		if displayVRAM <= 0 {
			displayVRAM = EstimateDynamicVRAMGB(rec, params)
		}
		displayDisk := estimateRequiredDiskGB(rec, params)
		return nodeSelectionPlan{}, fmt.Errorf("%w: 当前在线显卡显存或磁盘均不足以安全运行「%s」（动态预计显存 %.2f GB、磁盘 %.1f GB）",
			ErrVRAMBlocked, rec.Name, displayVRAM, displayDisk)
	}

	// 铁律排序：空闲卡绝对优先（active_dep_count ASC）→ 最小够用显存（VRAMTotalGB ASC）→ 最新上线卡（CreatedAt DESC）
	sort.SliceStable(suitable, func(i, j int) bool {
		if suitable[i].node.ActiveDepCount != suitable[j].node.ActiveDepCount {
			return suitable[i].node.ActiveDepCount < suitable[j].node.ActiveDepCount
		}
		if suitable[i].node.VRAMTotalGB != suitable[j].node.VRAMTotalGB {
			return suitable[i].node.VRAMTotalGB < suitable[j].node.VRAMTotalGB
		}
		return suitable[i].node.CreatedAt > suitable[j].node.CreatedAt
	})
	for _, plan := range suitable {
		if replaceExisting {
			return plan, nil
		}
		if err := s.checkNodePort(ctx, plan.node.ID, mode, "", port); err != nil {
			if errors.Is(err, ErrConflict) {
				continue
			}
			return nodeSelectionPlan{}, err
		}
		return plan, nil
	}
	return nodeSelectionPlan{}, fmt.Errorf("%w: 可用节点的端口 %d 均有活跃部署，请指定其他端口或勾选替换已有部署", ErrConflict, port)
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
		if resolveDeploymentPort(params, nil, access.String, protocol) == port {
			return fmt.Errorf("%w: 节点端口 %d 已有活跃部署，请使用其他端口或先停止原部署", ErrConflict, port)
		}
	}
	return rows.Err()
}

func checkNodeResourceGuard(node candidateNode, rec RecipeOut, params map[string]any, requiredVRAMGB float64, forceOverride bool) error {
	if usesQwen4NativeKV(rec, params) {
		if !strings.EqualFold(memoryProfileRepo(rec, params), runtimes.Qwen4NativeKVModel) || !supportsQwen4NativeKVGPU(node.GPUType) {
			return fmt.Errorf("%w: NVFP4 缓存档仅支持 %s 的 vLLM 配方和 G4（RTX PRO 6000 Blackwell）显卡", ErrBadRequest, runtimes.Qwen4NativeKVModel)
		}
	}
	if isDrama3SM80Only(rec, params) && isBelowSM80GPU(node.GPUType) {
		return fmt.Errorf("%w: 显卡架构不兼容拦截：目标显卡为 %s（算力 < 8.0），硬件不支持 Fish Audio Drama 3 INT4（GPTQ-Marlin 需 Compute Capability >= 8.0），请更换算力 >= 8.0 且显存充足的显卡（如 A100-80GB / G4-Blackwell-96GB）", ErrBadRequest, node.GPUType)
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
	needDisk := estimateRequiredDiskGB(rec, params)
	if needDisk > diskCap {
		return fmt.Errorf("%w: 模型预计磁盘 %.1f GB 超过节点 %s 容量上限 %.1f GB",
			ErrVRAMBlocked, needDisk, node.Name, diskCap)
	}
	return nil
}
