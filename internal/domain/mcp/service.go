// 包 mcp 实现星穹算力台二代原生 Streamable HTTP JSON-RPC 2.0 模型上下文协议服务端与方法分发。
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	// ProtocolVersion 当前声明支持的模型上下文协议版本。
	ProtocolVersion = "2025-03-26"
	// ErrCodeForbidden 标记只读 MCP 密钥越权调用写操作/远端触达工具时的 JSON-RPC 服务端错误码。
	ErrCodeForbidden = -32003
	// maxMCPAuditMethodRunes 限制审计流水 model 列写入的方法/工具标签最大字符数，防超大载荷撑爆数据库。
	maxMCPAuditMethodRunes = 128
	// maxMCPAuditErrRunes 限制审计错误信息最大字符数。
	maxMCPAuditErrRunes = 400
	// unauthAuditWindow 未认证 401 审计采样限流的统计时间窗口。
	unauthAuditWindow = time.Minute
	// maxUnauthAuditPerIPPerWindow 单来源地址在单窗口内允许落盘的未认证 401 审计上限。
	maxUnauthAuditPerIPPerWindow = 5
	// maxUnauthAuditGlobalPerWindow 全局所有来源在单窗口内允许落盘的未认证 401 审计总上限。
	maxUnauthAuditGlobalPerWindow = 30
	// maxUnauthAuditTrackedIPs 来源限流表最大追踪键数量，防止随机来源地址打爆内存。
	maxUnauthAuditTrackedIPs = 1024
	// maxAnonAuthAttemptsPerIPPerWindow 单来源 IP 在单窗口内允许触发匿名/无效鉴权尝试的上限（超限后在查库前直接返 429）。
	maxAnonAuthAttemptsPerIPPerWindow = 60
	// maxAnonAuthInflightPerIP 单来源 IP 同时允许在途查库鉴权的并发槽位上限，防止突发并发穿透前置限流。
	maxAnonAuthInflightPerIP = 8
	// maxJSONRPCIDBytes 限制 JSON-RPC 2.0 请求编号 id 的最大字节数（字符串及数字均受此上限保护，防止响应反射放大）。
	maxJSONRPCIDBytes = 256
	// maxIdentifiedRejectAuditPerKeyPerWindow 已识别过期密钥 401 或已认证 403/429 拒绝审计单键每窗口采样上限。
	maxIdentifiedRejectAuditPerKeyPerWindow = 10
	// maxIdentifiedRejectAuditGlobalPerWindow 已识别过期密钥 401 或已认证 403/429 拒绝审计独立全局上限（与匿名桶完全隔离防饿死）。
	maxIdentifiedRejectAuditGlobalPerWindow = 120
	// maxMCPResponseBytes 单次 MCP JSON-RPC 响应体硬体积上限（2 MiB），防止超长输出经文本与结构化双份序列化触发 OOM。
	maxMCPResponseBytes = 2 * 1024 * 1024
	// maxMCPToolFieldBytes exec_code 等工具单文本输出字段（stdout/stderr）安全上限（256 KiB）。
	maxMCPToolFieldBytes = 256 * 1024
	// maxAnonAuthOverflowInflight 1024 封禁表全满时为单网段新来源合法格式 sk-nexus- 密钥预留的有界应急并发槽位。
	maxAnonAuthOverflowInflight = 4
	// maxAnonAuthOverflowFailsPerWindow 应急保护通道单粗粒度网段（IPv4 /24 或 IPv6 /48）每分钟允许的失败上限，防伪造 sk-nexus- 跨网段全局饿死。
	maxAnonAuthOverflowFailsPerWindow = 16
	// maxAnonAuthOverflowSubnets 应急保护通道最多跟踪的粗粒度网段数量。
	maxAnonAuthOverflowSubnets = 512
	// verifiedKeyCacheTTL 已验证合法密钥的短期正缓存有效期，满表期间免受同网段伪造密钥溢出计数波及。
	verifiedKeyCacheTTL = 60 * time.Second
	// maxVerifiedKeyCacheEntries 已验证合法密钥正缓存最大条目数。
	maxVerifiedKeyCacheEntries = 2048
	// maxVerifiedKeyOverflowInflight 正缓存命中应急直通并发上限。
	maxVerifiedKeyOverflowInflight = 64
	// maxMCP403PerKeyPerWindow 已识别有效密钥因缺少 mcp 作用域返回 403 时的按 keyID 独立每分钟上限（不连坐共享 NAT 出口 IP）。
	maxMCP403PerKeyPerWindow = 60
)

// ErrWriteScopeRequired 表示当前密钥仅拥有只读权限（mcp_read），被禁止调用写操作或远端触达工具。
var ErrWriteScopeRequired = errors.New("当前密钥仅拥有只读 MCP 权限（mcp_read），禁止调用写操作或远端触达工具，请更换包含 mcp 作用域的密钥")

type readOnlyScopeCtxKey struct{}

// WithReadOnlyScope 在上下文中标记当前 MCP 请求是否处于只读作用域（mcp_read）。
func WithReadOnlyScope(ctx context.Context, readOnly bool) context.Context {
	return context.WithValue(ctx, readOnlyScopeCtxKey{}, readOnly)
}

func isReadOnlyScope(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(readOnlyScopeCtxKey{}).(bool)
	return v
}

// KeyVerifier 定义可选的网关密钥鉴权回调（校验 sk-nexus-... 是否具备 mcp 作用域与限流配额）。
type KeyVerifier func(ctx context.Context, rawKey, requiredScope string) (keyID string, statusCode int, err error)

// ScopedKeyVerifier 定义支持读写作用域分权的网关密钥鉴权回调（同时识别完整 mcp 与只读 mcp_read 作用域）。
type ScopedKeyVerifier func(ctx context.Context, rawKey string) (keyID string, readOnly bool, statusCode int, err error)

// CodeRunner 定义可选的远程节点命令执行回调（供 exec_code 工具复用 workbench 服务）。
type CodeRunner func(ctx context.Context, nodeID, language, code string, timeoutSec int) (map[string]any, error)

// GPUClaimer 定义可选的智能领卡/并发抢卡回调（供 claim_or_race_gpu 工具复用 pool 与 racer 服务）。
type GPUClaimer func(ctx context.Context, minVRAMGB float64, gpuPriority []string, holder string) (map[string]any, error)

// NodeUnlocker 定义可选的节点仅解除独占锁回调（供 unlock_node 工具及 release_node 的 action="unlock" 复用显卡池服务，仅清空独占锁而不停机、不下线模型）。
type NodeUnlocker func(ctx context.Context, nodeID, holder, reason string) (map[string]any, error)

// NodeReleaser 定义可选的节点高危停机回收回调（供 release_node 显式确认停机时复用显卡池停机服务）。
type NodeReleaser func(ctx context.Context, nodeID string, force bool, reason string) (map[string]any, error)

// RecipeDeployer 定义可选的模型配方一键部署回调（供 deploy_recipe 工具复用 recipes 服务）。
type RecipeDeployer func(ctx context.Context, recipeID string, nodeID *string, params map[string]any, forceOverride bool) (map[string]any, error)

// RemoteFileLister 定义可选的远端节点目录列举回调（供 list_remote_files 工具复用 workbench 服务）。
type RemoteFileLister func(ctx context.Context, nodeID, relPath string) (map[string]any, error)

// RequestLogger 定义可选的 MCP 请求审计计量回调（未注入时默认自动直落 gateway_requests 流水表）。
type RequestLogger func(ctx context.Context, keyID, method string, statusCode int, latencyMS int64, errMsg string)

// Option 定义构造 MCP 服务时的可选扩展项。
type Option func(*Service)

// WithKeyVerifier 注入网关密钥校验器（用于 POST /mcp 鉴权）。
func WithKeyVerifier(fn KeyVerifier) Option {
	return func(s *Service) {
		s.verifyKey = fn
	}
}

// WithScopedKeyVerifier 注入支持 mcp / mcp_read 读写分权的网关密钥校验器（优先于 WithKeyVerifier 生效）。
func WithScopedKeyVerifier(fn ScopedKeyVerifier) Option {
	return func(s *Service) {
		s.verifyScopedKey = fn
	}
}

