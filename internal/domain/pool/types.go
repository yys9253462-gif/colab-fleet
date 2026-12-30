// 包 pool 实现星穹算力台二代的混合算力池、自有 SSH 显卡节点管理、防双重记账停机结算、分布式锁保活与游离卡扫描。
package pool

import (
	"context"
	"errors"
	"math"
	"regexp"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
)

const (
	// LiveBalanceSyncLedgerNotePrefix 谷歌官方账单余额同步实扣流水备注统一前缀（供余额同步与停机结算防重扣共享识别）。
	LiveBalanceSyncLedgerNotePrefix = cu.LiveBalanceSyncLedgerNotePrefix
	// LiveBalanceSyncLedgerMinDelta 最小有效结算尾差阈值（过滤浮点微抖，仅大于 0.005 CU 才记账）。
	LiveBalanceSyncLedgerMinDelta = cu.LiveBalanceSyncLedgerMinDelta
	// DefaultKeepAliveIntervalSec 节点自动保活默认心跳间隔（秒）。
	DefaultKeepAliveIntervalSec = 300
	// MinKeepAliveIntervalSec 节点自动保活最小间隔（秒）。
	MinKeepAliveIntervalSec = 60
	// MaxKeepAliveIntervalSec 节点自动保活最大间隔（秒）。
	MaxKeepAliveIntervalSec = 1800
	// KeepAliveLockKey 分布式保活心跳协程全局互斥锁键名。
	KeepAliveLockKey = "pool:keepalive:tick"
)

var (
	// ErrNodeNotFound 表示指定算力节点不存在。
	ErrNodeNotFound = errors.New("未找到指定的算力节点")
	// ErrInvalidInput 表示请求参数不合法。
	ErrInvalidInput = errors.New("请求参数不合法")
	// ErrNodeStateConflict 表示节点当前状态不允许执行该操作。
	ErrNodeStateConflict = errors.New("节点当前状态不允许执行该操作")
	// ErrStopNotVerified 表示远端运行时停费二次复核未确认停止，拒绝伪标已停机。
	ErrStopNotVerified = errors.New("云端运行时停费二次复核未确认停止，为防止幽灵计费已拒绝标记停机")
)

// TelemetrySnapshot 描述显卡、磁盘与主机系统内存实时遥测快照。
type TelemetrySnapshot struct {
	VRAMTotalGB     float64  `json:"vram_total_gb" doc:"显卡总显存（GB）"`
	VRAMUsedGB      float64  `json:"vram_used_gb" doc:"显卡已用显存（GB）"`
	VRAMPercent     float64  `json:"vram_percent" doc:"显卡显存占用率（0~100）"`
	GPUUtilPercent  float64  `json:"gpu_util_percent" doc:"显卡核心利用率（0~100）"`
	GPUTemperatureC *float64 `json:"gpu_temperature_c,omitempty" doc:"显卡实时温度（摄氏度）"`
	DiskTotalGB     float64  `json:"disk_total_gb" doc:"磁盘总容量（GB）"`
	DiskUsedGB      float64  `json:"disk_used_gb" doc:"磁盘已用容量（GB）"`
	RAMTotalGB      float64  `json:"ram_total_gb" doc:"主机系统总内存（GiB）"`
	RAMAvailGB      float64  `json:"ram_avail_gb" doc:"主机系统可用内存（GiB）"`
	RAMObserved     bool     `json:"ram_observed" doc:"是否已完成远端系统内存实测"`
}

