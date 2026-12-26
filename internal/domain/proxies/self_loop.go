package proxies

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

const (
	hostEgressRefreshInterval = 30 * time.Minute
	hostEgressRetryInterval   = 2 * time.Minute
	serverResolveCacheTTL     = 10 * time.Minute
	serverResolveFailTTL      = 30 * time.Second
	serverResolveCacheMaxSize = 2048
	asyncResolveConcurrency   = 4
	asyncResolveQueueSize     = 256
	asyncResolveTimeout       = 2 * time.Second
	syncResolveTimeout        = 350 * time.Millisecond
	staleProxyTestThreshold   = 24 * time.Hour
)

type resolvedServerCacheEntry struct {
	ips        []netip.Addr
	expiresAt  time.Time
	lastAccess int64
}

type selfLoopDetector struct {
	mu              sync.RWMutex
	fixedIPs        map[netip.Addr]struct{} // 测试或环境变量显式注入的本机公网地址集合
	autoAllowed     bool                    // 仅在实机默认测活地址且未注入固定地址时允许异步探测公网出口
	localIPsOnce    sync.Once
	localIPs        []netip.Addr
	probedIPs       []netip.Addr
	probedAt        time.Time
	probedSuccess   bool
	probing         bool
	stopped         bool
	probeFunc       func(ctx context.Context) []netip.Addr
	resolver        func(ctx context.Context, host string) ([]netip.Addr, error)
	asyncHotPath    bool // 生产系统 DNS 走非阻塞后台刷新；单测注入 resolver 保持同步可观测
	rootCtx         context.Context
	asyncWorkerOnce sync.Once
	asyncQueue      chan string
	workerWG        sync.WaitGroup
	inFlightMu      sync.Mutex
	inFlight        map[string]chan struct{}
	resolveCacheMu  sync.RWMutex
	resolveCache    map[string]resolvedServerCacheEntry
}

func newSelfLoopDetector(cfg serviceConfig) *selfLoopDetector {
	return newSelfLoopDetectorWithContext(cfg, context.Background())
}

func newSelfLoopDetectorWithContext(cfg serviceConfig, rootCtx context.Context) *selfLoopDetector {
	if rootCtx == nil {
		rootCtx = context.Background()
	}
	d := &selfLoopDetector{
		autoAllowed:  len(cfg.hostPublicIPs) == 0 && cfg.testTargetURL == proxycore.ColabHealthTestURL && cfg.hostResolver == nil,
		probeFunc:    probePublicEgressIP,
		resolver:     cfg.hostResolver,
		asyncHotPath: cfg.hostResolver == nil,
		rootCtx:      rootCtx,
		asyncQueue:   make(chan string, asyncResolveQueueSize),
		inFlight:     make(map[string]chan struct{}),
		resolveCache: make(map[string]resolvedServerCacheEntry),
	}
	if len(cfg.hostPublicIPs) > 0 {
		d.fixedIPs = make(map[netip.Addr]struct{}, len(cfg.hostPublicIPs))
		for _, raw := range cfg.hostPublicIPs {
			if ip, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil {
				d.fixedIPs[ip.Unmap()] = struct{}{}
			}
		}
	}
	return d
}

// shouldRefreshEgressLocked 判定是否需要发起新一轮后台公网出口探测：
// 上次探测成功按 30 分钟长周期刷新；上次探测失败则仅冷却 2 分钟短退避即可重试。
func (d *selfLoopDetector) shouldRefreshEgressLocked(now time.Time) bool {
	if !d.autoAllowed || d.probing {
		return false
	}
	if d.probedAt.IsZero() {
		return true
	}
	interval := hostEgressRetryInterval
	if d.probedSuccess {
		interval = hostEgressRefreshInterval
	}
	return now.Sub(d.probedAt) >= interval
}

