package app

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

const (
	// controlInvalidateProxyNode 跨副本广播指定代理节点（空串表示全量订阅节点）拨号器缓存失效。
	controlInvalidateProxyNode = "proxy_node_invalidate"
	// controlDisconnectSessionStream 跨副本广播断开指定会话哈希关联的在线抢卡 SSE 事件流。
	controlDisconnectSessionStream = "session_stream_disconnect"
	// controlDisconnectOtherSessionStreams 跨副本广播断开除保留会话哈希外的其余在线抢卡 SSE 事件流。
	controlDisconnectOtherSessionStreams = "session_stream_disconnect_others"
	// maxPerNodeProxyBroadcast 单次批量变更节点数超过阈值时合并为全量代理拨号器失效广播，避免控制频道风暴。
	maxPerNodeProxyBroadcast = 64
	// tunnelInvalidateTimeout 单节点隧道失效异步执行的超时观察上限，彻底消除慢握手队头阻塞。
	tunnelInvalidateTimeout    = 5 * time.Second
	tunnelInvalidateMaxWorkers = 8
	tunnelInvalidateMaxQueue   = 1024
)

// wireClusterControl 挂载跨副本控制广播，包括配置与配方目录失效、熔断复位、节点重置与隧道失效、代理拨号器失效及抢卡取消。
func (a *Application) wireClusterControl() {
	invalidateNode := func(nodeID string) {
		if a.bridge != nil {
			a.bridge.routeCache.dropNode(nodeID)
		}
		if a.Pool != nil {
			a.Pool.InvalidateRemoteNodeLocal(nodeID)
		}
		a.invalidateNodeTunnelBounded(nodeID)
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
		a.Racer.SetOnNodeInvalidated(invalidateNode)
	}
	if a.Recipes != nil {
		// 配方常规增删改同步向集群其他副本广播目录失效，防止多控制面下条件请求命中过期 ETag。
		a.Recipes.SetOnCatalogChanged(func() {
			a.publishClusterControl(bus.ControlInvalidateRecipeCatalog, "")
		})
		// 一键重置节点后清理本机远端观测与路由缓存，并广播跨副本失效，杜绝多控制面长达 5 分钟回显已销毁旧模型。
		a.Recipes.SetOnNodeReset(invalidateNode)
	}
	if a.Proxies != nil {
		// 代理订阅同步、删改节点或停用节点时，同步驱逐本机抢卡拨号器池并跨副本广播失效。
		a.Proxies.SetOnNodesInvalidated(func(nodeIDs []string) {
			a.broadcastProxyNodesInvalidated(nodeIDs)
		})
	}
}

// invalidateNodeTunnelBounded 在有界超时内执行本机单节点隧道断开，避免慢握手或异常连接无限阻塞业务调用方。
func (a *Application) invalidateNodeTunnelBounded(nodeID string) {
	cleanID := strings.TrimSpace(nodeID)
	if a == nil || a.Tunnels == nil || cleanID == "" {
		return
	}
	done := make(chan struct{})
	if !a.launchWorker(func() { defer close(done); a.Tunnels.InvalidateNode(cleanID) }) {
		return
	}
	timer := time.NewTimer(tunnelInvalidateTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Printf("[星穹二代] 断开节点 %s 隧道超过 %v 仍在收敛（已转后台完成，不阻塞主链路）", cleanID, tunnelInvalidateTimeout)
	}
}

