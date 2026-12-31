// 包 catalog 负责编译期内嵌、解析并启动期强校验星穹算力台全部 141 款全模态模型声明式清单。
package catalog

import (
	"encoding/json"
	"errors"
	"strings"
)

// ValidateInferenceSteps 校验模型特有的推理步数下限约束。
func ValidateInferenceSteps(model string, steps int) error {
	base := strings.TrimSpace(model)
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = strings.TrimSpace(base[idx+1:])
	}
	if strings.EqualFold(base, "MiniMax-H3") && steps < 2 {
		return errors.New("MiniMax-H3 视频生成至少需要 2 个推理步数，请将 steps 或 num_inference_steps 设为 2 或以上")
	}
	return nil
}

// ValidateInferenceFrames 校验模型特有的视频帧数下限约束（如 MiniMax-H3 强制至少 124 帧）。
func ValidateInferenceFrames(model string, frames int) error {
	base := strings.TrimSpace(model)
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = strings.TrimSpace(base[idx+1:])
	}
	if strings.EqualFold(base, "MiniMax-H3") && frames < 124 {
		return errors.New("MiniMax-H3 视频生成至少需要 124 帧，请将 frames 设为 124 或以上")
	}
	return nil
}

// Category 表示模型所属业务分类。
type Category string

const (
	CategoryLLM        Category = "llm"
	CategoryUncensored Category = "uncensored"
	CategoryImage      Category = "image"
	CategoryVideo      Category = "video"
	CategoryAudio      Category = "audio"
	CategoryCustom     Category = "custom"
)

// Engine 表示远端算力节点使用的推理引擎类型。
type Engine string

const (
	EngineVLLM           Engine = "vllm"
	EngineLlamaServer    Engine = "llama-server"
	EngineStrata         Engine = "strata"
	EngineBasalt         Engine = "basalt"
	EngineDiffusersImage Engine = "diffusers-image"
	EngineDiffusersVideo Engine = "diffusers-video"
	EngineTTSServer      Engine = "tts-server"
	EngineAudioServer    Engine = "transformers-audio"
)

// Protocol 表示统一网关对外暴露的推理协议类型。
type Protocol string

const (
	ProtocolChat                Protocol = "openai-chat"
	ProtocolImage               Protocol = "openai-image"
	ProtocolVideo               Protocol = "openai-video"
	ProtocolAudio               Protocol = "openai-audio"
	ProtocolAudioSpeech         Protocol = "audio-speech"
	ProtocolAudioTranscriptions Protocol = "audio-transcriptions"
)

// ParamSpec 描述一个可供部署弹窗动态渲染的可调参数条目。
type ParamSpec struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Type    string   `json:"type"`
	Default any      `json:"default"`
	Options []string `json:"options,omitempty"`
}

