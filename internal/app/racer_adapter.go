package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// simulateAllocationSpec 按抢卡准入规则与权威硬件规格注册表为演练模式选择首个满足显存下限的档位：
// 1）不限容量 A100 在 MinVRAMGB > 40 时映射为 A100-80GB，避免固定 40GB 引发循环降级释放；
// 2）张量处理器（TPU）档位统一经权威注册表查取规格，绝不回退 L4-24GB；
// 3）多档列表中跳过低于显存下限的前置档位，选用首个满足下限的候选档位。
func simulateAllocationSpec(priority []string, minVRAMGB float64) (string, colab.GPUSpec) {
	mustSpec := func(tier string) colab.GPUSpec {
		spec, _ := colab.LookupGPUSpec(tier)
		return spec
	}
	resolveOne := func(raw string) (colab.GPUSpec, bool) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || colab.IsCPUAccelerator(trimmed) {
			return colab.GPUSpec{}, false
		}
		upper := strings.ToUpper(trimmed)
		accel := colab.ToAccelerator(trimmed)
		if accel == "NONE" {
			return colab.GPUSpec{}, false
		}
		if colab.IsTPUAccelerator(trimmed) {
			spec, ok := colab.LookupGPUSpec(trimmed)
			if !ok {
				spec = mustSpec("V5E1")
			}
			if minVRAMGB > spec.VRAMGB {
				spec.VRAMGB = minVRAMGB
			}
			return spec, true
		}
		if strings.Contains(upper, "H100") {
			return mustSpec("H100-80GB"), true
		}
		if accel == "A100" {
			if strings.Contains(upper, "80") || (!strings.Contains(upper, "40") && minVRAMGB > 40) {
				return mustSpec("A100-80GB"), true
			}
			return mustSpec("A100-40GB"), true
		}
		if spec, ok := colab.LookupGPUSpec(trimmed); ok {
			return spec, true
		}
		return mustSpec("T4-16GB"), true
	}

	var firstTier string
	var firstSpec colab.GPUSpec
	for _, raw := range priority {
		spec, ok := resolveOne(raw)
		if !ok {
			continue
		}
		if firstTier == "" {
			firstTier, firstSpec = raw, spec
		}
		if minVRAMGB <= 0 || spec.VRAMGB >= minVRAMGB {
			return raw, spec
		}
	}
	if firstTier != "" {
		return firstTier, firstSpec
	}
	switch {
	case minVRAMGB > 80:
		return "G4-Blackwell-96GB", mustSpec("G4-Blackwell-96GB")
	case minVRAMGB > 40:
		return "A100-80GB", mustSpec("A100-80GB")
	case minVRAMGB > 24:
		return "A100-40GB", mustSpec("A100-40GB")
	default:
		return "L4-24GB", mustSpec("L4-24GB")
	}
}

