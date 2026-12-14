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
// 隧道失效时转发报错、调用方回退完整解析并清除该节点缓存；节点被显式失效时同步清除并递增节点代际版本号，
// 防止慢请求在缓存失效后把旧凭据或旧配置回写进缓存。
type routeCache struct {
	mu      sync.Mutex
	entries map[string]resolvedRoute
	nodeGen map[string]uint64
}

func (c *routeCache) gen(nodeID string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nodeGen == nil {
		return 0
	}
	return c.nodeGen[nodeID]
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
	c.putLocked(key, nodeID, r)
}

// putIfGen 仅当节点代际与开始解析时一致时才写入缓存；若在途期间已触发 dropNode 则拒绝回写旧凭据。
func (c *routeCache) putIfGen(key, nodeID string, expectedGen uint64, r resolvedRoute) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	var current uint64
	if c.nodeGen != nil {
		current = c.nodeGen[nodeID]
	}
	if current != expectedGen {
		return false
	}
	c.putLocked(key, nodeID, r)
	return true
}

func (c *routeCache) putLocked(key, nodeID string, r resolvedRoute) {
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
	if c.nodeGen == nil {
		c.nodeGen = make(map[string]uint64)
	}
	c.nodeGen[nodeID]++
	for k, v := range c.entries {
		if v.nodeID == nodeID {
			delete(c.entries, k)
		}
	}
}
