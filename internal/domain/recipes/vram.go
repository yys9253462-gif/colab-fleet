// 包 recipes 的六档独立显卡显存与 195GB 磁盘防爆预检矩阵。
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
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const (
	// DiskLimitGB 为协作云卡安全磁盘空间上限。
	DiskLimitGB = 195.0
	// VRAMHardLimitRatio 为非预留池模型的显存硬拦截安全上限比例（92%）。
	VRAMHardLimitRatio = 0.92
	// VRAMTightRatio 为显存紧凑提示比例（78%）。
	VRAMTightRatio = 0.78
	// VLLMDefaultMemUtil 为 vLLM 引擎默认的整卡物理显存池占用比例（90%）。
	VLLMDefaultMemUtil = 0.90
	// Drama3PoolFraction 为 Fish Audio Drama 3（SGLang-Omni）整卡物理显存预占比例（62% + 20% = 82%）。
	Drama3PoolFraction = 0.82
	// SSHDiskSafetyBufferGB 为自有 SSH 主机扣除已用空间后额外预留的系统盘安全缓冲（10 GB）。
	SSHDiskSafetyBufferGB = 10.0
)

// GPUTierSpec 定义单档主流云端独立显卡的标称显存、真实物理可用显存、架构与官方基准参考费率。
// 硬件规格与参考费率唯一来源于 internal/infra/colab 的权威注册表，杜绝全仓重复硬编码。
type GPUTierSpec struct {
	GPUType      string  `json:"gpu_type"`
	Label        string  `json:"label"`
	VRAMGB       float64 `json:"vram_gb"`
	UsableVRAMGB float64 `json:"usable_vram_gb"`
	CUPerHour    float64 `json:"cu_per_hour"`
	Architecture string  `json:"architecture"`
}

type gpuTierDisplayMeta struct {
	label string
	arch  string
}

var gpuTierMetaByCanonical = map[string]gpuTierDisplayMeta{
	"T4-16GB":           {label: "NVIDIA T4（16GB 轻量入门档）", arch: "Turing"},
	"L4-24GB":           {label: "NVIDIA L4（24GB 均衡推理档）", arch: "Ada Lovelace"},
	"A100-40GB":         {label: "NVIDIA A100（40GB 专业主力档）", arch: "Ampere"},
	"A100-80GB":         {label: "NVIDIA A100（80GB 大显存训练推理档）", arch: "Ampere"},
	"H100-80GB":         {label: "NVIDIA H100（80GB 旗舰 FP8 加速档）", arch: "Hopper"},
	"G4-Blackwell-96GB": {label: "NVIDIA G4 Blackwell（96GB 超大显存档）", arch: "Blackwell"},
}

// DefaultGPUTiers 从包 A 唯一权威注册表 colab.AllCanonicalSpecs 派生六档标准云端 GPU 规格（含真机物理可用显存与权威费率）。
func DefaultGPUTiers() []GPUTierSpec {
	canonical := colab.AllCanonicalSpecs()
	out := make([]GPUTierSpec, 0, 6)
	for _, sp := range canonical {
		if sp.AcceleratorKind != colab.AcceleratorKindGPU {
			continue
		}
		meta := gpuTierMetaByCanonical[sp.CanonicalTier]
		label := meta.label
		if label == "" {
			label = sp.Label
		}
		arch := meta.arch
		if arch == "" {
			arch = sp.Accelerator
		}
		usable := sp.UsableVRAMGB
		if usable <= 0 {
			usable = sp.VRAMGB
		}
		out = append(out, GPUTierSpec{
			GPUType:      sp.CanonicalTier,
			Label:        label,
			VRAMGB:       sp.VRAMGB,
			UsableVRAMGB: usable,
			CUPerHour:    sp.CUPerHour,
			Architecture: arch,
		})
	}
	return out
}

// EffectiveNodeUsableVRAMGB 返回节点用于显存安全核算的有效物理可用显存（GiB）：
// 1）自有 SSH 主机直接信任节点实报总显存；
// 2）协作云卡在尚未经探针刷新仍为标称整数显存（如 16/24/40/80/96）时，按包 A 真机物理可用显存 UsableVRAMGB 自动收敛，
//
//	消除“标称放行 → 真卡 92% 悬崖报错”的口径错位。
func EffectiveNodeUsableVRAMGB(gpuType, sourceType string, reportedTotalGB float64) float64 {
	if !strings.EqualFold(strings.TrimSpace(sourceType), "ssh") {
		if sp, ok := colab.LookupGPUSpec(gpuType); ok && sp.AcceleratorKind == colab.AcceleratorKindGPU && sp.UsableVRAMGB > 0 {
			if reportedTotalGB <= 0 || reportedTotalGB > sp.UsableVRAMGB {
				return sp.UsableVRAMGB
			}
			return reportedTotalGB
		}
	}
	if reportedTotalGB > 0 {
		return reportedTotalGB
	}
	return colab.UsableVRAMForGPU(gpuType)
}

// quantBytesPerParam 为二进制 GiB/B 通用权重系数（消除十进制 GB 与二进制 GiB 混算造成的 +7.37% 系统性虚高）。
var quantBytesPerParam = map[string]float64{
	"fp16":         1.8626,
	"bf16":         1.8626,
	"fp8":          0.96,
	"int8":         0.96,
	"int4":         0.55,
	"awq":          0.55,
	"gptq":         0.55,
	"bitsandbytes": 0.55,
	"gguf_q4":      0.54,
	"nvfp4":        0.54,
	"mxfp4":        0.54,
}