// WithTrustProxyHeaders 显式声明 /api/mcp/snippet 是否采信可信反向代理提供的协议头。
func WithTrustProxyHeaders(trust bool) Option {
	return func(s *Service) {
		s.originSettings.TrustProxyHeaders = trust
	}
}

// WithCodeRunner 注入远程代码执行器（用于 exec_code 工具）。
func WithCodeRunner(fn CodeRunner) Option {
	return func(s *Service) {
		s.runCode = fn
	}
}

// WithGPUClaimer 注入智能领卡/并发抢卡回调（用于 claim_or_race_gpu 工具）。
func WithGPUClaimer(fn GPUClaimer) Option {
	return func(s *Service) {
		s.claimGPU = fn
	}
}

// WithNodeUnlocker 注入节点仅解除独占锁回调（用于 unlock_node 与 release_node 的 action="unlock" 仅解锁动作）。
func WithNodeUnlocker(fn NodeUnlocker) Option {
	return func(s *Service) {
		s.unlockNode = fn
	}
}

// WithNodeReleaser 注入节点停机回收回调（用于 release_node 显式停机回收工具）。
func WithNodeReleaser(fn NodeReleaser) Option {
	return func(s *Service) {
		s.releaseNode = fn
	}
}

// WithRecipeDeployer 注入模型配方部署回调（用于 deploy_recipe 工具）。
func WithRecipeDeployer(fn RecipeDeployer) Option {
	return func(s *Service) {
		s.deployRecipe = fn
	}
}

// WithRemoteFileLister 注入远端目录浏览回调（用于 list_remote_files 工具）。
func WithRemoteFileLister(fn RemoteFileLister) Option {
	return func(s *Service) {
		s.listFiles = fn
	}
}

// WithRequestLogger 注入 MCP 请求计量日志回调（用于 POST /mcp 调用审计）。
func WithRequestLogger(fn RequestLogger) Option {
	return func(s *Service) {
		s.logRequest = fn
	}
}

// WithDefaultMode 设置当 system_settings 未指定 mode 时的默认运行模式。
func WithDefaultMode(mode core.RuntimeMode) Option {
	return func(s *Service) {
		if mode == core.ModeLive || mode == core.ModeSimulation {
			s.defaultMode = mode
		}
	}
}

// normalizeMCPLimitSource 将限流来源键规范化：IPv6 地址统一归并至 /64 子网前缀（与登录限流口径一致），
// IPv4-mapped IPv6 还原为纯 IPv4，环回地址、IPv4 与非地址键（如密钥 ID）原样返回。
func normalizeMCPLimitSource(raw string) string {
	clean := strings.Trim(strings.TrimSpace(raw), "[]")
	if clean == "" {
		return "unknown"
	}
	addr, err := netip.ParseAddr(clean)
	if err != nil {
		return clean
	}
	addr = addr.Unmap()
	if addr.Is4() || addr.IsLoopback() {
		return addr.String()
	}
	if pfx, pErr := addr.WithZone("").Prefix(64); pErr == nil {
		return pfx.Addr().String()
	}
	return addr.String()
}

type unauthAuditBucket struct {
	windowStart time.Time
	count       int
}

// unauthAuditLimiter 对未认证或拒绝类审计写入实施按来源键与全局双上限限流，防止公网匿名洪峰或越权刷库打满写锁。
type unauthAuditLimiter struct {
	mu          sync.Mutex
	nowFn       func() time.Time
	maxPerKey   int
	maxGlobal   int
	globalStart time.Time
	globalCount int
	perIP       map[string]unauthAuditBucket
}

func newUnauthAuditLimiter() *unauthAuditLimiter {
	return newScopedAuditLimiter(maxUnauthAuditPerIPPerWindow, maxUnauthAuditGlobalPerWindow)
}

func newScopedAuditLimiter(maxPerKey, maxGlobal int) *unauthAuditLimiter {
	if maxPerKey <= 0 {
		maxPerKey = maxUnauthAuditPerIPPerWindow
	}
	if maxGlobal <= 0 {
		maxGlobal = maxUnauthAuditGlobalPerWindow
	}
	return &unauthAuditLimiter{
		maxPerKey: maxPerKey,
		maxGlobal: maxGlobal,
		perIP:     make(map[string]unauthAuditBucket),
	}
}

func (l *unauthAuditLimiter) now() time.Time {
	if l != nil && l.nowFn != nil {
		return l.nowFn()
	}
	return time.Now()
}

func (l *unauthAuditLimiter) allow(source string) bool {
	if l == nil {
		return true
	}
	perKeyLimit := l.maxPerKey
	if perKeyLimit <= 0 {
		perKeyLimit = maxUnauthAuditPerIPPerWindow
	}
	globalLimit := l.maxGlobal
	if globalLimit <= 0 {
		globalLimit = maxUnauthAuditGlobalPerWindow
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.globalStart.IsZero() || now.Sub(l.globalStart) >= unauthAuditWindow {
		l.globalStart = now
		l.globalCount = 0
		for k, b := range l.perIP {
			if now.Sub(b.windowStart) >= unauthAuditWindow {
				delete(l.perIP, k)
			}
		}
	}
	if l.globalCount >= globalLimit {
		return false
	}

	key := normalizeMCPLimitSource(source)
	b, exists := l.perIP[key]
	if !exists {
		if len(l.perIP) >= maxUnauthAuditTrackedIPs {
			for k, item := range l.perIP {
				if now.Sub(item.windowStart) >= unauthAuditWindow {
					delete(l.perIP, k)
				}
			}
			if len(l.perIP) >= maxUnauthAuditTrackedIPs {
				return false
			}
		}
		b = unauthAuditBucket{windowStart: now}
	} else if now.Sub(b.windowStart) >= unauthAuditWindow {
		b = unauthAuditBucket{windowStart: now}
	}
	if b.count >= perKeyLimit {
		return false
	}
	b.count++
	l.perIP[key] = b
	l.globalCount++
	return true
}

type anonAuthBucket struct {
	windowStart time.Time
	count       int
	inflight    int
}

type overflowSubnetBucket struct {
	windowStart time.Time
	fails       int
	inflight    int
}

// mcpOverflowSubnetKey 将来源 IP 归并为粗粒度网段（IPv4 /24、IPv6 /48），
// 用于 1024 封禁表全满应急通道按网段隔离伪造 sk-nexus-* 密钥失败，杜绝单一网段刷爆饿死其他网段合法智能体。
func mcpOverflowSubnetKey(source string) string {
	clean := strings.Trim(strings.TrimSpace(source), "[]")
	if clean == "" {
		return "unknown"
	}
	addr, err := netip.ParseAddr(clean)
	if err != nil {
		return clean
	}
	addr = addr.Unmap()
	if addr.IsLoopback() {
		return addr.String()
	}
	if addr.Is4() {
		if pfx, pErr := addr.Prefix(24); pErr == nil {
			return pfx.String()
		}
		return addr.String()
	}
	if pfx, pErr := addr.WithZone("").Prefix(48); pErr == nil {
		return pfx.String()
	}
	return addr.String()
}

// anonAuthRateLimiter 在 POST /mcp 鉴权查库前按来源 IP 对高频匿名/无效密钥探测实施前置限流，
// 并限制单来源同时在途查库的并发槽位，阻断突发高并发扫描同时穿透查库。
type anonAuthRateLimiter struct {
	mu               sync.Mutex
	nowFn            func() time.Time
	maxPerIP         int
	maxInflight      int
	perIP            map[string]anonAuthBucket
	overflowBySubnet map[string]*overflowSubnetBucket
	verifiedKeyCache map[string]time.Time
	verifiedInflight int
}

func newAnonAuthRateLimiter(maxPerIP int) *anonAuthRateLimiter {
	if maxPerIP <= 0 {
		maxPerIP = maxAnonAuthAttemptsPerIPPerWindow
	}
	return &anonAuthRateLimiter{
		maxPerIP:         maxPerIP,
		maxInflight:      maxAnonAuthInflightPerIP,
		perIP:            make(map[string]anonAuthBucket),
		overflowBySubnet: make(map[string]*overflowSubnetBucket),
		verifiedKeyCache: make(map[string]time.Time),
	}
}

func (l *anonAuthRateLimiter) recordVerifiedKey(rawKey string) {
	if l == nil {
		return
	}
	clean := strings.TrimSpace(rawKey)
	if !hasPlausibleGatewayKey(clean) {
		return
	}
	keyHash := core.HashToken(clean)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.verifiedKeyCache == nil {
		l.verifiedKeyCache = make(map[string]time.Time)
	}
	if _, exists := l.verifiedKeyCache[keyHash]; !exists && len(l.verifiedKeyCache) >= maxVerifiedKeyCacheEntries {
		for k, exp := range l.verifiedKeyCache {
			if !exp.After(now) {
				delete(l.verifiedKeyCache, k)
			}
		}
		if len(l.verifiedKeyCache) >= maxVerifiedKeyCacheEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, exp := range l.verifiedKeyCache {
				if oldestKey == "" || exp.Before(oldestExp) {
					oldestKey = k
					oldestExp = exp
				}
			}
			if oldestKey != "" {
				delete(l.verifiedKeyCache, oldestKey)
			}
		}
	}
	l.verifiedKeyCache[keyHash] = now.Add(verifiedKeyCacheTTL)
}

