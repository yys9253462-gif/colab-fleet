// 包 recipes 的生图模型量化路线决议器：将前端与部署请求中的 quant_tag 精确映射到仓库、管线、权重过滤、辅助仓、步数、引导系数、显存与磁盘账。
package recipes

import (
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

// ImageQuantRoute 描述单款生图配方在某一 quant_tag 档位下的完整执行、下载与显存/磁盘预算契约。
type ImageQuantRoute struct {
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
	VRAMGB              float64
	ResidentThresholdGB float64
	ResidentVRAMGB      float64
	DiskGB              float64
	RequiresFP8GPU      bool
	SageAttention       string
	FastFP8Matmul       string
	EncoderOffload      string
	TeaCache            string
}

func (r ImageQuantRoute) clone() ImageQuantRoute {
	out := r
	out.AllowPatterns = slices.Clone(r.AllowPatterns)
	out.IgnorePatterns = slices.Clone(r.IgnorePatterns)
	out.AuxRepos = slices.Clone(r.AuxRepos)
	return out
}

// imageQuantRouteTable 按 recipeID -> 小写 quant_tag 存储全部多档位及声明式生图量化路线。
// 每款配方的默认档位必须与 internal/catalog/models/image*.yaml 中的静态定义 100% 一致。
var imageQuantRouteTable = map[string]map[string]ImageQuantRoute{
	"model-qwen-image-21-turbo": {
		"comfy_int8_w4a8": {
			QuantTag:       "comfy_int8_w4a8",
			ModelRepo:      "Comfy-Org/Qwen-Image-2.1",
			PipelineKind:   "comfy_qwen_image_21_turbo",
			AllowPatterns:  []string{"diffusion_models/qwen_image_2.1_turbo_int8_convrot.safetensors", "text_encoders/qwen3vl_8b_w4a8.safetensors", "vae/qwen_image_2.1_vae_bf16.safetensors"},
			DefaultSteps:   8,
			GuidanceScale:  "1.0",
			VRAMGB:         16.5,
			DiskGB:         16,
			RequiresFP8GPU: false,
			SageAttention:  "off",
			FastFP8Matmul:  "off",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "Qwen/Qwen-Image-2.1-Turbo",
			PipelineKind:        "",
			DefaultSteps:        8,
			GuidanceScale:       "1.0",
			VRAMGB:              19.5,
			ResidentThresholdGB: 54.4,
			ResidentVRAMGB:      37.0,
			DiskGB:              34,
			RequiresFP8GPU:      false,
			SageAttention:       "off",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-qwen-image-21": {
		"comfy_int8_w4a8": {
			QuantTag:       "comfy_int8_w4a8",
			ModelRepo:      "Comfy-Org/Qwen-Image-2.1",
			PipelineKind:   "comfy_qwen_image_21",
			AllowPatterns:  []string{"diffusion_models/qwen_image_2.1_int8_convrot.safetensors", "text_encoders/qwen3vl_8b_w4a8.safetensors", "vae/qwen_image_2.1_vae_bf16.safetensors"},
			DefaultSteps:   25,
			GuidanceScale:  "1.0",
			VRAMGB:         16.5,
			DiskGB:         16,
			RequiresFP8GPU: false,
			SageAttention:  "off",
			FastFP8Matmul:  "off",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "Qwen/Qwen-Image-2.1",
			PipelineKind:        "",
			DefaultSteps:        40,
			GuidanceScale:       "4.0",
			VRAMGB:              23.5,
			ResidentThresholdGB: 55.4,
			ResidentVRAMGB:      38.0,
			DiskGB:              35,
			RequiresFP8GPU:      false,
			SageAttention:       "off",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-z-image-turbo": {
		"int8_convrot": {
			QuantTag:       "int8_convrot",
			ModelRepo:      "Comfy-Org/Z-Image-Turbo",
			PipelineKind:   "comfy_z_image_turbo",
			AllowPatterns:  []string{"split_files/diffusion_models/z_image_turbo_int8_convrot.safetensors", "split_files/text_encoders/qwen_3_4b_fp8_mixed.safetensors", "split_files/vae/ae.safetensors"},
			DefaultSteps:   8,
			GuidanceScale:  "1.0",
			VRAMGB:         15.0,
			DiskGB:         14,
			RequiresFP8GPU: true,
			SageAttention:  "on",
			FastFP8Matmul:  "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"fp8": {
			QuantTag:            "fp8",
			ModelRepo:           "Tongyi-MAI/Z-Image-Turbo",
			PipelineKind:        "",
			DefaultSteps:        9,
			GuidanceScale:       "0.0",
			VRAMGB:              15.5,
			ResidentThresholdGB: 34.0,
			ResidentVRAMGB:      22.0,
			DiskGB:              34,
			RequiresFP8GPU:      true,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "Tongyi-MAI/Z-Image-Turbo",
			PipelineKind:        "",
			DefaultSteps:        9,
			GuidanceScale:       "0.0",
			VRAMGB:              18.5,
			ResidentThresholdGB: 55.0,
			ResidentVRAMGB:      31.0,
			DiskGB:              34,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-z-image-base": {
		"int8_convrot": {
			QuantTag:       "int8_convrot",
			ModelRepo:      "Comfy-Org/Z-Image",
			PipelineKind:   "comfy_z_image",
			AllowPatterns:  []string{"split_files/diffusion_models/z_image_int8_convrot.safetensors", "split_files/text_encoders/qwen_3_4b_fp8_mixed.safetensors", "split_files/vae/ae.safetensors"},
			DefaultSteps:   25,
			GuidanceScale:  "4.0",
			VRAMGB:         15.0,
			DiskGB:         14,
			RequiresFP8GPU: true,
			SageAttention:  "off",
			FastFP8Matmul:  "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "Tongyi-MAI/Z-Image",
			PipelineKind:        "",
			DefaultSteps:        30,
			GuidanceScale:       "4.0",
			VRAMGB:              18.0,
			ResidentThresholdGB: 36.6,
			ResidentVRAMGB:      25.0,
			DiskGB:              34,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-qwen-image-2512-l4-gguf": {
		"q4_k_m_4step": {
			QuantTag:            "Q4_K_M_4step",
			ModelRepo:           "unsloth/Qwen-Image-2512-GGUF",
			PipelineKind:        "qwen_image_2512_gguf",
			AllowPatterns:       []string{"qwen-image-2512-Q4_K_M.gguf"},
			BaseRepo:            "Qwen/Qwen-Image-2512",
			LoRARepo:            "lightx2v/Qwen-Image-2512-Lightning",
			LoRAWeightName:      "Qwen-Image-2512-Lightning-4steps-V1.0-bf16.safetensors",
			DefaultSteps:        4,
			GuidanceScale:       "1.0",
			VRAMGB:              18.5,
			ResidentThresholdGB: 44.0,
			ResidentVRAMGB:      28.0,
			DiskGB:              34,
			RequiresFP8GPU:      false,
			SageAttention:       "off",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
		"q4_k_m_8step": {
			QuantTag:            "Q4_K_M_8step",
			ModelRepo:           "unsloth/Qwen-Image-2512-GGUF",
			PipelineKind:        "qwen_image_2512_gguf",
			AllowPatterns:       []string{"qwen-image-2512-Q4_K_M.gguf"},
			BaseRepo:            "Qwen/Qwen-Image-2512",
			LoRARepo:            "lightx2v/Qwen-Image-2512-Lightning",
			LoRAWeightName:      "Qwen-Image-2512-Lightning-8steps-V1.0-bf16.safetensors",
			DefaultSteps:        8,
			GuidanceScale:       "1.0",
			VRAMGB:              18.5,
			ResidentThresholdGB: 44.0,
			ResidentVRAMGB:      28.0,
			DiskGB:              34,
			RequiresFP8GPU:      false,
			SageAttention:       "off",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-krea2-raw": {
		"int8_convrot": {
			QuantTag:            "int8_convrot",
			ModelRepo:           "Comfy-Org/Krea-2",
			PipelineKind:        "comfy_krea2_raw",
			AllowPatterns:       []string{"diffusion_models/krea2_raw_int8_convrot.safetensors", "text_encoders/qwen3vl_4b_int8_convrot.safetensors", "vae/qwen_image_vae.safetensors"},
			DefaultSteps:        28,
			GuidanceScale:       "4.0",
			VRAMGB:              17.5,
			ResidentThresholdGB: 34.0,
			ResidentVRAMGB:      20.5,
			DiskGB:              20,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "krea/Krea-2-Raw",
			PipelineKind:        "",
			DefaultSteps:        28,
			GuidanceScale:       "4.0",
			VRAMGB:              26.0,
			ResidentThresholdGB: 59.2,
			ResidentVRAMGB:      40.0,
			DiskGB:              36,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-ideogram-46-dev": {
		"int8_convrot": {
			QuantTag:            "int8_convrot",
			ModelRepo:           "ideogram-ai/Ideogram-4.6-dev-Comfy",
			PipelineKind:        "comfy_ideogram_46",
			AllowPatterns:       []string{"diffusion_models/ideogram_4.6_int8_convrot.safetensors", "text_encoders/qwen3vl_8b_int8_convrot.safetensors", "loras/qwen3vl_8b_ideogram_4.6_magic_prompt_lora_bf16.safetensors", "vae/flux2-vae.safetensors"},
			DefaultSteps:        12,
			GuidanceScale:       "1.0",
			VRAMGB:              15.0,
			ResidentThresholdGB: 36.0,
			ResidentVRAMGB:      21.5,
			DiskGB:              22,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "ideogram-ai/Ideogram-4.6-dev",
			PipelineKind:        "",
			DefaultSteps:        12,
			GuidanceScale:       "1.0",
			VRAMGB:              26.0,
			ResidentThresholdGB: 62.6,
			ResidentVRAMGB:      42.0,
			DiskGB:              40,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-ernie-image": {
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "baidu/ERNIE-Image",
			PipelineKind:        "",
			DefaultSteps:        28,
			GuidanceScale:       "4.0",
			VRAMGB:              19.0,
			ResidentThresholdGB: 53.2,
			ResidentVRAMGB:      36.0,
			DiskGB:              34,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
		"fp8": {
			QuantTag:            "fp8",
			ModelRepo:           "baidu/ERNIE-Image",
			PipelineKind:        "",
			DefaultSteps:        28,
			GuidanceScale:       "4.0",
			VRAMGB:              15.5,
			ResidentThresholdGB: 42.0,
			ResidentVRAMGB:      28.5,
			DiskGB:              34,
			RequiresFP8GPU:      true,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-ernie-image-turbo": {
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "baidu/ERNIE-Image-Turbo",
			PipelineKind:        "",
			DefaultSteps:        8,
			GuidanceScale:       "1.0",
			VRAMGB:              19.0,
			ResidentThresholdGB: 53.2,
			ResidentVRAMGB:      36.0,
			DiskGB:              34,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
		"fp8": {
			QuantTag:            "fp8",
			ModelRepo:           "baidu/ERNIE-Image-Turbo",
			PipelineKind:        "",
			DefaultSteps:        8,
			GuidanceScale:       "1.0",
			VRAMGB:              15.5,
			ResidentThresholdGB: 42.0,
			ResidentVRAMGB:      28.5,
			DiskGB:              34,
			RequiresFP8GPU:      true,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-flux2-klein-4b": {
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "black-forest-labs/FLUX.2-klein-4B",
			PipelineKind:        "",
			IgnorePatterns:      []string{"flux-2-klein-4b.safetensors"},
			DefaultSteps:        4,
			GuidanceScale:       "1.0",
			VRAMGB:              12.0,
			ResidentThresholdGB: 29.8,
			ResidentVRAMGB:      19.0,
			DiskGB:              18,
			RequiresFP8GPU:      false,
			SageAttention:       "auto",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
		"fp8": {
			QuantTag:            "fp8",
			ModelRepo:           "black-forest-labs/FLUX.2-klein-4B",
			PipelineKind:        "",
			IgnorePatterns:      []string{"flux-2-klein-4b.safetensors"},
			DefaultSteps:        4,
			GuidanceScale:       "1.0",
			VRAMGB:              10.5,
			ResidentThresholdGB: 24.0,
			ResidentVRAMGB:      15.0,
			DiskGB:              18,
			RequiresFP8GPU:      true,
			SageAttention:       "auto",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-longcat-image": {
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "meituan-longcat/LongCat-Image",
			PipelineKind:        "",
			DefaultSteps:        28,
			GuidanceScale:       "4.0",
			VRAMGB:              18.5,
			ResidentThresholdGB: 49.7,
			ResidentVRAMGB:      34.0,
			DiskGB:              32,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
		"fp8": {
			QuantTag:            "fp8",
			ModelRepo:           "meituan-longcat/LongCat-Image",
			PipelineKind:        "",
			DefaultSteps:        28,
			GuidanceScale:       "4.0",
			VRAMGB:              15.0,
			ResidentThresholdGB: 38.0,
			ResidentVRAMGB:      27.0,
			DiskGB:              32,
			RequiresFP8GPU:      true,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-chroma1-hd": {
		"fp8_mixed": {
			QuantTag:       "fp8_mixed",
			ModelRepo:      "Comfy-Org/Chroma1-HD",
			PipelineKind:   "comfy_chroma1_hd",
			AllowPatterns:  []string{"split_files/diffusion_models/Chroma1-HD-fp8mixed.safetensors"},
			AuxRepos:       []string{"comfyanonymous/flux_text_encoders::t5xxl_fp8_e4m3fn_scaled.safetensors", "Comfy-Org/Z-Image-Turbo::split_files/vae/ae.safetensors"},
			DefaultSteps:   26,
			GuidanceScale:  "3.5",
			VRAMGB:         16.5,
			DiskGB:         16,
			RequiresFP8GPU: true,
			SageAttention:  "on",
			FastFP8Matmul:  "on",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"bf16": {
			QuantTag:            "bf16",
			ModelRepo:           "lodestones/Chroma1-HD",
			PipelineKind:        "",
			DefaultSteps:        28,
			GuidanceScale:       "3.5",
			VRAMGB:              20.0,
			ResidentThresholdGB: 47.0,
			ResidentVRAMGB:      32.0,
			DiskGB:              32,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-moss-image-kromoss": {
		"int8_dmd_8step": {
			QuantTag:       "int8_dmd_8step",
			ModelRepo:      "Comfy-Org/MOSS-Image",
			PipelineKind:   "comfy_moss_image",
			AllowPatterns:  []string{"diffusion_models/moss_image_sft_int8_convrot.safetensors", "text_encoders/qwen3.5_9b_w4a8_gptq.safetensors", "vae/flux2-vae_small.safetensors"},
			AuxRepos:       []string{"lodestones/MOSS-Image-SFT-8-steps-dmd::lora.safetensors"},
			DefaultSteps:   8,
			GuidanceScale:  "1.0",
			VRAMGB:         15.5,
			DiskGB:         16,
			RequiresFP8GPU: false,
			SageAttention:  "on",
			FastFP8Matmul:  "off",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
		"int8_sft_25step": {
			QuantTag:       "int8_sft_25step",
			ModelRepo:      "Comfy-Org/MOSS-Image",
			PipelineKind:   "comfy_moss_image",
			AllowPatterns:  []string{"diffusion_models/moss_image_sft_int8_convrot.safetensors", "text_encoders/qwen3.5_9b_w4a8_gptq.safetensors", "vae/flux2-vae_small.safetensors"},
			AuxRepos:       nil,
			DefaultSteps:   25,
			GuidanceScale:  "2.5",
			VRAMGB:         14.5,
			DiskGB:         15,
			RequiresFP8GPU: false,
			SageAttention:  "on",
			FastFP8Matmul:  "off",
			EncoderOffload: "off",
			TeaCache:       "off",
		},
	},
	// 其余声明 quant_tag 选择器的 3 款新增 L4 旗舰（单档位，与 image_l4_plus.yaml 100% 一致）
	"model-krea2-turbo": {
		"int8_convrot": {
			QuantTag:            "int8_convrot",
			ModelRepo:           "Comfy-Org/Krea-2",
			PipelineKind:        "comfy_krea2_turbo",
			AllowPatterns:       []string{"diffusion_models/krea2_turbo_int8_convrot.safetensors", "text_encoders/qwen3vl_4b_int8_convrot.safetensors", "vae/qwen_image_vae.safetensors"},
			DefaultSteps:        8,
			GuidanceScale:       "1.0",
			VRAMGB:              17.5,
			ResidentThresholdGB: 34.0,
			ResidentVRAMGB:      20.5,
			DiskGB:              20,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-flux2-klein-9b-kv": {
		"fp8": {
			QuantTag:            "fp8",
			ModelRepo:           "black-forest-labs/FLUX.2-klein-9b-kv-fp8",
			PipelineKind:        "comfy_flux2_klein_9b",
			AllowPatterns:       []string{"flux-2-klein-9b-kv-fp8.safetensors"},
			AuxRepos:            []string{"Comfy-Org/Flux-2-Klein-9B::split_files/text_encoders/qwen_3_8b_fp8mixed.safetensors", "Comfy-Org/Flux-2-Klein-9B::split_files/vae/flux2-vae.safetensors"},
			DefaultSteps:        4,
			GuidanceScale:       "1.0",
			VRAMGB:              18.0,
			ResidentThresholdGB: 29.0,
			ResidentVRAMGB:      20.5,
			DiskGB:              20,
			RequiresFP8GPU:      true,
			SageAttention:       "on",
			FastFP8Matmul:       "on",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
	"model-p-image-oss": {
		"w4a8_int8": {
			QuantTag:            "w4a8_int8",
			ModelRepo:           "PrunaAI/P-Image-OSS-Comfy",
			PipelineKind:        "comfy_p_image_oss",
			AllowPatterns:       []string{"diffusion_models/p-image-oss_w4a8.safetensors", "text_encoders/p-image-oss_text_encoder_w4a8.safetensors", "vae/p-image-oss_vae_int8_convrot.safetensors"},
			DefaultSteps:        8,
			GuidanceScale:       "1.0",
			VRAMGB:              19.0,
			ResidentThresholdGB: 36.0,
			ResidentVRAMGB:      22.0,
			DiskGB:              22,
			RequiresFP8GPU:      false,
			SageAttention:       "on",
			FastFP8Matmul:       "off",
			EncoderOffload:      "on",
			TeaCache:            "off",
		},
	},
}

// ResolveImageQuantRoute 按生图配方定义与选中量化标签决议完整运行与资源路线。
// quantTag 为空时回退读取配方的 workflow.quant_tag 或 default_quant。
func ResolveImageQuantRoute(recipe *catalog.ModelSpec, quantTag string) (ImageQuantRoute, bool) {
	if recipe == nil {
		return ImageQuantRoute{}, false
	}
	fallback := strings.TrimSpace(recipe.Workflow.QuantTag)
	if fallback == "" {
		fallback = strings.TrimSpace(recipe.DefaultQuant)
	}
	return resolveImageQuantRouteByID(recipe.ID, fallback, quantTag)
}

func resolveImageQuantRouteByID(recipeID, defaultQuant, quantTag string) (ImageQuantRoute, bool) {
	routes, ok := imageQuantRouteTable[strings.TrimSpace(recipeID)]
	if !ok {
		return ImageQuantRoute{}, false
	}
	key := strings.ToLower(strings.TrimSpace(quantTag))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(defaultQuant))
	}
	if key == "" {
		return ImageQuantRoute{}, false
	}
	if route, exists := routes[key]; exists {
		return route.clone(), true
	}
	return ImageQuantRoute{}, false
}

func isDiffusersImageRecipe(rec RecipeOut) bool {
	if !rec.Builtin && shouldUseCustomStartCommand(rec) {
		return false
	}
	eng := strings.ToLower(strings.TrimSpace(extractStringParam(nil, rec.WorkflowJSON, "engine", "")))
	if eng == string(catalog.EngineDiffusersImage) || eng == "image" {
		return true
	}
	return eng == "" && strings.EqualFold(strings.TrimSpace(rec.Category), "image")
}

func resolveImageQuantRouteForRecipe(rec RecipeOut, params map[string]any) (ImageQuantRoute, bool) {
	if !isDiffusersImageRecipe(rec) {
		return ImageQuantRoute{}, false
	}
	defaultQuant := extractStringParam(nil, rec.WorkflowJSON, "quant_tag", rec.DefaultQuant)
	selected := extractStringParam(params, rec.WorkflowJSON, "quant_tag", defaultQuant)
	return resolveImageQuantRouteByID(rec.ID, defaultQuant, selected)
}

// isImageRouteModelRepo 判断 repo 是否为该配方默认仓库或任一已知量化路线仓库（用于区分切量化换仓与用户自定义第三方换仓）。
func isImageRouteModelRepo(rec RecipeOut, repo string) bool {
	clean := strings.TrimSpace(repo)
	if clean == "" {
		return true
	}
	defaultRepo := rawModelName(rec, nil)
	if strings.EqualFold(clean, defaultRepo) {
		return true
	}
	routes, ok := imageQuantRouteTable[strings.TrimSpace(rec.ID)]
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
