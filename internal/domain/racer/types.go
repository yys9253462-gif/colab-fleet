// 包 racer 实现多账号多区域并发抢卡引擎、防本机直连挤占调度、GPU 降级拦截、策略预设库与实时 SSE 事件流。
package racer

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	// TopicRacerEvents 是抢卡任务全生命周期实时日志在 bus.EventBus 上的广播主题。
	TopicRacerEvents = "racer.events"
	// TopicRacerHistoryCleared 是清空抢卡实时事件流回放缓冲的跨副本同步广播主题。
	TopicRacerHistoryCleared = "racer.history.cleared"
	// TopicRacerWinnerSettled 是待登记胜卡已被结清或放弃后通知集群各副本秒级唤醒收尾协程的控制主题。
	TopicRacerWinnerSettled = "racer.winner.settled"
	// DefaultMaxSSEStreamsPerSession 单个管理员会话允许同时建立的最大 SSE 实时事件流并发数。
	DefaultMaxSSEStreamsPerSession = 4
	// DefaultMaxSSEStreamsGlobal 单个控制面实例允许同时建立的全局最大 SSE 实时事件流并发数。
	DefaultMaxSSEStreamsGlobal = 64
	// MaxPresetsLimit 策略预设库上限数量。
	MaxPresetsLimit = core.RacerPresetLimit
	// DefaultReplayBufferSize 进程内保留的最近抢卡事件条数，供新连入的 SSE 客户端回放。
	DefaultReplayBufferSize = 120
	// MaxTaskLogEntries 单个抢卡任务（含无限持续抢卡）在内存与 logs_json 中保留的最大日志条数。
	MaxTaskLogEntries = 500
)

var (
	// ErrTaskNotFound 表示指定抢卡任务不存在。
	ErrTaskNotFound = errors.New("未找到指定的抢卡任务")
	// ErrTaskConflict 表示抢卡任务当前状态不允许该操作（例如尝试删除运行中任务）。
	ErrTaskConflict = errors.New("抢卡任务状态冲突")
	// ErrPresetNotFound 表示指定抢卡策略预设不存在。
	ErrPresetNotFound = errors.New("未找到指定的抢卡策略预设")
	// ErrPresetConflict 表示存在同名策略预设。
	ErrPresetConflict = errors.New("已存在同名的抢卡策略预设，请更换名称")
	// ErrPresetLimit 表示策略预设数量已达上限。
	ErrPresetLimit = errors.New("抢卡策略预设数量已达上限（50 套），请先删除旧预设")
	// ErrInvalidRacerInput 表示抢卡或预设参数不合法。
	ErrInvalidRacerInput = errors.New("抢卡请求参数不合法")
)

// DialFunc 与 net.Dialer.DialContext 签名一致，便于直接注入 http.Transport 复用 proxycore 原生拨号器。
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// RegionCandidate 描述某个国家/地区槽位下的单个代理出口候选节点（支持预建 Dial 或按需懒建连 OpenDialer 及统一 Close 回收）。
type RegionCandidate struct {
	NodeID      string                                                    `json:"node_id"`
	NodeName    string                                                    `json:"node_name"`
	RegionCode  string                                                    `json:"region_code"`
	RegionLabel string                                                    `json:"region_label"`
	RegionFlag  string                                                    `json:"region_flag"`
	IsDirect    bool                                                      `json:"is_direct"`
	SelfLoop    bool                                                      `json:"self_loop,omitempty"`
	LatencyMs   int                                                       `json:"latency_ms"`
	Dial        DialFunc                                                  `json:"-"`
	Close       func() error                                              `json:"-"`
	OpenDialer  func(ctx context.Context) (DialFunc, func() error, error) `json:"-"`
}

// RegionExitSlot 描述单个国家/地区出口槽位及其候选代理列表。
type RegionExitSlot struct {
	RegionCode  string            `json:"region_code"`
	RegionLabel string            `json:"region_label"`
	RegionFlag  string            `json:"region_flag"`
	IsDirect    bool              `json:"is_direct"`
	Candidates  []RegionCandidate `json:"candidates"`
}