// Allocate 满足 racer.RuntimeAllocator：经指定国家区域原生拨号器向谷歌发起抢卡分配。
func (b *colabRuntimeBridge) Allocate(ctx context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	if strings.EqualFold(req.Mode, string(core.ModeSimulation)) {
		tier, spec := simulateAllocationSpec(req.GPUPriority, req.MinVRAMGB)
		if req.ZeroCUT4 {
			// 演练使用虚拟资源，不产生计算单元费用。
			spec.CUPerHour = 0
		}
		req.ReportSimulatedAllocation(tier, spec.Label)
		return &racer.AllocateResult{
			RuntimeID: "node-race-" + uuid.NewString()[:10], AccountID: req.AccountID,
			GPUType: spec.Label, VRAMTotalGB: spec.VRAMGB, VerifiedVRAMGB: spec.VRAMGB,
			DiskTotalGB: 195, CUPerHour: spec.CUPerHour, EndpointURL: "http://127.0.0.1:8000",
			ColabEndpoint: "sim-ep-" + uuid.NewString()[:8], AllocatedRegion: req.RegionLabel, Mode: string(core.ModeSimulation),
		}, nil
	}

	if req.ZeroCUT4 {
		if req.Mode != string(core.ModeLive) || b.accounts == nil || req.AccountID == "" {
			return nil, errors.New("0 CU 档位需要真实模式下的一个原生 CLI 账号")
		}
		// 0 CU T4 严格保持原直连同步通道，不注入异步配额项目亦不触发懒引导。
		profile, err := b.loadCLIProfileRaw(ctx, req.AccountID)
		if err != nil {
			return nil, err
		}
		if profile == nil {
			return nil, errors.New("无法确认原生 CLI 账号绑定，未提交 T4 申请")
		}
		profile.SetQuotaProject("")
		profile.SetOnQuotaProjectStale(nil)
		email, err := b.registeredCLIEmail(ctx, req.AccountID)
		if err != nil {
			return nil, err
		}
		allocated, err := allocateCLIForIdentity(ctx, profile, req, email)
		if err != nil && isCLIIdentityMismatchErr(err) {
			b.EvictAccountCLICache(req.AccountID)
		}
		return allocated, err
	}

	var profile *colab.CLIProfile
	var err error
	// 不限轮模式准备阶段（continuous.prepare）10 秒内刚完成单锁身份核验时，跳过 60 秒缓存过期后的重复 whoami 子进程。
	if base := req.ReviewBaseline; base != nil && base.Kind == "cli" && base.VerifiedEmail != "" && !base.VerifiedAt.IsZero() &&
		!base.Uncertain && !base.UsageLagged {
		if age := time.Since(base.VerifiedAt); age >= 0 && age <= 10*time.Second {
			profile, err = b.accountCLIUnverifiedFast(ctx, req.AccountID)
			if err == nil && profile != nil {
				profile.SetVerifiedIdentity(base.VerifiedEmail)
			}
		} else {
			profile, err = b.accountCLI(ctx, req.AccountID)
		}
	} else {
		profile, err = b.accountCLI(ctx, req.AccountID)
	}
	if err != nil {
		skipCardAttempts(req, racer.AcceleratorPriority(req.GPUPriority), 0, "账号授权准备未完成，未发出显卡申请")
		return nil, normalizeAccountPrepareErr(ctx, err)
	}
	var allocated *racer.AllocateResult
	if profile != nil {
		// 抢卡主路径在首次未引导且未关闭异步开关时允许非阻塞后台懒引导，随后注入最新配额项目与失效回调。
		b.attachCLIQuotaProject(ctx, req.AccountID, profile, !colab.CLIAsyncAllocDisabled())
		allocated, err = b.allocateCLIWithBridge(ctx, profile, req, "")
		if err != nil && isCLIIdentityMismatchErr(err) {
			b.EvictAccountCLICache(req.AccountID)
		}
	} else {
		cli, tok, clientErr := b.newColabClientForAccount(ctx, req.AccountID, req.DialContext)
		if clientErr != nil {
			skipCardAttempts(req, racer.AcceleratorPriority(req.GPUPriority), 0, "账号连接准备未完成，未发出显卡申请")
			return nil, normalizeAccountPrepareErr(ctx, clientErr)
		}
		allocated, err = allocateWithColabClientWithHooks(ctx, cli, tok, req, b.publicAllocationHooks(ctx, req.AccountID))
	}
	if err == nil && allocated != nil && allocated.GPUType == "A100" {
		b.measureAllocatedA100(ctx, req, profile, allocated)
	}
	return allocated, err
}

// unproxiedPrepareError 标记账号授权或连接准备阶段（全程未拨号区域代理）产生的错误，
// 保留完整 Unwrap() 错误链，供抢卡引擎按账号每轮去重且禁止调用 breaker.recordHealthy 洗白未拨号代理（跨组契约 M01-04）。
type unproxiedPrepareError struct {
	cause error
}

func (e unproxiedPrepareError) Error() string          { return e.cause.Error() }
func (e unproxiedPrepareError) Unwrap() error          { return e.cause }
func (e unproxiedPrepareError) UnproxiedPrepare() bool { return true }

var (
	_ interface{ UnproxiedPrepare() bool } = unproxiedPrepareError{}
	_ interface{ Unwrap() error }          = unproxiedPrepareError{}
)

// normalizeAccountPrepareErr 处理账号授权与连接准备阶段（原生命令行与非命令行通用）的错误：
// 该阶段全程未拨号任何区域代理，对非调用方取消引起的内部超时剥离 context.DeadlineExceeded 错误链并包装为
// colab.ErrAllocationPreflight，杜绝连环误熔断健康主代理与备胎；遇限流/配额满则转为 *racer.RateLimitError，
// 并统一附带 UnproxiedPrepare() 标记供引擎按账号每轮去重且禁止洗白未拨号代理。
func normalizeAccountPrepareErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, colab.ErrRateLimit) || errors.Is(err, colab.ErrTooManyAssignments) {
		code := http.StatusTooManyRequests
		if errors.Is(err, colab.ErrTooManyAssignments) {
			code = http.StatusPreconditionFailed
		}
		return unproxiedPrepareError{cause: &racer.RateLimitError{StatusCode: code, CooldownSeconds: 90, Message: err.Error()}}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return unproxiedPrepareError{cause: fmt.Errorf("%w：账号授权或连接准备超时（未拨号区域代理）：%s", colab.ErrAllocationPreflight, err.Error())}
	}
	return unproxiedPrepareError{cause: err}
}

func allocateWithColabClient(ctx context.Context, cli *colab.Client, tok string, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	return allocateWithColabClientWithHooks(ctx, cli, tok, req, cliAllocateHooks{})
}

