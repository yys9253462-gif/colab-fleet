// 包 recipes 的四大推理引擎部署适配器（vLLM / GGUF / Diffusers / Audio）与三模态客户端接入模板生成器。
package recipes

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// DeployAdapter 定义各推理引擎将模型配方与用户参数渲染为远端启动脚本的标准接口。
type DeployAdapter interface {
	EngineKind() string
	RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error)
}

// VLLMAdapter 负责 vLLM 大语言推理引擎脚本渲染。
type VLLMAdapter struct{}

// EngineKind 返回适配器对应的引擎标识。
func (VLLMAdapter) EngineKind() string { return string(catalog.EngineVLLM) }

// RenderScript 生成 vLLM 高速安装、架构预检、PTX 自愈与动态解析器启动脚本。
func (VLLMAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (VLLMAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (VLLMAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	modelID := resolveModelName(recipe, mergedParams)
	defaultModelID := resolveModelName(recipe, nil)
	port := extractPort(mergedParams, recipe.WorkflowJSON, 8000)
	maxLen := extractIntParam(mergedParams, recipe.WorkflowJSON, "max_model_len", 16384)
	quant := extractStringParam(mergedParams, recipe.WorkflowJSON, "quantization", recipe.DefaultQuant)
	if isNativeNonBNBINT4Repo(modelID) && strings.EqualFold(quant, "int4") {
		// 非 bitsandbytes 原生 INT4 预量化仓库由 vLLM 自动识别 config.json，不得强注 bitsandbytes 与 REQUIRE_BNB=1。
		quant = ""
	}
	pkgs := extractStringSlice(recipe.WorkflowJSON, "packages")
	// 若用户基于内置配方覆盖了不同的 model_id 且未显式指定解析器，则不沿用旧模型的预设解析器，交由启动器按新模型自动探测。
	wfForParser := recipe.WorkflowJSON
	if recipe.Builtin && defaultModelID != "" && !strings.EqualFold(modelID, defaultModelID) {
		wfForParser = nil
	}
	toolParser := extractStringParam(mergedParams, wfForParser, "tool_call_parser", "")
	reasoningParser := extractStringParam(mergedParams, wfForParser, "reasoning_parser", "")
	specDraftNMax, err := parseLlamaSpecDraftNMax(mergedParams, recipe.WorkflowJSON)
	if err != nil {
		return "", err
	}
	visionMode := strings.ToLower(strings.TrimSpace(extractStringParam(mergedParams, recipe.WorkflowJSON, "vision_mode", "")))
	trustRemote := extractBoolParam(recipe.WorkflowJSON, "trust_remote_code")
	if visionMode == "on" && !runtimes.IsVerifiedQwen4VisionRepo(modelID) && !trustRemote {
		return "", fmt.Errorf("%w: 模型仓库 %s 不在已核验的 Qwen4 原生视觉白名单内，禁止开启 vision_mode", ErrBadRequest, modelID)
	}
	explicitMemUtil, hasExplicitMemUtil := parseExplicitVLLMMemUtil(mergedParams, recipe.WorkflowJSON)
	autoMemUtilFallback := 0.0
	if !hasExplicitMemUtil {
		if autoUtil, ok := parseAutoTightVLLMMemUtil(mergedParams); ok {
			autoMemUtilFallback = autoUtil
		}
	}
	specMode := strings.ToLower(strings.TrimSpace(extractStringParam(mergedParams, recipe.WorkflowJSON, "spec_mode", "")))
	specDraftModel := ""
	if specMode == "dflash" {
		draftRepo, _, _, okDraft := runtimes.LookupVLLMDFlashAssistant(modelID, quant)
		if !okDraft {
			return "", fmt.Errorf("%w: 模型仓库 %s 不在受审官方 DFlash-2 草稿白名单内，禁止开启 spec_mode=dflash", ErrBadRequest, modelID)
		}
		specDraftModel = draftRepo
	}
	return runtimes.RenderVLLMLauncher(runtimes.VLLMParams{
		CardStart:            started,
		ModelID:              modelID,
		Port:                 port,
		MaxModelLen:          maxLen,
		SelectedQuant:        quant,
		Packages:             pkgs,
		HFEndpoint:           hfEndpoint,
		HFToken:              hfToken,
		ToolCallParser:       toolParser,
		ReasoningParser:      reasoningParser,
		TrustRemoteCode:      trustRemote,
		EstimatedDiskGB:      estimateRequiredDiskGB(recipe, mergedParams),
		KVCacheDtype:         extractStringParam(mergedParams, recipe.WorkflowJSON, "kv_cache_dtype", ""),
		SpecMode:             specMode,
		SpecDraftNMax:        specDraftNMax,
		SpecDraftModel:       specDraftModel,
		FlashInferAutotune:   extractStringParam(mergedParams, recipe.WorkflowJSON, "flashinfer_autotune", ""),
		MaxNumSeqs:           extractIntParam(mergedParams, recipe.WorkflowJSON, "max_num_seqs", 0),
		MoEBackend:           extractStringParam(mergedParams, recipe.WorkflowJSON, "moe_backend", ""),
		VisionMode:           visionMode,
		GPUMemoryUtilization: explicitMemUtil,
		AutoMemUtilFallback:  autoMemUtilFallback,
	})
}

// GGUFAdapter 负责 llama-server GGUF 量化推理引擎脚本渲染。
type GGUFAdapter struct{}

// EngineKind 返回适配器对应的引擎标识。
func (GGUFAdapter) EngineKind() string { return string(catalog.EngineLlamaServer) }

// RenderScript 生成原生 CUDA llama-server 自动安装、智能选片与 --reasoning-format 自动识别启动脚本。
func (GGUFAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (GGUFAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (GGUFAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	modelID := resolveModelName(recipe, mergedParams)
	port := extractPort(mergedParams, recipe.WorkflowJSON, 8000)
	quantTag := extractStringParam(mergedParams, recipe.WorkflowJSON, "quant_tag", "Q4_K_M")
	ctxSize := extractIntParam(mergedParams, recipe.WorkflowJSON, "ctx_size", 16384)
	// BUG-V2-10：同时兼容 ngl 与内置清单中使用的 gpu_layers 参数名
	ngl := extractIntParamAny(mergedParams, recipe.WorkflowJSON, []string{"ngl", "gpu_layers"}, 99)
	parallelSlots, err := parseLlamaParallelSlots(mergedParams, recipe.WorkflowJSON)
	if err != nil {
		return "", err
	}
	reasoningBudget, err := parseLlamaReasoningBudget(mergedParams, recipe.WorkflowJSON)
	if err != nil {
		return "", err
	}
	specDraftNMax, err := parseLlamaSpecDraftNMax(mergedParams, recipe.WorkflowJSON)
	if err != nil {
		return "", err
	}
	return runtimes.RenderLlamaLauncher(runtimes.LlamaParams{
		CardStart:       started,
		ModelID:         modelID,
		QuantTag:        quantTag,
		CtxSize:         ctxSize,
		NGL:             ngl,
		Port:            port,
		HFEndpoint:      hfEndpoint,
		HFToken:         hfToken,
		ChatTemplate:    extractStringParam(mergedParams, recipe.WorkflowJSON, "chat_template", ""),
		DisableJinja:    extractBoolParam(mergedParams, "disable_jinja") || extractBoolParam(recipe.WorkflowJSON, "disable_jinja"),
		EstimatedDiskGB: estimateRequiredDiskGB(recipe, mergedParams),
		ParallelSlots:   parallelSlots,
		FlashAttn:       extractStringParam(mergedParams, recipe.WorkflowJSON, "flash_attn", ""),
		ReasoningFormat: extractStringParam(mergedParams, recipe.WorkflowJSON, "reasoning_format", ""),
		ReasoningEffort: extractStringParam(mergedParams, recipe.WorkflowJSON, "reasoning_effort", ""),
		ReasoningBudget: reasoningBudget,
		KVCacheType:     extractStringParam(mergedParams, recipe.WorkflowJSON, "kv_cache_type", ""),
		SpecDFlash:      extractStringParam(mergedParams, recipe.WorkflowJSON, "spec_dflash", ""),
		SpecMode:        extractStringParam(mergedParams, recipe.WorkflowJSON, "spec_mode", ""),
		SpecDraftNMax:   specDraftNMax,
		NCPUMoE:         extractStringParam(mergedParams, recipe.WorkflowJSON, "n_cpu_moe", ""),
		TotalLayers:     modelTotalLayers(strings.ToLower(strings.TrimSpace(modelID))),
		HostOffloadMiB:  modelGGUFHostOffloadMiB(recipe, mergedParams, quantTag),
		MMProj:          extractStringParam(mergedParams, recipe.WorkflowJSON, "mmproj", ""),
		UncensoredLoRA:  extractStringParam(mergedParams, recipe.WorkflowJSON, "uncensored_lora", ""),
	})
}

// StrataAdapter 负责 Strata 稀疏大专家推理引擎安全部署脚本渲染。
type StrataAdapter struct{}

// EngineKind 返回适配器对应的引擎标识。
func (StrataAdapter) EngineKind() string { return string(catalog.EngineStrata) }

// RenderScript 生成锁版本安全 Strata 无头远端启动脚本。
func (StrataAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (StrataAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (StrataAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	modelID := resolveModelName(recipe, mergedParams)
	port := extractPort(mergedParams, recipe.WorkflowJSON, 8000)
	ctxSize := extractIntParam(mergedParams, recipe.WorkflowJSON, "ctx_size", 32768)
	minRAM, lowRAMMin := strataRAMFloorBounds(recipe, mergedParams)
	return runtimes.RenderStrataLauncher(runtimes.StrataParams{
		CardStart:       started,
		ModelID:         modelID,
		ModelAlias:      modelID,
		Family:          extractStringParam(mergedParams, recipe.WorkflowJSON, "strata_family", ""),
		Variant:         extractStringParam(mergedParams, recipe.WorkflowJSON, "strata_variant", recipe.DefaultQuant),
		CompanionRepo:   extractStringParam(mergedParams, recipe.WorkflowJSON, "companion_repo", ""),
		Port:            port,
		CtxSize:         ctxSize,
		ParallelSlots:   parseStrataParallelSlots(mergedParams, recipe.WorkflowJSON),
		KVCacheType:     extractStringParam(mergedParams, recipe.WorkflowJSON, "kv_cache_type", ""),
		LowRAMMode:      extractStringParam(mergedParams, recipe.WorkflowJSON, "low_ram_mode", "auto"),
		SpecMode:        extractStringParam(mergedParams, recipe.WorkflowJSON, "spec_mode", "auto"),
		VisionMode:      extractStringParam(mergedParams, recipe.WorkflowJSON, "vision_mode", "off"),
		MinRAMGB:        minRAM,
		LowRAMMinGB:     lowRAMMin,
		EstimatedDiskGB: estimateRequiredDiskGB(recipe, mergedParams),
		HFEndpoint:      hfEndpoint,
		HFToken:         hfToken,
	})
}

// BasaltAdapter 负责 Basalt v0.12.0（NVIDIA Blackwell 专属原生单包引擎）安全部署脚本渲染。
type BasaltAdapter struct{}

// EngineKind 返回适配器对应的引擎标识。
func (BasaltAdapter) EngineKind() string { return string(catalog.EngineBasalt) }

// RenderScript 生成锁版本安全 Basalt 无头远端启动脚本。
func (BasaltAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (BasaltAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (BasaltAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	modelID := resolveModelName(recipe, mergedParams)
	port := extractPort(mergedParams, recipe.WorkflowJSON, 8000)
	ctxSize := extractIntParam(mergedParams, recipe.WorkflowJSON, "ctx_size", 131072)
	variant := normalizeBasaltVariant(extractStringParam(mergedParams, recipe.WorkflowJSON, "basalt_variant", recipe.DefaultQuant))
	kvCache := normalizeBasaltKVCache(extractStringParam(mergedParams, recipe.WorkflowJSON, "kv_cache_type", "int8"))
	pleIO := ""
	if !runtimes.IsBasaltMuseGlimmerRepo(modelID) {
		pleIO = normalizeBasaltPLEIO(extractStringParam(mergedParams, recipe.WorkflowJSON, "basalt_ple_io", "ram"))
	}
	drafter := normalizeBasaltDrafter(extractStringParam(mergedParams, recipe.WorkflowJSON, "basalt_drafter", "dflash2"))
	vision := normalizeBasaltVisionMode(extractStringParam(mergedParams, recipe.WorkflowJSON, "vision_mode", "off"))
	maxRunning := parseBasaltMaxRunning(mergedParams, recipe.WorkflowJSON)
	return runtimes.RenderBasaltLauncher(runtimes.BasaltParams{
		CardStart:       started,
		ModelID:         modelID,
		ModelAlias:      modelID,
		Variant:         variant,
		Port:            port,
		CtxSize:         ctxSize,
		KVCacheType:     kvCache,
		PLEIO:           pleIO,
		Drafter:         drafter,
		VisionMode:      vision,
		MaxRunning:      maxRunning,
		EstimatedDiskGB: estimateRequiredDiskGB(recipe, mergedParams),
		HFEndpoint:      hfEndpoint,
		HFToken:         hfToken,
	})
}

// DiffusersAdapter 负责图像与视频（含 MiniMax-H3 音画同生）Diffusers 引擎脚本渲染。
type DiffusersAdapter struct {
	Modality string // "image" | "video"
}

// EngineKind 返回适配器对应的引擎标识。
func (d DiffusersAdapter) EngineKind() string {
	if d.Modality == "video" {
		return string(catalog.EngineDiffusersVideo)
	}
	return string(catalog.EngineDiffusersImage)
}

// RenderScript 生成隔离虚拟环境、防毒视觉/音频扩展补装与多模态 HTTP 推理服务端启动脚本。
func (d DiffusersAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return d.renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

// mmCoResidentRenderKey 为部署/重配渲染脚本时的内部内存态同卡共驻信号键，严禁写入数据库 params_json。
const mmCoResidentRenderKey = "__nexus_mm_co_resident"

func parseCoResidentFlag(mergedParams, wf map[string]any) bool {
	check := func(m map[string]any, key string) (bool, bool) {
		if m == nil {
			return false, false
		}
		raw, exists := m[key]
		if !exists || raw == nil {
			return false, false
		}
		switch v := raw.(type) {
		case bool:
			return v, true
		case string:
			low := strings.ToLower(strings.TrimSpace(v))
			switch low {
			case "1", "true", "on", "yes":
				return true, true
			case "0", "false", "off", "no":
				return false, true
			}
		case int:
			return v != 0, true
		case int64:
			return v != 0, true
		case float64:
			return v != 0, true
		}
		return false, false
	}
	if v, ok := check(mergedParams, mmCoResidentRenderKey); ok {
		return v
	}
	if v, ok := check(mergedParams, "co_resident"); ok {
		return v
	}
	if v, ok := check(wf, "co_resident"); ok {
		return v
	}
	return false
}

// withAutoCoresidentFlag 当目标节点保留已有活跃 ASR/TTS 部署同卡共驻时，返回带有内部共驻标记的渲染参数副本，
// 自动向 SGLang Omni / 多模态启动脚本导出 NEXUS_MM_CO_RESIDENT="1" 触发安全降池，且绝不写入落库 params_json。
func withAutoCoresidentFlag(node candidateNode, replaceExisting bool, params map[string]any) (map[string]any, bool) {
	if replaceExisting || (!node.HasActiveASR && !node.HasActiveTTS) {
		return params, false
	}
	cloned := cloneParamsMap(params)
	cloned[mmCoResidentRenderKey] = true
	return cloned, true
}

func resolveImageRouteToggle(mergedParams, wf map[string]any, key, routeVal string) string {
	userVal := ""
	if mergedParams != nil {
		userVal = strings.TrimSpace(toString(mergedParams[key]))
	}
	wfDefault := ""
	if wf != nil {
		wfDefault = strings.TrimSpace(toString(wf[key]))
	}
	if userVal != "" && !strings.EqualFold(userVal, wfDefault) {
		return userVal
	}
	if strings.TrimSpace(routeVal) != "" {
		return strings.TrimSpace(routeVal)
	}
	return extractStringParam(mergedParams, wf, key, "")
}

func (d DiffusersAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	defaultPort := 8188
	defaultRes := "1024x1024"
	if d.Modality == "video" {
		defaultPort = 8200
		defaultRes = ""
	}
	rawModel := rawModelName(recipe, mergedParams)
	modelID := rawModel
	pipelineKind := extractStringParam(mergedParams, recipe.WorkflowJSON, "pipeline_kind", "")
	allowPatterns := extractStringSlice(recipe.WorkflowJSON, "allow_patterns")
	ignorePatterns := extractStringSlice(recipe.WorkflowJSON, "ignore_patterns")
	baseRepo := extractStringParam(mergedParams, recipe.WorkflowJSON, "base_repo", "")
	auxRepos := extractStringSlice(recipe.WorkflowJSON, "aux_repos")
	loraRepo := extractStringParam(mergedParams, recipe.WorkflowJSON, "lora_repo", "")
	loraWeightName := extractStringParam(mergedParams, recipe.WorkflowJSON, "lora_weight_name", "")
	guidanceScale := extractStringParam(mergedParams, recipe.WorkflowJSON, "guidance_scale", "")
	fixedSigmas := extractStringParam(mergedParams, recipe.WorkflowJSON, "fixed_sigmas", "")
	sageAttention := extractStringParam(mergedParams, recipe.WorkflowJSON, "sage_attention", "")
	fastFP8Matmul := extractStringParam(mergedParams, recipe.WorkflowJSON, "fast_fp8_matmul", "")
	vaeTiling := extractStringParam(mergedParams, recipe.WorkflowJSON, "vae_tiling", "")
	vaeSlicing := extractStringParam(mergedParams, recipe.WorkflowJSON, "vae_slicing", "")
	encoderOffload := extractStringParam(mergedParams, recipe.WorkflowJSON, "encoder_offload", "")
	teaCache := extractStringParam(mergedParams, recipe.WorkflowJSON, "teacache", "")
	torchCompile := extractStringParam(mergedParams, recipe.WorkflowJSON, "torch_compile", "")
	quantTag := extractStringParam(mergedParams, recipe.WorkflowJSON, "quant_tag", "")
	streamChunked := extractStringParam(mergedParams, recipe.WorkflowJSON, "stream_chunked", "")
	maxNumSeqs := extractIntParam(mergedParams, recipe.WorkflowJSON, "max_num_seqs", 0)

	recipeDefaultSteps := extractIntParam(nil, recipe.WorkflowJSON, "steps", 8)
	userSteps := 0
	if mergedParams != nil {
		userSteps = toInt(mergedParams["steps"])
	}
	steps := extractIntParam(mergedParams, recipe.WorkflowJSON, "steps", 8)

	if d.Modality == "image" && isImageRouteModelRepo(recipe, rawModel) {
		if route, ok := resolveImageQuantRouteForRecipe(recipe, mergedParams); ok {
			if route.ModelRepo != "" {
				modelID = route.ModelRepo
			}
			pipelineKind = route.PipelineKind
			allowPatterns = route.AllowPatterns
			ignorePatterns = route.IgnorePatterns
			baseRepo = route.BaseRepo
			auxRepos = route.AuxRepos
			loraRepo = route.LoRARepo
			loraWeightName = route.LoRAWeightName
			if route.QuantTag != "" {
				quantTag = route.QuantTag
			}
			if route.DefaultSteps > 0 && (userSteps <= 0 || userSteps == recipeDefaultSteps) {
				steps = route.DefaultSteps
			}
			guidanceScale = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "guidance_scale", route.GuidanceScale)
			sageAttention = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "sage_attention", route.SageAttention)
			fastFP8Matmul = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "fast_fp8_matmul", route.FastFP8Matmul)
			encoderOffload = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "encoder_offload", route.EncoderOffload)
			teaCache = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "teacache", route.TeaCache)
		}
	} else if d.Modality == "video" && isVideoRouteModelRepo(recipe, rawModel) {
		if route, ok := resolveVideoQuantRouteForRecipe(recipe, mergedParams); ok {
			if route.ModelRepo != "" {
				modelID = route.ModelRepo
			}
			pipelineKind = route.PipelineKind
			allowPatterns = route.AllowPatterns
			ignorePatterns = route.IgnorePatterns
			baseRepo = route.BaseRepo
			auxRepos = route.AuxRepos
			loraRepo = route.LoRARepo
			loraWeightName = route.LoRAWeightName
			if route.QuantTag != "" {
				quantTag = route.QuantTag
			}
			if route.DefaultSteps > 0 && (userSteps <= 0 || userSteps == recipeDefaultSteps) {
				steps = route.DefaultSteps
			}
			guidanceScale = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "guidance_scale", route.GuidanceScale)
			// 路线显式定义 fixed_sigmas（含空串清空蒸馏 sigma 表）：仅在用户显式覆盖了不同于工作流默认的值时才保留用户输入。
			userSigmas := ""
			if mergedParams != nil {
				userSigmas = strings.TrimSpace(toString(mergedParams["fixed_sigmas"]))
			}
			wfSigmas := strings.TrimSpace(toString(recipe.WorkflowJSON["fixed_sigmas"]))
			if userSigmas != "" && !strings.EqualFold(userSigmas, wfSigmas) {
				fixedSigmas = userSigmas
			} else {
				fixedSigmas = strings.TrimSpace(route.FixedSigmas)
			}
			sageAttention = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "sage_attention", route.SageAttention)
			fastFP8Matmul = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "fast_fp8_matmul", route.FastFP8Matmul)
			vaeTiling = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "vae_tiling", route.VAETiling)
			vaeSlicing = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "vae_slicing", route.VAESlicing)
			encoderOffload = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "encoder_offload", route.EncoderOffload)
			teaCache = resolveImageRouteToggle(mergedParams, recipe.WorkflowJSON, "teacache", route.TeaCache)
		}
	}

	if err := catalog.ValidateInferenceSteps(modelID, steps); err != nil {
		return "", err
	}
	defaultFrames := 49
	if d.Modality == "video" && catalog.ValidateInferenceFrames(modelID, defaultFrames) != nil {
		defaultFrames = 124
	}
	frames := extractIntParam(mergedParams, recipe.WorkflowJSON, "frames", defaultFrames)
	if d.Modality == "video" {
		if err := catalog.ValidateInferenceFrames(modelID, frames); err != nil {
			return "", err
		}
	}
	return runtimes.RenderMultimodalLauncher(runtimes.MultimodalParams{
		Modality:             d.Modality,
		CardStart:            started,
		ModelID:              modelID,
		PipelineKind:         pipelineKind,
		Port:                 extractPort(mergedParams, recipe.WorkflowJSON, defaultPort),
		Steps:                steps,
		Frames:               frames,
		FPS:                  extractIntParam(mergedParams, recipe.WorkflowJSON, "fps", 0),
		Resolution:           extractStringParam(mergedParams, recipe.WorkflowJSON, "resolution", defaultRes),
		Packages:             extractStringSlice(recipe.WorkflowJSON, "packages"),
		AllowPatterns:        allowPatterns,
		IgnorePatterns:       ignorePatterns,
		BaseRepo:             baseRepo,
		AuxRepos:             auxRepos,
		DefaultGuidanceScale: guidanceScale,
		HFEndpoint:           hfEndpoint,
		HFToken:              hfToken,
		TrustRemoteCode:      recipe.Builtin || extractBoolParam(recipe.WorkflowJSON, "trust_remote_code"),
		EstimatedDiskGB:      estimateRequiredDiskGB(recipe, mergedParams),
		SageAttention:        sageAttention,
		FastFP8Matmul:        fastFP8Matmul,
		TorchCompile:         torchCompile,
		TeaCache:             teaCache,
		VAETiling:            vaeTiling,
		VAESlicing:           vaeSlicing,
		EncoderOffload:       encoderOffload,
		PromptUpsampler:      extractStringParam(mergedParams, recipe.WorkflowJSON, "prompt_upsampler", ""),
		QuantTag:             quantTag,
		FixedSigmas:          fixedSigmas,
		LoRARepo:             loraRepo,
		LoRAWeightName:       loraWeightName,
		MaxNumSeqs:           maxNumSeqs,
		StreamChunked:        streamChunked,
		CoResident:           parseCoResidentFlag(mergedParams, recipe.WorkflowJSON),
	})
}