// NodeOut 为混合算力池单节点对外脱敏视图（绝不包含明文私钥、SSH 密码或代理令牌）。
type NodeOut struct {
	gpuSampleRevision        int64
	vramUsedObserved         bool
	gpuUtilObserved          bool
	remoteEligible           bool
	ramTotalStored           float64
	ID                       string   `json:"id" doc:"节点唯一编号"`
	Name                     string   `json:"name" doc:"节点展示名称"`
	Note                     string   `json:"note" doc:"节点备注"`
	SourceType               string   `json:"source_type" doc:"节点来源：colab 或 ssh"`
	AccountID                *string  `json:"account_id,omitempty" doc:"关联谷歌账号编号"`
	AccountAlias             string   `json:"account_alias,omitempty" doc:"关联账号别名"`
	AccountMissing           bool     `json:"account_missing,omitempty" doc:"云端显卡关联账号是否已不存在，此时无法联动云端释放，仅可移除本地记录"`
	GPUType                  string   `json:"gpu_type" doc:"显卡型号档位"`
	VRAMTotalGB              float64  `json:"vram_total_gb" doc:"总显存（GB）"`
	VRAMUsedGB               float64  `json:"vram_used_gb" doc:"已用显存（GB）"`
	VRAMPercent              float64  `json:"vram_percent" doc:"显存使用率百分比（0~100）"`
	DiskTotalGB              float64  `json:"disk_total_gb" doc:"磁盘总容量（GB）"`
	DiskUsedGB               float64  `json:"disk_used_gb" doc:"磁盘已用容量（GB）"`
	RAMTotalGB               float64  `json:"ram_total_gb" doc:"主机系统总内存（GiB）"`
	RAMAvailGB               float64  `json:"ram_avail_gb" doc:"主机系统可用内存（GiB）"`
	RAMObserved              bool     `json:"ram_observed" doc:"是否已完成远端系统内存实测（为假时表示未实测或云卡规格估算）"`
	GPUUtilPercent           float64  `json:"gpu_util_percent" doc:"显卡核心利用率百分比（0~100）"`
	GPUTemperatureC          *float64 `json:"gpu_temperature_c,omitempty" doc:"显卡核心温度（摄氏度）"`
	CUPerHour                float64  `json:"cu_per_hour" doc:"每小时算力消耗速率（CU/h）"`
	ZeroCUT4                 bool     `json:"zero_cu_t4" doc:"是否为 0 CU 免费试用 T4 实例"`
	Status                   string   `json:"status" doc:"运行状态：running/warm/stopped/orphan/error"`
	LockHolder               *string  `json:"lock_holder,omitempty" doc:"当前独占锁持有者"`
	LockedAt                 *string  `json:"locked_at,omitempty" doc:"加锁时间"`
	WarmTTLSeconds           int      `json:"warm_ttl_seconds" doc:"热池保活剩余秒数"`
	IdleSeconds              int      `json:"idle_seconds" doc:"当前闲置秒数"`
	EndpointURL              *string  `json:"endpoint_url,omitempty" doc:"运行时访问地址"`
	SSHHost                  *string  `json:"ssh_host,omitempty" doc:"自有安全外壳主机地址"`
	SSHPort                  int      `json:"ssh_port" doc:"自有安全外壳端口"`
	SSHUser                  *string  `json:"ssh_user,omitempty" doc:"自有安全外壳用户名"`
	SSHAuthType              *string  `json:"ssh_auth_type,omitempty" doc:"自有安全外壳认证方式：password 或 key"`
	HasSSHCredential         bool     `json:"has_ssh_credential" doc:"是否已加密保存自有安全外壳凭据"`
	ColabEndpoint            *string  `json:"colab_endpoint,omitempty" doc:"谷歌云端运行时端点标识"`
	CLISessionName           *string  `json:"cli_session_name,omitempty" doc:"会话名称"`
	KeepAliveEnabled         bool     `json:"keep_alive_enabled" doc:"是否开启自动保活心跳"`
	KeepAliveIntervalSeconds int      `json:"keep_alive_interval_seconds" doc:"自动保活心跳周期（秒）"`
	KeepAliveCount           int      `json:"keep_alive_count" doc:"累计成功保活次数"`
	LastKeepAliveAt          *string  `json:"last_keep_alive_at,omitempty" doc:"最近一次保活成功时间"`
	LastKeepAliveError       *string  `json:"last_keep_alive_error,omitempty" doc:"最近一次保活脱敏告警"`
	AllocatedRegion          *string  `json:"allocated_region,omitempty" doc:"多区域并发抢卡胜出区域"`
	Mode                     string   `json:"mode" doc:"运行模式：live 或 simulation"`
	VerifiedStopped          bool     `json:"verified_stopped" doc:"是否已通过停费二次复核确认"`
	CanClearStoppedGPU       bool     `json:"can_clear_stopped_gpu" doc:"是否可批量清除这张已确认停止的云端显卡记录"`
	LastHeartbeatAt          string   `json:"last_heartbeat_at" doc:"最近心跳时间"`
	CreatedAt                string   `json:"created_at" doc:"节点创建时间"`
	RuntimeStartedAt         *string  `json:"runtime_started_at,omitempty" doc:"已核实的云端运行时开卡时间（UTC），未知时省略"`
	RemoteModels             []string `json:"remote_models,omitempty" doc:"同一云端实例只读识别的模型名称，不提供本地部署权限"`
	RemoteObservedAt         *string  `json:"remote_observed_at,omitempty" doc:"最近一次成功观测远端实例的时间（UTC）"`
	RuntimeEstimatedAt       *string  `json:"runtime_estimated_at,omitempty" doc:"从远端实例估计的开卡时间（UTC），仅供展示"`
	StoppedAt                *string  `json:"stopped_at,omitempty" doc:"节点首次停机时刻（UTC，停机后不可变）"`
	EstimatedRunwayHours     *float64 `json:"estimated_runway_hours,omitempty" doc:"结合所属账号有效批次到期日与在跑多卡燃速估算的预计可用时长（小时）"`
	ServerNow                string   `json:"server_now,omitempty" doc:"服务端当前协调世界时时间戳（供前端校准倒计时消除客户端时钟偏移）"`
	UpdatedAt                string   `json:"updated_at" doc:"节点更新时间"`
}

