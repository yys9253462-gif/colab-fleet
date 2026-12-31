package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// VRAMNodeCapacity 对应单卡在共存或替换部署后仍需保留的显存及后端唯一权威准入裁决字段。
type VRAMNodeCapacity struct {
	NodeID                   string  `json:"node_id"`
	TotalVRAMGB              float64 `json:"total_vram_gb"`
	EffectiveVRAMGB          float64 `json:"effective_vram_gb"`
	NominalVRAMGB            float64 `json:"nominal_vram_gb,omitempty"`
	VRAMMeasured             bool    `json:"vram_measured"`
	OccupiedVRAMGB           float64 `json:"occupied_vram_gb"`
	ReplaceOccupiedVRAMGB    float64 `json:"replace_occupied_vram_gb"`
	ActiveDeployments        int     `json:"active_deployments"`
	LockHolder               string  `json:"lock_holder"`
	RequiredVRAMGB           float64 `json:"required_vram_gb"`
	CoresidentAudioReserveGB float64 `json:"coresident_audio_reserve_gb,omitempty"`
	DiskLimitGB              float64 `json:"disk_limit_gb"`
	HardwareBlockReason      string  `json:"hardware_block_reason,omitempty"`
	AllowForceOverride       bool    `json:"allow_force_override"`
	RAMTotalGB               float64 `json:"ram_total_gb,omitempty"`
	RAMAvailGB               float64 `json:"ram_avail_gb,omitempty"`
	RAMObserved              bool    `json:"ram_observed,omitempty"`
	RequiredRAMGB            float64 `json:"required_ram_gb,omitempty"`
	RAMBlockReason           string  `json:"ram_block_reason,omitempty"`
	CoexistBlockedReason     string  `json:"coexist_blocked_reason,omitempty"`
	ExclusiveGPU             bool    `json:"exclusive_gpu,omitempty"`
}