func (l *anonAuthRateLimiter) isVerifiedKeyLocked(rawKey string, now time.Time) bool {
	if rawKey == "" || len(l.verifiedKeyCache) == 0 {
		return false
	}
	keyHash := core.HashToken(strings.TrimSpace(rawKey))
	exp, ok := l.verifiedKeyCache[keyHash]
	if !ok {
		return false
	}
	if !exp.After(now) {
		delete(l.verifiedKeyCache, keyHash)
		return false
	}
	return true
}

func (l *anonAuthRateLimiter) evictOverflowSubnetLocked(now time.Time) bool {
	if len(l.overflowBySubnet) < maxAnonAuthOverflowSubnets {
		return true
	}
	for k, b := range l.overflowBySubnet {
		if b.inflight == 0 && now.Sub(b.windowStart) >= unauthAuditWindow {
			delete(l.overflowBySubnet, k)
		}
	}
	if len(l.overflowBySubnet) < maxAnonAuthOverflowSubnets {
		return true
	}
	var victim string
	var victimFails int
	var victimStart time.Time
	for k, b := range l.overflowBySubnet {
		if b.inflight > 0 || b.fails >= maxAnonAuthOverflowFailsPerWindow {
			continue
		}
		if victim == "" || b.fails < victimFails || (b.fails == victimFails && b.windowStart.Before(victimStart)) {
			victim = k
			victimFails = b.fails
			victimStart = b.windowStart
		}
	}
	if victim == "" {
		return false
	}
	delete(l.overflowBySubnet, victim)
	return true
}

func (l *anonAuthRateLimiter) now() time.Time {
	if l != nil && l.nowFn != nil {
		return l.nowFn()
	}
	return time.Now()
}

// evictOneUnblockedLocked 在匿名鉴权限流表达到上限时先回收已过期空闲桶，
// 仍满时仅淘汰未达封禁阈值的空闲桶（按最低失败次数优先、最早窗口其次），严禁驱逐仍在封禁期内的攻击源。
func (l *anonAuthRateLimiter) evictOneUnblockedLocked(now time.Time) bool {
	if len(l.perIP) < maxUnauthAuditTrackedIPs {
		return true
	}
	for k, item := range l.perIP {
		if item.inflight == 0 && now.Sub(item.windowStart) >= unauthAuditWindow {
			delete(l.perIP, k)
		}
	}
	if len(l.perIP) < maxUnauthAuditTrackedIPs {
		return true
	}
	var evictKey string
	var evictCount int
	var evictTime time.Time
	for k, item := range l.perIP {
		if item.inflight > 0 || item.count >= l.maxPerIP {
			continue
		}
		if evictKey == "" ||
			item.count < evictCount ||
			(item.count == evictCount && item.windowStart.Before(evictTime)) ||
			(item.count == evictCount && item.windowStart.Equal(evictTime) && k < evictKey) {
			evictKey = k
			evictCount = item.count
			evictTime = item.windowStart
		}
	}
	if evictKey == "" {
		return false
	}
	delete(l.perIP, evictKey)
	return true
}

func (l *anonAuthRateLimiter) earliestBlockedBackoffLocked(now time.Time) int {
	var earliest time.Time
	for _, item := range l.perIP {
		if item.count < l.maxPerIP {
			continue
		}
		until := item.windowStart.Add(unauthAuditWindow)
		if until.After(now) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	if earliest.IsZero() {
		return 1
	}
	rem := int((earliest.Sub(now) + time.Second - 1) / time.Second)
	if rem < 1 {
		rem = 1
	}
	if rem > 15 {
		rem = 15
	}
	return rem
}

// hasPlausibleGatewayKey 判断原始凭证是否具备本系统网关密钥的最小格式特征（sk-nexus- 前缀且长度 >= 16），
// 仅用于在 1024 封禁表全满时保护全新合法来源不被匿名扫描饿死，绝不替代真实数据库鉴权。
func hasPlausibleGatewayKey(rawKey string) bool {
	trimmed := strings.TrimSpace(rawKey)
	if len(trimmed) < 16 || !strings.HasPrefix(trimmed, "sk-nexus-") {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] <= 0x20 || trimmed[i] == 0x7f {
			return false
		}
	}
	return true
}

// acquire 在进入数据库密钥核验前检查来源 IP 失败配额并申请一个在途并发查库槽位。
// 放行时返回必须调用的 release(failed) 回调：鉴权通过传 false 释放槽位并清理空桶；鉴权返回 401/403 传 true 原子记失败并释放槽位。
func (l *anonAuthRateLimiter) acquire(source string) (bool, int, func(failed bool)) {
	return l.acquireWithKeyHint(source, false)
}

func (l *anonAuthRateLimiter) acquireWithKeyHint(source string, hasPlausibleKey bool) (bool, int, func(failed bool)) {
	return l.acquireInternal(source, "", hasPlausibleKey)
}

func (l *anonAuthRateLimiter) acquireForKey(source, rawKey string) (bool, int, func(failed bool)) {
	return l.acquireInternal(source, rawKey, hasPlausibleGatewayKey(rawKey))
}

