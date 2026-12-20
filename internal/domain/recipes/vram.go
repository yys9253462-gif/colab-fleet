// 包 recipes 的六档独立显卡显存与 195GB 磁盘防爆预检矩阵。
package recipes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const (
	// DiskLimitGB 为协作云卡安全磁盘空间上限。
	DiskLimitGB = 195.0
	// VRAMHardLimitRatio 为显存硬拦截安全上限比例（92%）。
	VRAMHardLimitRatio = 0.92
	// VRAMTightRatio 为显存紧凑提示比例（78%）。
	VRAMTightRatio = 0.78
)

// GPUTierSpec 定义单档主流云端独立显卡的显存容量、架构与官方基准参考费率。
type GPUTierSpec struct {
	GPUType      string  `json:"gpu_type"`
	Label        string  `json:"label"`
	VRAMGB       float64 `json:"vram_gb"`
	CUPerHour    float64 `json:"cu_per_hour"`
	Architecture string  `json:"architecture"`
}

// gpuTiers 定义六档主流云端独立显卡规格与官方基准参考费率（G4-Blackwell-96GB 为 12.35 CU/h）。
var gpuTiers = []GPUTierSpec{
	{GPUType: "T4", Label: "NVIDIA T4（16GB 轻量入门档）", VRAMGB: 16.0, CUPerHour: 1.96, Architecture: "Turing"},
	{GPUType: "L4", Label: "NVIDIA L4（24GB 均衡推理档）", VRAMGB: 24.0, CUPerHour: 4.82, Architecture: "Ada Lovelace"},
	{GPUType: "A100-40GB", Label: "NVIDIA A100（40GB 专业主力档）", VRAMGB: 40.0, CUPerHour: 11.77, Architecture: "Ampere"},
	{GPUType: "A100-80GB", Label: "NVIDIA A100（80GB 大显存训练推理档）", VRAMGB: 80.0, CUPerHour: 14.50, Architecture: "Ampere"},
	{GPUType: "H100-80GB", Label: "NVIDIA H100（80GB 旗舰 FP8 加速档）", VRAMGB: 80.0, CUPerHour: 19.60, Architecture: "Hopper"},
	{GPUType: "G4-Blackwell-96GB", Label: "NVIDIA G4 Blackwell（96GB 超大显存档）", VRAMGB: 96.0, CUPerHour: 12.35, Architecture: "Blackwell"},
}

// DefaultGPUTiers 返回六档官方基准显卡规格与费率副本（供配方广场与智能体协议单一来源复用）。
func DefaultGPUTiers() []GPUTierSpec {
	cp := make([]GPUTierSpec, len(gpuTiers))
	copy(cp, gpuTiers)
	return cp
}

var quantBytesPerParam = map[string]float64{
	"fp16":         2.0,
	"bf16":         2.0,
	"fp8":          1.05,
	"int8":         1.05,
	"int4":         0.58,
	"awq":          0.58,
	"gptq":         0.58,
	"bitsandbytes": 0.58,
	"gguf_q4":      0.55,
	"nvfp4":        0.55,
}

func roundTo(v float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	return math.Round(v*pow) / pow
}

func resolveQuantBytesFactor(raw string) (float64, string) {
	q := strings.ToLower(strings.TrimSpace(raw))
	if q == "" {
		return 1.05, "int8"
	}
	if v, ok := quantBytesPerParam[q]; ok {
		return v, q
	}
	switch {
	case strings.Contains(q, "mxfp4"):
		return 0.55, "mxfp4"
	case strings.Contains(q, "q8"):
		return 1.05, "q8_0"
	case strings.Contains(q, "q6"):
		return 0.85, "q6_k"
	case strings.Contains(q, "q5"):
		return 0.72, "q5_k_m"
	case strings.Contains(q, "q4"), strings.Contains(q, "iq4"):
		return 0.55, "gguf_q4"
	case strings.Contains(q, "q3"), strings.Contains(q, "iq3"):
		return 0.45, "q3_k_m"
	case strings.Contains(q, "q2"), strings.Contains(q, "iq2"):
		return 0.36, "q2_k"
	case strings.Contains(q, "iq1"):
		return 0.26, "iq1_s"
	case strings.Contains(q, "fp16"), strings.Contains(q, "bf16"), strings.Contains(q, "f16"):
		return 2.0, "bf16"
	case strings.Contains(q, "nvfp4"):
		return 0.55, "nvfp4"
	case strings.Contains(q, "fp8"):
		return 1.05, "fp8"
	case strings.Contains(q, "bnb"), strings.Contains(q, "4bit"), strings.Contains(q, "int4"), strings.Contains(q, "awq"), strings.Contains(q, "gptq"):
		return 0.58, "bitsandbytes"
	default:
		return 1.05, q
	}
}