func allocateWithColabClientWithHooks(ctx context.Context, cli *colab.Client, tok string, req racer.AllocateRequest, hooks cliAllocateHooks) (*racer.AllocateResult, error) {
	ctx = colab.WithCLIAllocationShutdown(ctx, req.Shutdown)
	accels := racer.AcceleratorPriority(req.GPUPriority)
	var (
		res       *colab.AssignResult
		chosenNBH string
		lastErr   error
	)
	for i, accel := range accels {
		if ctx.Err() != nil {
			skipCardAttempts(req, accels, i, "当前出口已取消，尚未开始此档申请")
			return nil, ctx.Err()
		}
		startDetail := "同步通道开始申请"
		if cli.UsesPublicAPI() {
			startDetail = "公开异步通道开始申请"
		}
		attempt := beginCardAttemptWithChannel(req, accels, i, startDetail)
		nbh := colab.GenerateNotebookHash()
		kind := "legacy"
		if cli.UsesPublicAPI() {
			kind = "public"
		}
		claim := attempt.trackClaim(req, racer.ReviewClaim{Kind: kind, NotebookHash: nbh, Accelerator: accel})
		attempt.receipt.PublicCreateIntent = hooks.onPublicIntent
		assignRes, assignErr := cli.Assign(ctx, tok, colab.AssignOptions{
			NotebookHash: nbh, Variant: "GPU", Accelerator: accel, HighMem: false, Receipt: &attempt.receipt,
		})
		if assignErr == nil && assignRes != nil {
			if assignRes.ReusedExisting {
				attempt.report("error", "预检返回已有运行时，未创建新实例", false)
				if req.OnReviewClaim != nil {
					req.WebRound.Incomplete(req.AccountID)
					return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("预检返回已有运行时，请核对账号"))
				}
				return nil, errors.New("Google 返回了已经存在的运行时，本次申请没有新建实例。请在账号池同步后查看。")
			}
			// 即使同毫秒 ctx 恰好已被其他胜出路取消，也必须返回已拿到的 assignRes 交由上层立刻补释并计入重复释放统计！
			req.WebRound.Assigned(req.AccountID, assignRes.Endpoint)
			if cli.UsesPublicAPI() && hooks.onPublicRuntime != nil {
				pubID := strings.TrimSpace(assignRes.PublicRuntimeID)
				if pubID == "" {
					pubID = assignRes.Endpoint
				}
				if e := hooks.onPublicRuntime(assignRes.Endpoint, pubID); e != nil {
					req.WebRound.Incomplete(req.AccountID)
					e = errors.Join(colab.ErrRuntimeCleanupUnconfirmed, e)
					attempt.failed(e, false)
					return nil, e
				}
			}
			if err := claim.confirm(req, assignRes.Endpoint); err != nil {
				attempt.failed(err, false)
				return nil, err
			}
			sourceLabel := "同步通道 · 官方创建回执"
			if cli.UsesPublicAPI() {
				sourceLabel = "公开异步通道 · 官方创建回执"
			}
			attempt.allocated(assignRes.Accelerator, sourceLabel)
			res, chosenNBH, lastErr = assignRes, nbh, nil
			break
		}
		if resolveErr := claim.resolveWeb(ctx, cli, tok, req, attempt.receipt, assignErr); resolveErr != nil {
			attempt.failed(resolveErr, false)
			return nil, resolveErr
		}
		reason, retry := colabAllocationFailure(req, assignErr)
		attempt.failed(assignErr, retry)
		if !retry {
			return nil, reason
		}
		lastErr = reason
	}
	if res == nil {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, colab.ErrNoCapacity
	}
	accelerator := strings.TrimSpace(res.Accelerator)
	if accelerator == "" && !cli.UsesPublicAPI() && ctx.Err() == nil {
		// 旧式创建接口可省略卡型。即使补读清单失败，仍须把此实例句柄交给引擎释放。
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		items, listErr := cli.ListAssignments(readCtx, tok)
		cancel()
		if listErr == nil {
			accelerator = assignedEndpointHardware(items, res.Endpoint)
		}
	}
	spec := colab.GPUSpec{Label: accelerator}
	if accelerator != "" {
		if known, ok := colab.LookupGPUSpec(colab.NormalizeGPULabel(accelerator, 0)); ok {
			spec = allocationHardwareSpec(known)
		}
	}
	expAt := ""
	if strings.TrimSpace(res.RuntimeProxyInfo.Token) != "" {
		// 零秒数回执通过 RuntimeProxyInfo.ExpiresAt 兜底（默认 3600s），防止公开 API A100 探卡被拒或写空库字段。
		expAt = res.RuntimeProxyInfo.ExpiresAt(time.Now().UTC()).Format("2006-01-02T15:04:05Z")
	}
	allocatedRegion := strings.TrimSpace(req.RegionLabel)
	if allocatedRegion == "" {
		allocatedRegion = strings.TrimSpace(req.RegionCode)
	}
	return &racer.AllocateResult{
		RuntimeID: "node-race-" + uuid.NewString()[:10], AccountID: req.AccountID,
		GPUType: spec.Label, VRAMTotalGB: spec.VRAMGB, VerifiedVRAMGB: spec.VRAMGB,
		DiskTotalGB: 195, CUPerHour: spec.CUPerHour, EndpointURL: res.RuntimeProxyInfo.URL,
		ColabEndpoint: res.Endpoint, ProxyURL: res.RuntimeProxyInfo.URL, ProxyToken: res.RuntimeProxyInfo.Token,
		PublicV1Beta:        cli.UsesPublicAPI(),
		ProxyTokenExpiresAt: expAt, NotebookHash: chosenNBH, AllocatedRegion: allocatedRegion, Mode: string(core.ModeLive),
	}, nil
}