// DisplayLabel 返回带国旗与中文名称的区域展示标签。
func (s RegionExitSlot) DisplayLabel() string {
	flag := strings.TrimSpace(s.RegionFlag)
	label := strings.TrimSpace(s.RegionLabel)
	if label == "" {
		if s.IsDirect {
			label = "本机直连"
		} else {
			label = s.RegionCode
		}
	}
	if flag == "" {
		if s.IsDirect {
			flag = "🏠"
		} else {
			flag = "🌐"
		}
	}
	return strings.TrimSpace(flag + " " + label)
}

// RegionDialerProvider 定义抢卡引擎对代理池的最小解耦接口（与 proxies.PickRegionDialer 无缝对接）。
type RegionDialerProvider interface {
	PickRegionDialer(ctx context.Context, regionCode string) (DialFunc, *RegionCandidate, error)
}

// MultiSlotRegionProvider 为可选扩展接口，若代理池同时支持列出多国候选节点槽位则优先调用。
type MultiSlotRegionProvider interface {
	ResolveRegionSlots(ctx context.Context, regionCodes []string, includeDirect bool) ([]RegionExitSlot, error)
}

// AllocateRequest 为单路抢卡探测参数。
type AllocateRequest struct {
	WebRound       *WebRound               `json:"-"`
	ReviewBaseline *ReviewSnapshot         `json:"-"`
	OnReviewClaim  func(ReviewClaim) error `json:"-"`
	Shutdown       context.Context         // 服务生命周期，和本轮首胜触发的取消相互独立
	ZeroCUT4       bool
	ConcurrentCLI  bool // 同一原生账号本轮有多路实际出口，共用安全的并行申请路径
	AccountID      string
	AccountAlias   string
	AccountTier    string
	GPUPriority    []string
	MinVRAMGB      float64
	AttemptIndex   int
	RegionCode     string
	RegionLabel    string
	IsDirect       bool
	CandidateID    string
	RouteLatencyMs int `json:"-"`
	DialContext    DialFunc
	CLIBackoffMode string
	Mode           string
	OnAttempt      func(AllocationAttempt)
}

// AllocationAttempt 是分配器对当前出口一次卡型尝试的观察结果。HTTPStatus 为 0 时没有可归属的 HTTP 状态。
type AllocationAttempt struct {
	LateRelease     *AllocateResult `json:"-"` // 已完成双重核对的前次超时迟到卡，供统计以及清理同步纳管的记录
	SlowRoute       bool            // 本档分配超时，与是否有待核对实例分开处理
	Accelerator     string
	Position        int
	Total           int
	Outcome         string
	HTTPStatus      int
	Detail          string
	NextAccelerator string
	Remaining       []string
}

// AllocateResult 为单次成功抢到显卡的运行时结果。
type AllocateResult struct {
	MeasurementDeferred bool   `json:"-"` // 本轮无剩余时间实测，不能视作一次硬件故障。
	CleanupWarning      string // 同次核对还发现无法归属的其他实例，不得纳管或释放
	PublicV1Beta        bool
	ManagedCLI          bool
	RuntimeID           string
	AccountID           string
	GPUType             string
	VRAMTotalGB         float64
	VerifiedVRAMGB      float64
	DiskTotalGB         float64
	CUPerHour           float64
	EndpointURL         string
	ColabEndpoint       string
	ProxyURL            string
	ProxyToken          string
	ProxyTokenExpiresAt string
	JupyterKernelID     string
	NotebookHash        string
	CLISessionName      string
	AllocatedRegion     string
	Mode                string
}

// ReleaseRequest 为多余卡或降级拦截卡的释放参数。
type ReleaseRequest struct {
	Reviewed           bool `json:"-"`
	AccountID          string
	RuntimeID          string
	ColabEndpoint      string
	EndpointURL        string
	CLISessionName     string
	EnforceDoubleCheck bool
	Mode               string
	// ManagedCLI 标记该实例由原生 CLI 托管。无名 CLI 卡同样走 CLI 停卡，需要 CLI 释放时限。
	ManagedCLI bool `json:"-"`
	// DowngradeReclaim 标记该实例为本轮抢卡刚申出、仅因显存或型号不达标被拒收的降级卡；
	// 在满足六项严格安全条件时允许越过 ErrInPool 回收同轮被定时同步抢先纳管的本地误登记节点。
	DowngradeReclaim bool      `json:"-"`
	RoundStarted     time.Time `json:"-"`
}

