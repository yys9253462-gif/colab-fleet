package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

var _ accounts.AsyncQuotaBootstrapper = (*colabRuntimeBridge)(nil)

const (
	asyncQuotaBgBootstrapTimeout = 35 * time.Second
	cliPublicRuntimesSidecarName = ".nexus-public-runtimes.json"
	cliPublicRuntimesMaxEntries  = 64
	cliPublicRuntimesMaxBytes    = 64 * 1024
)

// BootstrapCLIQuotaProject 实现 accounts.AsyncQuotaBootstrapper：
// 为官方命令行账号复用原生访问令牌自动或手动引导、启用并验证谷歌云配额项目，零 Python 子进程开销。
func (b *colabRuntimeBridge) BootstrapCLIQuotaProject(ctx context.Context, accountID, preferredProjectID string) (*accounts.AsyncQuotaBootstrapResult, error) {
	if b == nil || b.accounts == nil || strings.TrimSpace(accountID) == "" {
		return &accounts.AsyncQuotaBootstrapResult{
			Status:  accounts.AsyncQuotaStatusDisabled,
			Message: "未初始化账号服务，暂不支持异步配额项目引导",
		}, nil
	}
	profile, err := b.loadCLIProfileRaw(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if profile == nil {
		return &accounts.AsyncQuotaBootstrapResult{
			Status:  accounts.AsyncQuotaStatusDisabled,
			Message: "非官方命令行账号，无需配置异步抢卡配额项目",
		}, nil
	}
	var res *colab.QuotaProjectBootstrapResult
	if b.quotaBootstrapFn != nil {
		res, err = b.quotaBootstrapFn(ctx, profile, preferredProjectID)
	} else {
		res, err = profile.BootstrapQuotaProject(ctx, nil, preferredProjectID)
	}
	if err != nil {
		if res != nil && strings.TrimSpace(res.ProjectID) != "" {
			return &accounts.AsyncQuotaBootstrapResult{
				ProjectID: res.ProjectID,
				Source:    res.Source,
				Status:    res.Status,
				Message:   res.Message,
			}, err
		}
		return nil, err
	}
	if res == nil {
		return &accounts.AsyncQuotaBootstrapResult{
			Status:  accounts.AsyncQuotaStatusUnavailable,
			Message: "配额项目引导未返回有效结果，将自动回退同步通道",
		}, nil
	}
	if res.Status == colab.QuotaStatusReady && res.ProjectID != "" {
		b.updateCachedCLIQuotaProject(accountID, res.ProjectID)
	}
	return &accounts.AsyncQuotaBootstrapResult{
		ProjectID: res.ProjectID,
		Source:    res.Source,
		Status:    res.Status,
		Message:   res.Message,
	}, nil
}

func (b *colabRuntimeBridge) updateCachedCLIQuotaProject(accountID, projectID string) {
	cleanID := strings.TrimSpace(accountID)
	if b == nil || cleanID == "" {
		return
	}
	b.cliVerifyMu.Lock()
	if cached, ok := b.cliVerifyCache[cleanID]; ok {
		cached.quotaProject = strings.TrimSpace(projectID)
		// 并发调用方经 cloneCLIProfileForCaller 均获取独立副本，不与 cached.profile 共享指针；
		// 此处在锁内同步刷新 cached.profile 以兼容历史白盒检查。
		if cached.profile != nil {
			cached.profile.SetQuotaProject(cached.quotaProject)
		}
		b.cliVerifyCache[cleanID] = cached
	}
	b.cliVerifyMu.Unlock()
}

func (b *colabRuntimeBridge) clearCachedCLIQuotaProject(accountID, staleProjectID string) {
	cleanID := strings.TrimSpace(accountID)
	cleanStale := strings.TrimSpace(staleProjectID)
	if b == nil || cleanID == "" || cleanStale == "" {
		return
	}
	b.cliVerifyMu.Lock()
	if cached, ok := b.cliVerifyCache[cleanID]; ok {
		if cached.quotaProject == cleanStale {
			cached.quotaProject = ""
			b.cliVerifyCache[cleanID] = cached
		}
		if cached.profile != nil && cached.profile.QuotaProject() == cleanStale {
			cached.profile.SetQuotaProject("")
		}
	}
	b.cliVerifyMu.Unlock()
}

// triggerAsyncQuotaBootstrapBackground 在后台异步触发单账号首次配额项目引导（脱离单轮抢卡上下文），
// 同账号去重并发只跑 1 条受控协程，退出删键严格比对条目身份防误删新句柄，绑定服务停机取消与等待组回收。
func (b *colabRuntimeBridge) triggerAsyncQuotaBootstrapBackground(accountID string) {
	cleanID := strings.TrimSpace(accountID)
	if b == nil || b.accounts == nil || cleanID == "" {
		return
	}
	b.cliVerifyMu.Lock()
	if b.cliVerifyClosed {
		b.cliVerifyMu.Unlock()
		return
	}
	if b.asyncQuotaInflight == nil {
		b.asyncQuotaInflight = make(map[string]*asyncQuotaFlight)
	}
	if _, running := b.asyncQuotaInflight[cleanID]; running {
		b.cliVerifyMu.Unlock()
		return
	}
	bootCtx, cancel := context.WithTimeout(context.Background(), asyncQuotaBgBootstrapTimeout)
	flight := &asyncQuotaFlight{cancel: cancel}
	b.asyncQuotaInflight[cleanID] = flight
	runFn := b.asyncQuotaRunFn
	b.cliVerifyWG.Go(func() {
		defer func() {
			cancel()
			b.cliVerifyMu.Lock()
			if b.asyncQuotaInflight[cleanID] == flight {
				delete(b.asyncQuotaInflight, cleanID)
			}
			b.cliVerifyMu.Unlock()
		}()
		if runFn != nil {
			runFn(bootCtx, cleanID)
		} else {
			_, _ = b.accounts.EnsureAccountAsyncQuota(bootCtx, cleanID, false)
		}
		if bootCtx.Err() == nil {
			if proj, _, st := b.accounts.ResolveAccountQuotaProject(bootCtx, cleanID); proj != "" && st == accounts.AsyncQuotaStatusReady {
				b.updateCachedCLIQuotaProject(cleanID, proj)
			}
		}
	})
	b.cliVerifyMu.Unlock()
}

// attachCLIQuotaProject 为已构造的原生 CLIProfile 注入最新谷歌云配额项目编号及运行时失效回调；
// 若调用方上下文已取消或数据库暂不可读，严禁覆写清空已有有效配额项目；
// 首次未引导（projectID 与 status 均为空）且允许懒引导时，以非阻塞后台任务触发自动引导。
func (b *colabRuntimeBridge) attachCLIQuotaProject(ctx context.Context, accountID string, profile *colab.CLIProfile, allowLazyBootstrap bool) {
	if b == nil || b.accounts == nil || profile == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	cleanID := strings.TrimSpace(accountID)
	profile.SetOnQuotaProjectStale(func(projectID, reason string) {
		staleCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		b.accounts.MarkAccountQuotaProjectStaleForProject(staleCtx, cleanID, projectID, reason)
		b.clearCachedCLIQuotaProject(cleanID, projectID)
	})
	if ctx != nil && ctx.Err() != nil {
		return
	}
	projectID, _, status := b.accounts.ResolveAccountQuotaProject(ctx, cleanID)
	if ctx != nil && ctx.Err() != nil {
		return
	}
	// ResolveAccountQuotaProject 在读库异常时会回退返回三空串；若实例已有有效配额项目，需确认数据库确实可读才允许清空。
	if projectID == "" && status == "" && profile.QuotaProject() != "" && b.store != nil {
		var exists int
		if qErr := b.store.Reader().QueryRowContext(ctx, "SELECT 1 FROM accounts WHERE id=?", cleanID).Scan(&exists); qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return
		}
	}
	profile.SetQuotaProject(projectID)
	if projectID == "" && status == "" && allowLazyBootstrap && (ctx == nil || ctx.Err() == nil) && !colab.CLIAsyncAllocDisabled() {
		b.triggerAsyncQuotaBootstrapBackground(cleanID)
	}
}

