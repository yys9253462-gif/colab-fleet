// 包 gateway 的核心服务定义、网关密钥哈希托管、作用域校验与每分钟滑动窗口限流实现。
package gateway

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type circuitState struct {
	failures    int
	openUntil   time.Time
	lastErrText string
}

type nodeLatencyCacheEntry struct {
	values    map[string]float64
	fetchedAt time.Time
}

const (
	defaultLastUsedWriteInterval = 60 * time.Second
	defaultConfigCacheTTL        = 15 * time.Second
	defaultLatencyCacheTTL       = 20 * time.Second
	rpmWindowSweepInterval       = 60 * time.Second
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
			s.httpClient = client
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

	rrCursor atomic.Uint64

	circuitMu sync.RWMutex
	circuits  map[string]*circuitState

	rpmMu        sync.Mutex
	voiceCache   voiceCache
	voiceLoraDir string
	loraPusher   LoraPusher
	pushMu       sync.Mutex
	pushing      map[string]bool
	logWriter    *requestLogWriter
	sharedRate   bus.SharedRateCounter
	// sharedRateDownUntil 共享计数失败后的冷却截止时间（UnixNano），冷却期内直接走进程内计数，避免每个请求都等满超时。
	sharedRateDownUntil atomic.Int64
	rpmWindows          map[string][]time.Time
	rpmLastSweep        time.Time

	lastUsedMu sync.Mutex
	lastUsedAt map[string]time.Time

	cfgMu       sync.RWMutex
	cachedCfg   GatewayConfig
	cachedCfgAt time.Time

	latencyMu    sync.RWMutex
	latencyCache map[string]nodeLatencyCacheEntry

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
		defaultMode:      core.ModeLive,
		lastUsedInterval: defaultLastUsedWriteInterval,
		circuits:         make(map[string]*circuitState),
		rpmWindows:       make(map[string][]time.Time),
		lastUsedAt:       make(map[string]time.Time),
		latencyCache:     make(map[string]nodeLatencyCacheEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// RuntimeMode 读取当前生效运行模式（统一通过 core.ResolveRuntimeMode 优先 runtime_mode 兜底 mode）。
func (s *Service) RuntimeMode(ctx context.Context) core.RuntimeMode {
	if s.store == nil || s.store.SQL == nil {
		return s.defaultMode
	}
	return core.ResolveRuntimeMode(ctx, s.store.SQL, s.defaultMode)
}

// normalizeScopes 清洗并校验网关密钥作用域列表，默认签发全模态+MCP 作用域。
func normalizeScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return []string{"chat", "messages", "images", "videos", "audio", "embeddings", "mcp"}, nil
	}
	out := make([]string, 0, len(scopes))
	for _, sc := range scopes {
		clean := strings.ToLower(strings.TrimSpace(sc))
		if clean == "" {
			continue
		}
		if !validKeyScopes[clean] {
			return nil, fmt.Errorf("%w: 不支持的作用域「%s」", ErrInvalidRequest, clean)
		}
		if !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: 至少需要勾选一个有效作用域", ErrInvalidRequest)
	}
	return out, nil
}

// normalizeAllowedModels 清洗并去重模型白名单，返回非 nil 切片（空切片表示不限模型）。
func normalizeAllowedModels(models []string) ([]string, error) {
	out := make([]string, 0, len(models))
	if len(models) == 0 {
		return out, nil
	}
	seen := make(map[string]bool, len(models))
	for _, raw := range models {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			continue
		}
		if len(clean) > 200 {
			return nil, fmt.Errorf("%w: 模型白名单条目长度不能超过 200 字符", ErrInvalidRequest)
		}
		for _, r := range clean {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("%w: 模型白名单包含非法控制字符", ErrInvalidRequest)
			}
		}
		low := strings.ToLower(clean)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, clean)
		if len(out) > 200 {
			return nil, fmt.Errorf("%w: 单个密钥的模型白名单最多允许 200 项", ErrInvalidRequest)
		}
	}
	return out, nil
}