func roundTo(v float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	return math.Round(v*pow) / pow
}

func resolveQuantBytesFactor(raw string) (float64, string) {
	q := strings.ToLower(strings.TrimSpace(raw))
	if q == "" {
		return 0.96, "int8"
	}
	if v, ok := quantBytesPerParam[q]; ok {
		return v, q
	}
	switch {
	case strings.Contains(q, "mxfp8"):
		return 0.96, "mxfp8"
	case strings.Contains(q, "mxfp4"):
		return 0.54, "mxfp4"
	case strings.Contains(q, "q8"):
		return 0.96, "q8_0"
	case strings.Contains(q, "q6"):
		return 0.78, "q6_k"
	case strings.Contains(q, "q5"):
		return 0.66, "q5_k_m"
	case strings.Contains(q, "q4"), strings.Contains(q, "iq4"):
		return 0.54, "gguf_q4"
	case strings.Contains(q, "q3"), strings.Contains(q, "iq3"):
		return 0.43, "q3_k_m"
	case strings.Contains(q, "q2"), strings.Contains(q, "iq2"):
		return 0.34, "q2_k"
	case strings.Contains(q, "iq1"):
		return 0.25, "iq1_s"
	case strings.Contains(q, "fp16"), strings.Contains(q, "bf16"), strings.Contains(q, "f16"):
		return 1.8626, "bf16"
	case strings.Contains(q, "nvfp4"):
		return 0.54, "nvfp4"
	case strings.Contains(q, "fp8"):
		return 0.96, "fp8"
	case strings.Contains(q, "bnb"), strings.Contains(q, "4bit"), strings.Contains(q, "int4"), strings.Contains(q, "awq"), strings.Contains(q, "gptq"):
		return 0.55, "int4"
	default:
		return 0.96, q
	}
}

// parseExplicitVLLMMemUtil 解析显式传入的 vLLM 显存预留池占比（仅接受合法范围 (0.05, 0.99]）。
func parseExplicitVLLMMemUtil(params, workflow map[string]any) (float64, bool) {
	if params != nil {
		if raw, ok := params["gpu_memory_utilization"]; ok && raw != nil {
			if f, okF := toFloat(raw); okF && !isNonFiniteFloat(f) && f > 0.05 && f <= 0.99 {
				return roundTo(f, 4), true
			}
		}
	}
	if workflow != nil {
		if raw, ok := workflow["gpu_memory_utilization"]; ok && raw != nil {
			if f, okF := toFloat(raw); okF && !isNonFiniteFloat(f) && f > 0.05 && f <= 0.99 {
				return roundTo(f, 4), true
			}
		}
	}
	return 0, false
}

// resolveVLLMMemUtil 返回 vLLM 生效的显存池占比（未配置时默认 0.90，与 vLLM 引擎默认参数一致）。
func resolveVLLMMemUtil(rec RecipeOut, params map[string]any) float64 {
	if util, ok := parseExplicitVLLMMemUtil(params, rec.WorkflowJSON); ok {
		return util
	}
	return VLLMDefaultMemUtil
}

// EstimateDynamicVRAMGB 以配方基线、当前量化和上下文估算单序列部署的基础显存（无目标卡切换时用于广场/默认展示）。
func EstimateDynamicVRAMGB(rec RecipeOut, params map[string]any) float64 {
	breakdown, _ := recipeMemoryForTargetVRAM(rec, params, 1, defaultExtraVRAMGB, 0)
	return breakdown.totalGB()
}

// EstimateDynamicVRAMGBForTarget 按目标节点真实物理可用显存（targetVRAMGB）估算模型显存，
// 准确反映多模态大模型在大卡上自动切换整卡直驻、FLUX-3 开启 9B 扩写及 Drama-3 82% 预占池。
func EstimateDynamicVRAMGBForTarget(rec RecipeOut, params map[string]any, targetVRAMGB float64) float64 {
	breakdown, _ := recipeMemoryForTargetVRAM(rec, params, 1, defaultExtraVRAMGB, targetVRAMGB)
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
		{"gpu_memory_utilization", req.GPUMemoryUtilization},
	} {
		if isNonFiniteFloat(item.val) {
			return fmt.Errorf("%w: 参数 %s 必须是有限数值（禁止 NaN 或 Inf）", ErrBadRequest, item.name)
		}
	}
	return nil
}