func (s *Service) withNodeCapacities(ctx context.Context, req VRAMMatrixRequest, rec *RecipeOut, resp VRAMMatrixResponse) (VRAMMatrixResponse, error) {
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

	// 准备与矩阵评估完全同源的配方参数与目标模型，为每个在线节点产出单一权威准入字段。
	effectiveInput := resp.Input
	useRecipeBaseline := rec != nil && (rec.ParamsB <= 0 || math.Abs(effectiveInput.ModelParamsB-rec.ParamsB) <= 0.5)
	var recipeParams map[string]any
	var targetModel string
	var isVLLMEngine bool
	if useRecipeBaseline && rec != nil {
		recipeParams = buildMatrixRecipeParams(*rec, effectiveInput)
		targetModel = resolveModelName(*rec, recipeParams)
		isVLLMEngine = ResolveAdapter(*rec).EngineKind() == string(catalog.EngineVLLM)
	} else {
		targetModel = strings.TrimSpace(effectiveInput.ModelID)
		if rec != nil {
			if targetModel == "" {
				targetModel = resolveModelName(*rec, nil)
			}
			isVLLMEngine = ResolveAdapter(*rec).EngineKind() == string(catalog.EngineVLLM)
		} else {
			isVLLMEngine = !strings.Contains(strings.ToLower(targetModel), "gguf")
		}
	}

	targetAudioRole := ""
	targetIsStrata := false
	targetIsBasalt := false
	if rec != nil {
		targetAudioRole = classifyAudioCoresidentRole(*rec)
		targetIsStrata = isStrataRecipe(*rec)
		targetIsBasalt = isBasaltRecipe(*rec)
	}
	for _, n := range nodes {
		usableVRAM := roundTo(EffectiveNodeUsableVRAMGB(n.GPUType, n.SourceType, n.VRAMTotalGB), 2)
		nodeRequired := resp.RequiredVRAMGB
		if useRecipeBaseline && rec != nil {
			b, _ := recipeMemoryForTargetVRAM(*rec, recipeParams, effectiveInput.BatchSize, effectiveInput.ExtraOverheadGB, usableVRAM)
			nodeRequired = b.totalGB()
		}
		coresidentReserve := 0.0
		if (targetAudioRole == "tts" && n.HasActiveASR) || (targetAudioRole == "asr" && n.HasActiveTTS) {
			coresidentReserve = 1.5
		}
		hwBlock := checkGPUArchitectureBlock(n.GPUType, rec, recipeParams, targetModel, isVLLMEngine, effectiveInput.Quantization)
		var reqRAM float64
		var ramBlock, coexistBlock string
		if targetIsStrata && rec != nil {
			ramEval := resolveStrataRAMRequirement(*rec, recipeParams, effectiveNodeAvailRAMGB(n))
			reqRAM = ramEval.RequiredRAMGB
			if ramEval.Blocked {
				ramBlock = ramEval.Reason
			}
			if n.ActiveDepCount > 0 || n.OccupiedVRAMGB > 0 {
				coexistBlock = "Strata 需整卡独占，禁止与当前节点已有活跃部署或占卡进程混部，请勾选「替换已有部署」或更换空闲显卡"
			}
		} else if targetIsBasalt && rec != nil {
			reqRAM, _, _ = basaltRAMRequirement(*rec, recipeParams)
			if n.HasActiveStrata {
				coexistBlock = "当前节点正运行整卡独占 Strata 模型，禁止混部其他模型，请勾选「替换已有部署」或更换空闲显卡"
			}
		} else if n.HasActiveStrata {
			coexistBlock = "当前节点正运行整卡独占 Strata 模型，禁止混部其他模型，请勾选「替换已有部署」或更换空闲显卡"
		}
		resp.NodeCapacities = append(resp.NodeCapacities, VRAMNodeCapacity{
			NodeID:                   n.ID,
			TotalVRAMGB:              usableVRAM,
			EffectiveVRAMGB:          usableVRAM,
			NominalVRAMGB:            roundTo(n.VRAMTotalGB, 2),
			VRAMMeasured:             n.VRAMObserved,
			OccupiedVRAMGB:           roundTo(n.OccupiedVRAMGB+coresidentReserve, 2),
			ReplaceOccupiedVRAMGB:    n.ReplaceOccupiedVRAMGB,
			ActiveDeployments:        n.ActiveDepCount,
			LockHolder:               n.LockHolder,
			RequiredVRAMGB:           nodeRequired,
			CoresidentAudioReserveGB: coresidentReserve,
			DiskLimitGB:              roundTo(effectiveNodeDiskLimitForRecipe(n, rec), 1),
			HardwareBlockReason:      hwBlock,
			AllowForceOverride:       hwBlock == "",
			RAMTotalGB:               roundTo(n.RAMTotalGB, 1),
			RAMAvailGB:               roundTo(n.RAMAvailGB, 1),
			RAMObserved:              n.RAMObserved,
			RequiredRAMGB:            reqRAM,
			RAMBlockReason:           ramBlock,
			CoexistBlockedReason:     coexistBlock,
			ExclusiveGPU:             targetIsStrata || n.HasActiveStrata,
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
	query := `SELECT n.id, n.name, n.gpu_type, COALESCE(n.source_type, 'colab'), n.vram_total_gb, COALESCE(n.vram_used_gb,0), COALESCE(n.vram_used_observed, FALSE),
	COALESCE(n.ram_total_gb, 0), COALESCE(n.ram_avail_gb, 0), COALESCE(n.ram_observed, FALSE),
	n.disk_total_gb, COALESCE(n.disk_used_gb,0), n.status, n.mode, n.created_at, TRIM(COALESCE(n.lock_holder,'')),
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
		if err := rows.Scan(&n.ID, &n.Name, &n.GPUType, &n.SourceType, &n.VRAMTotalGB, &n.VRAMUsedGB, &n.VRAMObserved,
			&n.RAMTotalGB, &n.RAMAvailGB, &n.RAMObserved,
			&n.DiskTotalGB, &n.DiskUsedGB, &n.Status, &n.Mode, &n.CreatedAt, &n.LockHolder, &depID, &paramsJSON, &rec.ID, &rec.Category,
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
				nodeUsable := EffectiveNodeUsableVRAMGB(current.GPUType, current.SourceType, current.VRAMTotalGB)
				gb := EstimateDynamicVRAMGBForTarget(rec, params, nodeUsable)
				isPoolReserve := isPoolReservingEngine(rec, params)
				effectiveOcc := gb
				var poolCap float64
				if isPoolReserve {
					acc.anyVLLM = true
					poolCap = estimatePoolReserveCapGB(rec, params, gb, nodeUsable)
					// 无论该预留池部署处于 starting/downloading 还是 running，共存口径一律计入整卡预留池，彻底堵死并发双 OOM。
					effectiveOcc = maxFloat(gb, poolCap)
					if ResolveAdapter(rec).EngineKind() == string(catalog.EngineVLLM) {
						if _, hasExplicit := parseExplicitVLLMMemUtil(params, rec.WorkflowJSON); !hasExplicit {
							acc.unboundedVLLMCount++
						}
					}
				}
				acc.knownTotal += effectiveOcc
				if depID == excludeID {
					acc.excludedFound = true
					acc.excludedKnown += gb
					acc.excludedIsVLLM = isPoolReserve
					if isPoolReserve {
						acc.excludedPoolCap += poolCap
					}
				} else {
					acc.remainingKnown += effectiveOcc
					if isPoolReserve {
						acc.remainingHasVLLM = true
					}
					if isStrataRecipe(rec) {
						current.HasActiveStrata = true
					}
					switch classifyAudioCoresidentRole(rec) {
					case "asr":
						current.HasActiveASR = true
					case "tts":
						current.HasActiveTTS = true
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

// isSGLangOmniPoolReserving 识别全部按显存池比例预留整卡显存的 SGLang Omni 引擎与模型
// （含全部 *_sglang_omni 引擎/管线、sglang-omni 后端及 Drama-3 / ZONOS3-Mini / Ming-3.0-tts /
// Fish S2-Pro / VoxCPM2 L4 / Qwen3-TTS L4 / CosyVoice3 L4 / dots.tts-mf / Fun-ASR-Nano SGLang 档），
// 防止其启动期尚未打满显存遥测时与 ASR 或其他大模型并发混部触发双 OOM。
func isSGLangOmniPoolReserving(rec RecipeOut, params map[string]any) bool {
	model := resolveModelName(rec, params)
	if isSGLangOmniPipelineOrModel(model, params, rec.WorkflowJSON) {
		return true
	}
	pk := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "pipeline_kind", "")))
	if strings.HasSuffix(pk, "_sglang_omni") || pk == "sglang_omni" || pk == "sglang-omni" {
		return true
	}
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "engine", "")))
	if eng == "sglang-omni" || eng == "sglang_omni" || strings.HasSuffix(eng, "_sglang_omni") {
		return true
	}
	lowModel := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(lowModel, "dots.tts")
}

// resolveSGLangOmniPoolFraction 返回各 SGLang Omni 显存池模型在单卡可用显存中的保守预留比例，
// 优先尊重参数/工作流显式声明的 mem_fraction_static 或 gpu_memory_fraction，未声明时按实证 L4 封顶比例兜底。
func resolveSGLangOmniPoolFraction(rec RecipeOut, params map[string]any) float64 {
	if isDrama3SM80Only(rec, params) {
		return Drama3PoolFraction
	}
	for _, key := range []string{"mem_fraction_static", "gpu_memory_fraction"} {
		frac := extractFloatParam(params, key)
		if frac <= 0 {
			frac = extractFloatParam(rec.WorkflowJSON, key)
		}
		if frac > 0.05 && frac <= 0.98 {
			return frac
		}
	}
	pk := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "pipeline_kind", "")))
	lowModel := strings.ToLower(strings.TrimSpace(resolveModelName(rec, params)))
	switch {
	case pk == "zonos3_mini" || strings.Contains(lowModel, "zonos3"):
		return 0.65
	case pk == "fish_s2_pro" || strings.Contains(lowModel, "fishaudio/s2-pro") || strings.HasSuffix(lowModel, "/s2-pro"):
		return 0.55
	case pk == "voxcpm2_sglang_omni":
		return 0.45
	case pk == "qwen3_tts_06b_sglang_omni":
		return 0.25
	case pk == "qwen3_tts_sglang_omni" || pk == "cosyvoice3_sglang_omni" || pk == "ming3_tts" || strings.Contains(lowModel, "ming-3.0-tts"):
		return 0.35
	case pk == "dots_tts_sglang_omni" || strings.Contains(lowModel, "dots.tts"):
		return 0.30
	case pk == "fun_asr_nano_sglang_omni":
		return 0.30
	default:
		// 未知自定义 *_sglang_omni 引擎保守按 55% 显存池预留核算，严防启动期低估引发共卡双 OOM。
		return 0.55
	}
}

// isPoolReservingEngine 识别按整卡比例预留或整卡独占显存池的引擎（vLLM 默认 90%、全部 SGLang Omni 显存池模型、Strata 整卡独占）。
// 显式接收部署 params，避免自定义配方通过 params 覆写 model_id/pipeline_kind/audio_backend 时被漏判（P2-2）；
// 对未声明 workflow_json.engine 的裸非内置自定义记录不妄加 90% 整卡预留池，保持轻量自定义测试与模型共存兼容。
func isPoolReservingEngine(rec RecipeOut, params map[string]any) bool {
	if isDrama3SM80Only(rec, params) || isSGLangOmniPoolReserving(rec, params) {
		return true
	}
	eng := ResolveAdapter(rec).EngineKind()
	if eng == string(catalog.EngineStrata) {
		return true
	}
	if eng != string(catalog.EngineVLLM) {
		return false
	}
	if rec.Builtin {
		return true
	}
	return strings.EqualFold(extractStringParam(params, rec.WorkflowJSON, "engine", ""), string(catalog.EngineVLLM))
}

// estimatePoolReserveCapGB 估算整卡预留池引擎（vLLM/SGLang Omni/Strata）单实例在显卡上的最大可回收预留上限（GiB）。
func estimatePoolReserveCapGB(rec RecipeOut, params map[string]any, knownGB, usableVRAMGB float64) float64 {
	if usableVRAMGB <= 0 {
		return knownGB
	}
	if ResolveAdapter(rec).EngineKind() == string(catalog.EngineStrata) {
		return roundTo(maxFloat(knownGB, usableVRAMGB), 2)
	}
	if isDrama3SM80Only(rec, params) {
		return roundTo(maxFloat(knownGB, usableVRAMGB*Drama3PoolFraction), 2)
	}
	if isSGLangOmniPoolReserving(rec, params) {
		frac := resolveSGLangOmniPoolFraction(rec, params)
		return roundTo(maxFloat(knownGB, usableVRAMGB*frac), 2)
	}
	util := resolveVLLMMemUtil(rec, params)
	return roundTo(maxFloat(knownGB, usableVRAMGB*util), 2)
}

type nodeCapAccum struct {
	totalActiveDeps     int
	knownTotal          float64 // 全部活跃部署在共存口径下的有效占用（含 vLLM/Drama-3 预留池）
	remainingKnown      float64 // 除被排除部署外其余活跃部署的有效占用（含预留池）
	excludedKnown       float64 // 被排除部署的单序列动态估值
	excludedPoolCap     float64 // 被排除预留池部署的可回收预留上限
	unboundedVLLMCount  int     // 未显式指定 gpu_memory_utilization 的活跃 vLLM 部署数（可动态满额吃空卡空闲显存或自动提池至 0.95）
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
//  2. 自有 SSH 主机上若全部活跃部署均已知（含 vLLM / Drama-3 预留池），实测显存超出本站最大预留总上限（acc.knownTotal）的部分
//     视为非本站外部程序占用，在替换或单部署重配时严格保留，杜绝含 vLLM 时外部占用被归零（P2-1）；
//  3. 多模型共存（不替换）时，已将所有活跃（含 starting/downloading）vLLM/Drama-3 预留池纳入 acc.knownTotal，
//     并与实时遥测取较大值，彻底阻断启动期双 vLLM 并发放行引发双 OOM；
//  4. 同卡多部署共存下的原地重配（含双 vLLM 重配），统一按被重配部署的实际可回收上限 releaseCap 扣减，消除幽灵占用。
func finalizeNodeCapacity(node *candidateNode, acc nodeCapAccum) {
	measured := maxFloat(0, node.VRAMUsedGB)
	usableTotal := EffectiveNodeUsableVRAMGB(node.GPUType, node.SourceType, node.VRAMTotalGB)
	if acc.totalActiveDeps == 0 {
		node.OccupiedVRAMGB = roundTo(measured, 2)
		node.ReplaceOccupiedVRAMGB = roundTo(measured, 2)
		node.KnownActiveVRAMGB = 0
		node.HasUnknownActiveDep = false
		return
	}
	if acc.excludedFound {
		node.KnownActiveVRAMGB = roundTo(acc.remainingKnown, 2)
		node.HasUnknownActiveDep = acc.remainingHasUnknown
	} else {
		node.KnownActiveVRAMGB = roundTo(acc.knownTotal, 2)
		node.HasUnknownActiveDep = acc.anyUnknown
	}
	isSSH := strings.EqualFold(strings.TrimSpace(node.SourceType), "ssh")
	externalReserve := 0.0
	if isSSH && !acc.anyUnknown {
		// acc.knownTotal 已计入所有 vLLM/Drama-3/Strata 预留池上限；
		// 当自有主机仅存在唯一活跃部署且为未显式指定 gpu_memory_utilization 的 vLLM 时，
		// 新版可扩展动态缓存引擎可满额占用热后空闲显存（可达 100%），旧版紧凑区也会自动提池至 0.95，
		// 因此单部署全量回收上限按整卡可用显存核算，避免把 90%~100% 差值误算成非本站外部程序占用；
		// 若显式指定了 gpu_memory_utilization（如混部 0.45）或存在多部署共存，仍严格按 acc.knownTotal 保留外部占用。
		reclaimCap := acc.knownTotal
		if acc.totalActiveDeps == 1 && acc.unboundedVLLMCount == 1 {
			reclaimCap = maxFloat(reclaimCap, usableTotal)
		}
		externalReserve = roundTo(maxFloat(0, measured-reclaimCap), 2)
	}
	// 全量替换会清理节点上全部活跃本站部署；自有主机保留非本站外部程序显存占用。
	node.ReplaceOccupiedVRAMGB = externalReserve

	// 原地重配该节点上唯一的活跃部署：自有主机保留非本站外部显存占用，Colab 云卡完整回收。
	if acc.excludedFound && node.ActiveDepCount == 0 {
		node.OccupiedVRAMGB = externalReserve
		return
	}

	// 不替换模式（多模型共存）：保留全部活跃部署（含启动期预留池）并与显卡实时遥测取较大值严格预检。
	if !acc.excludedFound {
		if acc.anyUnknown {
			// 存在缺失配方或参数损坏的历史部署无法估算，禁止自动与其混部。
			node.OccupiedVRAMGB = roundTo(maxFloat(measured, acc.knownTotal+maxFloat(node.VRAMTotalGB, usableTotal)), 2)
			return
		}
		node.OccupiedVRAMGB = roundTo(maxFloat(acc.knownTotal, measured), 2)
		return
	}

	// 同卡多部署共存下的原地重配（仍保留 node.ActiveDepCount 个其他活跃部署继续运行）。
	if acc.remainingHasUnknown {
		node.OccupiedVRAMGB = roundTo(maxFloat(measured, acc.remainingKnown+maxFloat(node.VRAMTotalGB, usableTotal)), 2)
		return
	}
	base := maxFloat(0, acc.remainingKnown)
	releaseCap := acc.excludedKnown
	if acc.excludedIsVLLM || acc.excludedUnknown {
		releaseCap = maxFloat(acc.excludedKnown, acc.excludedPoolCap)
		if acc.excludedUnknown || releaseCap <= 0 {
			releaseCap = maxFloat(acc.excludedKnown, usableTotal*VLLMDefaultMemUtil)
		}
		if !isSSH && !acc.remainingHasVLLM {
			// Colab 专享卡重配唯一预留池部署且其余均为轻量已知部署时，旧池完全释放仅保留其余部署估值。
			node.OccupiedVRAMGB = roundTo(base, 2)
			return
		}
		// 双 vLLM 重配或 SSH 主机：精确扣除被重配实例的可回收预留池上限 releaseCap，杜绝残余幽灵占用，并保留 SSH 外部占用。
		node.OccupiedVRAMGB = roundTo(maxFloat(base, maxFloat(0, measured-releaseCap)), 2)
		return
	}
	node.OccupiedVRAMGB = roundTo(maxFloat(base, maxFloat(0, measured-releaseCap)), 2)
}

// NodeOccupiedVRAM 返回当前模式下节点在多模型共存口径下不可再分配的显存（GiB）：
// 取实测已用与全部活跃部署（含启动期 vLLM/Drama-3 预留池）之和的较大值，含无法估算的未知部署时视为整卡占满。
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

// classifyAudioCoresidentRole 识别配方在 ASR/TTS 共卡常驻护栏中的角色（"asr" | "tts" | ""）。
func classifyAudioCoresidentRole(rec RecipeOut) string {
	if !strings.EqualFold(strings.TrimSpace(rec.Category), string(catalog.CategoryAudio)) {
		return ""
	}
	if grp := strings.ToLower(strings.TrimSpace(extractStringParam(nil, rec.WorkflowJSON, "co_resident_group", ""))); grp == "asr" || grp == "tts" {
		return grp
	}
	proto, _ := resolveProtocolAndScopes(rec)
	if proto == string(catalog.ProtocolAudioTranscriptions) {
		return "asr"
	}
	if proto == string(catalog.ProtocolAudioSpeech) || proto == string(catalog.ProtocolAudio) {
		low := strings.ToLower(strings.TrimSpace(rec.ModelRepo + " " + rec.ID))
		if strings.Contains(low, "music") || strings.Contains(low, "acestep") || strings.Contains(low, "ace-step") || strings.Contains(low, "yue2") {
			return ""
		}
		return "tts"
	}
	return ""
}