// AudioAdapter 负责语音合成、语音克隆与全曲 AI 音乐（含 MiniMax-Music3）引擎脚本渲染。
type AudioAdapter struct{}

// EngineKind 返回适配器对应的引擎标识。
func (AudioAdapter) EngineKind() string { return string(catalog.EngineTTSServer) }

// RenderScript 生成隔离虚拟环境音频与音乐推理服务启动脚本。
func (AudioAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (AudioAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

func (AudioAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	return runtimes.RenderMultimodalLauncher(runtimes.MultimodalParams{
		Modality:             "audio",
		CardStart:            started,
		ModelID:              resolveModelName(recipe, mergedParams),
		PipelineKind:         extractStringParam(mergedParams, recipe.WorkflowJSON, "pipeline_kind", ""),
		Port:                 extractPort(mergedParams, recipe.WorkflowJSON, 8090),
		Steps:                extractIntParam(mergedParams, recipe.WorkflowJSON, "steps", 8),
		Packages:             extractStringSlice(recipe.WorkflowJSON, "packages"),
		AllowPatterns:        extractStringSlice(recipe.WorkflowJSON, "allow_patterns"),
		IgnorePatterns:       extractStringSlice(recipe.WorkflowJSON, "ignore_patterns"),
		BaseRepo:             extractStringParam(mergedParams, recipe.WorkflowJSON, "base_repo", ""),
		AuxRepos:             extractStringSlice(recipe.WorkflowJSON, "aux_repos"),
		DefaultGuidanceScale: extractStringParam(mergedParams, recipe.WorkflowJSON, "guidance_scale", ""),
		HFEndpoint:           hfEndpoint,
		HFToken:              hfToken,
		TrustRemoteCode:      recipe.Builtin || extractBoolParam(recipe.WorkflowJSON, "trust_remote_code"),
		EstimatedDiskGB:      estimateRequiredDiskGB(recipe, mergedParams),
		QuantTag:             extractStringParam(mergedParams, recipe.WorkflowJSON, "quant_tag", extractStringParam(mergedParams, recipe.WorkflowJSON, "quantization", "")),
		AudioBackend:         extractStringParam(mergedParams, recipe.WorkflowJSON, "audio_backend", ""),
		MaxNumSeqs:           extractIntParam(mergedParams, recipe.WorkflowJSON, "max_num_seqs", 0),
		StreamChunked:        extractStringParam(mergedParams, recipe.WorkflowJSON, "stream_chunked", ""),
		CoResident:           parseCoResidentFlag(mergedParams, recipe.WorkflowJSON),
	})
}

// CustomAdapter 负责将自定义配方的 workflow_json["start_command"] 安全包装为后台拉起脚本。
type CustomAdapter struct{}

// EngineKind 返回自定义命令适配器标识。
func (CustomAdapter) EngineKind() string { return "custom" }

// RenderScript 安全渲染自定义配方的启动命令脚本（仅 RenderScript 入口不注入令牌；
// 经 DeployRecipe 调用 renderScriptWithEnv 时会在官方 HuggingFace 域名下按安全策略透传令牌）。
func (CustomAdapter) RenderScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return (CustomAdapter{}).renderScriptWithEnv(recipe, mergedParams, hfEndpoint, "", time.Time{})
}

// resolveManagedASREngine 识别应注入平台内置语音转写服务端（transcription_server.py）的配方。
// 明确声明的流水线和内置来源沿用托管服务。仅在没有自定义命令时按协议与引擎兼容旧配方。
func resolveManagedASREngine(recipe RecipeOut) (engine, deps string, managed bool) {
	if !recipe.Builtin && extractBoolParam(recipe.WorkflowJSON, "use_custom_start_command") {
		return "", "", false
	}
	pk := strings.ToLower(strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "pipeline_kind", "")))
	switch pk {
	case "whisper_asr":
		return "whisper", "huggingface_hub transformers accelerate", true
	case "faster_whisper_asr":
		return "faster_whisper", "faster-whisper ctranslate2 huggingface_hub nvidia-cublas-cu12 nvidia-cudnn-cu12", true
	case "sensevoice_asr":
		return "sensevoice", "funasr modelscope huggingface_hub", true
	case "qwen3_asr":
		return "qwen3_asr", "huggingface_hub 'transformers>=5.13.0' accelerate", true
	case "fun_asr_nano":
		return "fun_asr_nano", "huggingface_hub 'transformers>=5.17.0' accelerate soundfile", true
	}
	sourceID := strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "source_recipe_id", ""))
	for _, id := range []string{recipe.ID, sourceID} {
		switch id {
		case "model-whisper-large-v3-turbo":
			return "whisper", "huggingface_hub transformers accelerate", true
		case "model-faster-whisper-large-v3-turbo":
			return "faster_whisper", "faster-whisper ctranslate2 huggingface_hub nvidia-cublas-cu12 nvidia-cudnn-cu12", true
		case "model-funasr-sensevoice-small":
			return "sensevoice", "funasr modelscope huggingface_hub", true
		case "model-qwen3-asr-1.7b", "model-qwen3-asr-0.6b":
			return "qwen3_asr", "huggingface_hub 'transformers>=5.13.0' accelerate", true
		case "model-fun-asr-nano-2512":
			return "fun_asr_nano", "huggingface_hub 'transformers>=5.17.0' accelerate soundfile", true
		}
	}
	if !recipe.Builtin && strings.TrimSpace(toString(recipe.WorkflowJSON["start_command"])) != "" {
		return "", "", false
	}
	proto := declaredGatewayProtocol(recipe.WorkflowJSON)
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "engine", "")))
	if (proto == catalog.ProtocolAudioTranscriptions || proto == catalog.ProtocolAudio) && eng == "transformers-audio" {
		_, asrEngine, asrDeps, _ := managedASRSpecForRepo(rawModelName(recipe, nil))
		return asrEngine, asrDeps, true
	}
	return "", "", false
}