// 保留原有换档策略，同时把实际决策交给本次卡型的日志。
func colabAllocationFailure(req racer.AllocateRequest, err error) (reason error, retry bool) {
	if errors.Is(err, colab.ErrAllocationSuspended) || errors.Is(err, colab.ErrAllocationClaimBusy) || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err, false
	}
	proxied := !req.IsDirect && req.DialContext != nil
	var apiErr *colab.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode == http.StatusPreconditionFailed {
			return &racer.RateLimitError{StatusCode: apiErr.StatusCode, CooldownSeconds: 90, Message: apiErr.Error()}, false
		}
		if errors.Is(err, colab.ErrGeoRestricted) && proxied {
			return &racer.ProxyRouteError{Message: apiErr.Error()}, false
		}
		return err, !errors.Is(err, colab.ErrAuth) && !errors.Is(err, colab.ErrBillingRestricted)
	}
	var operation *colab.RuntimeOperationError
	switch {
	case errors.As(err, &operation):
		return err, errors.Is(err, colab.ErrNoCapacity)
	case errors.Is(err, colab.ErrAcceleratorRejected):
		return err, true
	case errors.Is(err, colab.ErrInvalidAllocationReply), errors.Is(err, colab.ErrAuth), errors.Is(err, colab.ErrBillingRestricted):
		return err, false
	}
	if proxied {
		return &racer.ProxyRouteError{Message: err.Error()}, false
	}
	return err, false
}

func assignedEndpointHardware(items []colab.ListedAssignment, endpoint string) string {
	device := ""
	for _, item := range items {
		if item.Endpoint != endpoint {
			continue
		}
		if device != "" || strings.TrimSpace(item.Accelerator) == "" {
			return ""
		}
		device = strings.TrimSpace(item.Accelerator)
	}
	return device
}

// Release 满足 racer.RuntimeAllocator：释放降级拦截或竞速多余实例。
func (b *colabRuntimeBridge) Release(ctx context.Context, req racer.ReleaseRequest) (bool, error) {
	// 入池和异步回收可能交错，操作前再次确认（同时校验真实隧道端点与旁路映射的 nexus- 公开运行时编号），
	// 禁止将已纳管实例误当重复卡停掉；仅对本轮显存/型号不达标触发降级退卡（DowngradeReclaim=true）且满足
	// 六项严格安全条件（同轮自动纳管、无锁、非胜卡、无活跃部署、无活跃训练）的误纳管节点放行安全释放。
	if req.Mode == string(core.ModeLive) && req.ColabEndpoint != "" && req.AccountID != "" {
		eps, err := b.reviewPoolEndpoints(ctx, req.AccountID)
		if err != nil {
			return false, err
		}
		targetEP := strings.TrimSpace(req.ColabEndpoint)
		matchedPoolEP := ""
		if slices.Contains(eps, targetEP) {
			matchedPoolEP = targetEP
		} else {
			for _, ep := range eps {
				pubID, identityErr := b.lookupPublicRuntimeIDChecked(ctx, req.AccountID, ep)
				if identityErr != nil {
					return false, identityErr
				}
				if pubID != "" && strings.EqualFold(pubID, targetEP) {
					matchedPoolEP = ep
					break
				}
			}
		}
		if matchedPoolEP != "" {
			canReclaim := false
			if req.DowngradeReclaim && !req.RoundStarted.IsZero() && b.store != nil {
				okReclaim, reclaimErr := pool.CanReclaimAutoAdoptedDowngradeNode(ctx, b.store.Reader(), req.AccountID, targetEP, matchedPoolEP, req.RoundStarted)
				if reclaimErr != nil {
					return false, reclaimErr
				}
				canReclaim = okReclaim
			}
			if !canReclaim {
				return false, racer.ErrInPool
			}
		}
	}
	// 仅在复核确认新端点属于该任务后，允许按端点双查并回收无别名的 CLI 实例。
	if req.Reviewed && req.Mode == string(core.ModeLive) && req.CLISessionName == "" && req.EnforceDoubleCheck {
		profile, err := b.accountCLIUnverifiedFast(ctx, req.AccountID)
		if err != nil {
			return false, err
		}
		if profile != nil {
			email, err := b.registeredCLIEmail(ctx, req.AccountID)
			if err != nil {
				return false, err
			}
			pubID, identityErr := b.lookupPublicRuntimeIDChecked(ctx, req.AccountID, req.ColabEndpoint)
			if identityErr != nil {
				return false, identityErr
			}
			stopErr := profile.StopAdopted(ctx, req.ColabEndpoint, email)
			if isCLIIdentityMismatchErr(stopErr) {
				b.EvictAccountCLICache(req.AccountID)
				return false, stopErr
			}
			if pubID != "" {
				if profile.QuotaProject() != "" || strings.HasPrefix(strings.TrimSpace(req.ColabEndpoint), "nexus-") {
					return b.deleteAndConfirmPublicRuntime(ctx, profile, req.AccountID, req.ColabEndpoint, pubID, true, stopErr)
				}
				// 存在旁路公开实例映射但账号暂缺配额项目时，严禁跳过公开删除直接假停机并删除旁路映射。
				if stopErr != nil {
					return false, fmt.Errorf("%w: 账号暂缺配额项目，无法确认公开异步实例 %s 已停止（%w）", pool.ErrStopNotVerified, pubID, stopErr)
				}
				return false, fmt.Errorf("%w: 账号暂缺配额项目，无法确认公开异步实例 %s 已停止，已保留追踪映射", pool.ErrStopNotVerified, pubID)
			}
			if stopErr != nil {
				return false, stopErr
			}
			return true, nil
		}
	}
	return b.releaseRuntime(ctx, pool.ReleaseRuntimeRequest{
		NodeID: req.RuntimeID, AccountID: req.AccountID, ColabEndpoint: req.ColabEndpoint,
		EndpointURL: req.EndpointURL, CLISessionName: req.CLISessionName,
		EnforceDoubleCheck: req.EnforceDoubleCheck, Mode: req.Mode,
	}, false)
}

