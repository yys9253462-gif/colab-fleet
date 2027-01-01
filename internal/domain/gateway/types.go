// 包 gateway 实现星穹算力台二代统一多协议大模型网关、密钥治理、路由熔断与零缓冲转发数据面。
package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	// DefaultTimeoutSeconds 网关默认上游超时秒数（300 秒适配深度思考长推理）。
	DefaultTimeoutSeconds = 300
	// MaxTimeoutSeconds 网关全局配置允许的最大上游超时秒数（3600 秒适配超长高帧率视频任务）。
	MaxTimeoutSeconds = 3600
	// MinImageTimeoutSeconds 图像生成模态强制保底超时秒数（600 秒，防 MiniMax-H3-Image 等 65B 超大旗舰首图冷推 300s 撞超时）。
	MinImageTimeoutSeconds = 600
	// MinVideoTimeoutSeconds 视频生成模态强制保底超时秒数（600 秒，防 MiniMax-H3 等长视频冷推 300.05s 被误杀）。
	MinVideoTimeoutSeconds = 600
	// MaxAudioVoiceChars 语音与音乐合成音色/曲风描述最大允许字符数。
	MaxAudioVoiceChars = 512
	// MaxRequestModelBytes 全部 /v1/* 请求中 model 字段最大允许字节数，防超大模型名灌爆审计队列与数据库。
	MaxRequestModelBytes = 256
	// DefaultRoutingStrategy 默认智能路由策略（缓存亲和 + 忙时自动溢出）。
	DefaultRoutingStrategy = "cache_aware"
	// PlaygroundArtifactTrimBytes 试验场列表默认裁剪内联 data: URI 的字节阈值（4096 字节）。
	PlaygroundArtifactTrimBytes = 4096
)

// 合法的网关接口密钥作用域白名单（mcp 为完整控制面权限，mcp_read 为仅 6 项只读控制面工具权限）。
var validKeyScopes = map[string]bool{
	"chat":       true,
	"messages":   true,
	"images":     true,
	"videos":     true,
	"audio":      true,
	"embeddings": true,
	"mcp":        true,
	"mcp_read":   true,
}

// 网关标准领域错误集合。
var (
	ErrKeyNotFound             = errors.New("网关密钥不存在")
	ErrKeyBindingChanged       = errors.New("密钥、固定状态或活跃部署已变化，请刷新列表后重新确认操作")
	ErrKeyUnauthorized         = errors.New("网关接口密钥无效或已禁用")
	ErrKeyVerifyUnavailable    = errors.New("网关鉴权存储暂不可用，请稍后重试")
	ErrKeyExpired              = errors.New("当前网关接口密钥已过期，请续期或轮换密钥")
	ErrKeyScopeDenied          = errors.New("当前网关密钥缺少访问该协议所需的作用域权限")
	ErrModelNotAllowed         = errors.New("当前网关密钥未授权访问该模型")
	ErrRateLimited             = errors.New("当前网关密钥请求频率超过每分钟限流上限，请稍后重试")
	ErrInvalidConfig           = errors.New("网关配置参数不合法")
	ErrInvalidRequest          = errors.New("请求参数格式不合法")
	ErrModelNotFound           = errors.New("未找到与该模型匹配的在线部署，请确认模型已启动")
	ErrModelAmbiguous          = errors.New("短名匹配到多个不同组织的在线部署，请使用带组织前缀的完整模型名")
	ErrModelModalityMismatch   = errors.New("目标模型与当前请求接口协议不匹配，已拦截跨模态误路由")
	ErrNoHealthyNodes          = errors.New("当前没有健康可用的推理节点，请检查节点在线状态或熔断冷却")
	ErrDeploymentNotFound      = errors.New("指定的部署实例不存在或已下线，请重新选择实例")
	ErrDeploymentModelMismatch = errors.New("指定的部署实例与请求的模型不匹配，禁止跨模型路由")
	ErrDeploymentUnavailable   = errors.New("指定的部署实例当前不可用或处于熔断冷却中，请稍后重试或重新选择实例")
	ErrPlaygroundNotFound      = errors.New("试验场任务记录不存在")
	ErrResponseTooLarge        = errors.New("上游响应体积超出网关安全上限，已中止接收以防截断损坏")
	ErrPayloadTooLarge         = errors.New("请求体体积超出单次推理安全上限")
	ErrUpstreamRedirectBlocked = errors.New("出于防内网探测安全策略，网关已禁止上游 HTTP 重定向")
)