func (CustomAdapter) renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error) {
	asrEngine, asrDeps, managedASR := resolveManagedASREngine(recipe)
	rawCmd := strings.TrimSpace(toString(recipe.WorkflowJSON["start_command"]))
	if !managedASR {
		if rawCmd == "" {
			return "", fmt.Errorf("自定义配方缺少非空的 workflow_json.start_command")
		}
		if hasDisallowedControl(rawCmd, true) {
			return "", fmt.Errorf("自定义 start_command 包含非法控制字符，已拦截")
		}
	}
	port := extractPort(mergedParams, recipe.WorkflowJSON, 8000)
	modelID, err := runtimes.SanitizeShellValue(resolveModelName(recipe, mergedParams), "model_id")
	if err != nil {
		return "", err
	}
	safeEndpoint, err := runtimes.SanitizeHTTPSURL(hfEndpoint)
	if err != nil {
		return "", err
	}
	safeToken, err := runtimes.SanitizeShellValue(hfToken, "hf_token")
	if err != nil {
		return "", err
	}
	portGuard, err := runtimes.RenderPortGuardAfterPrelude(port, modelID, started)
	if err != nil {
		return "", err
	}

	var renderedCmd string
	if managedASR {
		// 托管语音转写服务端直接从环境变量读取端口、模型仓库与镜像配置，严禁对嵌入 Python 源码执行盲目 {key} 模板替换以免破坏字典与格式化字符串字面量。
		// 在独立隔离虚拟环境中按需补装依赖（保护宿主机 CUDA torch），并将服务端落盘为具名脚本 nexus_asr_server_<port>.py 杜绝孤儿 python3 - 逃逸。
		pySrc := strings.ReplaceAll(strings.ReplaceAll(runtimes.TranscriptionServer(), "\r\n", "\n"), "\r", "\n")
		if hasDisallowedControl(pySrc, true) {
			return "", fmt.Errorf("内置语音转写服务端脚本包含非法控制字符，已拦截")
		}
		asrEnvBlock, envErr := runtimes.RenderTranscriptionEnvBlock(runtimes.TranscriptionParams{
			ComputeType:   extractStringParam(mergedParams, recipe.WorkflowJSON, "compute_type", ""),
			VADFilter:     extractStringParam(mergedParams, recipe.WorkflowJSON, "vad_filter", ""),
			BeamSize:      extractIntParam(mergedParams, recipe.WorkflowJSON, "beam_size", 0),
			BatchSize:     extractIntParam(mergedParams, recipe.WorkflowJSON, "batch_size", 0),
			MaxConcurrent: extractIntParam(mergedParams, recipe.WorkflowJSON, "max_concurrent", 0),
		})
		if envErr != nil {
			return "", fmt.Errorf("%w: %v", ErrBadRequest, envErr)
		}
		coResExport := ""
		if parseCoResidentFlag(mergedParams, recipe.WorkflowJSON) {
			coResExport = "export NEXUS_MM_CO_RESIDENT=\"1\"\n"
		}
		asrDelim := randomHeredocDelimiter("NEXUS_ASR_CODE_", pySrc)
		verifyMods := "fastapi, uvicorn, numpy, soundfile, huggingface_hub, transformers, accelerate"
		extraVerCheck := ""
		if asrEngine == "sensevoice" {
			verifyMods = "fastapi, uvicorn, numpy, soundfile, funasr, modelscope, huggingface_hub"
		} else if asrEngine == "faster_whisper" {
			verifyMods = "fastapi, uvicorn, numpy, soundfile, faster_whisper, ctranslate2, huggingface_hub"
			extraVerCheck = "; import glob, os, sys, torch; assert (not torch.cuda.is_available()) or os.path.exists('/usr/local/cuda/lib64/libcublas.so.12') or any(glob.glob(os.path.join(p, 'nvidia/cublas/lib/libcublas.so.12*')) for p in sys.path if p)"
		} else if asrEngine == "qwen3_asr" {
			extraVerCheck = "; v=tuple(int(x) for x in transformers.__version__.split('.')[:2] if x.isdigit()); assert v >= (5, 13)"
		} else if asrEngine == "fun_asr_nano" {
			extraVerCheck = "; v=tuple(int(x) for x in transformers.__version__.split('.')[:2] if x.isdigit()); assert v >= (5, 17)"
		}
		renderedCmd = "export PATH=\"/usr/local/bin:$HOME/.local/bin:$PATH\"\n" +
			asrEnvBlock + "\n" +
			coResExport +
			fmt.Sprintf("export NEXUS_REQUIRED_DISK_GB=\"%.1f\"\n", estimateRequiredDiskGB(recipe, mergedParams)) +
			"export NEXUS_CURRENT_REPO=\"$MODEL_ID\"\n" +
			runtimes.DiskReclaimScript() + "\n" +
			"_nexus_disk_reclaim\n" +
			"command -v ffmpeg >/dev/null 2>&1 || (apt-get update -qq && apt-get install -y -qq ffmpeg || true)\n" +
			"command -v ffmpeg >/dev/null 2>&1 || { echo '转写需要 FFmpeg，请先安装'; exit 1; }\n" +
			"_nexus_asr_dir_usable() {\n" +
			"  local d=\"$1\"\n" +
			"  [ -n \"$d\" ] && [ ! -L \"$d\" ] && [ -d \"$d\" ] && [ -O \"$d\" ] && [ -w \"$d\" ]\n" +
			"}\n" +
			"_nexus_asr_py_safe() {\n" +
			"  local root=\"$1\" py=\"$1/bin/python\"\n" +
			"  [ ! -L \"$root\" ] && [ -d \"$root\" ] && [ -O \"$root\" ] || return 1\n" +
			"  [ ! -L \"$root/bin\" ] && [ -d \"$root/bin\" ] && [ -O \"$root/bin\" ] || return 1\n" +
			"  [ ! -L \"$root/pyvenv.cfg\" ] && [ -f \"$root/pyvenv.cfg\" ] || return 1\n" +
			"  [ -x \"$py\" ] || return 1\n" +
			"  python3 - \"$root\" \"$py\" <<'__NEXUS_ASR_PY_CHK__'\n" +
			"import os, stat, sys\n" +
			"from pathlib import Path\n" +
			"root, py = Path(sys.argv[1]), Path(sys.argv[2])\n" +
			"uid = os.getuid() if hasattr(os, 'getuid') else None\n" +
			"for d in (root, root / 'bin'):\n" +
			"    if d.is_symlink() or not d.is_dir(): sys.exit(1)\n" +
			"    st = d.lstat()\n" +
			"    if uid is not None and (st.st_uid != uid or (st.st_mode & 0o022) != 0): sys.exit(1)\n" +
			"cur = py\n" +
			"for _ in range(16):\n" +
			"    lst = cur.lstat()\n" +
			"    if uid is not None and lst.st_uid not in (0, uid): sys.exit(1)\n" +
			"    if not stat.S_ISLNK(lst.st_mode): break\n" +
			"    nxt = Path(os.readlink(cur))\n" +
			"    cur = nxt if nxt.is_absolute() else (cur.parent / nxt)\n" +
			"else:\n" +
			"    sys.exit(1)\n" +
			"real_py, real_root, host_py = py.resolve(), root.resolve(), Path(sys.executable).resolve()\n" +
			"st_r, st_rp = real_py.stat(), real_py.parent.lstat()\n" +
			"if not real_py.is_file() or not os.access(real_py, os.X_OK): sys.exit(1)\n" +
			"if uid is not None and (st_r.st_uid not in (0, uid) or (st_r.st_mode & 0o002) != 0): sys.exit(1)\n" +
			"if uid is not None and (st_rp.st_uid not in (0, uid) or (st_rp.st_mode & 0o002) != 0): sys.exit(1)\n" +
			"in_venv = real_root in real_py.parents\n" +
			"trusted_sys = real_py == host_py or (real_py.name.startswith('python') and str(real_py).startswith(('/usr/', '/bin/', '/opt/', str(Path.home() / '.local/share/uv/'))))\n" +
			"sys.exit(0 if (in_venv or trusted_sys) else 1)\n" +
			"__NEXUS_ASR_PY_CHK__\n" +
			"}\n" +
			"_nexus_asr_pick_base() {\n" +
			"  if [ ! -L \"/opt/nexus-envs\" ]; then\n" +
			"    if [ ! -e \"/opt/nexus-envs\" ]; then\n" +
			"      mkdir -p \"/opt/nexus-envs\" 2>/dev/null || true\n" +
			"    fi\n" +
			"    if _nexus_asr_dir_usable \"/opt/nexus-envs\"; then\n" +
			"      printf '%s' \"/opt/nexus-envs\"\n" +
			"      return 0\n" +
			"    fi\n" +
			"  fi\n" +
			"  local _ah=\"${HOME:-}\"\n" +
			"  while [ \"$_ah\" != \"/\" ] && [ \"${_ah%/}\" != \"$_ah\" ]; do _ah=\"${_ah%/}\"; done\n" +
			"  if [ -z \"$_ah\" ] || [ \"$_ah\" = \"/\" ] || [ -L \"$_ah\" ] || [ ! -d \"$_ah\" ] || [ ! -O \"$_ah\" ]; then echo '[语音转写] 严重拦截：主目录存在符号链接或属主异常' >&2; exit 1; fi\n" +
			"  local fb=\"$_ah/.local/opt/nexus-envs\"\n" +
			"  for _ad in \"$_ah/.local\" \"$_ah/.local/opt\" \"$fb\"; do\n" +
			"    if [ -L \"$_ad\" ]; then echo '[语音转写] 严重拦截：回退环境父目录存在符号链接' >&2; exit 1; fi\n" +
			"    [ -e \"$_ad\" ] || mkdir -m 700 \"$_ad\" 2>/dev/null || true\n" +
			"    if [ ! -d \"$_ad\" ] || [ -L \"$_ad\" ] || [ ! -O \"$_ad\" ]; then echo '[语音转写] 严重拦截：回退环境目录属主异常或不可用' >&2; exit 1; fi\n" +
			"  done\n" +
			"  chmod 700 \"$fb\" 2>/dev/null || true\n" +
			"  if ! _nexus_asr_dir_usable \"$fb\"; then echo '[语音转写] 严重拦截：无法创建可写的独立虚拟环境目录' >&2; exit 1; fi\n" +
			"  printf '%s' \"$fb\"\n" +
			"}\n" +
			"NEXUS_ASR_ENV_BASE=\"$(_nexus_asr_pick_base)\"\n" +
			"NEXUS_ASR_ENV_ROOT=\"${NEXUS_ASR_ENV_BASE}/asr-" + asrEngine + "\"\n" +
			"NEXUS_ASR_LOCK=\"${NEXUS_ASR_ENV_BASE}/.asr-" + asrEngine + ".lock\"\n" +
			"NEXUS_ASR_LOCK_DIR=\"${NEXUS_ASR_ENV_BASE}/.asr-" + asrEngine + ".lockdir\"\n" +
			"_nexus_asr_unlock() {\n" +
			"  if [ -n \"${NEXUS_ASR_LOCK_FD_OPEN:-}\" ]; then exec 9>&- 2>/dev/null || true; NEXUS_ASR_LOCK_FD_OPEN=\"\"; fi\n" +
			"  if [ -n \"${NEXUS_ASR_LOCK_DIR_OWNED:-}\" ]; then rmdir \"$NEXUS_ASR_LOCK_DIR\" 2>/dev/null || true; NEXUS_ASR_LOCK_DIR_OWNED=\"\"; fi\n" +
			"}\n" +
			"trap '_nexus_asr_unlock' EXIT INT TERM\n" +
			"if command -v flock >/dev/null 2>&1; then\n" +
			"  if [ -L \"$NEXUS_ASR_LOCK\" ]; then echo '[语音转写] 严重拦截：锁文件为符号链接' >&2; exit 1; fi\n" +
			"  exec 9>\"$NEXUS_ASR_LOCK\"\n" +
			"  NEXUS_ASR_LOCK_FD_OPEN=1\n" +
			"  flock -w 300 9 || { echo '[语音转写] 等待虚拟环境排他锁超时' >&2; exit 1; }\n" +
			"else\n" +
			"  _asr_wait=0\n" +
			"  while ! mkdir \"$NEXUS_ASR_LOCK_DIR\" 2>/dev/null; do\n" +
			"    _asr_wait=$((_asr_wait + 1))\n" +
			"    if [ \"$_asr_wait\" -ge 300 ]; then echo '[语音转写] 等待虚拟环境目录锁超时' >&2; exit 1; fi\n" +
			"    sleep 1\n" +
			"  done\n" +
			"  NEXUS_ASR_LOCK_DIR_OWNED=1\n" +
			"fi\n" +
			"if [ -L \"$NEXUS_ASR_ENV_ROOT\" ] || { [ -e \"$NEXUS_ASR_ENV_ROOT\" ] && { [ ! -d \"$NEXUS_ASR_ENV_ROOT\" ] || [ ! -O \"$NEXUS_ASR_ENV_ROOT\" ]; }; }; then\n" +
			"  echo '[语音转写] 严重拦截：虚拟环境目录存在符号链接或属主异常' >&2\n" +
			"  exit 1\n" +
			"fi\n" +
			"_nexus_asr_venv_usable() {\n" +
			"  [ -f \"$NEXUS_ASR_ENV_ROOT/.nexus_venv_ready\" ] && _nexus_asr_py_safe \"$NEXUS_ASR_ENV_ROOT\" \\\n" +
			"    && \"$NEXUS_ASR_ENV_ROOT/bin/python\" -c \"import sys\" >/dev/null 2>&1 \\\n" +
			"    && { \"$NEXUS_ASR_ENV_ROOT/bin/python\" -m pip --version >/dev/null 2>&1 || command -v uv >/dev/null 2>&1; }\n" +
			"}\n" +
			"if ! _nexus_asr_venv_usable; then\n" +
			"  rm -rf \"$NEXUS_ASR_ENV_ROOT\"\n" +
			"  _asr_host_py=\"$(command -v python3)\"\n" +
			"  _asr_created=0\n" +
			"  if command -v uv >/dev/null 2>&1; then\n" +
			"    if uv venv --system-site-packages --python \"$_asr_host_py\" --seed \"$NEXUS_ASR_ENV_ROOT\" || uv venv --system-site-packages --python \"$_asr_host_py\" \"$NEXUS_ASR_ENV_ROOT\"; then _asr_created=1; fi\n" +
			"  fi\n" +
			"  if [ \"$_asr_created\" -eq 0 ]; then\n" +
			"    if python3 -m venv --system-site-packages \"$NEXUS_ASR_ENV_ROOT\" || { rm -rf \"$NEXUS_ASR_ENV_ROOT\" && command -v uv >/dev/null 2>&1 && python3 -m venv --system-site-packages --without-pip \"$NEXUS_ASR_ENV_ROOT\"; }; then _asr_created=1; fi\n" +
			"  fi\n" +
			"  if [ \"$_asr_created\" -eq 0 ]; then echo '[语音转写] 创建独立隔离虚拟环境失败（拒绝污染宿主机环境）' >&2; exit 1; fi\n" +
			"  chmod 700 \"$NEXUS_ASR_ENV_ROOT\" \"$NEXUS_ASR_ENV_ROOT/bin\" 2>/dev/null || true\n" +
			"  if ! _nexus_asr_py_safe \"$NEXUS_ASR_ENV_ROOT\"; then\n" +
			"    echo '[语音转写] 虚拟环境可执行文件校验失败' >&2; exit 1\n" +
			"  fi\n" +
			"  touch \"$NEXUS_ASR_ENV_ROOT/.nexus_venv_ready\"\n" +
			"fi\n" +
			"NEXUS_ASR_PY=\"$NEXUS_ASR_ENV_ROOT/bin/python\"\n" +
			"export VIRTUAL_ENV=\"$NEXUS_ASR_ENV_ROOT\"\n" +
			"export PATH=\"$NEXUS_ASR_ENV_ROOT/bin:$PATH\"\n" +
			runtimes.RenderVenvTorchCompatInstall("NEXUS_ASR_ENV_ROOT", "NEXUS_ASR_PY") + "\n" +
			"NEXUS_ASR_CUDA_BEFORE=$(\"$NEXUS_ASR_PY\" -c \"import torch; print(1 if torch.cuda.is_available() else 0)\" 2>/dev/null || echo 0)\n" +
			"if ! \"$NEXUS_ASR_PY\" -c \"import " + verifyMods + "; from fastapi.dependencies.utils import ensure_multipart_is_installed; ensure_multipart_is_installed()" + extraVerCheck + "\" >/dev/null 2>&1; then\n" +
			"  if \"$NEXUS_ASR_PY\" -m pip --version >/dev/null 2>&1; then\n" +
			"    \"$NEXUS_ASR_PY\" -m pip install --disable-pip-version-check --no-input --upgrade-strategy only-if-needed fastapi uvicorn python-multipart numpy soundfile " + asrDeps + "\n" +
			"  elif command -v uv >/dev/null 2>&1; then\n" +
			"    uv pip install --python \"$NEXUS_ASR_PY\" fastapi uvicorn python-multipart numpy soundfile " + asrDeps + "\n" +
			"  else\n" +
			"    echo '[语音转写] 虚拟环境缺少 pip 且未安装 uv，无法补装转写依赖' >&2; exit 1\n" +
			"  fi\n" +
			"fi\n" +
			"if [ \"$NEXUS_ASR_CUDA_BEFORE\" = \"1\" ]; then\n" +
			"  \"$NEXUS_ASR_PY\" -c \"import torch; assert torch.cuda.is_available()\" || { echo '[语音转写] 严重拦截：依赖安装后 torch CUDA 异常' >&2; exit 1; }\n" +
			"fi\n" +
			"_nexus_asr_unlock\n" +
			"trap - EXIT INT TERM\n" +
			"ASR_SERVER_SCRIPT=\"${NEXUS_RUN_DIR}/nexus_asr_server_${PORT}.py\"\n" +
			"rm -f \"$ASR_SERVER_SCRIPT\"\n" +
			"cat <<'" + asrDelim + "' > \"$ASR_SERVER_SCRIPT\"\n" +
			strings.TrimRight(pySrc, "\n") + "\n" + asrDelim + "\n" +
			"chmod 700 \"$ASR_SERVER_SCRIPT\"\n" +
			"NEXUS_ASR=" + asrEngine + " exec \"$NEXUS_ASR_PY\" \"$ASR_SERVER_SCRIPT\""
	} else {
		var rErr error
		renderedCmd, rErr = renderCustomStartCommand(rawCmd, modelID, port, mergedParams, recipe.ExtractedParams)
		if rErr != nil {
			return "", rErr
		}
	}

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# 星穹算力台二代：自定义配方工作流后台安全启动脚本\n")
	b.WriteString("set -e\n")
	b.WriteString("set -f\n")
	b.WriteString("umask 077\n")
	b.WriteString(fmt.Sprintf("export PORT=%d\n", port))
	b.WriteString(fmt.Sprintf("export NEXUS_CUSTOM_PORT=%d\n", port))
	b.WriteString(fmt.Sprintf("export MODEL_ID=\"%s\"\n", modelID))
	b.WriteString(runtimes.CustomLauncherPrelude(safeEndpoint, safeToken))
	b.WriteString(fmt.Sprintf("RUNNER_SCRIPT=\"${NEXUS_RUN_DIR}/nexus_custom_runner_%d.sh\"\n", port))
	b.WriteString(fmt.Sprintf("LOG_FILE=\"${NEXUS_RUN_DIR}/nexus_custom_%d.log\"\n", port))
	heredocDelim := randomHeredocDelimiter("__NEXUS_CUSTOM_RUNNER_", renderedCmd)
	b.WriteString("rm -f \"$RUNNER_SCRIPT\"\n")
	b.WriteString(fmt.Sprintf("cat <<'%s' > \"$RUNNER_SCRIPT\"\n", heredocDelim))
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -e\n")
	b.WriteString("set -f\nset +B\n")
	b.WriteString("umask 077\n")
	b.WriteString(fmt.Sprintf("echo \"$$\" > \"${NEXUS_RUN_DIR}/nexus_port_%d.pid\" 2>/dev/null || true\n", port))
	b.WriteString(strings.TrimRight(renderedCmd, "\n") + "\n")
	b.WriteString(heredocDelim + "\n")
	b.WriteString("chmod 700 \"$RUNNER_SCRIPT\"\n")
	b.WriteString(strings.TrimRight(portGuard, "\n") + "\n")
	b.WriteString("[ -L \"$LOG_FILE\" ] && rm -f \"$LOG_FILE\"\n")
	b.WriteString("nohup bash \"$RUNNER_SCRIPT\" > \"$LOG_FILE\" 2>&1 &\n")
	b.WriteString("sleep 2\n")
	b.WriteString("tail -n 25 \"$LOG_FILE\" 2>/dev/null || true\n")
	return b.String(), nil
}