// buildMatrixRecipeParams 根据矩阵请求构造与部署/重配口径完全一致的参数字典。
func buildMatrixRecipeParams(rec RecipeOut, req VRAMMatrixRequest) map[string]any {
	contextKey, quantKey := memoryParamKeys(rec)
	quantVal := strings.TrimSpace(req.Quantization)
	if strings.TrimSpace(req.BasaltVariant) != "" && (quantKey == "basalt_variant" || quantVal == "") {
		quantVal = normalizeBasaltVariant(req.BasaltVariant)
	}
	if strings.TrimSpace(req.StrataVariant) != "" && (quantKey == "strata_variant" || quantVal == "") {
		quantVal = strings.TrimSpace(req.StrataVariant)
	}
	if strings.TrimSpace(req.QuantTag) != "" {
		if quantKey == "quant_tag" || quantVal == "" {
			quantVal = strings.TrimSpace(req.QuantTag)
		}
	}
	params := map[string]any{quantKey: quantVal}
	if contextKey != "max_num_seqs" && req.ContextLength > 0 {
		params[contextKey] = req.ContextLength
	}
	if strings.TrimSpace(req.QuantTag) != "" {
		params["quant_tag"] = strings.TrimSpace(req.QuantTag)
	}
	if strings.TrimSpace(req.StrataVariant) != "" {
		params["strata_variant"] = strings.TrimSpace(req.StrataVariant)
	}
	if req.MaxNumSeqs > 0 {
		params["max_num_seqs"] = req.MaxNumSeqs
	}
	if strings.TrimSpace(req.ModelID) != "" {
		params["model_id"] = strings.TrimSpace(req.ModelID)
	}
	if req.GPULayers != nil {
		params["gpu_layers"] = *req.GPULayers
	}
	if strings.TrimSpace(req.Resolution) != "" {
		params["resolution"] = strings.TrimSpace(req.Resolution)
	}
	if req.Frames > 0 {
		params["frames"] = req.Frames
	}
	if req.GPUMemoryUtilization > 0.05 && req.GPUMemoryUtilization <= 0.99 {
		params["gpu_memory_utilization"] = req.GPUMemoryUtilization
	}
	if strings.TrimSpace(req.KVCacheDtype) != "" {
		params["kv_cache_dtype"] = strings.ToLower(strings.TrimSpace(req.KVCacheDtype))
	}
	if strings.TrimSpace(req.UncensoredLoRA) != "" {
		params["uncensored_lora"] = strings.ToLower(strings.TrimSpace(req.UncensoredLoRA))
	}
	if strings.TrimSpace(req.VisionMode) != "" {
		vm := strings.ToLower(strings.TrimSpace(req.VisionMode))
		if isBasaltRecipe(rec) {
			vm = normalizeBasaltVisionMode(vm)
		}
		params["vision_mode"] = vm
	}
	if strings.TrimSpace(req.LowRAMMode) != "" {
		params["low_ram_mode"] = strings.ToLower(strings.TrimSpace(req.LowRAMMode))
	}
	if strings.TrimSpace(req.BasaltVariant) != "" {
		params["basalt_variant"] = normalizeBasaltVariant(req.BasaltVariant)
	}
	if strings.TrimSpace(req.BasaltDrafter) != "" {
		params["basalt_drafter"] = normalizeBasaltDrafter(req.BasaltDrafter)
	}
	if strings.TrimSpace(req.BasaltPLEIO) != "" {
		params["basalt_ple_io"] = normalizeBasaltPLEIO(req.BasaltPLEIO)
	}
	if strings.TrimSpace(req.KVCacheType) != "" {
		kv := strings.ToLower(strings.TrimSpace(req.KVCacheType))
		if isBasaltRecipe(rec) {
			kv = normalizeBasaltKVCache(kv)
		}
		params["kv_cache_type"] = kv
	}
	if strings.TrimSpace(req.ParallelSlots) != "" {
		params["parallel_slots"] = strings.TrimSpace(req.ParallelSlots)
	}
	if strings.TrimSpace(req.SpecMode) != "" {
		params["spec_mode"] = strings.ToLower(strings.TrimSpace(req.SpecMode))
	}
	if strings.TrimSpace(req.MMProj) != "" {
		params["mmproj"] = strings.ToLower(strings.TrimSpace(req.MMProj))
	}
	return params
}

