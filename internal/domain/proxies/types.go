// 包 proxies 实现星穹算力台二代的多国家代理订阅加密托管、并发测活、区域优选拨号与 OpenAPI 接口。
package proxies

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

const (
	// MaxTotalSubscriptions 限制最多同时托管的订阅源数量。
	MaxTotalSubscriptions = 30
	// DefaultTestConcurrency 为批量测活默认并发协程上限。
	DefaultTestConcurrency = 8
	// DefaultTestTimeout 为单节点测活默认超时时间。
	DefaultTestTimeout = 10 * time.Second
)

var (
	// ErrInvalidInput 表示请求参数不合法或被安全拦截。
	ErrInvalidInput = errors.New("请求参数不合法")
	// ErrNotFound 表示指定的订阅源或代理节点不存在。
	ErrNotFound = errors.New("指定资源不存在")
	// ErrLimitExceeded 表示订阅源数量超过系统安全上限。
	ErrLimitExceeded = errors.New("已达到系统数量上限")
	// ErrConflict 表示目标代理订阅源已存在（重复导入拦截）。
	ErrConflict       = errors.New("代理订阅源已存在")
	errSyncSuperseded = errors.New("订阅已移除或已开始新的同步，本次结果已忽略")
	// ErrNoAvailableNode 表示指定地区暂无可用的已启用代理节点。
	ErrNoAvailableNode = errors.New("指定地区暂无可用的代理节点")
)

// ServiceOption 控制代理池服务的测试注入与运行期选项。
type ServiceOption func(*serviceConfig)

type serviceConfig struct {
	testTargetURL string
	fetchOpts     proxycore.FetchOptions
	dialerOpts    []proxycore.DialerOption
	concurrency   int
	hostPublicIPs []string
	hostResolver  func(ctx context.Context, host string) ([]netip.Addr, error)
}

// WithHostPublicIPs 注入服务器自身公网出口地址（供离线单测验证本机同出口自环代理识别与去重）。
func WithHostPublicIPs(ips ...string) ServiceOption {
	return func(c *serviceConfig) {
		c.hostPublicIPs = append([]string(nil), ips...)
	}
}

// WithHostResolver 注入代理域名解析器（供离线单测验证域名代理指向宿主机自身公网地址的自环识别）。
func WithHostResolver(fn func(ctx context.Context, host string) ([]netip.Addr, error)) ServiceOption {
	return func(c *serviceConfig) { c.hostResolver = fn }
}

// WithTestTargetURL 覆盖默认谷歌测活地址（供离线单元测试指向本地 httptest 服务）。
func WithTestTargetURL(targetURL string) ServiceOption {
	return func(c *serviceConfig) { c.testTargetURL = targetURL }
}

// WithFetchOptions 覆盖远程订阅拉取参数（供离线单元测试注入本地拉取与自定义 DNS 解析器）。
func WithFetchOptions(opts proxycore.FetchOptions) ServiceOption {
	return func(c *serviceConfig) { c.fetchOpts = opts }
}

// WithDialerOptions 附加原生拨号器构造选项（供离线单元测试放行本地模拟代理与本地目标）。
func WithDialerOptions(opts ...proxycore.DialerOption) ServiceOption {
	return func(c *serviceConfig) { c.dialerOpts = append(c.dialerOpts, opts...) }
}

// WithTestConcurrency 设置并发测活协程上限。
func WithTestConcurrency(n int) ServiceOption {
	return func(c *serviceConfig) {
		if n > 0 {
			c.concurrency = n
		}
	}
}

// SubscriptionOut 为对外脱敏展示的代理订阅源信息（严禁返回加密原文或明文链接令牌）。
type SubscriptionOut struct {
	ID               string  `json:"id" doc:"订阅源唯一标识"`
	Name             string  `json:"name" doc:"订阅源名称"`
	SourceType       string  `json:"source_type" doc:"订阅来源类型（url 或 content）"`
	URLMasked        string  `json:"url_masked" doc:"脱敏后的订阅链接展示"`
	NodeCount        int     `json:"node_count" doc:"该订阅下的代理节点总数"`
	RegionCount      int     `json:"region_count" doc:"覆盖国家或地区数量"`
	HealthyNodeCount int     `json:"healthy_node_count" doc:"最近测活通过的健康节点数量"`
	Enabled          bool    `json:"enabled" doc:"是否启用"`
	LastSyncedAt     *string `json:"last_synced_at,omitempty" doc:"最近一次同步时间（UTC）"`
	LastError        *string `json:"last_error,omitempty" doc:"最近一次同步失败的脱敏错误说明"`
	CreatedAt        string  `json:"created_at" doc:"创建时间"`
	UpdatedAt        string  `json:"updated_at" doc:"更新时间"`
}