// PoolStats 汇总当前算力池核心规模与实时燃烧率指标。
type PoolStats struct {
	TotalNodes           int     `json:"total_nodes" doc:"有效纳管节点总数（不含 72 小时停机护账留痕云卡）"`
	RetainedStoppedNodes int     `json:"retained_stopped_nodes" doc:"72 小时对账保留窗内已确认停机的云端显卡数"`
	RunningNodes         int     `json:"running_nodes" doc:"运行中节点数"`
	WarmNodes            int     `json:"warm_nodes" doc:"热池待命节点数"`
	OrphanNodes          int     `json:"orphan_nodes" doc:"游离告警节点数"`
	SSHNodes             int     `json:"ssh_nodes" doc:"自有安全外壳显卡节点数"`
	ActiveBillingNodes   int     `json:"active_billing_nodes" doc:"当前正在计费的云端显卡节点数"`
	TotalBurnRatePerHr   float64 `json:"total_burn_rate_per_hour" doc:"当前全池每小时总算力燃烧速率（CU/h）"`
	TotalVRAMGB          float64 `json:"total_vram_gb" doc:"在线显卡总显存容量（GB）"`
	UsedVRAMGB           float64 `json:"used_vram_gb" doc:"在线显卡已占用显存（GB）"`
	Mode                 string  `json:"mode" doc:"当前运行模式"`
}

// CreateSSHNodeRequest 新增自有 SSH 显卡服务器纳管请求。
type CreateSSHNodeRequest struct {
	Name          string  `json:"name" minLength:"1" maxLength:"80" doc:"节点展示名称"`
	Note          string  `json:"note,omitempty" maxLength:"300" doc:"节点备注"`
	GPUType       string  `json:"gpu_type" minLength:"1" maxLength:"64" doc:"显卡型号，如 RTX-4090 / A100-80GB"`
	VRAMTotalGB   float64 `json:"vram_total_gb" minimum:"1" maximum:"1024" doc:"总显存容量（GB）"`
	DiskTotalGB   float64 `json:"disk_total_gb,omitempty" minimum:"1" maximum:"100000" doc:"磁盘容量（GB）"`
	RAMTotalGB    float64 `json:"ram_total_gb,omitempty" minimum:"0" maximum:"16384" doc:"主机系统总内存（GiB，可选，省略或为 0 时待首次心跳实测填充）"`
	SSHHost       string  `json:"ssh_host" minLength:"1" maxLength:"255" doc:"安全外壳服务器主机或地址"`
	SSHPort       int     `json:"ssh_port,omitempty" minimum:"1" maximum:"65535" doc:"安全外壳端口，默认 22"`
	SSHUser       string  `json:"ssh_user" minLength:"1" maxLength:"64" doc:"登录用户名"`
	SSHAuthType   string  `json:"ssh_auth_type" doc:"认证方式：password 或 key"`
	SSHCredential string  `json:"ssh_credential" minLength:"1" maxLength:"16384" doc:"登录口令或私钥内容（入库即加密）"`
}