// overlayMatrixRequestOnDeployment 将既有部署的生效运行参数作为基线，叠加矩阵请求中显式传入的变更字段，
// 确保重配预检与 lifecycle.go 原地重配 100% 同源，未修改字段绝不回落到配方默认值。
func overlayMatrixRequestOnDeployment(req VRAMMatrixRequest, rec RecipeOut, existing map[string]any) VRAMMatrixRequest {
	if len(existing) == 0 {
		return req
	}
	contextKey, quantKey := memoryParamKeys(rec)
	if strings.TrimSpace(req.ModelID) == "" {
		if m := strings.TrimSpace(toString(existing["model_id"])); m != "" {
			req.ModelID = m
		}
	}
	if req.ContextLength <= 0 && contextKey != "max_num_seqs" {
		if ctxVal := extractIntParam(existing, nil, contextKey, 0); ctxVal > 0 {
			req.ContextLength = ctxVal
		}
	}
	if strings.TrimSpace(req.BasaltVariant) == "" {
		if v := strings.TrimSpace(toString(existing["basalt_variant"])); v != "" {
			req.BasaltVariant = normalizeBasaltVariant(v)
		}
	}
	if strings.TrimSpace(req.StrataVariant) == "" {
		if v := strings.TrimSpace(toString(existing["strata_variant"])); v != "" {
			req.StrataVariant = v
		}
	}
	if strings.TrimSpace(req.QuantTag) == "" {
		if v := strings.TrimSpace(toString(existing["quant_tag"])); v != "" {
			req.QuantTag = v
		}
	}
	if strings.TrimSpace(req.Quantization) == "" {
		switch {
		case quantKey == "basalt_variant" && strings.TrimSpace(req.BasaltVariant) != "":
			req.Quantization = strings.TrimSpace(req.BasaltVariant)
		case quantKey == "strata_variant" && strings.TrimSpace(req.StrataVariant) != "":
			req.Quantization = strings.TrimSpace(req.StrataVariant)
		case quantKey == "quant_tag" && strings.TrimSpace(req.QuantTag) != "":
			req.Quantization = strings.TrimSpace(req.QuantTag)
		default:
			if v := strings.TrimSpace(toString(existing[quantKey])); v != "" {
				req.Quantization = v
			}
		}
	}
	if req.GPULayers == nil {
		if raw, ok := existing["gpu_layers"]; ok && raw != nil {
			if f, okF := toFloat(raw); okF && !isNonFiniteFloat(f) {
				v := int(f)
				req.GPULayers = &v
			}
		}
	}
	if strings.TrimSpace(req.Resolution) == "" {
		req.Resolution = strings.TrimSpace(toString(existing["resolution"]))
	}
	if req.Frames <= 0 {
		if f := extractIntParam(existing, nil, "frames", 0); f > 0 {
			req.Frames = f
		}
	}
	if req.MaxNumSeqs <= 0 {
		if ms := extractIntParam(existing, nil, "max_num_seqs", 0); ms > 0 {
			req.MaxNumSeqs = ms
		}
	}
	if req.GPUMemoryUtilization <= 0 {
		if u, ok := parseExplicitVLLMMemUtil(existing, nil); ok {
			req.GPUMemoryUtilization = u
		}
	}
	if strings.TrimSpace(req.KVCacheDtype) == "" {
		req.KVCacheDtype = strings.ToLower(strings.TrimSpace(toString(existing["kv_cache_dtype"])))
	}
	if strings.TrimSpace(req.KVCacheType) == "" {
		req.KVCacheType = strings.ToLower(strings.TrimSpace(toString(existing["kv_cache_type"])))
	}
	if strings.TrimSpace(req.ParallelSlots) == "" {
		if ps := strings.TrimSpace(toString(existing["parallel_slots"])); ps != "" {
			req.ParallelSlots = ps
		} else if mr := strings.TrimSpace(toString(existing["max_running"])); mr != "" {
			req.ParallelSlots = mr
		}
	}
	if strings.TrimSpace(req.UncensoredLoRA) == "" {
		req.UncensoredLoRA = strings.ToLower(strings.TrimSpace(toString(existing["uncensored_lora"])))
	}
	if strings.TrimSpace(req.VisionMode) == "" {
		req.VisionMode = strings.ToLower(strings.TrimSpace(toString(existing["vision_mode"])))
	}
	if strings.TrimSpace(req.LowRAMMode) == "" {
		req.LowRAMMode = strings.ToLower(strings.TrimSpace(toString(existing["low_ram_mode"])))
	}
	if strings.TrimSpace(req.BasaltDrafter) == "" {
		if v := strings.TrimSpace(toString(existing["basalt_drafter"])); v != "" {
			req.BasaltDrafter = normalizeBasaltDrafter(v)
		}
	}
	if strings.TrimSpace(req.BasaltPLEIO) == "" {
		if v := strings.TrimSpace(toString(existing["basalt_ple_io"])); v != "" {
			req.BasaltPLEIO = normalizeBasaltPLEIO(v)
		}
	}
	if strings.TrimSpace(req.SpecMode) == "" {
		req.SpecMode = strings.ToLower(strings.TrimSpace(toString(existing["spec_mode"])))
	}
	if strings.TrimSpace(req.MMProj) == "" {
		req.MMProj = strings.ToLower(strings.TrimSpace(toString(existing["mmproj"])))
	}
	return req
}