// EstimateDynamicVRAMGB 以配方基线、当前量化和上下文估算单序列部署的显存。
func EstimateDynamicVRAMGB(rec RecipeOut, params map[string]any) float64 {
	breakdown, _ := recipeMemory(rec, params, 1, defaultExtraVRAMGB)
	return breakdown.totalGB()
}

// EvaluateVRAMMatrix 核算权重、上下文缓存、运行开销与 195GB 磁盘上限在六档显卡下的安全状态。
func EvaluateVRAMMatrix(req VRAMMatrixRequest) VRAMMatrixResponse {
	return evaluateMemoryMatrix(req, nil)
}

func isNonFiniteFloat(v float64) bool {
	return math.IsNaN(v) || math.IsInf(v, 0)
}

func validateVRAMMatrixNumbers(req VRAMMatrixRequest) error {
	for _, item := range []struct {
		name string
		val  float64
	}{
		{"model_params_b", req.ModelParamsB},
		{"extra_overhead_gb", req.ExtraOverheadGB},
		{"estimated_disk_gb", req.EstimatedDiskGB},
	} {
		if isNonFiniteFloat(item.val) {
			return fmt.Errorf("%w: 参数 %s 必须是有限数值（禁止 NaN 或 Inf）", ErrBadRequest, item.name)
		}
	}
	return nil
}