// RuntimeAllocator 定义抢卡引擎对底层谷歌分配与释放驱动的最小解耦接口。
type RuntimeAllocator interface {
	Allocate(ctx context.Context, req AllocateRequest) (*AllocateResult, error)
	Release(ctx context.Context, req ReleaseRequest) (verifiedStopped bool, err error)
}

// RateLimitError 表示单账号遭遇 429/412 限流，需要独立冷却隔离而不阻塞其他健康账号。
type RateLimitError struct {
	StatusCode      int
	CooldownSeconds int
	Message         string
}

func (e *RateLimitError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "账号触发机房限流冷却"
}

// ProxyRouteError 表示当前代理节点通道故障或该地区受限（403），需在任务内熔断并热切同国备胎节点。
type ProxyRouteError struct {
	Message string
}

func (e *ProxyRouteError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "区域代理出口连接异常"
}

// RacerLogEntry 描述单条结构化抢卡过程事件（落库并通过 SSE 推送）。
type RacerLogEntry struct {
	FirstSeq        int64  `json:"first_seq,omitempty" doc:"合并前首条日志的本机序号"`
	RepeatCount     int    `json:"repeat_count,omitempty" doc:"同一等待或隔离原因的累计出现次数"`
	LastTimestamp   string `json:"last_timestamp,omitempty" doc:"合并日志的最后出现时间"`
	TruncatedBefore bool   `json:"truncated_before,omitempty" doc:"本组日志已裁剪过部分记录"`
	InFlight        *int   `json:"in_flight,omitempty" doc:"当前在途显卡申请路数，包含等待分配回执的出口"`
	PeakConcurrency int    `json:"peak_concurrency,omitempty" doc:"任务实际最高并行申请路数"`
	EventSource     string `json:"event_source,omitempty" doc:"事件来源实例本次启动的标识，空值为旧版事件"`
	Seq             int64  `json:"seq" doc:"单调递增事件序号"`
	Mode            string `json:"mode,omitempty" doc:"事件所属运行模式（live 或 simulation）"`
	Type            string `json:"type" doc:"事件类型"`
	TaskID          string `json:"task_id" doc:"所属抢卡任务编号"`
	AccountID       string `json:"account_id,omitempty" doc:"关联账号编号"`
	NodeID          string `json:"node_id,omitempty" doc:"关联节点编号"`
	Region          string `json:"region,omitempty" doc:"所属探测区域"`
	Attempt         int    `json:"attempt,omitempty" doc:"当前轮次"`
	Message         string `json:"message" doc:"中文过程说明"`
	Timestamp       string `json:"timestamp" doc:"发生时间（UTC ISO8601）"`
}