// RateLimitError 携带触发限流的真实密钥归因与 RFC 标准 Retry-After 秒数（恒 >= 1），兼容 errors.Is(err, ErrRateLimited)。
type RateLimitError struct {
	Key               GatewayKey
	RetryAfterSeconds int
}

func (e *RateLimitError) Error() string {
	return ErrRateLimited.Error()
}

func (e *RateLimitError) Unwrap() error {
	return ErrRateLimited
}

// UpstreamContextOverflowKind 标识上游上下文窗口或输出上限超限的精确语义种类。
type UpstreamContextOverflowKind string

const (
	// ContextOverflowNone 表示非上下文窗口或输出上限类错误。
	ContextOverflowNone UpstreamContextOverflowKind = ""
	// ContextOverflowInput 表示输入本身已超出模型上下文窗口上限。
	ContextOverflowInput UpstreamContextOverflowKind = "input_exceeds_context"
	// ContextOverflowInputPlusOutput 表示输入与请求输出预算之和超出模型上下文窗口上限。
	ContextOverflowInputPlusOutput UpstreamContextOverflowKind = "input_plus_output_exceeds_context"
	// ContextOverflowOutputLimitOnly 表示仅请求的输出预算超出模型单次最大输出限额，未触发输入上下文溢出。
	ContextOverflowOutputLimitOnly UpstreamContextOverflowKind = "output_limit_only"
	// ContextOverflowGeneric 表示已确认为上下文窗口溢出，但上游原文未区分纯输入或输入加输出预算。
	ContextOverflowGeneric UpstreamContextOverflowKind = "context_overflow"
)

// UpstreamContextOverflowInfo 描述从上游原始错误体中提取的结构化上下文/输出预算溢出诊断结果。
// 仅当响应体中存在可信原始正整数时填充对应数值字段，未知时恒保持 0，绝不估算或伪造。
type UpstreamContextOverflowInfo struct {
	Kind         UpstreamContextOverflowKind
	InputTokens  int
	MaxTokens    int
	ContextLimit int
	OutputLimit  int
}

// IsContextOverflow 返回是否属于真正的上下文窗口溢出（不包含纯输出上限超限）。
func (i UpstreamContextOverflowInfo) IsContextOverflow() bool {
	return i.Kind == ContextOverflowInput ||
		i.Kind == ContextOverflowInputPlusOutput ||
		i.Kind == ContextOverflowGeneric
}

// HasReliableNumbers 返回是否具备该溢出种类所需的全部可信原始数字。
func (i UpstreamContextOverflowInfo) HasReliableNumbers() bool {
	switch i.Kind {
	case ContextOverflowInput:
		return i.InputTokens > 0 && i.ContextLimit > 0
	case ContextOverflowInputPlusOutput:
		return i.InputTokens > 0 && i.MaxTokens > 0 && i.ContextLimit > 0
	case ContextOverflowOutputLimitOnly:
		return i.OutputLimit > 0
	default:
		return false
	}
}

// AnthropicRecoveryHint 在具备可信原始数字时返回克劳德协议客户端可识别的原生恢复提示前缀；
// 缺乏可信数字或属于纯输出上限超限时返回空串，绝不伪造数字或误导客户端触发上下文压缩。
func (i UpstreamContextOverflowInfo) AnthropicRecoveryHint() string {
	switch i.Kind {
	case ContextOverflowInput:
		if i.InputTokens > 0 && i.ContextLimit > 0 {
			return fmt.Sprintf("prompt is too long: %d tokens > %d maximum", i.InputTokens, i.ContextLimit)
		}
	case ContextOverflowInputPlusOutput:
		if i.InputTokens > 0 && i.MaxTokens > 0 && i.ContextLimit > 0 {
			return fmt.Sprintf("input length and `max_tokens` exceed context limit: %d + %d > %d", i.InputTokens, i.MaxTokens, i.ContextLimit)
		}
	}
	return ""
}

