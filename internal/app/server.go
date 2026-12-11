// 包 app 负责按进程角色装配星穹算力台二代全部十大业务域、双模路由、后台协程与优雅停机生命周期。
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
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
	"github.com/yys9253462-gif/colab-nexus-v2/web"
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
	cat := catalog.MustLoad()

	authSvc := auth.NewService(store, settings.AdminSessionTTLHours)
	authSvc.SetDistLock(evBus)
	accSvc := accounts.NewService(store, vault, evBus, settings)
	proxySvc := proxies.NewService(store, vault)
	bridge := newColabRuntimeBridge(store, vault, accSvc, tunnels)
	accSvc.SetOnAccountMutated(bridge.EvictAccountCLICache)
	poolSvc := pool.NewService(store, vault, evBus, evBus, settings.Mode, bridge)
	poolSvc.SetSSHReachabilityProbe(tunnels.ProbeSSHReachable)
	bridge.SetTemperatureSink(poolSvc.SetNodeTemperature)
	racerSvc := racer.NewService(store, vault, evBus, settings.Mode, bridge, &proxyRegionAdapter{svc: proxySvc})
	racerSvc.SetOnTaskFinished(func(accountIDs []string) {
		// 抢卡结束后立即核对参与账号在谷歌侧的运行时，把本站未登记的卡纳管为正常卡（开启保活）。
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	accSvc.SetOnBatchesChanged(ledgerSvc.InvalidatePreflightCache)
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
		mcp.WithTrustProxyHeaders(settings.TrustProxyHeaders),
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
			}, strings.TrimRight(settings.PublicBaseURL, "/"), "mcp")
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
		Settings:   settings,
		updates:    newPanelUpdateChecker(core.Version, core.BuildTime, settings.DataDir),
		Store:      store,
		Vault:      vault,
		Bus:        evBus,
		Tunnels:    tunnels,
		Auth:       authSvc,
		Accounts:   accSvc,
		Proxies:    proxySvc,
		Pool:       poolSvc,
		Racer:      racerSvc,
		Recipes:    recipesSvc,
		Gateway:    gwSvc,
		Workbench:  wbSvc,
		Training:   trainSvc,
		Ledger:     ledgerSvc,
		MCP:        mcpSvc,
		startedAt:  time.Now(),
		instanceID: uuid.NewString(),
	}
	a.wireClusterControl()
	a.startClusterControlLoop()
	a.mountRoutes()
	return a, nil
}

