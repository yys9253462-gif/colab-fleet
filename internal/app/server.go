// 包 app 负责按进程角色装配星穹算力台二代全部十大业务域、双模路由、后台协程与优雅停机生命周期。
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// Application 持有二代全量领域服务、底层基础设施与 HTTP 路由实例。
type Application struct {
	Settings  core.Settings
	Store     *db.Store
	Vault     *core.Vault
	Bus       bus.Bus
	Tunnels   *colab.TunnelManager
	Auth      *auth.Service
	Accounts  *accounts.Service
	Proxies   *proxies.Service
	Pool      *pool.Service
	Racer     *racer.Service
	Recipes   *recipes.Service
	Gateway   *gateway.Service
	Workbench *workbench.Service
	Training  *training.Service
	Ledger    *ledger.Service
	MCP       *mcp.Service
	Router    chi.Router
	API       huma.API
	updates   *panelUpdateChecker

	startedAt     time.Time
	shuttingDown  atomic.Bool
	instanceID    string
	controlCancel context.CancelFunc
	controlDone   chan struct{}
	remoteCancel  context.CancelFunc
	bridge        *colabRuntimeBridge
	workerMu      sync.Mutex
	workerWG      sync.WaitGroup
	workerCancel  context.CancelFunc
}

// New 初始化数据库、加密保险箱、总线、原生隧道与全量十大业务域，并按进程角色挂载对应路由。
func New(ctx context.Context, settings core.Settings) (*Application, error) {
	store, err := db.OpenAuto(ctx, settings.DBPath, settings.DatabaseURL)
	if err != nil {
		return nil, err
	}
	vault, err := core.OpenVault(settings.VaultDir, settings.MasterKeyEnv)
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	evBus, err := bus.NewBusFromURL(ctx, settings.RedisURL)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	tunnels := colab.NewTunnelManager()
	tunnels.VerifyHost = sshHostVerifier(store)
	cat := catalog.MustLoad()

	authSvc := auth.NewService(store, settings.AdminSessionTTLHours)
	authSvc.SetDistLock(evBus)
	accSvc := accounts.NewService(store, vault, evBus, settings)
	proxySvc := proxies.NewService(store, vault)
	bridge := newColabRuntimeBridge(store, vault, accSvc, tunnels)
	poolSvc := pool.NewService(store, vault, evBus, evBus, settings.Mode, bridge)
	poolSvc.SetSSHReachabilityProbe(tunnels.ProbeSSHReachable)
	bridge.SetTemperatureSink(poolSvc.SetNodeTemperature)
	racerSvc := racer.NewService(store, vault, evBus, settings.Mode, bridge, &proxyRegionAdapter{svc: proxySvc})
	lifetime, cancelRemote := context.WithCancel(ctx)
	racerSvc.SetOnTaskFinished(func(accountIDs []string) {
		// 抢卡结束后立即核对参与账号在谷歌侧的运行时，把本站未登记的卡纳管为正常卡（开启保活）。
		ctx, cancel := context.WithTimeout(lifetime, 3*time.Minute)
		defer cancel()
		res, err := poolSvc.ScanAccountsForUntracked(ctx, accountIDs, "racer-safety-net")
		if err != nil {
			log.Printf("[星穹二代] 抢卡结束兜底核对失败：%v", err)
			return
		}
		if res.OrphansFound > 0 {
			log.Printf("[星穹二代] 抢卡结束兜底核对：已纳管 %d 张本站未登记的运行卡", res.OrphansFound)
		}
	})
	if settings.Role == core.RoleAll && strings.TrimSpace(settings.RedisURL) == "" {
		// 单机进程（未接分布式总线，即只有本副本）重启后，上次遗留的 pending/running 抢卡任务已无执行协程，回收以免永久占用并发上限。
		if n, rErr := racerSvc.RecoverInterruptedTasks(ctx); rErr != nil {
			log.Printf("[星穹二代] 回收上次遗留的抢卡任务失败：%v", rErr)
		} else if n > 0 {
			log.Printf("[星穹二代] 已将上次进程遗留的 %d 个抢卡任务标记为已取消", n)
		}
	}
	recipesSvc := recipes.NewService(store, settings, cat, evBus, bridge)
	recipesSvc.SetVault(vault)
	recipesSvc.SetNodeTelemetryCallback(func(nodeID string, tempC *float64) {
		if tempC != nil {
			poolSvc.SetNodeTemperature(nodeID, *tempC)
		}
	})
	gwSvc := gateway.NewService(
		store,
		gateway.WithVault(vault),
		gateway.WithDefaultMode(settings.Mode),
		gateway.WithEndpointResolver(bridge.ResolveEndpoint),
		gateway.WithDeploymentEndpointResolver(bridge.ResolveEndpointForDeployment),
		gateway.WithAsyncRequestLog(),
		gateway.WithVoiceLoras(filepath.Join(settings.DataDir, "voice_loras"), bridge.PushVoiceLora),
	)
	if rc, ok := evBus.(bus.SharedRateCounter); ok && strings.TrimSpace(settings.RedisURL) != "" {
		// 多副本部署（外部 Redis）时，每把密钥的每分钟限额在全部网关副本间共享。
		gateway.WithSharedRateCounter(rc)(gwSvc)
	}
	wbSvc := workbench.NewService(store, workbench.WithDefaultMode(settings.Mode), workbench.WithExecutor(bridge))
	trainSvc := training.NewService(store, bridge, bridge, voiceRegistryAdapter{gw: gwSvc}, settings.DataDir, settings.Mode)
	ledgerSvc := ledger.NewService(store, vault, settings)
	ledgerSvc.SetLockoutCounter(func() int {
		n := 0
		for _, item := range authSvc.LockoutsSnapshot() {
			if item.IsLocked {
				n++
			}
		}
		return n
	})
	// 脱敏备份导入恢复 gateway_config 后的缓存失效与集群广播将在 Application 构造完毕后统一挂载。
	mcpSvc := mcp.NewService(
		store,
		mcp.WithDefaultMode(settings.Mode),
		mcp.WithOriginSettings(settings),
		mcp.WithScopedKeyVerifier(func(vCtx context.Context, rawKey string) (string, bool, int, error) {
			keyItem, vErr := gwSvc.VerifyGatewayKeyAnyScope(vCtx, rawKey, []string{"mcp", "mcp_read"})
			if vErr != nil {
				switch {
				case errors.Is(vErr, gateway.ErrKeyScopeDenied):
					return keyItem.ID, false, http.StatusForbidden, vErr
				case errors.Is(vErr, gateway.ErrRateLimited):
					retrySec := 60
					kid := keyItem.ID
					var gwRL *gateway.RateLimitError
					if errors.As(vErr, &gwRL) {
						if gwRL.RetryAfterSeconds > 0 {
							retrySec = gwRL.RetryAfterSeconds
						}
						if kid == "" {
							kid = gwRL.Key.ID
						}
					}
					return kid, false, http.StatusTooManyRequests, &mcp.RateLimitError{
						RetryAfterSeconds: retrySec,
						Err:               vErr,
					}
				case errors.Is(vErr, gateway.ErrKeyExpired):
					return keyItem.ID, false, http.StatusUnauthorized, vErr
				default:
					return "", false, http.StatusUnauthorized, vErr
				}
			}
			// 同时拥有完整 mcp 作用域则允许全部 11 工具；仅含 mcp_read 时严格收紧为 6 个控制面只读工具。
			readOnly := !slices.Contains(keyItem.Scopes, "mcp")
			return keyItem.ID, readOnly, http.StatusOK, nil
		}),
		mcp.WithCodeRunner(func(rCtx context.Context, nodeID, language, code string, timeoutSec int) (map[string]any, error) {
			rec, execErr := wbSvc.ExecCode(rCtx, nodeID, workbench.ExecRequest{
				Language:       language,
				Code:           code,
				TimeoutSeconds: timeoutSec,
			})
			if execErr != nil {
				return nil, execErr
			}
			return map[string]any{
				"id":          rec.ID,
				"node_id":     rec.NodeID,
				"exit_code":   rec.ExitCode,
				"stdout":      rec.Stdout,
				"stderr":      rec.Stderr,
				"duration_ms": rec.DurationMS,
			}, nil
		}),
		mcp.WithGPUClaimer(func(cCtx context.Context, minVRAMGB float64, gpuPriority []string, holder string) (map[string]any, error) {
			// 与 MCP Schema 语义严格对齐：holder 留空表示仅认领不加独占锁，不再擅自写入 "mcp-agent"。
			lockHolder := strings.TrimSpace(holder)
			if len([]rune(lockHolder)) > 64 {
				return nil, fmt.Errorf("%w: holder 长度不能超过 64 个字符", pool.ErrInvalidInput)
			}
			nodes, _, listErr := poolSvc.ListNodes(cCtx, "", "")
			if listErr != nil {
				return nil, listErr
			}
			var chosen *pool.NodeOut
			tried := map[string]bool{}
			// 优先按指定显卡顺序匹配在线且未加锁的空闲节点
			matchCandidate := func(wantGPU string) *pool.NodeOut {
				wantLower := strings.ToLower(strings.TrimSpace(wantGPU))
				for i := range nodes {
					if tried[nodes[i].ID] {
						continue
					}
					n := &nodes[i]
					if n.Status != "running" && n.Status != "warm" {
						continue
					}
					if n.LockHolder != nil && strings.TrimSpace(*n.LockHolder) != "" {
						continue
					}
					if minVRAMGB > 0 && n.VRAMTotalGB < minVRAMGB {
						continue
					}
					if wantLower != "" && !strings.Contains(strings.ToLower(n.GPUType), wantLower) {
						continue
					}
					return n
				}
				return nil
			}
			pick := func() *pool.NodeOut {
				for _, gpu := range gpuPriority {
					if c := matchCandidate(gpu); c != nil {
						return c
					}
				}
				if len(gpuPriority) == 0 {
					return matchCandidate("")
				}
				return nil
			}
			var claimedNode *pool.NodeOut
			// 列表快照可能已过期：以条件加锁（lock_holder 为空才写入）原子认领，被他人抢先则换下一个候选，避免两个智能体拿到同一张卡。
			for chosen = pick(); chosen != nil; chosen = pick() {
				tried[chosen.ID] = true
				if lockHolder == "" {
					claimedNode = chosen
					break
				}
				updated, ok, lockErr := poolSvc.ClaimNodeLock(cCtx, chosen.ID, lockHolder)
				if lockErr != nil {
					return nil, lockErr
				}
				if ok {
					claimedNode = &updated
					break
				}
			}
			if claimedNode != nil {
				return map[string]any{
					"claimed":       true,
					"action":        "claimed_existing_node",
					"node_id":       claimedNode.ID,
					"node_name":     claimedNode.Name,
					"gpu_type":      claimedNode.GPUType,
					"vram_total_gb": claimedNode.VRAMTotalGB,
					"lock_holder":   lockHolder,
					"mode":          claimedNode.Mode,
				}, nil
			}
			task, startErr := racerSvc.StartTask(cCtx, racer.StartRacerRequest{
				Name:           "MCP 智能抢卡任务",
				GPUPriority:    gpuPriority,
				MinVRAMGB:      minVRAMGB,
				MaxAttempts:    1,
				AutoLockHolder: lockHolder,
			}, "mcp")
			if startErr != nil {
				return nil, startErr
			}
			return map[string]any{
				"claimed":     false,
				"action":      "racer_started",
				"task_id":     task.ID,
				"task_status": task.Status,
				"mode":        task.Mode,
			}, nil
		}),
		mcp.WithNodeReleaser(func(rCtx context.Context, nodeID string, force bool, reason string) (map[string]any, error) {
			res, stopErr := poolSvc.StopNode(rCtx, nodeID, pool.StopNodeRequest{
				Force:  force,
				Reason: reason,
			}, "mcp")
			if stopErr != nil {
				return nil, stopErr
			}
			return map[string]any{
				"ok":                   res.OK,
				"node_id":              res.NodeID,
				"status":               res.Status,
				"verified_stopped":     res.VerifiedStopped,
				"settled_cu":           res.SettledCU,
				"cascaded_deployments": res.CascadedDeployments,
				"message":              res.Message,
			}, nil
		}),
		mcp.WithRecipeDeployer(func(dCtx context.Context, recipeID string, nodeID *string, params map[string]any, forceOverride bool) (map[string]any, error) {
			dep, depErr := recipesSvc.DeployRecipe(dCtx, recipes.RecipeDeployRequest{
				RecipeID:      recipeID,
				NodeID:        nodeID,
				Params:        params,
				ForceOverride: forceOverride,
			}, mcp.RequestOrigin(dCtx), "mcp")
			if depErr != nil {
				return nil, depErr
			}
			return map[string]any{
				"deployment_id":  dep.ID,
				"recipe_id":      dep.RecipeID,
				"recipe_name":    dep.RecipeName,
				"node_id":        dep.NodeID,
				"node_name":      dep.NodeName,
				"model_name":     dep.ModelName,
				"status":         dep.Status,
				"engine_type":    dep.EngineType,
				"gateway_access": dep.GatewayAccess,
				"mode":           dep.Mode,
			}, nil
		}),
		mcp.WithRemoteFileLister(func(lCtx context.Context, nodeID, relPath string) (map[string]any, error) {
			res, listErr := wbSvc.ListFiles(lCtx, nodeID, relPath)
			if listErr != nil {
				return nil, listErr
			}
			return map[string]any{
				"node_id": res.NodeID,
				"path":    res.Path,
				"items":   res.Items,
				"total":   res.Total,
			}, nil
		}),
	)

	// 幂等同步 54 款内置模型目录至数据库（严格保护用户自定义 builtin=0 配方）。
	if syncErr := recipesSvc.EnsureCatalogSynced(ctx); syncErr != nil {
		log.Printf("同步内置模型目录告警（稍后自动重试）: %v", syncErr)
	}

	a := &Application{
		bridge:       bridge,
		remoteCancel: cancelRemote,
		Settings:     settings,
		updates:      newPanelUpdateChecker(core.Version, core.BuildTime, settings.DataDir),
		Store:        store,
		Vault:        vault,
		Bus:          evBus,
		Tunnels:      tunnels,
		Auth:         authSvc,
		Accounts:     accSvc,
		Proxies:      proxySvc,
		Pool:         poolSvc,
		Racer:        racerSvc,
		Recipes:      recipesSvc,
		Gateway:      gwSvc,
		Workbench:    wbSvc,
		Training:     trainSvc,
		Ledger:       ledgerSvc,
		MCP:          mcpSvc,
		startedAt:    time.Now(),
		instanceID:   uuid.NewString(),
	}
	if settings.HasControl() {
		poolSvc.SetRemoteNodeProbe(lifetime, bridge.observeRemoteNode)
		pending := make(chan struct{}, 4)
		accSvc.SetOnRuntimeSync(func(accountID string) {
			select {
			case pending <- struct{}{}:
				if !a.launchWorker(func() {
					defer func() { <-pending }()
					check, done := context.WithTimeout(lifetime, 3*time.Second)
					defer done()
					if err := poolSvc.RefreshRemoteNodes(check, accountID); err != nil && lifetime.Err() == nil {
						log.Print("同步后暂未能核对云端模型，显卡列表刷新时重试")
					}
				}) {
					<-pending
				}
			default: // 查询名额已满时由显卡列表轮询补查。
			}
		})
	}
	a.wireClusterControl()
	a.startClusterControlLoop()
	a.mountRoutes()
	return a, nil
}