// customUnquotedForbiddenChars 定义未加引号自定义占位符禁止携带的空白、通配符与分组元字符，防止命令行参数注入与通配符展开。
const customUnquotedForbiddenChars = " \t*?[](){}~#"

// placeholderAppearsUnquoted 检测模板中是否存在未紧邻成对引号包裹的占位符实例。
func placeholderAppearsUnquoted(tpl, placeholder string) bool {
	offset := 0
	for {
		idx := strings.Index(tpl[offset:], placeholder)
		if idx < 0 {
			return false
		}
		abs := offset + idx
		end := abs + len(placeholder)
		quoted := abs > 0 && end < len(tpl) && ((tpl[abs-1] == '"' && tpl[end] == '"') || (tpl[abs-1] == '\'' && tpl[end] == '\''))
		if !quoted {
			return true
		}
		offset = end
	}
}

// renderCustomStartCommand 对自定义启动命令执行单遍确定性占位符替换（strings.NewReplacer），
// 杜绝映射无序遍历导致的二次替换，并对数值参数及未加引号占位符拦截空格、通配符与括号注入。
func renderCustomStartCommand(rawCmd, modelID string, port int, mergedParams map[string]any, extractedParams []map[string]any) (string, error) {
	renderedCmd := strings.ReplaceAll(strings.ReplaceAll(rawCmd, "\r\n", "\n"), "\r", "\n")
	numericKeys := make(map[string]bool)
	for _, item := range extractedParams {
		if k := strings.TrimSpace(toString(item["key"])); k != "" && strings.EqualFold(strings.TrimSpace(toString(item["type"])), "number") {
			numericKeys[k] = true
		}
	}
	if strings.HasPrefix(strings.TrimSpace(modelID), "-") {
		return "", fmt.Errorf("参数 model_id 不能以连字符 '-' 开头，已拦截选项参数注入")
	}
	if strings.ContainsAny(modelID, customUnquotedForbiddenChars) && placeholderAppearsUnquoted(renderedCmd, "{model_id}") {
		return "", fmt.Errorf("参数 model_id 含非法空白或通配符字符，已安全拦截")
	}

	keys := make([]string, 0, len(mergedParams))
	for k := range mergedParams {
		ck := strings.TrimSpace(k)
		if ck == "" || ck == "port" || ck == "model_id" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pairs := make([]string, 0, 4+len(keys)*2)
	pairs = append(pairs, "{port}", strconv.Itoa(port), "{model_id}", modelID)
	seenPlaceholders := map[string]bool{"{port}": true, "{model_id}": true}
	for _, k := range keys {
		ck := strings.TrimSpace(k)
		placeholder := "{" + ck + "}"
		if seenPlaceholders[placeholder] || !strings.Contains(renderedCmd, placeholder) {
			continue
		}
		seenPlaceholders[placeholder] = true
		v := mergedParams[k]
		safeVal, sErr := runtimes.SanitizeShellValue(toString(v), ck)
		if sErr != nil {
			return "", sErr
		}
		_, isNumVal := v.(float64)
		_, isIntVal := v.(int)
		_, isInt64Val := v.(int64)
		isNumeric := numericKeys[ck] || isNumVal || isIntVal || isInt64Val
		if isNumeric {
			if n, err := strconv.ParseFloat(safeVal, 64); err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
				return "", fmt.Errorf("参数 %s 必须是有限数字", ck)
			}
		}
		if isNumeric || placeholderAppearsUnquoted(renderedCmd, placeholder) {
			if strings.ContainsAny(safeVal, customUnquotedForbiddenChars) {
				return "", fmt.Errorf("参数 %s 含空白、通配符或括号元字符，已拦截命令行参数注入", ck)
			}
			if !isNumeric && strings.HasPrefix(strings.TrimSpace(safeVal), "-") {
				return "", fmt.Errorf("参数 %s 为未加引号的非数值占位符，不能以连字符 '-' 开头，已拦截选项参数注入", ck)
			}
		}
		pairs = append(pairs, placeholder, safeVal)
	}
	return strings.NewReplacer(pairs...).Replace(renderedCmd), nil
}

