// 包 catalog 的内置视频模型能力矩阵与参考图校验器，供控制面与统一推理网关共用。
package catalog

import (
	"errors"
	"strings"
)

// VideoControls 描述内置视频模型的首帧/尾帧参考图支持情况与同卡内置中文改写能力。
type VideoControls struct {
	// Known 标识是否为已登记的内置视频模型（含多路线回退仓库）；未知自定义模型为 false。
	Known bool
	// SupportsFirstFrame 标识是否支持传入首帧参考图进行图生视频（image_url / image）。
	SupportsFirstFrame bool
	// SupportsLastFrame 标识是否支持传入尾帧参考图进行首尾帧约束（last_image_url / last_image）。
	SupportsLastFrame bool
	// NativeChinese 标识底座文本编码器或同卡改写链路是否原生友好支持中文提示词。
	NativeChinese bool
	// BuiltinPromptRewrite 标识是否具备零额外显卡与零额外权重下载的内置提示词改写能力。
	BuiltinPromptRewrite bool
	// RewriteMode 标识内置改写模式枚举（如 builtin_h3_qwen3vl）；无内置改写器时为空字符串。
	RewriteMode string
	// RewriteHint 面向前端与调用方的简体中文能力提示与提示词撰写建议。
	RewriteHint string
}

var (
	videoControlsMiniMaxH3 = VideoControls{
		Known:                true,
		SupportsFirstFrame:   true,
		SupportsLastFrame:    true,
		NativeChinese:        true,
		BuiltinPromptRewrite: true,
		RewriteMode:          "builtin_h3_qwen3vl",
		RewriteHint:          "内置 Qwen3-VL 同卡原地将中文自动改写为三段式英文 H3-Context-IR（零额外显卡、零额外权重下载），原生支持首帧与尾帧参考图",
	}
	videoControlsLTX25 = VideoControls{
		Known:              true,
		SupportsFirstFrame: true,
		SupportsLastFrame:  false,
		NativeChinese:      false,
		RewriteHint:        "支持首帧参考图（零额外下载）；官方未内置中文改写器，推荐英文提示词",
	}
	videoControlsWan22TI2V5B = VideoControls{
		Known:              true,
		SupportsFirstFrame: true,
		SupportsLastFrame:  false,
		NativeChinese:      true,
		RewriteHint:        "支持首帧参考图生视频（零额外下载）；UMT5 原生支持中英文提示词",
	}
	videoControlsLTXVideo = VideoControls{
		Known:              true,
		SupportsFirstFrame: true,
		SupportsLastFrame:  false,
		NativeChinese:      false,
		RewriteHint:        "支持首帧图生视频（零额外下载）；T5 英文底座推荐英文提示词",
	}
	videoControlsWanPureT2V = VideoControls{
		Known:         true,
		NativeChinese: true,
		RewriteHint:   "纯文生视频模型（不支持参考图）；UMT5 原生支持中英文提示词",
	}
	videoControlsWan22Ambiguous = VideoControls{
		Known:         true,
		NativeChinese: true,
		RewriteHint:   "同仓多配方未消歧，默认按纯文生保守处理（不支持参考图）；UMT5 原生支持中英文提示词",
	}
	videoControlsHunyuan15 = VideoControls{
		Known:         true,
		NativeChinese: true,
		RewriteHint:   "纯文生视频模型（不支持参考图）；Qwen2.5-VL 与 byT5 原生支持中英文提示词",
	}
	videoControlsKandinsky5 = VideoControls{
		Known:         true,
		NativeChinese: true,
		RewriteHint:   "纯文生视频模型（不支持参考图）；Qwen2.5-VL 原生支持中英文提示词",
	}
	videoControlsHelios = VideoControls{
		Known:         true,
		NativeChinese: true,
		RewriteHint:   "纯文生视频模型（不支持参考图）；支持中英文提示词，复杂运镜推荐英文短句",
	}
)

// ValidateMediaRefs 校验请求携带的首帧/尾帧参考图是否受当前视频模型支持。
// 未知自定义模型（!c.Known）直接返回 nil 透传，已知模型不兼容时返回明确简体中文报错。
func (c VideoControls) ValidateMediaRefs(hasFirstFrame, hasLastFrame bool) error {
	if !hasFirstFrame && !hasLastFrame {
		return nil
	}
	if !c.Known {
		return nil
	}
	if hasFirstFrame && hasLastFrame && !c.SupportsFirstFrame && !c.SupportsLastFrame {
		return errors.New("当前视频模型仅支持纯文生视频，不支持传入首帧参考图（image_url）或尾帧参考图（last_image_url）")
	}
	if hasFirstFrame && !c.SupportsFirstFrame {
		return errors.New("当前视频模型仅支持纯文生视频，不支持传入首帧参考图（image_url）")
	}
	if hasLastFrame && !c.SupportsLastFrame {
		if c.SupportsFirstFrame {
			return errors.New("当前视频模型仅支持首帧参考图，不支持传入尾帧参考图（last_image_url）")
		}
		return errors.New("当前视频模型仅支持纯文生视频，不支持传入尾帧参考图（last_image_url）")
	}
	return nil
}