// StartRacerRequest 发起多账号多区域并发抢卡任务请求。
type StartRacerRequest struct {
	ResumeFrom             *RacerTaskOut `json:"-"`
	OwnerID                string        `json:"-"`
	ExpectedMode           string        `json:"expected_mode,omitempty" enum:"live,simulation" doc:"界面显示的运行模式，与提交时实际模式不符则停止申请"`
	ZeroCUT4               bool          `json:"zero_cu_t4,omitempty" doc:"对单个已同步为 0 CU 的账号单次直连申请标准 T4，提交前复核官方余额"`
	Name                   string        `json:"name,omitempty" maxLength:"100" doc:"抢卡任务名称"`
	AccountIDs             []string      `json:"account_ids,omitempty" doc:"参与账号编号列表（留空自动选取全部健康有余额算力号）"`
	GPUPriority            []string      `json:"gpu_priority,omitempty" doc:"目标显卡优先级队列"`
	MinVRAMGB              float64       `json:"min_vram_gb,omitempty" minimum:"0" maximum:"128" doc:"最低显存防降级门槛（GB，0 表示不限）"`
	MaxAttempts            int           `json:"max_attempts,omitempty" minimum:"0" maximum:"100000" doc:"最大探测轮数（0 表示持续抢卡直到抢到）"`
	IntervalSeconds        float64       `json:"interval_seconds,omitempty" minimum:"0.05" maximum:"3600" doc:"轮间等待秒数"`
	CLIBackoffMode         string        `json:"cli_backoff_mode,omitempty" doc:"退避模式兼容字段（仅支持 fast 或 official，其他值统一规范为 fast）"`
	MultiRegionEnabled     bool          `json:"multi_region_enabled,omitempty" doc:"是否开启多国家节点并发抢卡"`
	RegionCodes            []string      `json:"region_codes,omitempty" doc:"勾选国家/地区代码列表（如 US/JP/SG）"`
	RegionProbeConcurrency int           `json:"region_probe_concurrency,omitempty" minimum:"1" maximum:"6" doc:"单号每轮并发区域数（1~6，默认 3）"`
	IncludeDirectRegion    *bool         `json:"include_direct_region,omitempty" doc:"并发槽位富余时是否补充本机直连（默认 true，绝不挤占已选国家）"`
	StaggerAccounts        *bool         `json:"stagger_accounts,omitempty" doc:"多账号持续抢卡时自动错峰分波发车，消除谷歌长排队空窗（默认 false，网页端持续抢卡默认开启）"`
	AutoKeepAlive          *bool         `json:"auto_keep_alive,omitempty" doc:"抢到卡后是否默认开启自动保活（默认 true）"`
	KeepAliveIntervalSec   int           `json:"keep_alive_interval_seconds,omitempty" minimum:"60" maximum:"1800" doc:"自动保活周期秒数（默认 300）"`
	AutoLockHolder         string        `json:"auto_lock_holder,omitempty" maxLength:"64" doc:"抢到卡后的默认归属锁标识"`
	ExecuteSync            bool          `json:"execute_sync,omitempty" doc:"是否同步等待任务结束后再返回（主要用于冒烟与单测）"`
}

// StopRacerRequest 停止指定或全部运行中抢卡任务请求。
type StopRacerRequest struct {
	TaskID string `json:"task_id,omitempty" doc:"待停止任务编号（留空则停止当前全部运行中抢卡任务）"`
}

// StopRacerResult 停止抢卡任务回执。
type StopRacerResult struct {
	OK           bool     `json:"ok" doc:"操作是否成功"`
	StoppedCount int      `json:"stopped_count" doc:"本次成功停止的任务数量"`
	StoppedIDs   []string `json:"stopped_ids" doc:"被停止的任务编号列表"`
	Message      string   `json:"message" doc:"中文操作回执"`
}

// ClearRacerHistoryRequest 一键清空抢卡实时事件流与已结束历史任务请求。
type ClearRacerHistoryRequest struct {
	ClearEvents        bool `json:"clear_events,omitempty" doc:"是否清空服务端实时事件流回放缓冲"`
	ClearFinishedTasks bool `json:"clear_finished_tasks,omitempty" doc:"是否清空当前模式下已结束的历史竞速任务（运行中任务始终保留）"`
}

// ClearRacerHistoryResult 一键清空抢卡记录操作回执。
type ClearRacerHistoryResult struct {
	OK               bool   `json:"ok" doc:"操作是否成功"`
	ClearedEvents    int    `json:"cleared_events" doc:"本次清空的实时事件流缓冲条数"`
	DeletedTasks     int    `json:"deleted_tasks" doc:"本次删除的已结束历史任务数"`
	KeptRunningTasks int    `json:"kept_running_tasks" doc:"受保护保留的运行中任务数"`
	Message          string `json:"message" doc:"中文操作回执"`
}