// UpdateNodeRequest 更新节点元信息、自有 SSH 配置、锁状态或遥测快照。
type UpdateNodeRequest struct {
	Name            *string  `json:"name,omitempty" maxLength:"80" doc:"更新节点名称"`
	Note            *string  `json:"note,omitempty" maxLength:"300" doc:"更新节点备注"`
	GPUType         *string  `json:"gpu_type,omitempty" maxLength:"64" doc:"更新显卡型号（仅限 SSH 节点）"`
	VRAMTotalGB     *float64 `json:"vram_total_gb,omitempty" doc:"更新总显存容量（GB）"`
	VRAMUsedGB      *float64 `json:"vram_used_gb,omitempty" doc:"更新当前已用显存（GB）"`
	RAMTotalGB      *float64 `json:"ram_total_gb,omitempty" doc:"更新主机系统总内存容量（GiB）"`
	GPUUtilPercent  *float64 `json:"gpu_util_percent,omitempty" doc:"更新显卡利用率（0~100）"`
	GPUTemperatureC *float64 `json:"gpu_temperature_c,omitempty" doc:"更新显卡温度（摄氏度）"`
	SSHHost         *string  `json:"ssh_host,omitempty" maxLength:"255" doc:"更新安全外壳主机"`
	SSHPort         *int     `json:"ssh_port,omitempty" doc:"更新安全外壳端口"`
	SSHUser         *string  `json:"ssh_user,omitempty" maxLength:"64" doc:"更新安全外壳用户名"`
	SSHAuthType     *string  `json:"ssh_auth_type,omitempty" doc:"更新安全外壳认证方式"`
	SSHCredential   *string  `json:"ssh_credential,omitempty" maxLength:"16384" doc:"更新安全外壳凭据（入库即加密）"`
	LockHolder      *string  `json:"lock_holder,omitempty" maxLength:"64" doc:"已禁止通过局部更新修改独占锁，请改用专用认领/解锁接口"`
	Status          *string  `json:"status,omitempty" doc:"更新节点状态（仅允许在线自有安全外壳节点在 running 与 warm 之间切换，停机请改用 /stop 接口）"`
}

type ClearStoppedNodesRequest struct {
	NodeIDs []string `json:"node_ids" maxItems:"500" doc:"本次选中的节点编号（单批最多 500 个）"`
}

type ClearStoppedNodesResult struct {
	Removed int `json:"removed" doc:"已清除的显卡记录数"`
	Skipped int `json:"skipped" doc:"已不存在或当前不符合条件的节点数（按唯一编号统计）"`
}

// StopNodeRequest 停止并释放节点请求。
type StopNodeRequest struct {
	Force              bool   `json:"force,omitempty" doc:"是否强制释放已加锁节点"`
	EnforceDoubleCheck *bool  `json:"enforce_double_check,omitempty" doc:"是否强制执行云端停费二次复核（默认 true）"`
	Reason             string `json:"reason,omitempty" maxLength:"200" doc:"停机原因说明"`
}

// StopNodeResult 停止节点与防双重记账结算回执。
type StopNodeResult struct {
	OK                  bool    `json:"ok" doc:"是否成功停机释放"`
	NodeID              string  `json:"node_id" doc:"节点编号"`
	Status              string  `json:"status" doc:"停机后节点状态"`
	VerifiedStopped     bool    `json:"verified_stopped" doc:"是否已通过停费二次复核"`
	SettledCU           float64 `json:"settled_cu" doc:"本次停机实际补记的算力单元数（已防双重记账）"`
	AlreadySyncedCU     float64 `json:"already_synced_cu" doc:"本会话窗口内已通过谷歌官方同步实扣的算力单元数"`
	SettledMinutes      float64 `json:"settled_minutes" doc:"本次补记折算时长（分钟）"`
	DedupSkipped        bool    `json:"dedup_skipped" doc:"是否因已被官方同步全额覆盖而跳过重复记账"`
	CascadedDeployments int     `json:"cascaded_deployments" doc:"同事务级联下线的关联推理部署数量"`
	Message             string  `json:"message" doc:"中文操作回执"`
}