const proxyAdapterMaxNodeGen = 2048

// proxyRegionAdapter 将 proxies.Service 适配至 racer.RegionDialerProvider 与 racer.MultiSlotRegionProvider（懒建连零泄漏 + 同国多备胎热切 + 订阅刷新主动驱逐/僵尸拨号器自动重建）。
type proxyRegionAdapter struct {
	svc *proxies.Service

	mu          sync.Mutex
	allGen      uint64
	nodeGen     map[string]uint64
	activeByID  map[string]map[*managedProxyDialer]struct{}
	openingByID map[string]int
	// openNodeOverride 仅供同包单测替换底层按节点建连逻辑，生产留空并统一调用 svc.DialNodeByID。
	openNodeOverride func(ctx context.Context, nodeID string) (*proxies.RegionDialer, error)
}

// NewProxyRegionAdapter 构造支持按节点主动驱逐与失效自愈的抢卡区域代理适配器，便于在应用总控层接入订阅刷新与跨副本失效广播。
func NewProxyRegionAdapter(svc *proxies.Service) *proxyRegionAdapter {
	return &proxyRegionAdapter{
		svc:         svc,
		nodeGen:     make(map[string]uint64),
		activeByID:  make(map[string]map[*managedProxyDialer]struct{}),
		openingByID: make(map[string]int),
	}
}

func (a *proxyRegionAdapter) beginOpening(nodeID string) func() {
	clean := strings.TrimSpace(nodeID)
	if a == nil || clean == "" {
		return func() {}
	}
	a.mu.Lock()
	if a.openingByID == nil {
		a.openingByID = make(map[string]int)
	}
	a.openingByID[clean]++
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			if a.openingByID != nil {
				if n := a.openingByID[clean] - 1; n <= 0 {
					delete(a.openingByID, clean)
				} else {
					a.openingByID[clean] = n
				}
			}
			a.mu.Unlock()
		})
	}
}

// EvictProxyNodes 按代理节点编号主动驱逐抢卡拨号器池中的旧实例并推进节点代数：
// 已关闭或凭据变更的旧拨号器会被立刻断开，下一次抢卡拨号将基于最新配置自动重建（若节点已停用/删除则即时报错切备胎）。
func (a *proxyRegionAdapter) EvictProxyNodes(nodeIDs ...string) int {
	if a == nil || len(nodeIDs) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(nodeIDs))
	var victims []*managedProxyDialer

	a.mu.Lock()
	if a.nodeGen == nil {
		a.nodeGen = make(map[string]uint64)
	}
	for _, raw := range nodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		a.nodeGen[id]++
		for m := range a.activeByID[id] {
			victims = append(victims, m)
		}
	}
	// 当已驱逐历史节点代数键超过上限时，清理所有无活跃拨号器且无在途建连的离线旧键，防止长期轮换订阅引发内存慢漏。
	if len(a.nodeGen) > proxyAdapterMaxNodeGen {
		for id := range a.nodeGen {
			if _, keep := seen[id]; keep {
				continue
			}
			if len(a.activeByID[id]) > 0 || a.openingByID[id] > 0 {
				continue
			}
			delete(a.nodeGen, id)
		}
	}
	a.mu.Unlock()

	closedCount := 0
	for _, m := range victims {
		if m.evictCurrent() {
			closedCount++
		}
	}
	return closedCount
}

