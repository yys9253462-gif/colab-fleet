// 包 runtimes 编译期内嵌全部远端推理服务端与启动/探针脚本，并提供防命令注入的安全渲染器。
package runtimes

import (
	"embed"
	"encoding/base64"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

//go:embed assets/*.py assets/*.sh
var embeddedAssetsFS embed.FS

const shellForbiddenChars = ";|&$`<>!\"'\\\n\r\x00"

const Qwen4NativeKVProfile = "bf16_nvfp4_kv"
const Qwen4NativeKVModel = "OpenUncensored/Qwen4-35B-A3B-Uncensored"
const Qwen4NativeKVRevision = "0b86787a3396095bc19ab2746ac58040ee53cc01"
const Qwen4OfficialFP8Model = "Qwen/Qwen4-35B-A3B-FP8"
const Qwen4OfficialFP8Revision = "96ea0a8503cae69ab63ba4710bce595e50d2998e"
const Qwen4NVFP4Model = "RadixArk/Qwen4-35B-A3B-NVFP4"
const Qwen4NVFP4Revision = "b5e5f103d0413640b83981af5b9cb932fd0e6d53"
const Qwen4AbliteratedNVFP4Model = "satellitedown/Qwen4-35B-A3B-NVFP4-Abliterated"
const Qwen4AbliteratedNVFP4Revision = "e0eb70d36f6607602cb8c8c709c8edb9ef282dc3"
const qwen4TokJSONSHAv1 = "acfb8b5f1aefe5b6705cb33f4bd82e0525efcd6c26658f26a15397696983262e"

// qwen4CompatTokenizerRevision 仅放行已逐字节核对 tokenizer-compat 五文件 SHA-256 的内置 Qwen4 仓库，
// 绝不将此兼容词表套用到未核对的第三方同名社区仓库。
func qwen4CompatTokenizerRevision(modelID string) (repo, rev, tokJSONSHA string, ok bool) {
	switch {
	case strings.EqualFold(modelID, Qwen4NativeKVModel):
		return Qwen4NativeKVModel, Qwen4NativeKVRevision, qwen4TokJSONSHAv1, true
	case strings.EqualFold(modelID, Qwen4OfficialFP8Model):
		return Qwen4OfficialFP8Model, Qwen4OfficialFP8Revision, qwen4TokJSONSHAv1, true
	case strings.EqualFold(modelID, Qwen4NVFP4Model):
		return Qwen4NVFP4Model, Qwen4NVFP4Revision, qwen4TokJSONSHAv1, true
	case strings.EqualFold(modelID, Qwen4AbliteratedNVFP4Model):
		return Qwen4AbliteratedNVFP4Model, Qwen4AbliteratedNVFP4Revision, qwen4TokJSONSHAv1, true
	default:
		return "", "", "", false
	}
}

// IsVerifiedQwen4VisionRepo 判断目标模型是否属于内置已逐仓核验具备完整视觉分支（333 张量 BF16 约 0.83 GiB）的 Qwen4 多模态仓库。
func IsVerifiedQwen4VisionRepo(modelID string) bool {
	_, _, _, ok := qwen4CompatTokenizerRevision(modelID)
	return ok
}

// IsBasaltMuseGlimmerRepo 判断目标仓库是否属于 Muse Glimmer 1.5 30B 的 Basalt 单包家族（稠密模型，无 PLE 词表，内置单一 DFlash-2 草稿头）。
func IsBasaltMuseGlimmerRepo(modelID string) bool {
	low := strings.ToLower(strings.TrimSpace(modelID))
	return strings.Contains(low, "muse-glimmer") || strings.Contains(low, "museglimmer")
}

// VLLMDFlashNVFP4Assistant 与 VLLMDFlashBF16Assistant 为 Meta 官方受审 DFlash-2 投机解码草稿仓库。
const (
	VLLMDFlashNVFP4Assistant = "meta-models/Muse-Glimmer-1.5-30B-NVFP4-assistant"
	VLLMDFlashBF16Assistant  = "meta-models/Muse-Glimmer-1.5-30B-assistant"
)

// LookupVLLMDFlashAssistant 按受审白名单查询 vLLM 模型对应的官方 DFlash-2 草稿模型及显存/磁盘增量（GiB）。
func LookupVLLMDFlashAssistant(modelID, quant string) (assistantRepo string, vramGiB, diskGiB float64, ok bool) {
	low := strings.ToLower(strings.TrimSpace(modelID))
	qLow := strings.ToLower(strings.TrimSpace(quant))
	switch low {
	case "meta-models/muse-glimmer-1.5-30b-nvfp4":
		return VLLMDFlashNVFP4Assistant, 2.00, 1.85, true
	case "meta-models/muse-glimmer-1.5-30b",
		"openuncensored/muse-glimmer-1.5-30b-uncensored",
		"nokeepai/muse-glimmer-1.5-30b-unbound":
		if qLow == "nvfp4" {
			return VLLMDFlashNVFP4Assistant, 2.00, 1.85, true
		}
		return VLLMDFlashBF16Assistant, 5.50, 5.45, true
	default:
		return "", 0, 0, false
	}
}

var (
	safePipelineKind = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,79}$`)
	safeHTTPSURLRe   = regexp.MustCompile(`^https://[A-Za-z0-9._-]+(?::\d{1,5})?(?:/[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]*)?$`)
	safePipPkgRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._\[\]-]{0,80}(?:(?:===|==|>=|<=|!=|~=|(?:\<|\>))[A-Za-z0-9.*+_-]{1,32}(?:,(?:===|==|>=|<=|!=|~=|(?:\<|\>))[A-Za-z0-9.*+_-]{1,32})*)?$`)
	safeHealthRe     = regexp.MustCompile(`^/[A-Za-z0-9._/-]{0,120}$`)
	safeLogFileRe       = regexp.MustCompile(`^(?:/tmp/)?nexus_(?:vllm|gguf|mm|strata|basalt|custom)_([1-9][0-9]{0,4})\.log$`)
	safeIgnoreRe        = regexp.MustCompile(`^[A-Za-z0-9._/*?-]{1,120}$`)
	safeParserNameRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
	safeStrataVariantRe = regexp.MustCompile(`^[A-Za-z0-9*?_][A-Za-z0-9._/*?-]{0,95}$`)
	safeRepoPairRe      = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
)

// VLLMParams 描述渲染 vLLM 启动脚本所需的强类型参数。
type VLLMParams struct {
	CardStart     time.Time
	ModelID       string
	Port          int
	MaxModelLen   int
	SelectedQuant string
	Packages      []string
	HFEndpoint    string
	HFToken       string
	// ToolCallParser 可选工具调用解析器名称（填 none 可显式禁用；留空则由启动器按模型家族与模板自动探测）。
	ToolCallParser string
	// ReasoningParser 可选思考过程解析器名称（填 none 可显式禁用；留空则由启动器自动探测）。
	ReasoningParser string
	// TrustRemoteCode 是否允许架构预检执行模型仓库自带代码（trust_remote_code），默认关闭以防远端代码执行。
	TrustRemoteCode bool
	// EstimatedDiskGB 模型预计所需磁盘空间（GB），用于部署前自动水位检查与跨引擎旧缓存回收。
	EstimatedDiskGB float64
	// KVCacheDtype 可选 vLLM 键值缓存精度（""/auto 默认，fp8 适配 L4/A100/H100/G4，nvfp4 为 G4 Blackwell 专属）。
	KVCacheDtype string
	// SpecMode 可选 vLLM 原生投机解码模式（""/off 关闭，auto 自动探测，mtp 启用多词元预测头，dflash 启用受审官方 DFlash-2 助手）。
	SpecMode string
	// SpecDraftNMax 可选投机单步草稿词元数（0 表示按模式默认：mtp=2、dflash=15；显式范围 mtp 1..8，dflash 1..16）。
	SpecDraftNMax int
	// SpecDraftModel 可选受审白名单 DFlash-2 草稿模型仓库（仅在 spec_mode=dflash 时生效）。
	SpecDraftModel string
	// FlashInferAutotune 可选核函数调优模式（""/fast_start 默认极速冷启，max_throughput 开启自调优换取极限吞吐）。
	FlashInferAutotune string
	// MaxNumSeqs 可选最大并发解码序列数（0 表示启动器安全默认 64，显式范围 1..1024，防止 Mamba/GDN 混合架构超块崩毁）。
	MaxNumSeqs int
	// MoEBackend 可选 vLLM MoE 计算后端覆盖（""/auto 默认，支持 b12x 等白名单后端以避开不兼容核函数）。
	MoEBackend string
	// VisionMode 可选 vLLM 多模态视觉看图开关（""/off 默认纯文本兼容词表，on 仅对已核验 Qwen4 仓库启用原生视觉处理器与远端代码信任）。
	VisionMode string
	// GPUMemoryUtilization 可选用户或配方显式指定的 vLLM 显存预留池占比（0 表示未显式指定；合法范围 (0.05, 0.99]）。
	// 显式指定时导出 NEXUS_VLLM_GPU_MEM_UTIL 并在远端严格下发 --gpu-memory-utilization，永不跳过。
	GPUMemoryUtilization float64
	// AutoMemUtilFallback 可选平台空卡自动提池兜底比例（0 表示未触发；合法范围 (0.05, 0.99]，通常为 0.95）。
	// 仅在未显式指定 GPUMemoryUtilization 时生效，导出 NEXUS_VLLM_AUTO_MEM_UTIL 供远端按引擎缓存机制决策：
	// 新版动态可扩展缓存引擎（extensible_kv_cache）跳过封顶以满额保留空闲显存，旧版静态池引擎则下发该兜底值。
	AutoMemUtilFallback float64
}

// LlamaParams 描述渲染 GGUF / llama-server 启动脚本所需的强类型参数。
type LlamaParams struct {
	CardStart  time.Time
	ModelID    string
	QuantTag   string
	CtxSize    int
	NGL        int
	Port       int
	HFEndpoint string
	HFToken    string
	// ChatTemplate 可选内置聊天模板名称（传给 llama-server --chat-template）。
	ChatTemplate string
	// DisableJinja 是否显式关闭 --jinja（默认 false，即自动开启以支持函数/工具调用）。
	DisableJinja bool
	// EstimatedDiskGB 模型预计所需磁盘空间（GB）。
	EstimatedDiskGB float64
	// ParallelSlots 可选并发推理槽位数（0 表示按显卡显存余量自动默认，1..16 为显式覆盖）。
	ParallelSlots int
	// FlashAttn 可选闪存注意力开关（"" 默认按能力探测开启，可选 on/off/auto）。
	FlashAttn string
	// ReasoningFormat 可选思考格式覆盖（"" 表示自动探测，可选 auto/deepseek/deepseek-legacy/none）。
	ReasoningFormat string
	// ReasoningEffort 可选默认思考强度档位（"" 表示不覆写，可选 low/medium/high/xhigh/minimal/none）。
	ReasoningEffort string
	// ReasoningBudget 可选思考词元预算上限（nil 表示不透传，-1 不限，0 关闭，1..131072 限额）。
	ReasoningBudget *int
	// KVCacheType 可选 KV 缓存量化精度（""/auto 默认配合闪存注意力自动 q8_0，支持混合 q8_0_q4_0、128K 自动切 q4 的 auto_128k_q4，以及 off/none/q8_0/q4_0/q4_1/f16/bf16）。
	KVCacheType string
	// SpecDFlash 可选旧版 DFlash 无损投机加速开关（""/auto 默认自动探测，可选 on/off）。
	SpecDFlash string
	// SpecMode 可选场景化投机解码开关（"" 沿用 SpecDFlash，可选 auto/dflash/mtp/off）。
	SpecMode string
	// SpecDraftNMax 可选投机解码单步最大草稿词元数（0 表示按模式默认：DFlash=15、MTP=1；显式范围 1..32）。
	SpecDraftNMax int
	// NCPUMoE 可选 MoE 专家层卸载策略（""/off 关闭，auto 自动扫描最小可行 N，或 0..128 整数）。
	NCPUMoE string
	// TotalLayers 可选物理层数提示（供 --n-cpu-moe auto 精确估算单层专家体积，0 表示回落默认 40 层）。
	TotalLayers int
	// HostOffloadMiB 可选已知常驻系统内存而不占显存的分片体积（MiB，0 表示无，1..131072），
	// 供远端 gguf_vram_guard.sh 扣除如 Unsloth Qwen4 PLE 词表分片，防止误卸载专家层或误跳投机加速。
	HostOffloadMiB int
	// MMProj 可选多模态视觉投影开关（""/off 关闭，on/auto 开启）。
	MMProj string
	// UncensoredLoRA 可选官方 Glimmer INT4 无审查 LoRA 叠加开关（""/off 关闭，on 挂载白名单 LoRA）。
	UncensoredLoRA string
}

// MultimodalParams 描述渲染图像/音画视频/语音与音乐多模态推理服务启动脚本的参数。
type MultimodalParams struct {
	CardStart      time.Time
	Modality       string // image | video | audio
	ModelID        string
	PipelineKind   string
	Port           int
	Steps          int
	Frames         int
	FPS            int
	// FPSExplicit 标记部署/配方是否显式配置了帧率（为 false 且 FPS<=0 时由模型族使用原生默认帧率）。
	FPSExplicit    bool
	Resolution     string
	Packages       []string
	AllowPatterns  []string
	IgnorePatterns []string
	HFEndpoint     string
	HFToken        string
	// TrustRemoteCode 是否允许加载模型仓库自带的 Python 代码（trust_remote_code）。
	// 仅内置配方或自定义配方显式声明 trust_remote_code=true 时开启。
	TrustRemoteCode bool
	// EstimatedDiskGB 模型预计所需磁盘空间（GB）。
	EstimatedDiskGB float64
	// L4 生图与语音优化参数（全部白名单/令牌消毒后写入启动环境）
	SageAttention   string
	FastFP8Matmul   string
	TorchCompile    string
	TeaCache        string
	VAETiling       string
	VAESlicing      string
	EncoderOffload  string
	PromptUpsampler string
	QuantTag        string
	FixedSigmas     string
	LoRARepo        string
	LoRAWeightName  string
	AudioBackend    string
	MaxNumSeqs      int
	StreamChunked   string
	// CoResident 标记当前部署是否与同卡其他活跃 ASR/TTS 节点服务共驻，启用时向 SGLang Omni / 多模态脚本导出 NEXUS_MM_CO_RESIDENT="1" 触发安全降池。
	CoResident bool
	// BaseRepo 可选配套底座仓库（用于 GGUF 单文件生图装配，导出为 NEXUS_MM_BASE_REPO）。
	BaseRepo string
	// AuxRepos 可选多仓辅助权重清单（每项格式 "repo_id::relative_path"，以 "||" 拼接导出为 NEXUS_MM_AUX_REPOS）。
	AuxRepos []string
	// DefaultGuidanceScale 可选配方级默认引导系数（空串表未设，"0"/"1.0"/"4.0" 原样透传为 NEXUS_MM_DEFAULT_GUIDANCE_SCALE）。
	DefaultGuidanceScale string
}

// StrataParams 描述渲染锁版本安全 Strata 无头远端启动脚本所需的强类型参数。
type StrataParams struct {
	CardStart       time.Time
	ModelID         string
	ModelAlias      string
	Family          string // 白名单：q4_lite | nemochonk | qwen38 | hy4 | ling32 | dsv41
	Variant         string
	CompanionRepo   string
	Port            int
	CtxSize         int
	ParallelSlots   int // 可选并发槽位数（白名单 1..4，缺省或越界值强收敛为 1）
	KVCacheType     string
	LowRAMMode      string // 白名单：auto | on | off
	SpecMode        string // 白名单：auto | on | off | mtp | dmtp5 | dflash2 | dfly2.1 | dspark
	VisionMode      string // 白名单：off | on
	MinRAMGB        float64
	LowRAMMinGB     float64
	EstimatedDiskGB float64
	HFEndpoint      string
	HFToken         string
}

// BasaltParams 描述渲染锁版本安全 Basalt v0.12.0（NVIDIA Blackwell 专属）无头远端启动脚本所需的强类型参数。
type BasaltParams struct {
	CardStart       time.Time
	ModelID         string
	ModelAlias      string
	Variant         string // 白名单：NVFP4 | MXFP8（空串默认 NVFP4）
	Port            int
	CtxSize         int    // 默认 131072，合法范围 256..1048576
	KVCacheType     string // 白名单：""/auto/int8/fp16/nvfp4/k8v4/k8v5/fp8（默认 int8）
	PLEIO           string // 白名单：""/ram/direct（默认 ram）
	Drafter         string // 白名单：""/dflash2/dmtp/mtp/off（默认 dflash2）
	VisionMode      string // 白名单：""/off/dynamic（兼容旧值 on 自动归一化为 dynamic；默认 off）
	MaxRunning      int    // 默认 4，允许 1..32
	EstimatedDiskGB float64
	HFEndpoint      string
	HFToken         string
}

// TranscriptionParams 描述语音转写服务运行时优化环境变量参数（经白名单校验后安全导出至启动脚本）。
type TranscriptionParams struct {
	ComputeType   string // 白名单："" | float16 | int8_float16 | int8 | bfloat16 | float32
	VADFilter     string // 白名单："" | on | off | auto
	BeamSize      int    // 允许 0（默认 1）或 1..10
	BatchSize     int    // 允许 0（默认 16）或 1..64
	MaxConcurrent int    // 允许 0（默认 2）或 1..16
}

// RenderTranscriptionEnvBlock 校验并渲染语音转写服务的环境变量导出片段。
func RenderTranscriptionEnvBlock(p TranscriptionParams) (string, error) {
	computeType, err := sanitizeL4Toggle(p.ComputeType, "compute_type", "float16", "int8_float16", "int8", "bfloat16", "float32")
	if err != nil {
		return "", err
	}
	vadFilter, err := sanitizeL4Toggle(p.VADFilter, "vad_filter", "on", "off", "auto")
	if err != nil {
		return "", err
	}
	if p.BeamSize < 0 || p.BeamSize > 10 {
		return "", fmt.Errorf("beam_size 越界（允许 0 表示默认或 1..10）: %d", p.BeamSize)
	}
	if p.BatchSize < 0 || p.BatchSize > 64 {
		return "", fmt.Errorf("batch_size 越界（允许 0 表示默认或 1..64）: %d", p.BatchSize)
	}
	if p.MaxConcurrent < 0 || p.MaxConcurrent > 16 {
		return "", fmt.Errorf("max_concurrent 越界（允许 0 表示默认或 1..16）: %d", p.MaxConcurrent)
	}
	beamStr := ""
	if p.BeamSize > 0 {
		beamStr = strconv.Itoa(p.BeamSize)
	}
	batchStr := ""
	if p.BatchSize > 0 {
		batchStr = strconv.Itoa(p.BatchSize)
	}
	concStr := ""
	if p.MaxConcurrent > 0 {
		concStr = strconv.Itoa(p.MaxConcurrent)
	}
	lines := []string{
		fmt.Sprintf("export NEXUS_FW_COMPUTE_TYPE=%q", computeType),
		fmt.Sprintf("export NEXUS_FW_VAD_FILTER=%q", vadFilter),
		fmt.Sprintf("export NEXUS_FW_BEAM_SIZE=%q", beamStr),
		fmt.Sprintf("export NEXUS_FW_BATCH_SIZE=%q", batchStr),
		fmt.Sprintf("export NEXUS_ASR_MAX_CONCURRENT=%q", concStr),
	}
	return strings.Join(lines, "\n"), nil
}

// HealthProbeParams 描述渲染远端模型存活与显卡遥测探针脚本的参数。
type HealthProbeParams struct {
	Port            int
	HealthPath      string
	ExpectedLogFile string
	SpeedEngine     string
	SpeedModel      string
	// SemanticProbe 是否在 llama-server 模型就绪后执行低成本语义推理探活（非 llama 引擎强制忽略）。
	SemanticProbe bool
}

func mustReadAsset(name string) string {
	return mustReadAssetGuard(name, make(map[string]bool, 4))
}

func mustReadAssetGuard(name string, stack map[string]bool) string {
	if stack[name] {
		panic(fmt.Sprintf("内嵌运行时资产存在循环引用: assets/%s", name))
	}
	stack[name] = true
	defer delete(stack, name)
	raw, err := fs.ReadFile(embeddedAssetsFS, "assets/"+name)
	if err != nil {
		panic(fmt.Sprintf("读取内嵌运行时资产 assets/%s 失败: %v", name, err))
	}
	text := strings.TrimRight(string(raw), "\n")
	for _, key := range []string{"RUN_DIR", "RUN_PATH", "HF_ENV"} {
		marker := "{{" + key + "}}"
		if strings.Contains(text, marker) {
			text = strings.ReplaceAll(text, marker, mustReadAssetGuard(strings.ToLower(key)+".sh", stack))
		}
	}
	return text
}

// AllAssets 返回全部内嵌资产文件名与原始字节内容（供静态零 CR 与行数上限单测审计）。
func AllAssets() (map[string][]byte, error) {
	entries, err := fs.ReadDir(embeddedAssetsFS, "assets")
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(entries))
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		raw, err := fs.ReadFile(embeddedAssetsFS, "assets/"+ent.Name())
		if err != nil {
			return nil, err
		}
		out[ent.Name()] = raw
	}
	return out, nil
}

// MultimodalServerSource 将分段 <=500 行内嵌 Python 模块无缝拼装为完整的远端多模态服务端源码。
func MultimodalServerSource() string {
	parts := []string{
		mustReadAsset("torch_compat.py"),
		mustReadAsset("multimodal_core.py"),
		mustReadAsset("multimodal_model_view.py"),
		mustReadAsset("multimodal_image_flagships.py"),
		mustReadAsset("multimodal_audio_flagships.py"),
		mustReadAsset("multimodal_l4_opts.py"),
		mustReadAsset("multimodal_image_quant.py"),
		mustReadAsset("multimodal_video_quant.py"),
		mustReadAsset("multimodal_comfy_graphs.py"),
		mustReadAsset("multimodal_comfy_video.py"),
		mustReadAsset("multimodal_comfyui.py"),
		mustReadAsset("multimodal_pipelines.py"),
		mustReadAsset("multimodal_image_jobs.py"),
		mustReadAsset("multimodal_video_jobs.py"),
		mustReadAsset("multimodal_video_i2v.py"),
		mustReadAsset("multimodal_video_infer.py"),
		mustReadAsset("multimodal_video_image.py"),
		mustReadAsset("multimodal_voices.py"),
		mustReadAsset("multimodal_audio_stream.py"),
		mustReadAsset("multimodal_server.py"),
	}
	return strings.Join(parts, "\n") + "\n"
}

// TorchCompatSource 返回 PyTorch 2.16+ torch.jit 兼容垫片源码。
func TorchCompatSource() string {
	return mustReadAsset("torch_compat.py") + "\n"
}

func torchCompatBase64() string {
	return base64.StdEncoding.EncodeToString([]byte(TorchCompatSource()))
}

// RenderVenvTorchCompatInstall 渲染将 PyTorch 2.16+ torch.jit 兼容 .pth 钩子安全写入指定隔离虚拟环境的 Shell 片段。
func RenderVenvTorchCompatInstall(envRootVar, pyBinVar string) string {
	return fmt.Sprintf(`"$%s" - "$%s" <<'__NEXUS_TORCH_COMPAT_INSTALL__' || true
import base64, os, sys, sysconfig, tempfile
from pathlib import Path
env_root = Path(sys.argv[1]).resolve()
site_dir = Path(sysconfig.get_path("purelib")).resolve()
uid = os.getuid() if hasattr(os, "getuid") else None
if env_root in site_dir.parents and not site_dir.is_symlink() and site_dir.is_dir():
    if uid is None or (site_dir.lstat().st_uid == uid and (site_dir.lstat().st_mode & 0o022) == 0):
        def _aw(dest: Path, text: str) -> None:
            if dest.is_symlink(): dest.unlink()
            fd, tmp = tempfile.mkstemp(dir=str(dest.parent), prefix="." + dest.name + ".")
            try:
                with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as fh: fh.write(text)
                os.chmod(tmp, 0o600); os.replace(tmp, dest)
            finally:
                if os.path.exists(tmp): os.unlink(tmp)
        _aw(site_dir / "_nexus_torch_compat.py", base64.b64decode(%q).decode("utf-8"))
        _aw(site_dir / "nexus_torch_compat.pth", "import _nexus_torch_compat\n")
__NEXUS_TORCH_COMPAT_INSTALL__`, pyBinVar, envRootVar, torchCompatBase64())
}

// SanitizeShellValue 严格校验传入 Shell 环境变量的参数，拦截命令注入与换行控制符。
func SanitizeShellValue(val, fieldName string) (string, error) {
	s := strings.TrimSpace(val)
	if strings.ContainsAny(s, shellForbiddenChars) {
		return "", fmt.Errorf("参数 %s 含非法 Shell 元字符，已安全拦截", fieldName)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7F {
			return "", fmt.Errorf("参数 %s 含不可见控制字符，已安全拦截", fieldName)
		}
	}
	return s, nil
}

// SanitizeHTTPSURL 仅放行安全 https 镜像地址，拦截非加密、越界端口或含注入字符的链接。
func SanitizeHTTPSURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	s = normalizeHFEndpoint(s)
	if strings.ContainsAny(s, shellForbiddenChars) || !safeHTTPSURLRe.MatchString(s) {
		return "", fmt.Errorf("镜像地址仅允许合法 https 链接且不得含注入元字符")
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", fmt.Errorf("镜像地址解析失败，仅允许合法 https 链接")
	}
	if portStr := u.Port(); portStr != "" {
		portNum, pErr := strconv.Atoi(portStr)
		if pErr != nil || portNum < 1 || portNum > 65535 {
			return "", fmt.Errorf("镜像地址端口号越界（允许 1..65535）: %s", portStr)
		}
	}
	return s, nil
}

// sanitizeArgToken 校验命令行参数值（如模型标识、量化标签、分辨率），在壳层安全基础上额外禁止前导短横线与空白字符。
func sanitizeArgToken(val, fieldName string) (string, error) {
	s, err := SanitizeShellValue(val, fieldName)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "-") {
		return "", fmt.Errorf("参数 %s 不得以短横线开头，已拦截选项注入", fieldName)
	}
	if strings.ContainsAny(s, " \t") {
		return "", fmt.Errorf("参数 %s 不得包含空白字符，已安全拦截", fieldName)
	}
	return s, nil
}

// NormalizeVLLMQuantFlags 将量化模式归一化为安全无冲突的 vLLM 命令行参数。
func NormalizeVLLMQuantFlags(quantMode string) (flags string, requireBNB bool, normalized string) {
	q := strings.ToLower(strings.TrimSpace(quantMode))
	switch q {
	case "bitsandbytes", "bnb", "int4":
		return "--quantization bitsandbytes --load-format bitsandbytes", true, "bitsandbytes"
	case "fp8":
		return "--quantization fp8", false, "fp8"
	case "awq":
		return "--quantization awq", false, "awq"
	case "gptq":
		return "--quantization gptq", false, "gptq"
	case "bf16", "bfloat16":
		return "", false, "bf16"
	case "fp16", "float16":
		return "", false, "fp16"
	default:
		return "", false, ""
	}
}

// ResolveMultimodalEnvProfile 根据多模态家族分配独立虚拟环境目录名与核心导入核验模块列表。
func ResolveMultimodalEnvProfile(modality, repoID string, packages []string, pipelineKind ...string) (profile, verifyImports string) {
	pipeKind := ""
	if len(pipelineKind) > 0 {
		pipeKind = strings.ToLower(strings.TrimSpace(pipelineKind[0]))
	}
	switch modality {
	case "video":
		return "diffusers", "diffusers, transformers, accelerate, fastapi, uvicorn, PIL, einops, torchvision, torchaudio"
	case "image":
		return "diffusers", "diffusers, transformers, accelerate, fastapi, uvicorn, PIL, einops, torchvision"
	}
	// 当调用方显式指定了非空工作流类型时尊重其选择，仅在留空时才按仓库名与依赖包自动推断，防宽泛子串误劫持。
	effKind := pipeKind
	if effKind == "" {
		effKind = inferAudioPipelineKind(repoID, packages)
	}
	switch effKind {
	case "modular_minimax_music3", "acestep15_xl_turbo_diffusers":
		return "diffusers", "diffusers, transformers, accelerate, fastapi, uvicorn, soundfile, einops"
	case "cosyvoice3":
		return "cosyvoice3", "cosyvoice.cli.cosyvoice, cosyvoice.dataset.processor, pyworld, pyarrow, wetext, fastapi, uvicorn, soundfile"
	case "indextts25":
		return "indextts25", "indextts.infer_v2_5, importlib_resources, rich, tensorboard, audiotools, fastapi, uvicorn, soundfile"
	case "moss_tts":
		return "moss-tts", "transformers, accelerate, fastapi, uvicorn, soundfile"
	case "acestep15", "acestep15_xl_turbo":
		return "acestep15", "acestep.inference, fastapi, uvicorn, soundfile"
	case "yue2":
		return "yue2", "yue2, fastapi, uvicorn, soundfile"
	case "drama3_sglang_omni", "zonos3_mini", "ming3_tts", "fish_s2_pro", "voxcpm2_sglang_omni", "qwen3_tts_sglang_omni", "qwen3_tts_06b_sglang_omni", "cosyvoice3_sglang_omni", "dots_tts_sglang_omni", "fun_asr_nano_sglang_omni":
		return "sglang-omni", "huggingface_hub, torch"
	case "qwen_tts", "qwen3_tts", "qwen_tts_base":
		return "qwen-tts", "qwen_tts, fastapi, uvicorn, soundfile"
	case "voxcpm":
		return "voxcpm", "voxcpm, fastapi, uvicorn, soundfile"
	case "omnivoice":
		return "omnivoice", "omnivoice, fastapi, uvicorn, soundfile"
	case "chatterbox":
		return "chatterbox", "chatterbox, fastapi, uvicorn, soundfile"
	case "f5_tts":
		return "f5-tts", "f5_tts, fastapi, uvicorn, soundfile"
	case "kokoro":
		return "kokoro", "kokoro, fastapi, uvicorn, soundfile"
	default:
		return "audio", "transformers, accelerate, fastapi, uvicorn, soundfile"
	}
}

// RenderPortCleanup 渲染按指定端口精准清理旧推理进程的安全脚本。
// PortGuardDoneMarker 端口守卫成功清理目标端口后输出的标记行。
const PortGuardDoneMarker = "__NEXUS_PORT_GUARD_DONE__"

func RenderPortCleanup(port int) (string, error) {
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("端口号 %d 越界（允许 1..65535）", port)
	}
	tpl := mustReadAsset("port_cleanup.sh")
	return strings.ReplaceAll(tpl, "{{PORT}}", strconv.Itoa(port)) + "\n", nil
}

// NodeResetDoneMarker 一键重置脚本执行完毕后输出的标记行。
const NodeResetDoneMarker = "__NEXUS_RESET_DONE__"

// RenderNodeReset 渲染一键重置显卡节点脚本。killAllGPU 仅用于 Colab 云卡（整机专供本站）；
// 自有主机只结束本站拉起的进程（可选 killTraining 为真时同步终止残留训练进程），绝不触碰用户机器上的其他显卡任务。
func RenderNodeReset(killAllGPU, clearCache bool, killTraining ...bool) string {
	killTrain := false
	if len(killTraining) > 0 && killTraining[0] {
		killTrain = true
	}
	return strings.NewReplacer(
		"{{KILL_ALL_GPU}}", boolFlag(killAllGPU),
		"{{CLEAR_CACHE}}", boolFlag(clearCache),
		"{{KILL_TRAINING}}", boolFlag(killTrain),
	).Replace(mustReadAsset("node_reset.sh")) + "\n"
}

// RenderVLLMLauncher 渲染平台级 vLLM 安全部署启动脚本。
func RenderVLLMLauncher(p VLLMParams) (string, error) {
	modelID, err := sanitizeArgToken(p.ModelID, "model_id")
	if err != nil || modelID == "" {
		return "", fmt.Errorf("model_id 非法或为空: %v", err)
	}
	port := p.Port
	if port == 0 {
		port = 8000
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("vLLM 监听端口越界: %d", port)
	}
	maxLen := p.MaxModelLen
	if maxLen <= 0 {
		maxLen = 16384
	}
	if maxLen < 256 || maxLen > 4194304 {
		return "", fmt.Errorf("max_model_len 越界: %d", maxLen)
	}
	hfEndpoint, err := SanitizeHTTPSURL(p.HFEndpoint)
	if err != nil {
		return "", err
	}
	hfToken, err := SanitizeShellValue(p.HFToken, "hf_token")
	if err != nil {
		return "", err
	}
	toolParser := strings.TrimSpace(p.ToolCallParser)
	if toolParser != "" && !safeParserNameRe.MatchString(toolParser) {
		return "", fmt.Errorf("tool_call_parser 含非法字符: %q", p.ToolCallParser)
	}
	reasoningParser := strings.TrimSpace(p.ReasoningParser)
	if reasoningParser != "" && !safeParserNameRe.MatchString(reasoningParser) {
		return "", fmt.Errorf("reasoning_parser 含非法字符: %q", p.ReasoningParser)
	}
	kvCacheDtype := strings.ToLower(strings.TrimSpace(p.KVCacheDtype))
	switch kvCacheDtype {
	case "", "auto", "fp8", "nvfp4":
	default:
		return "", fmt.Errorf("kv_cache_dtype 仅支持 auto/fp8/nvfp4，实际: %q", p.KVCacheDtype)
	}
	specMode := strings.ToLower(strings.TrimSpace(p.SpecMode))
	switch specMode {
	case "", "auto", "mtp", "dflash", "off":
	default:
		return "", fmt.Errorf("vLLM spec_mode 仅支持 auto/mtp/dflash/off，实际: %q", p.SpecMode)
	}
	maxSpecN := 8
	if specMode == "dflash" || specMode == "off" || specMode == "" {
		maxSpecN = 16
	}
	if p.SpecDraftNMax < 0 || p.SpecDraftNMax > maxSpecN {
		return "", fmt.Errorf("vLLM spec_draft_n_max 越界（允许 0 表示自动或 1..%d）: %d", maxSpecN, p.SpecDraftNMax)
	}
	specNStr := ""
	if p.SpecDraftNMax > 0 && specMode != "off" && specMode != "" {
		specNStr = strconv.Itoa(p.SpecDraftNMax)
	}
	specDraftModel := ""
	if specMode == "dflash" {
		cand := strings.TrimSpace(p.SpecDraftModel)
		if cand == "" {
			if autoDraft, _, _, ok := LookupVLLMDFlashAssistant(modelID, p.SelectedQuant); ok {
				cand = autoDraft
			}
		}
		if cand != VLLMDFlashNVFP4Assistant && cand != VLLMDFlashBF16Assistant {
			return "", fmt.Errorf("vLLM dflash 投机解码仅允许受审官方 Muse Glimmer 1.5 草稿仓库，拒绝: %q", cand)
		}
		specDraftModel = cand
	}
	autotuneMode := strings.ToLower(strings.TrimSpace(p.FlashInferAutotune))
	switch autotuneMode {
	case "", "fast_start", "max_throughput":
	default:
		return "", fmt.Errorf("flashinfer_autotune 仅支持 fast_start/max_throughput，实际: %q", p.FlashInferAutotune)
	}
	if p.MaxNumSeqs < 0 || p.MaxNumSeqs > 1024 {
		return "", fmt.Errorf("vLLM max_num_seqs 越界（允许 0 表示安全默认或 1..1024）: %d", p.MaxNumSeqs)
	}
	maxSeqsStr := ""
	if p.MaxNumSeqs > 0 {
		maxSeqsStr = strconv.Itoa(p.MaxNumSeqs)
	}
	moeBackend := strings.ToLower(strings.TrimSpace(p.MoEBackend))
	switch moeBackend {
	case "", "auto", "b12x", "flashinfer_trtllm", "flashinfer_cutlass", "flashinfer_cutedsl", "triton", "batched_triton", "marlin":
	default:
		return "", fmt.Errorf("vLLM moe_backend 非法: %q", p.MoEBackend)
	}
	visionMode := strings.ToLower(strings.TrimSpace(p.VisionMode))
	switch visionMode {
	case "", "off", "on":
	default:
		return "", fmt.Errorf("vLLM vision_mode 仅支持 off/on，实际: %q", p.VisionMode)
	}
	if visionMode == "on" && !IsVerifiedQwen4VisionRepo(modelID) && !p.TrustRemoteCode {
		return "", fmt.Errorf("vision_mode=on 仅允许内置已核验的 Qwen4 多模态仓库自动启用原生视觉处理器，拒绝未核验仓库: %q", modelID)
	}
	gpuMemUtilEnv := ""
	if p.GPUMemoryUtilization != 0 {
		if math.IsNaN(p.GPUMemoryUtilization) || math.IsInf(p.GPUMemoryUtilization, 0) || p.GPUMemoryUtilization <= 0.05 || p.GPUMemoryUtilization > 0.99 {
			return "", fmt.Errorf("vLLM gpu_memory_utilization 越界（允许 0 表示默认或 (0.05, 0.99]）: %v", p.GPUMemoryUtilization)
		}
		gpuMemUtilEnv = fmt.Sprintf("\nexport NEXUS_VLLM_GPU_MEM_UTIL=\"%s\"", strconv.FormatFloat(p.GPUMemoryUtilization, 'f', -1, 64))
	} else if p.AutoMemUtilFallback != 0 {
		if math.IsNaN(p.AutoMemUtilFallback) || math.IsInf(p.AutoMemUtilFallback, 0) || p.AutoMemUtilFallback <= 0.05 || p.AutoMemUtilFallback > 0.99 {
			return "", fmt.Errorf("vLLM auto_mem_util_fallback 越界（允许 0 表示不启用或 (0.05, 0.99]）: %v", p.AutoMemUtilFallback)
		}
		gpuMemUtilEnv = fmt.Sprintf("\nexport NEXUS_VLLM_AUTO_MEM_UTIL=\"%s\"", strconv.FormatFloat(p.AutoMemUtilFallback, 'f', -1, 64))
	}
	effectiveTrustRemote := p.TrustRemoteCode || (visionMode == "on" && IsVerifiedQwen4VisionRepo(modelID))
	quantFlags, reqBNB, normQuant := NormalizeVLLMQuantFlags(p.SelectedQuant)
	if strings.EqualFold(strings.TrimSpace(p.SelectedQuant), Qwen4NativeKVProfile) {
		if !strings.EqualFold(modelID, Qwen4NativeKVModel) {
			return "", fmt.Errorf("BF16 权重与 NVFP4 缓存组合仅适用于 %s", Qwen4NativeKVModel)
		}
		normQuant = Qwen4NativeKVProfile
		quantFlags = "--kv-cache-dtype nvfp4 --attention-config.indexer_kv_dtype fp8"
	}
	isNativeFP8 := IsNativeFP8ModelRepo(modelID)
	if normQuant == "" && isNativeFP8 {
		normQuant = "fp8"
	}
	// BUG-V2-10：原生 -FP8 权重仓已自带量化元数据，绝不强塞 --quantization fp8 避免 vLLM 报错冲突。
	if isNativeFP8 && normQuant == "fp8" {
		quantFlags = ""
	}
	pkgs := sanitizePipList(append([]string{"vllm"}, p.Packages...))
	portGuard, err := RenderPortGuardAfterPrelude(port, modelID, p.CardStart)
	if err != nil {
		return "", err
	}
	bnbFlag := "0"
	if reqBNB {
		bnbFlag = "1"
	}

	// 预检和旁路清单查询在独立的 Python 进程中执行，共用同一套匿名优先和授权重试规则。
	withHFRetry := strings.NewReplacer("# __NEXUS_HF_RETRY__", mustReadAsset("vllm_hf_retry.py"))
	// 仅适配已逐字节核对过 tokenizer-compat 词表的内置 Qwen4 仓库（禁用远端代码且未开启视觉模式时自动启用标准 HF 快速分词器）；
	// 绝不把该词表套用到未核对的同名社区模型；若调用方显式开启 TrustRemoteCode 或对内置 Qwen4 开启 vision_mode=on，则保留原生多模态视觉与 Python 分词器路径。
	tokenizerSetup := ""
	if compatRepo, compatRev, tokJSONSHA, ok := qwen4CompatTokenizerRevision(modelID); ok && !effectiveTrustRemote {
		qwen4Replacer := strings.NewReplacer(
			"{{QWEN4_COMPAT_REPO}}", compatRepo,
			"{{QWEN4_COMPAT_REVISION}}", compatRev,
			"{{QWEN4_TOKENIZER_JSON_SHA}}", tokJSONSHA,
		)
		tokenizerSetup = qwen4Replacer.Replace(withHFRetry.Replace(mustReadAsset("qwen4_tokenizer.sh")))
	} else if visionMode == "on" && IsVerifiedQwen4VisionRepo(modelID) {
		tokenizerSetup = `echo "[多模态视觉] 已启用 Qwen4 原生视觉看图模式（--trust-remote-code + Qwen4VLProcessor，已解除纯文本限制）"`
	}

	trustFlag := ""
	if effectiveTrustRemote {
		trustFlag = "--trust-remote-code"
	}

	r := strings.NewReplacer(
		"{{MODEL_ID}}", modelID,
		"{{PORT}}", strconv.Itoa(port),
		"{{GPU_MEM_UTIL_ENV}}", gpuMemUtilEnv,
		"{{MAX_MODEL_LEN}}", strconv.Itoa(maxLen),
		"{{SELECTED_QUANT}}", normQuant,
		"{{QUANT_FLAGS}}", quantFlags,
		"{{KV_CACHE_DTYPE}}", kvCacheDtype,
		"{{SPEC_MODE}}", specMode,
		"{{SPEC_DRAFT_N_MAX}}", specNStr,
		"{{SPEC_DRAFT_MODEL}}", specDraftModel,
		"{{FLASHINFER_AUTOTUNE}}", autotuneMode,
		"{{MAX_NUM_SEQS}}", maxSeqsStr,
		"{{MOE_BACKEND}}", moeBackend,
		"{{VISION_MODE}}", visionMode,
		"{{TOKENIZER_SETUP}}", tokenizerSetup,
		"{{WEIGHT_PROGRESS}}", strings.TrimRight(withHFRetry.Replace(mustReadAsset("vllm_weight_progress.py")), "\n"),
		"{{GPU_CAP_CHECK}}", strings.TrimRight(mustReadAsset("vllm_gpu_capability.py"), "\n"),
		"{{VLLM_FA_PROBE}}", strings.TrimRight(mustReadAsset("vllm_fa_probe.sh"), "\n"),
		"{{PARSER_PROBE}}", strings.TrimRight(mustReadAsset("vllm_parser_probe.py"), "\n"),
		"{{TOOL_CALL_PARSER}}", toolParser,
		"{{REASONING_PARSER}}", reasoningParser,
		"{{REQUIRE_BNB}}", bnbFlag,
		"{{TRUST_REMOTE_CODE}}", boolFlag(effectiveTrustRemote),
		"{{TRUST_REMOTE_CODE_FLAG}}", trustFlag,
		"{{HF_ENDPOINT}}", hfEndpoint,
		"{{HF_TOKEN}}", TokenForEndpoint(hfEndpoint, hfToken),
		"{{INSTALL_PKGS}}", quoteShellArgs(pkgs),
		"{{PORT_GUARD_BLOCK}}", strings.TrimRight(portGuard, "\n"),
		"{{REQUIRED_DISK_GB}}", formatDiskGB(p.EstimatedDiskGB),
		"{{DISK_RECLAIM_BLOCK}}", mustReadAsset("disk_reclaim.sh"),
	)
	return r.Replace(withHFRetry.Replace(mustReadAsset("vllm_launcher.sh"))) + "\n", nil
}

// RenderLlamaLauncher 渲染平台级 GGUF / llama-server 安全部署启动脚本。
func RenderLlamaLauncher(p LlamaParams) (string, error) {
	modelID, err := sanitizeArgToken(p.ModelID, "model_id")
	if err != nil || modelID == "" {
		return "", fmt.Errorf("model_id 非法或为空: %v", err)
	}
	quantTag, err := sanitizeArgToken(p.QuantTag, "quant_tag")
	if err != nil {
		return "", err
	}
	port := p.Port
	if port == 0 {
		port = 8000
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("llama-server 监听端口越界: %d", port)
	}
	ctxSize := p.CtxSize
	if ctxSize <= 0 {
		ctxSize = 16384
	}
	if ctxSize > 4194304 {
		return "", fmt.Errorf("ctx_size 越界（上限 4194304）: %d", ctxSize)
	}
	ngl := p.NGL
	if ngl <= 0 {
		ngl = 99
	}
	if ngl > 1024 {
		return "", fmt.Errorf("ngl 越界（上限 1024）: %d", ngl)
	}
	hfEndpoint, err := SanitizeHTTPSURL(p.HFEndpoint)
	if err != nil {
		return "", err
	}
	hfToken, err := SanitizeShellValue(p.HFToken, "hf_token")
	if err != nil {
		return "", err
	}
	chatTemplate := strings.TrimSpace(p.ChatTemplate)
	if chatTemplate != "" && !safeParserNameRe.MatchString(chatTemplate) {
		return "", fmt.Errorf("chat_template 含非法字符: %q", p.ChatTemplate)
	}
	if p.ParallelSlots < 0 || p.ParallelSlots > 16 {
		return "", fmt.Errorf("parallel_slots 越界（允许 0 表示自动或 1..16）: %d", p.ParallelSlots)
	}
	parallelStr := ""
	if p.ParallelSlots > 0 {
		parallelStr = strconv.Itoa(p.ParallelSlots)
	}
	flashAttn := strings.ToLower(strings.TrimSpace(p.FlashAttn))
	switch flashAttn {
	case "", "on", "off", "auto":
	default:
		return "", fmt.Errorf("flash_attn 仅支持 on/off/auto，实际: %q", p.FlashAttn)
	}
	reasoningFormat := strings.ToLower(strings.TrimSpace(p.ReasoningFormat))
	switch reasoningFormat {
	case "", "auto", "deepseek", "deepseek-legacy", "none":
	default:
		return "", fmt.Errorf("reasoning_format 仅支持 auto/deepseek/deepseek-legacy/none，实际: %q", p.ReasoningFormat)
	}
	reasoningEffort := strings.ToLower(strings.TrimSpace(p.ReasoningEffort))
	switch reasoningEffort {
	case "", "low", "medium", "high", "xhigh", "minimal", "none":
	default:
		return "", fmt.Errorf("reasoning_effort 仅支持 low/medium/high/xhigh/minimal/none，实际: %q", p.ReasoningEffort)
	}
	reasoningBudgetStr := ""
	if p.ReasoningBudget != nil {
		if *p.ReasoningBudget < -1 || *p.ReasoningBudget > 131072 {
			return "", fmt.Errorf("reasoning_budget 越界（允许 -1..131072）: %d", *p.ReasoningBudget)
		}
		reasoningBudgetStr = strconv.Itoa(*p.ReasoningBudget)
	}
	kvCacheType := strings.ToLower(strings.TrimSpace(p.KVCacheType))
	switch kvCacheType {
	case "", "auto", "off", "none", "q8_0", "q8_0_q4_0", "q8_0/q4_0", "auto_128k_q4", "q4_0", "q4_1", "f16", "bf16":
	default:
		return "", fmt.Errorf("kv_cache_type 仅支持 auto/off/none/q8_0/q8_0_q4_0/q8_0/q4_0/auto_128k_q4/q4_0/q4_1/f16/bf16，实际: %q", p.KVCacheType)
	}
	specDFlash := strings.ToLower(strings.TrimSpace(p.SpecDFlash))
	switch specDFlash {
	case "", "auto", "on", "off":
	default:
		return "", fmt.Errorf("spec_dflash 仅支持 auto/on/off，实际: %q", p.SpecDFlash)
	}
	specMode := strings.ToLower(strings.TrimSpace(p.SpecMode))
	switch specMode {
	case "", "auto", "dflash", "mtp", "off":
	default:
		return "", fmt.Errorf("spec_mode 仅支持 auto/dflash/mtp/off，实际: %q", p.SpecMode)
	}
	if p.SpecDraftNMax < 0 || p.SpecDraftNMax > 32 {
		return "", fmt.Errorf("spec_draft_n_max 越界（允许 0 表示自动或 1..32）: %d", p.SpecDraftNMax)
	}
	specDraftNMaxStr := ""
	if p.SpecDraftNMax > 0 {
		specDraftNMaxStr = strconv.Itoa(p.SpecDraftNMax)
	}
	nCPUMoE := strings.ToLower(strings.TrimSpace(p.NCPUMoE))
	switch nCPUMoE {
	case "", "auto", "off":
	default:
		nVal, nErr := strconv.Atoi(nCPUMoE)
		if nErr != nil || nVal < 0 || nVal > 128 {
			return "", fmt.Errorf("n_cpu_moe 仅支持 auto/off 或 0..128 整数，实际: %q", p.NCPUMoE)
		}
		nCPUMoE = strconv.Itoa(nVal)
	}
	if p.TotalLayers < 0 || p.TotalLayers > 256 {
		return "", fmt.Errorf("total_layers 越界（允许 0..256）: %d", p.TotalLayers)
	}
	totalLayersStr := ""
	if p.TotalLayers > 0 {
		totalLayersStr = strconv.Itoa(p.TotalLayers)
	}
	if p.HostOffloadMiB < 0 || p.HostOffloadMiB > 131072 {
		return "", fmt.Errorf("host_offload_mib 越界（允许 0..131072）: %d", p.HostOffloadMiB)
	}
	hostOffloadMiBStr := ""
	if p.HostOffloadMiB > 0 {
		hostOffloadMiBStr = strconv.Itoa(p.HostOffloadMiB)
	}
	mmproj := strings.ToLower(strings.TrimSpace(p.MMProj))
	switch mmproj {
	case "", "off", "on", "auto":
	default:
		return "", fmt.Errorf("mmproj 仅支持 on/off/auto，实际: %q", p.MMProj)
	}
	uncLoRA := strings.ToLower(strings.TrimSpace(p.UncensoredLoRA))
	loraRepo, loraFile := "", ""
	switch uncLoRA {
	case "", "off":
	case "on":
		spec, ok := LookupUncensoredLoRA(modelID)
		if !ok {
			return "", fmt.Errorf("模型 %q 无可用同底座 GGUF 无审查 LoRA（LoRA 不跨底座通用，请保持关闭或选用去审查整模型版）", modelID)
		}
		loraRepo = spec.Repo
		loraFile = spec.File
	default:
		return "", fmt.Errorf("uncensored_lora 仅支持 on/off，实际: %q", p.UncensoredLoRA)
	}
	portGuard, err := RenderPortGuardAfterPrelude(port, modelID, p.CardStart)
	if err != nil {
		return "", err
	}

	r := strings.NewReplacer(
		"{{MODEL_ID}}", modelID,
		"{{QUANT_TAG}}", quantTag,
		"{{CTX_SIZE}}", strconv.Itoa(ctxSize),
		"{{NGL}}", strconv.Itoa(ngl),
		"{{PORT}}", strconv.Itoa(port),
		"{{CHAT_TEMPLATE}}", chatTemplate,
		"{{DISABLE_JINJA}}", boolFlag(p.DisableJinja),
		"{{PARALLEL_SLOTS}}", parallelStr,
		"{{FLASH_ATTN}}", flashAttn,
		"{{REASONING_FORMAT}}", reasoningFormat,
		"{{REASONING_EFFORT}}", reasoningEffort,
		"{{REASONING_BUDGET}}", reasoningBudgetStr,
		"{{KV_CACHE_TYPE}}", kvCacheType,
		"{{SPEC_DFLASH}}", specDFlash,
		"{{SPEC_MODE}}", specMode,
		"{{SPEC_DRAFT_N_MAX}}", specDraftNMaxStr,
		"{{N_CPU_MOE}}", nCPUMoE,
		"{{TOTAL_LAYERS}}", totalLayersStr,
		"{{HOST_OFFLOAD_MIB}}", hostOffloadMiBStr,
		"{{MMPROJ}}", mmproj,
		"{{LORA_REPO}}", loraRepo,
		"{{LORA_FILE}}", loraFile,
		"{{HF_ENDPOINT}}", hfEndpoint,
		"{{HF_TOKEN}}", TokenForEndpoint(hfEndpoint, hfToken),
		"{{GGUF_INSTALLER_PY}}", mustReadAsset("gguf_installer.py"),
		"{{GGUF_RESOLVER_PY}}", mustReadAsset("gguf_extras.py")+"\n"+mustReadAsset("gguf_resolver.py"),
		"{{GGUF_VRAM_GUARD}}", mustReadAsset("gguf_vram_guard.sh"),
		"{{PORT_GUARD_BLOCK}}", strings.TrimRight(portGuard, "\n"),
		"{{REQUIRED_DISK_GB}}", formatDiskGB(p.EstimatedDiskGB),
		"{{DISK_RECLAIM_BLOCK}}", mustReadAsset("disk_reclaim.sh"),
	)
	return r.Replace(mustReadAsset("llama_launcher.sh")) + "\n", nil
}

// RenderStrataLauncher 渲染锁版本受审 Strata 无头安全部署启动脚本（严格校验并消毒全部参数）。
func RenderStrataLauncher(p StrataParams) (string, error) {
	modelID, err := sanitizeArgToken(p.ModelID, "model_id")
	if err != nil || modelID == "" {
		return "", fmt.Errorf("model_id 非法或为空: %v", err)
	}
	modelAlias := modelID
	if strings.TrimSpace(p.ModelAlias) != "" {
		modelAlias, err = sanitizeArgToken(p.ModelAlias, "model_alias")
		if err != nil || strings.Contains(modelAlias, ",") {
			return "", fmt.Errorf("model_alias 含非法字符或逗号: %q", p.ModelAlias)
		}
	}
	family := strings.ToLower(strings.TrimSpace(p.Family))
	switch family {
	case "q4_lite", "nemochonk", "qwen38", "hy4", "ling32", "dsv41":
	default:
		return "", fmt.Errorf("strata family 仅支持白名单 q4_lite/nemochonk/qwen38/hy4/ling32/dsv41，实际: %q", p.Family)
	}
	variant, err := SanitizeShellValue(p.Variant, "variant")
	if err != nil {
		return "", err
	}
	if variant != "" {
		if strings.HasPrefix(variant, "-") || strings.Contains(variant, "..") || !safeStrataVariantRe.MatchString(variant) {
			return "", fmt.Errorf("strata variant 含非法字符或路径穿越: %q", p.Variant)
		}
	}
	companionRepo, err := sanitizeArgToken(p.CompanionRepo, "companion_repo")
	if err != nil {
		return "", err
	}
	if companionRepo != "" {
		if strings.Contains(companionRepo, "..") || !safeRepoPairRe.MatchString(companionRepo) {
			return "", fmt.Errorf("companion_repo 仅允许合法 org/repo 仓库标识: %q", p.CompanionRepo)
		}
	}
	port := p.Port
	if port == 0 {
		port = 8000
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("strata 监听端口越界（允许 1..65535）: %d", port)
	}
	ctxSize := p.CtxSize
	if ctxSize <= 0 {
		ctxSize = 32768
	}
	if ctxSize < 256 || ctxSize > 1048576 {
		return "", fmt.Errorf("strata ctx_size 越界（允许 256..1048576）: %d", ctxSize)
	}
	parallelSlots := p.ParallelSlots
	if parallelSlots < 1 || parallelSlots > 4 {
		parallelSlots = 1
	}
	kvCacheType := strings.ToLower(strings.TrimSpace(p.KVCacheType))
	switch kvCacheType {
	case "", "auto", "int8", "q4_0", "k8v4", "fp16", "fp8", "fp4", "q8_0", "bf16":
	default:
		return "", fmt.Errorf("strata kv_cache_type 不在白名单内: %q", p.KVCacheType)
	}
	lowRAMMode := strings.ToLower(strings.TrimSpace(p.LowRAMMode))
	if lowRAMMode == "" {
		lowRAMMode = "auto"
	}
	switch lowRAMMode {
	case "auto", "on", "off":
	default:
		return "", fmt.Errorf("strata low_ram_mode 仅支持 auto/on/off，实际: %q", p.LowRAMMode)
	}
	specMode := strings.ToLower(strings.TrimSpace(p.SpecMode))
	if specMode == "" {
		specMode = "auto"
	}
	switch specMode {
	case "auto", "on", "off", "mtp", "dmtp5", "dflash2", "dfly2.1", "dspark":
	default:
		return "", fmt.Errorf("strata spec_mode 仅支持 auto/on/off/mtp/dmtp5/dflash2/dfly2.1/dspark，实际: %q", p.SpecMode)
	}
	if (family == "q4_lite" || family == "qwen38") && specMode == "off" && !strings.HasSuffix(strings.ToLower(variant), ".strata") {
		return "", fmt.Errorf("Strata native 索引包（%s）受底层引擎硬约束必须启用 --spec >= 2，不支持将 spec_mode 设为 off（不会静默开启）；请改选 auto 或 mtp 后重试", family)
	}
	visionMode := strings.ToLower(strings.TrimSpace(p.VisionMode))
	if visionMode == "" {
		visionMode = "off"
	}
	switch visionMode {
	case "off", "on":
	default:
		return "", fmt.Errorf("strata vision_mode 仅支持 off/on，实际: %q", p.VisionMode)
	}
	for name, val := range map[string]float64{
		"min_ram_gb":        p.MinRAMGB,
		"low_ram_min_gb":    p.LowRAMMinGB,
		"estimated_disk_gb": p.EstimatedDiskGB,
	} {
		if !(val >= 0 && val <= 100000) {
			return "", fmt.Errorf("strata 参数 %s 越界或非有限数值: %v", name, val)
		}
	}
	hfEndpoint, err := SanitizeHTTPSURL(p.HFEndpoint)
	if err != nil {
		return "", err
	}
	hfToken, err := SanitizeShellValue(p.HFToken, "hf_token")
	if err != nil {
		return "", err
	}
	portGuard, err := RenderPortGuardAfterPrelude(port, modelID, p.CardStart)
	if err != nil {
		return "", err
	}
	withHFRetry := strings.NewReplacer("# __NEXUS_HF_RETRY__", mustReadAsset("vllm_hf_retry.py"))
	r := strings.NewReplacer(
		"{{MODEL_ID}}", modelID,
		"{{MODEL_ALIAS}}", modelAlias,
		"{{FAMILY}}", family,
		"{{VARIANT}}", variant,
		"{{COMPANION_REPO}}", companionRepo,
		"{{PORT}}", strconv.Itoa(port),
		"{{CTX_SIZE}}", strconv.Itoa(ctxSize),
		"{{PARALLEL_SLOTS}}", strconv.Itoa(parallelSlots),
		"{{KV_CACHE_TYPE}}", kvCacheType,
		"{{LOW_RAM_MODE}}", lowRAMMode,
		"{{SPEC_MODE}}", specMode,
		"{{VISION_MODE}}", visionMode,
		"{{MIN_RAM_GB}}", formatDiskGB(p.MinRAMGB),
		"{{LOW_RAM_MIN_GB}}", formatDiskGB(p.LowRAMMinGB),
		"{{REQUIRED_DISK_GB}}", formatDiskGB(p.EstimatedDiskGB),
		"{{HF_ENDPOINT}}", hfEndpoint,
		"{{HF_TOKEN}}", TokenForEndpoint(hfEndpoint, hfToken),
		"{{STRATA_INSTALLER_PY}}", mustReadAsset("strata_installer.py"),
		"{{STRATA_RESOLVER_PY}}", withHFRetry.Replace(mustReadAsset("strata_resolver.py")),
		"{{STRATA_PROFILER_PY}}", mustReadAsset("strata_profiler.py"),
		"{{PORT_GUARD_BLOCK}}", strings.TrimRight(portGuard, "\n"),
		"{{DISK_RECLAIM_BLOCK}}", mustReadAsset("disk_reclaim.sh"),
	)
	return r.Replace(mustReadAsset("strata_launcher.sh")) + "\n", nil
}

// RenderBasaltLauncher 渲染锁版本受审 Basalt v0.12.0（Blackwell 专属）无头安全部署启动脚本。
func RenderBasaltLauncher(p BasaltParams) (string, error) {
	modelID, err := sanitizeArgToken(p.ModelID, "model_id")
	if err != nil || modelID == "" {
		return "", fmt.Errorf("model_id 非法或为空: %v", err)
	}
	modelAlias := modelID
	if strings.TrimSpace(p.ModelAlias) != "" {
		modelAlias, err = sanitizeArgToken(p.ModelAlias, "model_alias")
		if err != nil || strings.Contains(modelAlias, ",") {
			return "", fmt.Errorf("model_alias 含非法字符或逗号: %q", p.ModelAlias)
		}
	}
	variant := strings.ToUpper(strings.TrimSpace(p.Variant))
	if variant == "" {
		variant = "NVFP4"
	}
	switch variant {
	case "NVFP4", "MXFP8", "STQ-3.50BPW", "STQ-3.00BPW", "STQ-2.50BPW", "STQ-2.00BPW":
	default:
		return "", fmt.Errorf("basalt variant 仅支持白名单 NVFP4/MXFP8/STQ-3.50BPW/STQ-3.00BPW/STQ-2.50BPW/STQ-2.00BPW，实际: %q", p.Variant)
	}
	port := p.Port
	if port == 0 {
		port = 8000
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("basalt 监听端口越界（允许 1..65535）: %d", port)
	}
	ctxSize := p.CtxSize
	if ctxSize <= 0 {
		ctxSize = 131072
	}
	if ctxSize < 256 || ctxSize > 1048576 {
		return "", fmt.Errorf("basalt ctx_size 越界（允许 256..1048576）: %d", ctxSize)
	}
	kvCacheType := strings.ToLower(strings.TrimSpace(p.KVCacheType))
	if kvCacheType == "" || kvCacheType == "auto" {
		kvCacheType = "int8"
	}
	switch kvCacheType {
	case "int8", "fp16", "nvfp4", "k8v4", "k8v5", "fp8":
	default:
		return "", fmt.Errorf("basalt kv_cache_type 不在白名单内（允许 int8/fp16/nvfp4/k8v4/k8v5/fp8）: %q", p.KVCacheType)
	}
	isGlimmer := IsBasaltMuseGlimmerRepo(modelID)
	pleIO := strings.ToLower(strings.TrimSpace(p.PLEIO))
	if isGlimmer {
		if pleIO == "" || pleIO == "none" || pleIO == "ram" || pleIO == "direct" {
			// Muse Glimmer 1.5 为稠密模型无 PLE 词表，统一置空避免写入不被接受的 ple-io 配置键。
			pleIO = ""
		} else {
			return "", fmt.Errorf("basalt ple_io 非法: %q", p.PLEIO)
		}
	} else {
		if pleIO == "" {
			pleIO = "ram"
		}
		switch pleIO {
		case "ram", "direct":
		default:
			return "", fmt.Errorf("basalt ple_io 仅支持 ram/direct，实际: %q", p.PLEIO)
		}
	}
	drafter := strings.ToLower(strings.TrimSpace(p.Drafter))
	if drafter == "" {
		drafter = "dflash2"
	}
	if isGlimmer {
		switch drafter {
		case "dflash2", "off":
		default:
			return "", fmt.Errorf("basalt Muse Glimmer 1.5 drafter 仅支持 dflash2/off，实际: %q", p.Drafter)
		}
	} else {
		switch drafter {
		case "dflash2", "dmtp", "mtp", "off":
		default:
			return "", fmt.Errorf("basalt drafter 仅支持 dflash2/dmtp/mtp/off，实际: %q", p.Drafter)
		}
	}
	visionMode := strings.ToLower(strings.TrimSpace(p.VisionMode))
	if visionMode == "" {
		visionMode = "off"
	}
	if visionMode == "on" {
		visionMode = "dynamic"
	}
	switch visionMode {
	case "off", "dynamic":
	default:
		return "", fmt.Errorf("basalt vision_mode 仅支持 off/dynamic，实际: %q", p.VisionMode)
	}
	maxRunning := p.MaxRunning
	if maxRunning == 0 {
		maxRunning = 4
	}
	if maxRunning < 1 || maxRunning > 32 {
		return "", fmt.Errorf("basalt max_running 越界（允许 1..32）: %d", maxRunning)
	}
	if !(p.EstimatedDiskGB >= 0 && p.EstimatedDiskGB <= 100000) {
		return "", fmt.Errorf("basalt 参数 estimated_disk_gb 越界或非有限数值: %v", p.EstimatedDiskGB)
	}
	hfEndpoint, err := SanitizeHTTPSURL(p.HFEndpoint)
	if err != nil {
		return "", err
	}
	hfToken, err := SanitizeShellValue(p.HFToken, "hf_token")
	if err != nil {
		return "", err
	}
	portGuard, err := RenderPortGuardAfterPrelude(port, modelID, p.CardStart)
	if err != nil {
		return "", err
	}
	withHFRetry := strings.NewReplacer("# __NEXUS_HF_RETRY__", mustReadAsset("vllm_hf_retry.py"))
	r := strings.NewReplacer(
		"{{MODEL_ID}}", modelID,
		"{{MODEL_ALIAS}}", modelAlias,
		"{{VARIANT}}", variant,
		"{{PORT}}", strconv.Itoa(port),
		"{{CTX_SIZE}}", strconv.Itoa(ctxSize),
		"{{KV_CACHE_TYPE}}", kvCacheType,
		"{{PLE_IO}}", pleIO,
		"{{DRAFTER}}", drafter,
		"{{VISION_MODE}}", visionMode,
		"{{MAX_RUNNING}}", strconv.Itoa(maxRunning),
		"{{REQUIRED_DISK_GB}}", formatDiskGB(p.EstimatedDiskGB),
		"{{HF_ENDPOINT}}", hfEndpoint,
		"{{HF_TOKEN}}", TokenForEndpoint(hfEndpoint, hfToken),
		"{{BASALT_INSTALLER_PY}}", mustReadAsset("basalt_installer.py"),
		"{{BASALT_RESOLVER_PY}}", withHFRetry.Replace(mustReadAsset("basalt_resolver.py")),
		"{{PORT_GUARD_BLOCK}}", strings.TrimRight(portGuard, "\n"),
		"{{DISK_RECLAIM_BLOCK}}", mustReadAsset("disk_reclaim.sh"),
	)
	return r.Replace(mustReadAsset("basalt_launcher.sh")) + "\n", nil
}

// RenderMultimodalLauncher 渲染图像/音画视频/语音与音乐多模态推理服务安全启动脚本。
func RenderMultimodalLauncher(p MultimodalParams) (string, error) {
	modality := strings.ToLower(strings.TrimSpace(p.Modality))
	if modality != "image" && modality != "video" && modality != "audio" {
		return "", fmt.Errorf("不支持的多模态类型: %q", p.Modality)
	}
	modelID, err := sanitizeArgToken(p.ModelID, "model_id")
	if err != nil || modelID == "" {
		return "", fmt.Errorf("model_id 非法或为空: %v", err)
	}
	port := p.Port
	if port == 0 {
		switch modality {
		case "video":
			port = 8200
		case "audio":
			port = 8090
		default:
			port = 8188
		}
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("多模态监听端口越界: %d", port)
	}
	steps := p.Steps
	if steps <= 0 {
		steps = 8
	}
	if steps > 500 {
		return "", fmt.Errorf("steps 越界（上限 500）: %d", steps)
	}
	frames := p.Frames
	if frames <= 0 {
		frames = 49
	}
	if strings.EqualFold(modelID, "MiniMaxAI/MiniMax-H3") && frames < 124 {
		frames = 124
	}
	if frames > 4096 {
		return "", fmt.Errorf("frames 越界（上限 4096）: %d", frames)
	}
	fpsExplicit := p.FPSExplicit || p.FPS > 0
	fps := p.FPS
	if fps <= 0 {
		fps = 24
	}
	if fps > 240 {
		return "", fmt.Errorf("fps 越界（上限 240）: %d", fps)
	}
	res, err := sanitizeArgToken(p.Resolution, "resolution")
	if err != nil {
		return "", err
	}
	if res == "" && modality == "image" {
		res = "1024x1024"
	}
	hfEndpoint, err := SanitizeHTTPSURL(p.HFEndpoint)
	if err != nil {
		return "", err
	}
	hfToken, err := SanitizeShellValue(p.HFToken, "hf_token")
	if err != nil {
		return "", err
	}

	pipeKind := strings.ToLower(strings.TrimSpace(p.PipelineKind))
	if pipeKind != "" && !safePipelineKind.MatchString(pipeKind) {
		return "", fmt.Errorf("多模态工作流标识符不合法")
	}
	if pipeKind == "" {
		low := strings.ToLower(modelID)
		switch {
		case low == "minimaxai/minimax-h3":
			pipeKind = "modular_minimax_h3"
		case low == "minimaxai/minimax-h3-image":
			pipeKind = "modular_minimax_h3_image"
		case low == "black-forest-labs/flux-3-image-klein":
			pipeKind = "modular_flux3_distilled"
		case low == "black-forest-labs/flux-3-image-klein-base":
			pipeKind = "modular_flux3"
		default:
			if modality == "audio" {
				switch inferred := inferAudioPipelineKind(modelID, nil); inferred {
				case "modular_minimax_music3", "cosyvoice3", "indextts25", "moss_tts", "acestep15", "acestep15_xl_turbo_diffusers", "yue2", "drama3_sglang_omni", "dots_tts_sglang_omni":
					pipeKind = inferred
				}
			}
		}
	}
	preferFP16 := "0"
	if modality == "image" && (strings.Contains(strings.ToLower(modelID), "sdxl") || strings.Contains(strings.ToLower(modelID), "xl-turbo")) && !allowPatternsExcludeFP16Variant(p.AllowPatterns) {
		preferFP16 = "1"
	}

	basePkgs := defaultMultimodalPackages(modality, pipeKind, modelID)
	allPkgs := sanitizePipList(append(basePkgs, p.Packages...))
	envProfile, verifyImports := ResolveMultimodalEnvProfile(modality, modelID, allPkgs, pipeKind)
	allows := sanitizeIgnorePatterns(p.AllowPatterns, false)
	ignores := sanitizeIgnorePatterns(p.IgnorePatterns, preferFP16 == "1")
	p.FPSExplicit = fpsExplicit
	l4EnvLines, err := renderMultimodalL4EnvBlock(p)
	if err != nil {
		return "", err
	}
	portGuard, err := RenderPortGuardAfterPrelude(port, modelID, p.CardStart)
	if err != nil {
		return "", err
	}

	r := strings.NewReplacer(
		"{{MODALITY}}", modality,
		"{{MODEL_ID}}", modelID,
		"{{PIPELINE_KIND}}", pipeKind,
		"{{PORT}}", strconv.Itoa(port),
		"{{STEPS}}", strconv.Itoa(steps),
		"{{FRAMES}}", strconv.Itoa(frames),
		"{{FPS}}", strconv.Itoa(fps),
		"{{RESOLUTION}}", res,
		"{{ALLOW_PATTERNS}}", strings.Join(allows, ","),
		"{{IGNORE_PATTERNS}}", strings.Join(ignores, ","),
		"{{PREFER_FP16}}", preferFP16,
		"{{ENV_PROFILE}}", envProfile,
		"{{MM_L4_ENV_BLOCK}}", l4EnvLines,
		"{{HF_ENDPOINT}}", hfEndpoint,
		"{{HF_TOKEN}}", TokenForEndpoint(hfEndpoint, hfToken),
		"{{INSTALL_PKGS}}", quoteShellArgs(allPkgs),
		"{{VERIFY_IMPORTS}}", verifyImports,
		"{{MULTIMODAL_SERVER_PY}}", strings.TrimRight(MultimodalServerSource(), "\n"),
		"{{MM_DOWNLOADER_PY}}", mustReadAsset("mm_downloader.py"),
		"{{MM_PREFLIGHT_PY}}", mustReadAsset("multimodal_preflight.py"),
		"{{MM_EXT_SETUP}}", strings.ReplaceAll(mustReadAsset("multimodal_ext_setup.sh"), "{{TORCH_COMPAT_B64}}", torchCompatBase64()),
		"{{AUDIO_ENV_SETUP}}", mustReadAsset("multimodal_audio_setup.sh"),
		"{{SGLANG_OMNI_LAUNCH}}", mustReadAsset("multimodal_sglang_launch.sh"),
		"{{PORT_GUARD_BLOCK}}", strings.TrimRight(portGuard, "\n"),
		"{{TRUST_REMOTE_CODE}}", boolFlag(p.TrustRemoteCode),
		"{{REQUIRED_DISK_GB}}", formatDiskGB(p.EstimatedDiskGB),
		"{{DISK_RECLAIM_BLOCK}}", mustReadAsset("disk_reclaim.sh"),
	)
	return r.Replace(mustReadAsset("multimodal_launcher.sh")) + "\n", nil
}

// RenderHealthProbe 渲染纯只读远端模型探针与实时显卡遥测脚本。
func RenderHealthProbe(p HealthProbeParams) (string, error) {
	if p.Port < 1 || p.Port > 65535 {
		return "", fmt.Errorf("探针端口越界: %d", p.Port)
	}
	hpath := strings.TrimSpace(p.HealthPath)
	if hpath == "" {
		hpath = "/v1/models"
	}
	if !safeHealthRe.MatchString(hpath) || strings.Contains(hpath, "//") || hasDotDotSegment(hpath) {
		return "", fmt.Errorf("健康检查路径含非法字符: %q", hpath)
	}
	expLog := strings.TrimSpace(p.ExpectedLogFile)
	if expLog != "" {
		match := safeLogFileRe.FindStringSubmatch(expLog)
		if match == nil || match[1] != strconv.Itoa(p.Port) {
			return "", fmt.Errorf("探针日志名称或端口不匹配")
		}
	}
	speedEngine := p.SpeedEngine
	if (speedEngine != "llama-server" && speedEngine != "vllm" && speedEngine != "strata" && speedEngine != "strata-q4-lite" && speedEngine != "basalt") || len(p.SpeedModel) == 0 || len(p.SpeedModel) > 512 {
		speedEngine = ""
	}
	speedModel := ""
	if speedEngine != "" {
		speedModel = base64.StdEncoding.EncodeToString([]byte(p.SpeedModel))
	}
	semanticFlag := "0"
	if p.SemanticProbe && (speedEngine == "llama-server" || speedEngine == "strata" || speedEngine == "strata-q4-lite") {
		semanticFlag = "1"
	}
	r := strings.NewReplacer(
		"{{PORT}}", strconv.Itoa(p.Port),
		"{{HEALTH_PATH}}", hpath,
		"{{EXPECTED_LOG}}", expLog,
		"{{SPEED_ENGINE}}", speedEngine,
		"{{SPEED_MODEL}}", speedModel,
		"{{SEMANTIC_PROBE}}", semanticFlag,
		"{{MODEL_SPEED_PROBE_PY}}", mustReadAsset("model_speed_probe.py"),
	)
	return r.Replace(mustReadAsset("health_probe.sh")) + "\n", nil
}

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func boolFlag(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

func formatDiskGB(v float64) string {
	if v <= 0 || v != v || v > 100000 {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}

// DiskReclaimScript 返回内嵌的跨引擎低盘水位自检与非活跃旧缓存安全回收 Shell 函数块。
func DiskReclaimScript() string {
	return mustReadAsset("disk_reclaim.sh")
}

// VoiceTrainScript 返回 VoxCPM2 专属音色训练节点脚本（整理录音、LoRA 训练、导出、云盘保存）。
func VoiceTrainScript() string {
	return mustReadAsset("torch_compat.py") + "\n" + mustReadAsset("voice_train_core.py") + "\n" + mustReadAsset("voice_train.py") + "\n"
}

// UncensoredLoRASpec 描述经 HF 官方实核且与目标底座严格匹配的无审查 GGUF LoRA 挂载规格。
type UncensoredLoRASpec struct {
	Repo        string
	File        string
	License     string
	SizeMiB     float64
	VRAMDeltaGB float64
	DiskDeltaGB float64
}

// LookupUncensoredLoRA 按精确底座仓库名查询已核实的同底座 GGUF 无审查 LoRA；LoRA 严禁跨底座通用。
func LookupUncensoredLoRA(modelID string) (UncensoredLoRASpec, bool) {
	switch strings.ToLower(strings.TrimSpace(modelID)) {
	case "meta-models/muse-glimmer-1.5-30b-gguf", "unsloth/muse-glimmer-1.5-30b-gguf":
		return UncensoredLoRASpec{
			Repo:        "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			File:        "Muse-Glimmer-1.5-30B-Uncensored-LoRA.gguf",
			License:     "Apache-2.0",
			SizeMiB:     8.23,
			VRAMDeltaGB: 0.15,
			DiskDeltaGB: 0.02,
		}, true
	case "unsloth/qwen4-35b-a3b-gguf":
		return UncensoredLoRASpec{
			Repo:        "ZeroWw/Qwen4-35B-A3B-Uncensored-LoRA-GGUF",
			File:        "Qwen4-35B-A3B-Uncensored-LoRA.gguf",
			License:     "Apache-2.0（继承底座）",
			SizeMiB:     65.87,
			VRAMDeltaGB: 0.25,
			DiskDeltaGB: 0.08,
		}, true
	case "unsloth/qwen3.8-27b-gguf":
		return UncensoredLoRASpec{
			Repo:        "MurakumoKyo/Qwen3.8-27B-Uncensored-LoRA-GGUF",
			File:        "PhalaCloud-Qwen3.8-27B-Uncensored-LoRA_BF16.gguf",
			License:     "Apache-2.0",
			SizeMiB:     12.39,
			VRAMDeltaGB: 0.15,
			DiskDeltaGB: 0.02,
		}, true
	case "unsloth/gemma-4-26b-a4b-it-gguf":
		return UncensoredLoRASpec{
			Repo:        "ZeroWw/gemma-4-26B-A4B-it-Uncensored-LoRA-GGUF",
			File:        "gemma-4-26B-A4B-it-Uncensored-LoRA.gguf",
			License:     "Gemma",
			SizeMiB:     10.28,
			VRAMDeltaGB: 0.15,
			DiskDeltaGB: 0.02,
		}, true
	default:
		return UncensoredLoRASpec{}, false
	}
}

// TranscriptionServer 返回全部内置语音识别引擎（Whisper / faster-whisper / SenseVoice / Qwen3-ASR / Fun-ASR-Nano）共用的字幕服务。
func TranscriptionServer() string {
	parts := []string{
		mustReadAsset("torch_compat.py"),
		mustReadAsset("transcription_opts.py"),
		mustReadAsset("transcription_qwen3.py"),
		mustReadAsset("transcription_faster_whisper.py"),
		mustReadAsset("transcription_server.py"),
	}
	return strings.Join(parts, "\n") + "\n"
}

func sanitizeL4Toggle(val, field string, allowed ...string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(val))
	if v == "" {
		return "", nil
	}
	for _, a := range allowed {
		if v == a {
			return v, nil
		}
	}
	return "", fmt.Errorf("参数 %s 仅支持 %s，实际: %q", field, strings.Join(allowed, "/"), val)
}

func renderMultimodalL4EnvBlock(p MultimodalParams) (string, error) {
	sage, err := sanitizeL4Toggle(p.SageAttention, "sage_attention", "on", "off", "force", "auto")
	if err != nil {
		return "", err
	}
	fastFP8, err := sanitizeL4Toggle(p.FastFP8Matmul, "fast_fp8_matmul", "on", "off", "auto")
	if err != nil {
		return "", err
	}
	compileFlag, err := sanitizeL4Toggle(p.TorchCompile, "torch_compile", "on", "off")
	if err != nil {
		return "", err
	}
	teaCache, err := sanitizeL4Toggle(p.TeaCache, "teacache", "on", "off")
	if err != nil {
		return "", err
	}
	vaeTiling, err := sanitizeL4Toggle(p.VAETiling, "vae_tiling", "on", "off", "auto")
	if err != nil {
		return "", err
	}
	vaeSlicing, err := sanitizeL4Toggle(p.VAESlicing, "vae_slicing", "on", "off", "auto")
	if err != nil {
		return "", err
	}
	encOffload, err := sanitizeL4Toggle(p.EncoderOffload, "encoder_offload", "on", "off", "auto")
	if err != nil {
		return "", err
	}
	upsampler, err := sanitizeL4Toggle(p.PromptUpsampler, "prompt_upsampler", "on", "off", "auto", "required", "w4a8_required", "w4a8")
	if err != nil {
		return "", err
	}
	quantTag, err := sanitizeArgToken(p.QuantTag, "quant_tag")
	if err != nil {
		return "", err
	}
	fixedSigmas := strings.TrimSpace(p.FixedSigmas)
	if fixedSigmas != "" {
		for _, tok := range strings.Split(fixedSigmas, ",") {
			if _, perr := strconv.ParseFloat(strings.TrimSpace(tok), 64); perr != nil {
				return "", fmt.Errorf("fixed_sigmas 含非法浮点值: %q", tok)
			}
		}
	}
	loraRepo, err := sanitizeArgToken(p.LoRARepo, "lora_repo")
	if err != nil {
		return "", err
	}
	loraWeight, err := sanitizeArgToken(p.LoRAWeightName, "lora_weight_name")
	if err != nil {
		return "", err
	}
	audioBackend, err := sanitizeL4Toggle(p.AudioBackend, "audio_backend", "native", "vllm-omni", "sglang-omni", "faster-whisper")
	if err != nil {
		return "", err
	}
	if p.MaxNumSeqs < 0 || p.MaxNumSeqs > 64 {
		return "", fmt.Errorf("max_num_seqs 越界（允许 0..64）: %d", p.MaxNumSeqs)
	}
	streamChunked, err := sanitizeL4Toggle(p.StreamChunked, "stream_chunked", "on", "off")
	if err != nil {
		return "", err
	}
	baseRepo, err := sanitizeArgToken(p.BaseRepo, "base_repo")
	if err != nil {
		return "", err
	}
	if baseRepo != "" && !safeRepoPairRe.MatchString(baseRepo) {
		return "", fmt.Errorf("base_repo 须为标准 owner/repo 格式，实际: %q", p.BaseRepo)
	}
	auxCleaned := make([]string, 0, len(p.AuxRepos))
	for _, rawSpec := range p.AuxRepos {
		spec := strings.TrimSpace(rawSpec)
		if spec == "" {
			continue
		}
		if strings.Contains(spec, "||") {
			return "", fmt.Errorf("aux_repos 项不得包含分隔符 ||: %q", rawSpec)
		}
		repoPart, relPart, ok := strings.Cut(spec, "::")
		if !ok || !safeRepoPairRe.MatchString(repoPart) {
			return "", fmt.Errorf("aux_repos 项须为 owner/repo::relative_path 格式: %q", rawSpec)
		}
		safeRel, rErr := sanitizeArgToken(relPart, "aux_repos.path")
		if rErr != nil || safeRel == "" || strings.HasPrefix(safeRel, "/") || hasDotDotSegment(safeRel) || strings.Contains(safeRel, "::") {
			return "", fmt.Errorf("aux_repos 相对路径非法: %q", rawSpec)
		}
		auxCleaned = append(auxCleaned, repoPart+"::"+safeRel)
	}
	defGuidance := strings.TrimSpace(p.DefaultGuidanceScale)
	if defGuidance != "" {
		if _, gErr := sanitizeArgToken(defGuidance, "default_guidance_scale"); gErr != nil {
			return "", gErr
		}
		val, pErr := strconv.ParseFloat(defGuidance, 64)
		if pErr != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0.0 || val > 30.0 {
			return "", fmt.Errorf("default_guidance_scale 须为 0..30 合法浮点值，实际: %q", p.DefaultGuidanceScale)
		}
	}
	lines := []string{
		fmt.Sprintf("export NEXUS_MM_SAGE_ATTENTION=%q", sage),
		fmt.Sprintf("export NEXUS_MM_FAST_FP8_MATMUL=%q", fastFP8),
		fmt.Sprintf("export NEXUS_MM_TORCH_COMPILE=%q", compileFlag),
		fmt.Sprintf("export NEXUS_MM_TEACACHE=%q", teaCache),
		fmt.Sprintf("export NEXUS_MM_VAE_TILING=%q", vaeTiling),
		fmt.Sprintf("export NEXUS_MM_ENCODER_OFFLOAD=%q", encOffload),
		fmt.Sprintf("export NEXUS_MM_PROMPT_UPSAMPLER=%q", upsampler),
		fmt.Sprintf("export NEXUS_MM_QUANT_TAG=%q", quantTag),
		fmt.Sprintf("export NEXUS_MM_FIXED_SIGMAS=%q", fixedSigmas),
		fmt.Sprintf("export NEXUS_MM_LORA_REPO=%q", loraRepo),
		fmt.Sprintf("export NEXUS_MM_LORA_WEIGHT=%q", loraWeight),
		fmt.Sprintf("export NEXUS_MM_AUDIO_BACKEND=%q", audioBackend),
		fmt.Sprintf("export NEXUS_MM_MAX_NUM_SEQS=%q", strconv.Itoa(p.MaxNumSeqs)),
		fmt.Sprintf("export NEXUS_MM_STREAM_CHUNKED=%q", streamChunked),
		fmt.Sprintf("export NEXUS_MM_BASE_REPO=%q", baseRepo),
		fmt.Sprintf("export NEXUS_MM_AUX_REPOS=%q", strings.Join(auxCleaned, "||")),
		fmt.Sprintf("export NEXUS_MM_DEFAULT_GUIDANCE_SCALE=%q", defGuidance),
	}
	if vaeSlicing != "" {
		lines = append(lines, fmt.Sprintf("export NEXUS_MM_VAE_SLICING=%q", vaeSlicing))
	}
	lines = append(lines, fmt.Sprintf("export NEXUS_MM_FPS_EXPLICIT=%q", boolFlag(p.FPSExplicit)))
	if p.CoResident {
		lines = append(lines, `export NEXUS_MM_CO_RESIDENT="1"`)
	}
	return strings.Join(lines, "\n"), nil
}

// allowPatternsExcludeFP16Variant 判断显式 allow_patterns 是否只允许非 fp16 全精度权重而排除了 .fp16. 变体，
// 防止 SDXL 自动 FP16 偏好与显式全精度权重白名单冲突导致两份权重都被排除。
func allowPatternsExcludeFP16Variant(allows []string) bool {
	if len(allows) == 0 {
		return false
	}
	hasWeightPat, allowsFP16 := false, false
	for _, raw := range allows {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		isWeight := strings.HasSuffix(s, ".safetensors") || strings.HasSuffix(s, ".bin") || strings.HasSuffix(s, ".ckpt") || strings.HasSuffix(s, ".gguf")
		if strings.Contains(s, ".fp16.") || strings.Contains(s, "*") && strings.HasSuffix(s, ".safetensors") && !strings.HasSuffix(s, "model.safetensors") {
			allowsFP16 = true
		}
		if s == "*" || s == "**/*" {
			allowsFP16 = true
		}
		if isWeight {
			hasWeightPat = true
		}
	}
	return hasWeightPat && !allowsFP16
}

