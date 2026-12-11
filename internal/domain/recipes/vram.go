// 包 recipes 的六档独立显卡显存与 195GB 磁盘防爆预检矩阵。
package recipes

import (
	"context"
	"fmt"
	"math"
	"strings"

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
	case strings.Contains(q, "fp16"), strings.Contains(q, "bf16"), strings.Contains(q, "f16"):
		return 2.0, "bf16"
	case strings.Contains(q, "fp8"):
		return 1.05, "fp8"
	case strings.Contains(q, "bnb"), strings.Contains(q, "4bit"), strings.Contains(q, "int4"), strings.Contains(q, "awq"), strings.Contains(q, "gptq"):
		return 0.58, "bitsandbytes"
	default:
		return 1.05, q
	}
}

func extractContextLengthFromMap(m map[string]any) int {
	if len(m) == 0 {
		return 0
	}
	for _, key := range []string{"max_model_len", "ctx_size", "context_length"} {
		if n := toInt(m[key]); n > 0 {
			return n
		}
	}
	return 0
}

func extractQuantFromMap(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	for _, key := range []string{"quantization", "quant_tag"} {
		if s := strings.TrimSpace(toString(m[key])); s != "" {
			return s
		}
	}
	return ""
}

// EstimateDynamicVRAMGB 按部署实际选定的量化档位与上下文长度动态核算所需显存（GB）。
// 当模型为非大语言模态、未标注参数量，或用户未改动配方默认量化与上下文时，回退配方实测静态显存基准。
func EstimateDynamicVRAMGB(rec RecipeOut, params map[string]any) float64 {
	baseStatic := rec.EstimatedVRAMGB
	if baseStatic <= 0 {
		baseStatic = 14.0
	}
	cat := strings.ToLower(strings.TrimSpace(rec.Category))
	if cat == "image" || cat == "video" || cat == "audio" || rec.ParamsB <= 0 {
		return roundTo(baseStatic, 2)
	}

	baseQuantRaw := extractQuantFromMap(rec.WorkflowJSON)
	if baseQuantRaw == "" {
		baseQuantRaw = rec.DefaultQuant
	}
	effQuantRaw := extractQuantFromMap(params)
	if effQuantRaw == "" {
		effQuantRaw = baseQuantRaw
	}

	baseCtx := extractContextLengthFromMap(rec.WorkflowJSON)
	if baseCtx <= 0 {
		baseCtx = 8192
	}
	effCtx := extractContextLengthFromMap(params)
	if effCtx <= 0 {
		effCtx = baseCtx
	}
	if usesQwen4NativeKV(rec, params) && supportsQwen4NativeKVRecipe(rec, params) {
		weights, cache, runtime := qwen4NativeKVMemory(rec, effCtx, 1, 2)
		return roundTo(weights+cache+runtime, 2)
	}

	baseFactor, baseNorm := resolveQuantBytesFactor(baseQuantRaw)
	effFactor, effNorm := resolveQuantBytesFactor(effQuantRaw)

	// 未变更量化档位且未变更上下文长度时，尊重配方实测静态基线
	if baseNorm == effNorm && effCtx == baseCtx {
		return roundTo(baseStatic, 2)
	}

	// 按与六档显存矩阵同口径的公式动态核算，并对 MoE 等非稠密模型做比例校准防失真
	kvRatePer1K := 0.08 + rec.ParamsB*0.012
	kvBase := (float64(baseCtx) / 1024.0) * kvRatePer1K
	kvEff := (float64(effCtx) / 1024.0) * kvRatePer1K
	overhead := 3.2

	formulaEff := rec.ParamsB*effFactor + kvEff + overhead
	if baseFactor > 0 {
		// 按配方静态基线拆分估算权重比例，平滑处理降低量化与扩大上下文两种场景
		scaledWeights := maxFloat(1.0, baseStatic-overhead) * (effFactor / baseFactor)
		kvDelta := kvEff - kvBase
		calibrated := maxFloat(1.5, scaledWeights+kvDelta+overhead)
		if effFactor < baseFactor && effCtx <= baseCtx {
			// 用户主动降量化压缩显存：取公式与基线缩放的较小合理值，确保降量化真能放行
			return roundTo(minFloat(formulaEff, calibrated), 2)
		}
		if effCtx > baseCtx || effFactor > baseFactor {
			// 用户拉大上下文或升高精度：取校准值与公式较大约束（且不低于静态基线加上下文增量），严防 OOM
			return roundTo(maxFloat(calibrated, minFloat(formulaEff, baseStatic+maxFloat(0, kvDelta)+maxFloat(0, rec.ParamsB*(effFactor-baseFactor)))), 2)
		}
		return roundTo(calibrated, 2)
	}
	return roundTo(maxFloat(1.5, formulaEff), 2)
}

// EvaluateVRAMMatrix 核算权重、上下文缓存、运行开销与 195GB 磁盘上限在六档显卡下的安全状态。
func EvaluateVRAMMatrix(req VRAMMatrixRequest) VRAMMatrixResponse {
	return evaluateVRAMMatrix(req, nil)
}

