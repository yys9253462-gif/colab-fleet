package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// EvictAccountCLICache 在账号删除、变更代理或重新绑定 CLI 时主动驱逐其短期核验缓存，防止内存慢漏与陈旧凭据复用。
func (b *colabRuntimeBridge) EvictAccountCLICache(accountID string) {
	if b == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	b.cliVerifyMu.Lock()
	id := strings.TrimSpace(accountID)
	delete(b.cliVerifyCache, id)
	if flight := b.cliVerifyInflight[id]; flight != nil {
		if flight.cancel != nil {
			flight.cancel()
		}
		delete(b.cliVerifyInflight, id)
	}
	b.cliVerifyMu.Unlock()
}

func (b *colabRuntimeBridge) pruneExpiredCLICacheLocked(now time.Time) {
	for id, entry := range b.cliVerifyCache {
		if !now.Before(entry.expiresAt) {
			delete(b.cliVerifyCache, id)
		}
	}
}

func (b *colabRuntimeBridge) accountCLI(ctx context.Context, accountID string) (*colab.CLIProfile, error) {
	if b.accounts == nil || accountID == "" {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 先查 60 秒短期核验缓存（目录与代理未变时免重复拉起外部 colab whoami 抢锁）。
	now := time.Now()
	b.cliVerifyMu.Lock()
	if b.cliVerifyClosed {
		b.cliVerifyMu.Unlock()
		return nil, context.Canceled
	}
	if cached, ok := b.cliVerifyCache[accountID]; ok && now.Before(cached.expiresAt) {
		b.cliVerifyMu.Unlock()
		if cached.profile != nil {
			proxyURL, pErr := b.resolveDefaultProxyForAccount(ctx, accountID)
			if pErr != nil {
				b.EvictAccountCLICache(accountID)
				return nil, pErr
			}
			if e := cached.profile.SetDefaultProxy(proxyURL); e != nil {
				b.EvictAccountCLICache(accountID)
				return nil, e
			}
		}
		return cached.profile, nil
	}
	if len(b.cliVerifyCache) > 32 {
		b.pruneExpiredCLICacheLocked(now)
	}
	// 同账号同毫秒并发起飞的多区域探测共享一次真实 WhoAmI 核验与令牌预热，避免并发抢写密钥环。
	if b.cliVerifyInflight == nil {
		b.cliVerifyInflight = make(map[string]*cliVerifyFlight)
	}
	flight := b.cliVerifyInflight[accountID]
	if flight == nil {
		// 核验由桥接服务持有。每位调用者只控制自己的等待时间，停机统一取消并回收。
		verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		flight = &cliVerifyFlight{done: make(chan struct{}), cancel: cancel}
		b.cliVerifyInflight[accountID] = flight
		b.cliVerifyWG.Go(func() { defer cancel(); b.verifyAccountCLI(verify, accountID, flight) })
	}
	b.cliVerifyMu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		return flight.profile, flight.err
	}
}

func (b *colabRuntimeBridge) verifyAccountCLI(ctx context.Context, id string, flight *cliVerifyFlight) {
	profile, dir, email, proxy, err := b.resolveVerifiedAccountCLI(ctx, id)
	b.cliVerifyMu.Lock()
	defer b.cliVerifyMu.Unlock()
	defer close(flight.done)
	if b.cliVerifyInflight[id] != flight || b.cliVerifyClosed {
		flight.err = context.Canceled
		return
	}
	delete(b.cliVerifyInflight, id)
	flight.profile, flight.err = profile, err
	if err != nil {
		delete(b.cliVerifyCache, id)
		return
	}
	if b.cliVerifyCache == nil {
		b.cliVerifyCache = make(map[string]cliVerifyCacheEntry)
	}
	b.cliVerifyCache[id] = cliVerifyCacheEntry{profile: profile, dir: dir, email: email, proxyURL: proxy, expiresAt: time.Now().Add(cliVerifyCacheTTL)}
}

func (b *colabRuntimeBridge) cancelCLIVerification() {
	b.cliVerifyMu.Lock()
	b.cliVerifyClosed = true
	for _, f := range b.cliVerifyInflight {
		if f.cancel != nil {
			f.cancel()
		}
	}
	clear(b.cliVerifyInflight)
	b.cliVerifyMu.Unlock()
}