// UpstreamStatusError 表示上游推理服务返回了业务 HTTP 状态码（BUG-87：按状态码与引擎故障特征分级决定节点熔断、部署隔离与故障转移）。
type UpstreamStatusError struct {
	StatusCode           int
	Message              string
	ErrorType            string
	ErrorCode            string
	ShouldTripCircuit    bool
	ShouldFailover       bool
	ShouldTripDeployment bool
	ContextOverflow      UpstreamContextOverflowInfo // 结构化上下文/输出预算溢出诊断（非此类错误时为零值）
}

func (e *UpstreamStatusError) Error() string {
	return e.Message
}

// AmbiguousModelError 表示短名同时命中多个不同组织的同模态在线部署，拒绝静默混池并提示完整名称。
type AmbiguousModelError struct {
	Model      string
	Candidates []string
}

func (e *AmbiguousModelError) Error() string {
	return fmt.Sprintf(
		"模型短名「%s」同时匹配多个不同组织的在线部署（%s），请使用带组织前缀的完整模型名",
		e.Model, strings.Join(e.Candidates, "、"),
	)
}

func (e *AmbiguousModelError) Unwrap() error {
	return ErrModelAmbiguous
}

// ModalityMismatchError 携带跨模态拦截的精确提示信息，供数据面透出 404 结构化错误。
type ModalityMismatchError struct {
	Model             string
	RequestedModality string
	ActualModality    string
}

func (e *ModalityMismatchError) Error() string {
	return fmt.Sprintf(
		"模型「%s」属于「%s」模态，禁止通过「%s」接口跨模态调用",
		e.Model, modalityLabel(e.ActualModality), modalityLabel(e.RequestedModality),
	)
}

func (e *ModalityMismatchError) Unwrap() error {
	return ErrModelModalityMismatch
}

func modalityLabel(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "chat":
		return "对话推理"
	case "image":
		return "图像生成"
	case "video":
		return "视频生成"
	case "audio":
		return "语音/音频"
	case "audio-speech":
		return "音频合成"
	case "audio-transcriptions":
		return "语音转写"
	default:
		return m
	}
}

// EndpointResolver 允许外部注入隧道地址解析回调（如 Colab 原生 TunnelManager），默认直连节点端点。
type EndpointResolver func(ctx context.Context, nodeID, endpointURL, protocol string) (string, error)

// DeploymentEndpointResolver 允许外部按精确部署编号与节点解析隧道地址，防止同卡多部署端口冲突。
type DeploymentEndpointResolver func(ctx context.Context, deploymentID, nodeID, endpointURL, protocol string) (string, error)

// GatewayKey 表示管理员视角下的网关密钥信息（静态加密落盘，管理员接口按需解密回显明文；历史未加密存量密钥留空回退前缀）。
type GatewayKey struct {
	ID                           string   `json:"id" doc:"密钥唯一编号"`
	Name                         string   `json:"name" doc:"密钥备注名称"`
	KeyPrefix                    string   `json:"key_prefix" doc:"密钥展示前缀"`
	KeyVersion                   string   `json:"key_version,omitempty" doc:"当前凭据的版本标识，轮换、编辑和删除前用于核对"`
	RawKey                       string   `json:"raw_key,omitempty" doc:"管理员可查看已启用且可解密的完整密钥，已过期密钥仍不可用于鉴权"`
	Scopes                       []string `json:"scopes" doc:"授权作用域列表"`
	AllowedModels                []string `json:"allowed_models" doc:"授权模型白名单（空数组表示不限模型）"`
	FixedModel                   string   `json:"fixed_model,omitempty" doc:"固定密钥绑定的完整模型标识"`
	FixedMode                    string   `json:"fixed_mode,omitempty" doc:"固定密钥或解除固定后保留的原密钥所限定的运行模式（live 或 simulation）"`
	HasActiveDeployments         *bool    `json:"has_active_deployments,omitempty" doc:"仅固定密钥返回，表示同模式同模型或直接引用此密钥的活跃部署是否存在"`
	ReferencedByActiveDeployment bool     `json:"referenced_by_active_deployment" doc:"是否存在活跃部署（含跨运行模式）直接引用此密钥"`
	ExpiresAt                    string   `json:"expires_at" doc:"过期时间（RFC3339 UTC；空字符串表示永不过期）"`
	IsExpired                    bool     `json:"is_expired" doc:"当前是否已过期"`
	RateLimitRPM                 int      `json:"rate_limit_rpm" doc:"每分钟请求限流上限"`
	Enabled                      bool     `json:"enabled" doc:"是否处于启用状态"`
	LastUsedAt                   string   `json:"last_used_at,omitempty" doc:"最近一次调用时间"`
	CreatedAt                    string   `json:"created_at" doc:"创建时间"`
}