func normalizeHFEndpoint(endpoint string) string {
	if strings.EqualFold(strings.TrimRight(endpoint, "/"), "https://huggingface.co") {
		return "https://huggingface.co"
	}
	return endpoint
}

// TokenForEndpoint 防止为非官方镜像渲染凭据，即使最终启动脚本不执行也不泄露。
func TokenForEndpoint(endpoint, token string) string {
	if endpoint != "" && normalizeHFEndpoint(endpoint) != "https://huggingface.co" {
		return ""
	}
	return token
}

func renderCustomLauncherPreludeSanitized(safeEndpoint, safeToken string) string {
	return strings.NewReplacer("{{HF_ENDPOINT}}", normalizeHFEndpoint(safeEndpoint), "{{HF_TOKEN}}", TokenForEndpoint(safeEndpoint, safeToken)).Replace(mustReadAsset("hf_env.sh")) + "\n" + mustReadAsset("run_dir.sh") + "\n"
}

// RenderCustomLauncherPrelude 校验镜像地址与令牌安全边界后渲染自定义启动前导脚本，非法输入显式返回错误。
func RenderCustomLauncherPrelude(endpoint, token string) (string, error) {
	safeEndpoint, err := SanitizeHTTPSURL(endpoint)
	if err != nil {
		return "", err
	}
	safeToken, err := SanitizeShellValue(token, "hf_token")
	if err != nil {
		return "", err
	}
	return renderCustomLauncherPreludeSanitized(safeEndpoint, safeToken), nil
}

// CustomLauncherPrelude 复用内置引擎的运行目录与模型仓库初始化逻辑，并内置地址与令牌输入消毒。
// 任意非法地址或含壳层注入元字符的令牌均被安全清空（非法地址同步清空令牌防泄露），绝不拼入脚本文本。
func CustomLauncherPrelude(endpoint, token string) string {
	safeEndpoint, epErr := SanitizeHTTPSURL(endpoint)
	safeToken, tokErr := SanitizeShellValue(token, "hf_token")
	if epErr != nil {
		safeEndpoint = ""
		safeToken = ""
	}
	if tokErr != nil {
		safeToken = ""
	}
	return renderCustomLauncherPreludeSanitized(safeEndpoint, safeToken)
}
