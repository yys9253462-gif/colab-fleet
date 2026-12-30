package catalog

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// AudioControls 描述内置语音与音乐运行时可消费的调优与音色控制能力。
// 调用方在查询前需先确认目标部署对应内置配方。
type AudioControls struct {
	Speed, Steps, Seed bool
	// Clone 是否支持用「我的音色」里的参考录音克隆声音。
	Clone bool
	// Instructions 是否支持通过独立 instructions 控制字段传入方言、情绪或音色描述指令。
	Instructions bool
	// TrainFamily 可加载哪一类训练音色（voxcpm2 / omnivoice / qwen3tts），空表示不支持。
	TrainFamily string
	// SGLangOmni 标识当前能力矩阵是否对应 SGLang Omni 后端（强制禁用 lora_id 与 steps）。
	SGLangOmni bool
	// NativeStream 标识后端是否支持原生字节级增量流式出声（区别于整句声码后吐帧）。
	NativeStream bool
	// RequiresRefText 标识参考音克隆时后端强制要求同时提供参考录音与对应文本（如 dots.tts-mf）。
	RequiresRefText bool
	voice           string
}

// ASRControls 描述内置语音转写（ASR）运行时的精确推理与批处理能力矩阵。
type ASRControls struct {
	// Known 标识是否为已知内置语音转写模型。
	Known bool
	// Engine 对应的底层转写引擎标识（faster_whisper_asr / whisper_asr / qwen3_asr / sensevoice_asr / fun_asr_nano）。
	Engine string
	// ComputeTypes 支持的计算精度选项（如 float16 / int8_float16 / bf16）。
	ComputeTypes []string
	// SupportsVAD 是否启用或支持人声活动检测长音频切分（Silero VAD / fsmn-vad）。
	SupportsVAD bool
	// SupportsBatched 是否支持批处理并行加速。
	SupportsBatched bool
	// SupportsHotwords 是否支持原生热词/提示词偏置（如 Fun-ASR-Nano）。
	SupportsHotwords bool
	// SupportsSGLangOmni 是否具备官方 SGLang Omni 高并发后端适配。
	SupportsSGLangOmni bool
}

// CustomVoiceSpec 描述已保存在「我的音色」（voice_profiles）中的自定义或训练音色元信息。
type CustomVoiceSpec struct {
	// Name 音色显示名称，用于生成可读中文错误提示。
	Name string
	// Kind 音色类型（如 "clone" 表示参考录音克隆，"lora" 表示专属训练音色）。
	Kind string
	// TrainModel 训练音色所属模型系列（voxcpm2 / omnivoice / qwen3tts），克隆音色为空。
	TrainModel string
}

// SupportsCustomVoice 返回当前内置音频模型是否支持绑定「我的音色」（克隆参考录音或训练专属音色）。
func (c AudioControls) SupportsCustomVoice() bool {
	return c.Clone || strings.TrimSpace(c.TrainFamily) != ""
}

// SupportsInstructions 返回当前内置音频模型是否开放独立 instructions（方言/风格/音色描述）控制字段。
func (c AudioControls) SupportsInstructions() bool {
	return c.Instructions
}

// ValidateInstructions 校验独立 instructions（方言/风格/音色描述）控制参数。
func (c AudioControls) ValidateInstructions(instructions string) error {
	trimmed := strings.TrimSpace(instructions)
	if trimmed == "" {
		return nil
	}
	if !c.Instructions {
		return errors.New("该模型不支持通过 instructions 传入方言或音色指令，请省略 instructions")
	}
	for _, r := range trimmed {
		if r == 0x7F || (r < 0x20 && r != '\n' && r != '\r' && r != '\t') {
			return errors.New("instructions 包含非法控制字符")
		}
	}
	if len([]rune(trimmed)) > 512 {
		return errors.New("instructions 音色或方言指令最长允许 512 字符")
	}
	return nil
}

// IsKnown 返回当前控制对象是否对应已知内置语音/音乐合成模型家族。
func (c AudioControls) IsKnown() bool {
	return c.Speed || c.Steps || c.Seed || c.Clone || c.Instructions || strings.TrimSpace(c.TrainFamily) != "" || strings.TrimSpace(c.voice) != ""
}