// randomHeredocDelimiter 生成带 24 位密码学随机十六进制后缀的多行文本分隔符，彻底杜绝自定义脚本正文提前闭合注入。
func randomHeredocDelimiter(prefix, body string) string {
	for i := 0; i < 8; i++ {
		var buf [12]byte
		if _, err := rand.Read(buf[:]); err == nil {
			cand := prefix + hex.EncodeToString(buf[:]) + "__"
			if !strings.Contains(body, cand) {
				return cand
			}
		}
	}
	return prefix + "FALLBACK_SAFE_END__"
}

func shouldUseCustomStartCommand(recipe RecipeOut) bool {
	if recipe.Builtin || recipe.WorkflowJSON == nil {
		return false
	}
	cmd := strings.TrimSpace(toString(recipe.WorkflowJSON["start_command"]))
	if cmd == "" {
		return false
	}
	if v, ok := recipe.WorkflowJSON["use_custom_start_command"].(bool); ok && v {
		return true
	}
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "engine", "")))
	switch eng {
	case string(catalog.EngineVLLM), string(catalog.EngineLlamaServer), "gguf", "llama.cpp",
		string(catalog.EngineStrata), string(catalog.EngineBasalt),
		string(catalog.EngineDiffusersImage), "image",
		string(catalog.EngineDiffusersVideo), "video-diffusers", "video",
		string(catalog.EngineTTSServer), "audio":
		return false
	case string(catalog.EngineAudioServer):
		// 旧版转写配方使用通用音频协议或省略协议。保留已有自定义启动命令，避免回落到语音合成适配器。
		proto := declaredGatewayProtocol(recipe.WorkflowJSON)
		return proto == catalog.ProtocolAudio || proto == ""
	default:
		return true
	}
}