// WorkflowSpec 描述单个模型的远端引擎启动与依赖配置。
type WorkflowSpec struct {
	Engine          string   `json:"engine"`
	ModelID         string   `json:"model_id"`
	Port            int      `json:"port"`
	ServicePort     int      `json:"service_port,omitempty"`
	HealthPath      string   `json:"health_path"`
	Quantization    string   `json:"quantization,omitempty"`
	QuantTag        string   `json:"quant_tag,omitempty"`
	MaxModelLen     int      `json:"max_model_len,omitempty"`
	CtxSize         int      `json:"ctx_size,omitempty"`
	GPULayers       int      `json:"gpu_layers,omitempty"`
	Steps           int      `json:"steps,omitempty"`
	GuidanceScale   string   `yaml:"guidance_scale" json:"guidance_scale,omitempty"`
	Frames          int      `json:"frames,omitempty"`
	FPS             int      `json:"fps,omitempty"`
	Resolution      string   `json:"resolution,omitempty"`
	PipelineKind    string   `json:"pipeline_kind,omitempty"`
	GatewayProtocol string   `json:"gateway_protocol,omitempty"`
	ToolCallParser  string   `json:"tool_call_parser,omitempty"`
	ReasoningParser string   `json:"reasoning_parser,omitempty"`
	ParallelSlots   string   `json:"parallel_slots,omitempty"`
	KVCacheType        string   `json:"kv_cache_type,omitempty"`
	KVCacheDtype       string   `json:"kv_cache_dtype,omitempty"`
	SpecMode           string   `json:"spec_mode,omitempty"`
	SpecDraftNMax      int      `json:"spec_draft_n_max,omitempty"`
	FlashInferAutotune string   `json:"flashinfer_autotune,omitempty"`
	MoEBackend         string   `json:"moe_backend,omitempty"`
	VisionMode         string   `json:"vision_mode,omitempty"`
	NCPUMoE            string   `json:"n_cpu_moe,omitempty"`
	StrataFamily       string   `json:"strata_family,omitempty"`
	StrataVariant      string   `json:"strata_variant,omitempty"`
	BasaltVariant      string   `yaml:"basalt_variant,omitempty" json:"basalt_variant,omitempty"`
	BasaltDrafter      string   `yaml:"basalt_drafter,omitempty" json:"basalt_drafter,omitempty"`
	BasaltPleIO        string   `yaml:"basalt_ple_io,omitempty" json:"basalt_ple_io,omitempty"`
	CompanionRepo      string   `json:"companion_repo,omitempty"`
	MinRAMGB           float64  `json:"min_ram_gb,omitempty"`
	LowRAMMinGB        float64  `json:"low_ram_min_gb,omitempty"`
	CompanionDiskGB    float64  `json:"companion_disk_gb,omitempty"`
	TableDiskGB        float64  `json:"table_disk_gb,omitempty"`
	LowRAMMode         string   `json:"low_ram_mode,omitempty"`
	MMProj          string   `json:"mmproj,omitempty"`
	UncensoredLoRA  string   `json:"uncensored_lora,omitempty"`
	ReasoningEffort string   `json:"reasoning_effort,omitempty"`
	ReasoningFormat string   `json:"reasoning_format,omitempty"`
	L4SpeedSource   string   `json:"l4_speed_source,omitempty"`
	L4SpeedLabel    string   `json:"l4_speed_label,omitempty"`
	L4TTFTLabel     string   `json:"l4_ttft_label,omitempty"`
	VRAMLedger      string   `json:"vram_ledger,omitempty"`
	L4TierStatus    string   `json:"l4_tier_status,omitempty"`
	LicenseWarning  string   `json:"license_warning,omitempty"`
	SageAttention   string   `json:"sage_attention,omitempty"`
	FastFP8Matmul   string   `json:"fast_fp8_matmul,omitempty"`
	TorchCompile    string   `json:"torch_compile,omitempty"`
	TeaCache        string   `json:"teacache,omitempty"`
	VAETiling       string   `json:"vae_tiling,omitempty"`
	EncoderOffload  string   `json:"encoder_offload,omitempty"`
	PromptUpsampler string   `json:"prompt_upsampler,omitempty"`
	BatchSize       int      `json:"batch_size,omitempty"`
	LoRARepo        string   `json:"lora_repo,omitempty"`
	LoRAWeightName  string   `json:"lora_weight_name,omitempty"`
	BaseRepo        string   `yaml:"base_repo" json:"base_repo,omitempty"`
	AuxRepos        []string `yaml:"aux_repos" json:"aux_repos,omitempty"`
	FixedSigmas     string   `json:"fixed_sigmas,omitempty"`
	AudioBackend    string   `json:"audio_backend,omitempty"`
	MaxNumSeqs      int      `json:"max_num_seqs,omitempty"`
	StreamChunked   string   `json:"stream_chunked,omitempty"`
	CoResidentGroup string   `json:"co_resident_group,omitempty"`
	Packages        []string `json:"packages,omitempty"`
	AllowPatterns   []string `json:"allow_patterns,omitempty"`
	IgnorePatterns  []string `json:"ignore_patterns,omitempty"`
	GatedAccess     bool     `json:"gated_access,omitempty"`
	TrustRemoteCode bool     `json:"trust_remote_code,omitempty"`
	StartCommand    string   `json:"start_command,omitempty"`
}