func (b *colabRuntimeBridge) stopCLIVerification() {
	b.cancelCLIVerification()
	b.cliVerifyMu.Lock()
	clear(b.cliVerifyCache)
	b.cliVerifyMu.Unlock()
	done := make(chan struct{})
	go func() { b.cliVerifyWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		log.Print("账号身份验证未在停机时限内退出")
	}
}

// accountCLIForVerifiedOp 加载原生 CLIProfile 供随后立即在单次 .nexus-operation.lock 内重验 whoAmI 的路径使用：
// 始终绕过 60 秒身份核验缓存结论；正常路径从账号服务实时重读目录与代理，同时兼容白盒测试夹具手工注入的轻量缓存项（dir == ""）。
func (b *colabRuntimeBridge) accountCLIForVerifiedOp(ctx context.Context, accountID string) (*colab.CLIProfile, error) {
	if b.accounts == nil || accountID == "" {
		return nil, nil
	}
	b.cliVerifyMu.Lock()
	if cached, ok := b.cliVerifyCache[accountID]; ok && cached.profile != nil && cached.dir == "" && time.Now().Before(cached.expiresAt) {
		b.cliVerifyMu.Unlock()
		return cached.profile, nil
	}
	b.cliVerifyMu.Unlock()
	return b.accountCLIUnverifiedFast(ctx, accountID)
}

// accountCLIUnverifiedFast 供已有存活复用隧道的热路径快速加载原生 CLIProfile，跳过外部 WhoAmI 联网往返。
func (b *colabRuntimeBridge) accountCLIUnverifiedFast(ctx context.Context, accountID string) (*colab.CLIProfile, error) {
	if b.accounts == nil || accountID == "" {
		return nil, nil
	}
	dir, err := b.accounts.NativeCLIProfile(ctx, accountID)
	if err != nil || dir == "" {
		return nil, err
	}
	profile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), dir)
	if err != nil {
		return nil, err
	}
	if profile.UsesWebADC() {
		return nil, errors.New("该 CLI 环境使用网页授权，但账号缺少对应的 Google 绑定，请重新绑定")
	}
	proxyURL, err := b.resolveDefaultProxyForAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if e := profile.SetDefaultProxy(proxyURL); e != nil {
		return nil, e
	}
	return profile, nil
}

func (b *colabRuntimeBridge) resolveVerifiedAccountCLI(ctx context.Context, accountID string) (*colab.CLIProfile, string, string, string, error) {
	// Browser-authorized CLI accounts manage runtimes through the public Colab API.
	dir, err := b.accounts.NativeCLIProfile(ctx, accountID)
	if err != nil || dir == "" {
		return nil, "", "", "", err
	}
	profile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), dir)
	if err != nil {
		return nil, "", "", "", err
	}
	if profile.UsesWebADC() {
		return nil, "", "", "", errors.New("该 CLI 环境使用网页授权，但账号缺少对应的 Google 绑定，请重新绑定")
	}
	proxyURL, err := b.resolveDefaultProxyForAccount(ctx, accountID)
	if err != nil {
		return nil, "", "", "", err
	}
	if e := profile.SetDefaultProxy(proxyURL); e != nil {
		return nil, "", "", "", e
	}
	email, err := b.registeredCLIEmail(ctx, accountID)
	if err != nil {
		return nil, "", "", "", err
	}
	identity, err := profile.WhoAmI(ctx)
	if err != nil {
		return nil, "", "", "", err
	}
	if !strings.EqualFold(identity.Email, email) {
		return nil, "", "", "", errors.New("CLI 环境当前登录的账号与登记邮箱不同")
	}
	return profile, dir, email, proxyURL, nil
}

func (b *colabRuntimeBridge) registeredCLIEmail(ctx context.Context, accountID string) (string, error) {
	var email string
	err := b.store.Reader().QueryRowContext(ctx, "SELECT email FROM accounts WHERE id=?", accountID).Scan(&email)
	return email, err
}

func allocateCLI(ctx context.Context, cli *colab.CLIProfile, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	return allocateCLIForIdentity(ctx, cli, req, "")
}

// isStopRetryOnly 识别批组因同批胜卡、降级卡、限流、配额、鉴权或代理核清而仅抑制本路换档的信号。
func isStopRetryOnly(err error) bool {
	var sr interface{ StopRetryOnly() bool }
	return errors.As(err, &sr) && sr.StopRetryOnly()
}