// ValidateCustomVoice 校验指定的自定义或训练音色是否与当前模型兼容，不兼容时返回明确中文说明。
func (c AudioControls) ValidateCustomVoice(custom CustomVoiceSpec) error {
	kind := strings.ToLower(strings.TrimSpace(custom.Kind))
	name := strings.TrimSpace(custom.Name)
	if name == "" {
		name = "所选音色"
	}
	if kind == "lora" {
		trainFamily := strings.ToLower(strings.TrimSpace(custom.TrainModel))
		if c.TrainFamily == "" || trainFamily == "" || !strings.EqualFold(c.TrainFamily, trainFamily) {
			if c.SGLangOmni {
				return fmt.Errorf("当前高并发 SGLang Omni 引擎暂不支持专属训练音色「%s」热加载，请改用原生单路配方部署", name)
			}
			label := TrainModelLabel(trainFamily)
			if label == "" {
				return fmt.Errorf("当前模型不支持训练音色「%s」", name)
			}
			return fmt.Errorf("「%s」是用 %s 训练的音色，只能用于 %s 部署", name, label, label)
		}
		return nil
	}
	if !c.Clone {
		return fmt.Errorf("当前模型不支持克隆音色「%s」，请改用 VoxCPM2、Qwen3-TTS Base（1.7B/0.6B）、CosyVoice3、IndexTTS-2.5、MOSS-TTS、Drama-3、ZONOS3-Mini、Ming-3.0-tts、Fish S2 Pro、dots.tts-mf、OmniVoice 或 Chatterbox 部署", name)
	}
	return nil
}

// AcceptsCustomVoice 返回当前内置音频模型是否兼容指定的自定义或训练音色。
func (c AudioControls) AcceptsCustomVoice(custom CustomVoiceSpec) bool {
	return c.ValidateCustomVoice(custom) == nil
}

// Validate 校验内置音频控制参数（仅核验内置/默认音色，不联查自定义音色库）。
func (c AudioControls) Validate(voice, format string, speed float64, hasSteps, hasSeed bool) error {
	return c.ValidateWithCustomVoice(voice, format, speed, hasSteps, hasSeed, nil)
}

// ValidateWithCustomVoice 校验音频控制参数，并支持联查调用方提供的自定义音色库（如 voice_profiles）。
// 对于非默认占位的音色名，优先通过 resolveCustom 查询是否命中已保存音色：
// - 命中时按克隆能力与训练模型系列校验兼容性（确保与网关合成路由口径一致）；
// - 未命中时回退至内置音色表校验（AcceptsVoice）；
// - resolveCustom 为 nil 时退化为纯内置校验。
func (c AudioControls) ValidateWithCustomVoice(
	voice, format string,
	speed float64,
	hasSteps, hasSeed bool,
	resolveCustom func(voice string) (CustomVoiceSpec, bool, error),
) error {
	if format != "" && !strings.EqualFold(strings.TrimSpace(format), "wav") {
		return errors.New("该内置音频模型仅输出 WAV，请使用 response_format=wav")
	}
	if err := c.validateVoiceWithCustom(voice, resolveCustom); err != nil {
		return err
	}
	switch {
	case !c.Speed && speed != 1:
		return errors.New("该模型不支持调整语速，请省略 speed 或设为 1")
	case c.Speed && (speed < 0.25 || speed > 4.0):
		return errors.New("语速 speed 需在 0.25~4.0 之间")
	case hasSteps && !c.Steps:
		return errors.New("该模型不支持调整推理步数，请省略 steps")
	case hasSeed && !c.Seed:
		return errors.New("该模型不支持指定随机种子，请省略 seed")
	}
	return nil
}

// ValidateRequest 统一校验内置音频模型的全部控制参数（含音色、格式、语速、步数、种子与 instructions 方言/风格指令），
// 消除控制面与网关分头调用导致的双口径分裂（P1-058 / A23-01 / A19-04）。
func (c AudioControls) ValidateRequest(
	voice, format string,
	speed float64,
	hasSteps, hasSeed bool,
	instructions string,
	resolveCustom func(voice string) (CustomVoiceSpec, bool, error),
) error {
	if err := c.ValidateWithCustomVoice(voice, format, speed, hasSteps, hasSeed, resolveCustom); err != nil {
		return err
	}
	return c.ValidateInstructions(instructions)
}