// NodeOut 为对外脱敏展示的单个代理节点信息（严禁回传密码/UUID/明文主机）。
type NodeOut struct {
	ID               string `json:"id" doc:"代理节点唯一标识"`
	SubscriptionID   string `json:"subscription_id" doc:"所属订阅源标识"`
	Name             string `json:"name" doc:"节点展示名称"`
	Protocol         string `json:"protocol" doc:"代理协议类型"`
	RegionCode       string `json:"region_code" doc:"国家或地区代码"`
	RegionLabel      string `json:"region_label" doc:"国家或地区中文名称"`
	RegionFlag       string `json:"region_flag" doc:"国旗图标"`
	ColabRecommended bool   `json:"colab_recommended" doc:"是否为谷歌 Colab 推荐出口地区"`
	ServerMasked     string `json:"server_masked" doc:"脱敏后的服务器地址"`
	serverRaw        string
	Port             int     `json:"port" doc:"节点主端口"`
	Enabled          bool    `json:"enabled" doc:"是否启用"`
	SelfLoop         bool    `json:"self_loop,omitempty" doc:"该代理出口是否指向服务器本机相同公网地址（开启直连时会与本机直连重复）"`
	LatencyMs        *int    `json:"latency_ms,omitempty" doc:"最近一次测活延迟（毫秒）"`
	LastTestOK       *bool   `json:"last_test_ok,omitempty" doc:"最近一次测活是否连通"`
	LastTestedAt     *string `json:"last_tested_at,omitempty" doc:"最近测活时间（UTC）"`
	LastError        *string `json:"last_error,omitempty" doc:"最近测活失败的脱敏原因"`
	CreatedAt        string  `json:"created_at" doc:"创建时间"`
	UpdatedAt        string  `json:"updated_at" doc:"更新时间"`
}

// RegionSummaryOut 为按国家/地区聚合的出口健康概览。
type RegionSummaryOut struct {
	RegionCode       string  `json:"region_code" doc:"国家或地区代码"`
	RegionLabel      string  `json:"region_label" doc:"国家或地区中文名称"`
	RegionFlag       string  `json:"region_flag" doc:"国旗图标"`
	ColabRecommended bool    `json:"colab_recommended" doc:"是否为谷歌 Colab 推荐出口地区"`
	TotalNodes       int     `json:"total_nodes" doc:"该地区节点总数"`
	EnabledNodes     int     `json:"enabled_nodes" doc:"该地区已启用节点数"`
	HealthyNodes     int     `json:"healthy_nodes" doc:"该地区最近测活可用节点数"`
	BestLatencyMs    *int    `json:"best_latency_ms,omitempty" doc:"该地区最优健康节点延迟（毫秒）"`
	SelfLoopOnly     bool    `json:"self_loop_only,omitempty" doc:"该地区可用节点是否全部指向服务器本机出口（开启本机直连时将自动去重）"`
	HasStaleTest     bool    `json:"has_stale_test,omitempty" doc:"该地区可用节点最近测速是否超过 24 小时或尚未测速"`
	LatestTestedAt   *string `json:"latest_tested_at,omitempty" doc:"该地区可用节点最近一次测活时间（UTC）"`
}

// OverviewOut 为代理池全景概览响应结构。
type OverviewOut struct {
	EngineAvailable    bool               `json:"engine_available" doc:"原生内嵌代理内核是否就绪"`
	EngineName         string             `json:"engine_name" doc:"内嵌代理内核名称"`
	EngineVersion      string             `json:"engine_version" doc:"内嵌代理内核版本"`
	QUICEnabled        bool               `json:"quic_enabled" doc:"是否启用 QUIC 协议标签（支持 Hysteria2/TUIC）"`
	UTLSEnabled        bool               `json:"utls_enabled" doc:"是否启用 uTLS 指纹伪装标签"`
	TotalSubscriptions int                `json:"total_subscriptions" doc:"托管订阅源总数"`
	TotalNodes         int                `json:"total_nodes" doc:"托管代理节点总数"`
	EnabledNodes       int                `json:"enabled_nodes" doc:"已启用代理节点数"`
	HealthyNodes       int                `json:"healthy_nodes" doc:"最近测活可用节点数"`
	Subscriptions      []SubscriptionOut  `json:"subscriptions" doc:"订阅源列表"`
	Regions            []RegionSummaryOut `json:"regions" doc:"按国家或地区聚合的出口汇总"`
	Nodes              []NodeOut          `json:"nodes" doc:"代理节点列表"`
}

