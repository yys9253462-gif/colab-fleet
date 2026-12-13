package app

import (
	"context"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

const (
	// controlInvalidateProxyNode 跨副本广播指定代理节点（空串表示全量订阅节点）拨号器缓存失效。
	controlInvalidateProxyNode = "proxy_node_invalidate"
	// maxPerNodeProxyBroadcast 单次批量变更节点数超过阈值时合并为全量代理拨号器失效广播，避免控制频道风暴。
	maxPerNodeProxyBroadcast = 64
)

// wireClusterControl 挂载跨副本控制广播，包括配置与配方目录失效、熔断复位、隧道失效、代理拨号器失效及抢卡取消。
func (a *Application) wireClusterControl() {
	invalidateNode := func(nodeID string) {
		if a.bridge != nil {
			a.bridge.routeCache.dropNode(nodeID)
		}
		if a.Tunnels != nil {
			a.Tunnels.InvalidateNode(nodeID)
		}
		a.publishClusterControl(bus.ControlInvalidateNodeTunnel, nodeID)
	}
	if a.Pool != nil {
		a.Pool.SetOnNodeInvalidated(invalidateNode)
	}
	if a.Accounts != nil {
		a.Accounts.SetOnNodeInvalidated(invalidateNode)
		a.Accounts.SetOnAccountMutated(func(id string) {
			a.invalidateAccountCache(id)
			a.publishClusterControl(bus.ControlInvalidateAccount, id)
		})
		a.Accounts.SetOnBatchesChanged(func() {
			if a.Ledger != nil {
				a.Ledger.InvalidatePreflightCache()
			}
			a.publishClusterControl(bus.ControlInvalidatePreflight, "")
		})
	}
	if a.Gateway != nil {
		a.Gateway.SetOnConfigUpdated(func() {
			a.publishClusterControl(bus.ControlInvalidateGatewayConfig, "")
		})
		a.Gateway.SetOnCircuitReset(func(nodeID string) {
			a.publishClusterControl(bus.ControlResetGatewayCircuit, nodeID)
		})
	}
	if a.Ledger != nil {
		a.Ledger.SetOnRecipesRestored(func() {
			if a.Recipes != nil {
				a.Recipes.InvalidateCatalog()
			}
			a.publishClusterControl(bus.ControlInvalidateRecipeCatalog, "")
		})
		a.Ledger.SetOnGatewayConfigRestored(func() {
			if a.Gateway != nil {
				a.Gateway.InvalidateConfigCache()
				a.Gateway.InvalidateLatencyCache()
			}
			a.publishClusterControl(bus.ControlInvalidateGatewayConfig, "")
		})
	}
	if a.Racer != nil {
		a.Racer.SetOnTasksStopped(func(taskIDs []string) {
			for _, id := range taskIDs {
				a.publishClusterControl(bus.ControlCancelRacerTask, id)
			}
		})
	}
	if a.Recipes != nil {
		// 配方常规增删改同步向集群其他副本广播目录失效，防止多控制面下条件请求命中过期 ETag。
		a.Recipes.SetOnCatalogChanged(func() {
			a.publishClusterControl(bus.ControlInvalidateRecipeCatalog, "")
		})
	}
	if a.Proxies != nil {
		// 代理订阅同步、删改节点或停用节点时，同步驱逐本机抢卡拨号器池并跨副本广播失效。
		a.Proxies.SetOnNodesInvalidated(func(nodeIDs []string) {
			a.broadcastProxyNodesInvalidated(nodeIDs)
		})
	}
}

// broadcastProxyNodesInvalidated 立即驱逐本机抢卡拨号器缓存，并按批向集群其余副本广播代理拨号器失效。
func (a *Application) broadcastProxyNodesInvalidated(nodeIDs []string) {
	if a == nil {
		return
	}
	clean := make([]string, 0, len(nodeIDs))
	seen := make(map[string]struct{}, len(nodeIDs))
	for _, raw := range nodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if len(clean) == 0 {
		if a.proxyAdapter != nil {
			a.proxyAdapter.EvictAllProxyNodes()
		}
		a.publishClusterControl(controlInvalidateProxyNode, "")
		return
	}
	if a.proxyAdapter != nil {
		a.proxyAdapter.EvictProxyNodes(clean...)
	}
	// 按批聚合节点编号广播，避免大订阅同步时逐节点发送产生控制频道消息风暴，同时确保远端副本可精确递增每节点代数。
	for start := 0; start < len(clean); start += maxPerNodeProxyBroadcast {
		end := start + maxPerNodeProxyBroadcast
		if end > len(clean) {
			end = len(clean)
		}
		a.publishClusterControl(controlInvalidateProxyNode, strings.Join(clean[start:end], ","))
	}
}

// invalidateLocalProxyDialers 处理来自其他副本的代理拨号器失效广播，同步驱逐本机代理服务与抢卡池缓存（不二次广播防回环）。
func (a *Application) invalidateLocalProxyDialers(target string) {
	if a == nil {
		return
	}
	raw := strings.TrimSpace(target)
	if raw == "" {
		if a.proxyAdapter != nil {
			a.proxyAdapter.EvictAllProxyNodes()
		}
		return
	}
	parts := strings.Split(raw, ",")
	ids := make([]string, 0, len(parts))
	for _, part := range parts {
		if id := strings.TrimSpace(part); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		if a.proxyAdapter != nil {
			a.proxyAdapter.EvictAllProxyNodes()
		}
		return
	}
	if a.Proxies != nil {
		a.Proxies.InvalidateLocalNodes(ids...)
	}
	if a.proxyAdapter != nil {
		a.proxyAdapter.EvictProxyNodes(ids...)
	}
}

func (a *Application) invalidateAccountCache(id string) {
	if a.bridge != nil {
		a.bridge.EvictAccountCLICache(id)
	}
	if a.Ledger != nil {
		a.Ledger.InvalidatePreflightCache()
	}
}

func (a *Application) publishClusterControl(action, target string) {
	if a == nil || a.Bus == nil {
		return
	}
	pubCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = bus.PublishClusterControl(pubCtx, a.Bus, a.instanceID, action, target)
}

func (a *Application) handleClusterControl(msg bus.ClusterControlMessage) {
	if msg.OriginID != "" && msg.OriginID == a.instanceID {
		return
	}
	switch msg.Action {
	case bus.ControlInvalidateRecipeCatalog:
		if a.Recipes != nil {
			a.Recipes.InvalidateCatalog()
		}
	case bus.ControlInvalidateGatewayConfig:
		if a.Gateway != nil {
			a.Gateway.InvalidateConfigCache()
			a.Gateway.InvalidateLatencyCache()
		}
	case bus.ControlResetGatewayCircuit:
		if a.Gateway != nil {
			_, _ = a.Gateway.ResetCircuitBreakersLocal(msg.Target)
		}
	case bus.ControlInvalidateNodeTunnel:
		if a.bridge != nil && msg.Target != "" {
			a.bridge.routeCache.dropNode(msg.Target)
		}
		if a.Tunnels != nil && msg.Target != "" {
			a.Tunnels.InvalidateNode(msg.Target)
		}
	case bus.ControlInvalidateAccount:
		a.invalidateAccountCache(msg.Target)
	case bus.ControlInvalidatePreflight:
		if a.Ledger != nil {
			a.Ledger.InvalidatePreflightCache()
		}
	case bus.ControlCancelRacerTask:
		if a.Racer != nil {
			_ = a.Racer.CancelLocalTask(msg.Target)
		}
	case controlInvalidateProxyNode:
		a.invalidateLocalProxyDialers(msg.Target)
	}
}

func (a *Application) startClusterControlLoop() {
	if a == nil || a.Bus == nil {
		return
	}
	controlCtx, cancel := context.WithCancel(context.Background())
	ch, unsub := a.Bus.Subscribe(controlCtx, bus.TopicClusterControl)
	done := make(chan struct{})
	a.controlCancel = cancel
	a.controlDone = done
	go func() {
		defer close(done)
		defer unsub()
		for {
			select {
			case <-controlCtx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				msg, err := bus.ParseClusterControl(ev.Payload)
				if err != nil {
					continue
				}
				a.handleClusterControl(msg)
			}
		}
	}()
}
