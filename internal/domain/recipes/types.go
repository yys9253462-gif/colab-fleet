// 包 recipes 实现模型配方广场、六档显存防爆矩阵、四大引擎部署适配器与在线模型全生命周期管理。
package recipes

import (
	"context"
	"errors"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

// 领域错误哨兵，供路由层映射精准 HTTP 状态码与中文提示。
var (
	ErrNotFound         = errors.New("目标配方或部署记录不存在")
	ErrBuiltinProtected = errors.New("官方内置配方受保护，请先克隆为自定义副本后再编辑或删除")
	ErrConflict         = errors.New("资源存在冲突或仍被活跃部署引用")
	ErrBadRequest       = errors.New("请求参数校验不通过")
	ErrVRAMBlocked      = errors.New("目标显卡显存或磁盘空间不满足安全阈值")
	ErrNoAvailableNode  = errors.New("显卡池暂无可用的在线节点")
)

// RemoteExecutor 抽象对远端云卡或自有 SSH 节点的命令执行能力，解耦具体隧道传输实现。
type RemoteExecutor interface {
	ExecNodeCommand(ctx context.Context, nodeID, command string, timeout time.Duration) (stdout, stderr string, exitCode int, err error)
}

// VRAMMatrixRequest 定义六档显卡显存与 195GB 磁盘防爆核算输入参数（全字段可选并由服务层按 recipe_id 或默认值兜底）。
type VRAMMatrixRequest struct {
	ModelID                 string  `json:"model_id,omitempty" doc:"本次部署实际使用的模型仓库"`
	IncludeNodeCapacity     bool    `json:"include_node_capacity,omitempty" doc:"附带当前模式在线节点容量"`
	ReconfigureDeploymentID string  `json:"reconfigure_deployment_id,omitempty" doc:"原地重配的部署编号，用于核算可回收显存"`
	RecipeID                string  `json:"recipe_id,omitempty" doc:"可选模型配方编号，传入时自动回填对应参数量、量化精度与磁盘需求"`
	ModelParamsB            float64 `json:"model_params_b,omitempty" doc:"模型参数量（单位：十亿；未传时按配方回填或默认 14）"`
	Quantization            string  `json:"quantization,omitempty" doc:"量化精度（fp16/bf16/fp8/int8/int4/gguf_q4；未传时按配方回填或默认 int8）"`
	ContextLength           int     `json:"context_length,omitempty" doc:"最大上下文长度（未传时按配方回填或默认 8192）"`
	BatchSize               int     `json:"batch_size,omitempty" default:"1" doc:"并发批次大小"`
	ExtraOverheadGB         float64 `json:"extra_overhead_gb" required:"false" doc:"额外运行时显存开销（GB）"`
	EstimatedDiskGB         float64 `json:"estimated_disk_gb,omitempty" doc:"预计模型权重磁盘占用 GB（未传时按配方回填或默认 35）"`
	GPULayers               *int    `json:"gpu_layers,omitempty" doc:"可选 llama-server 显卡卸载层数（-ngl）"`
	Resolution              string  `json:"resolution,omitempty" doc:"可选生图或视频分辨率（如 1024x1024）"`
	Frames                  int     `json:"frames,omitempty" doc:"可选视频生成帧数"`
	MaxNumSeqs              int     `json:"max_num_seqs,omitempty" doc:"可选最大并发流式路数（用于 SGLang Omni 等并发音频模型动态显存重算）"`
	QuantTag                string  `json:"quant_tag,omitempty" doc:"可选量化与加速路线标签（用于视频/图像/音频量化路线显存与磁盘动态联动）"`
	GPUMemoryUtilization    float64 `json:"gpu_memory_utilization,omitempty" doc:"可选 vLLM 显存预留池占比（0.05~0.99）"`
	KVCacheDtype            string  `json:"kv_cache_dtype,omitempty" doc:"可选 vLLM 键值缓存精度（auto/fp8/nvfp4）"`
	UncensoredLoRA          string  `json:"uncensored_lora,omitempty" doc:"可选 LLM 无审查 LoRA 开关（on/off，开启时显存账计入对应同底座 LoRA 占用）"`
	VisionMode              string  `json:"vision_mode,omitempty" doc:"可选多模态视觉看图开关（vLLM 支持 off/on，Basalt 支持 off/dynamic 且兼容 on）"`
	LowRAMMode              string  `json:"low_ram_mode,omitempty" doc:"可选 Strata 低内存专家映射模式（auto/on/off）"`
	BasaltVariant           string  `json:"basalt_variant,omitempty" doc:"可选 Basalt 权重档位（NVFP4/MXFP8）"`
	StrataVariant           string  `json:"strata_variant,omitempty" doc:"可选 Strata 权重量化档位（如 UD-Q6_K/UD-Q8_K_XL）"`
	BasaltDrafter           string  `json:"basalt_drafter,omitempty" doc:"可选 Basalt 内置投机解码器（dflash2/dmtp/mtp/off）"`
	BasaltPLEIO             string  `json:"basalt_ple_io,omitempty" doc:"可选 Basalt PLE 词表读取模式（ram/direct）"`
	KVCacheType             string  `json:"kv_cache_type,omitempty" doc:"可选 KV 缓存量化精度（如 int8/fp16/nvfp4/q8_0_q4_0）"`
	ParallelSlots           string  `json:"parallel_slots,omitempty" doc:"可选并发推理路数（如 1/2/4/8）"`
	SpecMode                string  `json:"spec_mode,omitempty" doc:"可选投机解码模式（auto/on/off/mtp/dflash/dmtp5/dflash2/dfly2.1/dspark）"`
	MMProj                  string  `json:"mmproj,omitempty" doc:"可选 GGUF 视觉多模态投影开关（on/off/auto）"`
}

// DiskBreakdown 描述多组件推理引擎（如 Strata）的磁盘空间分项明细（单位 GB）。
type DiskBreakdown struct {
	WeightsGB   float64 `json:"weights_gb"`
	TableGB     float64 `json:"table_gb"`
	CompanionGB float64 `json:"companion_gb"`
	EngineGB    float64 `json:"engine_gb"`
}

// VRAMBreakdown 描述显存需求的分项明细。
type VRAMBreakdown struct {
	WeightsGB         float64 `json:"weights_gb"`
	KVCacheGB         float64 `json:"kv_cache_gb"`
	RuntimeOverheadGB float64 `json:"runtime_overhead_gb"`
}

// GPUTierEvaluation 描述单档独立显卡的显存安全评估结果。
type GPUTierEvaluation struct {
	GPUType      string  `json:"gpu_type"`
	Label        string  `json:"label"`
	Architecture string  `json:"architecture"`
	VRAMGB       float64 `json:"vram_gb"`
	UsableVRAMGB float64 `json:"usable_vram_gb"`
	CUPerHour    float64 `json:"cu_per_hour"`
	VRAMRatio    float64 `json:"vram_ratio"`
	VRAMPercent  float64 `json:"vram_percent"`
	HeadroomGB   float64 `json:"headroom_gb"`
	TypicalRAMGB float64 `json:"typical_ram_gb,omitempty"`
	RAMPercent   float64 `json:"ram_percent,omitempty"`
	RAMBlocked   bool    `json:"ram_blocked,omitempty"`
	RAMReason    string  `json:"ram_reason,omitempty"`
	Status       string  `json:"status"` // safe | tight | blocked
	Reason       string  `json:"reason"`
}

// VRAMMatrixResponse 返回六档显卡显存与磁盘防爆核算完整报告。
type VRAMMatrixResponse struct {
	NodeCapacities   []VRAMNodeCapacity  `json:"node_capacities,omitempty"`
	EstimateBasis    string              `json:"estimate_basis" doc:"预估依据：architecture 模型结构、recipe_baseline 配方基线、generic 通用估算"`
	Input            VRAMMatrixRequest   `json:"input"`
	RequiredVRAMGB   float64             `json:"required_vram_gb"`
	Breakdown        VRAMBreakdown       `json:"breakdown"`
	RequiredRAMGB    float64             `json:"required_ram_gb,omitempty"`
	LowRAMMinGB      float64             `json:"low_ram_min_gb,omitempty"`
	RAMModeUsed      string              `json:"ram_mode_used,omitempty"`
	DiskBreakdown    *DiskBreakdown      `json:"disk_breakdown,omitempty"`
	DiskLimitGB      float64             `json:"disk_limit_gb"`
	EstimatedDiskGB  float64             `json:"estimated_disk_gb"`
	DiskExceeded     bool                `json:"disk_exceeded"`
	RecommendedGPU   *string             `json:"recommended_gpu"`
	SafeAlternatives []string            `json:"safe_alternatives"`
	Advice           string              `json:"advice"`
	Tiers            []GPUTierEvaluation `json:"tiers"`
}

// RecipeOut 表示对外返回的模型配方完整详情。
type RecipeOut struct {
	DefaultVRAMGB   float64          `json:"default_vram_gb,omitempty" doc:"按配方默认参数估算的显存，单位 GiB"`
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Category        string           `json:"category"`
	Description     string           `json:"description"`
	Builtin         bool             `json:"builtin"`
	DefaultGPU      string           `json:"default_gpu"`
	EstimatedVRAMGB float64          `json:"estimated_vram_gb"`
	EstimatedDiskGB float64          `json:"estimated_disk_gb"`
	ModelRepo       string           `json:"model_repo"`
	LicenseName     string           `json:"license_name"`
	ParamsB         float64          `json:"params_b"`
	DefaultQuant    string           `json:"default_quant"`
	ReleaseLabel    string           `json:"release_label"`
	SourceURL       string           `json:"source_url"`
	RequiresHFToken bool             `json:"requires_hf_token,omitempty" doc:"该模型仓库是否为 HuggingFace 门禁模型，部署前需配置访问令牌并在官网同意协议"`
	EstimatedRAMGB  float64          `json:"estimated_ram_gb,omitempty" doc:"常规模式预计所需主机系统内存，单位 GiB"`
	MinRAMGB        float64          `json:"min_ram_gb,omitempty" doc:"支持低内存映射模式时的最低主机系统内存门槛，单位 GiB"`
	SupportsLowRAM  bool             `json:"supports_low_ram,omitempty" doc:"是否支持自动或手动切换低内存专家映射模式"`
	ExclusiveGPU    bool             `json:"exclusive_gpu,omitempty" doc:"是否为整卡独占引擎（禁止与同卡其他模型混部）"`
	WorkflowJSON    map[string]any          `json:"workflow_json"`
	ExtractedParams []map[string]any        `json:"extracted_params"`
	Guide           *catalog.SelectionGuide `json:"guide,omitempty" doc:"官方内置模型的结构化选型导购信息（自定义与克隆配方省略）"`
	CreatedAt       string                  `json:"created_at"`
	UpdatedAt       string                  `json:"updated_at"`
}

// RecipeImportRequest 表示用户粘贴导入自定义模型工作流的请求体（兼容直接粘贴导出信封 JSON）。
// 顶层不设 Huma default 标签，避免请求解析阶段提前填入默认值覆盖嵌套 recipe 信封配置；默认值统一在拆包后由服务层兜底。
type RecipeImportRequest struct {
	Name            string           `json:"name,omitempty" maxLength:"100" doc:"自定义配方名称"`
	Category        string           `json:"category,omitempty" doc:"配方分类（省略时默认 custom）"`
	Description     string           `json:"description,omitempty" maxLength:"500" doc:"配方中文描述"`
	DefaultGPU      string           `json:"default_gpu,omitempty" doc:"建议默认显卡型号（省略时默认 L4）"`
	EstimatedVRAMGB float64          `json:"estimated_vram_gb,omitempty" doc:"预计显存占用（GB，省略时默认 14）"`
	EstimatedDiskGB float64          `json:"estimated_disk_gb,omitempty" doc:"预计磁盘占用（GB，省略时默认 28）"`
	ModelRepo       string           `json:"model_repo,omitempty" maxLength:"200" doc:"开源模型仓库标识"`
	LicenseName     string           `json:"license_name,omitempty" maxLength:"80" doc:"开源许可证"`
	ParamsB         float64          `json:"params_b,omitempty" doc:"模型参数量（十亿）"`
	DefaultQuant    string           `json:"default_quant,omitempty" maxLength:"64" doc:"默认精度（省略时默认 bf16）"`
	ReleaseLabel    string           `json:"release_label,omitempty" maxLength:"80" doc:"版本或来源标签"`
	SourceURL       string           `json:"source_url,omitempty" maxLength:"300" doc:"来源地址"`
	WorkflowJSON    map[string]any   `json:"workflow_json,omitempty" doc:"可执行工作流配置对象"`
	ExtractedParams []map[string]any `json:"extracted_params,omitempty" doc:"导出信封附带的可调参数声明（自动重抽取）"`
	SchemaVersion   string           `json:"schema_version,omitempty" doc:"导出信封版本号（自动兼容忽略）"`
	ExportedAt      string           `json:"exported_at,omitempty" doc:"导出时间戳（自动兼容忽略）"`
	Redacted        *bool            `json:"redacted,omitempty" doc:"导出脱敏标记（自动兼容忽略）"`
	SourceRecipeID  string           `json:"source_recipe_id,omitempty" doc:"导出源配方编号（自动兼容忽略）"`
	Builtin         *bool            `json:"builtin,omitempty" doc:"内置标记（导入恒定落盘为自定义配方）"`
	Recipe          map[string]any   `json:"recipe,omitempty" doc:"可选嵌套信封配方对象（自动拆包）"`
}

// HubModelItem 表示开源社区检索返回的单个候选模型摘要。
type HubModelItem struct {
	RepoID       string   `json:"repo_id" doc:"模型仓库唯一标识（作者/仓库名）"`
	Author       string   `json:"author" doc:"开源作者或组织名"`
	ModelName    string   `json:"model_name" doc:"模型简称"`
	Category     string   `json:"category" doc:"自动归类模态分类"`
	Downloads    int64    `json:"downloads" doc:"近 30 天下载量"`
	Likes        int64    `json:"likes" doc:"社区点赞收藏数"`
	PipelineTag  string   `json:"pipeline_tag" doc:"社区任务管线标签"`
	LicenseName  string   `json:"license_name" doc:"开源许可证"`
	ParamsBGuess float64  `json:"params_b_guess" doc:"按名称推测参数量（十亿，0 表示未知）"`
	Tags         []string `json:"tags" doc:"模型标签列表"`
	LastModified string   `json:"last_modified" doc:"最近更新时间"`
	SourceURL    string   `json:"source_url" doc:"模型主页地址"`
	IsGGUF       bool     `json:"is_gguf" doc:"是否为 GGUF 量化仓库"`
}

// HubSearchResponse 表示社区联网模型检索的汇总响应。
type HubSearchResponse struct {
	Items        []HubModelItem `json:"items" doc:"检索命中的开源模型列表"`
	Total        int            `json:"total" doc:"命中总数"`
	SourceMirror string         `json:"source_mirror" doc:"实际检索源地址"`
	Diagnostic   string         `json:"diagnostic" doc:"中文检索状态说明"`
}

// HubImportRequest 表示从开源社区一键导入模型配方的请求体。
type HubImportRequest struct {
	RepoID       string `json:"repo_id" minLength:"3" maxLength:"200" doc:"开源模型仓库标识（如 Qwen/Qwen3-14B）"`
	Category     string `json:"category,omitempty" doc:"可选指定分类（llm/uncensored/image/video/audio）"`
	Quantization string `json:"quantization,omitempty" doc:"可选默认量化档位（bf16/fp8/bitsandbytes/Q4_K_M 等）"`
	Name         string `json:"name,omitempty" maxLength:"100" doc:"可选自定义显示名称"`
	Mirror       bool   `json:"mirror,omitempty" doc:"是否启用国内镜像源地址检索与拉取"`
}

// RecipePatchRequest 表示自定义配方的安全局部编辑请求体。
type RecipePatchRequest struct {
	Name            *string        `json:"name,omitempty"`
	Description     *string        `json:"description,omitempty"`
	Category        *string        `json:"category,omitempty"`
	DefaultGPU      *string        `json:"default_gpu,omitempty"`
	RecommendedGPU  *string        `json:"recommended_gpu,omitempty"`
	EstimatedVRAMGB *float64       `json:"estimated_vram_gb,omitempty"`
	EstimatedDiskGB *float64       `json:"estimated_disk_gb,omitempty"`
	ModelRepo       *string        `json:"model_repo,omitempty"`
	LicenseName     *string        `json:"license_name,omitempty"`
	ParamsB         *float64       `json:"params_b,omitempty"`
	DefaultQuant    *string        `json:"default_quant,omitempty"`
	ReleaseLabel    *string        `json:"release_label,omitempty"`
	SourceURL       *string        `json:"source_url,omitempty"`
	StartCommand    *string        `json:"start_command,omitempty"`
	ServicePort     *int           `json:"service_port,omitempty"`
	DefaultPort     *int           `json:"default_port,omitempty"`
	WorkflowJSON    map[string]any `json:"workflow_json,omitempty" doc:"可选自定义配方完整工作流 JSON 对象（官方内置配方严禁修改）"`
}

// RecipeCloneRequest 表示克隆配方时的可选自定义命名参数（完全兼容空请求体调用）。
type RecipeCloneRequest struct {
	Name string `json:"name,omitempty" maxLength:"100" doc:"可选自定义副本名称（留空则自动拼接「（自定义副本）」）"`
}

// RecipeExportResponse 表示脱敏可分享的配方标准导出模板。
type RecipeExportResponse struct {
	SchemaVersion   string           `json:"schema_version"`
	ExportedAt      string           `json:"exported_at"`
	Redacted        bool             `json:"redacted"`
	SourceRecipeID  string           `json:"source_recipe_id"`
	Builtin         bool             `json:"builtin"`
	Name            string           `json:"name"`
	Category        string           `json:"category"`
	Description     string           `json:"description"`
	DefaultGPU      string           `json:"default_gpu"`
	EstimatedVRAMGB float64          `json:"estimated_vram_gb"`
	EstimatedDiskGB float64          `json:"estimated_disk_gb"`
	ModelRepo       string           `json:"model_repo"`
	LicenseName     string           `json:"license_name"`
	ParamsB         float64          `json:"params_b"`
	DefaultQuant    string           `json:"default_quant"`
	ReleaseLabel    string           `json:"release_label"`
	SourceURL       string           `json:"source_url"`
	RequiresHFToken bool             `json:"requires_hf_token,omitempty" doc:"该模型仓库是否为 HuggingFace 门禁模型，部署前需配置访问令牌并在官网同意协议"`
	EstimatedRAMGB  float64          `json:"estimated_ram_gb,omitempty" doc:"常规模式预计所需主机系统内存，单位 GiB"`
	MinRAMGB        float64          `json:"min_ram_gb,omitempty" doc:"支持低内存映射模式时的最低主机系统内存门槛，单位 GiB"`
	SupportsLowRAM  bool             `json:"supports_low_ram,omitempty" doc:"是否支持自动或手动切换低内存专家映射模式"`
	ExclusiveGPU    bool             `json:"exclusive_gpu,omitempty" doc:"是否为整卡独占引擎（禁止与同卡其他模型混部）"`
	WorkflowJSON    map[string]any   `json:"workflow_json"`
	ExtractedParams []map[string]any `json:"extracted_params"`
}

// RecipeCloneResponse 表示无损克隆配方的操作回执。
type RecipeCloneResponse struct {
	OK             bool      `json:"ok"`
	SourceRecipeID string    `json:"source_recipe_id"`
	Recipe         RecipeOut `json:"recipe"`
	Message        string    `json:"message"`
}

// RecipeDeleteResponse 表示安全删除自定义配方的操作回执。
type RecipeDeleteResponse struct {
	OK         bool   `json:"ok"`
	RecipeID   string `json:"recipe_id"`
	RecipeName string `json:"recipe_name"`
	Message    string `json:"message"`
}

// RuntimeTuningConfig 表示全四大模态通用运行期免重启热调参数配置。
type RuntimeTuningConfig struct {
	Preset          *string  `json:"preset,omitempty"`
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"top_p,omitempty"`
	TopK            *int     `json:"top_k,omitempty"`
	PresencePenalty *float64 `json:"presence_penalty,omitempty"`
	MaxTokens       *int     `json:"max_tokens,omitempty"`
	ThinkingMode    string   `json:"thinking_mode,omitempty"`
	ReasoningEffort *string  `json:"reasoning_effort,omitempty"`
	ReasoningBudget *int     `json:"reasoning_budget,omitempty"`
	OverrideClient  bool     `json:"override_client,omitempty"`
	// 跨模态通用参数
	Steps         *int     `json:"steps,omitempty"`
	GuidanceScale *float64 `json:"guidance_scale,omitempty"`
	Seed          *int     `json:"seed,omitempty"`
	Resolution    *string  `json:"resolution,omitempty"`
	// 视频专属参数
	Frames *int `json:"frames,omitempty"`
	FPS    *int `json:"fps,omitempty"`
	// 图像专属参数
	N              *int    `json:"n,omitempty"`
	NegativePrompt *string `json:"negative_prompt,omitempty"`
	EnhancePrompt  *bool   `json:"enhance_prompt,omitempty"`
	// 音频/音乐专属参数（voice 与 instructions 均支持最长 512 字符描述）
	Voice          *string  `json:"voice,omitempty"`
	Instructions   *string  `json:"instructions,omitempty"`
	Speed          *float64 `json:"speed,omitempty"`
	ResponseFormat *string  `json:"response_format,omitempty"`
}

// GatewayAccessInfo 描述模型部署完成后的统一网关接入三件套与客户端示例。
type GatewayAccessInfo struct {
	KeyVersion           string           `json:"key_version,omitempty" doc:"敏感操作确认时使用的密钥版本标识"`
	KeyUnavailableReason string           `json:"key_unavailable_reason,omitempty" doc:"当前密钥不可用的原因"`
	BaseURL              string           `json:"base_url"`
	EndpointURL          string           `json:"endpoint_url"`
	Protocol             string           `json:"protocol"`
	ModelName            string           `json:"model_name"`
	APIKey               *string          `json:"api_key,omitempty"`
	APIKeyPrefix         string           `json:"api_key_prefix"`
	APIKeyID             *string          `json:"api_key_id,omitempty"`
	CurlExample          string           `json:"curl_example"`
	PythonExample        string           `json:"python_example"`
	ClientPresets        []map[string]any `json:"client_presets"`
	KeyNotice            string           `json:"key_notice"`
}

// RecipeDeployRequest 表示模型配方一键部署请求体。
type RecipeDeployRequest struct {
	ExpectedBinding   string         `json:"expected_binding,omitempty" enum:"independent,fixed" doc:"部署确认时的固定状态，变化后需重新确认"`
	FixedModelKey     bool           `json:"fixed_model_key,omitempty" doc:"启用同一模式下该模型的固定密钥，未指定时沿用现有设置"`
	RecipeID          string         `json:"recipe_id" minLength:"1" doc:"目标模型配方编号"`
	NodeID            *string        `json:"node_id,omitempty" doc:"指定目标显卡节点编号（留空则优先自动选择空闲够用显卡）"`
	Params            map[string]any `json:"params,omitempty" doc:"部署可调参数覆盖映射"`
	ForceOverride     bool           `json:"force_override,omitempty" doc:"是否强制忽略显存与磁盘安全防爆拦截"`
	ReplaceExisting   bool           `json:"replace_existing,omitempty" doc:"是否自动替换目标节点上已运行的旧活跃部署并释放显存与旧专属密钥"`
	ConfirmLockedNode bool           `json:"confirm_locked_node,omitempty" doc:"是否已明确确认覆盖目标节点的独占认领锁"`
	HFToken           string         `json:"hf_token,omitempty" maxLength:"512" doc:"可选 HuggingFace 门禁访问令牌（仅用于本次渲染启动脚本，不落入部署参数或日志明文）"`
	SaveHFToken       bool           `json:"save_hf_token,omitempty" doc:"是否将本次填写的 HuggingFace 令牌加密保存至系统设置以便后续复用"`
	BasaltVariant     string         `json:"basalt_variant,omitempty" doc:"可选 Basalt 权重档位（NVFP4/MXFP8，兼容顶层或 params 传入）"`
	BasaltDrafter     string         `json:"basalt_drafter,omitempty" doc:"可选 Basalt 内置投机解码器（dflash2/dmtp/mtp/off，兼容顶层或 params 传入）"`
	BasaltPLEIO       string         `json:"basalt_ple_io,omitempty" doc:"可选 Basalt PLE 词表读取模式（ram/direct，兼容顶层或 params 传入）"`
}

// RecipeDeploymentOut 表示单个已部署模型的完整运行态与接入信息。
type RecipeDeploymentOut struct {
	FixedModelKey         bool                `json:"fixed_model_key" doc:"当前部署使用跨节点固定的模型密钥"`
	ID                    string              `json:"id"`
	RecipeID              string              `json:"recipe_id"`
	RecipeName            string              `json:"recipe_name"`
	NodeID                string              `json:"node_id"`
	NodeName              string              `json:"node_name"`
	Status                string              `json:"status"`
	Params                map[string]any      `json:"params"`
	AccessURL             *string             `json:"access_url,omitempty"`
	Logs                  []string            `json:"logs"`
	ModelName             string              `json:"model_name"`
	GatewayAccess         *GatewayAccessInfo  `json:"gateway_access,omitempty"`
	RuntimeTuning         RuntimeTuningConfig `json:"runtime_tuning"`
	EngineType            string              `json:"engine_type"`
	SupportsTuning        bool                `json:"supports_tuning"`
	TuningProtocol        string              `json:"tuning_protocol"`
	AvailableQuantOptions []string            `json:"available_quant_options"`
	QuantParamKey         *string             `json:"quant_param_key,omitempty"`
	ContextParamKey       *string             `json:"context_param_key,omitempty"`
	Mode                  string              `json:"mode"`
	CreatedAt             string              `json:"created_at"`
	ReadyAt               string              `json:"ready_at,omitempty"`
	ElapsedSeconds        int                 `json:"elapsed_seconds"`
}

// DeploymentListQuery 描述模型部署列表分页、模式与状态筛选查询条件。
type DeploymentListQuery struct {
	Limit    int
	Offset   int
	Status   string
	AllModes bool
}

// DeploymentListResponse 表示包含库内全量状态分组统计的模型部署分页响应（100% 向下兼容原有 items/total 字段）。
type DeploymentListResponse struct {
	Items         []RecipeDeploymentOut `json:"items"`
	Total         int                   `json:"total"`
	RunningCount  int                   `json:"running_count"`
	FailedCount   int                   `json:"failed_count"`
	StoppedCount  int                   `json:"stopped_count"`
	FilteredTotal int                   `json:"filtered_total"`
	Limit         int                   `json:"limit"`
	Offset        int                   `json:"offset"`
}

// DeploymentReconfigureRequest 表示原地调整精度/上下文/热调参数并保留原密钥的请求体。
type DeploymentReconfigureRequest struct {
	Params        map[string]any       `json:"params,omitempty"`
	RuntimeTuning *RuntimeTuningConfig `json:"runtime_tuning,omitempty"`
	ForceOverride bool                 `json:"force_override,omitempty"`
	HFToken       string               `json:"hf_token,omitempty" maxLength:"512" doc:"门控模型可选 HuggingFace 访问令牌（仅用于本次远端拉取，绝不落库）"`
	BasaltVariant string               `json:"basalt_variant,omitempty" doc:"可选 Basalt 权重档位（NVFP4/MXFP8，兼容顶层或 params 传入）"`
	BasaltDrafter string               `json:"basalt_drafter,omitempty" doc:"可选 Basalt 内置投机解码器（dflash2/dmtp/mtp/off，兼容顶层或 params 传入）"`
	BasaltPLEIO   string               `json:"basalt_ple_io,omitempty" doc:"可选 Basalt PLE 词表读取模式（ram/direct，兼容顶层或 params 传入）"`
}

// DeploymentReconfigureResponse 表示原地重配结果。
type DeploymentReconfigureResponse struct {
	Deployment      RecipeDeploymentOut `json:"deployment"`
	Restarted       bool                `json:"restarted"`
	PreservedAPIKey bool                `json:"preserved_api_key"`
	Message         string              `json:"message"`
}

// DeploymentInferenceSpeed 是推理引擎实际报告的分阶段 token 速率。
type DeploymentInferenceSpeed struct {
	SampledAt                 string   `json:"sampled_at,omitempty" doc:"请求原生计时对应的完成时间，UTC"`
	Source                    string   `json:"source" doc:"采样来源与口径"`
	GenerationTokensPerSecond *float64 `json:"generation_tokens_per_second,omitempty" doc:"生成速度（token/s）"`
	PromptTokensPerSecond     *float64 `json:"prompt_tokens_per_second,omitempty" doc:"提示词处理速度（token/s）"`
}

// DeploymentStartupProgress 记录当前阶段的实测进度。缺少计量数据时不填百分比，0 表示确实处于起点。
type DeploymentStartupProgress struct {
	Phase       string   `json:"phase" doc:"当前阶段 downloading、loading 或 compiling"`
	Percent     *float64 `json:"percent,omitempty" minimum:"0" maximum:"100" doc:"当前阶段的百分比，未上报时省略"`
	Completed   *int64   `json:"completed,omitempty" doc:"已完成数，与 total 使用相同单位"`
	Total       int64    `json:"total,omitempty" doc:"该阶段已知总量"`
	Unit        string   `json:"unit,omitempty" doc:"计量单位 bytes、files、shards、steps 或 graphs"`
	SpeedText   string   `json:"speed_text,omitempty" doc:"当前下载速度，含单位"`
	SummaryText string   `json:"summary_text,omitempty" doc:"下载器直接报告的已下载量和总量"`
}

// DeploymentLiveStatusResponse 表示单个部署的实时启动阶段、脱敏日志与单卡遥测状态。
type DeploymentLiveStatusResponse struct {
	StartupProgress *DeploymentStartupProgress `json:"startup_progress" required:"false" doc:"当前阶段启动进度。无可用进度时返回 null，避免旧日志被误作当前状态"`
	InferenceSpeed  *DeploymentInferenceSpeed  `json:"inference_speed,omitempty" doc:"引擎已报告的速度，缺失的阶段没有可用样本"`
	DeploymentID    string                     `json:"deployment_id"`
	NodeID          string                     `json:"node_id"`
	ModelName       string                     `json:"model_name"`
	Mode            string                     `json:"mode"`
	Stage           string                     `json:"stage"` // ready | compiling | loading | downloading | starting | failed | stopped | unknown
	StageLabel      string                     `json:"stage_label"`
	Ready           bool                       `json:"ready"`
	ProcessAlive    bool                       `json:"process_alive"`
	Port            int                        `json:"port"`
	LatencyMS       int                        `json:"latency_ms"`
	RecentLogs      []string                   `json:"recent_logs"`
	Hint            string                     `json:"hint"`
	VRAMUsedGB      *float64                   `json:"vram_used_gb,omitempty"`
	VRAMTotalGB     *float64                   `json:"vram_total_gb,omitempty"`
	VRAMPercent     *float64                   `json:"vram_percent,omitempty"`
	GPUUtilPercent  *float64                   `json:"gpu_util_percent,omitempty"`
	GPUTemperatureC *float64                   `json:"gpu_temperature_c,omitempty"`
	ReadyAt         string                     `json:"ready_at,omitempty"`
	ElapsedSeconds  int                        `json:"elapsed_seconds"`
	CheckedAt       string                     `json:"checked_at"`
}

// DeploymentHealthResponse 表示单部署只读存活探测结果。
type DeploymentHealthResponse struct {
	DeploymentID string `json:"deployment_id"`
	NodeID       string `json:"node_id"`
	ModelName    string `json:"model_name"`
	Mode         string `json:"mode"`
	Healthy      bool   `json:"healthy"`
	Status       string `json:"status"` // healthy | stopped | failed | node_offline | no_endpoint | unreachable
	HTTPStatus   *int   `json:"http_status,omitempty"`
	LatencyMS    int    `json:"latency_ms"`
	Diagnostic   string `json:"diagnostic"`
	CheckedAt    string `json:"checked_at"`
}

// DeploymentStopResponse 表示单部署幂等下线结果。
type DeploymentStopResponse struct {
	OK                  bool   `json:"ok"`
	DeploymentID        string `json:"deployment_id"`
	RecipeName          string `json:"recipe_name"`
	ModelName           string `json:"model_name"`
	PreviousStatus      string `json:"previous_status"`
	CurrentStatus       string `json:"current_status"`
	DisabledRoutesCount int    `json:"disabled_routes_count"`
	AlreadyStopped      bool   `json:"already_stopped"`
	Message             string `json:"message"`
}

// DeploymentsPruneResponse 表示超期历史停用/失败部署记录的清理结果。
type DeploymentsPruneResponse struct {
	OK                   bool   `json:"ok"`
	Mode                 string `json:"mode"`
	OlderThanDays        int    `json:"older_than_days"`
	DeletedCount         int    `json:"deleted_count"`
	ProtectedActiveCount int    `json:"protected_active_count"`
	RemainingCount       int    `json:"remaining_count"`
	Message              string `json:"message"`
}