// isUnconfirmedPeerErr 识别批组显式传递的同批待核对同伴错误信号。
func isUnconfirmedPeerErr(err error) bool {
	var up interface{ UnconfirmedPeer() bool }
	if errors.As(err, &up) && up.UnconfirmedPeer() {
		return true
	}
	var hu interface{ HasUnconfirmed() bool }
	return errors.As(err, &hu) && hu.HasUnconfirmed()
}

// unconfirmedProxyPeerError 在零字节代理失败且同批存在真实待核对同伴时返回：
// 既包装 colab.ErrRuntimeCleanupUnconfirmed 阻止上层热切备胎并隔离账号复核，
// 又实现 ProxyFailed() bool 以咬合抢卡引擎（P1-10）同步熔断并驱逐故障代理。
type unconfirmedProxyPeerError struct {
	cause error
}

func (e unconfirmedProxyPeerError) Error() string {
	return fmt.Sprintf("%s：同批存在待核对回执，暂停该账号追加申请（%v）", colab.ErrRuntimeCleanupUnconfirmed.Error(), e.cause)
}

func (e unconfirmedProxyPeerError) Unwrap() []error {
	return []error{colab.ErrRuntimeCleanupUnconfirmed, e.cause}
}

func (e unconfirmedProxyPeerError) ProxyFailed() bool { return true }

// proxyRouteNoFailoverError 在零字节代理失败且同批已触发纯停止换档（如胜卡实测、降级卡、限流、配额满、鉴权或有限轮）时返回：
// 包装 *racer.ProxyRouteError 以保持引擎熔断驱逐死代理，并通过 NoFailover() bool 通知引擎跳过同国备胎热切。
type proxyRouteNoFailoverError struct {
	route *racer.ProxyRouteError
}

func (e proxyRouteNoFailoverError) Error() string {
	return e.route.Error()
}

func (e proxyRouteNoFailoverError) Unwrap() error {
	return e.route
}

func (e proxyRouteNoFailoverError) NoFailover() bool { return true }

// proxyIdleNoFailoverError 在代理中途断流且已三次核清无新增、同时同批触发停止换档时返回：
// 保留完整 colab.ErrCLIProxyIdle 错误链使有限轮命中引擎专属核清分支，并通过 NoFailover() 阻止本轮热切同国备胎。
type proxyIdleNoFailoverError struct {
	cause error
}

func (e proxyIdleNoFailoverError) Error() string    { return e.cause.Error() }
func (e proxyIdleNoFailoverError) Unwrap() error    { return e.cause }
func (e proxyIdleNoFailoverError) NoFailover() bool { return true }

// 编译期护栏（X3-05）：确保应用层自建跨包错误标记包装器始终满足抢卡引擎 errors.As 契约。
var (
	_ interface{ ProxyFailed() bool } = unconfirmedProxyPeerError{}
	_ interface{ Unwrap() []error }   = unconfirmedProxyPeerError{}
	_ interface{ NoFailover() bool }  = proxyRouteNoFailoverError{}
	_ interface{ Unwrap() error }     = proxyRouteNoFailoverError{}
	_ interface{ NoFailover() bool }  = proxyIdleNoFailoverError{}
	_ interface{ Unwrap() error }     = proxyIdleNoFailoverError{}
)

// classifyCLIProxyRouteFailure 对官方命令行代理路由失败（ErrCLIProxyFailed 或代理侧区域受限）执行停止换档精细分流（REV1-03）。
func classifyCLIProxyRouteFailure(req racer.AllocateRequest, stopRetry bool, err error) error {
	if errors.Is(err, colab.ErrCLIProxyIdle) {
		if !stopRetry {
			return err
		}
		if req.OnReviewClaim != nil && !isStopRetryOnly(err) && isUnconfirmedPeerErr(err) {
			req.WebRound.Incomplete(req.AccountID)
			return unconfirmedProxyPeerError{cause: err}
		}
		return proxyIdleNoFailoverError{cause: err}
	}
	if !stopRetry {
		return &racer.ProxyRouteError{Message: err.Error()}
	}
	if req.OnReviewClaim != nil && !isStopRetryOnly(err) && isUnconfirmedPeerErr(err) {
		req.WebRound.Incomplete(req.AccountID)
		return unconfirmedProxyPeerError{cause: err}
	}
	return proxyRouteNoFailoverError{route: &racer.ProxyRouteError{Message: err.Error()}}
}