// BuiltinVideoControls 按单一模型标识（仓库名、短名、配方编号或管线标识）返回内置视频能力矩阵。
// 遇到同仓多配方且无消歧入参的 Comfy-Org/Wan-2.2 时，保守返回纯文生能力以防误放行 A14B 图生请求。
func BuiltinVideoControls(model string) VideoControls {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "model-minimax-h3", "minimaxai/minimax-h3", "minimax-h3", "modular_minimax_h3":
		return videoControlsMiniMaxH3
	case "model-ltx25-diffusers", "unsloth/ltx-2.5-fp8", "ltx-2.5-fp8":
		return videoControlsLTX25
	case "model-wan22-ti2v-5b", "comfy_wan22_5b",
		"wan-ai/wan2.2-ti2v-5b-diffusers", "wan2.2-ti2v-5b-diffusers", "wan2.2-ti2v-5b":
		return videoControlsWan22TI2V5B
	case "model-ltx-video-2b", "comfy_ltx_video_2b",
		"model-ltx-video-13b-distilled", "comfy_ltx_video_13b",
		"lightricks/ltx-video", "ltx-video":
		return videoControlsLTXVideo
	case "model-wan22-t2v-a14b", "wan-ai/wan2.2-t2v-a14b-diffusers", "wan2.2-t2v-a14b-diffusers", "wan2.2-t2v-a14b",
		"model-wan22-t2v-a14b-l4-4step", "comfy_wan22_a14b_4step",
		"model-wan21-t2v-13b", "comfy_wan21_13b", "comfy-org/wan-2.1", "wan-2.1",
		"wan-ai/wan2.1-t2v-1.3b-diffusers", "wan2.1-t2v-1.3b-diffusers":
		return videoControlsWanPureT2V
	case "comfy-org/wan-2.2", "wan-2.2":
		return videoControlsWan22Ambiguous
	case "model-hunyuan-video-15-l4", "comfy_hunyuan15_4step",
		"comfy-org/hunyuan-video-1.5", "hunyuan-video-1.5":
		return videoControlsHunyuan15
	case "model-kandinsky5-t2v-lite", "comfy_kandinsky5_lite",
		"kandinskylab/kandinsky-5.0-t2v-lite-distilled16steps-5s", "kandinsky-5.0-t2v-lite-distilled16steps-5s",
		"kandinskylab/kandinsky-5.0-t2v-lite-sft-5s-diffusers", "kandinsky-5.0-t2v-lite-sft-5s-diffusers":
		return videoControlsKandinsky5
	case "model-helios-distilled", "bestwishysh/helios-distilled", "helios-distilled":
		return videoControlsHelios
	default:
		return VideoControls{}
	}
}

// BuiltinVideoControlsForBackend 结合仓库名、管线标识与配方编号消歧并返回精确视频能力矩阵。
// 消歧优先级依次为：recipeID -> pipelineKind -> model。
func BuiltinVideoControlsForBackend(model, pipelineKind, recipeID string) VideoControls {
	if id := strings.TrimSpace(recipeID); id != "" {
		if ctrl := BuiltinVideoControls(id); ctrl.Known {
			return ctrl
		}
	}
	if pk := strings.TrimSpace(pipelineKind); pk != "" {
		if ctrl := BuiltinVideoControls(pk); ctrl.Known {
			return ctrl
		}
	}
	return BuiltinVideoControls(model)
}

// BuiltinVideoControlsForSpec 按完整模型声明返回内置视频能力矩阵，非视频类别直接返回未登记零值。
func BuiltinVideoControlsForSpec(spec ModelSpec) VideoControls {
	if spec.Category != "" && spec.Category != CategoryVideo && spec.Protocol() != ProtocolVideo {
		return VideoControls{}
	}
	model := strings.TrimSpace(spec.ModelRepo)
	if model == "" {
		model = strings.TrimSpace(spec.Workflow.ModelID)
	}
	return BuiltinVideoControlsForBackend(model, spec.Workflow.PipelineKind, spec.ID)
}
