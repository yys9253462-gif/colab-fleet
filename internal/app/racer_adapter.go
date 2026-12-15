package app

import (
	"context"
	"errors"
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

// Allocate 满足 racer.RuntimeAllocator：经指定国家区域原生拨号器向谷歌发起抢卡分配。
func (b *colabRuntimeBridge) Allocate(ctx context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	if strings.EqualFold(req.Mode, string(core.ModeSimulation)) {
		tier := "L4-24GB"
		if len(req.GPUPriority) > 0 && strings.TrimSpace(req.GPUPriority[0]) != "" {
			tier = req.GPUPriority[0]
		}
		label := colab.NormalizeGPULabel(tier, 0)
		spec := colab.OfficialGPUSpecs[label]
		if spec.Label == "" {
			spec = colab.OfficialGPUSpecs["L4-24GB"]
		}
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
		profile, err := b.accountCLIUnverifiedFast(ctx, req.AccountID)
		if err != nil {
			return nil, err
		}
		if profile == nil {
			return nil, errors.New("无法确认原生 CLI 账号绑定，未提交 T4 申请")
		}
		email, err := b.registeredCLIEmail(ctx, req.AccountID)
		if err != nil {
			return nil, err
		}
		return allocateCLIForIdentity(ctx, profile, req, email)
	}

	profile, err := b.accountCLI(ctx, req.AccountID)
	if err != nil {
		skipCardAttempts(req, racer.AcceleratorPriority(req.GPUPriority), 0, "账号授权准备未完成，未发出显卡申请")
		return nil, err
	}
	var allocated *racer.AllocateResult
	if profile != nil {
		allocated, err = allocateCLI(ctx, profile, req)
	} else {
		cli, tok, clientErr := b.newColabClientForAccount(ctx, req.AccountID, req.DialContext)
		if clientErr != nil {
			skipCardAttempts(req, racer.AcceleratorPriority(req.GPUPriority), 0, "账号连接准备未完成，未发出显卡申请")
			return nil, clientErr
		}
		allocated, err = allocateWithColabClient(ctx, cli, tok, req)
	}
	if err == nil && allocated != nil && allocated.GPUType == "A100" {
		b.measureAllocatedA100(ctx, req, profile, allocated)
	}
	return allocated, err
}

func allocateWithColabClient(ctx context.Context, cli *colab.Client, tok string, req racer.AllocateRequest) (*racer.AllocateResult, error) {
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
		attempt := beginCardAttempt(req, accels, i)
		nbh := colab.GenerateNotebookHash()
		kind := "legacy"
		if cli.UsesPublicAPI() {
			kind = "public"
		}
		claim := attempt.trackClaim(req, racer.ReviewClaim{Kind: kind, NotebookHash: nbh, Accelerator: accel})
		assignRes, assignErr := cli.Assign(ctx, tok, colab.AssignOptions{
			NotebookHash: nbh, Variant: "GPU", Accelerator: accel, HighMem: false, Receipt: &attempt.receipt,
		})
		if assignErr == nil && assignRes != nil {
			if assignRes.ReusedExisting {
				attempt.report("error", "预检返回已有运行时，未创建新实例", false)
				if req.OnReviewClaim != nil {
					return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("预检返回已有运行时，请核对账号"))
				}
				return nil, errors.New("Google 返回了已经存在的运行时，本次申请没有新建实例。请在账号池同步后查看。")
			}
			// 即使同毫秒 ctx 恰好已被其他胜出路取消，也必须返回已拿到的 assignRes 交由上层立刻补释并计入重复释放统计！
			req.WebRound.Assigned(req.AccountID, assignRes.Endpoint)
			if err := claim.confirm(req, assignRes.Endpoint); err != nil {
				attempt.failed(err, false)
				return nil, err
			}
			attempt.allocated(assignRes.Accelerator, "官方创建回执")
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
		if known, ok := colab.OfficialGPUSpecs[colab.NormalizeGPULabel(accelerator, 0)]; ok {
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
	// 入池和异步回收可能交错，操作前再次确认，禁止将已纳管实例误当重复卡停掉。
	if req.Mode == string(core.ModeLive) && req.ColabEndpoint != "" && req.AccountID != "" {
		eps, err := b.reviewPoolEndpoints(ctx, req.AccountID)
		if err != nil {
			return false, err
		}
		if slices.Contains(eps, strings.TrimSpace(req.ColabEndpoint)) {
			return false, racer.ErrInPool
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
			if err = profile.StopAdopted(ctx, req.ColabEndpoint, email); err != nil {
				return false, err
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

// proxyRegionAdapter 将 proxies.Service 适配至 racer.RegionDialerProvider 与 racer.MultiSlotRegionProvider（懒建连零泄漏 + 同国多备胎热切 + 订阅刷新主动驱逐/僵尸拨号器自动重建）。
type proxyRegionAdapter struct {
	svc *proxies.Service

	mu         sync.Mutex
	nodeGen    map[string]uint64
	activeByID map[string]map[*managedProxyDialer]struct{}
	// openNodeOverride 仅供同包单测替换底层按节点建连逻辑，生产留空并统一调用 svc.DialNodeByID。
	openNodeOverride func(ctx context.Context, nodeID string) (*proxies.RegionDialer, error)
}

// NewProxyRegionAdapter 构造支持按节点主动驱逐与失效自愈的抢卡区域代理适配器，便于在应用总控层接入订阅刷新与跨副本失效广播。
func NewProxyRegionAdapter(svc *proxies.Service) *proxyRegionAdapter {
	return &proxyRegionAdapter{
		svc:        svc,
		nodeGen:    make(map[string]uint64),
		activeByID: make(map[string]map[*managedProxyDialer]struct{}),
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
	if a.nodeGen == nil {
		a.nodeGen = make(map[string]uint64)
	}
	for id := range a.nodeGen {
		a.nodeGen[id]++
	}
	for id, set := range a.activeByID {
		if _, ok := a.nodeGen[id]; !ok {
			a.nodeGen[id] = 1
		}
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
	localGen := a.nodeGen[clean]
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
	// 若建连期间恰好发生订阅更新驱逐（节点代数推进），最多自动按新配置重拉一次以避开微秒级竞态。
	for attempt := 0; attempt < 2; attempt++ {
		gen := a.currentGen(cleanID)
		rd, err := a.openNodeDialer(ctx, cleanID)
		if err != nil {
			return nil, err
		}
		if a.currentGen(cleanID) != gen && attempt == 0 {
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
	if err == nil || ctx.Err() != nil || !isClosedDialerError(err) {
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

	targetGen := m.adapter.currentGen(m.nodeID)
	freshRD, err := m.adapter.openNodeDialer(ctx, m.nodeID)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	if m.ownerClosed {
		m.mu.Unlock()
		_ = freshRD.Close()
		return nil, errManagedDialerOwnerClosed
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

func (m *managedProxyDialer) evictCurrent() bool {
	m.mu.Lock()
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

// isClosedDialerError 识别底层内嵌代理拨号器已关闭或失效的错误，触发抢卡适配层自动重建。
func isClosedDialerError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, proxycore.ErrDialerClosed) || errors.Is(err, net.ErrClosed) {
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
				IsDirect: isDirect, LatencyMs: cm.LatencyMs,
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