func publicRuntimeCacheKey(accountID, endpoint string) string {
	return strings.TrimSpace(accountID) + "\x00" + strings.TrimSpace(endpoint)
}

func (b *colabRuntimeBridge) lookupNativeCLIDirDetached(ctx context.Context, accountID string) string {
	if b == nil || b.accounts == nil || strings.TrimSpace(accountID) == "" {
		return ""
	}
	base := ctx
	if base == nil {
		base = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 2*time.Second)
	defer cancel()
	if d, err := b.accounts.NativeCLIProfile(lookupCtx, accountID); err == nil {
		return strings.TrimSpace(d)
	}
	return ""
}

// withPublicRuntimeSidecarLock 串行化旁路映射文件读写，优先委托 colab 目录级跨进程文件锁以消除跨包竞态。
func (b *colabRuntimeBridge) withPublicRuntimeSidecarLock(dir string, fn func()) {
	cleanDir := strings.TrimSpace(dir)
	if cleanDir != "" {
		ran := false
		if err := colab.WithPublicRuntimeSidecarLock(cleanDir, func() error {
			b.publicRuntimeMu.Lock()
			defer b.publicRuntimeMu.Unlock()
			ran = true
			fn()
			return nil
		}); err == nil && ran {
			return
		}
	}
	b.publicRuntimeMu.Lock()
	defer b.publicRuntimeMu.Unlock()
	fn()
}

