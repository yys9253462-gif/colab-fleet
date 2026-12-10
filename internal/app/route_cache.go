package app

import (
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const routeCacheTTL = 15 * time.Second

type resolvedRoute struct {
	sourceType string
	opts       colab.TunnelConnectOptions
	sshOpts    colab.SSHDirectOptions
	remotePort int
	nodeID     string
	expiresAt  time.Time
}

// routeCache 缓存部署到隧道参数与远端端口的解析结果。命中后仍经 TunnelManager 建立或复用转发，
// 隧道失效时转发报错、调用方回退完整解析并清除该节点缓存；节点被显式失效时同步清除。
type routeCache struct {
	mu      sync.Mutex
	entries map[string]resolvedRoute
}

func (c *routeCache) get(key string) (resolvedRoute, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.entries[key]
	if !ok || time.Now().After(r.expiresAt) {
		if ok {
			delete(c.entries, key)
		}
		return resolvedRoute{}, false
	}
	return r, true
}

func (c *routeCache) put(key, nodeID string, r resolvedRoute) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]resolvedRoute)
	}
	if len(c.entries) > 512 {
		now := time.Now()
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
			}
		}
	}
	r.nodeID = nodeID
	r.expiresAt = time.Now().Add(routeCacheTTL)
	c.entries[key] = r
}

func (c *routeCache) dropNode(nodeID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.entries {
		if v.nodeID == nodeID {
			delete(c.entries, k)
		}
	}
}
