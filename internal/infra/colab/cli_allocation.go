package colab

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

func (p *CLIProfile) Allocate(ctx context.Context, name, accelerator string, highMem bool) (*CLIListedSession, error) {
	return p.AllocateViaProxy(ctx, name, accelerator, highMem, nil)
}

// cliUnconfirmedProxyError 表示代理断流且复核未干净的待核对错误。
// 不包装 ErrCLIProxyFailed 以防上层把待核对误降级为普通代理路由错，通过 ProxyFailed() 供引擎同步熔断坏代理并驱逐拨号器。
type cliUnconfirmedProxyError struct {
	msg string
}

func (e *cliUnconfirmedProxyError) Error() string     { return e.msg }
func (e *cliUnconfirmedProxyError) Unwrap() error     { return ErrRuntimeCleanupUnconfirmed }
func (e *cliUnconfirmedProxyError) ProxyFailed() bool { return true }

var _ ProxyFailedError = (*cliUnconfirmedProxyError)(nil)

func unconfirmedCLIAllocation(name string, attemptErr error, detail string) error {
	var gateway *APIError
	var cause string
	proxyFailed := false
	switch {
	case errors.As(attemptErr, &gateway):
		cause = fmt.Sprintf("上游网关返回 HTTP %d", gateway.StatusCode)
	case errors.Is(attemptErr, ErrCLIAllocationTimeout), errors.Is(attemptErr, context.DeadlineExceeded):
		cause = "等待分配回执超时"
	case errors.Is(attemptErr, ErrCLIProxyFailed):
		cause = "代理连接中断，未收到分配回执"
		proxyFailed = true
	case errors.Is(attemptErr, context.Canceled):
		cause = "等待分配回执时申请被取消"
	default:
		cause = "CLI 未返回可确认的分配回执"
	}
	if proxyFailed {
		return &cliUnconfirmedProxyError{
			msg: fmt.Sprintf("%s；%s；%s，请核对本次 CLI 会话 %s", ErrRuntimeCleanupUnconfirmed, cause, detail, name),
		}
	}
	return fmt.Errorf("%w；%s；%s，请核对本次 CLI 会话 %s", ErrRuntimeCleanupUnconfirmed, cause, detail, name)
}