// normalizeExpiresAt 校验并归一化 RFC3339 过期时间为 UTC 标准串（空串表示永不过期）。
func normalizeExpiresAt(raw string) (string, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "", nil
	}
	parsed, err := time.Parse(time.RFC3339, clean)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339Nano, clean)
		if err != nil {
			return "", fmt.Errorf("%w: expires_at 必须是合法的 RFC3339 时间格式（如 2026-12-31T23:59:59Z）", ErrInvalidRequest)
		}
	}
	return parsed.UTC().Format(time.RFC3339), nil
}

// isKeyExpiredAt 判断给定过期时间字符串在 now 时刻是否已过期（空串永不过期；不可解析的非空脏值按安全优先视为过期）。
func isKeyExpiredAt(expiresAt string, now time.Time) bool {
	clean := strings.TrimSpace(expiresAt)
	if clean == "" {
		return false
	}
	parsed, err := time.Parse(time.RFC3339, clean)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339Nano, clean)
		if err != nil {
			return true
		}
	}
	return !now.Before(parsed)
}

func parseAllowedModelsJSON(raw string) []string {
	out := make([]string, 0)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var parsed []string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || len(parsed) == 0 {
		return out
	}
	clean, err := normalizeAllowedModels(parsed)
	if err != nil {
		return out
	}
	return clean
}

// allowedModelMatches 判断目标模型是否命中单条白名单规则（双全名带组织前缀时严格要求全名一致，杜绝跨组织冒名越权）。
func allowedModelMatches(allowed, target string) bool {
	a := strings.TrimSpace(allowed)
	t := strings.TrimSpace(target)
	if a == "" || t == "" {
		return false
	}
	if strings.EqualFold(a, t) {
		return true
	}
	if strings.Contains(a, "/") && strings.Contains(t, "/") {
		return false
	}
	return modelNameMatchLevel(a, t) > 0
}

// keyAllowsModelName 判断密钥的模型白名单是否放行目标模型（空白名单表示放行全部模型）。
func keyAllowsModelName(allowedModels []string, modelName string) bool {
	if len(allowedModels) == 0 {
		return true
	}
	for _, allowed := range allowedModels {
		if allowedModelMatches(allowed, modelName) {
			return true
		}
	}
	return false
}

func expiresAtSQLArg(expiresAt string) any {
	if strings.TrimSpace(expiresAt) == "" {
		return nil
	}
	return expiresAt
}

func (s *Service) encryptKeyPlaintext(rawKey string) (string, error) {
	if s.cipher == nil || strings.TrimSpace(rawKey) == "" {
		return "", nil
	}
	enc, err := s.cipher.Encrypt(rawKey)
	if err != nil {
		return "", fmt.Errorf("加密网关接口密钥失败: %w", err)
	}
	return enc, nil
}

// decryptKeyCiphertext 解密回显网关密钥明文，并校验明文哈希与入库 key_hash 一致：
// 密文未绑定所属行，若被替换成同一主密钥下的其他凭据密文，校验不通过即不回显，防止借密钥页明文泄露其他凭据。
func (s *Service) decryptKeyCiphertext(ciphertext, keyHash string) string {
	trimmed := strings.TrimSpace(ciphertext)
	if s.cipher == nil || trimmed == "" {
		return ""
	}
	plain, err := s.cipher.Decrypt(trimmed)
	if err != nil {
		return ""
	}
	plain = strings.TrimSpace(plain)
	if plain == "" || subtle.ConstantTimeCompare([]byte(core.HashToken(plain)), []byte(strings.TrimSpace(keyHash))) != 1 {
		return ""
	}
	return plain
}

