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
	serverResolveCacheTTL     = 10 * time.Minute
	staleProxyTestThreshold   = 24 * time.Hour
)

type resolvedServerCacheEntry struct {
	ips       []netip.Addr
	expiresAt time.Time
}

type selfLoopDetector struct {
	mu             sync.RWMutex
	fixedIPs       map[netip.Addr]struct{} // 测试或环境变量显式注入的本机公网地址集合
	autoAllowed    bool                    // 仅在实机默认测活地址且未注入固定地址时允许异步探测公网出口
	localIPsOnce   sync.Once
	localIPs       []netip.Addr
	probedIPs      []netip.Addr
	probedAt       time.Time
	probing        bool
	resolver       func(ctx context.Context, host string) ([]netip.Addr, error)
	resolveCacheMu sync.RWMutex
	resolveCache   map[string]resolvedServerCacheEntry
}

func newSelfLoopDetector(cfg serviceConfig) *selfLoopDetector {
	d := &selfLoopDetector{
		autoAllowed:  len(cfg.hostPublicIPs) == 0 && cfg.testTargetURL == proxycore.ColabHealthTestURL && cfg.hostResolver == nil,
		resolver:     cfg.hostResolver,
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
	d.mu.RLock()
	for _, ip := range d.probedIPs {
		out[ip] = struct{}{}
	}
	needRefresh := d.autoAllowed && !d.probing && (d.probedAt.IsZero() || time.Since(d.probedAt) >= hostEgressRefreshInterval)
	d.mu.RUnlock()

	if needRefresh {
		d.triggerBackgroundProbe()
	}
	return out
}

func (d *selfLoopDetector) triggerBackgroundProbe() {
	d.mu.Lock()
	if d.probing || !d.autoAllowed || (!d.probedAt.IsZero() && time.Since(d.probedAt) < hostEgressRefreshInterval) {
		d.mu.Unlock()
		return
	}
	d.probing = true
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			d.probing = false
			d.probedAt = time.Now().UTC()
			d.mu.Unlock()
		}()
		ips := probePublicEgressIP()
		if len(ips) == 0 {
			return
		}
		d.mu.Lock()
		d.probedIPs = ips
		d.mu.Unlock()
	}()
}

func (d *selfLoopDetector) resolveHostCached(rawHost string) []netip.Addr {
	host := strings.ToLower(strings.Trim(strings.TrimSpace(rawHost), "[]"))
	if host == "" {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip.Unmap()}
	}
	now := time.Now().UTC()
	d.resolveCacheMu.RLock()
	if entry, ok := d.resolveCache[host]; ok && now.Before(entry.expiresAt) {
		d.resolveCacheMu.RUnlock()
		return entry.ips
	}
	d.resolveCacheMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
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
		ttl = 30 * time.Second
	}
	d.resolveCacheMu.Lock()
	if len(d.resolveCache) > 256 {
		clear(d.resolveCache)
	}
	d.resolveCache[host] = resolvedServerCacheEntry{ips: clean, expiresAt: now.Add(ttl)}
	d.resolveCacheMu.Unlock()
	return clean
}

// isSelfLoopServer 判断某个代理节点服务器是否指向控制面宿主机自身公网出口。
func (d *selfLoopDetector) isSelfLoopServer(server string) bool {
	if d == nil {
		return false
	}
	hostIPs := d.hostPublicIPSet()
	if len(hostIPs) == 0 {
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
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	return !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsMulticast() && !ip.IsUnspecified()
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

func probePublicEgressIP() []netip.Addr {
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}
	for _, endpoint := range []string{"https://api.ipify.org", "https://ifconfig.me/ip"} {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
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
		s.selfLoop = newSelfLoopDetector(s.cfg)
	})
	return s.selfLoop
}

func (s *Service) isSelfLoopServer(server string) bool {
	return s.detector().isSelfLoopServer(server)
}

func (s *Service) annotateNodesSelfLoop(nodes []NodeOut) {
	det := s.detector()
	for i := range nodes {
		nodes[i].SelfLoop = det.isSelfLoopServer(nodes[i].serverRaw)
	}
}