// ResolveAdapter 根据模型工作流引擎、自定义启动命令与分类精准匹配部署适配器。
func ResolveAdapter(recipe RecipeOut) DeployAdapter {
	if declaredGatewayProtocol(recipe.WorkflowJSON) == catalog.ProtocolAudioTranscriptions {
		// 内置与自定义语音转写（ASR）均执行其声明的 OpenAI 兼容 /v1/audio/transcriptions 启动命令。
		return CustomAdapter{}
	}
	if _, _, managed := resolveManagedASREngine(recipe); managed {
		return CustomAdapter{}
	}
	if shouldUseCustomStartCommand(recipe) {
		return CustomAdapter{}
	}
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(nil, recipe.WorkflowJSON, "engine", "")))
	switch eng {
	case string(catalog.EngineVLLM):
		return VLLMAdapter{}
	case string(catalog.EngineLlamaServer), "gguf", "llama.cpp":
		return GGUFAdapter{}
	case string(catalog.EngineStrata):
		return StrataAdapter{}
	case string(catalog.EngineBasalt):
		return BasaltAdapter{}
	case string(catalog.EngineDiffusersImage), "image":
		return DiffusersAdapter{Modality: "image"}
	case string(catalog.EngineDiffusersVideo), "video-diffusers", "video":
		return DiffusersAdapter{Modality: "video"}
	case string(catalog.EngineTTSServer), string(catalog.EngineAudioServer), "audio":
		return AudioAdapter{}
	}
	switch strings.ToLower(strings.TrimSpace(recipe.Category)) {
	case "image":
		return DiffusersAdapter{Modality: "image"}
	case "video":
		return DiffusersAdapter{Modality: "video"}
	case "audio":
		return AudioAdapter{}
	default:
		if strings.Contains(strings.ToLower(recipe.ModelRepo), "gguf") {
			return GGUFAdapter{}
		}
		return VLLMAdapter{}
	}
}