func (l *anonAuthRateLimiter) acquireInternal(source, rawKey string, hasPlausibleKey bool) (bool, int, func(failed bool)) {
	noop := func(bool) {}
	if l == nil || l.maxPerIP <= 0 {
		return true, 0, noop
	}
	key := normalizeMCPLimitSource(source)
	inflightCap := l.maxInflight
	if inflightCap <= 0 {
		inflightCap = maxAnonAuthInflightPerIP
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	b, exists := l.perIP[key]
	if exists {
		elapsed := now.Sub(b.windowStart)
		if elapsed >= unauthAuditWindow {
			b.windowStart = now
			b.count = 0
		} else if b.count >= l.maxPerIP {
			rem := int((unauthAuditWindow - elapsed + time.Second - 1) / time.Second)
			if rem < 1 {
				rem = 1
			}
			return false, rem, noop
		}
		remaining := l.maxPerIP - b.count
		if b.inflight >= inflightCap || b.inflight >= remaining {
			return false, 1, noop
		}
	} else {
		if !l.evictOneUnblockedLocked(now) {
			// 全表 1024 槽均被活跃封禁源占满时：
			// 1. 已验证合法密钥（命中 60s 正缓存）直接走独立在途护栏放行，彻底免受任何伪造 sk-nexus-* 溢出计数影响；
			// 2. 未命中正缓存但具备 sk-nexus- 最小格式特征的新来源，按来源粗粒度网段（IPv4 /24、IPv6 /48）独立分桶限流，
			//    防止单一网段伪造密钥刷满失败饿死其他网段的合法智能体。
			if l.isVerifiedKeyLocked(rawKey, now) {
				if l.verifiedInflight >= maxVerifiedKeyOverflowInflight {
					return false, 1, noop
				}
				l.verifiedInflight++
				var verifiedOnce sync.Once
				return true, 0, func(failed bool) {
					verifiedOnce.Do(func() {
						l.mu.Lock()
						defer l.mu.Unlock()
						if l.verifiedInflight > 0 {
							l.verifiedInflight--
						}
						if failed && rawKey != "" {
							delete(l.verifiedKeyCache, core.HashToken(strings.TrimSpace(rawKey)))
						}
					})
				}
			}
			if !hasPlausibleKey {
				return false, l.earliestBlockedBackoffLocked(now), noop
			}
			if l.overflowBySubnet == nil {
				l.overflowBySubnet = make(map[string]*overflowSubnetBucket)
			}
			subnet := mcpOverflowSubnetKey(source)
			sb, sExists := l.overflowBySubnet[subnet]
			if !sExists {
				if !l.evictOverflowSubnetLocked(now) {
					return false, l.earliestBlockedBackoffLocked(now), noop
				}
				sb = &overflowSubnetBucket{windowStart: now}
				l.overflowBySubnet[subnet] = sb
			} else if now.Sub(sb.windowStart) >= unauthAuditWindow {
				sb.windowStart = now
				sb.fails = 0
			}
			if sb.inflight >= maxAnonAuthOverflowInflight || sb.fails >= maxAnonAuthOverflowFailsPerWindow {
				return false, l.earliestBlockedBackoffLocked(now), noop
			}
			sb.inflight++
			var overflowOnce sync.Once
			return true, 0, func(failed bool) {
				overflowOnce.Do(func() {
					doneNow := l.now()
					l.mu.Lock()
					defer l.mu.Unlock()
					cur, ok := l.overflowBySubnet[subnet]
					if !ok {
						if !failed {
							return
						}
						if !l.evictOverflowSubnetLocked(doneNow) {
							return
						}
						cur = &overflowSubnetBucket{windowStart: doneNow}
						l.overflowBySubnet[subnet] = cur
					} else {
						if cur.inflight > 0 {
							cur.inflight--
						}
						if doneNow.Sub(cur.windowStart) >= unauthAuditWindow {
							cur.windowStart = doneNow
							cur.fails = 0
						}
					}
					if failed {
						cur.fails++
					}
					if cur.fails == 0 && cur.inflight == 0 {
						delete(l.overflowBySubnet, subnet)
					}
				})
			}
		}
		b = anonAuthBucket{windowStart: now}
	}
	b.inflight++
	l.perIP[key] = b

	var once sync.Once
	release := func(failed bool) {
		once.Do(func() {
			doneNow := l.now()
			l.mu.Lock()
			defer l.mu.Unlock()
			cur, ok := l.perIP[key]
			if !ok {
				if !failed {
					return
				}
				if !l.evictOneUnblockedLocked(doneNow) {
					return
				}
				cur = anonAuthBucket{windowStart: doneNow}
			} else {
				if cur.inflight > 0 {
					cur.inflight--
				}
				if doneNow.Sub(cur.windowStart) >= unauthAuditWindow {
					cur.windowStart = doneNow
					cur.count = 0
				}
			}
			if failed {
				cur.count++
			}
			if cur.count == 0 && cur.inflight == 0 {
				delete(l.perIP, key)
				return
			}
			l.perIP[key] = cur
		})
	}
	return true, 0, release
}

// allow 检查来源 IP 当前是否已达到匿名/无效鉴权上限；超限时返回 (false, retryAfterSec)。
func (l *anonAuthRateLimiter) allow(source string) (bool, int) {
	if l == nil || l.maxPerIP <= 0 {
		return true, 0
	}
	key := normalizeMCPLimitSource(source)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b, exists := l.perIP[key]
	if !exists {
		return true, 0
	}
	elapsed := now.Sub(b.windowStart)
	if elapsed >= unauthAuditWindow {
		if b.inflight == 0 {
			delete(l.perIP, key)
		} else {
			b.windowStart = now
			b.count = 0
			l.perIP[key] = b
		}
		return true, 0
	}
	if b.count >= l.maxPerIP {
		rem := int((unauthAuditWindow - elapsed + time.Second - 1) / time.Second)
		if rem < 1 {
			rem = 1
		}
		return false, rem
	}
	return true, 0
}

// recordFailure 记录单次未识别身份的匿名/无效密钥鉴权失败。
func (l *anonAuthRateLimiter) recordFailure(source string) {
	if l == nil || l.maxPerIP <= 0 {
		return
	}
	key := normalizeMCPLimitSource(source)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b, exists := l.perIP[key]
	if !exists {
		if !l.evictOneUnblockedLocked(now) {
			return
		}
		b = anonAuthBucket{windowStart: now}
	} else if now.Sub(b.windowStart) >= unauthAuditWindow {
		b.windowStart = now
		b.count = 0
	}
	b.count++
	l.perIP[key] = b
}

// Service 承载 JSON-RPC 2.0 MCP 工具分发与实时算力池只读/受控操作能力。
type Service struct {
	store               *db.Store
	verifyKey           KeyVerifier
	verifyScopedKey     ScopedKeyVerifier
	originSettings      core.Settings
	runCode             CodeRunner
	claimGPU            GPUClaimer
	unlockNode          NodeUnlocker
	releaseNode         NodeReleaser
	deployRecipe        RecipeDeployer
	listFiles           RemoteFileLister
	logRequest          RequestLogger
	defaultMode         core.RuntimeMode
	anonAuthLimiter     *anonAuthRateLimiter
	forbiddenKeyLimiter *anonAuthRateLimiter
	unauthAudit         *unauthAuditLimiter
	expiredKeyAudit     *unauthAuditLimiter
	deniedAudit         *unauthAuditLimiter
	unauthWriteSem      chan struct{}
	droppedUnauthAudits atomic.Int64
	droppedRejectAudits atomic.Int64
}

// WithAnonAuthRateLimit 覆盖单来源 IP 每分钟匿名/无效鉴权尝试上限（默认 60；供高敏部署或单测收紧），并同步对齐单密钥 403 独立频控上限。
func WithAnonAuthRateLimit(maxPerIP int) Option {
	return func(s *Service) {
		if maxPerIP > 0 {
			s.anonAuthLimiter = newAnonAuthRateLimiter(maxPerIP)
			s.forbiddenKeyLimiter = newAnonAuthRateLimiter(maxPerIP)
		}
	}
}

// NewService 初始化原生模型上下文协议服务。
func NewService(store *db.Store, opts ...Option) *Service {
	s := &Service{
		store:               store,
		defaultMode:         core.ModeLive,
		anonAuthLimiter:     newAnonAuthRateLimiter(maxAnonAuthAttemptsPerIPPerWindow),
		forbiddenKeyLimiter: newAnonAuthRateLimiter(maxMCP403PerKeyPerWindow),
		unauthAudit:         newUnauthAuditLimiter(),
		expiredKeyAudit:     newScopedAuditLimiter(maxIdentifiedRejectAuditPerKeyPerWindow, maxIdentifiedRejectAuditGlobalPerWindow),
		deniedAudit:         newScopedAuditLimiter(maxIdentifiedRejectAuditPerKeyPerWindow, maxIdentifiedRejectAuditGlobalPerWindow),
		unauthWriteSem:      make(chan struct{}, 1),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) acquireAnonAuthAttempt(source string) (bool, int, func(failed bool)) {
	if s == nil || s.anonAuthLimiter == nil {
		return true, 0, func(bool) {}
	}
	return s.anonAuthLimiter.acquire(source)
}

func (s *Service) acquireAnonAuthAttemptForKey(source, rawKey string) (bool, int, func(failed bool)) {
	if s == nil || s.anonAuthLimiter == nil {
		return true, 0, func(bool) {}
	}
	return s.anonAuthLimiter.acquireForKey(source, rawKey)
}

func (s *Service) recordVerifiedGatewayKey(rawKey string) {
	if s == nil || s.anonAuthLimiter == nil {
		return
	}
	s.anonAuthLimiter.recordVerifiedKey(rawKey)
}

// checkForbiddenRawKey 在鉴权查库前按凭证哈希核验该低权限密钥是否已触发 403 独立限流，
// 既在查库前阻断重复 403 滥用，又与来源 IP 桶彻底隔离绝不连坐共享 NAT 下其他合法密钥。
func (s *Service) checkForbiddenRawKey(rawKey string) (bool, int) {
	clean := strings.TrimSpace(rawKey)
	if s == nil || s.forbiddenKeyLimiter == nil || clean == "" {
		return true, 0
	}
	return s.forbiddenKeyLimiter.allow("key403:" + core.HashToken(clean))
}

// recordForbiddenRawKey 记录单次已识别合法密钥因缺少 mcp 作用域触发的 403（按凭证哈希隔离计数，不污染共享 NAT 出口 IP 桶）。
func (s *Service) recordForbiddenRawKey(rawKey string) {
	clean := strings.TrimSpace(rawKey)
	if s == nil || s.forbiddenKeyLimiter == nil || clean == "" {
		return
	}
	s.forbiddenKeyLimiter.recordFailure("key403:" + core.HashToken(clean))
}

func (s *Service) allowAnonAuthAttempt(source string) (bool, int) {
	if s == nil || s.anonAuthLimiter == nil {
		return true, 0
	}
	return s.anonAuthLimiter.allow(source)
}

func (s *Service) recordAnonAuthFailure(source string) {
	if s == nil || s.anonAuthLimiter == nil {
		return
	}
	s.anonAuthLimiter.recordFailure(source)
}

// DroppedUnauthAudits 返回因超频限流或非阻塞保护而主动丢弃的匿名未认证（含前置限流 429）审计记录计数。
func (s *Service) DroppedUnauthAudits() int64 {
	if s == nil {
		return 0
	}
	return s.droppedUnauthAudits.Load()
}

// DroppedRejectAudits 返回因采样限流或非阻塞保护而主动丢弃的已识别密钥（过期 401 及已认证 403/429）审计记录计数。
func (s *Service) DroppedRejectAudits() int64 {
	if s == nil {
		return 0
	}
	return s.droppedRejectAudits.Load()
}

// ToolDefinition 描述暴露给编程智能体的单个 MCP 工具元数据。
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// IsWriteTool 判断目标 MCP 工具是否属于写操作或远端节点触达类工具（仅完整 mcp 作用域可调用，mcp_read 严禁调用）。
func IsWriteTool(name string) bool {
	switch strings.TrimSpace(name) {
	case "pool_overview", "list_accounts", "list_nodes", "list_models", "list_recipes", "get_billing_summary":
		return false
	default:
		return true
	}
}

// ToolsSchemaForScope 按密钥读写作用域返回可见的 MCP 工具清单：
// 只读作用域（mcp_read）仅暴露 6 个控制面只读工具；完整作用域（mcp）返回全部 12 个工具。
func ToolsSchemaForScope(readOnly bool) []ToolDefinition {
	all := ToolsSchema()
	if !readOnly {
		return all
	}
	filtered := make([]ToolDefinition, 0, 6)
	for _, item := range all {
		if !IsWriteTool(item.Name) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func paginatedListSchema(filters map[string]any) map[string]any {
	filters["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": maxListPageSize, "default": maxListPageSize, "description": "本页最多返回的条数"}
	filters["offset"] = map[string]any{"type": "integer", "minimum": 0, "maximum": maxListPageOffset, "default": 0, "description": "跳过前多少条符合条件的记录，从 0 开始（上限 100000）"}
	return map[string]any{"type": "object", "properties": filters, "additionalProperties": false}
}

var (
	staticToolsSchemaOnce   sync.Once
	staticToolsSchemaList   []ToolDefinition
	staticToolsSchemaByName map[string]ToolDefinition
)

func initStaticToolsSchema() {
	staticToolsSchemaOnce.Do(func() {
		staticToolsSchemaList = buildStaticToolsSchema()
		staticToolsSchemaByName = make(map[string]ToolDefinition, len(staticToolsSchemaList))
		for _, tool := range staticToolsSchemaList {
			staticToolsSchemaByName[tool.Name] = tool
		}
	})
}

func lookupStaticToolSchema(name string) (ToolDefinition, bool) {
	initStaticToolsSchema()
	t, ok := staticToolsSchemaByName[name]
	return t, ok
}

func cloneSchemaValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		for k, val := range x {
			cp[k] = cloneSchemaValue(val)
		}
		return cp
	case []string:
		cp := make([]string, len(x))
		copy(cp, x)
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, val := range x {
			cp[i] = cloneSchemaValue(val)
		}
		return cp
	default:
		return v
	}
}

func cloneToolDefinitions(src []ToolDefinition) []ToolDefinition {
	out := make([]ToolDefinition, len(src))
	for i, item := range src {
		schemaCopy, _ := cloneSchemaValue(item.InputSchema).(map[string]any)
		out[i] = ToolDefinition{
			Name:        item.Name,
			Description: item.Description,
			InputSchema: schemaCopy,
		}
	}
	return out
}

// ToolsSchema 返回全部内置 MCP 工具声明列表（每次返回独立深拷贝，防止调用方修改污染内部静态校验缓存）。
func ToolsSchema() []ToolDefinition {
	initStaticToolsSchema()
	return cloneToolDefinitions(staticToolsSchemaList)
}

func buildStaticToolsSchema() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "pool_overview",
			Description: "查询星穹算力池实时全局总览：多账号计算单元总余额、活跃燃烧速率、预计续航小时、在线节点与显存聚合及运行模型数。",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		},
		{
			Name:        "list_accounts",
			Description: "列出最多 200 个账号的状态、有效批次余额和每小时消耗。已上报余额按从高到低排序，cu_balance_reported 为 false 表示当前没有官方确认的余额；total 为本页返回数，total_accounts 为截断前真实总数，truncated 标识是否截断。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status": map[string]any{"type": "string", "maxLength": 32, "description": "可选状态过滤：active/frozen/paused/expired"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "list_nodes",
			Description: "分页列出显卡节点的显存、负载、状态与独占锁（默认排除 72 小时对账留痕的已确认停机云卡，与 pool_overview 口径一致）。默认最多返回 200 条，total 是筛选后的总数。按更新时间及节点编号倒序排列。",
			InputSchema: paginatedListSchema(map[string]any{
				"status":                   map[string]any{"type": "string", "maxLength": 32, "description": "可选状态过滤：running/warm/stopped/orphan"},
				"source_type":              map[string]any{"type": "string", "maxLength": 32, "description": "可选来源过滤：colab/ssh"},
				"gpu_type":                 map[string]any{"type": "string", "maxLength": 64, "description": "可选显卡型号过滤，如 G4-Blackwell-96GB、L4-24GB、T4-16GB"},
				"include_retained_stopped": map[string]any{"type": "boolean", "description": "是否包含 72 小时对账留痕的已确认停机云卡（默认 false；当显式筛选 status=stopped 时自动包含）"},
			}),
		},
		{
			Name:        "list_models",
			Description: "分页查询在线模型部署的节点、协议和接入地址。默认最多返回 200 条，total 是筛选后的总数。按创建时间及部署编号倒序排列。",
			InputSchema: paginatedListSchema(map[string]any{
				"protocol": map[string]any{"type": "string", "maxLength": 64, "description": "可选协议过滤：openai-chat/openai-image/openai-video/openai-audio"},
			}),
		},
		{
			Name:        "list_recipes",
			Description: "查询模型配方库及六档显卡显存与官方参考费率矩阵（含 G4-Blackwell-96GB 基准 12.35 CU/h）。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"category": map[string]any{"type": "string", "maxLength": 64, "description": "分类不区分大小写，如 llm/uncensored/image/video/audio/custom，省略或填 all 查询全部"},
					"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": maxListPageSize, "default": defaultRecipePageSize, "description": "本页最多返回的条数，total 是筛选后的总数"},
					"offset":   map[string]any{"type": "integer", "minimum": 0, "maximum": maxListPageOffset, "default": 0, "description": "按分类、名称和编号升序排列，跳过前多少条符合条件的配方"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "get_billing_summary",
			Description: "按 UTC 自然日查询当前模式今日及近 N 天消耗、账号有效余额与每小时消耗；默认近 30 天。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"days": map[string]any{"type": "integer", "default": 30, "minimum": 1, "maximum": 365, "description": "统计天数（1~365）"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "exec_code",
			Description: "在指定活跃算力节点执行 Bash 或 Python 代码片段并返回标准输出、标准错误与耗时。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node_id":         map[string]any{"type": "string", "maxLength": 128, "description": "目标节点编号"},
					"language":        map[string]any{"type": "string", "enum": []string{"bash", "python"}, "default": "bash"},
					"code":            map[string]any{"type": "string", "maxLength": 131072, "maxBytes": 131072, "description": "待执行命令或代码（上限 128 KiB）"},
					"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 600, "default": 30},
				},
				"required":             []string{"node_id", "code"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "claim_or_race_gpu",
			Description: "按最低显存与显卡优先级认领空闲可用显卡节点，若暂无空闲卡则自动发起并发抢卡任务。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"min_vram_gb": map[string]any{"type": "number", "exclusiveMinimum": 0, "maximum": 2048, "default": 16, "description": "所需最低显存（GB，大于 0 且不超过 2048）"},
					"gpu_priority": map[string]any{
						"type":     "array",
						"maxItems": maxClaimGPUPriorityItems,
						"items": map[string]any{
							"type":      "string",
							"minLength": 1,
							"maxLength": maxClaimGPUPriorityItemRunes,
						},
						"description": "优先显卡型号顺序（最多 16 项，单项不超过 64 字符，自动去重），如 [\"G4-Blackwell-96GB\",\"A100-80GB\",\"L4\"]",
					},
					"holder": map[string]any{"type": "string", "maxLength": 64, "description": "可选独占锁持有人标识（留空则不加独占锁，上限 64 字符）"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "unlock_node",
			Description: "安全解除指定算力节点的独占锁（仅清空 lock_holder），保留节点继续在线运行及其上已部署的全部模型，绝不触发停机或销毁实例。必须明确提供 holder 以核验锁归属，禁止省略持有人强解他人独占锁。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node_id": map[string]any{"type": "string", "maxLength": 128, "description": "目标算力节点编号"},
					"holder":  map[string]any{"type": "string", "maxLength": 64, "description": "必填锁持有人标识（上限 64 字符，仅在当前持有人匹配时解除，严禁省略持有人强解他人独占锁）"},
					"reason":  map[string]any{"type": "string", "maxLength": 512, "description": "解除独占锁原因说明"},
				},
				"required":             []string{"node_id", "holder"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "release_node",
			Description: "【高危不可逆】停机并回收指定算力节点实例以停止计费，将级联下线该节点上运行的全部在线模型并中断未保存任务。若仅需解除独占锁并保留节点与模型，请改用 unlock_node 工具（或显式传 action=\"unlock\" 且提供 holder）；执行停机必须显式传 confirm_stop=true 或 action=\"stop\"（严禁同时传 action=\"stop\" 与 confirm_stop=false）。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node_id":      map[string]any{"type": "string", "maxLength": 128, "description": "目标算力节点编号"},
					"action":       map[string]any{"type": "string", "enum": []string{"unlock", "stop"}, "description": "动作类型：unlock=仅解除独占锁并保留节点与模型（须传 holder）；stop=停机回收节点并级联下线全部模型"},
					"confirm_stop": map[string]any{"type": "boolean", "default": false, "description": "高危停机二次确认开关：设为 true（或 action=\"stop\" 且未传 confirm_stop=false）才允许真正停机回收并下线全部模型"},
					"force":        map[string]any{"type": "boolean", "default": false, "description": "停机时是否强制忽略独占锁回收释放（仅停机动作生效，禁止与 action=\"unlock\" 混用）"},
					"holder":       map[string]any{"type": "string", "maxLength": 64, "description": "锁持有人标识（上限 64 字符，仅在 action=\"unlock\" 时必填，禁止与停机动作混用）"},
					"reason":       map[string]any{"type": "string", "maxLength": 512, "description": "停机回收或解除独占锁说明"},
				},
				"required":             []string{"node_id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "deploy_recipe",
			Description: "按模型配方编号一键部署至空闲优先显卡节点（支持指定节点、可调参数、确认覆盖独占锁与强行覆盖显存拦截）。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"recipe_id":           map[string]any{"type": "string", "maxLength": 128, "description": "模型配方编号（可先通过 list_recipes 获取）"},
					"node_id":             map[string]any{"type": "string", "maxLength": 128, "description": "可选指定目标节点编号（留空自动优选空闲显卡）"},
					"params":              map[string]any{"type": "object", "description": "可选部署参数覆盖（如 quantization/max_model_len/port）"},
					"force_override":      map[string]any{"type": "boolean", "default": false, "description": "是否强制忽略显存与磁盘安全防爆上限（省略 confirm_locked_node 时兼容旧版覆锁；严禁与 confirm_locked_node=false 同时传入）"},
					"confirm_locked_node": map[string]any{"type": "boolean", "default": false, "description": "是否显式确认在已被独占认领的指定节点上继续部署（无需关闭显存防爆检查；严禁与 force_override=true 反向冲突传入 false）"},
				},
				"required":             []string{"recipe_id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "list_remote_files",
			Description: "只读浏览指定在线算力节点工作目录内的文件与子目录清单。",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node_id": map[string]any{"type": "string", "maxLength": 128, "description": "目标算力节点编号"},
					"path":    map[string]any{"type": "string", "maxLength": 512, "default": "", "description": "相对工作目录路径（留空为默认根目录）"},
				},
				"required":             []string{"node_id"},
				"additionalProperties": false,
			},
		},
	}
}