func (c AudioControls) validateVoiceWithCustom(voice string, resolveCustom func(voice string) (CustomVoiceSpec, bool, error)) error {
	if isDefaultVoiceAlias(voice) {
		return nil
	}
	// 不支持自定义音色的内置模型（如 MiniMax-Music3、Kokoro-82M）在命中自身合法内置音色或自由描述时直接放行，
	// 避免合法发音人/曲风碰巧与「我的音色」库重名时被误拦，与网关合成路由口径保持一致。
	if !c.SupportsCustomVoice() && c.AcceptsVoice(voice) {
		return nil
	}
	if resolveCustom != nil {
		spec, found, err := resolveCustom(voice)
		if err != nil {
			return err
		}
		if found {
			if strings.TrimSpace(spec.Name) == "" {
				spec.Name = strings.TrimSpace(voice)
			}
			return c.ValidateCustomVoice(spec)
		}
	}
	if !c.AcceptsVoice(voice) {
		return errors.New("该模型不支持此音色，请选择模型提供的音色或使用默认音色")
	}
	return nil
}

// IsSGLangOmniAudioBackend 判断给定后端名或管线标识是否属于 SGLang Omni 语音引擎。
func IsSGLangOmniAudioBackend(audioBackend, pipelineKind string) bool {
	if strings.EqualFold(strings.TrimSpace(audioBackend), "sglang-omni") {
		return true
	}
	pk := strings.ToLower(strings.TrimSpace(pipelineKind))
	if strings.HasSuffix(pk, "_sglang_omni") {
		return true
	}
	switch pk {
	case "drama3_sglang_omni", "zonos3_mini", "ming3_tts", "fish_s2_pro",
		"voxcpm2_sglang_omni", "qwen3_tts_sglang_omni", "qwen3_tts_06b_sglang_omni",
		"cosyvoice3_sglang_omni", "dots_tts_sglang_omni":
		return true
	default:
		return false
	}
}

// applySGLangOmniAudioConstraints 针对 SGLang Omni 锁版协议统一收口真实能力：
// 1. 禁用专属训练音色（lora_id）与推理步数（steps），避免前端或网关透传无效字段；
// 2. 区分原生增量流式声码（如 VoxCPM2/Qwen3-TTS/ZONOS3/Ming3/Fish S2/dots.tts-mf）与整句流匹配声码（CosyVoice3）。
func applySGLangOmniAudioConstraints(ctrl AudioControls, model, pipelineKind string) AudioControls {
	ctrl.SGLangOmni = true
	ctrl.TrainFamily = ""
	ctrl.Steps = false
	lowModel := strings.ToLower(strings.TrimSpace(model))
	lowPK := strings.ToLower(strings.TrimSpace(pipelineKind))
	switch {
	case strings.Contains(lowPK, "cosyvoice3") || strings.Contains(lowModel, "cosyvoice3"):
		ctrl.Clone = true
		ctrl.Instructions = true
		ctrl.NativeStream = false
	case strings.Contains(lowPK, "dots_tts") || strings.Contains(lowModel, "dots.tts-mf"):
		ctrl.Clone = true
		ctrl.RequiresRefText = true
		ctrl.NativeStream = true
	case strings.Contains(lowPK, "qwen3_tts_06b") || strings.Contains(lowModel, "qwen3-tts-12hz-0.6b-base"):
		ctrl.Clone = true
		ctrl.NativeStream = true
	case strings.Contains(lowPK, "qwen3_tts") || strings.Contains(lowModel, "customvoice"):
		// CustomVoice 检查点在 SGLang Omni 中不支持参考音克隆（传 references 会 400），仅用内置说话人。
		ctrl.Clone = false
		ctrl.voice = "qwen"
		ctrl.NativeStream = true
	default:
		ctrl.NativeStream = true
	}
	return ctrl
}

// BuiltinAudioControlsForBackend 结合仓库名、audio_backend 与 pipeline_kind 返回精确语音/音乐控制能力矩阵。
func BuiltinAudioControlsForBackend(model, audioBackend, pipelineKind string) AudioControls {
	ctrl := BuiltinAudioControls(model)
	if !ctrl.IsKnown() && strings.TrimSpace(pipelineKind) != "" {
		ctrl = BuiltinAudioControls(pipelineKind)
	}
	if !ctrl.IsKnown() {
		return AudioControls{}
	}
	if IsSGLangOmniAudioBackend(audioBackend, pipelineKind) {
		return applySGLangOmniAudioConstraints(ctrl, model, pipelineKind)
	}
	return ctrl
}

// BuiltinAudioControlsForSpec 按完整模型声明返回精确的语音/音乐合成控制能力矩阵（自动区分原生 T4 档与 L4 SGLang Omni 档）。
func BuiltinAudioControlsForSpec(spec ModelSpec) AudioControls {
	if spec.Protocol() == ProtocolAudioTranscriptions {
		return AudioControls{}
	}
	return BuiltinAudioControlsForBackend(spec.ModelRepo, spec.Workflow.AudioBackend, spec.Workflow.PipelineKind)
}

