// 包 recipes 的视频模型量化与加速路线决议器：将前端与部署请求中的 quant_tag 精确映射到仓库、管线、权重过滤、辅助仓、步数、引导系数、显存与磁盘账。
package recipes

import (
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

// VideoQuantRoute 描述单款视频配方在某一 quant_tag 档位下的完整执行、下载与显存/磁盘预算契约。
type VideoQuantRoute struct {
	QuantTag            string
	ModelRepo           string
	PipelineKind        string
	AllowPatterns       []string
	IgnorePatterns      []string
	BaseRepo            string
	AuxRepos            []string
	LoRARepo            string
	LoRAWeightName      string
	DefaultSteps        int
	GuidanceScale       string
	FixedSigmas         string
	VRAMGB              float64
	ResidentThresholdGB float64
	ResidentVRAMGB      float64
	DiskGB              float64
	RequiresFP8GPU      bool
	SageAttention       string
	FastFP8Matmul       string
	VAETiling           string
	VAESlicing          string
	EncoderOffload      string
	TeaCache            string
}

func (r VideoQuantRoute) clone() VideoQuantRoute {
	out := r
	out.AllowPatterns = slices.Clone(r.AllowPatterns)
	out.IgnorePatterns = slices.Clone(r.IgnorePatterns)
	out.AuxRepos = slices.Clone(r.AuxRepos)
	return out
}

// videoQuantRouteTable 按 recipeID -> 小写 quant_tag 存储全部多路线及显式声明 quant_tag 的 L4 视频路线。
// 每款配方的默认档位必须与 internal/catalog/models/video.yaml 中的静态定义 100% 一致。
var videoQuantRouteTable = map[string]map[string]VideoQuantRoute{
	"model-wan22-ti2v-5b": {
		"fp16_4step": {
			QuantTag:      "fp16_4step",
			ModelRepo:     "Comfy-Org/Wan-2.2",
			PipelineKind:  "comfy_wan22_5b",
			AllowPatterns: []string{"split_files/diffusion_models/wan2.2_ti2v_5B_fp16.safetensors", "split_files/text_encoders/umt5_xxl_int8_convrot.safetensors", "split_files/vae/wan2.2_vae.safetensors"},
			AuxRepos:      []string{"Kijai/WanVideo_comfy::FastWan/Wan2_2_5B_FastWanFullAttn_lora_rank_128_bf16.safetensors"},
			DefaultSteps:  4,
			GuidanceScale: "1.0",
			VRAMGB:        16.0,
			DiskGB:        20,
			RequiresFP8GPU: false,
			SageAttention:  "on",
			FastFP8Matmul:  "off",
			VAETiling:      "on",
			VAESlicing:     "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "Wan-AI/Wan2.2-TI2V-5B-Diffusers",
			PipelineKind:        "",
			DefaultSteps:        30,
			GuidanceScale:       "5.0",
			VRAMGB:              18.5,
			ResidentThresholdGB: 57.0,
			ResidentVRAMGB:      29.0,
			DiskGB:              36,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			VAETiling:           "on",
			VAESlicing:          "on",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-kandinsky5-t2v-lite": {
		"bf16_16step": {
			QuantTag:      "bf16_16step",
			ModelRepo:     "kandinskylab/Kandinsky-5.0-T2V-Lite-distilled16steps-5s",
			PipelineKind:  "comfy_kandinsky5_lite",
			AllowPatterns: []string{"model/kandinsky5lite_t2v_distilled16steps_5s.safetensors"},
			AuxRepos: []string{
				"Comfy-Org/Hunyuan-Video-1.5::split_files/text_encoders/qwen_2.5_vl_7b_fp8_scaled.safetensors",
				"comfyanonymous/flux_text_encoders::clip_l.safetensors",
				"Comfy-Org/HunyuanVideo_repackaged::split_files/vae/hunyuan_video_vae_bf16.safetensors",
			},
			DefaultSteps:   16,
			GuidanceScale:  "1.0",
			VRAMGB:         15.5,
			DiskGB:         16,
			RequiresFP8GPU: false,
			SageAttention:  "on",
			FastFP8Matmul:  "off",
			VAETiling:      "on",
			VAESlicing:     "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"diffusers_sft": {
			QuantTag:            "diffusers_sft",
			ModelRepo:           "kandinskylab/Kandinsky-5.0-T2V-Lite-sft-5s-Diffusers",
			PipelineKind:        "",
			IgnorePatterns:      []string{"*.h5", "*.bin", "*.msgpack"},
			DefaultSteps:        30,
			GuidanceScale:       "5.0",
			VRAMGB:              18.0,
			ResidentThresholdGB: 41.6,
			ResidentVRAMGB:      29.0,
			DiskGB:              26,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			VAETiling:           "on",
			VAESlicing:          "on",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-ltx-video-2b": {
		"bf16_distilled_8step": {
			QuantTag:       "bf16_distilled_8step",
			ModelRepo:      "Lightricks/LTX-Video",
			PipelineKind:   "comfy_ltx_video_2b",
			AllowPatterns:  []string{"ltxv-2b-0.9.8-distilled.safetensors"},
			AuxRepos:       []string{"comfyanonymous/flux_text_encoders::t5xxl_fp8_e4m3fn_scaled.safetensors"},
			DefaultSteps:   8,
			GuidanceScale:  "1.0",
			FixedSigmas:    "1.0,0.9937,0.9875,0.9812,0.975,0.9094,0.725,0.4219,0.0",
			VRAMGB:         12.0,
			DiskGB:         13,
			RequiresFP8GPU: false,
			SageAttention:  "on",
			FastFP8Matmul:  "off",
			VAETiling:      "on",
			VAESlicing:     "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"diffusers_bf16": {
			QuantTag:            "diffusers_bf16",
			ModelRepo:           "Lightricks/LTX-Video",
			PipelineKind:        "",
			IgnorePatterns:      []string{"ltx-video-*.safetensors", "ltxv-*.safetensors", "media/*"},
			DefaultSteps:        30,
			GuidanceScale:       "3.0",
			FixedSigmas:         "",
			VRAMGB:              15.5,
			ResidentThresholdGB: 48.4,
			ResidentVRAMGB:      22.0,
			DiskGB:              30,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			VAETiling:           "on",
			VAESlicing:          "on",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-wan21-t2v-13b": {
		"bf16_4step": {
			QuantTag:       "bf16_4step",
			ModelRepo:      "Comfy-Org/Wan-2.1",
			PipelineKind:   "comfy_wan21_13b",
			AllowPatterns:  []string{"split_files/diffusion_models/wan2.1_t2v_1.3B_bf16.safetensors", "split_files/text_encoders/umt5_xxl_int8_convrot.safetensors", "split_files/vae/wan_2.1_vae.safetensors"},
			AuxRepos:       []string{"Kijai/WanVideo_comfy::LoRAs/Wan2_1_self_forcing_1_3B/Wan2_1_self_forcing_dmd_1_3B_lora_rank_32_fp16.safetensors"},
			DefaultSteps:   4,
			GuidanceScale:  "1.0",
			VRAMGB:         11.5,
			DiskGB:         11,
			RequiresFP8GPU: false,
			SageAttention:  "on",
			FastFP8Matmul:  "off",
			VAETiling:      "on",
			VAESlicing:     "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"diffusers_fp32": {
			QuantTag:            "diffusers_fp32",
			ModelRepo:           "Wan-AI/Wan2.1-T2V-1.3B-Diffusers",
			PipelineKind:        "",
			DefaultSteps:        30,
			GuidanceScale:       "5.0",
			VRAMGB:              15.0,
			ResidentThresholdGB: 49.1,
			ResidentVRAMGB:      22.0,
			DiskGB:              31,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			VAETiling:           "on",
			VAESlicing:          "on",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-hunyuan-video-15-l4": {
		"fp16_4step": {
			QuantTag:     "fp16_4step",
			ModelRepo:    "Comfy-Org/Hunyuan-Video-1.5",
			PipelineKind: "comfy_hunyuan15_4step",
			AllowPatterns: []string{
				"split_files/diffusion_models/hunyuanvideo1.5_480p_t2v_fp16.safetensors",
				"split_files/loras/hunyuanvideo1.5_t2v_480p_lightx2v_4step_lora_rank_32_bf16.safetensors",
				"split_files/text_encoders/qwen_2.5_vl_7b_fp8_scaled.safetensors",
				"split_files/text_encoders/byt5_small_glyphxl_fp16.safetensors",
				"split_files/vae/hunyuanvideo15_vae_fp16.safetensors",
			},
			DefaultSteps:   4,
			GuidanceScale:  "1.0",
			VRAMGB:         19.5,
			DiskGB:         31,
			RequiresFP8GPU: false,
			SageAttention:  "on",
			FastFP8Matmul:  "off",
			VAETiling:      "on",
			VAESlicing:     "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		// FP8 CFG 蒸馏路线严禁叠加 LightX2V 4 步 LoRA，避免双重蒸馏导致废片。
		"fp8_cfg_distilled": {
			QuantTag:     "fp8_cfg_distilled",
			ModelRepo:    "Comfy-Org/Hunyuan-Video-1.5",
			PipelineKind: "comfy_hunyuan15_4step",
			AllowPatterns: []string{
				"split_files/diffusion_models/hunyuanvideo1.5_480p_t2v_cfg_distilled_fp8_scaled.safetensors",
				"split_files/text_encoders/qwen_2.5_vl_7b_fp8_scaled.safetensors",
				"split_files/text_encoders/byt5_small_glyphxl_fp16.safetensors",
				"split_files/vae/hunyuanvideo15_vae_fp16.safetensors",
			},
			AuxRepos:       nil,
			LoRARepo:       "",
			LoRAWeightName: "",
			DefaultSteps:   16,
			GuidanceScale:  "1.0",
			VRAMGB:         13.5,
			DiskGB:         23,
			RequiresFP8GPU: true,
			SageAttention:  "on",
			FastFP8Matmul:  "on",
			VAETiling:      "on",
			VAESlicing:     "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
	},
	// 其余显式声明单档 quant_tag 选择器的 L4 视频旗舰（与 video.yaml 100% 一致）
	"model-wan22-t2v-a14b-l4-4step": {
		"fp8_4step": {
			QuantTag:     "fp8_4step",
			ModelRepo:    "Comfy-Org/Wan-2.2",
			PipelineKind: "comfy_wan22_a14b_4step",
			AllowPatterns: []string{
				"split_files/diffusion_models/wan2.2_t2v_high_noise_14B_fp8_scaled.safetensors",
				"split_files/diffusion_models/wan2.2_t2v_low_noise_14B_fp8_scaled.safetensors",
				"split_files/loras/wan2.2_t2v_lightx2v_4steps_lora_v1.1_high_noise.safetensors",
				"split_files/loras/wan2.2_t2v_lightx2v_4steps_lora_v1.1_low_noise.safetensors",
				"split_files/text_encoders/umt5_xxl_int8_convrot.safetensors",
				"split_files/vae/wan_2.1_vae.safetensors",
			},
			DefaultSteps:   4,
			GuidanceScale:  "1.0",
			VRAMGB:         19.0,
			DiskGB:         38,
			RequiresFP8GPU: true,
			SageAttention:  "on",
			FastFP8Matmul:  "on",
			VAETiling:      "on",
			VAESlicing:     "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
	},
	"model-ltx-video-13b-distilled": {
		"fp8_distilled_8step": {
			QuantTag:       "fp8_distilled_8step",
			ModelRepo:      "Lightricks/LTX-Video",
			PipelineKind:   "comfy_ltx_video_13b",
			AllowPatterns:  []string{"ltxv-13b-0.9.8-distilled-fp8.safetensors"},
			AuxRepos:       []string{"comfyanonymous/flux_text_encoders::t5xxl_fp8_e4m3fn_scaled.safetensors"},
			DefaultSteps:   8,
			GuidanceScale:  "1.0",
			FixedSigmas:    "1.0,0.9937,0.9875,0.9812,0.975,0.9094,0.725,0.4219,0.0",
			VRAMGB:         18.5,
			DiskGB:         23,
			RequiresFP8GPU: true,
			SageAttention:  "on",
			FastFP8Matmul:  "on",
			VAETiling:      "on",
			VAESlicing:     "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
	},
}

func isVideoFP8QuantTag(quantTag string) bool {
	q := strings.ToLower(strings.TrimSpace(quantTag))
	switch q {
	case "fp8", "fp8_4step", "fp8_cfg_distilled", "fp8_distilled_8step":
		return true
	default:
		return strings.Contains(q, "fp8")
	}
}

// ResolveVideoQuantRoute 按视频配方定义与选中量化标签决议完整运行与资源路线。
// 命中多路线/声明式路由表时返回对应精确路线；其余单路线视频模型（含大卡旗舰与自定义视频配方）平滑透传原 spec 默认值。
func ResolveVideoQuantRoute(spec *catalog.ModelSpec, quantTag string) (VideoQuantRoute, bool) {
	if spec == nil {
		return VideoQuantRoute{}, false
	}
	isVideo := spec.Category == catalog.CategoryVideo ||
		strings.EqualFold(strings.TrimSpace(spec.Workflow.Engine), string(catalog.EngineDiffusersVideo))
	if !isVideo {
		return VideoQuantRoute{}, false
	}
	fallback := strings.TrimSpace(spec.Workflow.QuantTag)
	if fallback == "" {
		fallback = strings.TrimSpace(spec.DefaultQuant)
	}
	if _, inTable := videoQuantRouteTable[strings.TrimSpace(spec.ID)]; inTable {
		return resolveVideoQuantRouteByID(spec.ID, fallback, quantTag)
	}
	selected := strings.TrimSpace(quantTag)
	if selected == "" {
		selected = fallback
	}
	modelRepo := strings.TrimSpace(spec.ModelRepo)
	if modelRepo == "" {
		modelRepo = strings.TrimSpace(spec.Workflow.ModelID)
	}
	route := VideoQuantRoute{
		QuantTag:       selected,
		ModelRepo:      modelRepo,
		PipelineKind:   strings.TrimSpace(spec.Workflow.PipelineKind),
		AllowPatterns:  slices.Clone(spec.Workflow.AllowPatterns),
		IgnorePatterns: slices.Clone(spec.Workflow.IgnorePatterns),
		BaseRepo:       strings.TrimSpace(spec.Workflow.BaseRepo),
		AuxRepos:       slices.Clone(spec.Workflow.AuxRepos),
		LoRARepo:       strings.TrimSpace(spec.Workflow.LoRARepo),
		LoRAWeightName: strings.TrimSpace(spec.Workflow.LoRAWeightName),
		DefaultSteps:   spec.Workflow.Steps,
		GuidanceScale:  strings.TrimSpace(spec.Workflow.GuidanceScale),
		FixedSigmas:    strings.TrimSpace(spec.Workflow.FixedSigmas),
		VRAMGB:         spec.EstimatedVRAMGB,
		DiskGB:         spec.EstimatedDiskGB,
		RequiresFP8GPU: isVideoFP8QuantTag(selected) || strings.Contains(strings.ToLower(modelRepo), "-fp8"),
		SageAttention:  strings.TrimSpace(spec.Workflow.SageAttention),
		FastFP8Matmul:  strings.TrimSpace(spec.Workflow.FastFP8Matmul),
		VAETiling:      strings.TrimSpace(spec.Workflow.VAETiling),
		EncoderOffload: strings.TrimSpace(spec.Workflow.EncoderOffload),
		TeaCache:       strings.TrimSpace(spec.Workflow.TeaCache),
	}
	return route, true
}

func resolveVideoQuantRouteByID(recipeID, defaultQuant, quantTag string) (VideoQuantRoute, bool) {
	routes, ok := videoQuantRouteTable[strings.TrimSpace(recipeID)]
	if !ok {
		return VideoQuantRoute{}, false
	}
	key := strings.ToLower(strings.TrimSpace(quantTag))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(defaultQuant))
	}
	if key == "" {
		return VideoQuantRoute{}, false
	}
	if route, exists := routes[key]; exists {
		return route.clone(), true
	}
	return VideoQuantRoute{}, false
}

func isDiffusersVideoRecipe(rec RecipeOut) bool {
	if !rec.Builtin && shouldUseCustomStartCommand(rec) {
		return false
	}
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(nil, rec.WorkflowJSON, "engine", "")))
	if eng == string(catalog.EngineDiffusersVideo) || eng == "video-diffusers" || eng == "video" {
		return true
	}
	return eng == "" && strings.EqualFold(strings.TrimSpace(rec.Category), "video")
}

func resolveVideoQuantRouteForRecipe(rec RecipeOut, params map[string]any) (VideoQuantRoute, bool) {
	if !isDiffusersVideoRecipe(rec) {
		return VideoQuantRoute{}, false
	}
	defaultQuant := extractStringParam(nil, rec.WorkflowJSON, "quant_tag", rec.DefaultQuant)
	selected := extractStringParam(params, rec.WorkflowJSON, "quant_tag", defaultQuant)
	return resolveVideoQuantRouteByID(rec.ID, defaultQuant, selected)
}

// isVideoRouteModelRepo 判断 repo 是否为该配方默认仓库或任一已知量化路线仓库（用于区分切量化换仓与用户自定义第三方换仓）。
func isVideoRouteModelRepo(rec RecipeOut, repo string) bool {
	clean := strings.TrimSpace(repo)
	if clean == "" {
		return true
	}
	defaultRepo := rawModelName(rec, nil)
	if strings.EqualFold(clean, defaultRepo) {
		return true
	}
	routes, ok := videoQuantRouteTable[strings.TrimSpace(rec.ID)]
	if !ok {
		return false
	}
	for _, r := range routes {
		if r.ModelRepo != "" && strings.EqualFold(clean, r.ModelRepo) {
			return true
		}
	}
	return false
}