// RateLimitError 携带触发 MCP 限流时的退避秒数，供 POST /mcp 下发标准 Retry-After 响应头。
type RateLimitError struct {
	RetryAfterSeconds int
	Err               error
}

func (e *RateLimitError) Error() string {
	if e != nil && e.Err != nil {
		return e.Err.Error()
	}
	return "请求频率超出该密钥的每分钟配额限制，请稍后重试"
}

func (e *RateLimitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func rpcOK(id any, result any) []byte {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	return b
}

func rpcErr(id any, code int, message string) []byte {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
	return b
}

// RuntimeMode 统一经由 core.ResolveRuntimeMode 读取当前生效运行模式（优先 runtime_mode，兜底 mode）。
func (s *Service) RuntimeMode(ctx context.Context) core.RuntimeMode {
	if s == nil {
		return core.ModeLive
	}
	if s.store == nil || s.store.Reader() == nil {
		return s.defaultMode
	}
	return core.ResolveRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
}

// validateJSONRPCID 依据 JSON-RPC 2.0 规范校验请求编号 id：仅允许 null、合法数字（<=256 字节）或不超过 256 字节的字符串，
// 拒绝布尔/数组/对象及超长载荷，防止响应体垃圾反射绕过。
func validateJSONRPCID(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	switch trimmed[0] {
	case 'n':
		if bytes.Equal(trimmed, []byte("null")) {
			return json.RawMessage("null"), nil
		}
		return nil, errors.New("无效的请求编号 id")
	case '"':
		var strID string
		if err := json.Unmarshal(trimmed, &strID); err != nil {
			return nil, errors.New("无效的字符串请求编号 id")
		}
		if len(strID) > maxJSONRPCIDBytes || len(trimmed) > maxJSONRPCIDBytes*4 {
			return nil, errors.New("请求编号 id 超出 256 字节上限")
		}
		if len(trimmed) <= maxJSONRPCIDBytes+2 {
			return json.RawMessage(trimmed), nil
		}
		return strID, nil
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		if len(trimmed) > maxJSONRPCIDBytes {
			return nil, errors.New("数字请求编号 id 超出 256 字节上限")
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var num json.Number
		if err := dec.Decode(&num); err != nil {
			return nil, errors.New("无效的数字请求编号 id")
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil, errors.New("无效的数字请求编号 id")
		}
		// 保留原始 JSON 数字切片，避免长整数经过 float64 丢失精度。
		return json.RawMessage(trimmed), nil
	default:
		return nil, errors.New("请求编号 id 仅允许 null、数字或字符串")
	}
}

type rpcDispatchMeta struct {
	methodTag string
	auditCode int
	auditErr  string
}

// HandleJSONRPC 解析并执行单条 JSON-RPC 2.0 MCP 请求，返回响应字节流及是否为无需回包的通知。
// 严格遵循 JSON-RPC 2.0：仅当请求对象中完全缺少 "id" 字段时视为通知（返 202 空体）；显式 "id": null 仍视为请求并回显 "id": null。
func (s *Service) HandleJSONRPC(ctx context.Context, rawBody []byte) ([]byte, bool) {
	resp, isNotif, _ := s.handleJSONRPCWithMeta(ctx, rawBody)
	return resp, isNotif
}

// handleJSONRPCWithMeta 单次解析 JSON-RPC 请求并同步返回审计所需方法标签与状态摘要，消除 HTTP 层重复解析与反序列化开销。
func (s *Service) handleJSONRPCWithMeta(ctx context.Context, rawBody []byte) ([]byte, bool, rpcDispatchMeta) {
	if s == nil {
		msg := "MCP 服务尚未初始化，请稍后重试"
		return rpcErr(nil, -32000, msg), false, rpcDispatchMeta{methodTag: "mcp.invalid", auditCode: http.StatusBadRequest, auditErr: msg}
	}
	var req rpcRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		msg := "JSON-RPC 报文解析失败，请检查请求体格式"
		return rpcErr(nil, -32700, msg), false, rpcDispatchMeta{methodTag: "mcp.invalid", auditCode: http.StatusBadRequest, auditErr: msg}
	}
	rawMethod := strings.TrimSpace(req.Method)
	methodTag := "mcp.invalid"
	if rawMethod != "" {
		methodTag = sanitizeAuditMethod(rawMethod)
	}
	var parsedToolName string
	if rawMethod == "tools/call" && len(req.Params) > 0 {
		var tp struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(req.Params, &tp) == nil && strings.TrimSpace(tp.Name) != "" {
			parsedToolName = strings.TrimSpace(tp.Name)
			methodTag = sanitizeAuditMethod("tools/call:" + parsedToolName)
		}
	}

	hasID := len(req.ID) > 0
	var idVal any
	if hasID {
		var idErr error
		idVal, idErr = validateJSONRPCID(req.ID)
		if idErr != nil {
			msg := "无效的 JSON-RPC 2.0 请求编号 id（仅允许 null、数字或不超过 256 字节的字符串）"
			return rpcErr(nil, -32600, msg), false, rpcDispatchMeta{methodTag: methodTag, auditCode: http.StatusBadRequest, auditErr: msg}
		}
	}
	if req.JSONRPC != "2.0" || rawMethod == "" {
		msg := "无效的 JSON-RPC 2.0 请求（缺少 jsonrpc=2.0 或 method）"
		return rpcErr(idVal, -32600, msg), false, rpcDispatchMeta{methodTag: methodTag, auditCode: http.StatusBadRequest, auditErr: msg}
	}

	// JSON-RPC 2.0 通知帧：请求对象中完全未提供 "id" 成员，服务端不得返回响应体（HTTP 202 Accepted），
	// 审计方法标签显式加 notification: 前缀，避免未执行工具调用的通知帧在审计流水中伪装成已执行调用。
	if !hasID {
		notifTag := sanitizeAuditMethod("notification:" + methodTag)
		return nil, true, rpcDispatchMeta{methodTag: notifTag, auditCode: http.StatusAccepted}
	}

	switch req.Method {
	case "initialize":
		return rpcOK(idVal, map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    "colab-nexus-v2",
				"version": core.Version,
			},
		}), false, rpcDispatchMeta{methodTag: methodTag, auditCode: http.StatusOK}
	case "ping":
		return rpcOK(idVal, map[string]any{}), false, rpcDispatchMeta{methodTag: methodTag, auditCode: http.StatusOK}
	case "tools/list":
		return rpcOK(idVal, map[string]any{
			"tools": ToolsSchemaForScope(isReadOnlyScope(ctx)),
		}), false, rpcDispatchMeta{methodTag: methodTag, auditCode: http.StatusOK}
	case "tools/call":
		resp, auditCode, auditErr := s.handleToolCallWithMeta(ctx, idVal, req.Params)
		return resp, false, rpcDispatchMeta{methodTag: methodTag, auditCode: auditCode, auditErr: auditErr}
	default:
		msg := fmt.Sprintf("不支持的 MCP 方法：%s", sanitizeAuditMethod(req.Method))
		return rpcErr(idVal, -32601, msg), false, rpcDispatchMeta{methodTag: methodTag, auditCode: http.StatusBadRequest, auditErr: msg}
	}
}