// EvictAllProxyNodes 主动驱逐当前全部活跃抢卡拨号器，用于全量订阅变更或全局代理重置通知。
func (a *proxyRegionAdapter) EvictAllProxyNodes() int {
	if a == nil {
		return 0
	}
	var victims []*managedProxyDialer

	a.mu.Lock()
	var maxNodeGen uint64
	for _, g := range a.nodeGen {
		if g > maxNodeGen {
			maxNodeGen = g
		}
	}
	// 将全局代数整体抬升到高于任意既有节点局部代数，并清空旧 nodeGen 键，既保证全量活跃拨号器必感知失效又彻底回收历史节点键。
	a.allGen += maxNodeGen + 1
	a.nodeGen = make(map[string]uint64)
	for _, set := range a.activeByID {
		for m := range set {
			victims = append(victims, m)
		}
	}
	a.mu.Unlock()

	closedCount := 0
	for _, m := range victims {
		if m.evictCurrent() {
			closedCount++
		}
	}
	return closedCount
}

// ActiveDialerCount 返回指定代理节点当前在抢卡适配器中登记的活跃托管拨号器数量（传入空串返回全节点总数）。
func (a *proxyRegionAdapter) ActiveDialerCount(nodeID string) int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	clean := strings.TrimSpace(nodeID)
	if clean != "" {
		return len(a.activeByID[clean])
	}
	total := 0
	for _, set := range a.activeByID {
		total += len(set)
	}
	return total
}

func (a *proxyRegionAdapter) currentGen(nodeID string) uint64 {
	clean := strings.TrimSpace(nodeID)
	a.mu.Lock()
	localGen := a.allGen + a.nodeGen[clean]
	a.mu.Unlock()
	if a.svc != nil && clean != "" {
		localGen += a.svc.DialerGeneration(clean)
	}
	return localGen
}

func (a *proxyRegionAdapter) openNodeDialer(ctx context.Context, nodeID string) (*proxies.RegionDialer, error) {
	if a.openNodeOverride != nil {
		return a.openNodeOverride(ctx, nodeID)
	}
	if a.svc == nil {
		return nil, errors.New("代理池服务未初始化，无法建立区域拨号器")
	}
	return a.svc.DialNodeByID(ctx, nodeID)
}

func (a *proxyRegionAdapter) registerManaged(m *managedProxyDialer) {
	if a == nil || m == nil || m.nodeID == "" {
		return
	}
	a.mu.Lock()
	if a.activeByID == nil {
		a.activeByID = make(map[string]map[*managedProxyDialer]struct{})
	}
	set := a.activeByID[m.nodeID]
	if set == nil {
		set = make(map[*managedProxyDialer]struct{})
		a.activeByID[m.nodeID] = set
	}
	set[m] = struct{}{}
	a.mu.Unlock()
}

func (a *proxyRegionAdapter) unregisterManaged(m *managedProxyDialer) {
	if a == nil || m == nil || m.nodeID == "" {
		return
	}
	a.mu.Lock()
	if set := a.activeByID[m.nodeID]; set != nil {
		delete(set, m)
		if len(set) == 0 {
			delete(a.activeByID, m.nodeID)
		}
	}
	a.mu.Unlock()
}

func (a *proxyRegionAdapter) wrapManagedDialer(nodeID string, rd *proxies.RegionDialer, gen uint64) *managedProxyDialer {
	m := &managedProxyDialer{
		adapter: a,
		nodeID:  strings.TrimSpace(nodeID),
		rd:      rd,
		gen:     gen,
	}
	a.registerManaged(m)
	return m
}

func (a *proxyRegionAdapter) openManagedDialer(ctx context.Context, nodeID string) (*managedProxyDialer, error) {
	cleanID := strings.TrimSpace(nodeID)
	endOpening := a.beginOpening(cleanID)
	defer endOpening()
	// 若建连期间恰好发生订阅更新驱逐（节点代数推进）或底层句柄已关闭，最多自动按新配置重拉一次；
	// 两次均失效时拒绝放行陈旧或关闭句柄，显式报错通知上层重试或切备胎。
	for attempt := 0; attempt < 2; attempt++ {
		gen := a.currentGen(cleanID)
		rd, err := a.openNodeDialer(ctx, cleanID)
		if err != nil {
			return nil, err
		}
		if a.currentGen(cleanID) != gen || isRegionDialerClosed(rd) {
			_ = rd.Close()
			continue
		}
		return a.wrapManagedDialer(cleanID, rd, gen), nil
	}
	return nil, errors.New("代理节点配置频繁变动，请重试")
}