// CreateSubscriptionInput 为新增订阅源（支持远程 URL 或直接粘贴节点文本）的业务入参。
type CreateSubscriptionInput struct {
	Name       string `json:"name,omitempty" maxLength:"80" doc:"自定义订阅名称（留空则自动识别）"`
	URL        string `json:"url,omitempty" maxLength:"2048" doc:"远程机场订阅链接（仅限公网 http/https，严防内网探测）"`
	RawContent string `json:"raw_content,omitempty" doc:"直接粘贴的订阅正文（兼容 Clash YAML、Base64、分享链接、sing-box/Xray JSON）"`
	Content    string `json:"content,omitempty" doc:"raw_content 兼容别名字段"`
	AutoTest   bool   `json:"auto_test,omitempty" doc:"导入后是否自动触发一次批量连通性测活"`
}

// CreateSubscriptionResult 汇总一次订阅导入的结果与跳过统计。
type CreateSubscriptionResult struct {
	Subscription           SubscriptionOut `json:"subscription" doc:"新创建的订阅源信息"`
	DetectedFormat         string          `json:"detected_format" doc:"识别出的订阅格式代码"`
	DetectedFormatLabel    string          `json:"detected_format_label" doc:"识别出的订阅格式中文说明"`
	ImportedNodes          int             `json:"imported_nodes" doc:"成功入库的合法公网节点数"`
	SkippedTotal           int             `json:"skipped_total" doc:"被自动过滤或拦截的条目总数"`
	SkippedVLESSEncryption int             `json:"skipped_vless_encryption" doc:"因不支持 VLESS 后量子加密而拦截的条数"`
	Message                string          `json:"message" doc:"中文导入回执"`
}

// NodeFilter 控制节点列表查询的筛选条件。
type NodeFilter struct {
	SubscriptionID string
	RegionCode     string
	Protocol       string
	EnabledOnly    bool
	HealthyOnly    bool
}

// UpdateNodeInput 为更新单个代理节点启停或展示名称的入参。
type UpdateNodeInput struct {
	Enabled *bool   `json:"enabled,omitempty" doc:"是否启用该代理节点"`
	Name    *string `json:"name,omitempty" maxLength:"120" doc:"可选重命名后的节点展示名称"`
}

// TestNodesInput 为批量连通性测活的筛选与超时参数。
type TestNodesInput struct {
	NodeIDs        []string `json:"node_ids,omitempty" doc:"指定要测活的节点标识列表（留空则测全部启用节点）"`
	RegionCodes    []string `json:"region_codes,omitempty" doc:"按国家/地区代码筛选测活目标"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty" minimum:"1" maximum:"60" doc:"单节点测活超时秒数（默认 10 秒）"`
}

// NodeProbeItem 描述单个节点本次测活的详细结果。
type NodeProbeItem struct {
	NodeID     string  `json:"node_id" doc:"节点标识"`
	NodeName   string  `json:"node_name" doc:"节点名称"`
	RegionCode string  `json:"region_code" doc:"地区代码"`
	OK         bool    `json:"ok" doc:"本次测活是否连通"`
	LatencyMs  *int    `json:"latency_ms,omitempty" doc:"探测延迟（毫秒）"`
	Error      *string `json:"error,omitempty" doc:"失败原因脱敏诊断"`
}

// TestNodesResult 汇总批量测活的整体结果与逐节点明细。
type TestNodesResult struct {
	Tested    int                `json:"tested" doc:"本次参与测活的节点总数"`
	Healthy   int                `json:"healthy" doc:"测活通过节点数"`
	Failed    int                `json:"failed" doc:"测活失败节点数"`
	Cancelled int                `json:"cancelled,omitempty" doc:"因上下文取消而未落库的节点数"`
	Message   string             `json:"message" doc:"中文测活汇总文案"`
	Results   []NodeProbeItem    `json:"results" doc:"逐节点测活结果明细"`
	Regions   []RegionSummaryOut `json:"regions" doc:"刷新后的按地区汇总"`
}