func (s *Service) handleToolCall(ctx context.Context, id any, rawParams json.RawMessage) []byte {
	resp, _, _ := s.handleToolCallWithMeta(ctx, id, rawParams)
	return resp
}

func (s *Service) handleToolCallWithMeta(ctx context.Context, id any, rawParams json.RawMessage) ([]byte, int, string) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if len(rawParams) == 0 || json.Unmarshal(rawParams, &params) != nil || strings.TrimSpace(params.Name) == "" {
		msg := "tools/call 必须提供非空工具名称 name"
		return rpcErr(id, -32602, msg), http.StatusBadRequest, msg
	}
	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}

	toolName := strings.TrimSpace(params.Name)
	if isReadOnlyScope(ctx) && IsWriteTool(toolName) {
		msg := fmt.Sprintf("当前密钥仅拥有只读 MCP 权限（mcp_read），禁止调用写操作或远端触达工具「%s」，请更换包含完整 mcp 作用域的密钥", sanitizeAuditMethod(toolName))
		return rpcErr(id, ErrCodeForbidden, msg), http.StatusForbidden, msg
	}

	if err := validateToolArguments(toolName, params.Arguments); err != nil {
		msg := err.Error()
		return rpcOK(id, map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": msg}}}), http.StatusBadRequest, msg
	}
	var data map[string]any
	var err error
	switch toolName {
	case "pool_overview":
		data, err = s.toolPoolOverview(ctx)
	case "list_accounts":
		data, err = s.toolListAccounts(ctx, params.Arguments)
	case "list_nodes":
		data, err = s.toolListNodes(ctx, params.Arguments)
	case "list_models":
		data, err = s.toolListModels(ctx, params.Arguments)
	case "list_recipes":
		data, err = s.toolListRecipes(ctx, params.Arguments)
	case "get_billing_summary":
		data, err = s.toolBillingSummary(ctx, params.Arguments)
	case "exec_code":
		data, err = s.toolExecCode(ctx, params.Arguments)
	case "claim_or_race_gpu":
		data, err = s.toolClaimOrRaceGPU(ctx, params.Arguments)
	case "unlock_node":
		data, err = s.toolUnlockNode(ctx, params.Arguments)
	case "release_node":
		data, err = s.toolReleaseNode(ctx, params.Arguments)
	case "deploy_recipe":
		data, err = s.toolDeployRecipe(ctx, params.Arguments)
	case "list_remote_files":
		data, err = s.toolListRemoteFiles(ctx, params.Arguments)
	default:
		msg := fmt.Sprintf("未注册的 MCP 工具：%s", sanitizeAuditMethod(params.Name))
		return rpcErr(id, -32602, msg), http.StatusBadRequest, msg
	}

	if err != nil {
		safeMsg := sanitizeToolError(toolName, err)
		return rpcOK(id, map[string]any{
			"isError": true,
			"content": []map[string]any{{"type": "text", "text": safeMsg}},
		}), http.StatusBadRequest, safeMsg
	}
	return marshalBoundedToolOK(id, toolName, data), http.StatusOK, ""
}

