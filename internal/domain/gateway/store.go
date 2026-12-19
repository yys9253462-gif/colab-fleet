// 包 gateway 的核心服务定义、网关密钥哈希托管、作用域校验与每分钟滑动窗口限流实现。
package gateway

import (
	"context"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"golang.org/x/sync/singleflight"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type circuitState struct {
	failures      int
	openUntil     time.Time
	lastFailureAt time.Time
	lastErrText   string
	openEpoch     uint64
	halfOpen      bool
	probeInFlight bool
	probeDeadline time.Time
	probeEpoch    uint64
}

const rpmShardCount = 32

// rpmRingBuffer 为单把密钥维护 O(1) 零分配的 1 分钟滑动窗口环形缓冲区（存 UnixNano）。
type rpmRingBuffer struct {
	buf   []int64
	head  int
	count int
}

type rpmShard struct {
	mu        sync.Mutex
	windows   map[string]*rpmRingBuffer
	lastSweep time.Time
}

type nodeLatencyCacheEntry struct {
	values    map[string]float64
	fetchedAt time.Time
}

const (
	defaultLastUsedWriteInterval        = 60 * time.Second
	defaultConfigCacheTTL               = 15 * time.Second
	defaultLatencyCacheTTL              = 20 * time.Second
	rpmWindowSweepInterval              = 60 * time.Second
	rpmWindowHighWatermarkSweepInterval = 5 * time.Second
	rpmWindowHighWatermark              = 128
)

// Option 定义构造网关服务时的可选扩展项。
type Option func(*Service)

// WithStreamHeaderTimeout 覆盖流式对话首响头超时时长（默认跟随网关 timeout_seconds）。
func WithStreamHeaderTimeout(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.streamHeaderTimeout = d
		}
	}
}

// WithStreamIdleTimeout 覆盖流式对话逐帧空闲超时时长（默认跟随网关 timeout_seconds）。
func WithStreamIdleTimeout(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.streamIdleTimeout = d
		}
	}
}

// WithLastUsedWriteInterval 覆盖密钥 last_used_at 写库节流间隔（默认 60 秒）。
func WithLastUsedWriteInterval(d time.Duration) Option {
	return func(s *Service) {
		if d >= 0 {
			s.lastUsedInterval = d
		}
	}
}

// WithHTTPClient 注入自定义 HTTP 客户端（用于测试桩、连接池调优或代理拨号）。
func WithHTTPClient(client *http.Client) Option {
	return func(s *Service) {
		if client != nil {
			copied := *client
			if copied.Transport == nil {
				copied.Transport = s.httpClient.Transport
			}
			copied.CheckRedirect = rejectUpstreamRedirect
			s.httpClient = &copied
		}
	}
}

// WithDefaultMode 设置当 system_settings 未显式配置 mode 时的默认运行模式。
func WithDefaultMode(mode core.RuntimeMode) Option {
	return func(s *Service) {
		if mode == core.ModeLive || mode == core.ModeSimulation {
			s.defaultMode = mode
		}
	}
}

// WithEndpointResolver 注入可选的上游端点解析器（如 Colab 隧道映射）。
func WithEndpointResolver(resolver EndpointResolver) Option {
	return func(s *Service) {
		s.resolver = resolver
	}
}

// WithDeploymentEndpointResolver 注入按精确部署编号路由的上游端点解析器（优先级高于通用节点解析器）。
func WithDeploymentEndpointResolver(resolver DeploymentEndpointResolver) Option {
	return func(s *Service) {
		s.deploymentResolver = resolver
	}
}

// KeyCipher 定义网关接口密钥静态加密落盘与管理员态按需解密所需的最小加解密契约（*core.Vault 天然满足）。
type KeyCipher interface {
	Encrypt(plaintext string) (string, error)
	Decrypt(ciphertext string) (string, error)
}

// WithSharedRateCounter 注入跨实例共享的限速计数（多副本网关共用每把密钥的每分钟额度）；为空时仅进程内计数。
func WithSharedRateCounter(c bus.SharedRateCounter) Option {
	return func(s *Service) {
		s.sharedRate = c
	}
}

// WithVault 注入主加密保险箱，用于以 AES-256-GCM 静态加密落盘网关密钥并在管理员控制面按需解密回显。
func WithVault(vault *core.Vault) Option {
	return func(s *Service) {
		if vault != nil {
			s.cipher = vault
		}
	}
}

// WithKeyCipher 注入自定义静态加解密实现（便于单测替换或隔离校验）。
func WithKeyCipher(cipher KeyCipher) Option {
	return func(s *Service) {
		if cipher != nil {
			s.cipher = cipher
		}
	}
}