// hostPublicIPSet 返回当前已知的服务器自身公网出口地址集合（热路径纯内存零阻塞）。
func (d *selfLoopDetector) hostPublicIPSet() map[netip.Addr]struct{} {
	if d == nil {
		return nil
	}
	if len(d.fixedIPs) > 0 {
		return d.fixedIPs
	}
	out := make(map[netip.Addr]struct{})
	d.localIPsOnce.Do(func() {
		d.localIPs = detectLocalPublicInterfaceIPs()
	})
	for _, ip := range d.localIPs {
		out[ip] = struct{}{}
	}
	for _, raw := range strings.Split(os.Getenv("COLAB_NEXUS_PUBLIC_IP"), ",") {
		if ip, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil && isPublicEgressIP(ip.Unmap()) {
			out[ip.Unmap()] = struct{}{}
		}
	}
	if baseRaw := strings.TrimSpace(os.Getenv("COLAB_NEXUS_PUBLIC_BASE_URL")); baseRaw != "" {
		if u, err := url.Parse(baseRaw); err == nil && u.Hostname() != "" {
			for _, ip := range d.resolveHostCached(u.Hostname()) {
				if isPublicEgressIP(ip) {
					out[ip] = struct{}{}
				}
			}
		}
	}
	now := time.Now().UTC()
	d.mu.RLock()
	for _, ip := range d.probedIPs {
		out[ip] = struct{}{}
	}
	needRefresh := d.shouldRefreshEgressLocked(now)
	d.mu.RUnlock()

	if needRefresh {
		d.triggerBackgroundProbe()
	}
	return out
}

func (d *selfLoopDetector) triggerBackgroundProbe() {
	now := time.Now().UTC()
	d.mu.Lock()
	if d.stopped || d.rootCtx.Err() != nil || !d.shouldRefreshEgressLocked(now) {
		d.mu.Unlock()
		return
	}
	d.probing = true
	probeFn := d.probeFunc
	if probeFn == nil {
		probeFn = probePublicEgressIP
	}
	rootCtx := d.rootCtx
	d.workerWG.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.workerWG.Done()
		ips := probeFn(rootCtx)
		finishedAt := time.Now().UTC()
		d.mu.Lock()
		d.probing = false
		if len(ips) > 0 {
			d.probedAt = finishedAt
			d.probedIPs = ips
			d.probedSuccess = true
		} else if rootCtx.Err() == nil {
			d.probedAt = finishedAt
			d.probedSuccess = false
		}
		d.mu.Unlock()
	}()
}

func (d *selfLoopDetector) resolveHostCached(rawHost string) []netip.Addr {
	host := strings.ToLower(strings.TrimRight(strings.Trim(strings.TrimSpace(rawHost), "[]"), "."))
	if host == "" {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip.Unmap()}
	}
	now := time.Now().UTC()
	d.resolveCacheMu.RLock()
	entry, ok := d.resolveCache[host]
	d.resolveCacheMu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.ips
	}
	// 生产系统 DNS 热路径采用 stale-while-revalidate 异步刷新：
	// 未命中先按非自环返回，已过期则返回陈旧值并投递后台受限协程刷新，彻底消除热路径同步 DNS 阻塞。
	if d.asyncHotPath {
		d.enqueueAsyncResolve(host)
		if ok {
			return entry.ips
		}
		return nil
	}
	return d.resolveHostSyncSingleFlight(host)
}

func (d *selfLoopDetector) ensureAsyncWorkers() {
	d.asyncWorkerOnce.Do(func() {
		d.mu.Lock()
		if d.stopped || d.rootCtx.Err() != nil {
			d.mu.Unlock()
			return
		}
		d.workerWG.Add(asyncResolveConcurrency)
		d.mu.Unlock()
		for i := 0; i < asyncResolveConcurrency; i++ {
			go func() {
				defer d.workerWG.Done()
				for {
					select {
					case <-d.rootCtx.Done():
						return
					case host := <-d.asyncQueue:
						func() {
							defer func() {
								d.inFlightMu.Lock()
								done := d.inFlight[host]
								delete(d.inFlight, host)
								d.inFlightMu.Unlock()
								if done != nil {
									close(done)
								}
							}()
							d.lookupAndCacheWithTimeout(host, asyncResolveTimeout)
						}()
					}
				}
			}()
		}
	})
}

func (d *selfLoopDetector) waitWorkers() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.stopped = true
	d.mu.Unlock()
	d.workerWG.Wait()
}