// truncateUTF8Bytes 按最大字节数安全截断 UTF-8 文本，绝不在多字节字符中间切分。
func truncateUTF8Bytes(raw string, maxBytes int, suffix string) (string, bool) {
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return raw, false
	}
	cut := maxBytes - len(suffix)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut] + suffix, true
}

// marshalBoundedToolOK 对 MCP 工具结果施加 2 MiB 响应体硬上限，避免超大载荷在 content.text 与 structuredContent 双份序列化下放大触发 OOM。
func marshalBoundedToolOK(id any, toolName string, data map[string]any) []byte {
	encode := func(payload map[string]any, indent bool) []byte {
		var textBytes []byte
		if indent {
			textBytes, _ = json.MarshalIndent(payload, "", "  ")
		} else {
			textBytes, _ = json.Marshal(payload)
		}
		return rpcOK(id, map[string]any{
			"isError":           false,
			"content":           []map[string]any{{"type": "text", "text": string(textBytes)}},
			"structuredContent": payload,
		})
	}
	compactRaw, _ := json.Marshal(data)
	// 小载荷（<= 64 KiB）保留美观缩进，大载荷自动切换紧凑 JSON 避免空白翻倍。
	if len(compactRaw) <= 64*1024 {
		if resp := encode(data, true); len(resp) <= maxMCPResponseBytes {
			return resp
		}
	}
	if resp := encode(data, false); len(resp) <= maxMCPResponseBytes {
		return resp
	}
	// 超出 2 MiB 硬上限时，优先对顶层超长字符串字段按 UTF-8 边界安全截断并标注 truncated=true。
	trimmed := make(map[string]any, len(data)+1)
	const suffix = "\n…（MCP 响应超限已截断）"
	for k, v := range data {
		if s, ok := v.(string); ok && len(s) > maxMCPToolFieldBytes {
			s, _ = truncateUTF8Bytes(s, maxMCPToolFieldBytes, suffix)
			trimmed[k] = s
			continue
		}
		trimmed[k] = v
	}
	trimmed["truncated"] = true
	if resp := encode(trimmed, false); len(resp) <= maxMCPResponseBytes {
		return resp
	}
	// 兜底硬顶：若非字符串结构仍超 2 MiB，返回精简可解析的截断摘要对象。
	fallback := map[string]any{
		"truncated": true,
		"tool":      toolName,
		"message":   "工具返回内容超过 2 MiB 响应体安全上限，已自动截断，请缩小查询范围或分页获取",
	}
	return encode(fallback, false)
}