// ListKeys 列出全部网关密钥元数据（管理员态下对已加密存储的密钥解密回填 RawKey；历史未加密存量密钥留空回退前缀）。
func (s *Service) ListKeys(ctx context.Context) ([]GatewayKey, error) {
	rows, err := s.store.SQL.QueryContext(
		ctx,
		`SELECT id, name, key_prefix, key_hash, COALESCE(key_encrypted, ''), scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("查询网关密钥列表失败: %w", err)
	}
	defer rows.Close()

	nowUTC := time.Now().UTC()
	items := make([]GatewayKey, 0)
	for rows.Next() {
		var item GatewayKey
		var keyHash, keyEnc, scopesJSON, allowedJSON string
		var enabled int
		if scanErr := rows.Scan(
			&item.ID, &item.Name, &item.KeyPrefix, &keyHash, &keyEnc, &scopesJSON,
			&allowedJSON, &item.ExpiresAt,
			&item.RateLimitRPM, &enabled, &item.LastUsedAt, &item.CreatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		item.RawKey = s.decryptKeyCiphertext(keyEnc, keyHash)
		item.Enabled = enabled != 0
		_ = json.Unmarshal([]byte(scopesJSON), &item.Scopes)
		if item.Scopes == nil {
			item.Scopes = []string{}
		}
		item.AllowedModels = parseAllowedModelsJSON(allowedJSON)
		item.IsExpired = isKeyExpiredAt(item.ExpiresAt, nowUTC)
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetKey 按编号查询单个网关密钥信息（管理员态下解密回填 RawKey，历史未加密密钥留空回退前缀）。
func (s *Service) GetKey(ctx context.Context, id string) (GatewayKey, error) {
	cleanID := strings.TrimSpace(id)
	var item GatewayKey
	var keyHash, keyEnc, scopesJSON, allowedJSON string
	var enabled int
	err := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT id, name, key_prefix, key_hash, COALESCE(key_encrypted, ''), scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys WHERE id = ?`,
		cleanID,
	).Scan(
		&item.ID, &item.Name, &item.KeyPrefix, &keyHash, &keyEnc, &scopesJSON,
		&allowedJSON, &item.ExpiresAt,
		&item.RateLimitRPM, &enabled, &item.LastUsedAt, &item.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKey{}, ErrKeyNotFound
	}
	if err != nil {
		return GatewayKey{}, err
	}
	item.RawKey = s.decryptKeyCiphertext(keyEnc, keyHash)
	item.Enabled = enabled != 0
	_ = json.Unmarshal([]byte(scopesJSON), &item.Scopes)
	if item.Scopes == nil {
		item.Scopes = []string{}
	}
	item.AllowedModels = parseAllowedModelsJSON(allowedJSON)
	item.IsExpired = isKeyExpiredAt(item.ExpiresAt, time.Now().UTC())
	return item, nil
}