// RacerTaskOut 抢卡任务状态与过程明细输出。
type RacerTaskOut struct {
	PendingWinner           bool   `json:"pending_winner" doc:"存在待登记胜卡，手动停止后可放弃补登记"`
	Truncated               bool   `json:"truncated" doc:"当前返回的任务日志是否省略较早记录"`
	InFlight                *int   `json:"in_flight,omitempty" doc:"当前在途显卡申请路数，旧任务未记录时省略"`
	PeakConcurrency         int    `json:"peak_concurrency,omitempty" doc:"任务实际最高并行申请路数"`
	ConcurrencySeq          int64  `json:"concurrency_seq,omitempty" doc:"并发快照对应的最新事件序号"`
	ConcurrencyEventSource  string `json:"concurrency_event_source,omitempty" doc:"并发快照对应的实例纪元来源标识"`
	ZeroCUT4                bool   `json:"zero_cu_t4,omitempty" doc:"是否为 0 CU 标准 T4 单次申请"`
	autoKeepAlive           bool
	keepAliveIntervalSec    int
	ID                      string          `json:"id" doc:"任务编号"`
	Name                    string          `json:"name" doc:"任务名称"`
	Status                  string          `json:"status" doc:"任务状态：pending/running/succeeded/failed/cancelled"`
	AccountIDs              []string        `json:"account_ids" doc:"指定账号列表"`
	GPUPriority             []string        `json:"gpu_priority" doc:"显卡优先级队列"`
	MinVRAMGB               float64         `json:"min_vram_gb" doc:"最低显存门槛（GB）"`
	MaxAttempts             int             `json:"max_attempts" doc:"最大探测轮数（0=持续抢卡）"`
	UntilSuccess            bool            `json:"until_success" doc:"是否持续抢卡模式"`
	IntervalSeconds         float64         `json:"interval_seconds" doc:"轮间等待秒数"`
	CLIBackoffMode          string          `json:"cli_backoff_mode" doc:"退避模式兼容字段（规范化为 fast 或 official）"`
	RegionCodes             []string        `json:"region_codes" doc:"参与多区域竞速的国家代码列表"`
	RegionProbeConcurrency  int             `json:"region_probe_concurrency,omitempty" doc:"单号每轮并发区域数（1~6）"`
	IncludeDirectRegion     *bool           `json:"include_direct_region,omitempty" doc:"并发槽位富余时是否补充本机直连"`
	StaggerAccounts         bool            `json:"stagger_accounts,omitempty" doc:"是否开启多账号错峰分波发车"`
	WinnerAccountID         *string         `json:"winner_account_id,omitempty" doc:"胜出账号编号"`
	WinnerNodeID            *string         `json:"winner_node_id,omitempty" doc:"胜出节点编号"`
	WinnerGPUType           *string         `json:"winner_gpu_type,omitempty" doc:"胜出显卡型号"`
	WinnerVRAMGB            *float64        `json:"winner_vram_gb,omitempty" doc:"胜出显卡实测显存"`
	CancelledPeersCount     int             `json:"cancelled_peers_count" doc:"胜出后立即取消的在途并发协程数"`
	ReleasedDuplicatesCount int             `json:"released_duplicates_count" doc:"自动释放的同轮多余重复卡数"`
	DowngradeRejections     int             `json:"downgrade_rejections" doc:"显存低于门槛触发降级拦截次数"`
	CooldownSkips           int             `json:"cooldown_skips" doc:"限流冷却跳过次数"`
	Logs                    []RacerLogEntry `json:"logs" doc:"过程日志列表"`
	Mode                    string          `json:"mode" doc:"运行模式"`
	CreatedAt               string          `json:"created_at" doc:"创建时间"`
	FinishedAt              *string         `json:"finished_at,omitempty" doc:"结束时间"`
}

// PresetOut 抢卡策略预设方案输出。
type PresetOut struct {
	ID                  string   `json:"id" doc:"预设编号"`
	Name                string   `json:"name" doc:"预设名称"`
	Description         string   `json:"description" doc:"预设说明"`
	GPUTiers            []string `json:"gpu_tiers" doc:"显卡优先级列表"`
	MinVRAMGB           float64  `json:"min_vram_gb" doc:"最低显存门槛（GB）"`
	AccountIDs          []string `json:"account_ids" doc:"指定账号列表"`
	PollIntervalSeconds float64  `json:"poll_interval_seconds" doc:"探测间隔秒数"`
	MaxRounds           int      `json:"max_rounds" doc:"最大轮次"`
	Continuous          bool     `json:"continuous" doc:"是否持续抢卡直到成功"`
	CreatedAt           string   `json:"created_at" doc:"创建时间"`
	UpdatedAt           string   `json:"updated_at" doc:"更新时间"`
}