// managedProxyDialer 封装单个代理节点在抢卡任务期间的拨号句柄：
// 支持外部按节点编号主动驱逐，以及底层拨号器被订阅同步关闭后自动感知并单次重建，彻底消灭永久缓存僵尸拨号器。
type managedProxyDialer struct {
	adapter *proxyRegionAdapter
	nodeID  string

	rebuildMu    sync.Mutex
	mu           sync.Mutex
	rd           *proxies.RegionDialer
	gen          uint64
	evictSeq     uint64
	ownerClosed  bool
	unregistered bool
}

var errManagedDialerOwnerClosed = errors.New("抢卡代理拨号器已随任务结束关闭")

func (m *managedProxyDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	rd, gen, err := m.ensureDialer(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := rd.DialContext(ctx, network, addr)
	if err == nil || ctx.Err() != nil || (!isClosedDialerError(err) && !isRegionDialerClosed(rd)) {
		return conn, err
	}
	// 底层拨号器已被订阅刷新关闭或失效，驱逐僵尸句柄并自动按最新数据库配置重建重试一次。
	rebuilt, rErr := m.rebuildIfStale(ctx, rd, gen)
	if rErr != nil {
		return nil, rErr
	}
	return rebuilt.DialContext(ctx, network, addr)
}

func (m *managedProxyDialer) ensureDialer(ctx context.Context) (*proxies.RegionDialer, uint64, error) {
	curGen := m.adapter.currentGen(m.nodeID)
	m.mu.Lock()
	if m.ownerClosed {
		m.mu.Unlock()
		return nil, 0, errManagedDialerOwnerClosed
	}
	if m.rd != nil && m.gen == curGen && !isRegionDialerClosed(m.rd) {
		rd, gen := m.rd, m.gen
		m.mu.Unlock()
		return rd, gen, nil
	}
	staleRD, staleGen := m.rd, m.gen
	m.mu.Unlock()

	rebuilt, err := m.rebuildIfStale(ctx, staleRD, staleGen)
	if err != nil {
		return nil, 0, err
	}
	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()
	return rebuilt, gen, nil
}

func (m *managedProxyDialer) rebuildIfStale(ctx context.Context, failedRD *proxies.RegionDialer, failedGen uint64) (*proxies.RegionDialer, error) {
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()

	curGen := m.adapter.currentGen(m.nodeID)
	m.mu.Lock()
	if m.ownerClosed {
		m.mu.Unlock()
		return nil, errManagedDialerOwnerClosed
	}
	// 若同节点并发协程已完成最新代数重建且新实例仍存活，直接复用而不重复拉起内嵌代理实例。
	if m.rd != nil && m.rd != failedRD && m.gen >= curGen && !isRegionDialerClosed(m.rd) {
		rd := m.rd
		m.mu.Unlock()
		return rd, nil
	}
	var oldToClose *proxies.RegionDialer
	if m.rd != nil && (m.rd == failedRD || m.gen < curGen || m.gen == failedGen || isRegionDialerClosed(m.rd)) {
		oldToClose = m.rd
		m.rd = nil
	}
	m.mu.Unlock()

	if oldToClose != nil {
		_ = oldToClose.Close()
	}

	endOpening := m.adapter.beginOpening(m.nodeID)
	defer endOpening()

	for attempt := 0; attempt < 2; attempt++ {
		m.mu.Lock()
		if m.ownerClosed {
			m.mu.Unlock()
			return nil, errManagedDialerOwnerClosed
		}
		beforeEvict := m.evictSeq
		m.mu.Unlock()

		targetGen := m.adapter.currentGen(m.nodeID)
		freshRD, err := m.adapter.openNodeDialer(ctx, m.nodeID)
		if err != nil {
			return nil, err
		}
		if m.adapter.currentGen(m.nodeID) != targetGen || isRegionDialerClosed(freshRD) {
			_ = freshRD.Close()
			continue
		}

		m.mu.Lock()
		if m.ownerClosed {
			m.mu.Unlock()
			_ = freshRD.Close()
			return nil, errManagedDialerOwnerClosed
		}
		// 写回前复核本句柄在建连返回到加锁期间是否发生驱逐或关闭，绝不回写陈旧关闭句柄。
		if m.evictSeq != beforeEvict || isRegionDialerClosed(freshRD) {
			m.mu.Unlock()
			_ = freshRD.Close()
			continue
		}
		prev := m.rd
		m.rd = freshRD
		m.gen = targetGen
		m.mu.Unlock()

		if prev != nil && prev != freshRD {
			_ = prev.Close()
		}
		return freshRD, nil
	}
	return nil, errors.New("代理节点配置频繁变动，请重试")
}

func (m *managedProxyDialer) evictCurrent() bool {
	m.mu.Lock()
	m.evictSeq++
	old := m.rd
	m.rd = nil
	m.mu.Unlock()
	if old == nil {
		return false
	}
	_ = old.Close()
	return true
}

func (m *managedProxyDialer) Close() error {
	m.mu.Lock()
	m.ownerClosed = true
	old := m.rd
	m.rd = nil
	shouldUnreg := !m.unregistered
	m.unregistered = true
	m.mu.Unlock()

	if shouldUnreg {
		m.adapter.unregisterManaged(m)
	}
	if old != nil {
		return old.Close()
	}
	return nil
}

// isRegionDialerClosed 通过底层拨号器状态探测句柄是否已被代理池关闭，提前在拨号前触发自动重建。
func isRegionDialerClosed(rd *proxies.RegionDialer) bool {
	if rd == nil {
		return true
	}
	if rd.IsDirect {
		return false
	}
	if rd.Dialer != nil {
		return rd.Dialer.IsClosed()
	}
	return rd.DialContext == nil
}

// isClosedDialerError 识别底层内嵌代理拨号器已关闭或失效的错误，触发抢卡适配层自动重建；
// 不直接把泛化 net.ErrClosed 视为拨号器关闭（底层确实关闭时由 isRegionDialerClosed(rd) 准确兜底）。
func isClosedDialerError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, proxycore.ErrDialerClosed) {
		return true
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "代理拨号器已关闭") ||
		strings.Contains(msg, "拨号器已关闭") ||
		strings.Contains(msg, "代理拨号器为空") ||
		strings.Contains(lower, "proxy dialer closed") ||
		strings.Contains(lower, "dialer is closed") ||
		strings.Contains(lower, "dialer closed")
}

