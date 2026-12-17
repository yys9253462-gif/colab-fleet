package colab

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 仅在 CLI 子进程替身中运行，返回 handled=false 时交还给通用替身。
func runS53CLIFixture(dir, mode string, args []string) (int, bool) {
	if strings.HasPrefix(mode, "s55-") {
		return runS55CLIFixture(dir, mode, args)
	}
	if strings.HasPrefix(mode, "s54-") {
		return runS54CLIFixture(dir, mode, args)
	}
	verb := args[2]
	switch mode {
	case "badfirst":
		// 首路经坏代理执行批组预检：等同批其他出口都已入批再报告代理失败。
		if verb == "sessions" && os.Getenv("HTTPS_PROXY") != "" {
			end := time.Now().Add(10 * time.Second)
			for time.Now().Before(end) {
				if _, err := os.Stat(filepath.Join(dir, "s53-joined")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			fmt.Fprintln(os.Stderr, "ProxyError: Cannot connect to proxy")
			return 1, true
		}
	case "prune":
		// 官方 sessions 会剪除云端已不存在的本地别名。
		if verb == "sessions" {
			_ = os.Remove(filepath.Join(dir, "sessions.json"))
		}
	case "slow-stop":
		if verb == "stop" {
			// 停卡耗时须超过测试把预检窗口缩短后的时长；竞态检测下子进程启动较慢，两者都留足余量。
			time.Sleep(5 * time.Second)
		}
	}
	return 0, false
}

func s53BrokenPipeDial(context.Context, string, string) (net.Conn, error) {
	local, remote := net.Pipe()
	go func() { defer remote.Close(); _, _ = bufio.NewReader(remote).ReadString('\n') }()
	return local, nil
}

func s53WaitFile(t *testing.T, path string) {
	t.Helper()
	awaitSignal(t, func() bool { _, err := os.Stat(path); return err == nil })
}

// S53 P1-06：首路坏代理预检失败，不能把代理错误广播给从未拨号的同批健康代理和直连。
func TestS53P1_06PreflightProxyFailureNotBroadcastToPeers(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "s53", "badfirst")
	bad := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("模拟坏代理") }
	var goodCalls atomic.Int32
	good := func(context.Context, string, string) (net.Conn, error) {
		goodCalls.Add(1)
		return nil, errors.New("健康代理不应在本批被拨号")
	}
	type result struct {
		name string
		err  error
	}
	results := make(chan result, 3)
	run := func(name string, dial DialContextFunc) {
		var receipt AllocationReceipt
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), name, "G4", false, dial, &receipt)
		results <- result{name, err}
	}
	go run("s53-bad", bad)
	group := func() *cliAllocationGroup {
		cliAllocations.Lock()
		defer cliAllocations.Unlock()
		return cliAllocations.byHome[p.home]
	}
	awaitSignal(t, func() bool { return group() != nil })
	go run("s53-good", good)
	go run("s53-direct", nil)
	awaitSignal(t, func() bool {
		cliAllocations.Lock()
		defer cliAllocations.Unlock()
		g := cliAllocations.byHome[p.home]
		return g != nil && g.active == 3
	})
	if err := os.WriteFile(filepath.Join(p.home, "s53-joined"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r := <-results
		switch r.name {
		case "s53-bad":
			if !errors.Is(r.err, ErrCLIProxyFailed) {
				t.Errorf("首路坏代理应报告代理失败，实际 %v", r.err)
			}
		default:
			var ps interface{ PeerPreflightSkipped() bool }
			if errors.Is(r.err, ErrCLIProxyFailed) || errors.Is(r.err, context.DeadlineExceeded) ||
				errors.Is(r.err, ErrAllocationPreflight) || !errors.As(r.err, &ps) || !ps.PeerPreflightSkipped() {
				t.Errorf("%s 未拨号同伴应返回 PeerPreflightSkipped() 且不得包装代理错或账号级预检错：%v", r.name, r.err)
			}
		}
	}
	if goodCalls.Load() != 0 {
		t.Fatal("健康代理被拨号")
	}
}

