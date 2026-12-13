package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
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
		assignRes, assignErr := cli.Assign(ctx, tok, colab.AssignOptions{
			NotebookHash: nbh, Variant: "GPU", Accelerator: accel, HighMem: false, Receipt: &attempt.receipt,
		})
		if assignErr == nil && assignRes != nil {
			if assignRes.ReusedExisting {
				attempt.report("error", "预检返回已有运行时，未创建新实例", false)
				return nil, errors.New("Google 返回了已经存在的运行时，本次申请没有新建实例。请在账号池同步后查看。")
			}
			// 即使同毫秒 ctx 恰好已被其他胜出路取消，也必须返回已拿到的 assignRes 交由上层立刻补释并计入重复释放统计！
			attempt.allocated(assignRes.Accelerator, "官方创建回执")
			res, chosenNBH, lastErr = assignRes, nbh, nil
			break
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
	if res.RuntimeProxyInfo.TokenExpiresInSeconds > 0 {
		expAt = time.Now().UTC().Add(time.Duration(res.RuntimeProxyInfo.TokenExpiresInSeconds) * time.Second).Format("2006-01-02T15:04:05Z")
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
	if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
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
	// 竞速回收只使用本次申请回执，不适用显卡池中跨控制台纳管的无别名端点。
	return b.releaseRuntime(ctx, pool.ReleaseRuntimeRequest{
		NodeID: req.RuntimeID, AccountID: req.AccountID, ColabEndpoint: req.ColabEndpoint,
		EndpointURL: req.EndpointURL, CLISessionName: req.CLISessionName,
		EnforceDoubleCheck: req.EnforceDoubleCheck, Mode: req.Mode,
	}, false)
}

// proxyRegionAdapter 将 proxies.Service 适配至 racer.RegionDialerProvider 与 racer.MultiSlotRegionProvider（懒建连零泄漏 + 同国多备胎热切）。
type proxyRegionAdapter struct {
	svc *proxies.Service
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
	dial := racer.DialFunc(rd.DialContext)
	return dial, &racer.RegionCandidate{
		NodeID: rd.NodeID, NodeName: rd.NodeName, RegionCode: rd.RegionCode,
		RegionLabel: rd.RegionLabel, RegionFlag: rd.RegionFlag, IsDirect: rd.IsDirect,
		LatencyMs: lat, Dial: dial, Close: rd.Close,
	}, nil
}

// ResolveRegionSlots 实现 racer.MultiSlotRegionProvider：按国返回全部多备胎候选并绑定按需懒建连与统一关闭钩子（BUG-V2-01）。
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
					rd, dErr := a.svc.DialNodeByID(openCtx, nodeID)
					if dErr != nil {
						return nil, nil, dErr
					}
					return racer.DialFunc(rd.DialContext), rd.Close, nil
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