// ToMap 将工作流结构转换为兼容一代数据库与前端的通用映射对象。
func (w WorkflowSpec) ToMap() map[string]any {
	m := map[string]any{
		"engine":       w.Engine,
		"model_id":     w.ModelID,
		"port":         w.Port,
		"service_port": w.EffectivePort(),
		"health_path":  w.HealthPath,
	}
	if w.Quantization != "" {
		m["quantization"] = w.Quantization
	}
	if w.QuantTag != "" {
		m["quant_tag"] = w.QuantTag
	}
	if w.MaxModelLen > 0 {
		m["max_model_len"] = w.MaxModelLen
	}
	if w.CtxSize > 0 {
		m["ctx_size"] = w.CtxSize
	}
	if w.GPULayers > 0 {
		m["gpu_layers"] = w.GPULayers
	}
	if w.Steps > 0 {
		m["steps"] = w.Steps
	}
	if w.GuidanceScale != "" {
		m["guidance_scale"] = w.GuidanceScale
	}
	if w.Frames > 0 {
		m["frames"] = w.Frames
	}
	if w.FPS > 0 {
		m["fps"] = w.FPS
	}
	if w.Resolution != "" {
		m["resolution"] = w.Resolution
	}
	if w.PipelineKind != "" {
		m["pipeline_kind"] = w.PipelineKind
	}
	if w.GatewayProtocol != "" {
		m["gateway_protocol"] = w.GatewayProtocol
	}
	if w.ToolCallParser != "" {
		m["tool_call_parser"] = w.ToolCallParser
	}
	if w.ReasoningParser != "" {
		m["reasoning_parser"] = w.ReasoningParser
	}
	if w.ParallelSlots != "" {
		m["parallel_slots"] = w.ParallelSlots
	}
	if w.KVCacheType != "" {
		m["kv_cache_type"] = w.KVCacheType
	}
	if w.KVCacheDtype != "" {
		m["kv_cache_dtype"] = w.KVCacheDtype
	}
	if w.SpecMode != "" {
		m["spec_mode"] = w.SpecMode
	}
	if w.SpecDraftNMax > 0 {
		m["spec_draft_n_max"] = w.SpecDraftNMax
	}
	if w.FlashInferAutotune != "" {
		m["flashinfer_autotune"] = w.FlashInferAutotune
	}
	if w.MoEBackend != "" {
		m["moe_backend"] = w.MoEBackend
	}
	if w.NCPUMoE != "" {
		m["n_cpu_moe"] = w.NCPUMoE
	}
	if w.StrataFamily != "" {
		m["strata_family"] = w.StrataFamily
	}
	if w.StrataVariant != "" {
		m["strata_variant"] = w.StrataVariant
	}
	if w.BasaltVariant != "" {
		m["basalt_variant"] = w.BasaltVariant
	}
	if w.BasaltDrafter != "" {
		m["basalt_drafter"] = w.BasaltDrafter
	}
	if w.BasaltPleIO != "" {
		m["basalt_ple_io"] = w.BasaltPleIO
	}
	if w.CompanionRepo != "" {
		m["companion_repo"] = w.CompanionRepo
	}
	if w.MinRAMGB > 0 {
		m["min_ram_gb"] = w.MinRAMGB
	}
	if w.LowRAMMinGB > 0 {
		m["low_ram_min_gb"] = w.LowRAMMinGB
	}
	if w.CompanionDiskGB > 0 {
		m["companion_disk_gb"] = w.CompanionDiskGB
	}
	if w.TableDiskGB > 0 {
		m["table_disk_gb"] = w.TableDiskGB
	}
	if w.LowRAMMode != "" {
		m["low_ram_mode"] = w.LowRAMMode
	}
	if w.MMProj != "" {
		m["mmproj"] = w.MMProj
	}
	if w.UncensoredLoRA != "" {
		m["uncensored_lora"] = w.UncensoredLoRA
	}
	if w.ReasoningEffort != "" {
		m["reasoning_effort"] = w.ReasoningEffort
	}
	if w.ReasoningFormat != "" {
		m["reasoning_format"] = w.ReasoningFormat
	}
	if w.L4SpeedSource != "" {
		m["l4_speed_source"] = w.L4SpeedSource
	}
	if w.L4SpeedLabel != "" {
		m["l4_speed_label"] = w.L4SpeedLabel
	}
	if w.L4TTFTLabel != "" {
		m["l4_ttft_label"] = w.L4TTFTLabel
	}
	if w.VRAMLedger != "" {
		m["vram_ledger"] = w.VRAMLedger
	}
	if w.L4TierStatus != "" {
		m["l4_tier_status"] = w.L4TierStatus
	}
	if w.LicenseWarning != "" {
		m["license_warning"] = w.LicenseWarning
	}
	if w.SageAttention != "" {
		m["sage_attention"] = w.SageAttention
	}
	if w.FastFP8Matmul != "" {
		m["fast_fp8_matmul"] = w.FastFP8Matmul
	}
	if w.TorchCompile != "" {
		m["torch_compile"] = w.TorchCompile
	}
	if w.TeaCache != "" {
		m["teacache"] = w.TeaCache
	}
	if w.VAETiling != "" {
		m["vae_tiling"] = w.VAETiling
	}
	if w.EncoderOffload != "" {
		m["encoder_offload"] = w.EncoderOffload
	}
	if w.PromptUpsampler != "" {
		m["prompt_upsampler"] = w.PromptUpsampler
	}
	if w.BatchSize > 0 {
		m["batch_size"] = w.BatchSize
	}
	if w.LoRARepo != "" {
		m["lora_repo"] = w.LoRARepo
	}
	if w.LoRAWeightName != "" {
		m["lora_weight_name"] = w.LoRAWeightName
	}
	if w.BaseRepo != "" {
		m["base_repo"] = w.BaseRepo
	}
	if len(w.AuxRepos) > 0 {
		m["aux_repos"] = append([]string(nil), w.AuxRepos...)
	}
	if w.FixedSigmas != "" {
		m["fixed_sigmas"] = w.FixedSigmas
	}
	if w.AudioBackend != "" {
		m["audio_backend"] = w.AudioBackend
	}
	if w.MaxNumSeqs > 0 {
		m["max_num_seqs"] = w.MaxNumSeqs
	}
	if w.StreamChunked != "" {
		m["stream_chunked"] = w.StreamChunked
	}
	if w.CoResidentGroup != "" {
		m["co_resident_group"] = w.CoResidentGroup
	}
	if len(w.Packages) > 0 {
		m["packages"] = append([]string(nil), w.Packages...)
	}
	if len(w.AllowPatterns) > 0 {
		m["allow_patterns"] = append([]string(nil), w.AllowPatterns...)
	}
	if len(w.IgnorePatterns) > 0 {
		m["ignore_patterns"] = append([]string(nil), w.IgnorePatterns...)
	}
	if w.GatedAccess {
		m["gated_access"] = true
	}
	if w.TrustRemoteCode {
		m["trust_remote_code"] = true
	}
	if w.VisionMode != "" {
		m["vision_mode"] = w.VisionMode
	}
	if w.StartCommand != "" {
		m["start_command"] = w.StartCommand
	}
	return m
}

