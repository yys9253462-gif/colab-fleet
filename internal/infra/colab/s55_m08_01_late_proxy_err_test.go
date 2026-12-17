package colab

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestS55M0801LateCleanupPreservesProxyFailedForLeaderAndStripsForPeers 验证 M08-01：
// 1）基线前迟到卡清理经代理停卡遇桥错时，checkLateBeforeBaseline 须返回带 ProxyFailed() 标记与脱敏摘要的待核对错误（不包装 ErrCLIProxyFailed）；
// 2）并发批组首路预检清理遇代理失败时，仅首路保留 ProxyFailed()，未拨号同批同伴必须剥离 ProxyFailed() 防连坐熔断健康代理；
// 3）对照正例：直连或非代理归属冲突清理失败绝不附带 ProxyFailed()。
func TestS55M0801LateCleanupPreservesProxyFailedForLeaderAndStripsForPeers(t *testing.T) {
	t.Run("迟到卡代理停卡懒握手报错_透传ProxyFailed与脱敏摘要且不降级为普通代理错", func(t *testing.T) {
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		writeCLIState(t, p, "s53", "s55-m0801-late-stop-proxy-fail")
		guard := p.lateGuard(ctx)
		guard.remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{"late-m0801": "G4"})

		lazyErr := errors.New("lazy proxy stop stream broken")
		dial := func(_ context.Context, _, _ string) (net.Conn, error) {
			return newFailingEarlyConn(lazyErr), nil
		}
		rows := []CLIListedSession{{Name: "late-m0801", Endpoint: "ep-late-m0801", Accelerator: "G4"}}
		_, err := p.checkLateBeforeBaseline(ctx, dial, rows, nil, nil)
		var pf interface{ ProxyFailed() bool }
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("迟到卡清理失败必须保留 ErrRuntimeCleanupUnconfirmed，实际：%v", err)
		}
		if errors.Is(err, ErrCLIProxyFailed) {
			t.Fatalf("迟到卡代理失败待核对不得直接包装 ErrCLIProxyFailed（防上层降级），实际：%v", err)
		}
		if !errors.As(err, &pf) || !pf.ProxyFailed() {
			t.Fatalf("迟到卡代理停卡失败必须实现 ProxyFailed() bool 返回 true，实际：%v", err)
		}
		if !strings.Contains(err.Error(), lazyErr.Error()) {
			t.Fatalf("迟到卡代理失败错误应透传脱敏桥错摘要 %q，实际：%v", lazyErr.Error(), err)
		}
	})

	t.Run("并发批组首路迟到清理代理失败_首路保留ProxyFailed而未拨号同伴剥离", func(t *testing.T) {
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		writeCLIState(t, p, "s53", "s55-m0801-late-stop-proxy-fail")
		if err := os.WriteFile(filepath.Join(p.home, "s55-m0801-wait-peers"), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		guard := p.lateGuard(ctx)
		guard.remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{"late-m0801": "G4"})

		lazyErr := errors.New("leader-only proxy stop fault")
		leaderDial := func(_ context.Context, _, _ string) (net.Conn, error) {
			return newFailingEarlyConn(lazyErr), nil
		}
		var peerDials atomic.Int32
		peerDial := func(_ context.Context, _, _ string) (net.Conn, error) {
			peerDials.Add(1)
			return nil, errors.New("healthy peer must not dial")
		}

		type res struct {
			name string
			err  error
		}
		outCh := make(chan res, 2)
		go func() {
			var rec AllocationReceipt
			_, err := p.AllocateConcurrentWithReceipt(ctx, "s55-leader", "G4", false, leaderDial, &rec)
			outCh <- res{"leader", err}
		}()
		awaitSignal(t, func() bool {
			cliAllocations.Lock()
			defer cliAllocations.Unlock()
			return cliAllocations.byHome[p.home] != nil
		})
		go func() {
			var rec AllocationReceipt
			_, err := p.AllocateConcurrentWithReceipt(ctx, "s55-peer", "G4", false, peerDial, &rec)
			outCh <- res{"peer", err}
		}()
		awaitSignal(t, func() bool {
			cliAllocations.Lock()
			defer cliAllocations.Unlock()
			g := cliAllocations.byHome[p.home]
			return g != nil && g.active == 2
		})
		if err := os.WriteFile(filepath.Join(p.home, "s55-m0801-peers-joined"), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}

		got := map[string]error{}
		for range 2 {
			r := <-outCh
			got[r.name] = r.err
		}
		if peerDials.Load() != 0 {
			t.Fatalf("同伴出口不应被拨号，实际 %d 次", peerDials.Load())
		}
		var pfLeader interface{ ProxyFailed() bool }
		if !errors.Is(got["leader"], ErrRuntimeCleanupUnconfirmed) || !errors.As(got["leader"], &pfLeader) || !pfLeader.ProxyFailed() {
			t.Fatalf("首路应返回待核对且保留 ProxyFailed()=true，实际：%v", got["leader"])
		}
		var pfPeer interface{ ProxyFailed() bool }
		if !errors.Is(got["peer"], ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("同伴应返回待核对隔离账号，实际：%v", got["peer"])
		}
		if errors.As(got["peer"], &pfPeer) && pfPeer.ProxyFailed() {
			t.Fatalf("未拨号同伴绝不得继承首路的 ProxyFailed() 标记（会连坐熔断健康代理），实际：%v", got["peer"])
		}
	})

	t.Run("对照正例_非代理归属冲突不附带ProxyFailed", func(t *testing.T) {
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		guard := p.lateGuard(ctx)
		guard.remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{"late-m0801": "G4"})

		dial := func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("should not dial on mismatch")
		}
		// 归属冲突（陌生会话名），不涉及代理失败。
		rows := []CLIListedSession{{Name: "foreign-session", Endpoint: "ep-foreign", Accelerator: "G4"}}
		_, err := p.checkLateBeforeBaseline(ctx, dial, rows, nil, nil)
		var pf interface{ ProxyFailed() bool }
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("归属冲突应返回待核对，实际：%v", err)
		}
		if errors.As(err, &pf) && pf.ProxyFailed() {
			t.Fatalf("非代理归属冲突不得附带 ProxyFailed() 标记，实际：%v", err)
		}
	})

	t.Run("runViaRoute启动代理桥失败包装ErrCLIProxyFailed", func(t *testing.T) {
		orig := startCLIProxyBridgeForRoute
		startCLIProxyBridgeForRoute = func(_ DialContextFunc, _ ...cliProxyBridgeOptions) (*cliProxyBridge, error) {
			return nil, errors.New("listen tcp 127.0.0.1:0: no ephemeral ports")
		}
		t.Cleanup(func() { startCLIProxyBridgeForRoute = orig })

		p := fixtureCLIProfile(t)
		_, err := p.runViaRoute(t.Context(), func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, nil
		}, "usage")
		if !errors.Is(err, ErrCLIProxyFailed) || !strings.Contains(err.Error(), "no ephemeral ports") {
			t.Fatalf("runViaRoute 启动代理桥失败应包装 ErrCLIProxyFailed，实际：%v", err)
		}
	})
}