// MarkShuttingDown 切换服务进入停机排水态（使 /api/ready 立刻返回 503，并毫秒级关闭全部 SSE/WS 长连接）。
func (a *Application) MarkShuttingDown() {
	a.shuttingDown.Store(true)
	a.workerMu.Lock()
	if a.workerCancel != nil {
		a.workerCancel()
	}
	a.workerMu.Unlock()
	if a.remoteCancel != nil {
		a.remoteCancel()
	}
	if a.Racer != nil {
		a.Racer.CloseStreams()
	}
	if a.Workbench != nil {
		a.Workbench.CloseStreams()
	}
}

// Close 按顺序优雅停止抢卡任务、回收全部远端隧道、关闭事件总线与数据库连接。
func (a *Application) Close() error {
	a.MarkShuttingDown()
	if a.Racer != nil {
		a.Racer.Shutdown()
	}
	a.workerWG.Wait()
	if a.Pool != nil {
		a.Pool.WaitRemoteNodeProbes()
	}
	if a.Training != nil {
		a.Training.Shutdown()
	}
	if a.Accounts != nil {
		a.Accounts.Shutdown()
	}
	if a.Gateway != nil {
		// 关库前写完排队中的计量日志。
		a.Gateway.FlushRequestLogs(2 * time.Second)
	}
	if a.Tunnels != nil {
		a.Tunnels.CloseAll()
	}
	if a.controlCancel != nil {
		a.controlCancel()
		if a.controlDone != nil {
			<-a.controlDone
		}
	}
	if a.Bus != nil {
		_ = a.Bus.Close()
	}
	if a.Store != nil {
		return a.Store.Close()
	}
	return nil
}