// EffectivePort 返回生效的服务监听端口（与适配器 extractPort 保持一致：优先 port，缺失时回落 service_port）。
func (w WorkflowSpec) EffectivePort() int {
	if w.Port > 0 {
		return w.Port
	}
	if w.ServicePort > 0 {
		return w.ServicePort
	}
	return 8000
}

// SelectionGuide 描述单个内置模型的结构化选型导购信息（用于配方广场智能选型与对比）。
type SelectionGuide struct {
	Tier            string   `json:"tier" enum:"flagship,recommended,specialized,legacy" doc:"推荐分级：flagship 首推王者、recommended 强力推荐、specialized 场景专精、legacy 兼容兜底"`
	Badge           string   `json:"badge" doc:"简短定位标签（1~12 字，例如「L4 综合首选」）"`
	BestFor         []string `json:"best_for" nullable:"false" doc:"核心适用场景短标签列表（1~3 项去重，单项不超过 12 字）"`
	WhyChoose       string   `json:"why_choose" doc:"一句话通俗推荐理由（不超过 80 字）"`
	AvoidWhen       string   `json:"avoid_when" doc:"诚实避坑提醒或更优替代建议（不超过 80 字）"`
	CommercialUse   string   `json:"commercial_use" enum:"friendly,conditional,non_commercial" doc:"商用合规分级：friendly 无门槛商用、conditional 有条件商用、non_commercial 仅限非商用"`
	SpeedVerified   bool     `json:"speed_verified" doc:"是否具备真机实测速度证据"`
	MeasuredSummary string   `json:"measured_summary,omitempty" doc:"真机实测速度与显存摘要（仅 speed_verified 为真时填写，不超过 60 字）"`
	RecommendedGPUs []string `json:"recommended_gpus" nullable:"false" doc:"推荐云端显卡规范档位列表（至少 1 项，必含默认显卡）"`
}

