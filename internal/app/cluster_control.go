package app

import (
	"context"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

// wireClusterControl 挂载跨副本控制广播，包括配置与配方目录失效、熔断复位、隧道失效及抢卡取消。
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