func BuiltinAudioControls(model string) AudioControls {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "hexgrad/kokoro-82m", "kokoro-82m":
		return AudioControls{Speed: true, NativeStream: true, voice: "kokoro"}
	case "qwen/qwen3-tts-12hz-1.7b-customvoice", "qwen3-tts-12hz-1.7b-customvoice":
		return AudioControls{voice: "qwen", TrainFamily: "qwen3tts"}
	case "model-qwen3-tts-l4", "qwen3_tts_sglang_omni":
		return AudioControls{voice: "qwen", SGLangOmni: true, NativeStream: true}
	case "qwen/qwen3-tts-12hz-1.7b-voicedesign", "qwen3-tts-12hz-1.7b-voicedesign":
		return AudioControls{voice: "description", TrainFamily: "qwen3tts"}
	case "qwen/qwen3-tts-12hz-1.7b-base", "qwen3-tts-12hz-1.7b-base":
		return AudioControls{Clone: true}
	case "qwen/qwen3-tts-12hz-0.6b-base", "qwen3-tts-12hz-0.6b-base", "model-qwen3-tts-06b-l4", "qwen3_tts_06b_sglang_omni":
		return AudioControls{Clone: true, SGLangOmni: true, NativeStream: true}
	case "funaudiollm/fun-cosyvoice3-0.5b-2512", "fun-cosyvoice3-0.5b-2512":
		// CosyVoice3 远端推理层强制要求参考录音（_AUDIO_REQUIRED_REF_KINDS），方言/风格指令经独立 instructions 传入，不得放行无录音任意描述文本（A23-05）。
		return AudioControls{Clone: true, Instructions: true}
	case "model-cosyvoice3-l4", "cosyvoice3_sglang_omni":
		return AudioControls{Clone: true, Instructions: true, SGLangOmni: true, NativeStream: false}
	case "indexteam/indextts-2.5", "indextts-2.5":
		return AudioControls{Speed: true, Clone: true}
	case "openmoss-team/moss-tts-v1.5", "moss-tts-v1.5":
		return AudioControls{Clone: true, Instructions: true, voice: "description"}
	case "ace-music/ace-step1.5", "ace-step/ace-step1.5", "ace-step1.5",
		"ace-music/acestep-v15-xl-turbo", "acestep-v15-xl-turbo",
		"ace-music/acestep-v15-xl-turbo-diffusers", "acestep-v15-xl-turbo-diffusers":
		return AudioControls{Steps: true, Seed: true, voice: "description"}
	case "m-a-p/yue2-3b", "yue2-3b":
		return AudioControls{Seed: true, voice: "description"}
	case "fishaudio/drama-3-int4", "drama-3-int4", "model-drama-3-int4", "drama3_sglang_omni":
		return AudioControls{Clone: true, SGLangOmni: true, NativeStream: true}
	case "fishaudio/s2-pro", "s2-pro", "model-fish-s2-pro", "fish_s2_pro":
		return AudioControls{Clone: true, Seed: true, SGLangOmni: true, NativeStream: true}
	case "zyphra/zonos3-mini", "zonos3-mini", "model-zonos3-mini", "zonos3_mini":
		return AudioControls{Speed: true, Clone: true, Seed: true, SGLangOmni: true, NativeStream: true}
	case "inclusionai/ming-3.0-tts-0.5b", "ming-3.0-tts-0.5b", "model-ming-30-tts", "ming3_tts":
		return AudioControls{Clone: true, Instructions: true, SGLangOmni: true, NativeStream: true}
	case "dots-studio/dots.tts-mf", "dots.tts-mf", "model-dots-tts-mf", "dots_tts_sglang_omni":
		return AudioControls{Clone: true, SGLangOmni: true, NativeStream: true, RequiresRefText: true}
	case "k2-fsa/omnivoice", "omnivoice":
		return AudioControls{Speed: true, Clone: true, voice: "description", TrainFamily: "omnivoice"}
	case "minimaxai/minimax-music3", "minimax-music3":
		return AudioControls{Steps: true, Seed: true, voice: "description"}
	case "resembleai/chatterbox", "chatterbox":
		return AudioControls{Clone: true}
	case "swivid/f5-tts", "f5-tts":
		// 保留以兼容历史自定义 F5-TTS 配方调优校验。
		return AudioControls{Speed: true}
	case "openbmb/voxcpm2", "voxcpm2":
		return AudioControls{Steps: true, Clone: true, TrainFamily: "voxcpm2"}
	case "model-voxcpm2-l4", "voxcpm2_sglang_omni":
		return AudioControls{Clone: true, SGLangOmni: true, NativeStream: true}
	default:
		return AudioControls{}
	}
}