// KeepAliveToggleRequest 节点保活开关与周期调整请求。
type KeepAliveToggleRequest struct {
	Enabled         bool `json:"enabled" doc:"是否启用自动保活心跳"`
	IntervalSeconds *int `json:"interval_seconds,omitempty" doc:"保活周期秒数（60~1800）"`
}

// KeepAliveToggleResult 保活配置变更回执。
type KeepAliveToggleResult struct {
	OK      bool    `json:"ok" doc:"操作是否成功"`
	Node    NodeOut `json:"node" doc:"更新后的节点详情"`
	Message string  `json:"message" doc:"中文回执"`
}

// HeartbeatResult 单次立即保活心跳与实时显卡遥测回执（POST /api/pool/nodes/{node_id}/heartbeat）。
type HeartbeatResult struct {
	OK              bool     `json:"ok" doc:"本次心跳是否探测成功"`
	Alive           bool     `json:"alive" doc:"远端节点是否仍在线"`
	SessionGone     bool     `json:"session_gone" doc:"云端会话是否已终止回收"`
	NodeID          string   `json:"node_id" doc:"节点编号"`
	TokenRefreshed  bool     `json:"token_refreshed" doc:"是否成功刷新并落库最新运行时代理令牌"`
	KeepAliveCount  int      `json:"keep_alive_count" doc:"累计成功保活次数"`
	LastKeepAliveAt *string  `json:"last_keep_alive_at,omitempty" doc:"最近保活成功时间"`
	VRAMTotalGB     float64  `json:"vram_total_gb" doc:"显卡总显存（GB）"`
	VRAMUsedGB      float64  `json:"vram_used_gb" doc:"显卡已用显存（GB）"`
	VRAMPercent     float64  `json:"vram_percent" doc:"显卡显存使用率（0~100）"`
	GPUUtilPercent  float64  `json:"gpu_util_percent" doc:"显卡核心利用率（0~100）"`
	GPUTemperatureC *float64 `json:"gpu_temperature_c,omitempty" doc:"显卡核心温度（摄氏度）"`
	DiskTotalGB     float64  `json:"disk_total_gb" doc:"磁盘总容量（GB）"`
	DiskUsedGB      float64  `json:"disk_used_gb" doc:"磁盘已用容量（GB）"`
	RAMTotalGB      float64  `json:"ram_total_gb" doc:"主机系统总内存（GiB）"`
	RAMAvailGB      float64  `json:"ram_avail_gb" doc:"主机系统可用内存（GiB）"`
	RAMObserved     bool     `json:"ram_observed" doc:"是否已完成远端系统内存实测"`
	ErrorMessage    string   `json:"error_message,omitempty" doc:"失败时的脱敏错误原因"`
	Message         string   `json:"message" doc:"中文操作回执"`
}

// OrphanNodeItem 单条云端游离运行时记录。
type OrphanNodeItem struct {
	AccountID     string  `json:"account_id" doc:"所属账号编号"`
	AccountAlias  string  `json:"account_alias" doc:"所属账号别名"`
	ColabEndpoint string  `json:"colab_endpoint" doc:"远端运行时端点"`
	GPUType       string  `json:"gpu_type" doc:"识别到的显卡档位"`
	VRAMTotalGB   float64 `json:"vram_total_gb" doc:"估算总显存（GB）"`
	CUPerHour     float64 `json:"cu_per_hour" doc:"估算小时单价（CU/h）"`
	RegisteredID  string  `json:"registered_id" doc:"登记入库后的算力节点编号"`
}