func (b *colabRuntimeBridge) rememberPublicRuntimeID(ctx context.Context, accountID, endpoint, publicRuntimeID string) error {
	acc, ep, rtID := strings.TrimSpace(accountID), strings.TrimSpace(endpoint), strings.TrimSpace(publicRuntimeID)
	if b == nil || acc == "" || ep == "" || rtID == "" {
		return errors.New("invalid public runtime identity")
	}
	// Do not report a successful allocation until its identity is durable.
	// The CLI sidecar is retained for native alias cleanup and compatibility,
	// but cannot be the sole source of truth.
	if err := b.persistPublicRuntimeIdentity(ctx, acc, ep, rtID); err != nil {
		return fmt.Errorf("%w: cannot persist public runtime %s: %w", colab.ErrRuntimeCleanupUnconfirmed, rtID, err)
	}
	dir := b.lookupNativeCLIDirDetached(ctx, acc)
	b.withPublicRuntimeSidecarLock(dir, func() {
		if b.publicRuntimeIDs == nil {
			b.publicRuntimeIDs = make(map[string]string)
		}
		b.publicRuntimeIDs[publicRuntimeCacheKey(acc, ep)] = rtID
		if dir != "" {
			b.updatePublicRuntimeSidecarLocked(dir, ep, rtID, false)
		}
	})
	return nil
}

// Convenience for non-destructive display/telemetry callers. Release and
// identity-sensitive review use lookupPublicRuntimeIDChecked instead.
func (b *colabRuntimeBridge) lookupPublicRuntimeID(ctx context.Context, accountID, endpoint string) string {
	id, _ := b.lookupPublicRuntimeIDChecked(ctx, accountID, endpoint)
	return id
}

func (b *colabRuntimeBridge) forgetPublicRuntimeID(ctx context.Context, accountID, endpoint string) error {
	rtID, err := b.lookupPublicRuntimeIDChecked(ctx, accountID, endpoint)
	if err != nil {
		return err
	}
	return b.forgetPublicRuntimeIDIfMatch(ctx, accountID, endpoint, rtID)
}

func (b *colabRuntimeBridge) forgetPublicRuntimeIDIfMatch(ctx context.Context, accountID, endpoint, expectedID string) error {
	acc, ep := strings.TrimSpace(accountID), strings.TrimSpace(endpoint)
	if b == nil || acc == "" || ep == "" || expectedID == "" {
		return nil
	}
	if err := b.retirePublicRuntimeIdentity(ctx, acc, ep, expectedID); err != nil {
		return err
	}
	dir := b.lookupNativeCLIDirDetached(ctx, acc)
	b.withPublicRuntimeSidecarLock(dir, func() {
		key := publicRuntimeCacheKey(acc, ep)
		if b.publicRuntimeIDs[key] == expectedID {
			delete(b.publicRuntimeIDs, key)
		}
		if dir != "" && b.readPublicRuntimeSidecarLocked(dir, ep) == expectedID {
			b.updatePublicRuntimeSidecarLocked(dir, ep, "", true)
		}
	})
	return nil
}

