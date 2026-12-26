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

const (
	// closeParallelDrainTimeout 停机时并行等待后台协程、远端探针、训练、工作台与账号收尾的硬超时上限。
	// 抢卡自带 5 秒基础等待、4 秒释放宽限及 2 秒落库期限，单独与 HTTP 排水并行启动。
	closeParallelDrainTimeout  = 5 * time.Second
	closeLogFlushTimeout       = 1500 * time.Millisecond
	closeAlertDrainTimeout     = 1500 * time.Millisecond
	closeTunnelsDefaultTimeout = 3 * time.Second
	closeControlLoopTimeout    = 500 * time.Millisecond
	// closeRacerDefaultTimeout 为抢卡停机收尾施加有限硬超时上限，并受全局停机预算动态裁剪，防永久死锁与击穿 15 秒红线。
	closeRacerDefaultTimeout = 13 * time.Second
	// closeTrainingCoordWaitTimeout 并行排水超限后留给训练协调组响应取消并交还租约的有界收敛窗。
	closeTrainingCoordWaitTimeout = 1 * time.Second
	// closeGlobalShutdownBudget 自 MarkShuttingDown 起算的全局优雅停机硬预算（严格低于 systemd TimeoutStopSec=15s），
	// 为 Bus.Close() 与 Store.Close() 留足安全余量，绝不允许各阶段超时串行叠加击穿 15 秒强杀红线。
	closeGlobalShutdownBudget = 11500 * time.Millisecond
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

	startedAt                 time.Time
	shuttingDown              atomic.Bool
	shutdownStartOnce         sync.Once
	shutdownStartedAt         time.Time
	racerStopOnce             sync.Once
	racerDone                 chan struct{}
	instanceID                string
	controlCancel             context.CancelFunc
	controlDone               chan struct{}
	remoteCancel              context.CancelFunc
	bridge                    *colabRuntimeBridge
	proxyAdapter              *proxyRegionAdapter
	workerMu                  sync.Mutex
	workerWG                  sync.WaitGroup
	workerCancel              context.CancelFunc
	alertMu                   sync.Mutex
	alertStarted              bool
	alertStarting             bool
	alertDrained              bool
	alertReadyCh              chan struct{}
	alertCancel               context.CancelFunc
	alertDrainCh              chan struct{}
	alertDrainOnce            sync.Once
	alertWG                   sync.WaitGroup
	alertDedupMu              sync.Mutex
	trainingCoordCancel       context.CancelFunc
	trainingCoordWG           sync.WaitGroup
	closeDrainTimeout         time.Duration
	closeTunnelsTimeout       time.Duration
	closeRacerTimeout         time.Duration
	closeGlobalBudget         time.Duration
	trainingCoordRetry        time.Duration
	trainingCoordScanInterval time.Duration
	trainingCoordTTL          time.Duration
	tunnelInvMu               sync.Mutex
	tunnelInvState            map[string]int
	tunnelInvPending          []string
	tunnelInvWorkers          int
	lastPubWarnUnix           atomic.Int64
	v1KeyLimiter              *v1InvalidKeyLimiter
	authSaturatedLimiter      *authSaturatedTokenBucket
}