// OrphanScanResult 跨账号游离显卡扫描结果。
type OrphanScanResult struct {
	BusyAccounts    int              `json:"busy_accounts,omitempty" doc:"命令行环境正被使用、本次暂缓扫描的账号数"`
	ScannedAccounts int              `json:"scanned_accounts" doc:"本次扫描的活跃账号数"`
	OrphansFound    int              `json:"orphans_found" doc:"新发现并登记告警的游离运行时数量"`
	Items           []OrphanNodeItem `json:"items" doc:"游离运行时明细清单"`
	Errors          []string         `json:"errors" doc:"部分账号扫描失败时的脱敏提示"`
	Warnings        []string         `json:"warnings,omitempty" doc:"已登记但需要人工核对的提示，例如无法识别显卡型号"`
	ScannedAt       string           `json:"scanned_at" doc:"扫描完成时间"`
}

// ReleaseRuntimeRequest 为最小解耦驱动释放云端运行时的参数。
type ReleaseRuntimeRequest struct {
	NodeID             string
	AccountID          string
	ColabEndpoint      string
	EndpointURL        string
	CLISessionName     string
	EnforceDoubleCheck bool
	Mode               string
}

// KeepAliveRequest 为最小解耦驱动执行单次保活心跳的参数。
type KeepAliveRequest struct {
	CheckCLISessionOnly bool
	NodeID              string
	AccountID           string
	ColabEndpoint       string
	CLISessionName      string
	Mode                string
}

// KeepAliveResult 为保活心跳返回结果。
type KeepAliveResult struct {
	Alive               bool
	SessionGone         bool
	Telemetry           *TelemetrySnapshot
	ProxyURL            string
	ProxyToken          string
	ProxyTokenExpiresAt string
	ErrorMessage        string
}

// RemoteAssignment 描述云端返回的一条活跃运行时分配记录。
type RemoteAssignment struct {
	ColabEndpoint  string
	CLISessionName string
	GPUType        string
	VRAMTotalGB    float64
	CUPerHour      float64
	EndpointURL    string
	// CreatedAt 谷歌分配该运行时的真实时间（UTC ISO8601），能取到时用于 24 小时销卡倒计时；为空表示未知。
	CreatedAt string
}

var (
	regionUSSegRe   = regexp.MustCompile(`^us(?:[ewcns]\d|\d|east|west|central|north|south)`)
	regionEUSegRe   = regexp.MustCompile(`^eu(?:[wcns]\d|\d|west|central|north|south)`)
	regionAsiaSegRe = regexp.MustCompile(`^(?:asia|as[ewns]\d|asne|asse|ap(?:ne|se|south|east|north|\d)|jp\d|sg\d|tw\d|hk\d|kr\d|in\d)`)
)

// RegionLabelFromEndpoint 按运行时端点里的机房代号（如 gpu-g4-s-use5a3-…）推导所在国家标签，未知返回空。
func RegionLabelFromEndpoint(endpoint string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(endpoint)), "-")
	for _, p := range parts {
		switch {
		case p == "us" || regionUSSegRe.MatchString(p):
			return "🇺🇸 美国"
		case p == "eu" || regionEUSegRe.MatchString(p):
			return "🇪🇺 欧洲"
		case p == "jp" || p == "sg" || p == "tw" || p == "hk" || regionAsiaSegRe.MatchString(p):
			return "🌏 亚洲"
		}
	}
	return ""
}

// ColabRuntimeOperator 定义算力池对底层谷歌运行时与远端探活的最小解耦接口（便于独立单测与装配期注入）。
type ColabRuntimeOperator interface {
	ReleaseRuntime(ctx context.Context, req ReleaseRuntimeRequest) (verifiedStopped bool, err error)
	PingKeepAlive(ctx context.Context, req KeepAliveRequest) (KeepAliveResult, error)
	ScanRemoteAssignments(ctx context.Context, accountID string) ([]RemoteAssignment, error)
}

// PublicIntentVerifier 定义公开异步创建意向（pci-nexus-*）精确探查、缺失确认与状态收尾的可选扩展接口。
// 未实现该接口的轻量单测桩不受影响，且绝不会在缺少结构化 404 证据时误清 pending_create。
type PublicIntentVerifier interface {
	ProbePublicCreateIntent(ctx context.Context, accountID, runtimeID string) (*RemoteAssignment, error)
	ConfirmPublicIntentAbsent(ctx context.Context, accountID, runtimeID string) (bool, error)
	PersistPublicRuntimeMapping(ctx context.Context, accountID, endpoint, runtimeID string) error
	RetirePublicRuntimeIntent(ctx context.Context, accountID, endpoint, runtimeID string) error
}