func (b *colabRuntimeBridge) readPublicRuntimeSidecar(dir, endpoint string) string {
	b.publicRuntimeMu.Lock()
	defer b.publicRuntimeMu.Unlock()
	return b.readPublicRuntimeSidecarLocked(dir, endpoint)
}

func readPublicRuntimeSidecarMapLocked(sidecar string) (map[string]string, bool) {
	info, err := os.Lstat(sidecar)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]string), true
		}
		return nil, false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false
	}
	if info.Size() > cliPublicRuntimesMaxBytes {
		return nil, false
	}
	f, err := os.Open(sidecar)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || fInfo.Size() > cliPublicRuntimesMaxBytes {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, cliPublicRuntimesMaxBytes+1))
	if err != nil || len(raw) > cliPublicRuntimesMaxBytes {
		return nil, false
	}
	if len(raw) == 0 {
		return make(map[string]string), true
	}
	var doc map[string]string
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return nil, false
	}
	return doc, true
}

func (b *colabRuntimeBridge) readPublicRuntimeSidecarLocked(dir, endpoint string) string {
	doc, ok := readPublicRuntimeSidecarMapLocked(filepath.Join(dir, cliPublicRuntimesSidecarName))
	if !ok {
		return ""
	}
	return strings.TrimSpace(doc[endpoint])
}

func (b *colabRuntimeBridge) updatePublicRuntimeSidecar(dir, endpoint, runtimeID string, remove bool) {
	b.publicRuntimeMu.Lock()
	defer b.publicRuntimeMu.Unlock()
	b.updatePublicRuntimeSidecarLocked(dir, endpoint, runtimeID, remove)
}

func (b *colabRuntimeBridge) updatePublicRuntimeSidecarLocked(dir, endpoint, runtimeID string, remove bool) {
	sidecar := filepath.Join(dir, cliPublicRuntimesSidecarName)
	// 先校验目标路径不是符号链接或非普通文件，防止写入覆盖外部任意文件。
	if info, err := os.Lstat(sidecar); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}
	doc, ok := readPublicRuntimeSidecarMapLocked(sidecar)
	if !ok {
		// 既有普通文件若为损坏或超大脏文件，移除场景直接退出，写入场景以干净映射重建。
		if remove {
			return
		}
		doc = make(map[string]string)
	}
	if remove {
		if _, exists := doc[endpoint]; !exists {
			return
		}
		delete(doc, endpoint)
		if b.publicRuntimeOrder != nil {
			b.publicRuntimeOrder[dir] = slices.DeleteFunc(b.publicRuntimeOrder[dir], func(k string) bool { return k == endpoint })
		}
	} else {
		if b.publicRuntimeOrder == nil {
			b.publicRuntimeOrder = make(map[string][]string)
		}
		order := slices.DeleteFunc(b.publicRuntimeOrder[dir], func(k string) bool {
			if k == endpoint {
				return true
			}
			_, ok := doc[k]
			return !ok
		})
		for len(doc) >= cliPublicRuntimesMaxEntries {
			if _, exists := doc[endpoint]; exists {
				break
			}
			victim := ""
			for len(order) > 0 {
				cand := order[0]
				order = order[1:]
				if cand != endpoint {
					if _, exists := doc[cand]; exists {
						victim = cand
						break
					}
				}
			}
			if victim == "" {
				// 进程重启后无内存序时按字典序确定性淘汰最先键，绝不随机误删刚写入项。
				keys := make([]string, 0, len(doc))
				for k := range doc {
					if k != endpoint {
						keys = append(keys, k)
					}
				}
				if len(keys) == 0 {
					break
				}
				sort.Strings(keys)
				victim = keys[0]
			}
			delete(doc, victim)
		}
		doc[endpoint] = runtimeID
		b.publicRuntimeOrder[dir] = append(order, endpoint)
	}
	encoded, err := json.Marshal(doc)
	if err != nil || len(encoded) > cliPublicRuntimesMaxBytes {
		return
	}
	tmp := sidecar + ".tmp-" + uuid.NewString()[:8]
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	if _, wErr := f.Write(encoded); wErr != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return
	}
	if sErr := f.Sync(); sErr != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return
	}
	if cErr := f.Close(); cErr != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, sidecar); err != nil {
		_ = os.Remove(tmp)
	}
}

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
	if bootFlight := b.asyncQuotaInflight[id]; bootFlight != nil {
		if bootFlight.cancel != nil {
			bootFlight.cancel()
		}
		delete(b.asyncQuotaInflight, id)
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

// cloneCLIProfileForCaller 为调用方构造独立 *colab.CLIProfile 副本，彻底消除缓存命中或单飞共享时的并发字段覆写。
func (b *colabRuntimeBridge) cloneCLIProfileForCaller(ctx context.Context, accountID string, fallback *colab.CLIProfile, dir, email, quotaProject string) (*colab.CLIProfile, error) {
	if strings.TrimSpace(dir) == "" {
		// 兼容白盒测试直接手工注入轻量缓存项（dir == ""）。
		return fallback, nil
	}
	clone, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), dir)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(email) != "" {
		clone.SetVerifiedIdentity(email)
	}
	if strings.TrimSpace(quotaProject) != "" {
		clone.SetQuotaProject(quotaProject)
	}
	proxyURL, pErr := b.resolveDefaultProxyForAccount(ctx, accountID)
	if pErr != nil {
		if ctx == nil || ctx.Err() == nil {
			b.EvictAccountCLICache(accountID)
		}
		return nil, pErr
	}
	if e := clone.SetDefaultProxy(proxyURL); e != nil {
		b.EvictAccountCLICache(accountID)
		return nil, e
	}
	b.attachCLIQuotaProject(ctx, accountID, clone, false)
	return clone, nil
}

