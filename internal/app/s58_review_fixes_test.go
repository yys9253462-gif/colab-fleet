package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS58UnconfirmedCleanupNeverSwallowedByProxyRouteFailure 验证审查项 P0-1（app 侧）：
// 当异步清理未确认叠加代理断流返回同时包含 ErrCLIProxyFailed 与 ErrRuntimeCleanupUnconfirmed 的错误时，
// classifyCLIProxyRouteFailure 与 allocateCLIForIdentityWithHooks 均不得将其替换为普通 ProxyRouteError 而吞掉待核对哨兵错误。
func TestS58UnconfirmedCleanupNeverSwallowedByProxyRouteFailure(t *testing.T) {
	t.Run("classifyCLIProxyRouteFailure保留ErrRuntimeCleanupUnconfirmed并标记回合不完整", func(t *testing.T) {
		combined := errors.Join(colab.ErrCLIProxyFailed, colab.ErrRuntimeCleanupUnconfirmed)
		webRound := &racer.WebRound{}
		req := racer.AllocateRequest{
			AccountID:     "acc-p01-cls",
			WebRound:      webRound,
			OnReviewClaim: func(racer.ReviewClaim) error { return nil },
		}
		got := classifyCLIProxyRouteFailure(req, true, combined)
		if !errors.Is(got, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("P0-1 复现：classifyCLIProxyRouteFailure 吞掉了 ErrRuntimeCleanupUnconfirmed，got=%v", got)
		}
		if !webRound.Blocked("acc-p01-cls") {
			t.Fatalf("P0-1 复现：无限轮收到待核对错误时未同步标记 WebRound.Incomplete")
		}
		gotFinite := classifyCLIProxyRouteFailure(racer.AllocateRequest{AccountID: "acc-p01-fin"}, false, combined)
		if !errors.Is(gotFinite, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("P0-1 复现：有限轮 classifyCLIProxyRouteFailure 吞掉了 ErrRuntimeCleanupUnconfirmed，got=%v", gotFinite)
		}
	})

	t.Run("allocateCLIForIdentityWithHooks代理断流叠加异步清理未确认绝不吞掉待核对哨兵", func(t *testing.T) {
		ctx := t.Context()
		const (
			accID     = "acc-s58-p01-e2e"
			accEmail  = "s58-p01@example.invalid"
			envID     = "cli-58015801580158015801580158015801"
			quotaProj = "colab-nexus-p01proj"
		)

		var postSent atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/tokeninfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"email": accEmail,
					"scope": colab.GoogleColabScope + " https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/cloud-platform",
				})
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0,"eligibleGpus":["G4","T4"]}`))
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
				postSent.Store(true)
				rtID := r.URL.Query().Get("runtimeId")
				// 强制断开连接以迫使后续操作轮询/删除必须重建拨号，从而稳定复现代理后续断流。
				w.Header().Set("Connection", "close")
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "operations/op-" + rtID, "done": false})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		colab.OverrideNativeEndpointsForTest(t, srv.URL)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)

		profile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
		if err != nil {
			t.Fatal(err)
		}
		profile.SetQuotaProject(quotaProj)

		var rawDialer net.Dialer
		flakyProxyDial := func(dctx context.Context, network, addr string) (net.Conn, error) {
			if postSent.Load() {
				return nil, errors.New("模拟区域代理在POST发出后突发断流")
			}
			return rawDialer.DialContext(dctx, network, addr)
		}

		// 有限轮模式（OnReviewClaim==nil）会直接走到代理路由失败判定点（cli_runtime.go:688），
		// 必须先拦截 ErrRuntimeCleanupUnconfirmed 而绝不吞掉替换为 *racer.ProxyRouteError。
		_, finiteErr := allocateCLIForIdentityWithHooks(ctx, profile, racer.AllocateRequest{
			AccountID:    accID,
			AccountAlias: "P01有限轮代理断流号",
			GPUPriority:  []string{"G4-Blackwell-96GB", "T4-16GB"},
			IsDirect:     false,
			DialContext:  flakyProxyDial,
			Mode:         string(core.ModeLive),
		}, accEmail, cliAllocateHooks{})
		if finiteErr == nil {
			t.Fatal("预期有限轮代理断流且清理未确认返回错误，实际为 nil")
		}
		if !errors.Is(finiteErr, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("P0-1 复现：有限轮 allocateCLIForIdentityWithHooks 吞掉了 ErrRuntimeCleanupUnconfirmed，finiteErr=%v", finiteErr)
		}

		// 不限轮模式同样必须保留 ErrRuntimeCleanupUnconfirmed 并同步标记 WebRound.Incomplete。
		// 同账号刚完成有限轮异步断流用例，重置 62 秒单号节流窗以继续验证不限轮异步路径。
		colab.ResetAsyncQuotaLimiterForTest(t)
		postSent.Store(false)
		webRound := &racer.WebRound{}
		_, allocErr := allocateCLIForIdentityWithHooks(ctx, profile, racer.AllocateRequest{
			AccountID:     accID,
			AccountAlias:  "P01代理断流号",
			GPUPriority:   []string{"G4-Blackwell-96GB", "T4-16GB"},
			IsDirect:      false,
			DialContext:   flakyProxyDial,
			Mode:          string(core.ModeLive),
			WebRound:      webRound,
			OnReviewClaim: func(racer.ReviewClaim) error { return nil },
		}, accEmail, cliAllocateHooks{})
		if allocErr == nil {
			t.Fatal("预期代理断流且清理未确认返回错误，实际为 nil")
		}
		if !errors.Is(allocErr, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("P0-1 复现：allocateCLIForIdentityWithHooks 吞掉了 ErrRuntimeCleanupUnconfirmed，allocErr=%v", allocErr)
		}
		if !webRound.Blocked(accID) {
			t.Fatalf("P0-1 复现：返回待核对错误时未同步置 WebRound.Incomplete")
		}
	})
}

// TestS58LazyBootstrapNonBlockingDeduplicatedAndShutdownSafe 验证审查项 P1-3（app 侧）：
// 1. 首次未引导账号并发进入 attachCLIQuotaProject(..., true) 必须零阻塞立即返回（首轮直接发车不卡 6 秒）；
// 2. 同账号并发调用仅触发 1 次后台引导（防并发风暴）；
// 3. 后台引导完成后自动落库并更新内存缓存，下轮抢卡立即可用异步配额项目；
// 4. 服务停机（stopCLIVerification）时立即取消在途后台引导并等待回收，绝不泄漏协程。
func TestS58LazyBootstrapNonBlockingDeduplicatedAndShutdownSafe(t *testing.T) {
	ctx := t.Context()
	const (
		accID     = "acc-s58-p13-bg"
		accEmail  = "s58-p13@example.invalid"
		envID     = "cli-58135813581358135813581358135813"
		quotaProj = "colab-nexus-bg99"
	)

	a := newTestApp(t, core.RoleAll, core.ModeLive)
	profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)
	cachedProfile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
	if err != nil {
		t.Fatal(err)
	}
	a.bridge.cliVerifyMu.Lock()
	a.bridge.cliVerifyCache[accID] = cliVerifyCacheEntry{
		profile:   cachedProfile,
		dir:       profileDir,
		email:     accEmail,
		expiresAt: time.Now().Add(time.Minute),
	}
	a.bridge.cliVerifyMu.Unlock()

	releaseBoot := make(chan struct{})
	bootStarted := make(chan struct{}, 8)
	var bootCalls atomic.Int32
	a.bridge.quotaBootstrapFn = func(bctx context.Context, profile *colab.CLIProfile, preferredProjectID string) (*colab.QuotaProjectBootstrapResult, error) {
		bootCalls.Add(1)
		select {
		case bootStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseBoot:
			return &colab.QuotaProjectBootstrapResult{
				ProjectID: quotaProj,
				Source:    accounts.AsyncQuotaSourceAuto,
				Status:    colab.QuotaStatusReady,
				Message:   "测试后台引导就绪",
			}, nil
		case <-bctx.Done():
			return nil, bctx.Err()
		}
	}

	start := time.Now()
	var wg sync.WaitGroup
	profiles := make([]*colab.CLIProfile, 5)
	for i := range profiles {
		p, pErr := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
		if pErr != nil {
			t.Fatal(pErr)
		}
		profiles[i] = p
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			a.bridge.attachCLIQuotaProject(ctx, accID, profiles[idx], true)
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	if elapsed > 300*time.Millisecond {
		t.Fatalf("P1-3 复现：attachCLIQuotaProject 同步阻塞了首轮发车，耗时=%v（期望非阻塞 <300ms）", elapsed)
	}
	for i, p := range profiles {
		if p.QuotaProject() != "" {
			t.Fatalf("首轮未就绪前第 %d 个 profile 不应阻塞拿到项目，实际=%q", i, p.QuotaProject())
		}
	}

	select {
	case <-bootStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("预期后台懒引导已异步启动，但超时未收到启动信号")
	}
	// 短暂让步以确认 5 路并发不会反复启动多次后台引导。
	time.Sleep(40 * time.Millisecond)
	if got := bootCalls.Load(); got != 1 {
		t.Fatalf("P1-3 复现：5 路并发仅应触发 1 次后台引导，实际=%d", got)
	}

	// 放行后台引导，核验落库与缓存更新，确保下轮直接命中异步配额项目。
	close(releaseBoot)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		proj, _, status := a.Accounts.ResolveAccountQuotaProject(ctx, accID)
		if proj == quotaProj && status == accounts.AsyncQuotaStatusReady && cachedProfile.QuotaProject() == quotaProj {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	proj, _, status := a.Accounts.ResolveAccountQuotaProject(ctx, accID)
	if proj != quotaProj || status != accounts.AsyncQuotaStatusReady {
		t.Fatalf("后台引导完成后未落库：proj=%q status=%q", proj, status)
	}
	if cachedProfile.QuotaProject() != quotaProj {
		t.Fatalf("后台引导完成后未更新缓存 profile 配额项目：got=%q", cachedProfile.QuotaProject())
	}

	nextProfile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
	if err != nil {
		t.Fatal(err)
	}
	a.bridge.attachCLIQuotaProject(ctx, accID, nextProfile, true)
	if nextProfile.QuotaProject() != quotaProj {
		t.Fatalf("下轮抢卡未自动继承已就绪配额项目：got=%q", nextProfile.QuotaProject())
	}

	// 验证停机取消并等待回收在途后台引导，不泄漏协程。
	const accID2 = "acc-s58-p13-stop"
	const envID2 = "cli-58145814581458145814581458145814"
	profileDir2 := seedS58NativeCLIAccount(t, a, accID2, "s58-p13-stop@example.invalid", envID2, 500)
	stopStarted := make(chan struct{}, 1)
	stopCancelled := make(chan struct{}, 1)
	a.bridge.quotaBootstrapFn = func(bctx context.Context, profile *colab.CLIProfile, preferredProjectID string) (*colab.QuotaProjectBootstrapResult, error) {
		select {
		case stopStarted <- struct{}{}:
		default:
		}
		<-bctx.Done()
		select {
		case stopCancelled <- struct{}{}:
		default:
		}
		return nil, bctx.Err()
	}
	p2, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir2)
	if err != nil {
		t.Fatal(err)
	}
	a.bridge.attachCLIQuotaProject(ctx, accID2, p2, true)
	select {
	case <-stopStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("第二个账号的后台引导未启动")
	}
	a.bridge.stopCLIVerification()
	select {
	case <-stopCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("P1-3 复现：stopCLIVerification 未取消并回收在途后台懒引导协程")
	}
}

// TestS58SidecarLockSymlinkSizeDisabledEnvAndStaleDedupe 验证审查项 P1-6（app 侧）：
// 1. COLAB_NEXUS_CLI_ASYNC_ALLOC=disabled 与 colab 包语义一致；
// 2. .nexus-public-runtimes.json 并发读写持锁安全、拒绝超大(>64KiB)与符号链接文件；
// 3. 失效回调去重且绝不以空串误清管理员并发新设的有效配额项目。
func TestS58SidecarLockSymlinkSizeDisabledEnvAndStaleDedupe(t *testing.T) {
	t.Run("环境变量disabled关闭异步分配", func(t *testing.T) {
		t.Setenv("COLAB_NEXUS_CLI_ASYNC_ALLOC", "disabled")
		if !colab.CLIAsyncAllocDisabled() {
			t.Fatal("P1-6 复现：COLAB_NEXUS_CLI_ASYNC_ALLOC=disabled 未被 colab.CLIAsyncAllocDisabled 识别为关闭")
		}
	})

	t.Run("旁路文件持锁并发与64KiB上限与防符号链接", func(t *testing.T) {
		ctx := t.Context()
		const (
			accID    = "acc-s58-p16-sidecar"
			accEmail = "s58-p16@example.invalid"
			envID    = "cli-58165816581658165816581658165816"
		)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)
		sidecarPath := filepath.Join(profileDir, cliPublicRuntimesSidecarName)

		// 1) 并发读写压测（在 -race 下检验零数据竞争与无文件共享报错）。
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ep := fmt.Sprintf("gpu-g4-s-ep-%02d", idx)
				rt := fmt.Sprintf("nexus-rt-%02d", idx)
				for range 6 {
					a.bridge.rememberPublicRuntimeID(ctx, accID, ep, rt)
					_ = a.bridge.lookupPublicRuntimeID(ctx, accID, ep)
				}
			}(i)
		}
		wg.Wait()
		// 清空内存缓存核验磁盘可读回最后写入项。
		a.bridge.publicRuntimeMu.Lock()
		clear(a.bridge.publicRuntimeIDs)
		a.bridge.publicRuntimeMu.Unlock()
		if got := a.bridge.lookupPublicRuntimeID(ctx, accID, "gpu-g4-s-ep-00"); got != "nexus-rt-00" {
			t.Fatalf("并发落盘后未能从旁路文件读回映射：got=%q", got)
		}

		// 2) 超过 64KiB 的畸形/超大旁路文件必须被拒绝读取。
		hugeVal := strings.Repeat("a", 70*1024)
		hugeJSON := fmt.Sprintf(`{"ep-huge":"nexus-huge","pad":"%s"}`, hugeVal)
		if err := os.WriteFile(sidecarPath, []byte(hugeJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := a.bridge.readPublicRuntimeSidecar(profileDir, "ep-huge"); got != "" {
			t.Fatalf("P1-6 复现：超过 64KiB 上限的旁路文件未被拒绝，got=%q", got)
		}

		// 3) 符号链接旁路文件必须拒绝读取且拒绝覆盖目标文件。
		_ = os.Remove(sidecarPath)
		targetFile := filepath.Join(t.TempDir(), "victim-target.json")
		const victimContent = `{"ep-sym":"nexus-sym-secret"}`
		if err := os.WriteFile(targetFile, []byte(victimContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if symErr := os.Symlink(targetFile, sidecarPath); symErr != nil {
			t.Logf("当前环境无符号链接创建权限（跳过本机符号链接子断言，由 Linux 环境覆盖）：%v", symErr)
		} else {
			if got := a.bridge.readPublicRuntimeSidecar(profileDir, "ep-sym"); got != "" {
				t.Fatalf("P1-6 复现：符号链接旁路文件被非法读取，got=%q", got)
			}
			a.bridge.updatePublicRuntimeSidecar(profileDir, "ep-overwrite", "nexus-overwrite", false)
			afterRaw, rErr := os.ReadFile(targetFile)
			if rErr != nil {
				t.Fatal(rErr)
			}
			if string(afterRaw) != victimContent {
				t.Fatalf("P1-6 复现：updatePublicRuntimeSidecar 穿透符号链接篡改了目标文件：%q", string(afterRaw))
			}
		}
	})

	t.Run("失效回调绝不以空串误清管理员并发新设有效配额项目", func(t *testing.T) {
		ctx := t.Context()
		const (
			accID      = "acc-s58-p16-stale"
			accEmail   = "s58-p16-stale@example.invalid"
			envID      = "cli-58175817581758175817581758175817"
			oldProj    = "colab-nexus-old-stale"
			newProj    = "colab-nexus-new-valid"
			syncTunnel = "m-s-s58p16sync"
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/tokeninfo":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"email": accEmail,
					"scope": colab.GoogleColabScope + " https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/cloud-platform",
				})
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0,"eligibleGpus":["G4","T4"]}`))
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"SERVICE_DISABLED for old project"}}`))
			case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-p16"}`))
			case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
				_, _ = w.Write([]byte(")]}'\n" + `{"endpoint":"` + syncTunnel + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://sync.example.invalid","token":"FAKE-P16-TOKEN","tokenExpiresInSeconds":3600}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		colab.OverrideNativeEndpointsForTest(t, srv.URL)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)

		// 缓存中模拟管理员并发刚设置好的新有效配额项目。
		cachedProfile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
		if err != nil {
			t.Fatal(err)
		}
		cachedProfile.SetQuotaProject(newProj)
		a.bridge.cliVerifyMu.Lock()
		a.bridge.cliVerifyCache[accID] = cliVerifyCacheEntry{
			profile:   cachedProfile,
			dir:       profileDir,
			email:     accEmail,
			expiresAt: time.Now().Add(time.Minute),
		}
		a.bridge.cliVerifyMu.Unlock()

		// 1) 直接调用 clearCachedCLIQuotaProject 传空串或旧项目号，均不得清空新项目。
		a.bridge.clearCachedCLIQuotaProject(accID, "")
		a.bridge.clearCachedCLIQuotaProject(accID, oldProj)
		if got := cachedProfile.QuotaProject(); got != newProj {
			t.Fatalf("P1-6 复现：clearCachedCLIQuotaProject 误清了并发新设的有效配额项目，got=%q want=%q", got, newProj)
		}

		// 2) 本次抢卡持有旧项目 profile，在 403 降级回退同步期间触发失效回调，不得通过冗余 hooks.onQuotaStale("") 清空缓存中的新项目。
		attemptProfile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
		if err != nil {
			t.Fatal(err)
		}
		a.bridge.attachCLIQuotaProject(ctx, accID, attemptProfile, false)
		attemptProfile.SetQuotaProject(oldProj)

		res, allocErr := a.bridge.allocateCLIWithBridge(ctx, attemptProfile, racer.AllocateRequest{
			AccountID:    accID,
			AccountAlias: "失效去重测试号",
			GPUPriority:  []string{"G4-Blackwell-96GB"},
			IsDirect:     true,
			Mode:         string(core.ModeLive),
		}, accEmail)
		if allocErr != nil || res == nil || res.ColabEndpoint != syncTunnel {
			t.Fatalf("403 降级同步拿卡应成功：res=%+v err=%v", res, allocErr)
		}
		if got := cachedProfile.QuotaProject(); got != newProj {
			t.Fatalf("P1-6 复现：allocateCLIWithBridge 冗余失效回调传空串误清了缓存中的新有效配额项目，got=%q want=%q", got, newProj)
		}
	})
}