// invalidateNodeTunnelAsync 按节点去重并经固定有界工作池异步执行节点隧道失效，
// 既消除集群控制循环队头阻塞，也杜绝慢关闭风暴下无上限派生协程和等待组积压。
func (a *Application) invalidateNodeTunnelAsync(nodeID string) {
	cleanID := strings.TrimSpace(nodeID)
	if a == nil || a.Tunnels == nil || cleanID == "" || a.shuttingDown.Load() {
		return
	}
	a.tunnelInvMu.Lock()
	if a.tunnelInvState == nil {
		a.tunnelInvState = make(map[string]int)
	}
	if a.tunnelInvState[cleanID] > 0 {
		// 已有失效任务在途或排队中，标记为 2 以便本轮结束后补做一次失效，避免遗漏后续更新。
		a.tunnelInvState[cleanID] = 2
		a.tunnelInvMu.Unlock()
		return
	}
	if len(a.tunnelInvPending) >= tunnelInvalidateMaxQueue {
		a.tunnelInvMu.Unlock()
		log.Printf("[星穹二代] 异步隧道失效待处理队列已满（上限=%d），丢弃节点 %s 冗余失效请求", tunnelInvalidateMaxQueue, cleanID)
		return
	}
	a.tunnelInvState[cleanID] = 1
	a.tunnelInvPending = append(a.tunnelInvPending, cleanID)
	needWorker := a.tunnelInvWorkers < tunnelInvalidateMaxWorkers
	if needWorker {
		a.tunnelInvWorkers++
	}
	a.tunnelInvMu.Unlock()

	if !needWorker {
		return
	}
	if !a.launchWorker(a.runTunnelInvalidateWorker) {
		a.tunnelInvMu.Lock()
		a.tunnelInvWorkers--
		if a.tunnelInvWorkers == 0 {
			for _, pendingID := range a.tunnelInvPending {
				delete(a.tunnelInvState, pendingID)
			}
			a.tunnelInvPending = nil
		}
		a.tunnelInvMu.Unlock()
	}
}

func (a *Application) runTunnelInvalidateWorker() {
	for {
		a.tunnelInvMu.Lock()
		if len(a.tunnelInvPending) == 0 {
			a.tunnelInvWorkers--
			a.tunnelInvMu.Unlock()
			return
		}
		targetID := a.tunnelInvPending[0]
		a.tunnelInvPending = a.tunnelInvPending[1:]
		a.tunnelInvMu.Unlock()

		for {
			if !a.shuttingDown.Load() {
				a.Tunnels.InvalidateNode(targetID)
			}
			a.tunnelInvMu.Lock()
			if a.tunnelInvState[targetID] == 2 && !a.shuttingDown.Load() {
				a.tunnelInvState[targetID] = 1
				a.tunnelInvMu.Unlock()
				continue
			}
			delete(a.tunnelInvState, targetID)
			a.tunnelInvMu.Unlock()
			break
		}
	}
}

// disconnectSessionStreamsCluster 立即断开本机并跨副本广播断开指定会话哈希的在线抢卡 SSE 流。
func (a *Application) disconnectSessionStreamsCluster(sessionHash string) {
	clean := strings.TrimSpace(sessionHash)
	if a == nil || clean == "" {
		return
	}
	if a.Racer != nil {
		a.Racer.DisconnectSessionStreams(clean)
	}
	if a.Workbench != nil {
		a.Workbench.DisconnectSessionTerminals(clean, false)
	}
	a.publishClusterControl(controlDisconnectSessionStream, clean)
}

// disconnectOtherSessionStreamsCluster 立即断开本机并跨副本广播断开除保留会话外的其余在线抢卡 SSE 流。
func (a *Application) disconnectOtherSessionStreamsCluster(keepSessionHash string) {
	if a == nil {
		return
	}
	clean := strings.TrimSpace(keepSessionHash)
	if a.Racer != nil {
		a.Racer.DisconnectOtherSessionStreams(clean)
	}
	if a.Workbench != nil {
		a.Workbench.DisconnectSessionTerminals(clean, true)
	}
	a.publishClusterControl(controlDisconnectOtherSessionStreams, clean)
}

// broadcastProxyNodesInvalidated 立即驱逐本机抢卡拨号器缓存，并向集群其余副本广播代理拨号器失效；
// 单次变更超过 maxPerNodeProxyBroadcast（64）个节点时合并为单条空目标全量广播，彻底消除控制频道消息风暴。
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
	if len(clean) > maxPerNodeProxyBroadcast {
		a.publishClusterControl(controlInvalidateProxyNode, "")
		return
	}
	a.publishClusterControl(controlInvalidateProxyNode, strings.Join(clean, ","))
}