func evaluateVRAMMatrix(req VRAMMatrixRequest, nativeKVRecipe *RecipeOut) VRAMMatrixResponse {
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
	quantKey := strings.ToLower(strings.TrimSpace(req.Quantization))
	bytesFactor, ok := quantBytesPerParam[quantKey]
	nativeKV := quantKey == runtimes.Qwen4NativeKVProfile
	if nativeKV {
		bytesFactor = 2
	} else if !ok {
		quantKey = "int8"
		bytesFactor = 1.05
	}
	req.Quantization = quantKey

	weightsGB := roundTo(req.ModelParamsB*bytesFactor, 2)
	kvCacheGB := roundTo((float64(req.ContextLength)/1024.0)*float64(req.BatchSize)*(0.08+req.ModelParamsB*0.012), 2)
	runtimeOverheadGB := roundTo(req.ExtraOverheadGB+1.2, 2)
	if nativeKV && nativeKVRecipe != nil {
		weightsGB, kvCacheGB, runtimeOverheadGB = qwen4NativeKVMemory(*nativeKVRecipe, req.ContextLength, req.BatchSize, req.ExtraOverheadGB)
	}
	requiredVRAMGB := roundTo(weightsGB+kvCacheGB+runtimeOverheadGB, 2)
	diskExceeded := req.EstimatedDiskGB > DiskLimitGB

	tiersOut := make([]GPUTierEvaluation, 0, len(gpuTiers))
	safeAlts := make([]string, 0, len(gpuTiers))

	for _, tier := range gpuTiers {
		ratio := roundTo(requiredVRAMGB/tier.VRAMGB, 4)
		percent := roundTo(ratio*100.0, 1)
		headroom := roundTo(tier.VRAMGB-requiredVRAMGB, 2)

		var status, reason string
		switch {
		case nativeKV && (nativeKVRecipe == nil || !supportsQwen4NativeKVGPU(tier.GPUType)):
			status, reason = "blocked", "NVFP4 缓存档仅支持本款 Qwen4 vLLM 配方和 G4（RTX PRO 6000 Blackwell）显卡"
		case diskExceeded:
			status = "blocked"
			reason = fmt.Sprintf("预计磁盘占用 %.1f GB 超出协作笔记本安全上限 %.0f GB，已触发硬拦截", req.EstimatedDiskGB, DiskLimitGB)
		case requiredVRAMGB > tier.VRAMGB*VRAMHardLimitRatio:
			status = "blocked"
			reason = fmt.Sprintf("预计显存 %.2f GB 超出 %s 安全上限（%.1f / %.0f GB），存在爆显存风险，硬拦截",
				requiredVRAMGB, tier.GPUType, tier.VRAMGB*VRAMHardLimitRatio, tier.VRAMGB)
		case requiredVRAMGB > tier.VRAMGB*VRAMTightRatio:
			status = "tight"
			reason = fmt.Sprintf("显存占用率 %.1f%% 偏紧（剩余 %.2f GB），建议降低上下文或启用量化", percent, headroom)
			safeAlts = append(safeAlts, tier.GPUType)
		default:
			status = "safe"
			reason = fmt.Sprintf("显存充裕（占比 %.1f%%，余量 %.2f GB），可稳定运行", percent, headroom)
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
	case recommended != nil:
		advice = fmt.Sprintf("推荐优先选用「%s」显卡运行（预计显存 %.2f GB）。", *recommended, requiredVRAMGB)
	default:
		advice = fmt.Sprintf("预计显存需求 %.2f GB 已超出全部六档显卡上限（最高 96GB），请下调量化精度或缩减上下文。", requiredVRAMGB)
	}

	return VRAMMatrixResponse{
		Input:            req,
		RequiredVRAMGB:   requiredVRAMGB,
		Breakdown:        VRAMBreakdown{WeightsGB: weightsGB, KVCacheGB: kvCacheGB, RuntimeOverheadGB: runtimeOverheadGB},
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
	if rid := strings.TrimSpace(req.RecipeID); rid != "" {
		rec, err := s.GetRecipe(ctx, rid)
		if err != nil {
			return VRAMMatrixResponse{}, err
		}
		if req.ModelParamsB <= 0 && rec.ParamsB > 0 {
			req.ModelParamsB = rec.ParamsB
		}
		if strings.TrimSpace(req.Quantization) == "" && strings.TrimSpace(rec.DefaultQuant) != "" {
			req.Quantization = rec.DefaultQuant
		}
		if req.EstimatedDiskGB <= 0 && rec.EstimatedDiskGB > 0 {
			req.EstimatedDiskGB = rec.EstimatedDiskGB
		}
		if req.ContextLength <= 0 {
			if ctxLen := extractIntParamAny(nil, rec.WorkflowJSON, []string{"max_model_len", "ctx_size"}, 0); ctxLen > 0 {
				req.ContextLength = ctxLen
			}
		}
		if strings.EqualFold(strings.TrimSpace(req.Quantization), runtimes.Qwen4NativeKVProfile) && supportsQwen4NativeKVRecipe(rec, nil) {
			return evaluateVRAMMatrix(req, &rec), nil
		}
	}
	return EvaluateVRAMMatrix(req), nil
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