func (d *selfLoopDetector) enqueueAsyncResolve(host string) {
	if d == nil || d.rootCtx.Err() != nil {
		return
	}
	d.ensureAsyncWorkers()
	d.inFlightMu.Lock()
	if _, running := d.inFlight[host]; running {
		d.inFlightMu.Unlock()
		return
	}
	done := make(chan struct{})
	d.inFlight[host] = done
	select {
	case d.asyncQueue <- host:
		d.inFlightMu.Unlock()
	default:
		// 仅在 256 槽有界队列全满时丢弃并立即清理去重位，避免超额堆积同时保证普通多域名池全部排队消费。
		delete(d.inFlight, host)
		d.inFlightMu.Unlock()
		close(done)
	}
}

func (d *selfLoopDetector) prewarmHosts(hosts []string) {
	if d == nil || !d.asyncHotPath || len(hosts) == 0 || d.rootCtx.Err() != nil {
		return
	}
	seen := make(map[string]struct{}, len(hosts))
	now := time.Now().UTC()
	for _, rawHost := range hosts {
		host := strings.ToLower(strings.TrimRight(strings.Trim(strings.TrimSpace(rawHost), "[]"), "."))
		if host == "" {
			continue
		}
		if _, err := netip.ParseAddr(host); err == nil {
			continue
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		d.resolveCacheMu.RLock()
		entry, ok := d.resolveCache[host]
		d.resolveCacheMu.RUnlock()
		if ok && now.Before(entry.expiresAt) {
			continue
		}
		d.enqueueAsyncResolve(host)
	}
}

func (d *selfLoopDetector) resolveHostSyncSingleFlight(host string) []netip.Addr {
	d.inFlightMu.Lock()
	if waitCh, running := d.inFlight[host]; running {
		d.inFlightMu.Unlock()
		<-waitCh
		d.resolveCacheMu.RLock()
		entry := d.resolveCache[host]
		d.resolveCacheMu.RUnlock()
		return entry.ips
	}
	done := make(chan struct{})
	d.inFlight[host] = done
	d.inFlightMu.Unlock()

	defer func() {
		d.inFlightMu.Lock()
		delete(d.inFlight, host)
		d.inFlightMu.Unlock()
		close(done)
	}()
	return d.lookupAndCacheWithTimeout(host, syncResolveTimeout)
}

func (d *selfLoopDetector) lookupAndCache(host string) []netip.Addr {
	return d.lookupAndCacheWithTimeout(host, asyncResolveTimeout)
}

func (d *selfLoopDetector) lookupAndCacheWithTimeout(host string, timeout time.Duration) []netip.Addr {
	baseCtx := d.rootCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(baseCtx, timeout)
	defer cancel()
	var addrs []netip.Addr
	var err error
	if d.resolver != nil {
		addrs, err = d.resolver(ctx, host)
	} else {
		addrs, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
	var clean []netip.Addr
	if err == nil {
		for _, a := range addrs {
			clean = append(clean, a.Unmap())
		}
	}
	ttl := serverResolveCacheTTL
	if len(clean) == 0 {
		ttl = serverResolveFailTTL
	}
	now := time.Now().UTC()
	d.resolveCacheMu.Lock()
	d.storeResolveCacheLocked(host, clean, ttl, now)
	d.resolveCacheMu.Unlock()
	return clean
}

// storeResolveCacheLocked 有界写入解析缓存：超限时先淘汰过期条目，仍超限则仅局部淘汰最老条目，严禁整表 clear 引发雪崩。
func (d *selfLoopDetector) storeResolveCacheLocked(host string, ips []netip.Addr, ttl time.Duration, now time.Time) {
	if d.resolveCache == nil {
		d.resolveCache = make(map[string]resolvedServerCacheEntry)
	}
	if _, exists := d.resolveCache[host]; !exists && len(d.resolveCache) >= serverResolveCacheMaxSize {
		for k, v := range d.resolveCache {
			if !now.Before(v.expiresAt) {
				delete(d.resolveCache, k)
			}
		}
		if len(d.resolveCache) >= serverResolveCacheMaxSize {
			evictTarget := serverResolveCacheMaxSize / 8
			if evictTarget < 1 {
				evictTarget = 1
			}
			for evicted := 0; evicted < evictTarget && len(d.resolveCache) > 0; evicted++ {
				var oldestKey string
				var oldestTS int64
				first := true
				for k, v := range d.resolveCache {
					if first || v.lastAccess < oldestTS {
						first = false
						oldestKey = k
						oldestTS = v.lastAccess
					}
				}
				if oldestKey != "" {
					delete(d.resolveCache, oldestKey)
				}
			}
		}
	}
	d.resolveCache[host] = resolvedServerCacheEntry{
		ips:        ips,
		expiresAt:  now.Add(ttl),
		lastAccess: now.UnixNano(),
	}
}

// isSelfLoopServer 判断某个代理节点服务器是否指向控制面宿主机自身公网出口。
func (d *selfLoopDetector) isSelfLoopServer(server string) bool {
	if d == nil {
		return false
	}
	hostIPs := d.hostPublicIPSet()
	return d.isSelfLoopWithHostIPs(server, hostIPs)
}

// isSelfLoopWithHostIPs 复用已预计算的宿主机公网 IP 集合执行单节点判定，避免批量循环内重复读取环境变量。
func (d *selfLoopDetector) isSelfLoopWithHostIPs(server string, hostIPs map[netip.Addr]struct{}) bool {
	if d == nil || len(hostIPs) == 0 {
		return false
	}
	targetIPs := d.resolveHostCached(server)
	if len(targetIPs) == 0 {
		return false
	}
	for _, tip := range targetIPs {
		if _, match := hostIPs[tip]; match {
			return true
		}
	}
	return false
}

func isPublicEgressIP(ip netip.Addr) bool {
	return proxycore.IsPublicSafeIP(ip)
}

func detectLocalPublicInterfaceIPs() []netip.Addr {
	ifAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range ifAddrs {
		var rawIP net.IP
		switch v := a.(type) {
		case *net.IPNet:
			rawIP = v.IP
		case *net.IPAddr:
			rawIP = v.IP
		}
		if rawIP == nil {
			continue
		}
		if addr, ok := netip.AddrFromSlice(rawIP); ok && isPublicEgressIP(addr.Unmap()) {
			out = append(out, addr.Unmap())
		}
	}
	return out
}

func probePublicEgressIP(parentCtx context.Context) []netip.Addr {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return nil
	}
	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: transport,
	}
	for _, endpoint := range []string{"https://api.ipify.org", "https://ifconfig.me/ip"} {
		if parentCtx.Err() != nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(parentCtx, 2*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			cancel()
			continue
		}
		req.Header.Set("User-Agent", "colab-nexus-v2-egress-check/2.0")
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		body, rErr := io.ReadAll(io.LimitReader(resp.Body, 128))
		_ = resp.Body.Close()
		cancel()
		if rErr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		if ip, pErr := netip.ParseAddr(strings.TrimSpace(string(body))); pErr == nil && isPublicEgressIP(ip.Unmap()) {
			return []netip.Addr{ip.Unmap()}
		}
	}
	return nil
}

func (s *Service) detector() *selfLoopDetector {
	s.selfLoopOnce.Do(func() {
		s.selfLoop.Store(newSelfLoopDetectorWithContext(s.cfg, s.rootContext()))
	})
	return s.selfLoop.Load()
}

func (s *Service) prewarmSelfLoopHosts(hosts []string) {
	if s == nil || len(hosts) == 0 {
		return
	}
	s.detector().prewarmHosts(hosts)
}

func (s *Service) isSelfLoopServer(server string) bool {
	return s.detector().isSelfLoopServer(server)
}

func (s *Service) annotateNodesSelfLoop(nodes []NodeOut) {
	if len(nodes) == 0 {
		return
	}
	det := s.detector()
	hostIPs := det.hostPublicIPSet()
	if len(hostIPs) == 0 {
		return
	}
	for i := range nodes {
		nodes[i].SelfLoop = det.isSelfLoopWithHostIPs(nodes[i].serverRaw, hostIPs)
	}
}