// wireClusterControl 挂载四类跨副本集群控制广播发送钩子（配置缓存失效、熔断复位、节点隧道失效、跨副本抢卡取消）。
func (a *Application) wireClusterControl() {
	if a.Pool != nil {
		a.Pool.SetOnNodeInvalidated(func(nodeID string) {
			if a.Tunnels != nil {
				a.Tunnels.InvalidateNode(nodeID)
			}
			a.publishClusterControl(bus.ControlInvalidateNodeTunnel, nodeID)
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
		if a.Tunnels != nil && msg.Target != "" {
			a.Tunnels.InvalidateNode(msg.Target)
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

// NewOpenAPIOnly 构造仅用于离线导出完整十大领域 OpenAPI 3.1 契约文档的轻量路由实例（不触盘不占端口）。
func NewOpenAPIOnly() *Application {
	a := &Application{
		Settings:  core.Settings{Role: core.RoleAll, Mode: core.ModeLive},
		updates:   newPanelUpdateChecker(core.Version, core.BuildTime, ""),
		startedAt: time.Now(),
	}
	a.mountRoutes()
	return a
}

// domainAwareSchemaNamer 为不同领域中可能重名的结构体自动区分 OpenAPI 组件名，防止注册碰撞。
func domainAwareSchemaNamer(t reflect.Type, hint string) string {
	base := huma.DefaultSchemaNamer(t, hint)
	orig := t
	for orig.Kind() == reflect.Pointer {
		orig = orig.Elem()
	}
	pkgPath := orig.PkgPath()
	if pkgPath == "" {
		return base
	}
	parts := strings.Split(pkgPath, "/")
	pkg := parts[len(parts)-1]
	switch base {
	case "NodeOut":
		if pkg == "proxies" {
			return "ProxyNodeOut"
		}
		if pkg == "pool" {
			return "PoolNodeOut"
		}
	}
	return base
}

func (a *Application) mountRoutes() {
	r := chi.NewRouter()
	r.Use(a.requestIDAndSecurityHeadersMiddleware)
	r.Use(a.clientSourceMiddleware)
	r.Use(a.apiGzipMiddleware)

	cfg := huma.DefaultConfig("星穹算力台二代接口契约", core.Version)
	cfg.Info.Description = "星穹算力台（Go + Vue 3 全原生单二进制二代）十大领域控制面与零拷贝推理数据面标准接口契约。"
	if a.isPublicDocsEnabled() {
		cfg.DocsPath = "/api/docs"
		cfg.OpenAPIPath = "/api/openapi"
		cfg.SchemasPath = "/api/schemas"
	} else {
		// 默认关闭公网接口文档与 OpenAPI 契约暴露，降低公网接口面侦察风险；
		// 同步移除默认 SchemaLink 钩子与转换器，杜绝响应中残留失效 $schema 字段与 Link 死链头（仍保留内存文档供离线导出）。
		cfg.DocsPath = ""
		cfg.OpenAPIPath = ""
		cfg.SchemasPath = ""
		cfg.CreateHooks = nil
		cfg.Transformers = nil
	}
	cfg.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", domainAwareSchemaNamer)

	api := humachi.New(r, cfg)

	// 1. 全角色通用：存活探针、就绪探针（含数据库与 Redis 总线验活）与认证状态。
	var busPing func(context.Context) error
	busKind := "memory"
	if a.Bus != nil {
		busPing = a.Bus.Ping
		if _, isRedis := a.Bus.(*bus.RedisBus); isRedis {
			busKind = "redis"
		}
	}
	auth.RegisterRoutes(api, a.Auth, auth.ReadinessProvider{
		StartedAt:      a.startedAt,
		Settings:       a.Settings,
		Store:          a.Store,
		BusPing:        busPing,
		BusKind:        busKind,
		IsShuttingDown: a.shuttingDown.Load,
	})

	// 2. 控制面角色（all / control）：挂载全部业务管理接口、实时流、交互终端与内嵌前端单页应用。
	if a.Settings.HasControl() {
		r.Get(colab.OAuthCallbackPath, a.Accounts.OAuthCallback)
		a.registerPanelUpdateRoutes(api)
		accounts.RegisterRoutes(api, a.Accounts, a.Auth)
		proxies.RegisterRoutes(api, a.Proxies, a.Auth)
		pool.RegisterRoutes(api, a.Pool, a.Auth)
		racer.RegisterRoutes(api, a.Racer, a.Auth)
		recipes.RegisterRoutes(api, a.Recipes, a.Auth)
		gateway.RegisterRoutes(api, a.Gateway, a.Auth)
		workbench.RegisterRoutes(api, a.Workbench, a.Auth)
		training.RegisterRoutes(api, a.Training, a.Auth)
		ledger.RegisterRoutes(api, a.Ledger, a.Auth)
		mcp.RegisterRoutes(api, a.MCP, a.Auth, a.Settings.PublicBaseURL)

		if a.Racer != nil {
			racer.MountSSE(r, a.Racer, a.Auth)
		}
		if a.Workbench != nil {
			workbench.MountWS(r, a.Workbench, a.Auth)
		}
		if a.Ledger != nil {
			ledger.MountCSVExport(r, a.Ledger, a.Auth)
		}
		if a.Training != nil {
			training.MountDownloads(r, a.Training, a.Auth)
		}

		spa := web.NewSPAHandler()
		r.NotFound(func(w http.ResponseWriter, req *http.Request) {
			if strings.HasPrefix(req.URL.Path, "/api/") || strings.HasPrefix(req.URL.Path, "/v1/") {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"detail":"接口不存在"}`))
				return
			}
			spa.ServeHTTP(w, req)
		})
	}

	// 3. 推理数据面角色（all / gateway）：挂载零缓冲 /v1/* 多模态推理转发与 POST /mcp。
	if a.Settings.HasGateway() {
		if a.Gateway != nil {
			gateway.MountV1Routes(r, a.Gateway)
		}
		if a.MCP != nil {
			mcp.MountMCP(r, a.MCP)
		}
	}

	a.Router = r
	a.API = api
}

// StartWorkers 在后台任务角色（all / worker）下启动账单对账、节点保活与配方启动态巡检协程。
func (a *Application) StartWorkers(ctx context.Context) {
	if a.Settings.HasControl() && a.updates != nil {
		go a.updates.run(ctx)
	}
	if !a.Settings.HasWorker() {
		return
	}
	if a.Accounts != nil {
		go a.Accounts.StartBillingReconciler(ctx)
		log.Printf("谷歌官方账单 %d 秒定时对账后台协程已启动", a.Settings.BillingReconcileIntervalSec)
	}
	if a.Pool != nil {
		go a.Pool.StartKeepAliveWorker(ctx, 30*time.Second)
		log.Println("算力池节点自动保活后台协程已启动")
	}
	if a.Training != nil && a.Settings.HasControl() {
		a.Training.Start(ctx)
	}
	if a.Recipes != nil {
		a.Recipes.StartStartingWatcher(ctx)
		log.Println("配方启动态后台自动巡检协程已启动")
	}
	if a.Auth != nil {
		go a.Auth.StartSessionCleanupWorker(ctx, time.Hour)
		log.Println("管理员过期与历史吊销会话定时清理协程已启动")
	}
	a.startAlertDispatcher(ctx)
	if a.Store != nil {
		go a.startStorageMaintenanceWorker(ctx, 30*time.Minute)
		log.Println("存储层 WAL 非阻塞检查点与过期授权会话周期清理协程已启动")
	}
}

// runStorageMaintenanceOnce 在分布式互斥锁保护下执行单轮存储维护（SQLite 非阻塞 WAL 检查点 + 清理过期 OAuth PKCE 会话）。
func (a *Application) runStorageMaintenanceOnce(ctx context.Context) bool {
	if a.Store == nil {
		return false
	}
	if a.Bus != nil {
		release, acquired, lockErr := a.Bus.TryLock(ctx, "storage:maintenance", 2*time.Minute)
		if lockErr != nil || !acquired {
			return false
		}
		defer release()
	}
	_ = a.Store.CheckpointWALPassive(ctx)
	cutoffExpired := time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339)
	cutoffConsumed := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	_ = db.RunWithRetry(ctx, 3, func() error {
		_, err := a.Store.SQL.ExecContext(
			ctx,
			`DELETE FROM oauth_pkce_sessions WHERE expires_at < ? OR (consumed = 1 AND created_at < ?)`,
			cutoffExpired, cutoffConsumed,
		)
		return err
	})
	a.pruneHighVolumeHistory(ctx)
	return true
}

const (
	gatewayRequestRetention = 90 * 24 * time.Hour
	noisyAuditRetention     = 30 * 24 * time.Hour
	pruneBatchSize          = 5000
	pruneMaxBatches         = 20
)

// pruneHighVolumeHistory 分批清理只增不减的高频历史：超过 90 天的网关调用流水，以及超过 30 天的心跳与孤儿扫描审计。
// 登录、安全、账务与操作类审计不在此清理范围（account.sync_live 还被余额观测回溯引用）。
// 分批小事务删除，避免长时间占住 SQLite 唯一写连接。
func (a *Application) pruneHighVolumeHistory(ctx context.Context) {
	now := time.Now().UTC()
	jobs := []struct {
		query  string
		cutoff string
	}{
		{`DELETE FROM gateway_requests WHERE id IN (SELECT id FROM gateway_requests WHERE created_at < ? LIMIT ` + fmt.Sprint(pruneBatchSize) + `)`,
			now.Add(-gatewayRequestRetention).Format("2006-01-02T15:04:05Z")},
		{`DELETE FROM audit_logs WHERE id IN (SELECT id FROM audit_logs WHERE action IN ('pool.node_heartbeat', 'pool.scan_orphans') AND created_at < ? LIMIT ` + fmt.Sprint(pruneBatchSize) + `)`,
			now.Add(-noisyAuditRetention).Format("2006-01-02T15:04:05Z")},
	}
	for _, job := range jobs {
		for i := 0; i < pruneMaxBatches && ctx.Err() == nil; i++ {
			var n int64
			err := db.RunWithRetry(ctx, 3, func() error {
				res, e := a.Store.SQL.ExecContext(ctx, job.query, job.cutoff)
				if e != nil {
					return e
				}
				n, _ = res.RowsAffected()
				return nil
			})
			if err != nil || n < pruneBatchSize {
				break
			}
		}
	}
}

// startStorageMaintenanceWorker 在 worker 角色下周期性执行 SQLite 非阻塞 WAL 合并与过期 OAuth PKCE 会话清理。
func (a *Application) startStorageMaintenanceWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.runStorageMaintenanceOnce(ctx)
		}
	}
}

// ExportOpenAPIJSON 导出格式化后的完整 OpenAPI 3.1 契约 JSON，供前端自动生成强类型。
func (a *Application) ExportOpenAPIJSON() ([]byte, error) {
	return json.MarshalIndent(a.API.OpenAPI(), "", "  ")
}

// isPublicDocsEnabled 判定是否显式开启公网 /api/docs 与 /api/openapi.json 接口文档暴露（默认关闭）。
func (a *Application) isPublicDocsEnabled() bool {
	if a.Settings.EnablePublicDocs {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("COLAB_NEXUS_ENABLE_PUBLIC_DOCS"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// MarkShuttingDown 切换服务进入停机排水态（使 /api/ready 立刻返回 503，并毫秒级关闭全部 SSE/WS 长连接）。
func (a *Application) MarkShuttingDown() {
	a.shuttingDown.Store(true)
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

const (
	defaultContentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' ws: wss:; object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
	defaultPermissionsPolicy     = "camera=(), microphone=(self), geolocation=(), payment=()"
	defaultStrictTransportHeader = "max-age=31536000; includeSubDomains"
)

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if proto == "" {
		return false
	}
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = strings.TrimSpace(proto[:idx])
	}
	return strings.EqualFold(proto, "https")
}

func (a *Application) requestIDAndSecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if reqID == "" || len(reqID) > 64 {
			reqID = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", reqID)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", defaultPermissionsPolicy)
		if isHTTPSRequest(r) {
			w.Header().Set("Strict-Transport-Security", defaultStrictTransportHeader)
		}
		if !strings.HasPrefix(r.URL.Path, "/api/docs") {
			w.Header().Set("Content-Security-Policy", defaultContentSecurityPolicy)
		}
		// 动态 /api/* 接口默认禁止中间层或浏览器缓存；具名条件缓存接口（如 /api/recipes 与 SSE）可在下层按需覆盖。
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Application) clientSourceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source := extractClientSource(r, a.Settings)
		next.ServeHTTP(w, r.WithContext(auth.WithClientSource(r.Context(), source)))
	})
}

// extractClientSource 安全解析真实客户端来源 IP：
// 仅当 TrustProxyHeaders 为真且直连对端命中 TrustedProxies 时才采信转发头，
// 且对 X-Forwarded-For 严格从右向左剥离可信代理跳点取首个非可信合法 IP，彻底堵死伪造首段绕过防爆破锁定。
func extractClientSource(r *http.Request, settings core.Settings) string {
	peer := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	peer = strings.Trim(peer, "[]")
	if !settings.TrustProxyHeaders || !settings.IsTrustedProxyAddr(peer) {
		return peer
	}
	if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); fwd != "" {
		parts := strings.Split(fwd, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			cand := strings.Trim(strings.TrimSpace(parts[i]), "[]")
			if cand == "" {
				continue
			}
			parsed := net.ParseIP(cand)
			if parsed == nil {
				continue
			}
			norm := parsed.String()
			if settings.IsTrustedProxyAddr(norm) {
				continue
			}
			return norm
		}
	}
	if xri := strings.Trim(strings.TrimSpace(r.Header.Get("X-Real-IP")), "[]"); xri != "" {
		if parsed := net.ParseIP(xri); parsed != nil {
			norm := parsed.String()
			if !settings.IsTrustedProxyAddr(norm) {
				return norm
			}
		}
	}
	return peer
}