func cliInventoryOutcome(err error) string {
	switch {
	case err == nil:
		return "云端清单暂未列出本次会话"
	case errors.Is(err, errCLIUsageConflict):
		return "云端清单、实例数量或计费状态不一致"
	case errors.Is(err, errCLIUsageUnavailable):
		return "暂时无法核对账号实例数和计费速率"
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
	var opErr *RuntimeOperationError
	if errors.As(err, &opErr) {
		return true
	}
	return errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrRateLimit) || errors.Is(err, ErrAuth) ||
		errors.Is(err, ErrAcceleratorRejected) || errors.Is(err, ErrTooManyAssignments) ||
		errors.Is(err, ErrGeoRestricted) || errors.Is(err, ErrBillingRestricted)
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
		local, err := p.localSessionIndex()
		if err != nil {
			if guard := p.lateGuard(ctx); receipt.canReview() || guard.hasPending() {
				return nil, fmt.Errorf("%w；超时后本地会话清单不可读", ErrRuntimeCleanupUnconfirmed)
			}
			return nil, err
		}
		var before []CLIListedSession
		var baseline *cliBillingBaseline
		if pre := receipt.usablePreflight(local, p.lateGuard(ctx).hasPending()); pre != nil {
			before = slices.Clone(pre.Rows)
			known := make(map[string]string, len(before))
			for _, s := range before {
				known[s.Endpoint] = s.Name
			}
			baseline = &cliBillingBaseline{known: known, rate: pre.Info.ConsumptionRateHourly}
		} else {
			before, err = p.sessions(ctx)
			if err != nil {
				return nil, err
			}
			before, err = p.checkLateBeforeBaseline(ctx, nil, before, local, receipt)
			if err != nil {
				return nil, err
			}
			if p.initialIdentity.Load() != nil {
				reader := cliRecheckReader{profile: p, routes: []cliReadRoute{{}}}
				baseline, err = reader.readBaseline(ctx, before, receipt.canReview())
				if err != nil && (receipt.canReview() || isCLIUsagePassthroughErr(err)) {
					return nil, err
				}
				if baseline != nil && len(local) > 0 && (receipt.canReview() || p.nativeTransportEnabled()) {
					pruned, aliasErr := p.checkLocalAliasesWithUsage(ctx, local, before, baseline.info, nil)
					if aliasErr != nil && (receipt.canReview() || !errors.Is(aliasErr, ErrAllocationPreflight)) {
						return nil, aliasErr
					}
					if pruned {
						if refreshed, rErr := p.localSessionIndex(); rErr == nil {
							local = refreshed
						}
					}
				}
			}
		}
		if err := receipt.checkDispatchBaseline(baseline, local); err != nil {
			return nil, err
		}
		return p.allocateDirectLocked(ctx, name, accelerator, highMem, receipt, before, local, baseline)
	}

	// 原生账号即使只有一个可用出口也须保留申请前快照和三轮复核。
	// 无身份且未请求回执的旧调用方仍不允许按空清单恢复重试。
	if receipt != nil || p.initialIdentity.Load() != nil {
		return p.AllocateConcurrentWithReceipt(ctx, name, accelerator, highMem, dialFn, receipt)
	}

	// 多区域代理并发模式：为本路探测拉起独立本机回环临时代理桥，用完立即关闭。
	bridge, err := startCLIProxyBridge(dialFn)
	if err != nil {
		return nil, fmt.Errorf("%w：%s", ErrCLIProxyFailed, err.Error())
	}
	attemptErr := p.runCLINew(ctx, name, accelerator, highMem, bridge)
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
	if attemptErr != nil &&
		!errors.Is(attemptErr, context.DeadlineExceeded) &&
		!errors.Is(attemptErr, ErrCLIAllocationTimeout) &&
		!errors.As(attemptErr, &gateway) {
		if dialErr := bridge.LastDialError(); dialErr != nil {
			// 仅当本地代理桥确实录到已认证请求的拨号、懒握手或未转发上游时的 403 白名单拦截故障时，才归类为代理故障并附真实底层错因。
			attemptErr = fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()))
		}
		if errors.Is(attemptErr, ErrCLIProxyFailed) && !bridge.forwardedUpstream.Load() {
			// 本次代理桥从未向白名单上游转发字节，回执明确标记为未发出，无云端申请需要核对。
			if receipt != nil {
				receipt.Started = false
			}
			return nil, attemptErr
		}
	}

	// 超时、代理中断或未知错误时，请求可能已在谷歌侧建出实例：持锁做一次远程核对，以便上层立刻补释防双扣费。
	reconcile, done := context.WithTimeout(cliLifetime(ctx), 60*time.Second)
	defer done()
	unlock, lockErr := p.lock(reconcile)
	if lockErr == nil {
		defer unlock()
		after, listErr := p.sessionsVia(reconcile, dialFn)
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

// 调用方持有该账号的 CLI 文件锁，已有端点（含申请前本地别名）永远不能作为本次申请结果。
func (p *CLIProfile) allocateDirectLocked(ctx context.Context, name, accelerator string, highMem bool, receipt *AllocationReceipt, before []CLIListedSession, localBefore map[string]CLIListedSession, baseline *cliBillingBaseline) (*CLIListedSession, error) {
	known := map[string]bool{}
	for localName, s := range localBefore {
		if localName == name || s.Name == name {
			return nil, fmt.Errorf("%w；会话 %s 已存在", ErrRuntimeCleanupUnconfirmed, name)
		}
		if ep := strings.TrimSpace(s.Endpoint); ep != "" {
			known[ep] = true
		}
	}
	for _, s := range before {
		if s.Name == name {
			return nil, fmt.Errorf("%w；会话 %s 已存在", ErrRuntimeCleanupUnconfirmed, name)
		}
		known[s.Endpoint] = true
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := receipt.checkDispatchBaseline(baseline, localBefore); err != nil {
		return nil, err
	}
	if err := receipt.record("", ""); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sentAt := time.Now()
	nativeMode := p.nativeTransportEnabled()
	var (
		nativeSession  *CLIListedSession
		nativeSentPost bool
		attemptErr     error
	)
	if nativeMode {
		// 原生引擎内部自行对 POST 阶段做 allocationReceiptContext 保护，并使异步长轮询实时响应外层取消与 95 秒等待预算；
		// 传入先验端点集合与落盘前冲突预检，严防反查误认领老卡或写脏 sessions.json。
		isKnown := func(ep string) bool {
			return known[ep]
		}
		beforePersist := func(ep string) error {
			cleanEP := strings.TrimSpace(ep)
			if !cliEndpointValue.MatchString(cleanEP) || known[cleanEP] {
				return unconfirmedCLIAllocation(name, nil, "实例归属冲突，不能将已有实例视为本次新卡")
			}
			return nil
		}
		allowUniqueNew := func() bool { return true }
		nativeSession, nativeSentPost, attemptErr = p.nativeAssignSessionWithBatch(ctx, name, accelerator, highMem, nil, receipt, allowUniqueNew, isKnown, beforePersist)
	} else {
		runCtx, stop := allocationReceiptContext(ctx, time.Duration(cliRequestTimeoutSeconds()+30)*time.Second)
		attemptErr = p.runCLINew(runCtx, name, accelerator, highMem, nil)
		stop()
	}
	if !nativeMode {
		receipt.observeCLI(attemptErr)
	}
	if nativeMode && attemptErr == nil && nativeSession != nil {
		ep := strings.TrimSpace(nativeSession.Endpoint)
		if !cliEndpointValue.MatchString(ep) || known[ep] {
			return nil, unconfirmedCLIAllocation(name, nil, "实例归属冲突，不能将已有实例视为本次新卡")
		}
		owned := *nativeSession
		p.lateGuard(ctx).recordAccepted(p, owned)
		return &owned, nil
	}
	if nativeMode && errors.Is(attemptErr, ErrRuntimeCleanupUnconfirmed) {
		return nil, attemptErr
	}
	if nativeMode && isVerifiedNoExtraError(attemptErr) {
		return nil, attemptErr
	}
	if errors.Is(attemptErr, errCLINotStarted) || cliAllocationRejected(attemptErr) {
		return nil, attemptErr
	}
	if nativeMode && !nativeSentPost && attemptErr != nil {
		if receipt != nil {
			receipt.Started = false
		}
		return nil, attemptErr
	}
	// 先于 sessions 读取本地 sessions.json 快照，避免云端清单短暂滞后时被官方 sessions 剪除新建别名或销毁本地建卡证据。
	localAfter, localErr := p.localSessionIndex()
	if localErr != nil {
		return nil, unconfirmedCLIAllocation(name, attemptErr, "无法读取本地 CLI 会话清单")
	}
	if entry, ok := localAfter[name]; ok {
		ep := strings.TrimSpace(entry.Endpoint)
		if ep != "" {
			if !cliEndpointValue.MatchString(ep) || known[ep] {
				return nil, unconfirmedCLIAllocation(name, attemptErr, "实例归属冲突，不能将已有实例视为本次新卡")
			}
			owned := CLIListedSession{Name: name, Endpoint: ep, Accelerator: strings.TrimSpace(entry.Accelerator)}
			p.lateGuard(ctx).recordAccepted(p, owned)
			return &owned, nil
		}
	}
	// 单路与零余额档同样要在账号锁内等待迟到的回执；进入超时复核前必须核对查询之前的本地快照。
	timeout := !receipt.canReview() && cliNewTimedOut(attemptErr) && baseline != nil && onlyKnownLocal(localAfter, baseline.known)
	budget := 20 * time.Second
	if timeout {
		budget = cliTimeoutRecheckBudget
	}
	reconcile, done := context.WithTimeout(cliLifetime(ctx), budget)
	defer done()
	reader := cliRecheckReader{profile: p, routes: []cliReadRoute{{}}}
	after, err := reader.sessions(reconcile)
	if err == nil && timeout && matchesKnownSessions(after, baseline.known) {
		var idle bool
		after, idle, err = reader.checkTimeout(reconcile, after, baseline, cliTimeoutSampleInterval)
		if idle {
			p.lateGuard(ctx).rememberSent(p, baseline, map[string]string{name: accelerator}, map[string]time.Time{name: sentAt})
			return nil, ErrCLITimeoutNoAllocation
		}
	}
	if err == nil || errors.Is(err, errCLIUsageConflict) {
		var owned *CLIListedSession
		conflict := false
		unattributed := false
		for _, s := range after {
			if s.Name == name {
				if !cliEndpointValue.MatchString(s.Endpoint) || known[s.Endpoint] {
					conflict = true
				} else {
					row := s
					owned = &row
				}
				continue
			}
			if !known[s.Endpoint] {
				unattributed = true
			}
		}
		if conflict {
			return nil, unconfirmedCLIAllocation(name, attemptErr, "实例归属冲突，不能将已有实例视为本次新卡")
		}
		if owned != nil {
			p.lateGuard(ctx).recordAccepted(p, *owned)
			if unattributed {
				const warning = "云端新增无法归属的实例，请核对账号"
				if receipt == nil {
					return owned, unconfirmedCLIAllocation(name, attemptErr, warning)
				}
				receipt.CleanupWarning = warning
			}
			return owned, nil
		}
		if unattributed {
			return nil, unconfirmedCLIAllocation(name, attemptErr, "云端存在无法归属的实例")
		}
	}
	return nil, unconfirmedCLIAllocation(name, attemptErr, cliInventoryOutcome(err))
}

func (p *CLIProfile) runCLINew(ctx context.Context, name, accelerator string, highMem bool, bridge *cliProxyBridge) error {
	var proxyEnv []string
	if bridge != nil {
		proxyURL := bridge.ProxyURL()
		proxyEnv = []string{
			"HTTP_PROXY=" + proxyURL, "HTTPS_PROXY=" + proxyURL, "ALL_PROXY=" + proxyURL,
			"http_proxy=" + proxyURL, "https_proxy=" + proxyURL, "all_proxy=" + proxyURL,
			"NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1",
		}
	}
	args := []string{"new", "-s", name, "--gpu", accelerator}
	if highMem {
		args = append(args, "--high-mem")
	}
	_, err := p.runWithEnv(ctx, proxyEnv, args...)
	return err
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

// FindSessionVerified 在单次 .nexus-operation.lock 账号锁内先核对当前 CLI 登录邮箱与登记邮箱一致，
// 再依次读取会话清单、用量与二次复核清单，彻底消除缓存失效窗口内外部切号导致将计费实例误判离线或已停机的风险。
func (p *CLIProfile) FindSessionVerified(ctx context.Context, endpoint, registeredEmail string) (*CLIListedSession, error) {
	if p.UsesWebADC() {
		return nil, errCLIWebCommand
	}
	wantEndpoint := strings.TrimSpace(endpoint)
	wantEmail := strings.TrimSpace(registeredEmail)
	if wantEndpoint == "" || wantEmail == "" {
		return nil, errCLIWrongSession
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	identity, err := p.whoAmI(ctx)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(identity.Email, wantEmail) {
		return nil, ErrCLIIdentityMismatch
	}
	p.initialIdentity.CompareAndSwap(nil, &identity.Email)
	list, err := p.sessions(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Endpoint == wantEndpoint {
			return &list[i], nil
		}
	}
	usage, err := p.usage(ctx)
	if err != nil {
		return nil, err
	}
	recheck, err := p.sessions(ctx)
	if err != nil {
		return nil, err
	}
	for i := range recheck {
		if recheck[i].Endpoint == wantEndpoint {
			return &recheck[i], nil
		}
	}
	first, err := LegacyInventoryEndpoints(usage, CLIAssignments(list))
	if err != nil {
		return nil, err
	}
	second, err := LegacyInventoryEndpoints(usage, CLIAssignments(recheck))
	if err != nil {
		return nil, err
	}
	if !maps.Equal(first, second) {
		return nil, errors.New("官方 CLI 返回的两次实例清单不同，请稍后复核")
	}
	return nil, nil
}

// StopEndpointVerified 在单次 .nexus-operation.lock 账号锁内合并身份核验、在线会话查找与双查停卡：
// 1）仅执行 1 次 whoami 与 1 次停前 sessions，消除 FindSessionVerified + StopVerified 背靠背的 2 次重复请求与无锁间隙；
// 2）目标端点在线且会话名非空（指定 expectedSessionName 时须一致）时，直接执行 stop -s 与 2 轮双查确认释放（共 7 次命令）；
// 3）目标端点首次清单未见时，复用同一把锁执行 usage + 二次 sessions（已离线保留 4 次快路径；若复查现身则同锁直接停卡并双查）。
func (p *CLIProfile) StopEndpointVerified(ctx context.Context, endpoint, expectedSessionName, registeredEmail string) error {
	if p.UsesWebADC() {
		return errCLIWebCommand
	}
	wantEndpoint := strings.TrimSpace(endpoint)
	wantName := strings.TrimSpace(expectedSessionName)
	wantEmail := strings.TrimSpace(registeredEmail)
	if wantEndpoint == "" || wantEmail == "" {
		return errCLIWrongSession
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	identity, err := p.whoAmI(ctx)
	if err != nil {
		return err
	}
	if !strings.EqualFold(identity.Email, wantEmail) {
		return fmt.Errorf("%w：未释放显卡，请重新授权", ErrCLIIdentityMismatch)
	}
	p.initialIdentity.CompareAndSwap(nil, &identity.Email)

	list, err := p.sessions(ctx)
	if err != nil {
		return err
	}
	matched, err := resolveVerifiedStopSession(list, wantEndpoint, wantName)
	if err != nil {
		return err
	}
	if matched != nil {
		if err := p.stopMatchedDirectLocked(ctx, matched.Name, wantEndpoint); err != nil {
			return err
		}
		p.lateGuard(ctx).recordReleased(p, wantEndpoint)
		return nil
	}

	// 首次清单未见目标端点：复用同一把锁做 usage + 二次 sessions 核验确认离线（4 次快路径），
	// 若二次复查重新发现目标实例则在同一把锁内直接停卡并双查。
	usage, err := p.usage(ctx)
	if err != nil {
		return err
	}
	recheck, err := p.sessions(ctx)
	if err != nil {
		return err
	}
	matched, err = resolveVerifiedStopSession(recheck, wantEndpoint, wantName)
	if err != nil {
		return err
	}
	if matched != nil {
		if err := p.stopMatchedDirectLocked(ctx, matched.Name, wantEndpoint); err != nil {
			return err
		}
		p.lateGuard(ctx).recordReleased(p, wantEndpoint)
		return nil
	}
	first, err := LegacyInventoryEndpoints(usage, CLIAssignments(list))
	if err != nil {
		return err
	}
	second, err := LegacyInventoryEndpoints(usage, CLIAssignments(recheck))
	if err != nil {
		return err
	}
	if !maps.Equal(first, second) {
		return errors.New("官方 CLI 返回的两次实例清单不同，请稍后复核")
	}
	if p.nativeTransportEnabled() {
		// 仅按已双查确认离线的端点精确移除本地残留条目并追加终止历史，不伤同名新卡，避免冻结账号抢卡 10 分钟。
		p.removeNativeSessionState("", wantEndpoint)
	}
	p.lateGuard(ctx).recordReleased(p, wantEndpoint)
	return nil
}

func resolveVerifiedStopSession(rows []CLIListedSession, wantEndpoint, wantName string) (*CLIListedSession, error) {
	var matched *CLIListedSession
	for i := range rows {
		row := rows[i]
		if row.Endpoint == wantEndpoint {
			if row.Name == "" || !cliName.MatchString(row.Name) || (wantName != "" && row.Name != wantName) {
				return nil, fmt.Errorf("%w：本账号的 CLI 环境没有该实例的匹配会话", errCLIWrongSession)
			}
			copied := row
			matched = &copied
		}
	}
	if matched != nil {
		if found, err := cliStopOwner(rows, matched.Name, wantEndpoint); err != nil || !found {
			return nil, fmt.Errorf("%w：本账号的 CLI 环境没有该实例的匹配会话", errCLIWrongSession)
		}
	}
	return matched, nil
}

func (p *CLIProfile) stopMatchedDirectLocked(ctx context.Context, name, endpoint string) error {
	if p.nativeTransportEnabled() && endpoint != "" {
		if err := p.nativeStopEndpoint(ctx, name, endpoint, nil); err != nil {
			return err
		}
		return p.verifyStoppedOnRouteLocked(ctx, name, endpoint, nil)
	}
	if _, err := p.runWithEnv(ctx, nil, "stop", "-s", name); err != nil {
		return err
	}
	return p.verifyStoppedOnRouteLocked(ctx, name, endpoint, nil)
}

// StopVerified 在单次 .nexus-operation.lock 账号锁内先核对当前 CLI 登录邮箱与登记邮箱一致，再执行停卡与二次复核，
// 与 StopAdopted 保持同等级别的防切号误判停机护栏。
func (p *CLIProfile) StopVerified(ctx context.Context, name, endpoint, registeredEmail string) error {
	if p.UsesWebADC() {
		return errCLIWebCommand
	}
	if !cliName.MatchString(name) || endpoint == "" || strings.TrimSpace(registeredEmail) == "" {
		return errCLIWrongSession
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	identity, err := p.whoAmI(ctx)
	if err != nil {
		return err
	}
	if !strings.EqualFold(identity.Email, registeredEmail) {
		return fmt.Errorf("%w：未释放显卡，请重新授权", ErrCLIIdentityMismatch)
	}
	p.initialIdentity.CompareAndSwap(nil, &identity.Email)
	if err := p.stopLocked(ctx, name, endpoint); err != nil {
		return err
	}
	p.lateGuard(ctx).recordReleased(p, endpoint)
	return nil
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
	if err := p.stopLocked(ctx, name, endpoint); err != nil {
		return err
	}
	p.lateGuard(ctx).recordReleased(p, endpoint)
	return nil
}

// StopAdopted 只用于已纳管的跨控制台卡。在同一个账号锁内重新核对身份，
// 防止将临时切换账号后的空清单误判为已停费。
func (p *CLIProfile) StopAdopted(ctx context.Context, endpoint, registeredEmail string) error {
	if p.UsesWebADC() {
		return errCLIWebCommand
	}
	if !cliEndpointValue.MatchString(endpoint) || strings.TrimSpace(registeredEmail) == "" {
		return errCLIWrongSession
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	identity, err := p.whoAmI(ctx)
	if err != nil {
		return err
	}
	if !strings.EqualFold(identity.Email, registeredEmail) {
		return fmt.Errorf("%w：未释放显卡，请重新授权", ErrCLIIdentityMismatch)
	}
	p.initialIdentity.CompareAndSwap(nil, &identity.Email)
	if err := p.stopLocked(ctx, "", endpoint); err != nil {
		return err
	}
	p.lateGuard(ctx).recordReleased(p, endpoint)
	return nil
}

// CLI 0.8.1 的 stop -s 优先匹配本地名称。遍历完整清单排除同名的其他实例，
// 也不能把多个 [?] 视作同一个别名。隧道仍仅使用原有的 cliOwner 校验。
func cliStopOwner(rows []CLIListedSession, name, endpoint string) (bool, error) {
	if name != "" {
		found := false
		for _, row := range rows {
			if row.Endpoint == endpoint || row.Name == name {
				if row.Endpoint == endpoint && row.Name == name {
					if found {
						return false, errCLIWrongSession
					}
					found = true
					continue
				}
				return false, errCLIWrongSession
			}
		}
		return found, nil
	}
	found := false
	for _, row := range rows {
		if row.Name == endpoint {
			return false, errCLIWrongSession
		}
		if row.Endpoint == endpoint {
			if found || row.Name != "" {
				return false, errCLIWrongSession
			}
			found = true
		}
	}
	return found, nil
}

func (p *CLIProfile) stopLocked(ctx context.Context, name, endpoint string) error {
	return p.stopOnRouteLocked(ctx, name, endpoint, nil)
}

// startCLIProxyBridgeForRoute 为包内代理桥启动入口，便于单测注入桥启动失败场景。
var startCLIProxyBridgeForRoute = startCLIProxyBridge

// runViaRoute 为单条官方命令行子进程按需启停独立短命代理桥，用完立即关桥并回读桥错，
// 避免跨子进程复用同一代理桥导致前序瞬断错误串扰后续失败命令。
func (p *CLIProfile) runViaRoute(ctx context.Context, dial DialContextFunc, args ...string) (string, error) {
	var env []string
	var bridge *cliProxyBridge
	if dial != nil {
		var err error
		bridge, err = startCLIProxyBridgeForRoute(dial)
		if err != nil {
			return "", fmt.Errorf("%w：%s", ErrCLIProxyFailed, err.Error())
		}
		env = buildCLIProxyOverrideEnv(bridge.ProxyURL())
	}
	out, err := p.runWithEnv(ctx, env, args...)
	if bridge != nil {
		_ = bridge.Close()
		err = wrapCLIProxyBridgeError(bridge, err)
	}
	return out, err
}

func (p *CLIProfile) stopOnRouteLocked(ctx context.Context, name, endpoint string, dial DialContextFunc) error {
	before, err := p.sessionsVia(ctx, dial)
	if err != nil {
		return err
	}
	found, err := cliStopOwner(before, name, endpoint)
	if err != nil {
		return err
	}
	if found {
		target := name
		if name == "" {
			if _, exists := p.localSession(endpoint); exists {
				return errCLIWrongSession
			}
			target = endpoint
		}
		if p.nativeTransportEnabled() && endpoint != "" {
			if err = p.nativeStopEndpoint(ctx, name, endpoint, dial); err != nil {
				return err
			}
		} else {
			if _, err = p.runViaRoute(ctx, dial, "stop", "-s", target); err != nil {
				return err
			}
		}
	}
	return p.verifyStoppedOnRouteLocked(ctx, name, endpoint, dial)
}

func (p *CLIProfile) verifyStoppedOnRouteLocked(ctx context.Context, name, endpoint string, dial DialContextFunc) error {
	var prior map[string]bool
	for range 2 {
		after, err := p.sessionsVia(ctx, dial)
		if err != nil {
			return err
		}
		found, err := cliStopOwner(after, name, endpoint)
		if err != nil {
			return err
		}
		if found {
			return errors.New("官方 Colab CLI 仍列有目标实例，释放尚未确认")
		}
		var usage *CCUInfo
		if p.nativeTransportEnabled() {
			usage, err = p.nativeUsage(ctx, dial)
			if err != nil {
				return err
			}
		} else {
			output, err := p.runViaRoute(ctx, dial, "usage")
			if err != nil {
				return err
			}
			usage, err = parseCLIUsage(output)
			if err != nil {
				return err
			}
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
	if p.nativeTransportEnabled() {
		p.removeNativeSessionState(name, endpoint)
	}
	return nil
}