func allocateCLIForIdentity(ctx context.Context, cli *colab.CLIProfile, req racer.AllocateRequest, registeredEmail string) (*racer.AllocateResult, error) {
	ctx = colab.WithCLIAllocationShutdown(ctx, req.Shutdown)
	var dialFn colab.DialContextFunc
	if req.DialContext != nil && !req.IsDirect {
		dialFn = colab.DialContextFunc(req.DialContext)
	}
	accels := racer.AcceleratorPriority(req.GPUPriority)
	if req.ZeroCUT4 {
		if !req.IsDirect || req.DialContext != nil || len(req.GPUPriority) != 1 || (req.GPUPriority[0] != "T4" && req.GPUPriority[0] != "T4-16GB") {
			return nil, errors.New("0 CU 档位只支持直连申请标准 T4")
		}
	}
	var lastCapacityErr error
	for i, accel := range accels {
		if err := ctx.Err(); err != nil {
			skipCardAttempts(req, accels, i, "当前出口已取消，尚未开始此档申请")
			return nil, err
		}
		attempt := beginCardAttempt(req, accels, i)
		attempt.receipt.RouteLatencyMs = req.RouteLatencyMs
		name := "nexus-" + uuid.NewString()
		claim := attempt.trackClaim(req, racer.ReviewClaim{Kind: "cli", Name: name, Accelerator: accel})
		var session *colab.CLIListedSession
		var err error
		var officialRate float64
		if req.ZeroCUT4 {
			session, officialRate, err = cli.AllocateZeroCUT4(ctx, name, registeredEmail, &attempt.receipt)
		} else if req.ConcurrentCLI || req.IsDirect {
			session, err = cli.AllocateConcurrentWithReceipt(ctx, name, accel, false, dialFn, &attempt.receipt)
		} else {
			session, err = cli.AllocateViaProxyWithReceipt(ctx, name, accel, false, dialFn, &attempt.receipt)
		}
		if req.OnAttempt != nil {
			for _, late := range attempt.receipt.LateReleases {
				req.OnAttempt(racer.AllocationAttempt{LateRelease: &racer.AllocateResult{
					AccountID: req.AccountID, Mode: string(core.ModeLive), ColabEndpoint: late.Endpoint,
					CLISessionName: late.Name, ManagedCLI: late.Name != "", AllocatedRegion: req.RegionLabel,
				}})
			}
		}
		stopRetry := false
		if err != nil {
			if resolveErr := claim.resolve(req, attempt.receipt, err); resolveErr != nil {
				attempt.failed(resolveErr, false)
				return nil, resolveErr
			}
			canFallbackTier := !req.ZeroCUT4 && (errors.Is(err, colab.ErrNoCapacity) || errors.Is(err, colab.ErrAcceleratorRejected))
			stopRetry = attempt.receipt.StopRetry || isStopRetryOnly(err)
			attempt.failed(err, !stopRetry && canFallbackTier)
			if stopRetry && canFallbackTier {
				// 仅在批组显式携带同批待核对同伴信号且非纯停止换档时，向不限轮上层传递待核对错误；
				// 正常胜卡、降级卡、限流、配额、鉴权或代理核清引起的 StopRetry 只终止本路换档，原样返回业务错误。
				if req.OnReviewClaim != nil && !isStopRetryOnly(err) && isUnconfirmedPeerErr(err) {
					req.WebRound.Incomplete(req.AccountID)
					return nil, fmt.Errorf("%w：同批存在待核对回执，暂停该账号追加申请", colab.ErrRuntimeCleanupUnconfirmed)
				}
				return nil, err
			}
		}
		if !req.ZeroCUT4 && (errors.Is(err, colab.ErrNoCapacity) || errors.Is(err, colab.ErrAcceleratorRejected)) {
			if errors.Is(err, colab.ErrCLITimeoutNoAllocation) {
				lastCapacityErr = err
			} else if !errors.Is(lastCapacityErr, colab.ErrCLITimeoutNoAllocation) {
				lastCapacityErr = err
			}
			continue
		}
		if errors.Is(err, colab.ErrCLIProxyFailed) || (dialFn != nil && errors.Is(err, colab.ErrGeoRestricted)) {
			return nil, classifyCLIProxyRouteFailure(req, stopRetry, err)
		}
		if errors.Is(err, colab.ErrRateLimit) || errors.Is(err, colab.ErrTooManyAssignments) {
			code := http.StatusTooManyRequests
			if errors.Is(err, colab.ErrTooManyAssignments) {
				code = http.StatusPreconditionFailed
			}
			return nil, &racer.RateLimitError{StatusCode: code, CooldownSeconds: 90, Message: err.Error()}
		}
		if err != nil {
			return nil, err
		}
		if err := claim.confirm(req, session.Endpoint); err != nil {
			attempt.failed(err, false)
			return nil, err
		}
		attempt.allocated(session.Accelerator, "官方 CLI 会话")
		spec := (colab.ListedAssignment{Accelerator: session.Accelerator}).PublicHardwareSpec()
		spec = allocationHardwareSpec(spec)
		if req.ZeroCUT4 {
			spec.CUPerHour = officialRate
		}
		return &racer.AllocateResult{
			CleanupWarning: attempt.receipt.CleanupWarning, ManagedCLI: true, RuntimeID: "node-race-" + uuid.NewString()[:10], AccountID: req.AccountID,
			GPUType: spec.Label, VRAMTotalGB: spec.VRAMGB, VerifiedVRAMGB: spec.VRAMGB,
			DiskTotalGB: spec.DiskGB, CUPerHour: spec.CUPerHour, Mode: string(core.ModeLive),
			CLISessionName: session.Name, ColabEndpoint: session.Endpoint, AllocatedRegion: req.RegionLabel,
		}, nil
	}
	if lastCapacityErr == nil {
		return nil, colab.ErrNoCapacity
	}
	return nil, lastCapacityErr
}