// Clone 返回选型导购信息的深拷贝，避免调用方修改只读目录中的内部切片。
func (g *SelectionGuide) Clone() *SelectionGuide {
	if g == nil {
		return nil
	}
	cp := *g
	if g.BestFor != nil {
		cp.BestFor = make([]string, len(g.BestFor))
		copy(cp.BestFor, g.BestFor)
	}
	if g.RecommendedGPUs != nil {
		cp.RecommendedGPUs = make([]string, len(g.RecommendedGPUs))
		copy(cp.RecommendedGPUs, g.RecommendedGPUs)
	}
	return &cp
}

// ModelSpec 表示内置模型目录中的单条完整声明式模型定义。
type ModelSpec struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Category        Category        `json:"category"`
	Description     string          `json:"description"`
	DefaultGPU      string          `json:"default_gpu"`
	EstimatedVRAMGB float64         `json:"estimated_vram_gb"`
	EstimatedDiskGB float64         `json:"estimated_disk_gb"`
	ModelRepo       string          `json:"model_repo"`
	LicenseName     string          `json:"license_name"`
	ParamsB         float64         `json:"params_b"`
	DefaultQuant    string          `json:"default_quant"`
	ReleaseLabel    string          `json:"release_label"`
	SourceURL       string          `json:"source_url"`
	SupportsTuning  bool            `json:"supports_tuning"`
	MinFrames       int             `json:"min_frames,omitempty"`
	HasAudio        bool            `json:"has_audio,omitempty"`
	Workflow        WorkflowSpec    `json:"workflow"`
	ExtractedParams []ParamSpec     `json:"extracted_params"`
	Guide           *SelectionGuide `json:"guide,omitempty"`
}

// NormalizeDeclaredProtocol 将声明式工作流中的协议别名归一化为标准网关协议常量。
func NormalizeDeclaredProtocol(raw string) Protocol {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(ProtocolAudioTranscriptions), "audio-transcription", "openai-transcription", "openai-audio-transcription", "openai-audio-transcriptions", "asr":
		return ProtocolAudioTranscriptions
	case string(ProtocolAudioSpeech), "openai-audio-speech", "openai-tts":
		return ProtocolAudioSpeech
	case string(ProtocolAudio):
		return ProtocolAudio
	case string(ProtocolImage):
		return ProtocolImage
	case string(ProtocolVideo):
		return ProtocolVideo
	case string(ProtocolChat):
		return ProtocolChat
	default:
		return ""
	}
}

