package colab

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

func (p *CLIProfile) Allocate(ctx context.Context, name, accelerator string, highMem bool) (*CLIListedSession, error) {
	return p.AllocateViaProxy(ctx, name, accelerator, highMem, nil)
}

func unconfirmedCLIAllocation(name string, attemptErr error, detail string) error {
	var gateway *APIError
	var cause string
	switch {
	case errors.As(attemptErr, &gateway):
		cause = fmt.Sprintf("上游网关返回 HTTP %d", gateway.StatusCode)
	case errors.Is(attemptErr, ErrCLIAllocationTimeout), errors.Is(attemptErr, context.DeadlineExceeded):
		cause = "等待分配回执超时"
	case errors.Is(attemptErr, ErrCLIProxyFailed):
		cause = "代理连接中断，未收到分配回执"
	case errors.Is(attemptErr, context.Canceled):
		cause = "等待分配回执时申请被取消"
	default:
		cause = "CLI 未返回可确认的分配回执"
	}
	return fmt.Errorf("%w；%s；%s，请核对本次 CLI 会话 %s", ErrRuntimeCleanupUnconfirmed, cause, detail, name)
}

func cliInventoryOutcome(err error) string {
	switch {
	case err == nil:
		return "云端清单暂未列出本次会话"
	case errors.Is(err, errCLISessionReply):
		return "未能识别云端会话清单格式"
	case errors.Is(err, context.DeadlineExceeded):
		return "查询云端会话清单超时"
	case errors.Is(err, ErrAuth):
		return "查询云端会话清单时认证失败"
	default:
		return "查询云端会话清单失败"
	}
}

func cliAllocationRejected(err error) bool {
	return errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrRateLimit) || errors.Is(err, ErrAuth) ||
		errors.Is(err, ErrAcceleratorRejected) || errors.Is(err, ErrTooManyAssignments)
}

// AllocateViaProxy 通过官方命令行申请显卡；当传入区域代理拨号函数 dialFn 时，自动拉起短命本机回环代理桥
// 将官方命令行流量经由代理池指定国家节点发出，支持同账号多国家真并发探测且严格按会话名核验防双扣费。
func (p *CLIProfile) AllocateViaProxy(ctx context.Context, name, accelerator string, highMem bool, dialFn DialContextFunc) (*CLIListedSession, error) {
	return p.AllocateViaProxyWithReceipt(ctx, name, accelerator, highMem, dialFn, nil)
}

// AllocateViaProxyWithReceipt 仅记录本次 new 的回执，清单、预检或代理诊断不能据此推定分配 HTTP 状态。
func (p *CLIProfile) AllocateViaProxyWithReceipt(ctx context.Context, name, accelerator string, highMem bool, dialFn DialContextFunc, receipt *AllocationReceipt) (*CLIListedSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.UsesWebADC() {
		return nil, errCLIWebCommand
	}
	if !cliName.MatchString(name) || !slices.Contains([]string{"T4", "L4", "G4", "A100", "H100"}, accelerator) {
		return nil, errors.New("Colab CLI 会话名或 GPU 型号无效")
	}

	// 无代理（纯本机直连）继续走原有严格串行分配逻辑，保持与历史行为 100% 一致。
	if dialFn == nil {
		unlock, err := p.lock(ctx)
		if err != nil {
			return nil, err
		}
		defer unlock()
		before, err := p.sessions(ctx)
		if err != nil {
			return nil, err
		}
		return p.allocateDirectLocked(ctx, name, accelerator, highMem, receipt, before)
	}

	// 多区域代理并发模式：为本路探测拉起独立本机回环临时代理桥，用完立即关闭。
	bridge, err := startCLIProxyBridge(dialFn)
	if err != nil {
		return nil, fmt.Errorf("%w：%s", ErrCLIProxyFailed, err.Error())
	}
	proxyURL := bridge.ProxyURL()
	proxyEnv := []string{
		"HTTP_PROXY=" + proxyURL,
		"HTTPS_PROXY=" + proxyURL,
		"ALL_PROXY=" + proxyURL,
		"http_proxy=" + proxyURL,
		"https_proxy=" + proxyURL,
		"all_proxy=" + proxyURL,
		"NO_PROXY=localhost,127.0.0.1,::1",
		"no_proxy=localhost,127.0.0.1,::1",
	}

	args := []string{"new", "-s", name, "--gpu", accelerator}
	if highMem {
		args = append(args, "--high-mem")
	}
	_, attemptErr := p.runWithEnv(ctx, proxyEnv, args...)
	receipt.observeCLI(attemptErr)
	// 先关闭并等待全部转发协程，确保判断涵盖本次 CLI 的所有连接。
	_ = bridge.Close()
	if errors.Is(attemptErr, errCLINotStarted) {
		return nil, attemptErr
	}
	if local, ok := p.localSession(name); ok {
		return local, nil
	}
	if cliAllocationRejected(attemptErr) {
		return nil, attemptErr
	}
	var gateway *APIError
	if dialErr := bridge.LastDialError(); dialErr != nil && attemptErr != nil && !errors.As(attemptErr, &gateway) {
		// 仅当本地代理桥确实录到拨号、懒握手或 403/407 故障时，才归类为代理故障并附真实底层错因。
		attemptErr = fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()))
		if !bridge.forwardedUpstream.Load() {
			// 本次代理桥从未连接上游，没有云端申请需要核对。
			return nil, attemptErr
		}
	}

	// 超时、代理中断或未知错误时，请求可能已在谷歌侧建出实例：持锁做一次远程核对，以便上层立刻补释防双扣费。
	reconcile, done := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer done()
	unlock, lockErr := p.lock(reconcile)
	if lockErr == nil {
		defer unlock()
		after, listErr := p.sessions(reconcile)
		if listErr == nil {
			unattributed := false
			for _, s := range after {
				if s.Name == name {
					return &s, nil
				}
				if s.Name == "" {
					unattributed = true
				}
			}
			if unattributed {
				return nil, unconfirmedCLIAllocation(name, attemptErr, "云端存在无法归属的实例")
			}
		}
		return nil, unconfirmedCLIAllocation(name, attemptErr, cliInventoryOutcome(listErr))
	}
	return nil, unconfirmedCLIAllocation(name, attemptErr, "未能取得账号锁以查询会话清单")
}