// A single omitted session must never take a working GPU out of the pool.
func findCLIRuntime(ctx context.Context, cli *colab.CLIProfile, endpoint string) (*colab.CLIListedSession, error) {
	list, err := cli.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Endpoint == endpoint {
			return &list[i], nil
		}
	}
	usage, err := cli.Usage(ctx)
	if err != nil {
		return nil, err
	}
	recheck, err := cli.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	for i := range recheck {
		if recheck[i].Endpoint == endpoint {
			return &recheck[i], nil
		}
	}
	first, err := colab.LegacyInventoryEndpoints(usage, colab.CLIAssignments(list))
	if err != nil {
		return nil, err
	}
	second, err := colab.LegacyInventoryEndpoints(usage, colab.CLIAssignments(recheck))
	if err != nil {
		return nil, err
	}
	if !maps.Equal(first, second) {
		return nil, errors.New("官方 CLI 返回的两次实例清单不同，请稍后复核")
	}
	return nil, nil
}

// isCLIIdentityMismatchErr 判断官方命令行调用是否因受管目录外部切号而身份失配（REV1-08）：
// 优先匹配 colab.ErrCLIIdentityMismatch 哨兵错误，同时兼容旧版固定中文切号报错文案，
// 确保捕获身份失配后立即驱逐 60 秒身份核验缓存。
func isCLIIdentityMismatchErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, colab.ErrCLIIdentityMismatch) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "与登记邮箱不同") || strings.Contains(msg, "CLI 环境已切换账号")
}

func (b *colabRuntimeBridge) releaseAdoptedCLI(ctx context.Context, cli *colab.CLIProfile, req pool.ReleaseRuntimeRequest) (bool, error) {
	// 只允许释放显卡池中同一账号实际纳管的端点，不接受外部传入的任意实例。
	var email string
	err := b.store.Reader().QueryRowContext(ctx, `SELECT a.email FROM pool_nodes n
		JOIN accounts a ON a.id=n.account_id
		WHERE n.id=? AND n.account_id=? AND n.mode='live' AND n.source_type='colab'
		AND n.colab_endpoint=? AND COALESCE(n.cli_session_name,'')=''`,
		req.NodeID, req.AccountID, req.ColabEndpoint).Scan(&email)
	if err != nil {
		return false, fmt.Errorf("%w: 无法核对显卡所属账号与端点，请先同步账号", pool.ErrStopNotVerified)
	}
	if err := cli.StopAdopted(ctx, req.ColabEndpoint, email); err != nil {
		if isCLIIdentityMismatchErr(err) {
			b.EvictAccountCLICache(req.AccountID)
		}
		return false, fmt.Errorf("%w: %w", pool.ErrStopNotVerified, err)
	}
	return true, nil
}