func (a *proxyRegionAdapter) PickRegionDialer(ctx context.Context, regionCode string) (racer.DialFunc, *racer.RegionCandidate, error) {
	rd, err := a.svc.PickRegionDialer(ctx, regionCode)
	if err != nil {
		return nil, nil, err
	}
	lat := 0
	if rd.LatencyMs != nil {
		lat = *rd.LatencyMs
	}
	if rd.IsDirect || strings.TrimSpace(rd.NodeID) == "" || strings.EqualFold(strings.TrimSpace(rd.NodeID), "direct") {
		dial := racer.DialFunc(rd.DialContext)
		return dial, &racer.RegionCandidate{
			NodeID: rd.NodeID, NodeName: rd.NodeName, RegionCode: rd.RegionCode,
			RegionLabel: rd.RegionLabel, RegionFlag: rd.RegionFlag, IsDirect: rd.IsDirect,
			LatencyMs: lat, Dial: dial, Close: rd.Close,
		}, nil
	}
	managed := a.wrapManagedDialer(rd.NodeID, rd, a.currentGen(rd.NodeID))
	dial := racer.DialFunc(managed.DialContext)
	return dial, &racer.RegionCandidate{
		NodeID: rd.NodeID, NodeName: rd.NodeName, RegionCode: rd.RegionCode,
		RegionLabel: rd.RegionLabel, RegionFlag: rd.RegionFlag, IsDirect: rd.IsDirect,
		LatencyMs: lat, Dial: dial, Close: managed.Close,
	}, nil
}

// ResolveRegionSlots 实现 racer.MultiSlotRegionProvider：按国返回全部多备胎候选并绑定按需懒建连、主动驱逐与僵尸自愈钩子（BUG-V2-01）。
func (a *proxyRegionAdapter) ResolveRegionSlots(ctx context.Context, regionCodes []string, includeDirect bool) ([]racer.RegionExitSlot, error) {
	slotMetas, err := a.svc.ListRegionCandidates(ctx, regionCodes, includeDirect)
	if err != nil {
		return nil, err
	}
	out := make([]racer.RegionExitSlot, 0, len(slotMetas))
	for _, sm := range slotMetas {
		cands := make([]racer.RegionCandidate, 0, len(sm.Candidates))
		for _, cm := range sm.Candidates {
			nodeID := cm.NodeID
			isDirect := cm.IsDirect || sm.IsDirect
			cand := racer.RegionCandidate{
				NodeID: cm.NodeID, NodeName: cm.NodeName, RegionCode: cm.RegionCode,
				RegionLabel: cm.RegionLabel, RegionFlag: cm.RegionFlag,
				IsDirect: isDirect, SelfLoop: cm.SelfLoop, LatencyMs: cm.LatencyMs,
			}
			if !isDirect {
				cand.OpenDialer = func(openCtx context.Context) (racer.DialFunc, func() error, error) {
					managed, dErr := a.openManagedDialer(openCtx, nodeID)
					if dErr != nil {
						return nil, nil, dErr
					}
					return racer.DialFunc(managed.DialContext), managed.Close, nil
				}
			}
			cands = append(cands, cand)
		}
		out = append(out, racer.RegionExitSlot{
			RegionCode: sm.RegionCode, RegionLabel: sm.RegionLabel,
			RegionFlag: sm.RegionFlag, IsDirect: sm.IsDirect, Candidates: cands,
		})
	}
	return out, nil
}