// hasActiveExternalNodeGuard 核验节点当前是否存在未过期的外部维护保护（部署、停机、删卡或节点重置写入的非 claim: 令牌）。
func hasActiveExternalNodeGuard(ctx context.Context, store *db.Store, nodeID string) (bool, error) {
	if store == nil || store.SQL == nil || strings.TrimSpace(nodeID) == "" {
		return false, nil
	}
	now := time.Now().UTC()
	if store.Dialect == db.DialectPostgres {
		if err := store.Reader().QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return false, err
		}
	}
	var count int
	if err := store.Reader().QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM training_node_guards WHERE node_id = ? AND expires_at > ? AND token NOT LIKE 'claim:%'`,
		strings.TrimSpace(nodeID), now.Unix(),
	).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// verifyUnlockedMCPCandidate 在共享节点操作锁保护内复核省略 holder 认领的候选节点：
// 必须同时确认节点仍在线、无独占锁、无外部维护保护、无活跃训练且实时显存余量满足要求。
func verifyUnlockedMCPCandidate(
	ctx context.Context,
	store *db.Store,
	poolSvc *pool.Service,
	recipesSvc *recipes.Service,
	trainSvc *training.Service,
	nodeID string,
	minVRAMGB float64,
) (*pool.NodeOut, bool, error) {
	latest, err := poolSvc.GetNode(ctx, nodeID)
	if err != nil {
		if errors.Is(err, pool.ErrNodeNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if latest.Status != "running" && latest.Status != "warm" {
		return nil, false, nil
	}
	if latest.LockHolder != nil && strings.TrimSpace(*latest.LockHolder) != "" {
		return nil, false, nil
	}
	guarded, err := hasActiveExternalNodeGuard(ctx, store, nodeID)
	if err != nil {
		return nil, false, err
	}
	if guarded {
		return nil, false, nil
	}
	if trainSvc != nil {
		active, tErr := trainSvc.HasActiveTrainingOnNode(ctx, nodeID)
		if tErr != nil {
			return nil, false, tErr
		}
		if active {
			return nil, false, nil
		}
	}
	recheck, err := recipesSvc.NodeOccupiedVRAM(ctx, nodeID)
	if err != nil {
		return nil, false, err
	}
	occ, ok := recheck[nodeID]
	if !ok {
		return nil, false, nil
	}
	if !mcpNodeHasVRAMRoom(latest, occ, minVRAMGB) {
		return nil, false, nil
	}
	return &latest, true, nil
}

// mcpNodeHasVRAMRoom 统一智能体协议（MCP）领卡与配方部署门禁的 92% 显存安全系数及真机物理显存口径，
// 杜绝 MCP 按 100% 满额领卡后紧接着部署触发 92% 硬拦截。
func mcpNodeHasVRAMRoom(node pool.NodeOut, occupied, minVRAMGB float64) bool {
	if minVRAMGB <= 0 {
		return true
	}
	usable := recipes.EffectiveNodeUsableVRAMGB(node.GPUType, node.SourceType, node.VRAMTotalGB)
	return usable*recipes.VRAMHardLimitRatio-max(node.VRAMUsedGB, occupied) >= minVRAMGB
}

// confirmLockedMCPCandidate 在 MCP 领卡完成条件加锁后复核实时显存占用：
// 1）显式校验目标节点键存在于 recheck 中，缺键（如并发切模式或节点已不可见）绝不按零占用放行；
// 2）复核报错、取消或余量不足时，基于 context.WithoutCancel 派生独立 3 秒超时上下文补偿解锁，杜绝 lock_holder 永久泄漏。
func confirmLockedMCPCandidate(
	ctx context.Context,
	poolSvc *pool.Service,
	recheckFn func(context.Context, string) (map[string]float64, error),
	updated pool.NodeOut,
	lockHolder string,
	minVRAMGB float64,
) (bool, error) {
	recheck, recheckErr := recheckFn(ctx, updated.ID)
	if recheckErr == nil {
		if occ, ok := recheck[updated.ID]; ok && mcpNodeHasVRAMRoom(updated, occ, minVRAMGB) {
			return true, nil
		}
	}
	unlockCtx, unlockCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer unlockCancel()
	if unlockErr := poolSvc.UnlockNodeByHolderInMode(unlockCtx, updated.ID, updated.Mode, lockHolder); unlockErr != nil && !errors.Is(unlockErr, pool.ErrNodeNotFound) {
		return false, unlockErr
	}
	if recheckErr != nil {
		return false, recheckErr
	}
	return false, nil
}

// isClusteredRuntime 统一集群判定：使用外部 PostgreSQL 数据库或配置了 Redis 总线时均按集群模式运行。
func isClusteredRuntime(store *db.Store, settings core.Settings) bool {
	return (store != nil && store.Dialect == db.DialectPostgres) || strings.TrimSpace(settings.RedisURL) != ""
}

func (a *Application) isClustered() bool {
	if a == nil {
		return false
	}
	return isClusteredRuntime(a.Store, a.Settings)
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
	tunnels.PreferredHostKeyAlgorithm = SSHHostKeyAlgorithmLookup(store)
	cat := catalog.MustLoad()
	instanceID := uuid.NewString()

	authSvc := auth.NewService(store, settings.AdminSessionTTLHours)
	authSvc.SetDistLock(evBus)
	accSvc := accounts.NewService(store, vault, evBus, settings)
	proxySvc := proxies.NewService(store, vault)
	bridge := newColabRuntimeBridge(store, vault, accSvc, tunnels)
	// 注册官方命令行异步抢卡谷歌云配额项目自动引导桥接器（账号同步与管理接口共用）。
	accSvc.SetAsyncQuotaBootstrapper(bridge)
	poolSvc := pool.NewService(store, vault, evBus, evBus, settings.Mode, bridge)
	poolSvc.SetSSHReachabilityProbe(tunnels.ProbeSSHReachable)
	proxyAdapter := NewProxyRegionAdapter(proxySvc)
	clustered := isClusteredRuntime(store, settings)
	racerSvc := racer.NewService(store, vault, evBus, settings.Mode, bridge, proxyAdapter)
	racerSvc.SetClustered(clustered)
	racerSvc.SetPermissionRefresh(accSvc.RefreshRacerPermissions)
	// racer.MountSSE 默认在未覆盖 sessionValidator 时直接调用 authSvc.VerifySessionHash，
	// 从而精确区分“确认会话失效（立即断流）”与“瞬时数据库超时（连续 2 次失败才断流）”，避免通过单 bool 钩子把瞬时库错折算成误踢。
	lifetime, cancelRemote := context.WithCancel(ctx)
	context.AfterFunc(lifetime, bridge.cancelCLIVerification)
	racerSvc.SetOnTaskFinishedWithContext(func(finishCtx context.Context, accountIDs []string) {
		// 抢卡结束后立即核对参与账号在谷歌侧的运行时，把本站未登记的卡纳管为正常卡（开启保活）；
		// 同时响应服务停机上下文与抢卡结束上下文取消，避免停机扫卡卡满超时上限。
		scanCtx, cancel := context.WithTimeout(finishCtx, 3*time.Minute)
		defer cancel()
		stopLink := context.AfterFunc(lifetime, cancel)
		defer stopLink()
		res, err := poolSvc.ScanAccountsForUntracked(scanCtx, accountIDs, "racer-safety-net")
		if err != nil {
			if scanCtx.Err() == nil {
				log.Printf("[星穹二代] 抢卡结束兜底核对失败：%v", err)
			}
			return
		}
		if res.OrphansFound > 0 {
			log.Printf("[星穹二代] 抢卡结束兜底核对：已纳管 %d 张本站未登记的运行卡", res.OrphansFound)
		}
	})
	recipesSvc := recipes.NewService(store, settings, cat, evBus, bridge)
	recipesSvc.SetVault(vault)
	recipesSvc.SetOnNodeReset(poolSvc.InvalidateRemoteNode)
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
	wbSvc := workbench.NewService(store, workbench.WithDefaultMode(settings.Mode), workbench.WithExecutor(bridge), workbench.WithOriginSettings(settings))
	trainSvc := training.NewService(store, bridge, bridge, voiceRegistryAdapter{gw: gwSvc}, settings.DataDir, settings.Mode)
	trainSvc.SetInstanceID(instanceID)
	if clustered {
		trainSvc.SetClusterOwnership(true)
	}
	// 接入活跃训练互斥护栏：防止显卡池非强制停机/删卡/抢锁与配方自动选卡/重置节点误中断进行中的训练任务。
	poolSvc.SetHasActiveTraining(trainSvc.HasActiveTrainingOnNode)
	recipesSvc.SetHasActiveTraining(trainSvc.HasActiveTrainingOnNode)
	// 删除自有安全外壳显卡节点或修改其主机地址/端口后，联动清理无其余节点引用的旧主机指纹钉扎，防止残留死指纹。
	cleanupSSHHostPin := func(dCtx context.Context, node pool.NodeOut) {
		if !strings.EqualFold(node.SourceType, "ssh") || node.SSHHost == nil || strings.TrimSpace(*node.SSHHost) == "" {
			return
		}
		port := 22
		if node.SSHPort > 0 {
			port = node.SSHPort
		}
		if _, delErr := DeleteSSHHostPinForHost(dCtx, store, *node.SSHHost, port); delErr != nil {
			log.Printf("[星穹二代] 清理自有安全外壳节点主机指纹告警（节点=%s）：%v", node.ID, delErr)
		}
	}
	poolSvc.SetOnNodeDeleted(cleanupSSHHostPin)
	poolSvc.SetOnSSHHostChanged(cleanupSSHHostPin)
	ledgerSvc := ledger.NewService(store, vault, settings)
	ledgerSvc.SetLockoutCounter(func() int {
		return authSvc.ActiveLockedCount(context.Background())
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
				case errors.Is(vErr, gateway.ErrKeyVerifyUnavailable):
					return "", false, http.StatusServiceUnavailable, vErr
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
			busyNodes := poolSvc.NodesWithActiveDeployments(cCtx)
			// 节点上报过真实显存后，列表里的已用显存不再叠加启动中、下载中部署的预估，须按部署容量核算另取占用。
			occupiedVRAM, occErr := recipesSvc.NodeOccupiedVRAM(cCtx, "")
			if occErr != nil {
				return nil, occErr
			}
			hasRoom := func(n *pool.NodeOut, occupied map[string]float64) bool {
				occ, ok := occupied[n.ID]
				if !ok {
					return false
				}
				return mcpNodeHasVRAMRoom(*n, occ, minVRAMGB)
			}
			// 优先按指定显卡顺序匹配在线且未加锁的空闲节点；requireIdle 为真时排除承载活跃部署的节点。
			matchCandidate := func(wantGPU string, requireIdle bool) *pool.NodeOut {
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
					// 按剩余安全显存过滤（真机物理显存 × 92% - 实测/活跃部署预留取大），与部署门禁口径严格一致。
					if !hasRoom(n, occupiedVRAM) {
						continue
					}
					if requireIdle && busyNodes[n.ID] {
						continue
					}
					if wantLower != "" && !strings.Contains(strings.ToLower(n.GPUType), wantLower) {
						continue
					}
					// 无论是否加独占锁，智能体认领均避开正在执行训练的算力节点，防止同卡资源争抢。
					if trainingActive, tErr := trainSvc.HasActiveTrainingOnNode(cCtx, n.ID); tErr != nil || trainingActive {
						continue
					}
					// 避开处于部署、停机、删卡或节点重置外部维护保护期内的算力节点，防并发双赢。
					if guarded, gErr := hasActiveExternalNodeGuard(cCtx, store, n.ID); gErr != nil || guarded {
						continue
					}
					return n
				}
				return nil
			}
			// 先在全部优先级里找无活跃部署的节点，找不到再接受余量足够但已有部署的节点。
			pick := func() *pool.NodeOut {
				for _, requireIdle := range []bool{true, false} {
					for _, gpu := range gpuPriority {
						if c := matchCandidate(gpu, requireIdle); c != nil {
							return c
						}
					}
					if len(gpuPriority) == 0 {
						if c := matchCandidate("", requireIdle); c != nil {
							return c
						}
					}
				}
				return nil
			}
			var claimedNode *pool.NodeOut
			// 列表快照可能已过期：复用与配方部署一致的共享节点操作锁 recipes:node:<mode>:<nodeID>，
			// 在省略 holder 时同样完成锁内在线/保护表/训练/显存复核；带 holder 时以条件加锁原子认领。
			for chosen = pick(); chosen != nil; chosen = pick() {
				tried[chosen.ID] = true
				nodeMode := strings.TrimSpace(chosen.Mode)
				if nodeMode == "" {
					nodeMode = string(core.ResolveRuntimeMode(cCtx, store.Reader(), settings.Mode))
				}
				var unlockNodeOp func()
				if evBus != nil {
					unlock, acquired, opLockErr := evBus.TryLock(cCtx, "recipes:node:"+nodeMode+":"+chosen.ID, 30*time.Second)
					if opLockErr != nil {
						return nil, opLockErr
					}
					if !acquired {
						continue
					}
					unlockNodeOp = unlock
				}
				if lockHolder == "" {
					verified, ok, vErr := verifyUnlockedMCPCandidate(cCtx, store, poolSvc, recipesSvc, trainSvc, chosen.ID, minVRAMGB)
					if unlockNodeOp != nil {
						unlockNodeOp()
					}
					if vErr != nil {
						return nil, vErr
					}
					if !ok {
						continue
					}
					claimedNode = verified
					break
				}
				updated, ok, lockErr := poolSvc.ClaimNodeLock(cCtx, chosen.ID, lockHolder)
				if lockErr != nil {
					if unlockNodeOp != nil {
						unlockNodeOp()
					}
					return nil, lockErr
				}
				if !ok {
					if unlockNodeOp != nil {
						unlockNodeOp()
					}
					continue
				}
				// 加锁后复核：快照之后新开的部署可能已占掉余量、或并发切模式致缺键，不达标则用脱离取消的上下文释放锁。
				confirmed, confirmErr := confirmLockedMCPCandidate(cCtx, poolSvc, recipesSvc.NodeOccupiedVRAM, updated, lockHolder, minVRAMGB)
				if unlockNodeOp != nil {
					unlockNodeOp()
				}
				if confirmErr != nil {
					return nil, confirmErr
				}
				if confirmed {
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
		mcp.WithNodeUnlocker(func(uCtx context.Context, nodeID, holder, reason string) (map[string]any, error) {
			cleanID := strings.TrimSpace(nodeID)
			wantHolder := strings.TrimSpace(holder)
			// 改用单事务 CAS 原子按持有者解锁，彻底消除先查后解竞态（TOCTOU）误解他人新锁风险。
			unlocked, unlockErr := poolSvc.UnlockNodeByHolder(uCtx, cleanID, wantHolder)
			if unlockErr != nil {
				return nil, unlockErr
			}
			nodeName := ""
			nodeStatus := ""
			if node, getErr := poolSvc.GetNode(uCtx, cleanID); getErr == nil {
				nodeName = node.Name
				nodeStatus = node.Status
			}
			msg := "已释放节点独占锁，算力节点与在线模型保持运行"
			if !unlocked {
				msg = "该算力节点当前未加独占锁，算力节点与在线模型保持运行"
			}
			if cleanReason := strings.TrimSpace(reason); cleanReason != "" {
				msg = msg + "（原因：" + cleanReason + "）"
			}
			return map[string]any{
				"ok":        true,
				"action":    "unlock",
				"node_id":   cleanID,
				"node_name": nodeName,
				"status":    nodeStatus,
				"unlocked":  unlocked,
				"message":   msg,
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
				RecipeID:          recipeID,
				NodeID:            nodeID,
				Params:            params,
				ForceOverride:     forceOverride,
				ConfirmLockedNode: mcp.ConfirmLockedNode(dCtx) || forceOverride,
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
				"node_id":         res.NodeID,
				"path":            res.Path,
				"items":           res.Items,
				"total":           res.Total,
				"total_entries":   res.TotalEntries,
				"truncated":       res.Truncated,
				"skipped_invalid": res.SkippedInvalid,
			}, nil
		}),
		mcp.WithRequestLogger(func(lCtx context.Context, keyID, method string, statusCode int, latencyMS int64, errMsg string) {
			// 复用推理网关异步批量写入队列，避免公网高频未认证请求同步争用单机数据库写连接导致写锁拒绝服务。
			cleanMethod := strings.TrimSpace(method)
			if cleanMethod == "" {
				cleanMethod = "mcp"
			}
			if r := []rune(strings.ToValidUTF8(cleanMethod, "")); len(r) > 128 {
				cleanMethod = string(r[:128])
			}
			cleanErr := strings.TrimSpace(errMsg)
			if r := []rune(strings.ToValidUTF8(cleanErr, "")); len(r) > 400 {
				cleanErr = string(r[:400])
			}
			gwSvc.LogRequest(lCtx, gateway.GatewayRequestLog{
				Protocol:        "mcp",
				Model:           cleanMethod,
				KeyID:           strings.TrimSpace(keyID),
				RoutingStrategy: "mcp_direct",
				StatusCode:      statusCode,
				LatencyMS:       latencyMS,
				ErrorMessage:    cleanErr,
			})
		}),
	)

	a := &Application{
		bridge:               bridge,
		proxyAdapter:         proxyAdapter,
		remoteCancel:         cancelRemote,
		Settings:             settings,
		updates:              newPanelUpdateChecker(core.Version, core.BuildTime, settings.DataDir),
		Store:                store,
		Vault:                vault,
		Bus:                  evBus,
		Tunnels:              tunnels,
		Auth:                 authSvc,
		Accounts:             accSvc,
		Proxies:              proxySvc,
		Pool:                 poolSvc,
		Racer:                racerSvc,
		Recipes:              recipesSvc,
		Gateway:              gwSvc,
		Workbench:            wbSvc,
		Training:             trainSvc,
		Ledger:               ledgerSvc,
		MCP:                  mcpSvc,
		startedAt:            time.Now(),
		instanceID:           instanceID,
		v1KeyLimiter:         newV1InvalidKeyLimiter(),
		authSaturatedLimiter: newAuthSaturatedTokenBucket(),
	}
	authSvc.SetSessionRevokedHook(func(hash string, others bool) {
		if others {
			a.disconnectOtherSessionStreamsCluster(hash)
		} else {
			a.disconnectSessionStreamsCluster(hash)
		}
	})
	a.updates.setBaseContext(lifetime)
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
	// 在集群控制广播挂载完毕后再同步 54 款内置模型目录至数据库（严格保护用户自定义 builtin=0 配方），
	// 确保滚动升级写入新版目录时同步向尚未重启的旧副本发出目录失效广播，避免条件请求命中过期 ETag。
	if syncErr := recipesSvc.EnsureCatalogSynced(ctx); syncErr != nil {
		log.Printf("同步内置模型目录告警（稍后自动重试）: %v", syncErr)
	}
	a.startClusterControlLoop()
	a.mountRoutes()
	return a, nil
}

// MarkShuttingDown 切换服务进入停机排水态：
// 1. 使 /api/ready 立刻返回 503，并毫秒级关闭全部事件流与交互终端长连接；
// 2. 提前非阻塞取消后台协程、远端观测、云盘挂载授权、在途抢卡任务与训练监控，使其在 HTTP 排水窗口内同步开始收敛；
// 3. 训练分布式协调锁保持持有直至 Close 阶段一训练协程收尾后释放，防止提前交锁引发状态竞争。
func (a *Application) MarkShuttingDown() {
	a.shutdownStartOnce.Do(func() {
		a.shutdownStartedAt = time.Now()
	})
	a.shuttingDown.Store(true)
	a.workerMu.Lock()
	controlCancel := a.controlCancel
	workerCancel := a.workerCancel
	a.workerMu.Unlock()
	if controlCancel != nil {
		controlCancel()
	}
	if workerCancel != nil {
		workerCancel()
	}
	if a.remoteCancel != nil {
		a.remoteCancel()
	}
	if a.bridge != nil {
		a.bridge.cancelCLIVerification()
		a.bridge.CancelDriveMounts()
	}
	if a.Racer != nil {
		a.Racer.CloseStreams()
		// 提前非阻塞取消本机在途抢卡任务，使其与 HTTP 排水并行收尾。
		a.Racer.CancelLocalTask("")
		a.racerStopOnce.Do(func() {
			a.racerDone = make(chan struct{})
			go func() {
				defer close(a.racerDone)
				runSafeBackground("racer-shutdown", a.Racer.Shutdown)
			}()
		})
	}
	if a.Training != nil {
		// 提前非阻塞通知训练服务进入优雅停机（保留可断点续传状态，避免卡满等待上限）。
		a.Training.BeginShutdown()
	}
	if a.Workbench != nil {
		a.Workbench.CloseStreams()
	}
}

// Close 按全局停机硬预算动态裁剪各阶段超时，并行收敛业务协程并有序关闭计量队列、远端隧道、事件总线与数据库连接。
func (a *Application) Close() error {
	a.MarkShuttingDown()

	globalBudget := a.closeGlobalBudget
	if globalBudget <= 0 {
		globalBudget = closeGlobalShutdownBudget
	}
	deadline := a.shutdownStartedAt.Add(globalBudget)
	capBudget := func(want, reserveForNext time.Duration) time.Duration {
		rem := time.Until(deadline) - reserveForNext
		if rem <= 0 {
			return 0
		}
		if want <= 0 || want > rem {
			return rem
		}
		return want
	}

	drainTimeout := a.closeDrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = closeParallelDrainTimeout
	}
	// 为日志刷盘、告警排水、远端隧道、总线与数据库预留基础收尾余量（最低不超全局截止时间）。
	drainBudget := capBudget(drainTimeout, 1500*time.Millisecond)
	if drainBudget <= 0 {
		drainBudget = capBudget(drainTimeout, 0)
	}

	// 阶段一：在统一硬超时内并行收敛依赖隧道和数据库的上层协程，并同步并行等待 CLI 身份核验取消收敛。
	var drainWG sync.WaitGroup
	runDrain := func(fn func()) {
		drainWG.Add(1)
		go func() {
			defer drainWG.Done()
			fn()
		}()
	}

	runDrain(a.workerWG.Wait)
	if a.Gateway != nil {
		runDrain(func() {
			if drainBudget > 0 {
				gwCtx, gwCancel := context.WithTimeout(context.Background(), drainBudget)
				defer gwCancel()
				_ = a.Gateway.CloseWithContext(gwCtx)
				return
			}
			a.Gateway.Close()
		})
	}
	if a.Pool != nil {
		runDrain(a.Pool.WaitRemoteNodeProbes)
	}
	if a.bridge != nil {
		runDrain(a.bridge.stopCLIVerification)
		runDrain(a.bridge.CloseDriveMounts)
	}
	if a.Training != nil {
		runDrain(func() {
			_ = a.Training.ShutdownWithTimeout(drainBudget)
			// 仅在训练收尾收敛后再释放分布式协调锁，杜绝停机排水初段提前交锁。
			a.releaseTrainingCoordinator()
		})
	} else {
		runDrain(a.releaseTrainingCoordinator)
	}
	if a.Workbench != nil {
		runDrain(func() { _ = a.Workbench.ShutdownWithTimeout(drainBudget) })
	}
	if a.Accounts != nil {
		runDrain(a.Accounts.Shutdown)
	}
	if a.Proxies != nil {
		runDrain(func() {
			pCtx, pCancel := context.WithTimeout(context.Background(), drainBudget)
			defer pCancel()
			_ = a.Proxies.Shutdown(pCtx)
		})
	}

	drainDone := make(chan struct{})
	go func() {
		drainWG.Wait()
		close(drainDone)
	}()
	if drainBudget > 0 {
		drainTimer := time.NewTimer(drainBudget)
		select {
		case <-drainDone:
			drainTimer.Stop()
		case <-drainTimer.C:
			log.Printf("[星穹二代] 优雅停机并行收敛达到 %v 上限，继续刷盘计量日志并释放底层资源", drainBudget)
			// 即使并行排水已达上限，也触发训练协调锁取消并短暂等待其退出，避免关库/关总线后产生并发写异常。
			a.workerMu.Lock()
			coordCancel := a.trainingCoordCancel
			a.workerMu.Unlock()
			if coordCancel != nil {
				coordCancel()
				if coordWait := capBudget(closeTrainingCoordWaitTimeout, 500*time.Millisecond); coordWait > 0 {
					coordDone := make(chan struct{})
					go func() {
						a.trainingCoordWG.Wait()
						close(coordDone)
					}()
					coordTimer := time.NewTimer(coordWait)
					select {
					case <-coordDone:
						coordTimer.Stop()
					case <-coordTimer.C:
						log.Printf("[星穹二代] 训练协调协程等待退出超过 %v，继续完成底层资源释放", coordWait)
					}
				}
			}
		}
	}

	// 阶段二：若阶段一并行排水触及上限，先在受控预算内再等一次异步生图队列收尾，再刷盘计量日志，防止关隧道/关库竞态。
	if a.Gateway != nil {
		if gwWait := capBudget(1500*time.Millisecond, 1000*time.Millisecond); gwWait > 0 {
			gwCtx, gwCancel := context.WithTimeout(context.Background(), gwWait)
			if err := a.Gateway.CloseWithContext(gwCtx); err != nil {
				log.Printf("[星穹二代] 异步生图队列收尾等待达到 %v 上限，继续推进日志刷盘与资源关闭", gwWait)
			}
			gwCancel()
		}
		if flushWait := capBudget(closeLogFlushTimeout, 1000*time.Millisecond); flushWait > 0 {
			a.Gateway.FlushRequestLogs(flushWait)
		} else if rem := capBudget(closeLogFlushTimeout, 0); rem > 0 {
			a.Gateway.FlushRequestLogs(rem)
		}
	}
	// 控制循环在进入停机时已取消。等待退出后再关隧道，禁止迟到的广播发起新任务。
	a.workerMu.Lock()
	controlDone := a.controlDone
	a.workerMu.Unlock()
	if controlDone != nil {
		if ctrlWait := capBudget(closeControlLoopTimeout, 800*time.Millisecond); ctrlWait > 0 {
			timer := time.NewTimer(ctrlWait)
			select {
			case <-controlDone:
				timer.Stop()
			case <-timer.C:
				log.Print("集群控制循环仍在退出，已阻止新增失效任务")
			}
		}
	}
	// 不让一般后台任务的 5 秒上限截断抢卡释放回执与超时状态落库，同时按自 MarkShuttingDown 起的全局停机预算动态裁剪上限，
	// 严防抢卡与后续告警/隧道收尾串行叠加击穿 systemd TimeoutStopSec=15s 强杀红线。
	if a.racerDone != nil {
		racerTimeout := a.closeRacerTimeout
		if racerTimeout <= 0 {
			racerTimeout = closeRacerDefaultTimeout
		}
		// 始终为告警排水与隧道关闭预留至少 1.2 秒（当全局预算允许时）。
		racerWait := capBudget(racerTimeout, 1200*time.Millisecond)
		if racerWait <= 0 {
			racerWait = capBudget(racerTimeout, 0)
		}
		if racerWait > 0 {
			racerTimer := time.NewTimer(racerWait)
			select {
			case <-a.racerDone:
				racerTimer.Stop()
			case <-racerTimer.C:
				log.Printf("[星穹二代] 抢卡收尾等待达到 %v 上限，继续完成告警排水与资源关闭", racerWait)
			}
		} else {
			select {
			case <-a.racerDone:
			default:
				log.Printf("[星穹二代] 全局停机预算已紧迫，跳过继续阻塞等待抢卡收尾并立即推进告警与资源关闭")
			}
		}
	}
	// 阶段三：待抢卡收尾与终态事件广播完成后，在剩余停机预算内收尾告警转发器与远端隧道。
	alertWait := capBudget(closeAlertDrainTimeout, 400*time.Millisecond)
	if alertWait <= 0 {
		alertWait = 100 * time.Millisecond
	}
	a.drainAlertDispatcher(alertWait)

	if a.Tunnels != nil {
		tunnelsTimeout := a.closeTunnelsTimeout
		if tunnelsTimeout <= 0 {
			tunnelsTimeout = closeTunnelsDefaultTimeout
		}
		tunnelsWait := capBudget(tunnelsTimeout, 0)
		if tunnelsWait <= 0 {
			tunnelsWait = 150 * time.Millisecond
		}
		tunnelsDone := make(chan struct{})
		go func() {
			a.Tunnels.CloseAll()
			close(tunnelsDone)
		}()
		tunnelsTimer := time.NewTimer(tunnelsWait)
		select {
		case <-tunnelsDone:
			tunnelsTimer.Stop()
		case <-tunnelsTimer.C:
			log.Printf("[星穹二代] 关闭远端隧道达到 %v 超时上限，继续完成总线与数据库收尾", tunnelsWait)
		}
	}
	// 阶段四：关闭事件总线。
	if a.Bus != nil {
		_ = a.Bus.Close()
	}
	// 阶段五：最后关闭数据库连接。
	if a.Store != nil {
		return a.Store.Close()
	}
	return nil
}