// 自动核对五态状态机枚举值（按账号聚合返回给前端面板与动态轮询）。
const (
	VerifyStatusInFlight        = "in_flight"
	VerifyStatusVerifying       = "verifying"
	VerifyStatusFoundRunning    = "found_running"
	VerifyStatusResolvedClear   = "resolved_clear"
	VerifyStatusResolvedAdopted = "resolved_adopted"
	VerifyStatusResolvedStopped = "resolved_stopped"
	VerifyStatusVerifyError     = "verify_error"
	VerifyStatusNeedsAttention  = "needs_attention"
)

// DiscoveredCloudInstance 描述后台自动核对查明的真实云端运行中（尚未入池）计费实例。
type DiscoveredCloudInstance struct {
	Endpoint       string  `json:"endpoint" doc:"云端真实运行时端点标识"`
	GPUType        string  `json:"gpu_type" doc:"识别到的显卡型号档位"`
	VRAMTotalGB    float64 `json:"vram_total_gb" doc:"显卡总显存容量（GB）"`
	CUPerHour      float64 `json:"cu_per_hour" doc:"每小时算力消耗速率（CU/h）"`
	Region         string  `json:"region,omitempty" doc:"推断的云端机房地区标签"`
	CLISessionName string  `json:"cli_session_name,omitempty" doc:"关联的官方命令行会话名称"`
}

// AccountVerificationGroup 描述按账号聚合的未定位云端实例全自动核对状态、进度与可操作实例清单。
type AccountVerificationGroup struct {
	AccountID           string                    `json:"account_id" doc:"所属谷歌账号编号"`
	AccountAlias        string                    `json:"account_alias,omitempty" doc:"所属账号别名（不含邮箱）"`
	Status              string                    `json:"status" doc:"自动核对状态：in_flight/verifying/found_running/resolved_clear/resolved_adopted/resolved_stopped/verify_error/needs_attention"`
	NoticeCount         int                       `json:"notice_count" doc:"本账号合并的待核对或已核对线索条数"`
	NoticeIDs           []string                  `json:"notice_ids,omitempty" doc:"关联的未定位提示编号列表"`
	Items               []UnlocatedWinner         `json:"items,omitempty" doc:"可展开查看的未定位线索明细"`
	ChecksCompleted     int                       `json:"checks_completed" doc:"当前已连续完成的核对次数"`
	ChecksRequired      int                       `json:"checks_required" doc:"确认无扣费所需的目标核对次数"`
	LastVerifiedAt      *string                   `json:"last_verified_at,omitempty" doc:"最近一次云端自动核对完成时间（UTC）"`
	NextRetryAt         *string                   `json:"next_retry_at,omitempty" doc:"下一次计划自动复核时间（UTC）"`
	VerifyError         string                    `json:"verify_error,omitempty" doc:"最近一次核对失败的脱敏中文原因"`
	Summary             string                    `json:"summary" doc:"面向用户的明确简体中文核对结论"`
	DiscoveredInstances []DiscoveredCloudInstance `json:"discovered_instances,omitempty" doc:"核对查明的真实云端运行中实例列表"`
}

// CloudVerifyStopInstanceRequest 对自动核对定位到的云端运行实例执行一键停机止费的请求体。
type CloudVerifyStopInstanceRequest struct {
	Endpoint       string `json:"endpoint" minLength:"1" maxLength:"201" doc:"需要停机止费的云端真实端点标识"`
	CLISessionName string `json:"cli_session_name,omitempty" maxLength:"128" doc:"可选的官方命令行会话名称"`
}

// CloudVerifyStopInstanceResult 一键停机止费回执及该账号最新核对分组状态。
type CloudVerifyStopInstanceResult struct {
	OK              bool                     `json:"ok" doc:"是否已确认停机止费"`
	VerifiedStopped bool                     `json:"verified_stopped" doc:"是否已通过停费二次复核确认"`
	Endpoint        string                   `json:"endpoint" doc:"已停机的云端真实端点标识"`
	Message         string                   `json:"message" doc:"简体中文操作回执"`
	Group           AccountVerificationGroup `json:"group" doc:"操作完成后该账号的最新自动核对状态"`
}