func evaluateMemoryMatrix(req VRAMMatrixRequest, rec *RecipeOut) VRAMMatrixResponse {
	// 防御性归一化非有限浮点，避免纯函数直调产出 NaN/Inf 在 JSON 序列化阶段触发 panic（P2-049）。
	if isNonFiniteFloat(req.ModelParamsB) {
		req.ModelParamsB = 0
	}
	if isNonFiniteFloat(req.ExtraOverheadGB) {
		req.ExtraOverheadGB = defaultExtraVRAMGB
	}
	if isNonFiniteFloat(req.EstimatedDiskGB) {
		req.EstimatedDiskGB = 0
	}
	userSpecifiedDisk := req.EstimatedDiskGB > 0
	if rec != nil {
		defaultCtx, defaultQuant := recipeMemoryDefaults(*rec)
		if req.ContextLength <= 0 {
			req.ContextLength = defaultCtx
		}
		if strings.TrimSpace(req.Quantization) == "" {
			req.Quantization = defaultQuant
		}
		if !userSpecifiedDisk {
			req.EstimatedDiskGB = rec.EstimatedDiskGB
		}
		if req.ModelParamsB <= 0 {
			req.ModelParamsB = rec.ParamsB
		}
	}
	if req.ModelParamsB <= 0 {
		req.ModelParamsB = 14.0
	}
	if req.ContextLength <= 0 {
		req.ContextLength = 8192
	}
	if req.BatchSize <= 0 {
		req.BatchSize = 1
	}
	if req.EstimatedDiskGB <= 0 {
		req.EstimatedDiskGB = 35.0
	}
	if req.ExtraOverheadGB < 0 {
		req.ExtraOverheadGB = 0
	}
	var breakdown VRAMBreakdown
	basis := "generic"
	nativeKV := strings.EqualFold(strings.TrimSpace(req.Quantization), runtimes.Qwen4NativeKVProfile)
	supportedModel := false
	useRecipeBaseline := rec != nil && (rec.ParamsB <= 0 || req.ModelParamsB == rec.ParamsB)
	var recipeParams map[string]any
	var targetModel string
	var isVLLMEngine bool
	var t4Drama3Blocked bool
	// 显式改为完全不同的参数量时，矩阵是手工假设，不应复用该配方的已测基线。
	if useRecipeBaseline {
		contextKey, quantKey := memoryParamKeys(*rec)
		recipeParams = map[string]any{quantKey: req.Quantization, contextKey: req.ContextLength}
		if strings.TrimSpace(req.ModelID) != "" {
			recipeParams["model_id"] = strings.TrimSpace(req.ModelID)
		}
		breakdown, basis = recipeMemory(*rec, recipeParams, req.BatchSize, req.ExtraOverheadGB)
		if !userSpecifiedDisk {
			req.EstimatedDiskGB = estimateRequiredDiskGB(*rec, recipeParams)
		}
		targetModel = resolveModelName(*rec, recipeParams)
		isVLLMEngine = ResolveAdapter(*rec).EngineKind() == string(catalog.EngineVLLM)
		t4Drama3Blocked = isDrama3SM80Only(*rec, recipeParams)
		if nativeKV {
			supportedModel = strings.EqualFold(memoryProfileRepo(*rec, recipeParams), runtimes.Qwen4NativeKVModel)
		}
	} else {
		bytesFactor, quantKey := resolveQuantBytesFactor(req.Quantization)
		if nativeKV {
			quantKey = runtimes.Qwen4NativeKVProfile
		}
		if !isRecognizedQuantValue(quantKey) {
			quantKey = "int8"
		}
		req.Quantization = quantKey
		breakdown = genericMemory(req.ModelParamsB, bytesFactor, req.ContextLength, req.BatchSize, req.ExtraOverheadGB)
		targetModel = strings.TrimSpace(req.ModelID)
		if rec != nil {
			if targetModel == "" {
				targetModel = resolveModelName(*rec, nil)
			}
			isVLLMEngine = ResolveAdapter(*rec).EngineKind() == string(catalog.EngineVLLM)
			t4Drama3Blocked = isDrama3SM80Only(*rec, map[string]any{"model_id": targetModel})
		} else {
			isVLLMEngine = !strings.Contains(strings.ToLower(targetModel), "gguf")
			t4Drama3Blocked = isDrama3ModelName(targetModel)
		}
	}
	requiredVRAMGB := breakdown.totalGB()
	diskExceeded := req.EstimatedDiskGB > DiskLimitGB

	// 与部署门禁 adaptT4Precision 对齐：T4 硬件拦截原生 FP8 仓库，对动态 FP8 自动按 bitsandbytes 4-bit 降级试算。
	t4NativeFP8Blocked := isVLLMEngine && isNativeFP8Repo(targetModel)
	t4FallbackActive := false
	t4RequiredVRAMGB := requiredVRAMGB
	if isVLLMEngine && !t4NativeFP8Blocked && strings.EqualFold(strings.TrimSpace(req.Quantization), "fp8") {
		t4FallbackActive = true
		if useRecipeBaseline {
			bnbParams := cloneParamsMap(recipeParams)
			bnbParams["quantization"] = "bitsandbytes"
			t4Breakdown, _ := recipeMemory(*rec, bnbParams, req.BatchSize, req.ExtraOverheadGB)
			t4RequiredVRAMGB = t4Breakdown.totalGB()
		} else {
			t4RequiredVRAMGB = genericMemory(req.ModelParamsB, quantBytesPerParam["bitsandbytes"], req.ContextLength, req.BatchSize, req.ExtraOverheadGB).totalGB()
		}
	}

	tiersOut := make([]GPUTierEvaluation, 0, len(gpuTiers))
	safeAlts := make([]string, 0, len(gpuTiers))

	for _, tier := range gpuTiers {
		isT4 := strings.Contains(strings.ToUpper(tier.GPUType), "T4")
		belowSM80 := isBelowSM80GPU(tier.GPUType)
		tierRequired := requiredVRAMGB
		tierT4Fallback := isT4 && t4FallbackActive
		if tierT4Fallback {
			tierRequired = t4RequiredVRAMGB
		}
		ratio := roundTo(tierRequired/tier.VRAMGB, 4)
		percent := roundTo(ratio*100.0, 1)
		headroom := roundTo(tier.VRAMGB-tierRequired, 2)

		var status, reason string
		switch {
		case nativeKV && (!supportedModel || !supportsQwen4NativeKVGPU(tier.GPUType)):
			status, reason = "blocked", "NVFP4 缓存档仅支持本款 Qwen4 vLLM 配方和 G4（RTX PRO 6000 Blackwell）显卡"
		case belowSM80 && t4Drama3Blocked:
			status, reason = "blocked", fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持 Fish Audio Drama 3 INT4（GPTQ-Marlin 需 Compute Capability >= 8.0），请更换算力 >= 8.0 且显存充足的显卡（如 A100-80GB / G4-Blackwell-96GB）", tier.GPUType)
		case isT4 && t4NativeFP8Blocked:
			status, reason = "blocked", "显卡架构不兼容拦截：T4（16GB，Turing sm_75）硬件不支持原生 FP8 模型，建议改选 GGUF 量化模型或换用 L4/A100/G4 显卡"
		case diskExceeded:
			status = "blocked"
			reason = fmt.Sprintf("预计磁盘占用 %.1f GB 超出协作笔记本安全上限 %.0f GB，已触发硬拦截", req.EstimatedDiskGB, DiskLimitGB)
		case tierRequired > tier.VRAMGB*VRAMHardLimitRatio:
			status = "blocked"
			if tierT4Fallback {
				reason = fmt.Sprintf("T4 不支持动态 FP8，已按自动降级 bitsandbytes 4-bit 试算（预计显存 %.2f GB），仍超出 %s 安全上限（%.1f / %.0f GB），硬拦截",
					tierRequired, tier.GPUType, tier.VRAMGB*VRAMHardLimitRatio, tier.VRAMGB)
			} else {
				reason = fmt.Sprintf("预计显存 %.2f GB 超出 %s 安全上限（%.1f / %.0f GB），存在爆显存风险，硬拦截",
					tierRequired, tier.GPUType, tier.VRAMGB*VRAMHardLimitRatio, tier.VRAMGB)
			}
		case tierRequired > tier.VRAMGB*VRAMTightRatio:
			status = "tight"
			if tierT4Fallback {
				reason = fmt.Sprintf("T4 不支持动态 FP8，部署时将自动降级 bitsandbytes 4-bit（试算显存 %.2f GB，占用率 %.1f%% 偏紧，剩余 %.2f GB）",
					tierRequired, percent, headroom)
			} else {
				reason = fmt.Sprintf("显存占用率 %.1f%% 偏紧（剩余 %.2f GB），建议降低上下文或启用量化", percent, headroom)
			}
			safeAlts = append(safeAlts, tier.GPUType)
		default:
			status = "safe"
			if tierT4Fallback {
				reason = fmt.Sprintf("T4 不支持动态 FP8，部署时将自动降级 bitsandbytes 4-bit（试算显存 %.2f GB，占空卡 %.1f%%，剩余 %.2f GB）",
					tierRequired, percent, headroom)
			} else {
				reason = fmt.Sprintf("预计占空卡显存 %.1f%%，低于 92%% 安全上限，卡上剩余 %.2f GB", percent, headroom)
			}
			safeAlts = append(safeAlts, tier.GPUType)
		}

		tiersOut = append(tiersOut, GPUTierEvaluation{
			GPUType:      tier.GPUType,
			Label:        tier.Label,
			Architecture: tier.Architecture,
			VRAMGB:       tier.VRAMGB,
			CUPerHour:    tier.CUPerHour,
			VRAMRatio:    ratio,
			VRAMPercent:  percent,
			HeadroomGB:   headroom,
			Status:       status,
			Reason:       reason,
		})
	}

	var recommended *string
	if len(safeAlts) > 0 {
		first := safeAlts[0]
		recommended = &first
	}

	var advice string
	switch {
	case diskExceeded:
		advice = fmt.Sprintf("当前磁盘需求（%.1f GB）超出 %.0f GB 安全上限，请精简权重或改用大盘自有安全外壳服务器。", req.EstimatedDiskGB, DiskLimitGB)
	case recommended != nil && strings.Contains(strings.ToUpper(*recommended), "T4") && t4FallbackActive:
		advice = fmt.Sprintf("推荐优先选用「%s」显卡运行（T4 自动降级 bitsandbytes 4-bit 试算显存 %.2f GB，标准 FP8 预计 %.2f GB）。", *recommended, t4RequiredVRAMGB, requiredVRAMGB)
	case recommended != nil:
		advice = fmt.Sprintf("推荐优先选用「%s」显卡运行（预计显存 %.2f GB）。", *recommended, requiredVRAMGB)
	default:
		advice = fmt.Sprintf("预计显存需求 %.2f GB 已超出全部六档显卡上限（最高 96GB），请下调量化精度或缩减上下文。", requiredVRAMGB)
	}

	switch basis {
	case "architecture":
		advice += " 已按模型的注意力结构计算 KV 缓存，并以配方基线校准显存。"
	case "recipe_baseline":
		advice += " 采用配方基线；缺少完整架构或量化资料时按保守值测算。"
	default:
		advice += " 采用参数量和量化档位的通用估算。"
	}

	return VRAMMatrixResponse{
		Input:            req,
		EstimateBasis:    basis,
		RequiredVRAMGB:   requiredVRAMGB,
		Breakdown:        breakdown,
		DiskLimitGB:      DiskLimitGB,
		EstimatedDiskGB:  req.EstimatedDiskGB,
		DiskExceeded:     diskExceeded,
		RecommendedGPU:   recommended,
		SafeAlternatives: safeAlts,
		Advice:           advice,
		Tiers:            tiersOut,
	}
}