func (b *colabRuntimeBridge) accountCLI(ctx context.Context, accountID string) (*colab.CLIProfile, error) {
	if b.accounts == nil || accountID == "" {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 先查 60 秒短期核验缓存（目录与代理未变时免重复拉起外部 colab whoami 抢锁，但每次均返回独立副本）。
	now := time.Now()
	b.cliVerifyMu.Lock()
	if b.cliVerifyClosed {
		b.cliVerifyMu.Unlock()
		return nil, context.Canceled
	}
	if cached, ok := b.cliVerifyCache[accountID]; ok && now.Before(cached.expiresAt) {
		b.cliVerifyMu.Unlock()
		if cached.profile == nil && cached.dir == "" {
			return nil, nil
		}
		return b.cloneCLIProfileForCaller(ctx, accountID, cached.profile, cached.dir, cached.email, cached.quotaProject)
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
		if flight.err != nil || (flight.profile == nil && flight.dir == "") {
			return flight.profile, flight.err
		}
		return b.cloneCLIProfileForCaller(ctx, accountID, flight.profile, flight.dir, flight.email, flight.quotaProject)
	}
}

func (b *colabRuntimeBridge) verifyAccountCLI(ctx context.Context, id string, flight *cliVerifyFlight) {
	profile, dir, email, proxy, err := b.resolveVerifiedAccountCLI(ctx, id)
	quotaProject := ""
	if profile != nil {
		quotaProject = profile.QuotaProject()
	}
	b.cliVerifyMu.Lock()
	defer b.cliVerifyMu.Unlock()
	defer close(flight.done)
	if b.cliVerifyInflight[id] != flight || b.cliVerifyClosed {
		flight.err = context.Canceled
		return
	}
	delete(b.cliVerifyInflight, id)
	flight.profile, flight.dir, flight.email, flight.quotaProject, flight.err = profile, dir, email, quotaProject, err
	if err != nil {
		delete(b.cliVerifyCache, id)
		return
	}
	if b.cliVerifyCache == nil {
		b.cliVerifyCache = make(map[string]cliVerifyCacheEntry)
	}
	b.cliVerifyCache[id] = cliVerifyCacheEntry{
		profile:      profile,
		dir:          dir,
		email:        email,
		proxyURL:     proxy,
		quotaProject: quotaProject,
		expiresAt:    time.Now().Add(cliVerifyCacheTTL),
	}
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
	for _, f := range b.asyncQuotaInflight {
		if f != nil && f.cancel != nil {
			f.cancel()
		}
	}
	clear(b.asyncQuotaInflight)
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

// loadCLIProfileRaw 加载原生 CLIProfile 并设置账号有效出口代理，但不触发配额项目注入或懒引导，
// 专供配额项目引导器（避免递归）及 0 CU 免费 T4 严格直连同步通道使用。
func (b *colabRuntimeBridge) loadCLIProfileRaw(ctx context.Context, accountID string) (*colab.CLIProfile, error) {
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

// accountCLIUnverifiedFast 供已有存活复用隧道的热路径快速加载原生 CLIProfile，跳过外部 WhoAmI 联网往返，并注入最新配额项目。
func (b *colabRuntimeBridge) accountCLIUnverifiedFast(ctx context.Context, accountID string) (*colab.CLIProfile, error) {
	profile, err := b.loadCLIProfileRaw(ctx, accountID)
	if err != nil || profile == nil {
		return profile, err
	}
	b.attachCLIQuotaProject(ctx, accountID, profile, false)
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
	b.attachCLIQuotaProject(ctx, accountID, profile, false)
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

type cliAllocateHooks struct {
	onPublicRuntime func(endpoint, publicRuntimeID string) error
	onPublicIntent  func(runtimeID string, pending bool) error
}

func (b *colabRuntimeBridge) publicAllocationHooks(ctx context.Context, accountID string) cliAllocateHooks {
	return cliAllocateHooks{
		onPublicRuntime: func(endpoint, runtimeID string) error {
			return b.rememberPublicRuntimeID(ctx, accountID, endpoint, runtimeID)
		},
		onPublicIntent: func(runtimeID string, pending bool) error {
			return b.setPublicCreateIntent(ctx, accountID, runtimeID, pending)
		},
	}
}

func (b *colabRuntimeBridge) allocateCLIWithBridge(ctx context.Context, cli *colab.CLIProfile, req racer.AllocateRequest, registeredEmail string) (*racer.AllocateResult, error) {
	hooks := b.publicAllocationHooks(ctx, req.AccountID)
	return allocateCLIForIdentityWithHooks(ctx, cli, req, registeredEmail, hooks)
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
	if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		if req.OnReviewClaim != nil {
			req.WebRound.Incomplete(req.AccountID)
		}
		return err
	}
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
	return allocateCLIForIdentityWithHooks(ctx, cli, req, registeredEmail, cliAllocateHooks{})
}

func allocateCLIForIdentityWithHooks(ctx context.Context, cli *colab.CLIProfile, req racer.AllocateRequest, registeredEmail string, hooks cliAllocateHooks) (*racer.AllocateResult, error) {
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
		startDetail := "同步通道开始申请"
		if !req.ZeroCUT4 && cli != nil && cli.QuotaProject() != "" && !colab.CLIAsyncAllocDisabled() {
			if req.ConcurrentCLI {
				startDetail = "多区域双轨开始申请（通道以实际回执为准）"
			} else if cli.CanAttemptAsyncNow() {
				startDetail = "异步通道开始申请"
			} else {
				startDetail = "同步通道开始申请（异步配额节流窗内）"
			}
		}
		attempt := beginCardAttemptWithChannel(req, accels, i, startDetail)
		attempt.receipt.RouteLatencyMs = req.RouteLatencyMs
		name := "nexus-" + uuid.NewString()
		claim := attempt.trackClaim(req, racer.ReviewClaim{Kind: "cli", Name: name, Accelerator: accel})
		attempt.receipt.PublicCreateIntent = hooks.onPublicIntent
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
				stopRetry = attempt.receipt.StopRetry || isStopRetryOnly(err) || isStopRetryOnly(resolveErr)
				// 代理断流且连续核清无新增（ErrCLIProxyIdle）时，必须经 classifyCLIProxyRouteFailure 保留
				// NoFailover / unconfirmedProxyPeer 守卫语义，避免不限轮场景守卫分支沦为死代码。
				if errors.Is(resolveErr, colab.ErrCLIProxyIdle) && !errors.Is(resolveErr, colab.ErrRuntimeCleanupUnconfirmed) {
					classified := classifyCLIProxyRouteFailure(req, stopRetry, resolveErr)
					attempt.failed(classified, false)
					return nil, classified
				}
				attempt.failed(resolveErr, false)
				return nil, resolveErr
			}
			isUnconfirmed := errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed)
			canFallbackTier := !req.ZeroCUT4 && !isUnconfirmed && (errors.Is(err, colab.ErrNoCapacity) || errors.Is(err, colab.ErrAcceleratorRejected))
			stopRetry = attempt.receipt.StopRetry || isStopRetryOnly(err)
			attempt.failed(err, !stopRetry && canFallbackTier)
			if isUnconfirmed {
				// 待核对哨兵错误优先级最高：绝不允许被下方的代理路由/限流/换档分类吞掉，确保上层隔离账号防双扣。
				if req.OnReviewClaim != nil {
					req.WebRound.Incomplete(req.AccountID)
				}
				return nil, err
			}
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
		pubID := strings.TrimSpace(session.PublicRuntimeID)
		if pubID == "" {
			pubID = strings.TrimSpace(attempt.receipt.PublicRuntimeID)
		}
		if pubID != "" && hooks.onPublicRuntime != nil {
			if err := hooks.onPublicRuntime(session.Endpoint, pubID); err != nil {
				// The pre-POST claim still records the public ID. Never
				// convert this to a successful winner or retry a different card.
				req.WebRound.Incomplete(req.AccountID)
				err = errors.Join(colab.ErrRuntimeCleanupUnconfirmed, err)
				attempt.failed(err, false)
				return nil, err
			}
		}
		if err := claim.confirm(req, session.Endpoint); err != nil {
			attempt.failed(err, false)
			return nil, err
		}
		channelPrefix := formatReceiptChannelPrefix(attempt.receipt, session.AllocChannel)
		if channelPrefix == "" {
			channelPrefix = "同步通道"
		}
		sourceLabel := channelPrefix + " · 官方 CLI 会话"
		attempt.allocated(session.Accelerator, sourceLabel)
		spec := (colab.ListedAssignment{Accelerator: session.Accelerator}).PublicHardwareSpec()
		spec = allocationHardwareSpec(spec)
		if req.ZeroCUT4 {
			spec.CUPerHour = officialRate
		}
		// 严守互斥不变量：官方命令行经异步通道建出的会话仍保持 ManagedCLI=true 且 PublicV1Beta=false。
		return &racer.AllocateResult{
			CleanupWarning: attempt.receipt.CleanupWarning, ManagedCLI: true, PublicV1Beta: false, RuntimeID: "node-race-" + uuid.NewString()[:10], AccountID: req.AccountID,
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
	pubID, identityErr := b.lookupPublicRuntimeIDChecked(ctx, req.AccountID, req.ColabEndpoint)
	if identityErr != nil {
		return false, fmt.Errorf("%w: %w", pool.ErrStopNotVerified, identityErr)
	}
	stopErr := cli.StopAdopted(ctx, req.ColabEndpoint, email)
	if isCLIIdentityMismatchErr(stopErr) {
		b.EvictAccountCLICache(req.AccountID)
		return false, fmt.Errorf("%w: %w", pool.ErrStopNotVerified, stopErr)
	}
	if pubID != "" {
		if cli.QuotaProject() != "" || strings.HasPrefix(strings.TrimSpace(req.ColabEndpoint), "nexus-") {
			var priorErr error
			if stopErr != nil {
				priorErr = fmt.Errorf("%w: %w", pool.ErrStopNotVerified, stopErr)
			}
			return b.deleteAndConfirmPublicRuntime(ctx, cli, req.AccountID, req.ColabEndpoint, pubID, req.EnforceDoubleCheck, priorErr)
		}
		// 存在旁路公开实例映射但账号当前缺少配额项目时，无法发起公开删除与 404 核验：
		// 严禁假装停机成功并抹除 .nexus-public-runtimes.json 追踪映射，必须明确报错留待配额项目恢复后再释卡。
		if stopErr != nil {
			return false, fmt.Errorf("%w: 账号暂缺配额项目，无法确认公开异步实例 %s 已停止（%w）", pool.ErrStopNotVerified, pubID, stopErr)
		}
		return false, fmt.Errorf("%w: 账号暂缺配额项目，无法确认公开异步实例 %s 已停止，已保留追踪映射", pool.ErrStopNotVerified, pubID)
	}
	if stopErr != nil {
		return false, fmt.Errorf("%w: %w", pool.ErrStopNotVerified, stopErr)
	}
	// cli.StopAdopted 已在单次锁内完成邮箱核验、停卡与二次用量离线复核，返回已核验停机状态。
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