// CloudVerifyAdoptInstanceRequest 将自动核对定位到的云端运行实例一键纳管进显卡池的请求体。
type CloudVerifyAdoptInstanceRequest struct {
	Endpoint string `json:"endpoint" minLength:"1" maxLength:"201" doc:"需要纳管进显卡池的云端真实端点标识"`
}

// CloudVerifyAdoptInstanceResult 一键纳管进显卡池回执及该账号最新核对分组状态。
type CloudVerifyAdoptInstanceResult struct {
	OK       bool                     `json:"ok" doc:"是否成功纳管进显卡池"`
	NodeID   string                   `json:"node_id" doc:"新登记或已在池中的算力节点编号"`
	Endpoint string                   `json:"endpoint" doc:"已纳管的云端真实端点标识"`
	Message  string                   `json:"message" doc:"简体中文操作回执"`
	Group    AccountVerificationGroup `json:"group" doc:"操作完成后该账号的最新自动核对状态"`
}

// RoundFloat 按指定小数位四舍五入。
func RoundFloat(val float64, decimals int) float64 {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0
	}
	pow := math.Pow(10, float64(decimals))
	return math.Round(val*pow) / pow
}

// CalcVRAMPercent 安全计算显存占用百分比（防除零并夹紧至 0~100）。
func CalcVRAMPercent(usedGB, totalGB float64) float64 {
	if totalGB <= 0 || usedGB <= 0 {
		return 0
	}
	pct := (usedGB / totalGB) * 100.0
	if pct > 100 {
		pct = 100
	}
	return RoundFloat(pct, 1)
}

var (
	redactProxySchemeCredRe = regexp.MustCompile(`(?i)\b((?:vless|vmess|trojan|ss|hysteria2|hy2|tuic)://)((?:\[已脱敏\]|[^\s"'<>` + "`" + `)\]}])+)@`)
	redactHeaderAuthRe      = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|x-colab-runtime-proxy-token|x-goog-colab-token)\s*[:=]\s*(?:"(?:\\.|[^"\\\r\n])*"|'(?:\\.|[^'\\\r\n])*'|(?:(?:bearer|basic|token)\s+)?[^\s,;"']+)`)
	redactGoogleAPIKeyRe    = regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{20,}\b`)
	redactWinPathRe         = regexp.MustCompile(`(?i)\b[A-Z]:\\[^\s"'<>|]+`)
	redactPosixPathRe       = regexp.MustCompile(`/(?:opt|home|root|etc|var|srv|tmp|Users)/[^\s"'<>|]+`)
)

// SanitizeLogError 对保活、释放或远端观测异常文案执行统一强脱敏：
// 先复用 core.RedactSecrets 统一脱敏引擎覆盖主流令牌/JWT/带密连接串/查询参/Cookie/鉴权头，
// 再叠加 Google 接口密钥、代理专用协议带密串、引号鉴权头与宿主机路径脱敏，最后按字符（rune）截断。
func SanitizeLogError(raw string, maxLen int) string {
	clean := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "\r", " "), "\n", " "))
	if clean == "" {
		return ""
	}
	clean = core.RedactSecrets(clean)
	clean = redactProxySchemeCredRe.ReplaceAllString(clean, "${1}[已脱敏]@")
	clean = redactHeaderAuthRe.ReplaceAllString(clean, "$1: [已脱敏]")
	clean = redactGoogleAPIKeyRe.ReplaceAllString(clean, "[已脱敏]")
	clean = redactWinPathRe.ReplaceAllString(clean, "<本地路径已隐藏>")
	clean = redactPosixPathRe.ReplaceAllString(clean, "<本地路径已隐藏>")
	if maxLen > 0 {
		r := []rune(clean)
		if len(r) > maxLen {
			return strings.TrimSpace(string(r[:maxLen])) + "…"
		}
	}
	return clean
}