// Service 承载统一多协议大模型网关全部控制面与数据面状态。
type Service struct {
	store               *db.Store
	cipher              KeyCipher
	httpClient          *http.Client
	defaultMode         core.RuntimeMode
	resolver            EndpointResolver
	deploymentResolver  DeploymentEndpointResolver
	streamHeaderTimeout time.Duration
	streamIdleTimeout   time.Duration
	lastUsedInterval    time.Duration

	rrCursor           atomic.Uint64
	inflight           sync.Map // map[string]*inFlightCounterEntry：热路径无锁记录各节点实时在途请求数
	lastStalePruneUnix atomic.Int64

	circuitMu             sync.RWMutex
	circuits              map[string]*circuitState
	circuitGlobalEpoch    uint64
	circuitNodeResetEpoch map[string]uint64
	circuitOpenEpoch      map[string]uint64

	rpmMu           sync.Mutex
	rpmShards       [rpmShardCount]rpmShard
	voiceCache      voiceCache
	voiceLoraDir    string
	loraPusher      LoraPusher
	voiceFlights    singleflight.Group
	pushMu          sync.Mutex
	pushing         map[string]bool
	logWriter       *requestLogWriter
	syncDroppedLogs atomic.Int64
	sharedRate      bus.SharedRateCounter
	// sharedRateDownUntil 共享计数失败后的冷却截止时间（UnixNano），冷却期内直接走进程内计数，避免每个请求都等满超时。
	sharedRateDownUntil atomic.Int64
	sharedRateProbing   atomic.Bool
	sharedRateLastWarn  atomic.Int64
	rpmWindows          map[string][]time.Time
	rpmLastSweep        time.Time

	lastUsedMu    sync.Mutex
	lastUsedAt    map[string]time.Time
	lastUsedDirty map[string]string

	cfgUpdateMu  sync.Mutex
	cfgMu        sync.RWMutex
	cachedCfg    GatewayConfig
	cachedCfgAt  time.Time
	hasCachedCfg bool
	cfgVersion   uint64

	latencyMu      sync.RWMutex
	latencyCache   map[string]nodeLatencyCacheEntry
	latencyVersion uint64
	latencyFlights singleflight.Group

	callbackMu      sync.RWMutex
	onConfigUpdated func()
	onCircuitReset  func(nodeID string)
}

// SetOnConfigUpdated 注册网关配置更新成功后的可选集群广播回调。
func (s *Service) SetOnConfigUpdated(fn func()) {
	s.callbackMu.Lock()
	s.onConfigUpdated = fn
	s.callbackMu.Unlock()
}

// SetOnCircuitReset 注册网关手动复位熔断后的可选集群广播回调。
func (s *Service) SetOnCircuitReset(fn func(nodeID string)) {
	s.callbackMu.Lock()
	s.onCircuitReset = fn
	s.callbackMu.Unlock()
}

// rejectUpstreamRedirect 严格禁止上游推理节点返回 301/302/307/308 跳转，防止异常上游诱导网关访问云元数据或本机内网。
func rejectUpstreamRedirect(_ *http.Request, _ []*http.Request) error {
	return ErrUpstreamRedirectBlocked
}

// NewService 初始化网关领域服务，内置高并发连接池（MaxIdleConns=128, MaxIdleConnsPerHost=32）并禁用环境代理与出站重定向防 SSRF。
func NewService(store *db.Store, opts ...Option) *Service {
	transport := &http.Transport{
		DialContext:         colab.NewServiceDialer(10 * time.Second),
		Proxy:               nil,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	s := &Service{
		store: store,
		httpClient: &http.Client{
			Transport:     transport,
			CheckRedirect: rejectUpstreamRedirect,
		},
		defaultMode:           core.ModeLive,
		lastUsedInterval:      defaultLastUsedWriteInterval,
		circuits:              make(map[string]*circuitState),
		circuitNodeResetEpoch: make(map[string]uint64),
		circuitOpenEpoch:      make(map[string]uint64),
		rpmWindows:            make(map[string][]time.Time),
		lastUsedAt:            make(map[string]time.Time),
		lastUsedDirty:         make(map[string]string),
		latencyCache:          make(map[string]nodeLatencyCacheEntry),
	}
	for i := range s.rpmShards {
		s.rpmShards[i].windows = make(map[string]*rpmRingBuffer)
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// RuntimeMode 读取当前生效运行模式（统一经由读侧连接 Reader 查询，避免与单机唯一主写连接争用）。
// 注意：写/删类路径严禁依赖此方法的静默回退语义，须在写事务内调用 core.ReadRuntimeMode 核验读库错误。
func (s *Service) RuntimeMode(ctx context.Context) core.RuntimeMode {
	if binding, ok := ctx.Value(fixedBindingContextKey{}).(fixedBinding); ok {
		return core.RuntimeMode(binding.mode)
	}
	if s.store == nil || s.store.SQL == nil {
		return s.defaultMode
	}
	return core.ResolveRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
}