// CreateKey 签发新的 sk-nexus-... 密钥（支持模型白名单、过期时间与 mcp_read；数据库中存储 SHA-256 哈希与 AES-256-GCM 静态密文，绝不裸存明文）。
func (s *Service) CreateKey(ctx context.Context, in GatewayKeyCreateInput) (GatewayKeyCreateResult, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return GatewayKeyCreateResult{}, fmt.Errorf("%w: 密钥名称不能为空", ErrInvalidRequest)
	}
	scopes, err := normalizeScopes(in.Scopes)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	allowedModels, err := normalizeAllowedModels(in.AllowedModels)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	expiresAt, err := normalizeExpiresAt(in.ExpiresAt)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	rpm := in.RateLimitRPM
	if rpm <= 0 {
		rpm = 60
	}
	if rpm > 100000 {
		rpm = 100000
	}

	rawKey, keyHash, keyPrefix, err := core.GenerateGatewayAPIKey()
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("生成网关密钥失败: %w", err)
	}
	keyEnc, err := s.encryptKeyPlaintext(rawKey)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	keyID := "gwk-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	nowISO := core.UTCNowISO()
	scopesBytes, _ := json.Marshal(scopes)
	allowedBytes, _ := json.Marshal(allowedModels)

	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(
			ctx,
			`INSERT INTO gateway_keys (id, name, key_hash, key_prefix, key_encrypted, scopes_json, allowed_models_json, expires_at, rate_limit_rpm, enabled, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
			keyID, name, keyHash, keyPrefix, keyEnc, string(scopesBytes), string(allowedBytes), expiresAtSQLArg(expiresAt), rpm, nowISO,
		)
		return execErr
	})
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("持久化网关密钥失败: %w", err)
	}

	return GatewayKeyCreateResult{
		Key: GatewayKey{
			ID:            keyID,
			Name:          name,
			KeyPrefix:     keyPrefix,
			RawKey:        rawKey,
			Scopes:        scopes,
			AllowedModels: allowedModels,
			ExpiresAt:     expiresAt,
			IsExpired:     isKeyExpiredAt(expiresAt, time.Now().UTC()),
			RateLimitRPM:  rpm,
			Enabled:       true,
			CreatedAt:     nowISO,
		},
		RawKey: rawKey,
	}, nil
}

// UpdateKey 局部修改指定密钥的名称、作用域、模型白名单、过期时间、限速或启停状态。
func (s *Service) UpdateKey(ctx context.Context, id string, patch GatewayKeyPatchInput) (GatewayKey, error) {
	cleanID := strings.TrimSpace(id)
	var cur GatewayKey
	var keyHash, keyEnc, scopesJSON, allowedJSON string
	var enabled int
	err := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT id, name, key_prefix, key_hash, COALESCE(key_encrypted, ''), scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys WHERE id = ?`,
		cleanID,
	).Scan(&cur.ID, &cur.Name, &cur.KeyPrefix, &keyHash, &keyEnc, &scopesJSON, &allowedJSON, &cur.ExpiresAt, &cur.RateLimitRPM, &enabled, &cur.LastUsedAt, &cur.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKey{}, ErrKeyNotFound
	}
	if err != nil {
		return GatewayKey{}, err
	}
	cur.RawKey = s.decryptKeyCiphertext(keyEnc, keyHash)
	cur.Enabled = enabled != 0
	_ = json.Unmarshal([]byte(scopesJSON), &cur.Scopes)
	if cur.Scopes == nil {
		cur.Scopes = []string{}
	}
	cur.AllowedModels = parseAllowedModelsJSON(allowedJSON)

	if patch.Name != nil {
		nextName := strings.TrimSpace(*patch.Name)
		if nextName == "" {
			return GatewayKey{}, fmt.Errorf("%w: 密钥名称不能为空", ErrInvalidRequest)
		}
		cur.Name = nextName
	}
	if patch.Scopes != nil {
		nextScopes, scErr := normalizeScopes(patch.Scopes)
		if scErr != nil {
			return GatewayKey{}, scErr
		}
		cur.Scopes = nextScopes
	}
	if patch.AllowedModels != nil {
		nextAllowed, amErr := normalizeAllowedModels(*patch.AllowedModels)
		if amErr != nil {
			return GatewayKey{}, amErr
		}
		cur.AllowedModels = nextAllowed
	}
	if patch.ExpiresAt != nil {
		nextExp, expErr := normalizeExpiresAt(*patch.ExpiresAt)
		if expErr != nil {
			return GatewayKey{}, expErr
		}
		cur.ExpiresAt = nextExp
	}
	if patch.RateLimitRPM != nil {
		if *patch.RateLimitRPM < 1 || *patch.RateLimitRPM > 100000 {
			return GatewayKey{}, fmt.Errorf("%w: 每分钟限流范围需在 1~100000 之间", ErrInvalidRequest)
		}
		cur.RateLimitRPM = *patch.RateLimitRPM
	}
	if patch.Enabled != nil {
		cur.Enabled = *patch.Enabled
	}

	scopesBytes, _ := json.Marshal(cur.Scopes)
	allowedBytes, _ := json.Marshal(cur.AllowedModels)
	enabledInt := 0
	if cur.Enabled {
		enabledInt = 1
	}
	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(
			ctx,
			`UPDATE gateway_keys
			 SET name = ?, scopes_json = ?, allowed_models_json = ?, expires_at = ?, rate_limit_rpm = ?, enabled = ?
			 WHERE id = ?`,
			cur.Name, string(scopesBytes), string(allowedBytes), expiresAtSQLArg(cur.ExpiresAt), cur.RateLimitRPM, enabledInt, cur.ID,
		)
		return execErr
	})
	if err != nil {
		return GatewayKey{}, fmt.Errorf("更新网关密钥失败: %w", err)
	}
	cur.IsExpired = isKeyExpiredAt(cur.ExpiresAt, time.Now().UTC())
	return cur, nil
}