func declaredGatewayProtocol(workflow map[string]any) catalog.Protocol {
	return catalog.NormalizeDeclaredProtocol(extractStringParam(nil, workflow, "gateway_protocol", ""))
}

// 由 AudioAdapter（tts-server / multimodal_server.py）实际承载的配方只提供语音合成。
// 按实际运行适配器判定，避免省略 engine 时漏判，也避免克隆后切自定义 start_command 被误锁死。
func isUndeclaredTTSServer(recipe RecipeOut) bool {
	return declaredGatewayProtocol(recipe.WorkflowJSON) == "" && ResolveAdapter(recipe).EngineKind() == string(catalog.EngineTTSServer)
}

func validateAudioStartCommand(workflow map[string]any) error {
	if declaredGatewayProtocol(workflow) == catalog.ProtocolAudioTranscriptions {
		if _, _, managed := resolveManagedASREngine(RecipeOut{WorkflowJSON: workflow}); managed {
			return nil
		}
		if strings.TrimSpace(toString(workflow["start_command"])) == "" {
			return fmt.Errorf("%w: 自定义语音转写配方需要在 start_command 中填写启动转写服务的命令", ErrBadRequest)
		}
	}
	return nil
}

type envAwareAdapter interface {
	renderScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, started time.Time) (string, error)
}

// RenderDeployScript 通过对应引擎适配器为任意配方生成完整可执行的远端部署脚本。
func RenderDeployScript(recipe RecipeOut, mergedParams map[string]any, hfEndpoint string) (string, error) {
	return RenderDeployScriptWithEnv(recipe, mergedParams, hfEndpoint, "")
}

// RenderDeployScriptWithEnv 在渲染远端部署脚本时同步透传安全校验后的 HF_ENDPOINT 与 HF_TOKEN。
func RenderDeployScriptWithEnv(recipe RecipeOut, mergedParams map[string]any, hfEndpoint, hfToken string, runtimeStart ...time.Time) (string, error) {
	adapter := ResolveAdapter(recipe)
	if usesQwen4NativeKV(recipe, mergedParams) && adapter.EngineKind() != string(catalog.EngineVLLM) {
		return "", fmt.Errorf("BF16 权重与 NVFP4 缓存组合需要 vLLM 引擎")
	}
	if aware, ok := adapter.(envAwareAdapter); ok {
		var started time.Time
		if len(runtimeStart) == 1 {
			started = runtimeStart[0]
		}
		return aware.renderScriptWithEnv(recipe, mergedParams, hfEndpoint, hfToken, started)
	}
	return adapter.RenderScript(recipe, mergedParams, hfEndpoint)
}

func rawModelName(recipe RecipeOut, params map[string]any) string {
	for _, k := range []string{"model_id", "model_name"} {
		if v := strings.TrimSpace(toString(params[k])); v != "" {
			return v
		}
	}
	if recipe.WorkflowJSON != nil {
		for _, k := range []string{"model_id", "model_name"} {
			if v := strings.TrimSpace(toString(recipe.WorkflowJSON[k])); v != "" {
				return v
			}
		}
	}
	if strings.TrimSpace(recipe.ModelRepo) != "" {
		return strings.TrimSpace(recipe.ModelRepo)
	}
	return recipe.ID
}

func resolveModelName(recipe RecipeOut, params map[string]any) string {
	raw := rawModelName(recipe, params)
	if isDiffusersImageRecipe(recipe) && isImageRouteModelRepo(recipe, raw) {
		if route, ok := resolveImageQuantRouteForRecipe(recipe, params); ok && route.ModelRepo != "" {
			return route.ModelRepo
		}
	}
	if isDiffusersVideoRecipe(recipe) && isVideoRouteModelRepo(recipe, raw) {
		if route, ok := resolveVideoQuantRouteForRecipe(recipe, params); ok && route.ModelRepo != "" {
			return route.ModelRepo
		}
	}
	return raw
}

func resolveProtocolAndScopes(recipe RecipeOut) (protocol string, scopes []string) {
	if declared := declaredGatewayProtocol(recipe.WorkflowJSON); declared == catalog.ProtocolAudioTranscriptions {
		return string(declared), scopesForProtocol(string(declared))
	}
	if _, _, managed := resolveManagedASREngine(recipe); managed {
		return string(catalog.ProtocolAudioTranscriptions), scopesForProtocol(string(catalog.ProtocolAudioTranscriptions))
	}
	eng := extractStringParam(nil, recipe.WorkflowJSON, "engine", "")
	proto := catalog.ResolveProtocol(recipe.Category, eng)
	if proto == catalog.ProtocolAudio && (recipe.Builtin || isUndeclaredTTSServer(recipe)) {
		proto = catalog.ProtocolAudioSpeech
	} else if !recipe.Builtin {
		switch declared := declaredGatewayProtocol(recipe.WorkflowJSON); declared {
		case catalog.ProtocolChat, catalog.ProtocolImage, catalog.ProtocolVideo, catalog.ProtocolAudio, catalog.ProtocolAudioSpeech, catalog.ProtocolAudioTranscriptions:
			proto = declared
		}
	}
	return string(proto), scopesForProtocol(string(proto))
}

// scopesForProtocol 严格遵循最小权限原则，为各模态专属密钥仅签发对应模态作用域，严禁图像/视频/音频越权附赠 chat。
func scopesForProtocol(protocol string) []string {
	switch protocol {
	case string(catalog.ProtocolImage):
		return []string{"images"}
	case string(catalog.ProtocolVideo):
		return []string{"videos"}
	case string(catalog.ProtocolAudio), string(catalog.ProtocolAudioSpeech), string(catalog.ProtocolAudioTranscriptions):
		return []string{"audio"}
	default:
		return []string{"chat", "messages", "embeddings"}
	}
}

func endpointPathForProtocol(protocol string) string { return EndpointPath(protocol) }

// EndpointPath 返回每种协议用于实际调用的路径。
func EndpointPath(protocol string) string {
	switch protocol {
	case string(catalog.ProtocolImage):
		return "/v1/images/generations"
	case string(catalog.ProtocolVideo):
		return "/v1/videos/generations"
	case string(catalog.ProtocolAudio), string(catalog.ProtocolAudioSpeech):
		return "/v1/audio/speech"
	case string(catalog.ProtocolAudioTranscriptions):
		return "/v1/audio/transcriptions"
	default:
		return "/v1/chat/completions"
	}
}

