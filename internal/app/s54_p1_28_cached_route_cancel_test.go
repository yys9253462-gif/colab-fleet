package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P128CachedRouteCancelDoesNotDestroyHealthyTunnel 验证 P1-28：
// 网关热路由缓存命中时，客户端请求主动取消或短超时必须直接返回错误，
// 严禁调用 invalidateNodeTunnelAndRoute 拆毁共享持久化隧道或失效热路由缓存；
// 非调用方取消引起的真实隧道故障仍正常失效缓存与隧道。
func TestS54P128CachedRouteCancelDoesNotDestroyHealthyTunnel(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	bridge := newColabRuntimeBridge(a.Store, a.Vault, a.Accounts, a.Tunnels)

	const (
		depID       = "dep-p128"
		nodeID      = "node-p128"
		endpointURL = "https://runtime.example.invalid"
		protocol    = "openai"
	)
	cacheKey := depID + "|" + nodeID + "|" + protocol + "|" + endpointURL
	seedCache := func() uint64 {
		gen := bridge.routeCache.gen(nodeID)
		bridge.routeCache.putIfGen(cacheKey, nodeID, gen, resolvedRoute{
			sourceType: "colab",
			opts: colab.TunnelConnectOptions{
				NodeID:     nodeID,
				ProxyURL:   endpointURL,
				ProxyToken: "FAKE-P128-TOKEN-TEST-ONLY",
				SSHUser:    "root",
			},
			remotePort: 8000,
		})
		return gen
	}

	t.Run("客户端取消命中缓存时不拆隧道不清缓存", func(t *testing.T) {
		genBefore := seedCache()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := bridge.ResolveEndpointForDeployment(ctx, depID, nodeID, endpointURL, protocol)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("期望直接返回 context.Canceled，实际：%v", err)
		}
		if genAfter := bridge.routeCache.gen(nodeID); genAfter != genBefore {
			t.Fatalf("客户端取消误触发了 invalidateNodeTunnelAndRoute，代次由 %d 变为 %d", genBefore, genAfter)
		}
		if _, ok := bridge.routeCache.get(cacheKey); !ok {
			t.Fatal("客户端取消误清空了健康节点的热路由缓存")
		}
	})

	t.Run("客户端短超时命中缓存时不拆隧道不清缓存", func(t *testing.T) {
		genBefore := seedCache()
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		_, err := bridge.ResolveEndpointForDeployment(ctx, depID, nodeID, endpointURL, protocol)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("期望直接返回 context.DeadlineExceeded，实际：%v", err)
		}
		if genAfter := bridge.routeCache.gen(nodeID); genAfter != genBefore {
			t.Fatalf("客户端短超时误触发了 invalidateNodeTunnelAndRoute，代次由 %d 变为 %d", genBefore, genAfter)
		}
		if _, ok := bridge.routeCache.get(cacheKey); !ok {
			t.Fatal("客户端短超时误清空了健康节点的热路由缓存")
		}
	})

	t.Run("非取消类真实隧道参数故障仍正常失效缓存与隧道", func(t *testing.T) {
		genBefore := bridge.routeCache.gen(nodeID)
		bridge.routeCache.putIfGen(cacheKey, nodeID, genBefore, resolvedRoute{
			sourceType: "colab",
			opts:       colab.TunnelConnectOptions{NodeID: nodeID}, // 缺凭据，触发真实 EnsureForward 参数报错
			remotePort: 8000,
		})
		_, err := bridge.ResolveEndpointForDeployment(t.Context(), depID, nodeID, endpointURL, protocol)
		if err == nil {
			t.Fatal("真实隧道故障应返回错误")
		}
		if genAfter := bridge.routeCache.gen(nodeID); genAfter <= genBefore {
			t.Fatalf("真实隧道故障应推进代次并失效旧缓存，实际 genBefore=%d genAfter=%d", genBefore, genAfter)
		}
		if _, ok := bridge.routeCache.get(cacheKey); ok {
			t.Fatal("真实隧道故障后旧路由缓存应已失效")
		}
	})
}