// GatewayKeyCreateInput 创建网关密钥的入参。
type GatewayKeyCreateInput struct {
	Name          string   `json:"name" minLength:"1" maxLength:"80" doc:"密钥名称"`
	Scopes        []string `json:"scopes,omitempty" doc:"允许访问的协议作用域（默认全开；支持 mcp 与 mcp_read）"`
	AllowedModels []string `json:"allowed_models,omitempty" doc:"可选授权模型白名单（留空或空数组表示不限模型）"`
	ExpiresAt     string   `json:"expires_at,omitempty" doc:"可选过期时间（RFC3339 格式；留空表示永不过期）"`
	RateLimitRPM  int      `json:"rate_limit_rpm,omitempty" doc:"每分钟请求上限（默认 60）"`
}

// GatewayKeyCreateResult 创建密钥成功回执（明文 raw_key 仅在签发当次展示一次）。
type GatewayKeyCreateResult struct {
	Key    GatewayKey `json:"key" doc:"密钥脱敏档案"`
	RawKey string     `json:"raw_key" doc:"一次性明文接口密钥，请妥善保存"`
}

// GatewayKeyPatchInput 局部更新网关密钥参数的入参。
type GatewayKeyPatchInput struct {
	Name          *string   `json:"name,omitempty" minLength:"1" maxLength:"80" doc:"新备注名称"`
	Scopes        []string  `json:"scopes,omitempty" doc:"新授权作用域列表"`
	AllowedModels *[]string `json:"allowed_models,omitempty" doc:"可选模型白名单（不传保持原值、传空数组清空放开、非空去重覆写）"`
	ExpiresAt     *string   `json:"expires_at,omitempty" doc:"可选过期时间（不传保持原值、传空串清空永不过期、非空需为 RFC3339）"`
	RateLimitRPM  *int      `json:"rate_limit_rpm,omitempty" doc:"新每分钟限流上限"`
	Enabled       *bool     `json:"enabled,omitempty" doc:"启停开关"`
	Unpin         bool      `json:"unpin,omitempty" doc:"无活跃部署时解除固定并保留记录，需同时传 enabled=false、expected_binding=fixed 及 expected_key_version，不能混合其他修改"`
}

// GatewayConfig 描述网关全局路由与熔断器配置。
type GatewayConfig struct {
	RoutingStrategy               string `json:"routing_strategy" doc:"智能路由策略"`
	CircuitBreakerThreshold       int    `json:"circuit_breaker_threshold" doc:"节点熔断连续故障阈值"`
	CircuitBreakerCooldownSeconds int    `json:"circuit_breaker_cooldown_seconds" doc:"熔断自动冷却恢复秒数"`
	MaxRetries                    int    `json:"max_retries" doc:"上游网络级故障最大切节点重试次数"`
	TimeoutSeconds                int    `json:"timeout_seconds" doc:"单次上游请求超时秒数（默认 300，上限 3600）"`
	VideoMinTimeoutSeconds        int    `json:"video_min_timeout_seconds,omitempty" doc:"视频生成模态生效的保底超时秒数（默认至少 600）"`
	UpdatedAt                     string `json:"updated_at" doc:"最近更新时间"`
}