// sanitizeAuditMethod 清洗并截断方法名/工具名至 128 个安全有效字符，防止只读密钥向审计列写入近 1 MiB 垃圾文本。
func sanitizeAuditMethod(raw string) string {
	valid := strings.ToValidUTF8(strings.TrimSpace(raw), "")
	var b strings.Builder
	count := 0
	for _, r := range valid {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		count++
		if count >= maxMCPAuditMethodRunes {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "mcp"
	}
	return out
}

func truncateValidUTF8(raw string, maxRunes int) string {
	valid := strings.ReplaceAll(strings.ToValidUTF8(strings.TrimSpace(raw), ""), "\x00", "")
	if maxRunes <= 0 || valid == "" {
		return ""
	}
	r := []rune(valid)
	if len(r) > maxRunes {
		return string(r[:maxRunes])
	}
	return valid
}

func (s *Service) recordMCPAudit(ctx context.Context, keyID, method string, statusCode int, latencyMS int64, errMsg string) {
	s.recordMCPAuditWithSource(ctx, "", keyID, method, statusCode, latencyMS, errMsg)
}

func (s *Service) recordMCPAuditWithSource(ctx context.Context, clientSource, keyID, method string, statusCode int, latencyMS int64, errMsg string) {
	if s == nil {
		return
	}
	cleanKeyID := strings.ReplaceAll(strings.ToValidUTF8(strings.TrimSpace(keyID), ""), "\x00", "")
	cleanSource := strings.TrimSpace(clientSource)

	// 所有未识别身份的匿名拒绝、前置限流与存储故障（401/403/429/503 且 cleanKeyID == ""）统一归入匿名限流桶，
	// 确保 s.deniedAudit 仅服务于已识别密钥（cleanKeyID != ""）的 403/429 审计，并阻断存储抖动时 503 审计反噬数据库。
	isAnonUnauth := cleanKeyID == "" && (statusCode == http.StatusUnauthorized || statusCode == http.StatusTooManyRequests || statusCode == http.StatusForbidden || statusCode == http.StatusServiceUnavailable)
	isExpiredKey := statusCode == http.StatusUnauthorized && cleanKeyID != ""
	isDeniedOrLimited := cleanKeyID != "" && (statusCode == http.StatusForbidden || statusCode == http.StatusTooManyRequests)
	isSampledReject := isAnonUnauth || isExpiredKey || isDeniedOrLimited

	switch {
	case isAnonUnauth:
		// 匿名未认证 401 与无凭证前置限流 429 独立走来源 IP + 全局 30/min 匿名限流池，绝不消耗已识别拒绝桶配额。
		if s.unauthAudit != nil && !s.unauthAudit.allow(cleanSource) {
			s.droppedUnauthAudits.Add(1)
			return
		}
	case isExpiredKey:
		// 已识别过期密钥 401 使用独立采样桶按 keyID 计配额，匿名扫描洪峰无法饿死过期密钥审计。
		if s.expiredKeyAudit != nil && !s.expiredKeyAudit.allow("expired:"+cleanKeyID) {
			s.droppedRejectAudits.Add(1)
			return
		}
	case isDeniedOrLimited:
		// 已识别密钥的 403 越权与 429 限流纳入独立采样限流，防止高频刷爆审计表或挤丢正常推理计量。
		limitKey := fmt.Sprintf("key:%s:%d", cleanKeyID, statusCode)
		if s.deniedAudit != nil && !s.deniedAudit.allow(limitKey) {
			s.droppedRejectAudits.Add(1)
			return
		}
	}

	cleanMethod := sanitizeAuditMethod(method)
	// 审计落库前统一执行凭据/连接串脱敏、空字节剥离与按字符截断，杜绝明文凭据残留及非法 UTF-8。
	cleanErr := truncateValidUTF8(redactSensitiveErrorText(errMsg), maxMCPAuditErrRunes)

	auditTimeout := 3 * time.Second
	if isSampledReject && s.logRequest == nil {
		// 未注入异步日志队列时对拒绝类直写采用极短超时，严禁长时间阻塞请求主路径。
		auditTimeout = 500 * time.Millisecond
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
	defer cancel()

	if s.logRequest != nil {
		s.logRequest(auditCtx, cleanKeyID, cleanMethod, statusCode, latencyMS, cleanErr)
		return
	}
	if s.store == nil || s.store.SQL == nil {
		return
	}
	if isSampledReject {
		// 未注入异步队列时，401/403/429 写库采用非阻塞并发闸门 + 单次直写（严禁 3 次同步重试），存在写锁竞争立即丢弃防 DoS。
		if s.unauthWriteSem != nil {
			select {
			case s.unauthWriteSem <- struct{}{}:
				defer func() { <-s.unauthWriteSem }()
			default:
				if isAnonUnauth {
					s.droppedUnauthAudits.Add(1)
				} else {
					s.droppedRejectAudits.Add(1)
				}
				return
			}
		}
		mode := string(s.RuntimeMode(auditCtx))
		logID := "req-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		_, _ = s.store.SQL.ExecContext(
			auditCtx,
			`INSERT INTO gateway_requests (
				id, protocol, model, node_id, key_id, routing_strategy,
				status_code, prompt_tokens, completion_tokens, latency_ms, mode, error_message, created_at
			) VALUES (?, 'mcp', ?, NULL, NULLIF(?, ''), 'mcp_direct', ?, 0, 0, ?, ?, NULLIF(?, ''), ?)`,
			logID, cleanMethod, cleanKeyID, statusCode, latencyMS, mode, cleanErr, core.UTCNowISO(),
		)
		return
	}

	mode := string(s.RuntimeMode(auditCtx))
	logID := "req-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	_ = db.RunWithRetry(auditCtx, 3, func() error {
		_, err := s.store.SQL.ExecContext(
			auditCtx,
			`INSERT INTO gateway_requests (
				id, protocol, model, node_id, key_id, routing_strategy,
				status_code, prompt_tokens, completion_tokens, latency_ms, mode, error_message, created_at
			) VALUES (?, 'mcp', ?, NULL, NULLIF(?, ''), 'mcp_direct', ?, 0, 0, ?, ?, NULLIF(?, ''), ?)`,
			logID, cleanMethod, cleanKeyID, statusCode, latencyMS, mode, cleanErr, core.UTCNowISO(),
		)
		return err
	})
}

// WithOriginSettings 仅保存地址解析需要的设置。
func WithOriginSettings(s core.Settings) Option {
	return func(svc *Service) {
		svc.originSettings = core.Settings{PublicBaseURL: s.PublicBaseURL, TrustProxyHeaders: s.TrustProxyHeaders, TrustedProxies: s.TrustedProxies}
	}
}

type originKey struct{}

func RequestOrigin(ctx context.Context) string {
	origin, _ := ctx.Value(originKey{}).(string)
	return origin
}

type confirmLockedNodeKey struct{}

// WithConfirmLockedNode 在上下文中透传 deploy_recipe 的独占锁覆盖确认标记（保持 RecipeDeployer 签名向后兼容）。
func WithConfirmLockedNode(ctx context.Context, confirm bool) context.Context {
	return context.WithValue(ctx, confirmLockedNodeKey{}, confirm)
}

// ConfirmLockedNode 读取 deploy_recipe 是否显式确认在已锁定指定节点上部署。
func ConfirmLockedNode(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(confirmLockedNodeKey{}).(bool)
	return v
}