// DeleteKey 永久吊销并删除指定网关密钥。
func (s *Service) DeleteKey(ctx context.Context, id string) error {
	cleanID := strings.TrimSpace(id)
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM gateway_keys WHERE id = ?`, cleanID)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrKeyNotFound
	}
	s.rpmMu.Lock()
	delete(s.rpmWindows, cleanID)
	s.rpmMu.Unlock()
	s.lastUsedMu.Lock()
	delete(s.lastUsedAt, cleanID)
	s.lastUsedMu.Unlock()
	return nil
}

// RotateKey 原地轮换指定网关密钥：生成新 sk-nexus-... 密钥并替换哈希与脱敏前缀，完整继承原名称、作用域、模型白名单、过期时间与限速配置，旧密钥立即失效。
func (s *Service) RotateKey(ctx context.Context, id string) (GatewayKeyCreateResult, error) {
	cleanID := strings.TrimSpace(id)
	var cur GatewayKey
	var scopesJSON, allowedJSON string
	var enabled int
	err := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT id, name, key_prefix, scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys WHERE id = ?`,
		cleanID,
	).Scan(&cur.ID, &cur.Name, &cur.KeyPrefix, &scopesJSON, &allowedJSON, &cur.ExpiresAt, &cur.RateLimitRPM, &enabled, &cur.LastUsedAt, &cur.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKeyCreateResult{}, ErrKeyNotFound
	}
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	cur.Enabled = enabled != 0
	_ = json.Unmarshal([]byte(scopesJSON), &cur.Scopes)
	if cur.Scopes == nil {
		cur.Scopes = []string{}
	}
	cur.AllowedModels = parseAllowedModelsJSON(allowedJSON)
	cur.IsExpired = isKeyExpiredAt(cur.ExpiresAt, time.Now().UTC())

	rawKey, keyHash, keyPrefix, err := core.GenerateGatewayAPIKey()
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("生成轮换网关密钥失败: %w", err)
	}
	keyEnc, err := s.encryptKeyPlaintext(rawKey)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(
			ctx,
			`UPDATE gateway_keys SET key_hash = ?, key_prefix = ?, key_encrypted = ? WHERE id = ?`,
			keyHash, keyPrefix, keyEnc, cur.ID,
		)
		return execErr
	})
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("持久化轮换网关密钥失败: %w", err)
	}
	s.rpmMu.Lock()
	delete(s.rpmWindows, cur.ID)
	s.rpmMu.Unlock()
	cur.KeyPrefix = keyPrefix
	cur.RawKey = rawKey
	return GatewayKeyCreateResult{
		Key:    cur,
		RawKey: rawKey,
	}, nil
}

