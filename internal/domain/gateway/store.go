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

// depCircuitState 维护单个模型部署维度（deployment_id 或 node_id+端口）的独立熔断状态，避免一错连坐同卡其他健康模型。
type depCircuitState struct {
	nodeID string
	circuitState
}

// depSoftPenaltyEntry 记录部署发生近期 500/解析错误后的短期软降权退避窗口，避免 cache_aware 同题重试锁死在故障部署。
type depSoftPenaltyEntry struct {
	nodeID string
	until  time.Time
}

// dep500Streak 记录多候选场景下同一部署连续触发通用未知 HTTP 500 的次数。
type dep500Streak struct {
	nodeID string
	count  int
	lastAt time.Time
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
	defaultLastUsedWriteInterval         = 60 * time.Second
	defaultConfigCacheTTL                = 15 * time.Second
	defaultLatencyCacheTTL               = 20 * time.Second
	defaultDeploymentSoftPenaltyDuration = 30 * time.Second
	rpmWindowSweepInterval               = 60 * time.Second
	rpmWindowHighWatermarkSweepInterval  = 5 * time.Second
	rpmWindowHighWatermark               = 128

	// 大媒体响应并发与预占字节背压默认护栏（防止多路 64~128 MiB 图像/视频/音频响应叠加引发 OOM）。
	defaultMediaMaxInFlightBytes int64 = 384 << 20
	defaultMediaMaxInFlightCount       = 4
	mediaVideoReserveBytes       int64 = 128 << 20
	mediaImageAudioReserveBytes  int64 = 64 << 20
	defaultStreamNoDataTimeout         = 5 * time.Minute
	defaultStreamMinMaxDuration        = 2 * time.Hour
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
	store                *db.Store
	cipher               KeyCipher
	httpClient           *http.Client
	defaultMode          core.RuntimeMode
	resolver             EndpointResolver
	deploymentResolver   DeploymentEndpointResolver
	streamHeaderTimeout  time.Duration
	streamIdleTimeout    time.Duration
	streamNoDataTimeout  time.Duration
	streamMaxDuration    time.Duration
	promptEnhanceTimeout time.Duration
	lastUsedInterval     time.Duration

	mediaBudgetMu         sync.Mutex
	mediaInFlightBytes    int64
	mediaInFlightCount    int
	mediaMaxInFlightBytes int64
	mediaMaxInFlightCount int

	rrCursor           atomic.Uint64
	inflight           sync.Map // map[string]*inFlightCounterEntry：热路径无锁记录各节点实时在途请求数
	lastStalePruneUnix atomic.Int64

	circuitMu             sync.RWMutex
	circuits              map[string]*circuitState
	depCircuits           map[string]*depCircuitState
	depSoftPenalty        map[string]depSoftPenaltyEntry
	dep500Streaks         map[string]*dep500Streak
	circuitGlobalEpoch    uint64
	circuitNodeResetEpoch map[string]uint64
	circuitOpenEpoch      map[string]uint64
	circuitEpochUpdatedAt map[string]time.Time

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
	rpmNowFn            func() time.Time // 仅供离线时钟可控的滑动窗口对照回归使用；生产为空默认 time.Now()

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

	speedMu      sync.RWMutex
	speedCache   map[string]nodeLatencyCacheEntry
	speedVersion uint64
	speedFlights singleflight.Group

	callbackMu      sync.RWMutex
	onConfigUpdated func()
	onCircuitReset  func(nodeID string)

	// 生图与视频长任务异步队列/文件回传/确定性缓存 + 语音并发排队与 ASR/TTS 共卡调度护栏
	imageFiles *imageFileStore
	imageCache *imageResultCache
	imageJobs  *imageJobManager
	videoFiles *videoFileStore
	videoJobs  *videoJobManager
	audioSched *audioScheduler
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
		depCircuits:           make(map[string]*depCircuitState),
		depSoftPenalty:        make(map[string]depSoftPenaltyEntry),
		dep500Streaks:         make(map[string]*dep500Streak),
		circuitNodeResetEpoch: make(map[string]uint64),
		circuitOpenEpoch:      make(map[string]uint64),
		circuitEpochUpdatedAt: make(map[string]time.Time),
		rpmWindows:            make(map[string][]time.Time),
		lastUsedAt:            make(map[string]time.Time),
		lastUsedDirty:         make(map[string]string),
		latencyCache:          make(map[string]nodeLatencyCacheEntry),
		speedCache:            make(map[string]nodeLatencyCacheEntry),
		imageFiles:            newImageFileStore(defaultImageFileCacheMaxBytes, defaultImageFileTTL),
		imageCache:            newImageResultCache(defaultImageResultCacheMax, defaultImageResultCacheTTL),
		videoFiles:            newVideoFileStore(defaultVideoFileCacheMaxBytes, defaultVideoFileTTL),
		audioSched:            newAudioScheduler(defaultAudioNodeMaxConcurrent, defaultAudioCoresidentMax, defaultAudioQueueLimit),
	}
	s.imageJobs = newImageJobManager(s, defaultImageJobQueueMax, defaultImageJobWorkers)
	s.videoJobs = newVideoJobManager(s, defaultVideoJobQueueMax, defaultVideoJobWorkers)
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