// Protocol 根据显式声明协议、引擎与分类推导该模型对应的统一网关推理协议。
func (m ModelSpec) Protocol() Protocol {
	if declared := NormalizeDeclaredProtocol(m.Workflow.GatewayProtocol); declared != "" {
		return declared
	}
	return ResolveProtocol(string(m.Category), m.Workflow.Engine)
}

// WorkflowJSON 将工作流序列化为紧凑 JSON 字符串用于落库。
func (m ModelSpec) WorkflowJSON() (string, error) {
	raw, err := json.Marshal(m.Workflow.ToMap())
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ExtractedParamsJSON 将可调参数定义序列化为紧凑 JSON 字符串用于落库。
func (m ModelSpec) ExtractedParamsJSON() (string, error) {
	params := m.ExtractedParams
	if params == nil {
		params = []ParamSpec{}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ResolveProtocol 根据分类与引擎标识统一推导网关协议。
func ResolveProtocol(category, engine string) Protocol {
	eng := strings.ToLower(strings.TrimSpace(engine))
	cat := strings.ToLower(strings.TrimSpace(category))
	switch eng {
	case string(EngineStrata), string(EngineBasalt):
		return ProtocolChat
	case string(EngineDiffusersImage):
		return ProtocolImage
	case string(EngineDiffusersVideo), "video-diffusers":
		return ProtocolVideo
	case string(EngineTTSServer), string(EngineAudioServer), "audio":
		return ProtocolAudio
	}
	switch cat {
	case string(CategoryImage):
		return ProtocolImage
	case string(CategoryVideo):
		return ProtocolVideo
	case string(CategoryAudio):
		return ProtocolAudio
	default:
		return ProtocolChat
	}
}

// SupportsTuningProtocol 返回全模态核心协议是否开放免重启运行期调优或统一网关托管能力。
func SupportsTuningProtocol(proto Protocol) bool {
	switch proto {
	case ProtocolChat, ProtocolImage, ProtocolVideo, ProtocolAudio, ProtocolAudioSpeech, ProtocolAudioTranscriptions:
		return true
	default:
		return false
	}
}

// Catalog 持有启动期校验完成的只读全量内置模型目录与索引。
type Catalog struct {
	models []ModelSpec
	byID   map[string]int
}

func cloneModelSpecGuide(m ModelSpec) ModelSpec {
	if m.Guide != nil {
		m.Guide = m.Guide.Clone()
	}
	return m
}

// All 返回按清单顺序排列的全部内置模型副本。
func (c *Catalog) All() []ModelSpec {
	out := make([]ModelSpec, len(c.models))
	for i, m := range c.models {
		out[i] = cloneModelSpecGuide(m)
	}
	return out
}

// Len 返回内置模型总数。
func (c *Catalog) Len() int {
	return len(c.models)
}

// Get 按唯一模型配方编号查找内置模型。
func (c *Catalog) Get(id string) (ModelSpec, bool) {
	idx, ok := c.byID[strings.TrimSpace(id)]
	if !ok {
		return ModelSpec{}, false
	}
	return cloneModelSpecGuide(c.models[idx]), true
}

// ByCategory 按分类筛选内置模型；传入空串或 all 返回全部。
func (c *Catalog) ByCategory(category string) []ModelSpec {
	cat := strings.ToLower(strings.TrimSpace(category))
	if cat == "" || cat == "all" {
		return c.All()
	}
	out := make([]ModelSpec, 0, len(c.models))
	for _, m := range c.models {
		if strings.ToLower(string(m.Category)) == cat {
			out = append(out, cloneModelSpecGuide(m))
		}
	}
	return out
}