// verifiedCLIEndpointStopper 对接 colab.CLIProfile 的单锁合并停卡方法（O-04 跨组契约），
// 在单次账号文件锁内仅执行 1 次 whoami 与 1 次停前 sessions，避免背靠背重复拉起解释器与重入间隙。
type verifiedCLIEndpointStopper interface {
	StopEndpointVerified(ctx context.Context, endpoint, expectedSessionName, registeredEmail string) error
}

var _ verifiedCLIEndpointStopper = (*colab.CLIProfile)(nil)

// releaseCLIVerifiedSingleLock 通过单锁合并停卡接口执行停卡，保持身份失配与不匹配会话的错误契约一致。
func releaseCLIVerifiedSingleLock(ctx context.Context, stopper verifiedCLIEndpointStopper, registeredEmail string, req pool.ReleaseRuntimeRequest) (bool, error) {
	if err := stopper.StopEndpointVerified(ctx, req.ColabEndpoint, req.CLISessionName, registeredEmail); err != nil {
		if !errors.Is(err, pool.ErrStopNotVerified) && strings.Contains(err.Error(), "本账号的 CLI 环境没有该实例的匹配会话") {
			return false, fmt.Errorf("%w: %w", pool.ErrStopNotVerified, err)
		}
		return false, err
	}
	return req.EnforceDoubleCheck, nil
}

// releaseCLIVerified 在单次账号锁内先核对登记邮箱一致再查找会话与执行停卡，避免外部切号误报已停机。
func releaseCLIVerified(ctx context.Context, cli *colab.CLIProfile, registeredEmail string, req pool.ReleaseRuntimeRequest) (bool, error) {
	if cli == nil {
		return false, fmt.Errorf("%w: 缺少官方 CLI 环境句柄", pool.ErrStopNotVerified)
	}
	return releaseCLIVerifiedSingleLock(ctx, cli, registeredEmail, req)
}

func releaseCLI(ctx context.Context, cli *colab.CLIProfile, req pool.ReleaseRuntimeRequest) (bool, error) {
	session, err := findCLIRuntime(ctx, cli, req.ColabEndpoint)
	if err != nil {
		return false, err
	}
	if session == nil {
		return req.EnforceDoubleCheck, nil
	}
	if session.Name == "" || (req.CLISessionName != "" && req.CLISessionName != session.Name) {
		return false, fmt.Errorf("%w: 本账号的 CLI 环境没有该实例的匹配会话", pool.ErrStopNotVerified)
	}
	if err := cli.Stop(ctx, session.Name, session.Endpoint); err != nil {
		return false, err
	}
	return req.EnforceDoubleCheck, nil
}

func scanCLI(ctx context.Context, cli *colab.CLIProfile) ([]pool.RemoteAssignment, error) {
	sessions, err := cli.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	return remoteAssignmentsFromSessions(ctx, cli, sessions)
}

func remoteAssignmentsFromSessions(ctx context.Context, cli *colab.CLIProfile, sessions []colab.CLIListedSession) ([]pool.RemoteAssignment, error) {
	out := make([]pool.RemoteAssignment, 0, len(sessions))
	for _, session := range sessions {
		spec := (colab.ListedAssignment{Accelerator: session.Accelerator}).PublicHardwareSpec()
		// 与旧网页清单一致：CPU（NONE/CPU/空）会话统一标为 CPU、零显存零费率，扫描只计入已知端点不纳管。
		if colab.IsCPUAccelerator(session.Accelerator) {
			spec = colab.GPUSpec{Label: "CPU"}
		}
		createdAt := ""
		if t, ok := cli.SessionCreatedAt(ctx, session.Name, session.Endpoint); ok {
			createdAt = t.Format("2006-01-02T15:04:05Z")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out = append(out, pool.RemoteAssignment{
			ColabEndpoint:  session.Endpoint,
			CLISessionName: session.Name,
			GPUType:        spec.Label,
			VRAMTotalGB:    spec.VRAMGB,
			CUPerHour:      spec.CUPerHour,
			CreatedAt:      createdAt,
		})
	}
	return out, nil
}

// 官方 CLI 只能按会话名打开隧道。复核认领的无名迟到实例没有会话名，不能据此开隧道或实测显存。
func canOpenColabTunnel(opts colab.TunnelConnectOptions) bool {
	return (opts.CLIProfile != nil && strings.TrimSpace(opts.CLISessionName) != "") || (opts.ProxyURL != "" && opts.ProxyToken != "")
}