// EvaluateVRAMMatrixWithRecipe 支持按可选 recipe_id 自动补齐参数量、量化精度、上下文与磁盘占用后再核算六档显存矩阵。
func (s *Service) EvaluateVRAMMatrixWithRecipe(ctx context.Context, req VRAMMatrixRequest) (VRAMMatrixResponse, error) {
	if err := validateVRAMMatrixNumbers(req); err != nil {
		return VRAMMatrixResponse{}, err
	}
	req.RecipeID = strings.TrimSpace(req.RecipeID)
	req.ReconfigureDeploymentID = strings.TrimSpace(req.ReconfigureDeploymentID)
	if req.RecipeID == "" && req.ReconfigureDeploymentID != "" {
		mode := s.currentMode(ctx)
		var rid string
		err := s.store.Reader().QueryRowContext(ctx, "SELECT recipe_id FROM recipe_deployments WHERE id = ? AND mode = ?", req.ReconfigureDeploymentID, mode).Scan(&rid)
		if errors.Is(err, sql.ErrNoRows) {
			return VRAMMatrixResponse{}, ErrNotFound
		}
		if err != nil {
			return VRAMMatrixResponse{}, err
		}
		req.RecipeID = strings.TrimSpace(rid)
	}
	var recipe *RecipeOut
	if req.RecipeID != "" {
		rec, err := s.GetRecipe(ctx, req.RecipeID)
		if err != nil {
			return VRAMMatrixResponse{}, err
		}
		recipe = &rec
	}
	return s.withNodeCapacities(ctx, req, evaluateMemoryMatrix(req, recipe))
}

// SafeAlternatives 返回满足显存与磁盘安全上限的可用显卡型号清单。
func SafeAlternatives(requiredVRAMGB, requiredDiskGB float64) []string {
	if requiredDiskGB > DiskLimitGB {
		return []string{}
	}
	out := make([]string, 0, len(gpuTiers))
	for _, tier := range gpuTiers {
		if requiredVRAMGB <= tier.VRAMGB*VRAMHardLimitRatio {
			out = append(out, tier.GPUType)
		}
	}
	return out
}
