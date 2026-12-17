package app

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

func makeFakeRegionDialer(t *testing.T, nodeID string) *proxies.RegionDialer {
	t.Helper()
	d, err := proxycore.NewDialer(t.Context(), proxycore.NodeConfig{
		Protocol: "socks5",
		Server:   "127.0.0.1",
		Port:     18080,
	}, proxycore.WithAllowPrivateServerForTest())
	if err != nil {
		t.Fatalf("构造本地测试拨号器失败：%v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return &proxies.RegionDialer{
		NodeID: nodeID,
		Dialer: d,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, net.ErrClosed
		},
	}
}

// TestS54P232ProxyRegionAdapterGenerationGuards 验证 P2-32 的三处代次管理缺陷：
// 1）EvictAllProxyNodes 通过全局 allGen 覆盖未登记新节点的在途建连；
// 2）openManagedDialer 第二次重试遇代数推进或关闭句柄时关闭旧句柄并返回错误（不放行陈旧句柄）；
// 3）rebuildIfStale 在 openNodeDialer 返回与写回锁之间发生驱逐时绝不回写已关闭旧句柄。
func TestS54P232ProxyRegionAdapterGenerationGuards(t *testing.T) {
	t.Run("全量驱逐通过全局代数拦截全新未登记节点的在途建连", func(t *testing.T) {
		adapter := NewProxyRegionAdapter(nil)
		var opens atomic.Int32
		var firstRD *proxies.RegionDialer
		adapter.openNodeOverride = func(_ context.Context, nodeID string) (*proxies.RegionDialer, error) {
			n := opens.Add(1)
			rd := makeFakeRegionDialer(t, nodeID)
			if n == 1 {
				firstRD = rd
				// 建连期间触发全量驱逐（目标节点此前从未在 nodeGen 中登记）。
				adapter.EvictAllProxyNodes()
			}
			return rd, nil
		}

		managed, err := adapter.openManagedDialer(t.Context(), "node-brand-new")
		if err != nil {
			t.Fatalf("全量驱逐后第 2 次建连应成功，实际报错：%v", err)
		}
		defer managed.Close()
		if opens.Load() != 2 || firstRD == nil || !firstRD.IsClosed() {
			t.Fatalf("全新节点在途建连应感知全量驱逐并关闭旧句柄重拉，实际 opens=%d firstClosed=%t", opens.Load(), firstRD != nil && firstRD.IsClosed())
		}
	})

	t.Run("openManagedDialer两次建连均遇驱逐时关闭句柄并报错", func(t *testing.T) {
		adapter := NewProxyRegionAdapter(nil)
		var opens atomic.Int32
		var created []*proxies.RegionDialer
		adapter.openNodeOverride = func(_ context.Context, nodeID string) (*proxies.RegionDialer, error) {
			opens.Add(1)
			rd := makeFakeRegionDialer(t, nodeID)
			created = append(created, rd)
			adapter.EvictProxyNodes(nodeID)
			return rd, nil
		}

		managed, err := adapter.openManagedDialer(t.Context(), "node-flapping")
		if err == nil {
			_ = managed.Close()
			t.Fatal("两次建连均遇代数推进时严禁放行陈旧句柄，必须返回错误")
		}
		if opens.Load() != 2 || len(created) != 2 || !created[0].IsClosed() || !created[1].IsClosed() {
			t.Fatalf("两次陈旧句柄必须全部关闭，实际 opens=%d closed0=%t closed1=%t",
				opens.Load(), len(created) > 0 && created[0].IsClosed(), len(created) > 1 && created[1].IsClosed())
		}
	})

	t.Run("rebuildIfStale建连期间遇驱逐或返回已关闭句柄绝不回写陈旧句柄", func(t *testing.T) {
		adapter := NewProxyRegionAdapter(nil)
		initial := makeFakeRegionDialer(t, "node-rebuild")
		managed := adapter.wrapManagedDialer("node-rebuild", initial, adapter.currentGen("node-rebuild"))
		defer managed.Close()

		var opens atomic.Int32
		var staleRD, freshRD *proxies.RegionDialer
		adapter.openNodeOverride = func(_ context.Context, nodeID string) (*proxies.RegionDialer, error) {
			n := opens.Add(1)
			rd := makeFakeRegionDialer(t, nodeID)
			if n == 1 {
				staleRD = rd
				// 模拟第 1 次重建期间节点遭遇驱逐，旧句柄作废。
				adapter.EvictProxyNodes(nodeID)
				return rd, nil
			}
			freshRD = rd
			return rd, nil
		}

		got, err := managed.rebuildIfStale(t.Context(), initial, 0)
		if err != nil {
			t.Fatalf("第 2 次重建应成功，实际报错：%v", err)
		}
		if opens.Load() != 2 || staleRD == nil || !staleRD.IsClosed() || got != freshRD {
			t.Fatalf("rebuildIfStale 不得回写建连期被驱逐的陈旧句柄，实际 opens=%d staleClosed=%t matchedFresh=%t",
				opens.Load(), staleRD != nil && staleRD.IsClosed(), got == freshRD)
		}
	})
}