// BuiltinASRControls 返回全部 6 款内置语音转写（ASR）模型的精确能力矩阵。
func BuiltinASRControls(model string) ASRControls {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "mobiuslabsgmbh/faster-whisper-large-v3-turbo", "faster-whisper-large-v3-turbo", "model-faster-whisper-large-v3-turbo", "faster_whisper_asr":
		return ASRControls{
			Known:           true,
			Engine:          "faster_whisper_asr",
			ComputeTypes:    []string{"float16", "int8_float16"},
			SupportsVAD:     true,
			SupportsBatched: true,
		}
	case "openai/whisper-large-v3-turbo", "whisper-large-v3-turbo", "model-whisper-large-v3-turbo", "whisper_asr":
		return ASRControls{
			Known:           true,
			Engine:          "whisper_asr",
			ComputeTypes:    []string{"fp16"},
			SupportsBatched: true,
		}
	case "qwen/qwen3-asr-1.7b-hf", "qwen3-asr-1.7b-hf", "model-qwen3-asr-1.7b":
		return ASRControls{
			Known:              true,
			Engine:             "qwen3_asr",
			ComputeTypes:       []string{"fp16", "bf16"},
			SupportsSGLangOmni: true,
		}
	case "qwen/qwen3-asr-0.6b-hf", "qwen3-asr-0.6b-hf", "model-qwen3-asr-0.6b":
		return ASRControls{
			Known:              true,
			Engine:             "qwen3_asr",
			ComputeTypes:       []string{"fp16", "bf16"},
			SupportsSGLangOmni: true,
		}
	case "funaudiollm/sensevoicesmall", "sensevoicesmall", "model-funasr-sensevoice-small", "sensevoice_asr":
		return ASRControls{
			Known:       true,
			Engine:      "sensevoice_asr",
			ComputeTypes: []string{"fp32"},
			SupportsVAD: true,
		}
	case "funaudiollm/fun-asr-nano-2512-hf", "fun-asr-nano-2512-hf", "model-fun-asr-nano-2512", "fun_asr_nano":
		return ASRControls{
			Known:              true,
			Engine:             "fun_asr_nano",
			ComputeTypes:       []string{"bf16", "fp16"},
			SupportsVAD:        true,
			SupportsHotwords:   true,
			SupportsSGLangOmni: true,
		}
	default:
		return ASRControls{}
	}
}

// BuiltinASRControlsForSpec 按模型声明返回内置语音转写能力矩阵。
func BuiltinASRControlsForSpec(spec ModelSpec) ASRControls {
	if spec.Protocol() != ProtocolAudioTranscriptions {
		return ASRControls{}
	}
	if ctrl := BuiltinASRControls(spec.ModelRepo); ctrl.Known {
		return ctrl
	}
	return BuiltinASRControls(spec.Workflow.PipelineKind)
}

var kokoroSpeakers = regexp.MustCompile(`^[a-z]{2}_[a-z0-9]+(,[a-z]{2}_[a-z0-9]+)*$`)

func isDefaultVoiceAlias(voice string) bool {
	v := strings.ToLower(strings.TrimSpace(voice))
	return slices.Contains([]string{"", "default", "alloy", "nova", "shimmer", "echo", "onyx", "fable"}, v)
}

func (c AudioControls) AcceptsVoice(voice string) bool {
	if isDefaultVoiceAlias(voice) {
		return true
	}
	v := strings.ToLower(strings.TrimSpace(voice))
	switch c.voice {
	case "description":
		return true
	case "kokoro":
		return kokoroSpeakers.MatchString(v)
	case "qwen":
		return slices.Contains([]string{"vivian", "serena", "uncle_fu", "dylan", "eric", "ryan", "aiden", "ono_anna", "sohee"}, v)
	}
	return false
}

// TrainModelLabel 训练模型系列的中文名。
func TrainModelLabel(family string) string {
	switch family {
	case "voxcpm2":
		return "VoxCPM2"
	case "omnivoice":
		return "OmniVoice"
	case "qwen3tts":
		return "Qwen3-TTS（CustomVoice 或 VoiceDesign）"
	}
	return family
}