// effectivePromptEnhanceTimeout 返回生图提示词扩词请求的短超时（默认 25 秒，单测可经字段覆写）。
func (s *Service) effectivePromptEnhanceTimeout() time.Duration {
	if s != nil && s.promptEnhanceTimeout > 0 {
		return s.promptEnhanceTimeout
	}
	return imagePromptEnhanceTimeout
}

// effectiveStreamNoDataTimeout 返回单条流式连接允许连续仅收到注释/空行而无有效 data 帧的最长宽限。
func (s *Service) effectiveStreamNoDataTimeout(idleTimeout time.Duration) time.Duration {
	if s != nil && s.streamNoDataTimeout > 0 {
		return s.streamNoDataTimeout
	}
	if idleTimeout > 0 && idleTimeout < defaultStreamNoDataTimeout {
		return idleTimeout
	}
	return defaultStreamNoDataTimeout
}

// effectiveStreamMaxDuration 返回单条流式对话连接的绝对总时长硬顶（默认取 max(4*idleTimeout, 2h)），防止慢速滴漏永久挂住节点与槽位。
func (s *Service) effectiveStreamMaxDuration(idleTimeout time.Duration) time.Duration {
	if s != nil && s.streamMaxDuration > 0 {
		return s.streamMaxDuration
	}
	cand := 4 * idleTimeout
	if cand < defaultStreamMinMaxDuration {
		cand = defaultStreamMinMaxDuration
	}
	return cand
}

// acquireMediaResponseBudget 为大体积图像/视频/音频整包响应申请内存背压预算；超额时立刻返回 false 由外层返回 503 + Retry-After。
func (s *Service) acquireMediaResponseBudget(reserveBytes int64) (func(), bool) {
	if s == nil {
		return func() {}, true
	}
	maxBytes := s.mediaMaxInFlightBytes
	if maxBytes <= 0 {
		maxBytes = defaultMediaMaxInFlightBytes
	}
	maxCount := s.mediaMaxInFlightCount
	if maxCount <= 0 {
		maxCount = defaultMediaMaxInFlightCount
	}
	if reserveBytes <= 0 {
		reserveBytes = mediaImageAudioReserveBytes
	}
	if reserveBytes > maxBytes {
		reserveBytes = maxBytes
	}

	s.mediaBudgetMu.Lock()
	if s.mediaInFlightCount >= maxCount || s.mediaInFlightBytes+reserveBytes > maxBytes {
		s.mediaBudgetMu.Unlock()
		return nil, false
	}
	s.mediaInFlightCount++
	s.mediaInFlightBytes += reserveBytes
	s.mediaBudgetMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mediaBudgetMu.Lock()
			if s.mediaInFlightCount > 0 {
				s.mediaInFlightCount--
			}
			s.mediaInFlightBytes -= reserveBytes
			if s.mediaInFlightBytes < 0 {
				s.mediaInFlightBytes = 0
			}
			s.mediaBudgetMu.Unlock()
		})
	}, true
}

// Close 优雅停止后台异步生图队列工作协程与在途任务，避免停机或测试退出泄漏协程。
func (s *Service) Close() {
	_ = s.CloseWithContext(context.Background())
}

// CloseWithContext 在给定上下文预算内优雅停止异步生图与视频队列并清理磁盘临时视频缓存。
func (s *Service) CloseWithContext(ctx context.Context) error {
	if s == nil {
		return nil
	}
	var firstErr error
	if s.imageJobs != nil {
		if err := s.imageJobs.closeWithContext(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.videoJobs != nil {
		if err := s.videoJobs.closeWithContext(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.videoFiles != nil {
		s.videoFiles.close()
	}
	return firstErr
}

// RuntimeMode 读取当前生效运行模式（统一经由读侧连接 Reader 查询，避免与单机唯一主写连接争用）。
// 注意：写/删类路径严禁依赖此方法的静默回退语义，须在写事务内调用 core.ReadRuntimeMode 核验读库错误。
func (s *Service) RuntimeMode(ctx context.Context) core.RuntimeMode {
	if binding, ok := ctx.Value(fixedBindingContextKey{}).(fixedBinding); ok {
		return core.RuntimeMode(binding.mode)
	}
	if sampled, ok := ctx.Value(sampledModeContextKey{}).(core.RuntimeMode); ok && (sampled == core.ModeLive || sampled == core.ModeSimulation) {
		return sampled
	}
	if s.store == nil || s.store.SQL == nil {
		return s.defaultMode
	}
	return core.ResolveRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
}