// CreatePresetRequest 新增抢卡策略预设请求。
type CreatePresetRequest struct {
	Name                string   `json:"name" minLength:"1" maxLength:"60" doc:"预设方案名称"`
	Description         string   `json:"description,omitempty" maxLength:"240" doc:"方案描述"`
	GPUTiers            []string `json:"gpu_tiers" minItems:"1" maxItems:"12" doc:"目标显卡优先级列表"`
	MinVRAMGB           float64  `json:"min_vram_gb,omitempty" minimum:"0" maximum:"128" doc:"最低显存下限（GB）"`
	AccountIDs          []string `json:"account_ids,omitempty" doc:"绑定账号列表（空表示全池健康号）"`
	PollIntervalSeconds float64  `json:"poll_interval_seconds,omitempty" minimum:"0.5" maximum:"600" doc:"轮间探测间隔秒数"`
	MaxRounds           int      `json:"max_rounds,omitempty" minimum:"0" maximum:"10000" doc:"最大轮数"`
	Continuous          bool     `json:"continuous,omitempty" doc:"是否持续抢卡直到成功"`
}

// normalizeCLIBackoffMode 统一规范化 CLI 退避模式枚举：保留 fast 与 official，其余空串或历史非法枚举统一回落为 fast。
func normalizeCLIBackoffMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "official") {
		return "official"
	}
	return "fast"
}

var (
	regionCodeRe    = regexp.MustCompile(`^[A-Z0-9_-]{1,16}$`)
	racerURLCredRe  = regexp.MustCompile(`(?i)(https?|socks5h?|socks5|vless|vmess|trojan|ss|hysteria2|hy2|tuic|anytls)://[^\s/@]+@`)
	racerHeaderRe   = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|x-colab-runtime-proxy-token|x-goog-colab-token)\s*[:=]\s*["']?(?:(?:bearer|basic|token)\s+)?[^\s,;"']+["']?`)
	racerQuerySecRe = regexp.MustCompile(`(?i)([?&](?:token|key|secret|password|auth|access_token|refresh_token|client_secret|api_key|id_token|sig|x-amz-signature|x-goog-api-key)=)[^&\s"']+`)
	racerTokenRe    = regexp.MustCompile(`\b(?:ya29\.[A-Za-z0-9._-]+|1//[A-Za-z0-9._-]+|sk-[A-Za-z0-9._-]{8,}|ghp_[A-Za-z0-9]{10,}|AIza[0-9A-Za-z_-]{16,}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}|nxt_[A-Za-z0-9._-]{8,})\b`)
	racerUUIDRe     = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	racerWinPathRe  = regexp.MustCompile(`(?i)\b[A-Z]:\\[^\s"'<>|]+`)
	racerUnixPathRe = regexp.MustCompile(`/(?:opt|home|root|etc|var|srv|tmp|Users)/[^\s"'<>|]+`)
)

// NormalizeRegionCodes 规范化国家代码数组：去空白、转大写、校验合法字符、保序去重并限最多 20 项。
func NormalizeRegionCodes(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		code := strings.ToUpper(strings.TrimSpace(item))
		if code == "" {
			continue
		}
		if !regionCodeRe.MatchString(code) {
			return nil, errors.New("国家/地区代码格式不合法：" + code)
		}
		if _, dup := seen[code]; !dup {
			seen[code] = struct{}{}
			out = append(out, code)
		}
	}
	if len(out) > 20 {
		return nil, errors.New("单次多区域抢卡最多允许选择 20 个国家/地区")
	}
	return out, nil
}

// SanitizeErrorText 对抢卡探测异常执行全量脱敏，严禁代理账密、认证头、UUID、令牌与本地路径进入 SSE 或数据库。
func SanitizeErrorText(raw string, maxLen int) string {
	text := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "\r", " "), "\n", " "))
	if text == "" {
		return "探测连接异常"
	}
	text = racerURLCredRe.ReplaceAllString(text, "$1://***@")
	text = racerHeaderRe.ReplaceAllString(text, "$1: ***")
	text = racerQuerySecRe.ReplaceAllString(text, "${1}***")
	text = racerTokenRe.ReplaceAllString(text, "***")
	text = racerUUIDRe.ReplaceAllString(text, "***-uuid-***")
	text = racerWinPathRe.ReplaceAllString(text, "<本地路径已隐藏>")
	text = racerUnixPathRe.ReplaceAllString(text, "<本地路径已隐藏>")
	if maxLen > 0 && utf8.RuneCountInString(text) > maxLen {
		r := []rune(text)
		return strings.TrimSpace(string(r[:maxLen])) + "…"
	}
	return text
}
