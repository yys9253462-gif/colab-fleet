package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type candidateNode struct {
	ID                    string
	Name                  string
	GPUType               string
	SourceType            string
	VRAMTotalGB           float64
	VRAMUsedGB            float64
	VRAMObserved          bool
	RAMTotalGB            float64
	RAMAvailGB            float64
	RAMObserved           bool
	DiskTotalGB           float64
	DiskUsedGB            float64
	Status                string
	Mode                  string
	CreatedAt             string
	LockHolder            string // 独占认领持有人，空串表示未被认领
	ActiveDepCount        int
	OccupiedVRAMGB        float64
	ReplaceOccupiedVRAMGB float64
	KnownActiveVRAMGB     float64
	HasUnknownActiveDep   bool
	HasActiveASR          bool
	HasActiveTTS          bool
	HasActiveStrata       bool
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

// effectiveNodeDiskLimitGB 统一云卡与自有 SSH 主机的磁盘安全上限（GB）：
// 1）自有 SSH 主机：按 max(0, (disk_total_gb - disk_used_gb) - 10.0) 预留系统缓冲，杜绝写满系统盘；
// 2）协作云卡：未报盘容量按 DiskLimitGB (195 GB)，实报 <=195 GB 按实报，实报 >195 GB 按 max(195, total-10) 留缓冲。
func effectiveNodeDiskLimitGB(node candidateNode) float64 {
	if strings.EqualFold(strings.TrimSpace(node.SourceType), "ssh") {
		total := node.DiskTotalGB
		if total <= 0 {
			total = DiskLimitGB
		}
		used := maxFloat(0, node.DiskUsedGB)
		return maxFloat(0, (total-used)-SSHDiskSafetyBufferGB)
	}
	if node.DiskTotalGB <= 0 {
		return DiskLimitGB
	}
	if node.DiskTotalGB > DiskLimitGB {
		return maxFloat(DiskLimitGB, node.DiskTotalGB-SSHDiskSafetyBufferGB)
	}
	return node.DiskTotalGB
}

// evaluateCandidateForDeploy 在不污染原始参数的前提下，按与原地重配完全一致的顺序执行候选卡评估：
// 先做统一显卡架构兼容性检查，再按目标节点物理显存核算动态显存并校验 92%/90% 显存与统一磁盘安全红线。
func evaluateCandidateForDeploy(node candidateNode, rec RecipeOut, baseParams map[string]any, forceOverride, replaceExisting bool, explicitRequiredVRAMGB float64) (nodeSelectionPlan, error) {
	trialParams := cloneParamsMap(baseParams)
	precisionNote, err := adaptGPUArchitecture(node.GPUType, rec, trialParams, forceOverride)
	if err != nil {
		return nodeSelectionPlan{}, err
	}
	usableVRAM := EffectiveNodeUsableVRAMGB(node.GPUType, node.SourceType, node.VRAMTotalGB)
	requiredVRAMGB := explicitRequiredVRAMGB
	if requiredVRAMGB <= 0 || precisionNote != "" {
		requiredVRAMGB = EstimateDynamicVRAMGBForTarget(rec, trialParams, usableVRAM)
	}
	evalNode := node
	if replaceExisting {
		// 替换模式下将清掉该节点全部活跃旧部署，核算时采用替换后保留占用，解除旧部署计数与 Strata 独占标记并放行同端口替换
		evalNode.OccupiedVRAMGB = node.ReplaceOccupiedVRAMGB
		evalNode.ActiveDepCount = 0
		evalNode.HasActiveStrata = false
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

// selectTargetNode 按「空闲卡绝对优先 → 架构兼容 → 扣除已占显存后真机显存安全够用 → 最小够用显存 → 最新上线卡」精准选卡。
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

	// 若用户显式指定节点，直接校验训练占用、架构兼容、显存与磁盘阈值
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

	// 自动选卡：先过滤正在训练的卡与架构不兼容卡（如跳过 T4/V100 改选 L4/A100/G4），再按显存与磁盘安全校验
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

	// 铁律排序：空闲卡绝对优先（active_dep_count ASC）→ 最小够用显存（VRAMTotalGB ASC）→ Strata 同显存高内存优先（RAMAvailGB DESC）→ 最新上线卡（CreatedAt DESC）
	isStrata := isStrataRecipe(rec)
	sort.SliceStable(suitable, func(i, j int) bool {
		if suitable[i].node.ActiveDepCount != suitable[j].node.ActiveDepCount {
			return suitable[i].node.ActiveDepCount < suitable[j].node.ActiveDepCount
		}
		if suitable[i].node.VRAMTotalGB != suitable[j].node.VRAMTotalGB {
			return suitable[i].node.VRAMTotalGB < suitable[j].node.VRAMTotalGB
		}
		if isStrata {
			ramI := effectiveNodeAvailRAMGB(suitable[i].node)
			ramJ := effectiveNodeAvailRAMGB(suitable[j].node)
			if ramI != ramJ {
				return ramI > ramJ
			}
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

// vllmTightAutoMemUtil 为空卡处于 90%~92% 紧凑可用区间（或强覆超 90%）时，
// 为旧版静态显存池 vLLM 提供的自动提池兜底比例；新版动态可扩展缓存引擎将在启动器侧跳过该人工封顶以满额保留空闲显存。
const vllmTightAutoMemUtil = 0.95

// vllmAutoTightMemUtilRenderKey 为部署/重配渲染脚本时的内部内存态透传键，严禁写入数据库 params_json。
const vllmAutoTightMemUtilRenderKey = "__nexus_auto_vllm_mem_util"

// parseAutoTightVLLMMemUtil 读取仅存在于渲染参数副本中的平台自动提池兜底比例（与用户输入严格隔离）。
func parseAutoTightVLLMMemUtil(params map[string]any) (float64, bool) {
	if params == nil {
		return 0, false
	}
	raw, ok := params[vllmAutoTightMemUtilRenderKey]
	if !ok || raw == nil {
		return 0, false
	}
	if f, okF := toFloat(raw); okF && !isNonFiniteFloat(f) && f > 0.05 && f <= 0.99 {
		return roundTo(f, 4), true
	}
	return 0, false
}

// withAutoTightVLLMMemUtil 在目标为空卡、用户/配方未显式设置 gpu_memory_utilization 且模型需求超过 90% 默认池时，
// 返回带有内部自动提池兜底标记（vllmAutoTightMemUtilRenderKey=0.95）的渲染参数副本，绝不写入 gpu_memory_utilization 冒充用户输入。
// 未勾选强制覆盖时仅对 90%~92% 紧凑区生效；勾选强制覆盖（forceOverride=true）时将自动提池上界放宽至超 92%（兜底 0.95），
// 远端启动器会自动识别引擎版本：动态可扩展缓存引擎跳过 0.95 封顶满额吃空闲显存，旧版静态池引擎下发 0.95 防冷启爆池。
func withAutoTightVLLMMemUtil(usableVRAM, occupied, needVRAM float64, rec RecipeOut, params map[string]any, forceOverride ...bool) (map[string]any, bool) {
	if usableVRAM <= 0 || ResolveAdapter(rec).EngineKind() != string(catalog.EngineVLLM) || occupied > 0 {
		return params, false
	}
	if _, explicit := parseExplicitVLLMMemUtil(params, rec.WorkflowJSON); explicit {
		return params, false
	}
	if needVRAM <= usableVRAM*VLLMDefaultMemUtil {
		return params, false
	}
	isForce := len(forceOverride) > 0 && forceOverride[0]
	if !isForce && needVRAM > usableVRAM*VRAMHardLimitRatio {
		return params, false
	}
	cloned := make(map[string]any, len(params)+1)
	for k, v := range params {
		cloned[k] = v
	}
	cloned[vllmAutoTightMemUtilRenderKey] = vllmTightAutoMemUtil
	return cloned, true
}

// withAutoStrataLowRAM 在 Strata 配方采用 low_ram_mode=auto 且目标节点可用系统内存不足常规常驻模式但满足低内存下限时，
// 自动将 low_ram_mode 收敛为 "on" 并返回新的参数副本与中文日志，确保渲染脚本与落库 params_json 账实一致。
func withAutoStrataLowRAM(node candidateNode, rec RecipeOut, params map[string]any) (map[string]any, bool, string) {
	if !isStrataRecipe(rec) {
		return params, false, ""
	}
	curMode := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "low_ram_mode", "auto")))
	if curMode != "" && curMode != "auto" {
		return params, false, ""
	}
	availRAM := effectiveNodeAvailRAMGB(node)
	eval := resolveStrataRAMRequirement(rec, params, availRAM)
	if !eval.AutoSwitched {
		return params, false, ""
	}
	cloned := cloneParamsMap(params)
	cloned["low_ram_mode"] = "on"
	note := fmt.Sprintf("[内存调优] 目标节点 %s 安全可用内存 %.1f GiB 不足常规模式 %.1f GiB（满足低内存下限 %.1f GiB），已自动将 low_ram_mode 收敛为 on 并同步落库",
		node.Name, eval.SafeAvailRAM, eval.MinRAMGB, eval.LowRAMMinGB)
	return cloned, true, note
}

func checkNodeResourceGuard(node candidateNode, rec RecipeOut, params map[string]any, requiredVRAMGB float64, forceOverride bool) error {
	// 1. 硬件架构不兼容门禁：严禁任何路径通过 force_override 绕过，确保前后端与远端启动器规则完全一致。
	if _, err := adaptGPUArchitecture(node.GPUType, rec, params, forceOverride); err != nil {
		return err
	}

	engine := ResolveAdapter(rec).EngineKind()
	occupied := maxFloat(0, node.OccupiedVRAMGB)

	// 1.5 双向整卡独占禁混部守卫（Strata 严禁与任何活跃部署同卡混部；替换旧部署请勾选 replace_existing）：
	// 无论部署 Strata 到已有活跃部署的卡，还是向已跑 Strata 的卡混部其他任意模型，均立即拦截并引导替换旧部署或换空闲卡。
	if engine == string(catalog.EngineStrata) {
		if node.ActiveDepCount > 0 {
			return fmt.Errorf("%w: Strata 稀疏专家引擎需要整卡独占显存与主机内存，禁止与节点 %s 上已有 %d 个活跃部署混部，请勾选「替换已有部署」或更换空闲显卡",
				ErrConflict, node.Name, node.ActiveDepCount)
		}
		if occupied > 0 && !forceOverride {
			return fmt.Errorf("%w: Strata 稀疏专家引擎需要整卡独占，检测到节点 %s 存在 %.2f GB 外部占卡显存，请释放占卡进程或更换空闲显卡",
				ErrConflict, node.Name, occupied)
		}
	} else if node.HasActiveStrata {
		return fmt.Errorf("%w: 节点 %s 当前正运行整卡独占的 Strata 模型，禁止向该卡混部其他模型，请勾选「替换已有部署」或更换空闲显卡",
			ErrConflict, node.Name)
	}

	if forceOverride {
		return nil
	}

	usableVRAM := EffectiveNodeUsableVRAMGB(node.GPUType, node.SourceType, node.VRAMTotalGB)
	needVRAM := requiredVRAMGB
	if needVRAM <= 0 {
		needVRAM = EstimateDynamicVRAMGBForTarget(rec, params, usableVRAM)
	}

	// 2. 整卡预留池引擎（vLLM / Drama-3 82%）专属物理池门禁：
	// 空卡且未显式压低 gpu_memory_utilization 时与前端 92% 安全红线保持完全一致（90%~92% 紧凑区放行并由部署链路自动下发 0.95 显存池），
	// 彻底消除“顶部显存条判紧凑可用 → 点下确认后被 90% 二次拦回逼勾强制覆盖”的割裂体验；
	// 显式指定 gpu_memory_utilization 或同卡混部（occupied > 0）仍严格按池上限防爆。
	if engine == string(catalog.EngineVLLM) {
		explicitUtil, hasExplicit := parseExplicitVLLMMemUtil(params, rec.WorkflowJSON)
		util := VLLMDefaultMemUtil
		if hasExplicit {
			util = explicitUtil
		}
		poolBudget := usableVRAM * util
		freePhysical := maxFloat(0, usableVRAM-occupied)
		if occupied == 0 && !hasExplicit {
			safeVRAM := usableVRAM * VRAMHardLimitRatio
			if needVRAM > safeVRAM {
				return fmt.Errorf("%w: 模型预计显存 %.2f GB 超过节点 %s 安全上限 %.2f GB（真机可用 %.2f GB × 92%%）",
					ErrVRAMBlocked, needVRAM, node.Name, safeVRAM, usableVRAM)
			}
		} else {
			if needVRAM > poolBudget {
				return fmt.Errorf("%w: 模型预计显存 %.2f GB 超过节点 %s 的 vLLM 显存池上限 %.2f GB（真机可用 %.2f GB × %.0f%%）",
					ErrVRAMBlocked, needVRAM, node.Name, poolBudget, usableVRAM, util*100.0)
			}
			if occupied > 0 && freePhysical < poolBudget {
				return fmt.Errorf("%w: vLLM 引擎启动需独占 %.2f GB 显存池（真机 %.2f GB × %.0f%%），但节点 %s 扣除同卡已占 %.2f GB 后仅剩 %.2f GB（请勾选替换已有部署或调低 gpu_memory_utilization）",
					ErrVRAMBlocked, poolBudget, usableVRAM, util*100.0, node.Name, occupied, freePhysical)
			}
		}
	} else if isDrama3SM80Only(rec, params) {
		poolBudget := usableVRAM * Drama3PoolFraction
		safeVRAM := usableVRAM * VRAMHardLimitRatio
		freePhysical := maxFloat(0, usableVRAM-occupied)
		if needVRAM > maxFloat(0, safeVRAM-occupied) || (occupied > 0 && freePhysical < poolBudget) {
			return fmt.Errorf("%w: Fish Audio Drama 3 需预占整卡 82%% 显存池（%.2f GB，总需求 %.2f GB），节点 %s 扣除已占 %.2f GB 后余量不足（真机可用 %.2f GB）",
				ErrVRAMBlocked, poolBudget, needVRAM, node.Name, occupied, usableVRAM)
		}
	} else {
		safeVRAM := usableVRAM * VRAMHardLimitRatio
		availableVRAM := maxFloat(0, safeVRAM-occupied)
		if needVRAM > availableVRAM {
			if occupied > 0 {
				return fmt.Errorf("%w: 模型预计显存 %.2f GB 超过节点 %s 扣除同卡已占显存 %.2f GB 后的剩余安全显存 %.2f GB（真机 %.2f GB × 92%%）",
					ErrVRAMBlocked, needVRAM, node.Name, occupied, availableVRAM, usableVRAM)
			}
			return fmt.Errorf("%w: 模型预计显存 %.2f GB 超过节点 %s 安全上限 %.2f GB（真机 %.2f GB × 92%%）",
				ErrVRAMBlocked, needVRAM, node.Name, safeVRAM, usableVRAM)
		}
	}

	// 2.5 Strata 系统内存三联硬拦截（实测 RAMAvailGB 留 10% 余量，未观测云卡回退 UsableRAMForGPU * 0.90）：
	if engine == string(catalog.EngineStrata) {
		ramEval := resolveStrataRAMRequirement(rec, params, effectiveNodeAvailRAMGB(node))
		if ramEval.Blocked {
			return fmt.Errorf("%w: 节点 %s %s", ErrVRAMBlocked, node.Name, ramEval.Reason)
		}
	}

	// 3. 云卡与自有主机统一磁盘安全上限校验（Strata 额外扣除云卡系统盘基础占位防 195 GB 红线击穿）。
	diskCap := effectiveNodeDiskLimitForRecipe(node, &rec)
	needDisk := estimateRequiredDiskGB(rec, params)
	if needDisk > diskCap {
		return fmt.Errorf("%w: 模型预计磁盘 %.1f GB 超过节点 %s 可用磁盘安全上限 %.1f GB",
			ErrVRAMBlocked, needDisk, node.Name, diskCap)
	}
	return nil
}