// checkGPUArchitectureBlock 统一裁定某显卡架构能否运行目标模型/量化组合（与部署/重配门禁、矩阵与单节点容量同源）：
// 硬件架构拦截一律不可被 force_override 绕过，返回非空中文阻断原因。
func checkGPUArchitectureBlock(gpuType string, rec *RecipeOut, params map[string]any, targetModel string, isVLLMEngine bool, quant string) string {
	isBasalt := (rec != nil && isBasaltRecipe(*rec)) || strings.Contains(strings.ToLower(strings.TrimSpace(targetModel)), "-basalt")
	if isBasalt && !supportsBasaltSM120GPU(gpuType) {
		return fmt.Sprintf("Basalt 引擎仅支持 NVIDIA SM120/SM121 Blackwell 架构（G4-Blackwell-96GB / RTX PRO 6000 / RTX 50 系列，compute_cap >= 12.0，不支持数据中心 SM100/SM103 如 B100/B200/B300/GB200/GB300/B40），当前显卡 %s 架构不兼容，不可强制覆盖", gpuType)
	}

	cleanQuant := strings.TrimSpace(quant)
	nativeKV := strings.EqualFold(cleanQuant, runtimes.Qwen4NativeKVProfile)
	if nativeKV {
		supportedModel := false
		if rec != nil {
			supportedModel = strings.EqualFold(memoryProfileRepo(*rec, params), runtimes.Qwen4NativeKVModel)
		} else {
			supportedModel = strings.EqualFold(strings.TrimSpace(targetModel), runtimes.Qwen4NativeKVModel)
		}
		if !supportedModel || !supportsQwen4NativeKVGPU(gpuType) {
			return fmt.Sprintf("NVFP4 缓存档仅支持 %s 的 vLLM 配方和 G4（RTX PRO 6000 Blackwell）显卡", runtimes.Qwen4NativeKVModel)
		}
	}

	drama3Blocked := false
	if rec != nil {
		drama3Blocked = isDrama3SM80Only(*rec, params)
	} else {
		drama3Blocked = isDrama3ModelName(targetModel)
	}
	if drama3Blocked && isBelowSM80GPU(gpuType) {
		return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持 Fish Audio Drama 3 INT4（GPTQ-Marlin 需 Compute Capability >= 8.0），请更换算力 >= 8.0 且显存充足的显卡（如 A100-80GB / G4-Blackwell-96GB）", gpuType)
	}
	if rec != nil && isStrataRecipe(*rec) && isBelowSM80GPU(gpuType) {
		return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0 且系统内存不足）硬件不支持 Strata 稀疏专家引擎（需 Ampere sm_80 及以上显卡与充足主机内存），请更换 L4-24GB / A100 / H100 / G4 显卡", gpuType)
	}

	quantTag := ""
	kvDtype := ""
	if rec != nil {
		quantTag = strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "quant_tag", ""))
		kvDtype = strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "kv_cache_dtype", "")))
	} else if params != nil {
		quantTag = strings.TrimSpace(toString(params["quant_tag"]))
		kvDtype = strings.ToLower(strings.TrimSpace(toString(params["kv_cache_dtype"])))
	}
	if isVLLMEngine && kvDtype == "nvfp4" && !supportsBlackwellNVFP4GPU(gpuType) {
		return fmt.Sprintf("显卡架构不兼容拦截：%s 非 Blackwell 架构，硬件不支持 vLLM NVFP4 键值缓存（请切换 FP8 键值缓存、原精度或改用 G4-Blackwell-96GB）", gpuType)
	}
	allQuantLow := strings.ToLower(cleanQuant + " " + quantTag + " " + targetModel)
	if (strings.Contains(allQuantLow, "nvfp4") || isNativeNVFP4Repo(targetModel)) && !supportsBlackwellNVFP4GPU(gpuType) {
		return fmt.Sprintf("显卡架构不兼容拦截：%s 非 Blackwell 架构，硬件不支持 NVFP4 量化格式（L4/A100/H100 请改选 INT8-convrot / FP8 / GGUF Q4/IQ4 档位）", gpuType)
	}
	if isBelowSM80GPU(gpuType) {
		// 顶层拦截全部 SGLang Omni / vLLM Omni 高并发语音配方（无论 FP8 还是 BF16），
		// 与远端 multimodal_audio_setup.sh 的 Compute Capability >= 8.0 硬拦截完全对齐，彻底堵死 T4 漏放行。
		var wf map[string]any
		if rec != nil {
			wf = rec.WorkflowJSON
		}
		audioBackend := strings.ToLower(strings.TrimSpace(extractStringParam(params, wf, "audio_backend", "")))
		if isSGLangOmniPipelineOrModel(targetModel, params, wf) || audioBackend == "sglang-omni" || audioBackend == "vllm-omni" {
			return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持 SGLang Omni / vLLM Omni 高并发语音引擎（需 Compute Capability >= 8.0），请换用 L4-24GB/A100/G4 显卡或改选 T4 兼容档位", gpuType)
		}
		if isVLLMEngine {
			if kvDtype == "fp8" {
				return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持 vLLM FP8 键值缓存，请改用 auto 原精度或换用 L4-24GB/A100/G4 显卡", gpuType)
			}
			if isNativeFP8Repo(targetModel) {
				return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持原生 FP8 模型「%s」，建议改选 GGUF 量化模型或换用 L4-24GB/A100/G4 显卡", gpuType, targetModel)
			}
			if strings.EqualFold(cleanQuant, "fp8") {
				return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持 vLLM FP8 量化（且新版 vLLM 已移除 bitsandbytes 降级路径），建议改选 GGUF 量化模型、切换 fp16 精度或换用 L4-24GB/A100/G4 显卡", gpuType)
			}
		} else if rec != nil && ResolveAdapter(*rec).EngineKind() == string(catalog.EngineDiffusersImage) {
			effectiveQuant := ""
			if params != nil {
				effectiveQuant = strings.TrimSpace(toString(params["quant_tag"]))
			}
			if effectiveQuant == "" {
				effectiveQuant = cleanQuant
			}
			defaultQuant := extractStringParam(nil, rec.WorkflowJSON, "quant_tag", rec.DefaultQuant)
			if effectiveQuant == "" {
				effectiveQuant = defaultQuant
			}
			route, hasRoute := resolveImageQuantRouteByID(rec.ID, defaultQuant, effectiveQuant)
			effectiveLow := strings.ToLower(effectiveQuant)
			if (hasRoute && route.RequiresFP8GPU) || strings.Contains(effectiveLow, "fp8") {
				displayQuant := effectiveQuant
				if displayQuant == "" {
					displayQuant = "fp8"
				}
				return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持当前生图量化路线「%s」依赖的 FP8 加速或混合精度内核，请换用 L4-24GB/A100/G4 显卡或改选 BF16/FP16 兼容档位", gpuType, displayQuant)
			}
		} else if rec != nil && ResolveAdapter(*rec).EngineKind() == string(catalog.EngineDiffusersVideo) {
			effectiveQuant := ""
			if params != nil {
				effectiveQuant = strings.TrimSpace(toString(params["quant_tag"]))
			}
			if effectiveQuant == "" {
				effectiveQuant = cleanQuant
			}
			defaultQuant := extractStringParam(nil, rec.WorkflowJSON, "quant_tag", rec.DefaultQuant)
			if effectiveQuant == "" {
				effectiveQuant = defaultQuant
			}
			route, hasRoute := resolveVideoQuantRouteByID(rec.ID, defaultQuant, effectiveQuant)
			if (hasRoute && route.RequiresFP8GPU) || isVideoFP8QuantTag(effectiveQuant) {
				displayQuant := effectiveQuant
				if displayQuant == "" {
					displayQuant = "fp8"
				}
				return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持当前视频量化路线「%s」依赖的 FP8 加速内核，请换用 L4-24GB/A100/G4 显卡或改选 BF16/FP16 兼容档位", gpuType, displayQuant)
			}
		} else if isVideoFP8QuantTag(cleanQuant) || isVideoFP8QuantTag(quantTag) {
			if strings.Contains(strings.ToLower(targetModel), "-fp8") ||
				strings.EqualFold(cleanQuant, "fp8_4step") || strings.EqualFold(quantTag, "fp8_4step") ||
				strings.EqualFold(cleanQuant, "fp8_cfg_distilled") || strings.EqualFold(quantTag, "fp8_cfg_distilled") ||
				strings.EqualFold(cleanQuant, "fp8_distilled_8step") || strings.EqualFold(quantTag, "fp8_distilled_8step") {
				return fmt.Sprintf("显卡架构不兼容拦截：%s（算力 < 8.0）硬件不支持 FP8 加速内核，请换用 L4-24GB/A100/G4 显卡或改选 T4 兼容档位", gpuType)
			}
		}
	}
	return ""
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
	if isNonFiniteFloat(req.GPUMemoryUtilization) {
		req.GPUMemoryUtilization = 0
	}
	userSpecifiedDisk := req.EstimatedDiskGB > 0
	if rec != nil {
		defaultCtx, defaultQuant := recipeMemoryDefaults(*rec)
		if req.ContextLength <= 0 {
			req.ContextLength = defaultCtx
		}
		if strings.TrimSpace(req.Quantization) == "" {
			switch {
			case strings.TrimSpace(req.BasaltVariant) != "":
				req.Quantization = normalizeBasaltVariant(req.BasaltVariant)
			case strings.TrimSpace(req.StrataVariant) != "":
				req.Quantization = strings.TrimSpace(req.StrataVariant)
			case strings.TrimSpace(req.QuantTag) != "":
				req.Quantization = strings.TrimSpace(req.QuantTag)
			default:
				req.Quantization = defaultQuant
			}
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
	// P2-3：允许前端传入四舍五入后的近似参数量（±0.5B 容差）仍命中配方基线，防止误跌入文本通用公式。
	useRecipeBaseline := rec != nil && (rec.ParamsB <= 0 || math.Abs(req.ModelParamsB-rec.ParamsB) <= 0.5)
	var recipeParams map[string]any
	var targetModel string
	var isVLLMEngine bool
	vllmUtil := VLLMDefaultMemUtil
	hasExplicitVLLMUtil := false
	if req.GPUMemoryUtilization > 0.05 && req.GPUMemoryUtilization <= 0.99 {
		vllmUtil = roundTo(req.GPUMemoryUtilization, 4)
		hasExplicitVLLMUtil = true
	}

	if useRecipeBaseline {
		recipeParams = buildMatrixRecipeParams(*rec, req)
		breakdown, basis = recipeMemoryForTargetVRAM(*rec, recipeParams, req.BatchSize, req.ExtraOverheadGB, 0)
		if !userSpecifiedDisk {
			req.EstimatedDiskGB = estimateRequiredDiskGB(*rec, recipeParams)
		}
		targetModel = resolveModelName(*rec, recipeParams)
		isVLLMEngine = ResolveAdapter(*rec).EngineKind() == string(catalog.EngineVLLM)
		if isVLLMEngine {
			if explicitUtil, ok := parseExplicitVLLMMemUtil(recipeParams, rec.WorkflowJSON); ok {
				vllmUtil = explicitUtil
				hasExplicitVLLMUtil = true
			} else {
				vllmUtil = VLLMDefaultMemUtil
				hasExplicitVLLMUtil = false
			}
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
		} else {
			isVLLMEngine = !strings.Contains(strings.ToLower(targetModel), "gguf")
		}
	}
	requiredVRAMGB := breakdown.totalGB()
	isStrataEngine := useRecipeBaseline && rec != nil && isStrataRecipe(*rec)
	isBasaltEngine := useRecipeBaseline && rec != nil && isBasaltRecipe(*rec)
	var diskBreakdown *DiskBreakdown
	var requiredRAMGB, lowRAMMinGB float64
	var ramModeUsed string
	if isStrataEngine {
		dbk, _ := strataDiskBreakdown(*rec, recipeParams)
		diskBreakdown = &dbk
		minRAM, lowMin := strataRAMFloorBounds(*rec, recipeParams)
		lowRAMMinGB = lowMin
		lowMode := strings.ToLower(strings.TrimSpace(extractStringParam(recipeParams, rec.WorkflowJSON, "low_ram_mode", "auto")))
		if lowMode == "on" {
			requiredRAMGB = lowMin
			ramModeUsed = "low_ram"
		} else {
			requiredRAMGB = minRAM
			ramModeUsed = "resident"
		}
	} else if isBasaltEngine {
		dbk, _ := basaltDiskBreakdown(*rec, recipeParams)
		diskBreakdown = &dbk
		requiredRAMGB, lowRAMMinGB, ramModeUsed = basaltRAMRequirement(*rec, recipeParams)
	}
	diskExceeded := req.EstimatedDiskGB > DiskLimitGB

	tiers := DefaultGPUTiers()
	tiersOut := make([]GPUTierEvaluation, 0, len(tiers))
	safeAlts := make([]string, 0, len(tiers))
	strataResidentAlts := make([]string, 0, len(tiers))

	for _, tier := range tiers {
		usableVRAM := tier.UsableVRAMGB
		if usableVRAM <= 0 {
			usableVRAM = tier.VRAMGB
		}
		tierRequired := requiredVRAMGB
		if useRecipeBaseline && rec != nil {
			tierBreakdown, _ := recipeMemoryForTargetVRAM(*rec, recipeParams, req.BatchSize, req.ExtraOverheadGB, usableVRAM)
			tierRequired = tierBreakdown.totalGB()
		}
		ratio := roundTo(tierRequired/usableVRAM, 4)
		percent := roundTo(ratio*100.0, 1)
		headroom := roundTo(usableVRAM-tierRequired, 2)

		limitRatio := VRAMHardLimitRatio
		limitLabel := "92% 安全上限"
		if isVLLMEngine {
			if hasExplicitVLLMUtil {
				limitRatio = vllmUtil
				limitLabel = fmt.Sprintf("vLLM %.0f%% 显存池上限", vllmUtil*100.0)
			} else {
				// 空卡未显式指定 gpu_memory_utilization 时与实际部署门禁（node_selection.go）严格对齐至 92% 安全线，
				// 90%~92% 紧凑区间标为 tight（动态可扩展缓存引擎满额利用空闲显存，旧版静态池引擎自动提池至 0.95），消除前后端口径分裂。
				limitRatio = VRAMHardLimitRatio
				limitLabel = "空卡 vLLM 92% 安全上限（动态引擎满额利用空闲显存，旧版自动提池至 0.95）"
			}
		}
		safeLimit := usableVRAM * limitRatio
		archBlock := checkGPUArchitectureBlock(tier.GPUType, rec, recipeParams, targetModel, isVLLMEngine, req.Quantization)

		typicalRAM := colab.UsableRAMForGPU(tier.GPUType)
		var ramPercent float64
		var ramBlocked bool
		var ramReason string
		var tierStrataRAM strataRAMEval
		var tierDiskBlocked bool
		var tierDiskLimit float64
		if isStrataEngine {
			tierStrataRAM = resolveStrataRAMRequirement(*rec, recipeParams, typicalRAM)
			ramBlocked = tierStrataRAM.Blocked
			ramReason = tierStrataRAM.Reason
			if typicalRAM > 0 && tierStrataRAM.RequiredRAMGB > 0 {
				ramPercent = roundTo((tierStrataRAM.RequiredRAMGB/typicalRAM)*100.0, 1)
			}
			tierDiskLimit = maxFloat(0, colab.UsableDiskForGPU(tier.GPUType)-strataColabSystemDiskReserveGB)
			if tierDiskLimit > 0 && req.EstimatedDiskGB > tierDiskLimit {
				tierDiskBlocked = true
			}
		}

		var status, reason string
		switch {
		case archBlock != "":
			status, reason = "blocked", archBlock
		case diskExceeded:
			status = "blocked"
			reason = fmt.Sprintf("预计磁盘占用 %.1f GB 超出协作笔记本安全上限 %.0f GB，已触发硬拦截", req.EstimatedDiskGB, DiskLimitGB)
		case tierDiskBlocked:
			status = "blocked"
			reason = fmt.Sprintf("Strata 预计磁盘 %.1f GB 超出 %s 扣除系统占位后的可用磁盘上限 %.1f GB，硬拦截", req.EstimatedDiskGB, tier.GPUType, tierDiskLimit)
		case ramBlocked:
			status = "blocked"
			reason = ramReason
		case tierRequired > safeLimit:
			status = "blocked"
			reason = fmt.Sprintf("预计显存 %.2f GB 超出 %s 真机物理%s（%.2f / %.2f GiB），存在爆显存风险，硬拦截",
				tierRequired, tier.GPUType, limitLabel, safeLimit, usableVRAM)
		case isStrataEngine && tierStrataRAM.AutoSwitched:
			status = "tight"
			reason = fmt.Sprintf("显存热专家池占用 %.1f%%（%.2f / %.2f GiB），%s", percent, tierRequired, usableVRAM, ramReason)
			safeAlts = append(safeAlts, tier.GPUType)
		case isVLLMEngine && !hasExplicitVLLMUtil && tierRequired > usableVRAM*VLLMDefaultMemUtil:
			status = "tight"
			reason = fmt.Sprintf("真机物理显存占用率 %.1f%% 处于空卡紧凑区（90%%~92%%，剩余 %.2f / %.2f GiB），动态可扩展缓存引擎将自动满额利用空闲显存，旧版静态池引擎将自动提池至 0.95", percent, headroom, usableVRAM)
			safeAlts = append(safeAlts, tier.GPUType)
		case tierRequired > usableVRAM*VRAMTightRatio:
			status = "tight"
			reason = fmt.Sprintf("真机物理显存占用率 %.1f%% 偏紧（剩余 %.2f / %.2f GiB），建议降低上下文或启用量化", percent, headroom, usableVRAM)
			safeAlts = append(safeAlts, tier.GPUType)
			if isStrataEngine && !tierStrataRAM.AutoSwitched {
				strataResidentAlts = append(strataResidentAlts, tier.GPUType)
			}
		default:
			status = "safe"
			reason = fmt.Sprintf("预计占真机空卡显存 %.1f%%，低于%s（%.2f GiB），卡上剩余 %.2f GiB", percent, limitLabel, safeLimit, headroom)
			safeAlts = append(safeAlts, tier.GPUType)
			if isStrataEngine && !tierStrataRAM.AutoSwitched {
				strataResidentAlts = append(strataResidentAlts, tier.GPUType)
			}
		}

		eval := GPUTierEvaluation{
			GPUType:      tier.GPUType,
			Label:        tier.Label,
			Architecture: tier.Architecture,
			VRAMGB:       tier.VRAMGB,
			UsableVRAMGB: usableVRAM,
			CUPerHour:    tier.CUPerHour,
			VRAMRatio:    ratio,
			VRAMPercent:  percent,
			HeadroomGB:   headroom,
			Status:       status,
			Reason:       reason,
		}
		if isStrataEngine {
			eval.TypicalRAMGB = typicalRAM
			eval.RAMPercent = ramPercent
			eval.RAMBlocked = ramBlocked
			eval.RAMReason = ramReason
		}
		tiersOut = append(tiersOut, eval)
	}

	var recommended *string
	if isStrataEngine && len(strataResidentAlts) > 0 {
		first := strataResidentAlts[0]
		recommended = &first
	} else if len(safeAlts) > 0 {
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
		advice = fmt.Sprintf("预计显存需求 %.2f GB 已超出全部六档显卡真机物理上限（最高 95.59 GiB），请下调量化精度或缩减上下文。", requiredVRAMGB)
	}

	switch basis {
	case "architecture":
		advice += " 已按模型的注意力结构计算 KV 缓存，并以实测权重校准显存。"
	case "recipe_baseline":
		advice += " 采用配方基线；多模态按目标卡直驻/卸载双态核算，缺少完整架构资料时按保守值测算。"
	default:
		advice += " 采用参数量和二进制量化档位的通用估算。"
	}

	return VRAMMatrixResponse{
		Input:            req,
		EstimateBasis:    basis,
		RequiredVRAMGB:   requiredVRAMGB,
		Breakdown:        breakdown,
		RequiredRAMGB:    requiredRAMGB,
		LowRAMMinGB:      lowRAMMinGB,
		RAMModeUsed:      ramModeUsed,
		DiskBreakdown:    diskBreakdown,
		DiskLimitGB:      DiskLimitGB,
		EstimatedDiskGB:  req.EstimatedDiskGB,
		DiskExceeded:     diskExceeded,
		RecommendedGPU:   recommended,
		SafeAlternatives: safeAlts,
		Advice:           advice,
		Tiers:            tiersOut,
	}
}

// EvaluateVRAMMatrixWithRecipe 支持按可选 recipe_id 自动补齐参数量、量化精度、上下文与磁盘占用后再核算六档显存矩阵；
// 当传入 reconfigure_deployment_id 时，先加载该部署既有生效运行参数作为基线再叠加请求显式字段，与原地重配 100% 同源。
func (s *Service) EvaluateVRAMMatrixWithRecipe(ctx context.Context, req VRAMMatrixRequest) (VRAMMatrixResponse, error) {
	if err := validateVRAMMatrixNumbers(req); err != nil {
		return VRAMMatrixResponse{}, err
	}
	req.RecipeID = strings.TrimSpace(req.RecipeID)
	req.ReconfigureDeploymentID = strings.TrimSpace(req.ReconfigureDeploymentID)
	var existingDepParams map[string]any
	if req.ReconfigureDeploymentID != "" {
		mode := s.currentMode(ctx)
		var rid, paramsJSON string
		err := s.store.Reader().QueryRowContext(ctx, "SELECT recipe_id, COALESCE(params_json, '{}') FROM recipe_deployments WHERE id = ? AND mode = ?", req.ReconfigureDeploymentID, mode).Scan(&rid, &paramsJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return VRAMMatrixResponse{}, ErrNotFound
		}
		if err != nil {
			return VRAMMatrixResponse{}, err
		}
		rid = strings.TrimSpace(rid)
		if req.RecipeID == "" {
			req.RecipeID = rid
		} else if req.RecipeID != rid {
			return VRAMMatrixResponse{}, fmt.Errorf("%w: 重配部署与所选配方不匹配", ErrBadRequest)
		}
		_ = json.Unmarshal([]byte(paramsJSON), &existingDepParams)
	}
	var recipe *RecipeOut
	if req.RecipeID != "" {
		rec, err := s.GetRecipe(ctx, req.RecipeID)
		if err != nil {
			return VRAMMatrixResponse{}, err
		}
		recipe = &rec
		if len(existingDepParams) > 0 {
			req = overlayMatrixRequestOnDeployment(req, rec, existingDepParams)
		}
	}
	resp := evaluateMemoryMatrix(req, recipe)
	return s.withNodeCapacities(ctx, req, recipe, resp)
}

// SafeAlternatives 返回满足真机物理显存（92% 安全线）与磁盘安全上限的规范显卡档位清单。
func SafeAlternatives(requiredVRAMGB, requiredDiskGB float64) []string {
	if requiredDiskGB > DiskLimitGB {
		return []string{}
	}
	tiers := DefaultGPUTiers()
	out := make([]string, 0, len(tiers))
	for _, tier := range tiers {
		usable := tier.UsableVRAMGB
		if usable <= 0 {
			usable = tier.VRAMGB
		}
		if requiredVRAMGB <= usable*VRAMHardLimitRatio {
			out = append(out, tier.GPUType)
		}
	}
	return out
}