// invalidateLocalProxyDialers 处理来自其他副本的代理拨号器失效广播，同步驱逐本机代理服务与抢卡池缓存（不二次广播防回环）。
func (a *Application) invalidateLocalProxyDialers(target string) {
	if a == nil {
		return
	}
	raw := strings.TrimSpace(target)
	if raw == "" {
		if a.Proxies != nil {
			a.Proxies.InvalidateAllLocalNodes()
		}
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
		if a.Proxies != nil {
			a.Proxies.InvalidateAllLocalNodes()
		}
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
		// 账号代理或凭据变更后同步驱逐关联节点的热路由缓存，避免 15 秒内继续命中绑定旧代理的缓存项。
		if a.Store != nil && a.Store.SQL != nil {
			cleanID := strings.TrimSpace(id)
			qCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			rows, err := a.Store.Reader().QueryContext(
				qCtx,
				`SELECT id FROM pool_nodes WHERE source_type = 'colab' AND status != 'stopped' AND (? = '' OR account_id = ?)`,
				cleanID, cleanID,
			)
			if err == nil {
				for rows.Next() {
					var nid string
					if scanErr := rows.Scan(&nid); scanErr == nil && strings.TrimSpace(nid) != "" {
						a.bridge.routeCache.dropNode(strings.TrimSpace(nid))
					}
				}
				_ = rows.Close()
			}
			cancel()
		}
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
	if err := bus.PublishClusterControl(pubCtx, a.Bus, a.instanceID, action, target); err != nil {
		nowUnix := time.Now().Unix()
		prev := a.lastPubWarnUnix.Load()
		if nowUnix-prev >= 10 && a.lastPubWarnUnix.CompareAndSwap(prev, nowUnix) {
			log.Printf("[星穹二代] 发布跨副本集群控制广播失败（动作=%s）：%v", action, err)
		}
	}
}

func (a *Application) handleClusterControl(msg bus.ClusterControlMessage) {
	if a.shuttingDown.Load() {
		return
	}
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
		if msg.Target != "" {
			if a.bridge != nil {
				a.bridge.routeCache.dropNode(msg.Target)
			}
			if a.Pool != nil {
				a.Pool.InvalidateRemoteNodeLocal(msg.Target)
			}
			a.invalidateNodeTunnelAsync(msg.Target)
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
	case controlDisconnectSessionStream:
		if a.Workbench != nil && strings.TrimSpace(msg.Target) != "" {
			a.Workbench.DisconnectSessionTerminals(strings.TrimSpace(msg.Target), false)
		}
		if a.Racer != nil && strings.TrimSpace(msg.Target) != "" {
			a.Racer.DisconnectSessionStreams(strings.TrimSpace(msg.Target))
		}
	case controlDisconnectOtherSessionStreams:
		if a.Workbench != nil {
			a.Workbench.DisconnectSessionTerminals(strings.TrimSpace(msg.Target), true)
		}
		if a.Racer != nil {
			a.Racer.DisconnectOtherSessionStreams(strings.TrimSpace(msg.Target))
		}
	}
}

func (a *Application) startClusterControlLoop() {
	if a == nil || a.Bus == nil {
		return
	}
	controlCtx, cancel := context.WithCancel(context.Background())
	ch, unsub := a.Bus.Subscribe(controlCtx, bus.TopicClusterControl)
	done := make(chan struct{})
	a.workerMu.Lock()
	a.controlCancel = cancel
	a.controlDone = done
	a.workerMu.Unlock()
	go func() {
		defer close(done)
		defer unsub()
		runSafeBackground("cluster-control-loop", func() {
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
					runSafeBackground("cluster-control-msg", func() {
						a.handleClusterControl(msg)
					})
				}
			}
		})
	}()
}