// S53 P1-17：迟到卡回收合法耗时超过预检窗口后，计费基线读取仍须有独立的只读时限。
func TestS53P1_17BaselineReadHasOwnWindowAfterLateCleanup(t *testing.T) {
	old := cliPreflightWindow
	cliPreflightWindow = 3 * time.Second
	defer func() { cliPreflightWindow = old }()
	ctx := WithCLIAllocationTracking(t.Context())
	p := lateTestProfile(t)
	p.lateGuard(ctx).remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{"mine": "G4"})
	writeCLIState(t, p, "sessions", "[?] late-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
	writeCLIState(t, p, "s53", "slow-stop")
	var receipt AllocationReceipt
	got, err := p.AllocateConcurrentWithReceipt(ctx, "next-tier", "G4", false, nil, &receipt)
	if err != nil || got == nil || len(receipt.LateReleases) != 1 {
		t.Fatalf("迟到卡已释放后本批未能申请，释放 %d 次，错误 %v", len(receipt.LateReleases), err)
	}
}

// S53 P1-18 漏口一：他号首胜取消本轮，本路代理中断且三次核对干净，不能报待核对。
func TestS53P1_18ProxyLostUnderPeerWinCancelIsNotUnconfirmed(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "recheck", "idle")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		var receipt AllocationReceipt
		_, err := p.AllocateConcurrentWithReceipt(ctx, "parallel-wait-a-proxy", "G4", false, s53BrokenPipeDial, &receipt)
		done <- err
	}()
	s53WaitFile(t, filepath.Join(p.home, "parallel-wait-a-proxy.started"))
	cancel()
	if err := os.WriteFile(filepath.Join(p.home, "parallel-wait-a-proxy.continue"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	err := <-done
	if errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("首胜取消下代理中断且核对干净，应按取消返回，实际 %v", err)
	}
}

// S53 P1-18 漏口二：同账号两路代理同时中断，三次核对干净时都应返回 ErrCLIProxyIdle。
func TestS53P1_18TwoProxyLossesVerifiedIdle(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "recheck", "idle")
	names := []string{"parallel-wait-a-proxy", "parallel-wait-b-proxy"}
	done := make(chan error, len(names))
	for _, name := range names {
		go func() {
			var receipt AllocationReceipt
			_, err := p.AllocateConcurrentWithReceipt(t.Context(), name, "G4", false, s53BrokenPipeDial, &receipt)
			done <- err
		}()
	}
	for _, name := range names {
		s53WaitFile(t, filepath.Join(p.home, name+".started"))
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(p.home, name+".continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for range names {
		if err := <-done; !errors.Is(err, ErrCLIProxyIdle) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("两路代理同断且核对干净，应返回 ErrCLIProxyIdle，实际 %v", err)
		}
	}
}

// S53 P1-20：本地残留的已到期旧别名被官方清单剪除后，不能再阻止代理中断的三次核对。
func TestS53P1_20PrunedStaleAliasDoesNotBlockIdleRecheck(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "recheck", "idle")
	writeCLIState(t, p, "s53", "prune")
	if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(`{"old-card":{"name":"old-card","endpoint":"old-ep","accelerator":"G4"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	// 补齐超过 10 分钟的创建历史记录以符合“已到期旧别名”前提（S54 P2-28 要求有限轮同样校验 10 分钟创建历史）。
	writeS54SessionCreatedHistory(t, p, "old-card", "old-ep", time.Now().Add(-15*time.Minute))
	var receipt AllocationReceipt
	_, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-broken-proxy", "G4", false, s53BrokenPipeDial, &receipt)
	if !errors.Is(err, ErrCLIProxyIdle) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("旧别名已被剪除，代理中断核对干净应返回 ErrCLIProxyIdle，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "连续三次") {
		t.Fatal("未执行三次核对")
	}
}