func buildGatewayExamples(baseURL, endpointURL, protocol, modelName, keyPlaceholder string) (curlEx, pyEx string, presets []map[string]any) {
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	encodedModel, _ := json.Marshal(modelName)
	switch protocol {
	case string(catalog.ProtocolImage):
		curlEx = fmt.Sprintf(`curl -sS %s -H %s -H "Content-Type: application/json" -d %s`, quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote(fmt.Sprintf(`{"model":%s,"prompt":"夕阳下的海崖灯塔，超清摄影","size":"1024x1024","response_format":"b64_json"}`, encodedModel)))
		pyEx = fmt.Sprintf("import base64\nfrom openai import OpenAI\n\nclient = OpenAI(base_url=%q, api_key=%q)\nresp = client.images.generate(model=%q, prompt=\"夕阳下的海崖灯塔\", size=\"1024x1024\", response_format=\"b64_json\")\nopen(\"output.png\", \"wb\").write(base64.b64decode(resp.data[0].b64_json))\nprint(\"已保存 output.png\")", baseURL, keyPlaceholder, modelName)
		presets = []map[string]any{
			{"client": "Cherry Studio（绘图栏）", "base_url": baseURL, "model": modelName, "tip": "在绘图设置中填入接口地址、密钥与模型标识即可出图"},
		}
	case string(catalog.ProtocolVideo):
		framesHint := 49
		if strings.Contains(strings.ToLower(modelName), "minimax-h3") {
			framesHint = 124
		}
		curlEx = fmt.Sprintf(`curl -sS --max-time 600 %s -H %s -H "Content-Type: application/json" -d %s`, quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote(fmt.Sprintf(`{"model":%s,"prompt":"日落海浪拍打沙滩，海鸥飞过天空","frames":%d,"fps":24}`, encodedModel, framesHint)))
		pyEx = fmt.Sprintf("import base64, httpx\n\nresp = httpx.post(%q, headers={\"Authorization\": \"Bearer %s\"}, json={\"model\": %q, \"prompt\": \"日落海浪拍打沙滩\", \"frames\": %d, \"fps\": 24}, timeout=600.0)\nresp.raise_for_status()\nopen(\"output.mp4\", \"wb\").write(base64.b64decode(resp.json()[\"data\"][0][\"b64_json\"]))\nprint(\"已保存 output.mp4\")", endpointURL, keyPlaceholder, modelName, framesHint)
		presets = []map[string]any{
			{"client": "星穹试验场（视频工坊）", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": "在控制台「网关试验场 → 视频生成」选择该模型即可一键出片并归档"},
			{"client": "OpenAI 兼容 HTTP / 脚本", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": "POST /v1/videos/generations 并设置至少 600 秒超时，返回 base64 MP4 音画视频"},
		}
	case string(catalog.ProtocolAudioTranscriptions):
		curlEx = fmt.Sprintf("curl --fail-with-body -sS %s -H %s --form-string %s -F 'file=@audio.wav' --form-string 'response_format=json'", quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote("model="+modelName))
		pyEx = fmt.Sprintf("from openai import OpenAI\n\nclient = OpenAI(base_url=%q, api_key=%q)\nwith open(\"audio.wav\", \"rb\") as audio:\n    result = client.audio.transcriptions.create(model=%q, file=audio, response_format=\"json\")\nprint(result.text)", baseURL, keyPlaceholder, modelName)
		presets = []map[string]any{{"client": "OpenAI 兼容转写接口", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": "将待转写的录音保存为 audio.wav，再运行示例。"}}
	case string(catalog.ProtocolAudio), string(catalog.ProtocolAudioSpeech):
		payload := map[string]string{"model": modelName, "input": "The audio test is complete.", "response_format": "wav"}
		outFile := "output.wav"
		presetTip := "填写网关地址与密钥，将要朗读的文本放在 input 字段。"
		lowModel := strings.ToLower(strings.TrimSpace(modelName))
		switch {
		case strings.Contains(lowModel, "minimax-music3") || strings.Contains(lowModel, "ace-step") || strings.Contains(lowModel, "acestep") || strings.Contains(lowModel, "yue2-3b"):
			payload["input"] = "[Verse]\n夜风轻拂霓虹海岸线\n[Chorus]\n迎接清晨第一束曙光"
			payload["voice"] = "pop ballad, warm female vocal, acoustic guitar, 95 BPM"
			outFile = "music.wav"
			presetTip = "在 voice 字段填入曲风/乐器/人声描述，在 input 传入分段歌词即可生成整曲 WAV"
		case strings.Contains(lowModel, "cosyvoice3"):
			payload["input"] = "你好，欢迎体验多方言语音克隆服务。"
			payload["voice"] = "<在「我的音色」保存的克隆音色名>"
			payload["instructions"] = "用轻松自然的粤语播报"
			presetTip = "请先在「我的音色」上传 3～15 秒 WAV 参考录音并在 voice 填入该音色名（缺参考录音返回 422），可通过 instructions 传入方言或风格指令。"
		case strings.Contains(lowModel, "qwen3-tts-12hz-1.7b-base") || strings.Contains(lowModel, "indextts-2.5"):
			payload["input"] = "你好，这是一段基于参考录音克隆生成的语音测试。"
			payload["voice"] = "<在「我的音色」保存的克隆音色名>"
			presetTip = "该克隆模型必须绑定参考录音：请先在「我的音色」上传 3～15 秒 WAV 录音，并将保存的音色名填入 voice 字段（缺少参考录音将返回 422）。"
		case strings.Contains(lowModel, "drama-3"):
			payload["input"] = "欢迎收听全链路有声剧播报。[laugh] 今天的剧情高能反转即将揭晓！"
			presetTip = "Fish Audio Drama 3 由 SGLang Omni（/v1/audio/speech）提供高表现力多情感有声剧与声音克隆合成，需算力 >= 8.0 显卡（如 A100-80GB / G4-Blackwell-96GB），支持在 input 中直接使用情感标签。"
		case strings.Contains(lowModel, "moss-tts-v1.5"):
			payload["input"] = "欢迎收听今天的有声书节目。[pause 1.2s] 我们马上进入正题。"
			payload["instructions"] = "沉稳磁性的播客男声，节奏舒缓自然"
			presetTip = "可通过 instructions 传入音色与韵律描述，或在 voice 填入「我的音色」克隆音色名，并在 input 使用 [pause 1.2s] 控制停顿。"
		}
		body, _ := json.Marshal(payload)
		curlEx = fmt.Sprintf("curl -fsS %s -H %s -H 'Content-Type: application/json' -d %s --output %s", quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote(string(body)), outFile)
		pyEx = fmt.Sprintf("import httpx\n\nresp = httpx.post(%q, headers={\"Authorization\": %q}, json=%s, timeout=300.0)\nresp.raise_for_status()\nopen(%q, \"wb\").write(resp.content)\nprint(\"已保存 %s\")", endpointURL, "Bearer "+keyPlaceholder, body, outFile, outFile)
		presets = []map[string]any{
			{"client": "星穹试验场（音频工坊）", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": presetTip},
			{"client": "OpenAI TTS / Cherry Studio", "base_url": baseURL, "endpoint": endpointURL, "model": modelName, "tip": "选择 OpenAI 兼容语音接口 POST /v1/audio/speech，填入网关基础地址与专属密钥"},
		}
	default:
		curlEx = fmt.Sprintf(`curl -sS %s -H %s -H "Content-Type: application/json" -d %s`, quote(endpointURL), quote("Authorization: Bearer "+keyPlaceholder), quote(fmt.Sprintf(`{"model":%s,"messages":[{"role":"user","content":"你好，请简短自我介绍"}]}`, encodedModel)))
		pyEx = fmt.Sprintf("from openai import OpenAI\n\nclient = OpenAI(base_url=%q, api_key=%q)\nresp = client.chat.completions.create(model=%q, messages=[{\"role\": \"user\", \"content\": \"你好，请简短自我介绍\"}])\nprint(resp.choices[0].message.content)", baseURL, keyPlaceholder, modelName)
		presets = []map[string]any{
			{"client": "Cherry Studio", "base_url": baseURL, "model": modelName, "tip": "选择 OpenAI 兼容渠道，填入地址、密钥与模型标识"},
			{"client": "ChatBox", "base_url": baseURL, "model": modelName, "tip": "接口模式选择自定义 OpenAI 兼容服务"},
			{"client": "Cursor / Cline", "base_url": baseURL, "model": modelName, "tip": "开启覆盖基础地址并填入本网关地址与专属密钥"},
		}
	}
	return curlEx, pyEx, presets
}

func extractPort(params, wf map[string]any, fallback int) int {
	for _, src := range []map[string]any{params, wf} {
		for _, k := range []string{"port", "service_port"} {
			if n := toInt(src[k]); n >= 1 && n <= 65535 {
				return n
			}
		}
	}
	return fallback
}

// resolveDeploymentPort 统一按 params -> workflow -> access_url(本机回环) -> 协议默认端口 优先级解析部署端口，消除选卡/重配/停服/探针口径分裂。
func resolveDeploymentPort(params, wf map[string]any, accessURL, protocol string) int {
	fallback := defaultPortForProtocol(protocol)
	if u, err := url.Parse(strings.TrimSpace(accessURL)); err == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
		if n, err := strconv.Atoi(u.Port()); err == nil && n >= 1 && n <= 65535 {
			fallback = n
		}
	}
	return extractPort(params, wf, fallback)
}

func extractIntParam(params, wf map[string]any, key string, fallback int) int {
	return extractIntParamAny(params, wf, []string{key}, fallback)
}

func extractIntParamAny(params, wf map[string]any, keys []string, fallback int) int {
	for _, key := range keys {
		if n := toInt(params[key]); n > 0 {
			return n
		}
	}
	for _, key := range keys {
		if n := toInt(wf[key]); n > 0 {
			return n
		}
	}
	return fallback
}

func extractStringParam(params, wf map[string]any, key, fallback string) string {
	if v := strings.TrimSpace(toString(params[key])); v != "" {
		return v
	}
	if v := strings.TrimSpace(toString(wf[key])); v != "" {
		return v
	}
	return fallback
}

func extractStringSlice(wf map[string]any, key string) []string {
	if wf == nil {
		return nil
	}
	raw, ok := wf[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			if s := strings.TrimSpace(toString(it)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func toString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(v)
	}
}

func toInt(v any) int {
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

// extractBoolParam 读取配方工作流中的布尔开关（仅接受 JSON 布尔 true 或字符串 "true"/"1"）。
func extractBoolParam(wf map[string]any, key string) bool {
	switch v := wf[key].(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	}
	return false
}