// 调用方持有该账号的 CLI 文件锁，已有端点永远不能作为本次申请结果。
func (p *CLIProfile) allocateDirectLocked(ctx context.Context, name, accelerator string, highMem bool, receipt *AllocationReceipt, before []CLIListedSession) (*CLIListedSession, error) {
	known := map[string]bool{}
	for _, s := range before {
		if s.Name == name {
			return nil, fmt.Errorf("%w；会话 %s 已存在", ErrRuntimeCleanupUnconfirmed, name)
		}
		known[s.Endpoint] = true
	}
	args := []string{"new", "-s", name, "--gpu", accelerator}
	if highMem {
		args = append(args, "--high-mem")
	}
	_, attemptErr := p.run(ctx, args...)
	receipt.observeCLI(attemptErr)
	if errors.Is(attemptErr, errCLINotStarted) || cliAllocationRejected(attemptErr) {
		return nil, attemptErr
	}
	// A deadline during new does not prove the provider rejected the allocation.
	// Inspect the same profile once even when the request's caller disconnected.
	reconcile, done := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer done()
	after, err := p.sessions(reconcile)
	if err == nil {
		unattributed := false
		for _, s := range after {
			if s.Name == name && !known[s.Endpoint] {
				return &s, nil
			}
			if !known[s.Endpoint] {
				unattributed = true
			}
		}
		if unattributed {
			return nil, unconfirmedCLIAllocation(name, attemptErr, "云端存在无法归属的实例")
		}
	}
	return nil, unconfirmedCLIAllocation(name, attemptErr, cliInventoryOutcome(err))
}

func cliOwner(rows []CLIListedSession, name, endpoint string) (bool, error) {
	for _, row := range rows {
		if row.Endpoint == endpoint || row.Name == name {
			if row.Endpoint == endpoint && row.Name == name {
				return true, nil
			}
			return false, errCLIWrongSession
		}
	}
	return false, nil
}

func (p *CLIProfile) Stop(ctx context.Context, name, endpoint string) error {
	if p.UsesWebADC() {
		return errCLIWebCommand
	}
	if !cliName.MatchString(name) || endpoint == "" {
		return errCLIWrongSession
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	before, err := p.sessions(ctx)
	if err != nil {
		return err
	}
	found, err := cliOwner(before, name, endpoint)
	if err != nil {
		return err
	}
	if found {
		if _, err = p.run(ctx, "stop", "-s", name); err != nil {
			return err
		}
	}
	var prior map[string]bool
	for range 2 {
		after, err := p.sessions(ctx)
		if err != nil {
			return err
		}
		found, err = cliOwner(after, name, endpoint)
		if err != nil {
			return err
		}
		if found {
			return errors.New("官方 Colab CLI 仍列有目标实例，释放尚未确认")
		}
		usage, err := p.usage(ctx)
		if err != nil {
			return err
		}
		endpoints, err := LegacyInventoryEndpoints(usage, CLIAssignments(after))
		if err != nil {
			return err
		}
		if prior != nil && !maps.Equal(prior, endpoints) {
			return errors.New("官方 Colab CLI 两次实例清单不同，释放尚未确认")
		}
		prior = endpoints
	}
	return nil
}