// GatewayConfigPatchInput 局部更新网关配置入参。
type GatewayConfigPatchInput struct {
	RoutingStrategy               *string `json:"routing_strategy,omitempty" doc:"智能路由策略"`
	CircuitBreakerThreshold       *int    `json:"circuit_breaker_threshold,omitempty" doc:"连续故障熔断阈值"`
	CircuitBreakerCooldownSeconds *int    `json:"circuit_breaker_cooldown_seconds,omitempty" doc:"熔断冷却秒数"`
	MaxRetries                    *int    `json:"max_retries,omitempty" doc:"最大重试次数"`
	TimeoutSeconds                *int    `json:"timeout_seconds,omitempty" doc:"超时秒数（5~3600）"`
}

// RuntimeTuning 描述单个在线部署的免重启运行期调优配置（覆盖对话、图像、视频、音频四模态）。
type RuntimeTuning struct {
	ThinkingMode    string   `json:"thinking_mode,omitempty"`
	ReasoningEffort string   `json:"reasoning_effort,omitempty"`
	ReasoningBudget *int     `json:"reasoning_budget,omitempty"`
	OverrideClient  bool     `json:"override_client,omitempty"`
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"top_p,omitempty"`
	TopK            *int     `json:"top_k,omitempty"`
	PresencePenalty *float64 `json:"presence_penalty,omitempty"`
	MaxTokens       *int     `json:"max_tokens,omitempty"`
	Steps           *int     `json:"steps,omitempty"`
	GuidanceScale   *float64 `json:"guidance_scale,omitempty"`
	Seed            *int64   `json:"seed,omitempty"`
	Resolution      string   `json:"resolution,omitempty"`
	Frames          *int     `json:"frames,omitempty"`
	FPS             *int     `json:"fps,omitempty"`
	N               *int     `json:"n,omitempty"`
	NegativePrompt  string   `json:"negative_prompt,omitempty"`
	EnhancePrompt   *bool    `json:"enhance_prompt,omitempty"`
	Voice           string   `json:"voice,omitempty"`
	Speed           *float64 `json:"speed,omitempty"`
	ResponseFormat  string   `json:"response_format,omitempty"`
	Instructions    string   `json:"instructions,omitempty"`
}

// RouteTarget 描述一个已匹配的可路由上游节点及部署信息。
type RouteTarget struct {
	DeploymentID      string
	NodeID            string
	NodeName          string
	GPUType           string
	ModelName         string
	GatewayProtocol   string
	Modality          string
	builtinAudio      bool // 是否命中已知内置音频模型家族并启用「我的音色」与参数护栏
	builtinSpeechOnly bool // 历史旧协议 openai-audio 登记的内置合成配方子模态隔离标记
	EndpointURL       string
	CUPerHour         float64
	AccountBalance    float64
	AvgLatencyMS      float64
	EngineType        string  // 推断或声明的上游推理引擎（如 llama-server / vllm / sglang-omni）
	RecipeID          string  // 配方唯一编号（如 model-wan22-ti2v-5b / model-wan22-t2v-a14b-l4-4step），用于同仓多配方能力消歧
	PipelineKind      string  // 配方或部署声明的管线标识（如 comfy_wan22_5b / voxcpm2_sglang_omni / zonos3_mini）
	AudioBackend      string  // 音频部署声明的后端类型（如 sglang-omni / faster-whisper / native）
	MaxNumSeqs        int     // 部署配置的最大并发请求路数（0 表示未声明走默认护栏）
	ParallelSlots     int     // 部署并行槽位数（0 表示未声明走默认策略，1 表示单槽严格串行）
	GenerationTPS     float64 // 近期实测解码速率（词元/秒，来自 gateway_requests.timings_generation_tps）
	Tuning            *RuntimeTuning
	CreatedAtUnix     int64 // 部署落库创建时间戳（Unix 秒，0 表示缺失或不可解析）
}

// GatewayRequestLog 表示单条网关请求计量流水。
type GatewayRequestLog struct {
	timings          nativeTimings
	sanitized        bool
	ID               string `json:"id" doc:"请求流水编号"`
	Protocol         string `json:"protocol" doc:"请求协议"`
	Model            string `json:"model" doc:"目标模型标识"`
	NodeID           string `json:"node_id,omitempty" doc:"承接节点编号"`
	KeyID            string `json:"key_id,omitempty" doc:"调用密钥编号"`
	RoutingStrategy  string `json:"routing_strategy" doc:"本次采用的路由策略"`
	StatusCode       int    `json:"status_code" doc:"响应状态码"`
	PromptTokens     int    `json:"prompt_tokens" doc:"输入词元数"`
	CompletionTokens int    `json:"completion_tokens" doc:"输出词元数"`
	LatencyMS        int64  `json:"latency_ms" doc:"端到端耗时毫秒"`
	Mode             string `json:"mode" doc:"运行模式"`
	ErrorMessage     string `json:"error_message,omitempty" doc:"脱敏错误摘要"`
	CreatedAt        string `json:"created_at" doc:"请求时间"`
}

// GatewayUsageStats 汇总当前模式下网关的调用量、成功率、词元消耗与平均延迟。
type GatewayUsageStats struct {
	Mode                  string           `json:"mode" doc:"当前统计口径运行模式"`
	WindowHours           int              `json:"window_hours" doc:"统计窗口小时数"`
	TotalRequests         int64            `json:"total_requests" doc:"总请求次数"`
	SuccessRequests       int64            `json:"success_requests" doc:"成功请求次数"`
	ErrorRequests         int64            `json:"error_requests" doc:"失败请求次数"`
	RateLimitedRequests   int64            `json:"rate_limited_requests" doc:"触发 429 限流次数"`
	TotalPromptTokens     int64            `json:"total_prompt_tokens" doc:"累计输入词元"`
	TotalCompletionTokens int64            `json:"total_completion_tokens" doc:"累计输出词元"`
	AvgLatencyMS          float64          `json:"avg_latency_ms" doc:"平均端到端延迟毫秒"`
	ProtocolCounts        map[string]int64 `json:"protocol_counts" doc:"按协议统计调用次数"`
	OpenCircuitNodeIDs    []string         `json:"open_circuit_node_ids" doc:"当前处于熔断冷却中的节点列表"`
	DroppedRequestLogs    int64            `json:"dropped_request_logs,omitempty" doc:"异步队列满或写库异常累计丢弃的计量日志条数"`
}

// GatewayRequestQuery 表示请求流水多维筛选与分页查询参数。
type GatewayRequestQuery struct {
	Limit       int
	Offset      int
	Model       string
	Protocol    string
	StatusGroup string // 2xx / 429 / 4xx / 5xx / error
	KeyID       string
	Hours       int
}

// GatewayModelMetric 表示按模型与协议聚合的调用指标。
type GatewayModelMetric struct {
	Model            string  `json:"model" doc:"模型标识"`
	Protocol         string  `json:"protocol" doc:"请求协议"`
	TotalRequests    int64   `json:"total_requests" doc:"总调用次数"`
	SuccessRequests  int64   `json:"success_requests" doc:"成功次数（2xx）"`
	ErrorRequests    int64   `json:"error_requests" doc:"失败次数（>=400）"`
	SuccessRate      float64 `json:"success_rate" doc:"成功率百分比（0~100）"`
	AvgLatencyMS     float64 `json:"avg_latency_ms" doc:"平均耗时毫秒"`
	PromptTokens     int64   `json:"prompt_tokens" doc:"累计输入词元"`
	CompletionTokens int64   `json:"completion_tokens" doc:"累计输出词元"`
}

// GatewayStatusBreakdown 表示指定时间窗口内网关状态码分布。
type GatewayStatusBreakdown struct {
	Mode          string `json:"mode" doc:"统计口径运行模式"`
	WindowHours   int    `json:"window_hours" doc:"统计窗口小时数"`
	TotalRequests int64  `json:"total_requests" doc:"总请求次数"`
	Status2xx     int64  `json:"status_2xx" doc:"成功响应（200~299）"`
	Status429     int64  `json:"status_429" doc:"限流拦截（429）"`
	Status4xx     int64  `json:"status_4xx" doc:"其他客户端错误（4xx 且非 429）"`
	Status5xx     int64  `json:"status_5xx" doc:"服务端与上游错误（5xx）"`
	StatusOther   int64  `json:"status_other" doc:"其他状态码"`
}

// GatewayPingResult 表示网关一键连通快检结果（BUG-88 定向快检不扫全池）。
type GatewayPingResult struct {
	OK                   bool     `json:"ok" doc:"连通探测是否成功"`
	Status               string   `json:"status" doc:"探活状态码"`
	Mode                 string   `json:"mode" doc:"当前运行模式"`
	Protocol             string   `json:"protocol" doc:"探测协议"`
	LatencyMS            int64    `json:"latency_ms" doc:"探活耗时毫秒"`
	MatchedNodeID        string   `json:"matched_node_id,omitempty" doc:"命中的目标节点编号"`
	MatchedModel         string   `json:"matched_model,omitempty" doc:"命中的目标模型标识"`
	ProbedNodesCount     int      `json:"probed_nodes_count" doc:"本次实际发起探测的节点数量"`
	AvailableModelsCount int      `json:"available_models_count" doc:"可用模型总数"`
	AvailableModels      []string `json:"available_models" doc:"可用模型清单"`
	Diagnostic           string   `json:"diagnostic" doc:"中文诊断结论"`
	CheckedAt            string   `json:"checked_at" doc:"探测时间"`
}

// PlaygroundTask 表示试验场多模态测试历史产物记录。
type PlaygroundTask struct {
	ID           string         `json:"id" doc:"试验场任务编号"`
	TaskType     string         `json:"task_type" doc:"任务类型（chat/image/video/audio）"`
	Model        string         `json:"model" doc:"调用模型标识"`
	Prompt       string         `json:"prompt" doc:"输入提示词"`
	Params       map[string]any `json:"params" doc:"调用参数快照"`
	Status       string         `json:"status" doc:"执行状态"`
	OutputText   string         `json:"output_text" doc:"文本回显或产物摘要"`
	ArtifactMeta map[string]any `json:"artifact_meta" doc:"产物元数据（时长/尺寸/媒体类型等）"`
	NodeID       string         `json:"node_id,omitempty" doc:"执行节点编号"`
	Mode         string         `json:"mode" doc:"运行模式"`
	CreatedAt    string         `json:"created_at" doc:"创建时间"`
}

// PlaygroundTaskCreateInput 创建试验场历史记录的入参。
type PlaygroundTaskCreateInput struct {
	TaskType     string         `json:"task_type" minLength:"1" maxLength:"32" doc:"任务类型"`
	Model        string         `json:"model" minLength:"1" maxLength:"200" doc:"模型名称"`
	Prompt       string         `json:"prompt" minLength:"1" doc:"提示词内容"`
	Params       map[string]any `json:"params,omitempty" doc:"参数快照"`
	Status       string         `json:"status,omitempty" doc:"任务状态（默认 completed）"`
	OutputText   string         `json:"output_text,omitempty" doc:"结果摘要"`
	ArtifactMeta map[string]any `json:"artifact_meta,omitempty" doc:"产物元数据"`
	NodeID       string         `json:"node_id,omitempty" doc:"节点编号"`
}

// OpenAIModelObject 描述 /v1/models 返回的单条标准模型档案。
type OpenAIModelObject struct {
	ID       string `json:"id"`
	Object   string `json:"object"`
	Created  int64  `json:"created"`
	OwnedBy  string `json:"owned_by"`
	Modality string `json:"x_nexus_modality,omitempty"`
	NodeID   string `json:"x_nexus_node_id,omitempty"`
}