// PurgeDisabledKeys 批量物理清理全部已停用（enabled = 0）的历史网关密钥，铁血保护全部启用密钥。
func (s *Service) PurgeDisabledKeys(ctx context.Context) (int, error) {
	var disabledIDs []string
	if rows, qErr := s.store.SQL.QueryContext(ctx, `SELECT id FROM gateway_keys WHERE enabled = 0`); qErr == nil {
		for rows.Next() {
			var kid string
			if rows.Scan(&kid) == nil {
				disabledIDs = append(disabledIDs, kid)
			}
		}
		_ = rows.Close()
	}
	var deleted int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM gateway_keys WHERE enabled = 0`)
		if execErr != nil {
			return execErr
		}
		deleted, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("清理已停用网关密钥失败: %w", err)
	}
	if len(disabledIDs) > 0 {
		s.rpmMu.Lock()
		for _, kid := range disabledIDs {
			delete(s.rpmWindows, kid)
		}
		s.rpmMu.Unlock()
		s.lastUsedMu.Lock()
		for _, kid := range disabledIDs {
			delete(s.lastUsedAt, kid)
		}
		s.lastUsedMu.Unlock()
	}
	return int(deleted), nil
}

// VerifyGatewayKey 校验 sk-nexus-... 密钥哈希、启用态、作用域权限与每分钟滑动窗口限流。
func (s *Service) VerifyGatewayKey(ctx context.Context, rawKey, requiredScope string) (GatewayKey, error) {
	var allowed []string
	if strings.TrimSpace(requiredScope) != "" {
		allowed = []string{strings.TrimSpace(requiredScope)}
	}
	return s.VerifyGatewayKeyAnyScope(ctx, rawKey, allowed)
}

// VerifyGatewayKeyAnyScope 校验网关密钥是否启用、命中任一允许作用域并扣减每分钟推理滑动窗口配额。
func (s *Service) VerifyGatewayKeyAnyScope(ctx context.Context, rawKey string, allowedScopes []string) (GatewayKey, error) {
	return s.verifyGatewayKeyCore(ctx, rawKey, allowedScopes, true)
}

// VerifyGatewayKeyAnyScopeNoRPM 校验网关密钥是否启用且命中任一允许作用域，但不消耗每分钟推理 RPM 配额（供 /v1/models 只读发现使用）。
func (s *Service) VerifyGatewayKeyAnyScopeNoRPM(ctx context.Context, rawKey string, allowedScopes []string) (GatewayKey, error) {
	return s.verifyGatewayKeyCore(ctx, rawKey, allowedScopes, false)
}

func (s *Service) verifyGatewayKeyCore(ctx context.Context, rawKey string, allowedScopes []string, consumeRPM bool) (GatewayKey, error) {
	clean := strings.TrimSpace(rawKey)
	if !strings.HasPrefix(clean, "sk-nexus-") {
		return GatewayKey{}, ErrKeyUnauthorized
	}
	keyHash := core.HashToken(clean)
	var item GatewayKey
	var scopesJSON, allowedJSON string
	var enabled int
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT id, name, key_prefix, scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys WHERE key_hash = ?`,
		keyHash,
	).Scan(&item.ID, &item.Name, &item.KeyPrefix, &scopesJSON, &allowedJSON, &item.ExpiresAt, &item.RateLimitRPM, &enabled, &item.LastUsedAt, &item.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKey{}, ErrKeyUnauthorized
	}
	if err != nil {
		return GatewayKey{}, err
	}
	// ① 先验启用
	item.Enabled = enabled != 0
	if !item.Enabled {
		return GatewayKey{}, ErrKeyUnauthorized
	}
	_ = json.Unmarshal([]byte(scopesJSON), &item.Scopes)
	if item.Scopes == nil {
		item.Scopes = []string{}
	}
	item.AllowedModels = parseAllowedModelsJSON(allowedJSON)
	now := time.Now()
	// ② 再验过期：已过期严格返回 ErrKeyExpired 且绝不消耗每分钟 RPM 配额
	item.IsExpired = isKeyExpiredAt(item.ExpiresAt, now.UTC())
	if item.IsExpired {
		return item, ErrKeyExpired
	}
	// ③ 验作用域
	if len(allowedScopes) > 0 {
		matched := false
		for _, sc := range allowedScopes {
			if slices.Contains(item.Scopes, sc) {
				matched = true
				break
			}
		}
		if !matched {
			return item, fmt.Errorf("%w（需要 %s 之一权限）", ErrKeyScopeDenied, strings.Join(allowedScopes, "/"))
		}
	}
	// ④ 验 RPM 滑动窗口限流
	if consumeRPM {
		if allowed, retryAfter := s.allowRPM(item.ID, item.RateLimitRPM); !allowed {
			// 限流时保留真实命中的密钥身份与精确等待秒数，供数据面回写 Retry-After 与审计归因
			return item, &RateLimitError{Key: item, RetryAfterSeconds: retryAfter}
		}
	}
	nowISO := core.UTCNowISO()
	if s.shouldFlushLastUsed(item.ID, now) {
		_ = db.RunWithRetry(ctx, 3, func() error {
			_, uErr := s.store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET last_used_at = ? WHERE id = ?`, nowISO, item.ID)
			return uErr
		})
	}
	item.LastUsedAt = nowISO
	return item, nil
}

// shouldFlushLastUsed 对高频推理热路径的 last_used_at 写库执行 60 秒节流，大幅缓解 SQLite 单连接写锁争用。
func (s *Service) shouldFlushLastUsed(keyID string, now time.Time) bool {
	interval := s.lastUsedInterval
	if interval <= 0 {
		return true
	}
	s.lastUsedMu.Lock()
	defer s.lastUsedMu.Unlock()
	if prev, ok := s.lastUsedAt[keyID]; ok && now.Sub(prev) < interval {
		return false
	}
	s.lastUsedAt[keyID] = now
	if len(s.lastUsedAt) > 512 {
		cutoff := now.Add(-interval * 2)
		for k, ts := range s.lastUsedAt {
			if ts.Before(cutoff) {
				delete(s.lastUsedAt, k)
			}
		}
	}
	return true
}

// SweepExpiredRPMWindows 清理超过 1 分钟滑动窗口的闲置密钥限流桶，防止长期运行内存慢漏。
func (s *Service) SweepExpiredRPMWindows(now time.Time) int {
	cutoff := now.Add(-time.Minute)
	s.rpmMu.Lock()
	defer s.rpmMu.Unlock()
	return s.sweepExpiredRPMWindowsLocked(now, cutoff)
}

func (s *Service) sweepExpiredRPMWindowsLocked(now, cutoff time.Time) int {
	evicted := 0
	for kid, ts := range s.rpmWindows {
		if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
			delete(s.rpmWindows, kid)
			evicted++
		}
	}
	s.rpmLastSweep = now
	return evicted
}

// RPMWindowCountForTest 返回当前驻留内存中的限流窗口桶数（供内存止漏单测校验）。
func (s *Service) RPMWindowCountForTest() int {
	s.rpmMu.Lock()
	defer s.rpmMu.Unlock()
	return len(s.rpmWindows)
}

func (s *Service) allowRPM(keyID string, limit int) (bool, int) {
	if limit <= 0 {
		return true, 0
	}
	if s.sharedRate != nil && time.Now().UnixNano() >= s.sharedRateDownUntil.Load() {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		n, remaining, err := s.sharedRate.IncrWindow(ctx, "gwkey:"+keyID, time.Minute)
		cancel()
		if err != nil {
			s.sharedRateDownUntil.Store(time.Now().Add(20 * time.Second).UnixNano())
		}
		if err == nil {
			if n > int64(limit) {
				retrySec := int(math.Ceil(remaining.Seconds()))
				if retrySec < 1 {
					retrySec = 1
				}
				if retrySec > 60 {
					retrySec = 60
				}
				return false, retrySec
			}
			return true, 0
		}
		// 共享计数暂不可用（如 Redis 抖动）时回退进程内滑动窗口，不阻断推理请求。
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	s.rpmMu.Lock()
	defer s.rpmMu.Unlock()
	if now.Sub(s.rpmLastSweep) >= rpmWindowSweepInterval || len(s.rpmWindows) > 128 {
		s.sweepExpiredRPMWindowsLocked(now, cutoff)
	}
	ts := s.rpmWindows[keyID]
	cut := 0
	for cut < len(ts) && ts[cut].Before(cutoff) {
		cut++
	}
	if cut > 0 {
		if cut >= len(ts) {
			ts = nil
		} else {
			ts = append([]time.Time(nil), ts[cut:]...)
		}
	}
	if len(ts) >= limit {
		s.rpmWindows[keyID] = ts
		oldest := ts[len(ts)-limit]
		wait := oldest.Add(time.Minute).Sub(now)
		retrySec := int(math.Ceil(wait.Seconds()))
		if retrySec < 1 {
			retrySec = 1
		}
		if retrySec > 60 {
			retrySec = 60
		}
		return false, retrySec
	}
	s.rpmWindows[keyID] = append(ts, now)
	return true, 0
}
