package colab

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// runS54CLIFixture 仅在 CLI 子进程替身中运行，集中承接 S54 修复组的回归测试场景。
func runS54CLIFixture(dir, mode string, args []string) (int, bool) {
	verb := args[2]
	switch mode {
	case "s54-p101-claimed":
		_, hasClaimed := os.Stat(filepath.Join(dir, "claimed-ep"))
		switch verb {
		case "sessions":
			if hasClaimed == nil {
				fmt.Println("[s54-win] ep-s54-win | Hardware: G4 | Shape: STANDARD | Variant: GPU")
			} else {
				fmt.Println("[colab] No active sessions found on server.")
			}
			return 0, true
		case "usage":
			if hasClaimed == nil {
				fmt.Println("Current balance: 15.20 compute units\nUsage rate: 12.35/hr\nActive assignments: 1")
			} else {
				fmt.Println("Current balance: 15.20 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
			}
			return 0, true
		case "new":
			name := args[4]
			accel := args[6]
			_ = os.WriteFile(filepath.Join(dir, name+".started"), nil, 0600)
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(filepath.Join(dir, name+".continue")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			switch name {
			case "s54-win":
				body := `{"s54-win":{"name":"s54-win","endpoint":"ep-s54-win","accelerator":"G4"}}`
				if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(body), 0600); err != nil {
					return 2, true
				}
				_ = os.WriteFile(filepath.Join(dir, "claimed-ep"), []byte("1"), 0600)
				return 0, true
			case "s54-cancel-peer":
				fmt.Fprintln(os.Stderr, "fixture cancelled mid-flight")
				return 1, true
			case "s54-proxy-lost":
				return runProfileCLIProxyNewFixture(filepath.Join(dir, "fixture-sessions"), name, accel), true
			}
		}
	case "s54-p216-ratelimit", "s54-p216-auth":
		if verb == "sessions" {
			end := time.Now().Add(10 * time.Second)
			for time.Now().Before(end) {
				if _, err := os.Stat(filepath.Join(dir, "s54-joined")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if mode == "s54-p216-ratelimit" {
				fmt.Fprintln(os.Stderr, "HTTP 429 Too Many Requests")
			} else {
				fmt.Fprintln(os.Stderr, "HTTP 401 Unauthorized")
			}
			return 1, true
		}
	case "s54-p111-batch":
		if verb == "new" {
			name := args[4]
			accel := args[6]
			_ = os.WriteFile(filepath.Join(dir, name+".started"), nil, 0600)
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(filepath.Join(dir, name+".continue")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			switch name {
			case "s54-win":
				body := `{"s54-win":{"name":"s54-win","endpoint":"ep-s54-win","accelerator":"G4"}}`
				if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(body), 0600); err != nil {
					return 2, true
				}
				return 0, true
			case "s54-rate-limit":
				fmt.Fprintln(os.Stderr, "ColabRequestError: Failed to issue request POST https://colab.research.google.com/tun/m/assign: Too Many Requests")
				return 1, true
			case "s54-no-cap":
				fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. wait and retry.")
				return 1, true
			case "s54-dead-proxy", "s54-unconfirmed-proxy":
				return runProfileCLIProxyNewFixture(filepath.Join(dir, "fixture-sessions"), name, accel), true
			}
		}
	case "s54-p201-idle":
		switch verb {
		case "sessions":
			fmt.Println("[colab] No active sessions found on server.")
			return 0, true
		case "usage":
			fmt.Println("Current balance: 15.20 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
			return 0, true
		case "new":
			name := args[4]
			accel := args[6]
			_ = os.WriteFile(filepath.Join(dir, name+".started"), nil, 0600)
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(filepath.Join(dir, name+".continue")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if name == "s54-no-cap" {
				fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. wait and retry.")
				return 1, true
			}
			return runProfileCLIProxyNewFixture(filepath.Join(dir, "fixture-sessions"), name, accel), true
		}
	case "s54-p212-transient":
		_, hasClaimed := os.Stat(filepath.Join(dir, "claimed-ep"))
		switch verb {
		case "sessions":
			if hasClaimed == nil {
				fmt.Println("[s54-win-transient] ep-s54-win | Hardware: G4 | Shape: STANDARD | Variant: GPU")
			} else {
				fmt.Println("[colab] No active sessions found on server.")
			}
			return 0, true
		case "usage":
			if hasClaimed == nil {
				fmt.Println("Current balance: 15.20 compute units\nUsage rate: 12.35/hr\nActive assignments: 1")
			} else {
				fmt.Println("Current balance: 15.20 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
			}
			return 0, true
		case "new":
			name := args[4]
			_ = os.WriteFile(filepath.Join(dir, name+".started"), nil, 0600)
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(filepath.Join(dir, name+".continue")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if name == "s54-win-transient" {
				// 退出前故意暂不写 sessions.json，模拟官方 CLI 覆写窗口引起的瞬时空读。
				return 0, true
			}
			fmt.Fprintln(os.Stderr, "fixture peer cancelled")
			return 1, true
		}
	case "s54-p125-zero-eof":
		if verb == "new" {
			return runProfileCLIR5ProxyFixture("lazy-handshake-fail", args[6]), true
		}
	case "s54-p218-lazy":
		if verb == "sessions" {
			rawProxy := strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
			pu, err := url.Parse(rawProxy)
			if err != nil || pu.User == nil {
				fmt.Fprintln(os.Stderr, "RuntimeError: missing proxy")
				return 1, true
			}
			conn, err := net.DialTimeout("tcp", pu.Host, 3*time.Second)
			if err != nil {
				fmt.Fprintln(os.Stderr, "RuntimeError: opaque local dial failure")
				return 1, true
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			pw, _ := pu.User.Password()
			auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw))
			_, _ = io.WriteString(conn, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
			br := bufio.NewReader(conn)
			status, rErr := br.ReadString('\n')
			if rErr != nil || !strings.Contains(status, "200") {
				fmt.Fprintln(os.Stderr, "RuntimeError: opaque upstream reject")
				return 1, true
			}
			for {
				l, e := br.ReadString('\n')
				if e != nil || l == "\r\n" || l == "\n" {
					break
				}
			}
			_, _ = io.WriteString(conn, "HELLO\n")
			reply, rErr := br.ReadString('\n')
			if rErr != nil || strings.TrimSpace(reply) != "OK" {
				// 故意输出非典型报错，不命中 cli_command.go 中的 ProxyError/SSL 等关键字。
				fmt.Fprintln(os.Stderr, "RuntimeError: opaque transport abort")
				return 1, true
			}
			fmt.Println("[colab] No active sessions found on server.")
			return 0, true
		}
	case "s54-o04-omit-once":
		if verb == "sessions" {
			marker := filepath.Join(dir, "o04-omitted-once")
			if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
				_ = os.WriteFile(marker, []byte("1"), 0600)
				fmt.Println("[colab] No active sessions found on server.")
				return 0, true
			}
		}
	}
	return 0, false
}

// S54 P1-01：批组三次核清后须区分本路代理断流与非代理断流胜出取消，分别保留 ErrCLIProxyIdle 与 VerifiedNoExtra() 标记。
func TestS54P101VerifiedNoExtraAndProxyIdlePreserved(t *testing.T) {
	t.Run("路径一_取消下代理中断核清保留ErrCLIProxyIdle", func(t *testing.T) {
		t.Parallel()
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
		if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrCLIProxyIdle) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("取消下代理中断核清应同时保留 context.Canceled 与 ErrCLIProxyIdle，实际：%v", err)
		}
		var vn interface{ VerifiedNoExtra() bool }
		if errors.As(err, &vn) && vn.VerifiedNoExtra() {
			t.Fatalf("代理中断核清应交引擎保留线索后台复查，不应标记 VerifiedNoExtra()：%v", err)
		}
	})

	t.Run("路径二_同批胜出取消核清附带VerifiedNoExtra", func(t *testing.T) {
		t.Parallel()
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "s53", "s54-p101-claimed")
		winDone := make(chan error, 1)
		peerCtx, cancelPeer := context.WithCancel(t.Context())
		defer cancelPeer()
		peerDone := make(chan error, 1)

		go func() {
			var receipt AllocationReceipt
			got, err := p.AllocateConcurrentWithReceipt(t.Context(), "s54-win", "G4", false, nil, &receipt)
			if err == nil && (got == nil || got.Endpoint != "ep-s54-win") {
				err = fmt.Errorf("胜出路返回异常：%v", got)
			}
			winDone <- err
		}()
		go func() {
			var receipt AllocationReceipt
			_, err := p.AllocateConcurrentWithReceipt(peerCtx, "s54-cancel-peer", "G4", false, nil, &receipt)
			peerDone <- err
		}()
		s53WaitFile(t, filepath.Join(p.home, "s54-win.started"))
		s53WaitFile(t, filepath.Join(p.home, "s54-cancel-peer.started"))
		if err := os.WriteFile(filepath.Join(p.home, "s54-win.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := <-winDone; err != nil {
			t.Fatalf("胜出路应成功返回：%v", err)
		}
		cancelPeer()
		if err := os.WriteFile(filepath.Join(p.home, "s54-cancel-peer.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		err := <-peerDone
		var vn interface{ VerifiedNoExtra() bool }
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCLIProxyIdle) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !errors.As(err, &vn) || !vn.VerifiedNoExtra() {
			t.Fatalf("同批胜出后非代理取消经三次核清应包装 context.Canceled 且实现 VerifiedNoExtra()，实际：%v", err)
		}
	})

	t.Run("路径三_同批已认领且未取消时另一路代理断流核清仍返ErrCLIProxyIdle", func(t *testing.T) {
		t.Parallel()
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "s53", "s54-p101-claimed")
		winDone := make(chan error, 1)
		proxyDone := make(chan error, 1)

		go func() {
			var receipt AllocationReceipt
			got, err := p.AllocateConcurrentWithReceipt(t.Context(), "s54-win", "G4", false, nil, &receipt)
			if err == nil && (got == nil || got.Endpoint != "ep-s54-win") {
				err = fmt.Errorf("胜出路返回异常：%v", got)
			}
			winDone <- err
		}()
		go func() {
			var receipt AllocationReceipt
			_, err := p.AllocateConcurrentWithReceipt(t.Context(), "s54-proxy-lost", "G4", false, s53BrokenPipeDial, &receipt)
			proxyDone <- err
		}()
		s53WaitFile(t, filepath.Join(p.home, "s54-win.started"))
		s53WaitFile(t, filepath.Join(p.home, "s54-proxy-lost.started"))
		if err := os.WriteFile(filepath.Join(p.home, "s54-win.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := <-winDone; err != nil {
			t.Fatalf("胜出路应成功返回：%v", err)
		}
		if err := os.WriteFile(filepath.Join(p.home, "s54-proxy-lost.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		err := <-proxyDone
		if !errors.Is(err, ErrCLIProxyIdle) || errors.Is(err, context.Canceled) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("未取消场景同批已认领且另一路代理断流核清应返回 ErrCLIProxyIdle，实际：%v", err)
		}
	})
}

// S54 P1-06：首路代理或超时预检失败时，未拨号的非首路必须返回 PeerPreflightSkipped() 专用错误，
// 既不包装 ErrAllocationPreflight（防触发账号 30 秒冷却掐断同国备胎热切），也不包装 ErrCLIProxyFailed。
func TestS54P106PeerPreflightSkippedDoesNotWrapAccountPreflight(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "s53", "badfirst")
	bad := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("模拟首路坏代理")
	}
	var goodCalls atomic.Int32
	good := func(context.Context, string, string) (net.Conn, error) {
		goodCalls.Add(1)
		return nil, errors.New("健康同伴不应被拨号")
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
	go run("s54-p106-bad", bad)
	awaitSignal(t, func() bool {
		cliAllocations.Lock()
		defer cliAllocations.Unlock()
		return cliAllocations.byHome[p.home] != nil
	})
	go run("s54-p106-good", good)
	go run("s54-p106-direct", nil)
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
		if r.name == "s54-p106-bad" {
			if !errors.Is(r.err, ErrCLIProxyFailed) {
				t.Errorf("首路坏代理应报告代理失败，实际：%v", r.err)
			}
			continue
		}
		var ps interface{ PeerPreflightSkipped() bool }
		if !errors.As(r.err, &ps) || !ps.PeerPreflightSkipped() {
			t.Errorf("%s 未拨号同伴应返回实现 PeerPreflightSkipped() 的错误，实际：%v", r.name, r.err)
		}
		if errors.Is(r.err, ErrAllocationPreflight) {
			t.Errorf("%s 未拨号同伴不得包装 ErrAllocationPreflight（否则会触发账号 30 秒冷却掐断热切），实际：%v", r.name, r.err)
		}
		if errors.Is(r.err, ErrCLIProxyFailed) || errors.Is(r.err, context.DeadlineExceeded) {
			t.Errorf("%s 未拨号同伴不得包装首路代理或超时错误，实际：%v", r.name, r.err)
		}
	}
	if goodCalls.Load() != 0 {
		t.Fatalf("健康同伴不应被拨号，实际拨号次数：%d", goodCalls.Load())
	}
}

// S54 P2-16：首路预检遇 429 限流或 401 鉴权失败时，未拨号同伴必须返回 PeerPreflightSkipped()，
// 防止同伴代理被误标健康且限流计数与冷却落库被放大 N 倍。
func TestS54P216PreflightRateLimitAndAuthNotBroadcastToPeers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		wantErr error
	}{
		{"首路429限流不广播同伴", "s54-p216-ratelimit", ErrRateLimit},
		{"首路401鉴权不广播同伴", "s54-p216-auth", ErrAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			if _, err := p.WhoAmI(t.Context()); err != nil {
				t.Fatal(err)
			}
			writeCLIState(t, p, "s53", tc.mode)
			type result struct {
				name string
				err  error
			}
			results := make(chan result, 3)
			var peerDials atomic.Int32
			firstDial := func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("替身直出标准错误不联网")
			}
			peerDial := func(context.Context, string, string) (net.Conn, error) {
				peerDials.Add(1)
				return nil, errors.New("未拨号同伴不应拨号")
			}
			run := func(name string, dial DialContextFunc) {
				var receipt AllocationReceipt
				_, err := p.AllocateConcurrentWithReceipt(t.Context(), name, "G4", false, dial, &receipt)
				results <- result{name, err}
			}
			go run("s54-first", firstDial)
			awaitSignal(t, func() bool {
				cliAllocations.Lock()
				defer cliAllocations.Unlock()
				return cliAllocations.byHome[p.home] != nil
			})
			go run("s54-peer-1", peerDial)
			go run("s54-peer-2", nil)
			awaitSignal(t, func() bool {
				cliAllocations.Lock()
				defer cliAllocations.Unlock()
				g := cliAllocations.byHome[p.home]
				return g != nil && g.active == 3
			})
			if err := os.WriteFile(filepath.Join(p.home, "s54-joined"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				r := <-results
				if r.name == "s54-first" {
					if !errors.Is(r.err, tc.wantErr) {
						t.Errorf("首路应原样返回 %v，实际：%v", tc.wantErr, r.err)
					}
					continue
				}
				var ps interface{ PeerPreflightSkipped() bool }
				if !errors.As(r.err, &ps) || !ps.PeerPreflightSkipped() {
					t.Errorf("%s 未拨号同伴应返回 PeerPreflightSkipped()，实际：%v", r.name, r.err)
				}
				if errors.Is(r.err, tc.wantErr) {
					t.Errorf("%s 未拨号同伴不得收到首路业务错误 %v：%v", r.name, tc.wantErr, r.err)
				}
			}
			if peerDials.Load() != 0 {
				t.Fatalf("未拨号同伴不应触发拨号，实际 %d 次", peerDials.Load())
			}
		})
	}
}

// S54 P1-10：代理断流且复核未干净返回 ErrRuntimeCleanupUnconfirmed 时，必须附带 ProxyFailed() bool { return true }
// 供引擎同步熔断坏代理与驱逐拨号器，同时不包装 ErrCLIProxyFailed 避免上层误降级为普通代理路由错；非代理错绝不附带 ProxyFailed()。
func TestS54P110UnconfirmedCLIProxyPreservesProxyFailedMarker(t *testing.T) {
	t.Run("unconfirmedCLIAllocation精准区分代理故障与非代理故障", func(t *testing.T) {
		proxyErr := unconfirmedCLIAllocation("sess-proxy", fmt.Errorf("%w：上游半开断流", ErrCLIProxyFailed), "云端清单暂未列出本次会话")
		var pf interface{ ProxyFailed() bool }
		if !errors.Is(proxyErr, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("应包装 ErrRuntimeCleanupUnconfirmed，实际：%v", proxyErr)
		}
		if !errors.As(proxyErr, &pf) || !pf.ProxyFailed() {
			t.Fatalf("代理断流待核对错误必须实现 ProxyFailed() bool 返回 true，实际：%v", proxyErr)
		}
		if errors.Is(proxyErr, ErrCLIProxyFailed) {
			t.Fatalf("代理断流待核对错误不得包装 ErrCLIProxyFailed（否则会被上层降级为普通代理错吞掉待核对），实际：%v", proxyErr)
		}

		for _, other := range []error{ErrCLIAllocationTimeout, context.DeadlineExceeded, context.Canceled, &APIError{StatusCode: 504}} {
			nonProxyErr := unconfirmedCLIAllocation("sess-other", other, "云端清单暂未列出本次会话")
			var npf interface{ ProxyFailed() bool }
			if !errors.Is(nonProxyErr, ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("应包装 ErrRuntimeCleanupUnconfirmed，实际：%v", nonProxyErr)
			}
			if errors.As(nonProxyErr, &npf) && npf.ProxyFailed() {
				t.Fatalf("非代理错误 %v 不得附带 ProxyFailed() 标记：%v", other, nonProxyErr)
			}
		}
	})

	t.Run("并发批组代理断流复核未干净附带ProxyFailed", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "sessions", "[old-card] ep-old-card | Hardware: T4 | Shape: STANDARD | Variant: GPU\n")
		var receipt AllocationReceipt
		got, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-broken-proxy", "G4", false, s53BrokenPipeDial, &receipt)
		var pf interface{ ProxyFailed() bool }
		if got != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrCLIProxyFailed) || !errors.As(err, &pf) || !pf.ProxyFailed() {
			t.Fatalf("并发批组代理断流未核清应返回待核对且附带 ProxyFailed()，实际 got=%v err=%v", got, err)
		}
	})

	t.Run("传统代理路径断流核对未干净附带ProxyFailed", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		got, err := p.AllocateViaProxyWithReceipt(t.Context(), "parallel-broken-proxy", "G4", false, s53BrokenPipeDial, nil)
		var pf interface{ ProxyFailed() bool }
		if got != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrCLIProxyFailed) || !errors.As(err, &pf) || !pf.ProxyFailed() {
			t.Fatalf("传统代理路径断流未核清应返回待核对且附带 ProxyFailed()，实际 got=%v err=%v", got, err)
		}
	})
}

// S54 P1-11：将普通 StopRetry（胜卡/限流/配额/鉴权抑制换档）与本批存在真正待核对路解耦，
// 避免上层把正常 503 无库存或 0 字节死代理误改写为 ErrRuntimeCleanupUnconfirmed。
func TestS54P111StopRetryDecoupledFromUnconfirmedPeer(t *testing.T) {
	checkFlags := func(t *testing.T, label string, err error, wantStopRetryOnly, wantHasUnconfirmed bool) {
		t.Helper()
		var sro interface{ StopRetryOnly() bool }
		gotSRO := errors.As(err, &sro) && sro.StopRetryOnly()
		var hu interface{ HasUnconfirmed() bool }
		gotHU := errors.As(err, &hu) && hu.HasUnconfirmed()
		var up interface{ UnconfirmedPeer() bool }
		gotUP := errors.As(err, &up) && up.UnconfirmedPeer()
		if gotSRO != wantStopRetryOnly || gotHU != wantHasUnconfirmed || gotUP != wantHasUnconfirmed {
			t.Fatalf("%s 标志不符：StopRetryOnly=%t(want %t) HasUnconfirmed=%t(want %t) UnconfirmedPeer=%t(want %t) err=%v",
				label, gotSRO, wantStopRetryOnly, gotHU, wantHasUnconfirmed, gotUP, wantHasUnconfirmed, err)
		}
	}

	t.Run("同批胜卡与同伴503_仅抑制换档无真待核对", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "s53", "s54-p111-batch")
		type res struct {
			s   *CLIListedSession
			err error
			rec AllocationReceipt
		}
		winCh, peerCh := make(chan res, 1), make(chan res, 1)
		go func() {
			var r res
			r.s, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-win", "G4", false, nil, &r.rec)
			winCh <- r
		}()
		go func() {
			var r res
			r.s, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-no-cap", "G4", false, nil, &r.rec)
			peerCh <- r
		}()
		s53WaitFile(t, filepath.Join(p.home, "s54-win.started"))
		s53WaitFile(t, filepath.Join(p.home, "s54-no-cap.started"))
		_ = os.WriteFile(filepath.Join(p.home, "s54-win.continue"), nil, 0600)
		_ = os.WriteFile(filepath.Join(p.home, "s54-no-cap.continue"), nil, 0600)
		w, peer := <-winCh, <-peerCh
		if w.err != nil || w.s == nil {
			t.Fatalf("胜卡路应成功：%v", w.err)
		}
		if !peer.rec.StopRetry || !errors.Is(peer.err, ErrNoCapacity) || errors.Is(peer.err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("同伴 503 应置 StopRetry 并保留 ErrNoCapacity：rec=%+v err=%v", peer.rec, peer.err)
		}
		checkFlags(t, "胜卡+503", peer.err, true, false)
	})

	t.Run("同批429限流与同伴503及0字节死代理_仅抑制换档无真待核对", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "s53", "s54-p111-batch")
		deadDial := func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dial tcp dead-proxy: connection refused")
		}
		type res struct {
			err error
			rec AllocationReceipt
		}
		rlCh, capCh, deadCh := make(chan res, 1), make(chan res, 1), make(chan res, 1)
		go func() {
			var r res
			_, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-rate-limit", "G4", false, nil, &r.rec)
			rlCh <- r
		}()
		go func() {
			var r res
			_, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-no-cap", "G4", false, nil, &r.rec)
			capCh <- r
		}()
		go func() {
			var r res
			_, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-dead-proxy", "G4", false, deadDial, &r.rec)
			deadCh <- r
		}()
		for _, n := range []string{"s54-rate-limit", "s54-no-cap", "s54-dead-proxy"} {
			s53WaitFile(t, filepath.Join(p.home, n+".started"))
		}
		for _, n := range []string{"s54-rate-limit", "s54-no-cap", "s54-dead-proxy"} {
			_ = os.WriteFile(filepath.Join(p.home, n+".continue"), nil, 0600)
		}
		rl, noCap, dead := <-rlCh, <-capCh, <-deadCh
		if !errors.Is(rl.err, ErrRateLimit) {
			t.Fatalf("限流路应返回 ErrRateLimit，实际：%v", rl.err)
		}
		if !noCap.rec.StopRetry || !errors.Is(noCap.err, ErrNoCapacity) {
			t.Fatalf("503 同伴应置 StopRetry 并保留 ErrNoCapacity：rec=%+v err=%v", noCap.rec, noCap.err)
		}
		checkFlags(t, "429+503", noCap.err, true, false)
		if !dead.rec.StopRetry || dead.rec.Started || !errors.Is(dead.err, ErrCLIProxyFailed) {
			t.Fatalf("0字节死代理同伴应置 StopRetry、Started=false 且保留 ErrCLIProxyFailed：rec=%+v err=%v", dead.rec, dead.err)
		}
		checkFlags(t, "429+0字节死代理", dead.err, true, false)
	})

	t.Run("同批确有真待核对路与同伴503_必须标记HasUnconfirmed", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "sessions", "[old-card] ep-old-card | Hardware: T4 | Shape: STANDARD | Variant: GPU\n")
		writeCLIState(t, p, "s53", "s54-p111-batch")
		type res struct {
			err error
			rec AllocationReceipt
		}
		badCh, capCh := make(chan res, 1), make(chan res, 1)
		go func() {
			var r res
			_, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-unconfirmed-proxy", "G4", false, s53BrokenPipeDial, &r.rec)
			badCh <- r
		}()
		go func() {
			var r res
			_, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-no-cap", "G4", false, nil, &r.rec)
			capCh <- r
		}()
		s53WaitFile(t, filepath.Join(p.home, "s54-unconfirmed-proxy.started"))
		s53WaitFile(t, filepath.Join(p.home, "s54-no-cap.started"))
		_ = os.WriteFile(filepath.Join(p.home, "s54-unconfirmed-proxy.continue"), nil, 0600)
		_ = os.WriteFile(filepath.Join(p.home, "s54-no-cap.continue"), nil, 0600)
		bad, noCap := <-badCh, <-capCh
		if !errors.Is(bad.err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("断流且已有旧卡应返回待核对，实际：%v", bad.err)
		}
		if !noCap.rec.StopRetry || !errors.Is(noCap.err, ErrNoCapacity) {
			t.Fatalf("真待核对场景 503 同伴应置 StopRetry 并保留 ErrNoCapacity：rec=%+v err=%v", noCap.rec, noCap.err)
		}
		checkFlags(t, "真待核对+503", noCap.err, false, true)
	})
}

// S54 P2-01：不限轮持久复核下，代理中断经三次核清后必须在放锁前置 StopRetry=true（且 StopRetryOnly()=true），
// 阻断 503 同伴在主循环隔离前抢跑下一档预检，同时保持有限轮换档不受影响。
func TestS54P201ReviewedProxyIdleBlocksPeerTierFallbackWithoutUnconfirmed(t *testing.T) {
	runPair := func(t *testing.T, reviewed bool) (proxyErr, peerErr error, peerStopRetry bool) {
		t.Helper()
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "s53", "s54-p201-idle")
		type res struct {
			err error
			rec AllocationReceipt
		}
		proxyCh, peerCh := make(chan res, 1), make(chan res, 1)
		newReceipt := func() AllocationReceipt {
			var r AllocationReceipt
			if reviewed {
				r.RecordClaim = func(string, string) error { return nil }
			}
			return r
		}
		go func() {
			r := res{rec: newReceipt()}
			_, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-proxy-lost", "G4", false, s53BrokenPipeDial, &r.rec)
			proxyCh <- r
		}()
		go func() {
			r := res{rec: newReceipt()}
			_, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-no-cap", "G4", false, nil, &r.rec)
			peerCh <- r
		}()
		s53WaitFile(t, filepath.Join(p.home, "s54-proxy-lost.started"))
		s53WaitFile(t, filepath.Join(p.home, "s54-no-cap.started"))
		_ = os.WriteFile(filepath.Join(p.home, "s54-proxy-lost.continue"), nil, 0600)
		_ = os.WriteFile(filepath.Join(p.home, "s54-no-cap.continue"), nil, 0600)
		pr, pe := <-proxyCh, <-peerCh
		return pr.err, pe.err, pe.rec.StopRetry
	}

	t.Run("不限轮持久复核_核清后阻断同伴503抢跑下档且不报待核对", func(t *testing.T) {
		t.Parallel()
		proxyErr, peerErr, peerStopRetry := runPair(t, true)
		if !errors.Is(proxyErr, ErrCLIProxyIdle) || errors.Is(proxyErr, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("代理中断核清应返回 ErrCLIProxyIdle，实际：%v", proxyErr)
		}
		if !peerStopRetry {
			t.Fatalf("持久复核下代理中断核清必须在放锁前置 StopRetry=true 阻断同伴 503 抢跑下档，实际 StopRetry=false，peerErr=%v", peerErr)
		}
		if !errors.Is(peerErr, ErrNoCapacity) || errors.Is(peerErr, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("同伴 503 应保留 ErrNoCapacity 且不误报待核对，实际：%v", peerErr)
		}
		var sro interface{ StopRetryOnly() bool }
		var hu interface{ HasUnconfirmed() bool }
		if !errors.As(peerErr, &sro) || !sro.StopRetryOnly() || (errors.As(peerErr, &hu) && hu.HasUnconfirmed()) {
			t.Fatalf("同伴 503 必须标记 StopRetryOnly()=true 且 HasUnconfirmed()=false，实际：%v", peerErr)
		}
	})

	t.Run("有限轮非持久复核_核清后仍允许同伴503继续换档", func(t *testing.T) {
		t.Parallel()
		proxyErr, peerErr, peerStopRetry := runPair(t, false)
		if !errors.Is(proxyErr, ErrCLIProxyIdle) {
			t.Fatalf("有限轮代理中断核清应返回 ErrCLIProxyIdle，实际：%v", proxyErr)
		}
		if peerStopRetry || !errors.Is(peerErr, ErrNoCapacity) {
			t.Fatalf("有限轮核清后同伴 503 不应被禁止换档：StopRetry=%t err=%v", peerStopRetry, peerErr)
		}
	})
}

// S54 S53-P2-12：胜出路本地瞬时空读后经 reconcile 恢复时，必须校验非空端点并提前同步进 g.claimed 且移出未决集合，
// 让同批取消兄弟路正常通过三次核清而不误报待核对；同时对空端点残缺记录不放行。
func TestS54S53P212RecoveredWinnerSyncsClaimedForCancelledPeer(t *testing.T) {
	t.Run("胜出路瞬时空读后经收尾恢复_取消兄弟路不误报待核对", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "s53", "s54-p212-transient")
		type res struct {
			s   *CLIListedSession
			err error
		}
		winCh, peerCh := make(chan res, 1), make(chan res, 1)
		peerCtx, cancelPeer := context.WithCancel(t.Context())
		defer cancelPeer()

		go func() {
			var r res
			var rec AllocationReceipt
			r.s, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s54-win-transient", "G4", false, nil, &rec)
			winCh <- r
		}()
		go func() {
			var r res
			var rec AllocationReceipt
			r.s, r.err = p.AllocateConcurrentWithReceipt(peerCtx, "s54-cancel-peer", "G4", false, nil, &rec)
			peerCh <- r
		}()
		s53WaitFile(t, filepath.Join(p.home, "s54-win-transient.started"))
		s53WaitFile(t, filepath.Join(p.home, "s54-cancel-peer.started"))

		// 放行胜出路，使其瞬时空读 sessions.json 并落入 g.pending。
		if err := os.WriteFile(filepath.Join(p.home, "s54-win-transient.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		awaitSignal(t, func() bool {
			cliAllocations.Lock()
			defer cliAllocations.Unlock()
			g := cliAllocations.byHome[p.home]
			return g != nil && len(g.pending) == 1
		})

		// 模拟官方 CLI 覆写完成：此时 sessions.json 与云端清单均可见该胜出实例。
		body := `{"s54-win-transient":{"name":"s54-win-transient","endpoint":"ep-s54-win","accelerator":"G4"}}`
		if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.home, "claimed-ep"), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		cancelPeer()
		if err := os.WriteFile(filepath.Join(p.home, "s54-cancel-peer.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}

		winRes, peerRes := <-winCh, <-peerCh
		if winRes.err != nil || winRes.s == nil || winRes.s.Endpoint != "ep-s54-win" {
			t.Fatalf("胜出路经收尾恢复应返回有效回执，实际 s=%v err=%v", winRes.s, winRes.err)
		}
		var vn interface{ VerifiedNoExtra() bool }
		if errors.Is(peerRes.err, ErrRuntimeCleanupUnconfirmed) || !errors.Is(peerRes.err, context.Canceled) || !errors.As(peerRes.err, &vn) || !vn.VerifiedNoExtra() {
			t.Fatalf("胜出路恢复同步 claimed 后，同批取消兄弟路经三次核清不应误报待核对，实际：%v", peerRes.err)
		}
	})

	t.Run("本地恢复项端点为空时不误跳过核对", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "s53", "s54-p212-transient")
		winCh := make(chan error, 1)
		go func() {
			var rec AllocationReceipt
			_, err := p.AllocateConcurrentWithReceipt(t.Context(), "s54-win-transient", "G4", false, nil, &rec)
			winCh <- err
		}()
		s53WaitFile(t, filepath.Join(p.home, "s54-win-transient.started"))
		// 写入空端点残缺记录，绝不可被当成已成功恢复。
		if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(`{"s54-win-transient":{"name":"s54-win-transient","endpoint":"","accelerator":"G4"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.home, "s54-win-transient.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := <-winCh; !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("空端点残缺恢复项必须报待核对，实际：%v", err)
		}
	})
}

func writeS54SessionCreatedHistory(t *testing.T, p *CLIProfile, name, endpoint string, at time.Time) {
	t.Helper()
	histDir := filepath.Join(p.home, ".config", "colab-cli", "history")
	if err := os.MkdirAll(histDir, 0700); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"timestamp":%q,"event_type":"session_created","endpoint":%q}`+"\n", at.UTC().Format(time.RFC3339Nano), endpoint)
	if err := os.WriteFile(filepath.Join(histDir, name+".jsonl"), []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
}

// S54 P2-28：有限轮模式下被官方 sessions 剪除的本地别名必须与不限轮同样按 10 分钟创建历史校验：
// 仅明确查得创建超过 10 分钟的旧别名才剔除，创建不足 10 分钟或无历史记录时保守保留在 livePrior*。
func TestS54P228FiniteModePrunedAliasRequiresTenMinuteHistory(t *testing.T) {
	t.Run("创建不足10分钟被剪除_保守保留于活跃先验阻断空核清", func(t *testing.T) {
		t.Parallel()
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "recheck", "idle")
		writeCLIState(t, p, "s53", "prune")
		if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(`{"recent-card":{"name":"recent-card","endpoint":"ep-recent","accelerator":"G4"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		writeS54SessionCreatedHistory(t, p, "recent-card", "ep-recent", time.Now().Add(-2*time.Minute))
		var receipt AllocationReceipt
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-broken-proxy", "G4", false, s53BrokenPipeDial, &receipt)
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrCLIProxyIdle) {
			t.Fatalf("创建不足 10 分钟的被剪本地别名应保守保留在 livePrior* 并阻断空核清，实际：%v", err)
		}
	})

	t.Run("无创建历史被剪除_保守保留于活跃先验阻断空核清", func(t *testing.T) {
		t.Parallel()
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "recheck", "idle")
		writeCLIState(t, p, "s53", "prune")
		if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(`{"unknown-card":{"name":"unknown-card","endpoint":"ep-unknown","accelerator":"G4"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		var receipt AllocationReceipt
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-broken-proxy", "G4", false, s53BrokenPipeDial, &receipt)
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrCLIProxyIdle) {
			t.Fatalf("查无创建历史的被剪本地别名应保守保留在 livePrior* 并阻断空核清，实际：%v", err)
		}
	})

	t.Run("确证创建超10分钟被剪除_正常剔除并放行三次核清", func(t *testing.T) {
		t.Parallel()
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "recheck", "idle")
		writeCLIState(t, p, "s53", "prune")
		if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(`{"stale-card":{"name":"stale-card","endpoint":"ep-stale","accelerator":"G4"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		writeS54SessionCreatedHistory(t, p, "stale-card", "ep-stale", time.Now().Add(-15*time.Minute))
		var receipt AllocationReceipt
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-broken-proxy", "G4", false, s53BrokenPipeDial, &receipt)
		if !errors.Is(err, ErrCLIProxyIdle) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("确证创建超 10 分钟且被剪除的旧别名应放行三次核清返 ErrCLIProxyIdle，实际：%v", err)
		}
	})
}

// S54 P1-24：新接卡登记进迟到守卫 prior 后降级释放（或旧基线卡自然下线），不得阻拦精确具名迟到卡自动双查回收；
// 但若待回收集合包含无名 [?] 实例且旧基线缺失，仍须严格拒绝防误停。
func TestS54P124LateGuardNamedCardRecoveredAfterPriorReleasedOrExpired(t *testing.T) {
	t.Run("降级卡经StopVerified释放后_精确具名迟到卡自动回收", func(t *testing.T) {
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		guard := p.lateGuard(ctx)
		guard.remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{"late-g4": "G4"})

		// 模拟第 2 轮拿到降级卡并登记入 prior，随后因显存不足调用 StopVerified 双查释放。
		writeCLIState(t, p, "sessions", "[legit-a100] ep-legit-a100 | Hardware: A100 | Shape: STANDARD | Variant: GPU\n")
		guard.recordAccepted(p, CLIListedSession{Name: "legit-a100", Endpoint: "ep-legit-a100", Accelerator: "A100"})
		if err := p.StopVerified(ctx, "legit-a100", "ep-legit-a100", "fixture@example.invalid"); err != nil {
			t.Fatalf("降级卡 StopVerified 释放失败：%v", err)
		}

		// 下轮预检时第 1 轮精确具名迟到卡 late-g4 落地。
		writeCLIState(t, p, "sessions", "[late-g4] ep-late-g4 | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
		var receipt AllocationReceipt
		got, err := p.AllocateConcurrentWithReceipt(ctx, "next-tier", "G4", false, nil, &receipt)
		if err != nil || got == nil || len(receipt.LateReleases) != 1 || receipt.LateReleases[0].Endpoint != "ep-late-g4" {
			t.Fatalf("降级卡已释放后精确具名迟到卡应自动双查回收并继续申请，got=%v releases=%+v err=%v", got, receipt.LateReleases, err)
		}
		guard.mu.Lock()
		_, stillInPrior := guard.prior["ep-legit-a100"]
		guard.mu.Unlock()
		if stillInPrior {
			t.Fatal("StopVerified 确认释放后，ep-legit-a100 应从 cliLateGuard.prior 同步剔除")
		}
	})

	t.Run("旧基线卡云端自然到期下线_精确具名迟到卡仍自动回收", func(t *testing.T) {
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		guard := p.lateGuard(ctx)
		guard.remember(p, &cliBillingBaseline{known: map[string]string{"ep-old-t4": "old-t4"}}, map[string]string{"late-g4": "G4"})

		// 旧基线卡 ep-old-t4 自然到期消失，仅余精确具名迟到卡 late-g4。
		writeCLIState(t, p, "sessions", "[late-g4] ep-late-g4 | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
		var receipt AllocationReceipt
		got, err := p.AllocateConcurrentWithReceipt(ctx, "next-tier", "G4", false, nil, &receipt)
		if err != nil || got == nil || len(receipt.LateReleases) != 1 || receipt.LateReleases[0].Endpoint != "ep-late-g4" {
			t.Fatalf("旧基线卡到期下线时，精确具名迟到卡应自动回收并继续申请，got=%v releases=%+v err=%v", got, receipt.LateReleases, err)
		}
	})

	t.Run("反向保护_旧基线卡缺失且出现无名卡仍严格拒绝停卡", func(t *testing.T) {
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		guard := p.lateGuard(ctx)
		guard.remember(p, &cliBillingBaseline{known: map[string]string{"ep-old-t4": "old-t4"}}, map[string]string{"late-g4": "G4"})

		writeCLIState(t, p, "sessions", "[?] mystery-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
		var receipt AllocationReceipt
		got, err := p.AllocateConcurrentWithReceipt(ctx, "next-tier", "G4", false, nil, &receipt)
		if got != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || len(receipt.LateReleases) != 0 {
			t.Fatalf("旧基线缺失且为无名实例时必须拒绝回收，got=%v releases=%+v err=%v", got, receipt.LateReleases, err)
		}
	})
}

// S54 S53-P2-13：本轮已具名匹配的窗口内申请不得继续计入无名新鲜名额 fresh[accel]，
// 无论清单行顺序如何，超 10 分钟旧超时申请都不得借用该名额误停手开无名卡。
func TestS54S53P213NamedMatchConsumesOwnFreshQuota(t *testing.T) {
	now := time.Now()
	newGuard := func(pending map[string]string, sent map[string]time.Time) *cliLateGuard {
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		g := p.lateGuard(ctx)
		g.rememberSent(p, &cliBillingBaseline{known: map[string]string{}}, pending, sent)
		return g
	}

	t.Run("具名在前无名在后_拒绝超窗旧申请借名额误停无名卡", func(t *testing.T) {
		g := newGuard(
			map[string]string{"old-g4": "G4", "new-g4": "G4"},
			map[string]time.Time{"old-g4": now.Add(-15 * time.Minute), "new-g4": now.Add(-2 * time.Minute)},
		)
		matched, err := g.candidates([]CLIListedSession{
			{Name: "new-g4", Endpoint: "ep-new-g4", Accelerator: "G4"},
			{Name: "", Endpoint: "ep-manual-g4", Accelerator: "G4"},
		})
		if !errors.Is(err, errCLIWrongSession) || len(matched) != 0 {
			t.Fatalf("new-g4 已具名匹配，剩余 old-g4 已超 10 分钟窗，不得放行无名卡：matched=%+v err=%v", matched, err)
		}
	})

	t.Run("无名在前具名在后_顺序颠倒同样拒绝误停无名卡", func(t *testing.T) {
		g := newGuard(
			map[string]string{"old-g4": "G4", "new-g4": "G4"},
			map[string]time.Time{"old-g4": now.Add(-15 * time.Minute), "new-g4": now.Add(-2 * time.Minute)},
		)
		matched, err := g.candidates([]CLIListedSession{
			{Name: "", Endpoint: "ep-manual-g4", Accelerator: "G4"},
			{Name: "new-g4", Endpoint: "ep-new-g4", Accelerator: "G4"},
		})
		if !errors.Is(err, errCLIWrongSession) || len(matched) != 0 {
			t.Fatalf("无名卡排在具名卡之前时同样不得借用 new-g4 的窗口内名额：matched=%+v err=%v", matched, err)
		}
	})

	t.Run("仍有额外窗口内申请时允许配对回收且超额即拦截", func(t *testing.T) {
		g := newGuard(
			map[string]string{"old-g4": "G4", "new-1": "G4", "new-2": "G4"},
			map[string]time.Time{
				"old-g4": now.Add(-15 * time.Minute),
				"new-1":  now.Add(-2 * time.Minute),
				"new-2":  now.Add(-3 * time.Minute),
			},
		)
		matched, err := g.candidates([]CLIListedSession{
			{Name: "", Endpoint: "ep-anon-1", Accelerator: "G4"},
			{Name: "new-1", Endpoint: "ep-new-1", Accelerator: "G4"},
		})
		if err != nil || len(matched) != 2 {
			t.Fatalf("存在额外窗口内申请 new-2 时应允许回收 1 张具名与 1 张无名卡：matched=%+v err=%v", matched, err)
		}
		// 若同批出现 2 张无名卡 + new-1，超出剩余 1 个窗口内名额必须拒绝。
		matched2, err2 := g.candidates([]CLIListedSession{
			{Name: "", Endpoint: "ep-anon-1", Accelerator: "G4"},
			{Name: "", Endpoint: "ep-anon-2", Accelerator: "G4"},
			{Name: "new-1", Endpoint: "ep-new-1", Accelerator: "G4"},
		})
		if !errors.Is(err2, errCLIWrongSession) || len(matched2) != 0 {
			t.Fatalf("两张无名卡超出未匹配窗口内名额（仅剩 1 个）时必须拒绝：matched=%+v err=%v", matched2, err2)
		}
	})
}

type s54EOFThenLazyWriteConn struct {
	readDone chan struct{}
	writeErr error
}

func (c *s54EOFThenLazyWriteConn) Read(_ []byte) (int, error) {
	select {
	case <-c.readDone:
	default:
		close(c.readDone)
	}
	return 0, io.EOF
}
func (c *s54EOFThenLazyWriteConn) Write(_ []byte) (int, error) {
	<-c.readDone
	// 让读协程先于写协程完成收尾，稳定复现原 peerClosing 吞错竞态。
	time.Sleep(40 * time.Millisecond)
	return 0, c.writeErr
}
func (c *s54EOFThenLazyWriteConn) Close() error { return nil }
func (c *s54EOFThenLazyWriteConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *s54EOFThenLazyWriteConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443}
}
func (c *s54EOFThenLazyWriteConn) SetDeadline(_ time.Time) error      { return nil }
func (c *s54EOFThenLazyWriteConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *s54EOFThenLazyWriteConn) SetWriteDeadline(_ time.Time) error { return nil }

// S54 P1-25：临时代理桥读端先收 EOF 绝不能吞弃写端真实懒握手写错；
// 且确凿 0 字节发往上游并报 ErrCLIProxyFailed 时，即使 LastDialError 为 nil 也必须复位 Started=false 走快速熔断。
func TestS54P125ProxyBridgeRetainsLazyWriteErrAndZeroByteResetsStarted(t *testing.T) {
	t.Run("读协程先EOF绝不吞弃写协程懒握手错误", func(t *testing.T) {
		wantErr := errors.New("lazy TLS handshake refused by upstream proxy")
		bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
			return &s54EOFThenLazyWriteConn{readDone: make(chan struct{}), writeErr: wantErr}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(bridge.ProxyURL())
		if err != nil {
			t.Fatal(err)
		}
		pw, _ := parsed.User.Password()
		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(parsed.User.Username()+":"+pw))
		c, err := net.DialTimeout("tcp", parsed.Host, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(4 * time.Second))
		_, _ = io.WriteString(c, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
		br := bufio.NewReader(c)
		status, err := br.ReadString('\n')
		if err != nil || !strings.Contains(status, "200") {
			t.Fatalf("CONNECT 应返 200，实际 %q err=%v", status, err)
		}
		for {
			l, rErr := br.ReadString('\n')
			if rErr != nil || l == "\r\n" || l == "\n" {
				break
			}
		}
		_, _ = io.WriteString(c, "CLIENT_HELLO_FIRST_PACKET\n")
		_, _ = io.ReadAll(br)
		_ = c.Close()
		_ = bridge.Close()

		if bridge.forwardedUpstream.Load() {
			t.Fatal("写端返回 0 字节错误，forwardedUpstream 必须为 false")
		}
		got := bridge.LastDialError()
		if got == nil || !strings.Contains(got.Error(), wantErr.Error()) {
			t.Fatalf("读协程先 EOF 不得吞弃写协程真实懒握手错误，实际 LastDialError=%v", got)
		}
	})

	t.Run("读协程先EOF绝不吞弃写协程超时错误", func(t *testing.T) {
		bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
			return &s54EOFThenLazyWriteConn{readDone: make(chan struct{}), writeErr: os.ErrDeadlineExceeded}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		c, br := s55BridgeConnect(t, bridge)
		_, _ = io.WriteString(c, "CLIENT_HELLO_TIMEOUT\n")
		_, _ = io.ReadAll(br)
		_ = c.Close()
		_ = bridge.Close()

		if bridge.forwardedUpstream.Load() {
			t.Fatal("写端返回 0 字节超时错误，forwardedUpstream 必须为 false")
		}
		got := bridge.LastDialError()
		if !errors.Is(got, os.ErrDeadlineExceeded) {
			t.Fatalf("读协程先 EOF 不得吞弃写协程超时错误，实际 LastDialError=%v", got)
		}
	})

	zeroByteEOFDial := func(_ context.Context, _, _ string) (net.Conn, error) {
		return &s54EOFThenLazyWriteConn{readDone: make(chan struct{}), writeErr: io.EOF}, nil
	}

	t.Run("并发批组0字节上游EOF无LastDialError仍复位Started快速熔断", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		// 账号已有运行卡：若未复位 Started=false 走快速熔断，将坠入待核对误报 ErrRuntimeCleanupUnconfirmed。
		writeCLIState(t, p, "sessions", "[old-card] ep-old-card | Hardware: T4 | Shape: STANDARD | Variant: GPU\n")
		writeCLIState(t, p, "s53", "s54-p125-zero-eof")
		var receipt AllocationReceipt
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "zero-eof-concurrent", "G4", false, zeroByteEOFDial, &receipt)
		if receipt.Started {
			t.Fatalf("0 字节未发往上游的代理失败必须复位 receipt.Started=false，实际 Started=true err=%v", err)
		}
		if !errors.Is(err, ErrCLIProxyFailed) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("0 字节代理中断应直接返 ErrCLIProxyFailed 快速熔断而非待核对，实际：%v", err)
		}
	})

	t.Run("传统代理路径0字节上游EOF无LastDialError同样走快速熔断", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "s53", "s54-p125-zero-eof")
		_, err := p.AllocateViaProxyWithReceipt(t.Context(), "zero-eof-legacy", "G4", false, zeroByteEOFDial, nil)
		if !errors.Is(err, ErrCLIProxyFailed) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("传统代理路径 0 字节上游 EOF 应直接返 ErrCLIProxyFailed 而非待核对，实际：%v", err)
		}
	})
}

// S54 S53-P2-18：代理复核器 readOne 与指定出口 sessionsVia 必须在关桥后回读 bridge.LastDialError()，
// 在懒握手返回非典型报错时准确包装 ErrCLIProxyFailed 以切换备用健康出口并透传真实错因。
func TestS54S53P218ProxyRecheckAndSessionsViaReadBridgeDialErr(t *testing.T) {
	lazyErr := errors.New("lazy proxy handshake broken")
	badDial := func(_ context.Context, _, _ string) (net.Conn, error) {
		return newFailingEarlyConn(lazyErr), nil
	}
	var healthyHits atomic.Int32
	goodDial := func(_ context.Context, _, _ string) (net.Conn, error) {
		healthyHits.Add(1)
		local, remote := net.Pipe()
		go func() {
			defer remote.Close()
			line, _ := bufio.NewReader(remote).ReadString('\n')
			if strings.TrimSpace(line) == "HELLO" {
				_, _ = io.WriteString(remote, "OK\n")
			}
		}()
		return local, nil
	}

	t.Run("复核器首路懒握手非典型报错自动切换备用健康出口", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "s53", "s54-p218-lazy")
		reader := &cliRecheckReader{
			profile: p,
			routes: []cliReadRoute{
				{name: "bad-route", dial: badDial},
				{name: "good-route", dial: goodDial},
			},
		}
		rows, err := reader.sessions(t.Context())
		if err != nil || len(rows) != 0 || healthyHits.Load() != 1 || reader.switches != 1 {
			t.Fatalf("首路懒握手非典型报错应回读桥错并切换备用健康出口，rows=%+v switches=%d hits=%d err=%v",
				rows, reader.switches, healthyHits.Load(), err)
		}
	})

	t.Run("sessionsVia懒握手非典型报错回读桥错包装ErrCLIProxyFailed", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "s53", "s54-p218-lazy")
		_, err := p.sessionsVia(t.Context(), badDial)
		if !errors.Is(err, ErrCLIProxyFailed) || !strings.Contains(err.Error(), lazyErr.Error()) {
			t.Fatalf("sessionsVia 懒握手非典型报错应回读桥错包装 ErrCLIProxyFailed 并保留底层错因，实际：%v", err)
		}
	})
}

func makeS54ZeroCUProfile(t *testing.T, exactUsageJSON string) *CLIProfile {
	t.Helper()
	binDir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	colabBin := filepath.Join(binDir, "colab"+ext)
	selfBytes, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(colabBin, selfBytes, 0700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		stubSrc := filepath.Join(t.TempDir(), "py_stub.go")
		code := fmt.Sprintf("package main\nimport \"fmt\"\nfunc main() { fmt.Println(%q) }\n", exactUsageJSON)
		if err := os.WriteFile(stubSrc, []byte(code), 0600); err != nil {
			t.Fatal(err)
		}
		pyBin := filepath.Join(binDir, "python.exe")
		buildCmd := exec.Command("go", "build", "-o", pyBin, stubSrc)
		if out, bErr := buildCmd.CombinedOutput(); bErr != nil {
			t.Fatalf("构建测试用 python.exe 替身失败：%v\n%s", bErr, out)
		}
	} else {
		pyBin := filepath.Join(binDir, "python")
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", exactUsageJSON)
		if err := os.WriteFile(pyBin, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Join(t.TempDir(), "profile")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	p, err := NewCLIProfile(colabBin, home)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "sessions", "")
	return p
}

// S54 S53-P2-14：StopAdopted 与 AllocateZeroCUT4 外部切号必须包装 ErrCLIIdentityMismatch；
// AllocateZeroCUT4 预检遇到空清单但正燃速时必须拦截提交并包装 ErrUnlocatedRate。
func TestS54S53P214IdentityMismatchAndZeroCUUnlocatedRate(t *testing.T) {
	t.Run("StopAdopted外部切号包装ErrCLIIdentityMismatch", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		err := p.StopAdopted(t.Context(), "ep-adopted-1", "expected@example.invalid")
		if !errors.Is(err, ErrCLIIdentityMismatch) {
			t.Fatalf("StopAdopted 外部切号必须包装 ErrCLIIdentityMismatch，实际：%v", err)
		}
	})

	t.Run("AllocateZeroCUT4外部切号包装ErrCLIIdentityMismatch", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		var rec AllocationReceipt
		got, _, err := p.AllocateZeroCUT4(t.Context(), "zero-t4-mismatch", "expected@example.invalid", &rec)
		if got != nil || rec.Started || !errors.Is(err, ErrCLIIdentityMismatch) {
			t.Fatalf("AllocateZeroCUT4 外部切号必须拦截申请并包装 ErrCLIIdentityMismatch，got=%v started=%t err=%v", got, rec.Started, err)
		}
	})

	t.Run("AllocateZeroCUT4空清单正燃速冲突拦截并包装ErrUnlocatedRate", func(t *testing.T) {
		p := makeS54ZeroCUProfile(t, `{"balance":0,"rate":1.96,"count":0}`)
		var rec AllocationReceipt
		got, _, err := p.AllocateZeroCUT4(t.Context(), "zero-t4-rate", "fixture@example.invalid", &rec)
		if got != nil || rec.Started || !errors.Is(err, ErrUnlocatedRate) {
			t.Fatalf("空清单但官方正燃速时必须拦截 T4 申请并包装 ErrUnlocatedRate，got=%v started=%t err=%v", got, rec.Started, err)
		}
	})
}

// S54 O-04：单锁合并停卡 StopEndpointVerified 在单次账号锁内仅执行 1 次 whoami 与 1 次停前 sessions：
// 在线常规停卡由原背靠背 9 次降至 7 次，已离线快路径保留 4 次，同时覆盖首次漏报、外部切号与会话名不匹配守卫。
func TestS54O04StopEndpointVerifiedSingleLockSavesTwoCalls(t *testing.T) {
	readCommands := func(t *testing.T, p *CLIProfile) []string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(p.home, "fixture-sync-commands"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(strings.TrimSpace(string(raw)))
	}

	type singleLockStopper interface {
		StopEndpointVerified(ctx context.Context, endpoint, expectedSessionName, registeredEmail string) error
	}

	t.Run("在线常规停卡_单锁合并严格7次较原9次减少2次重复调用", func(t *testing.T) {
		ctx := WithCLIAllocationTracking(t.Context())
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sync-email", "ops@example.invalid")
		writeCLIState(t, p, "late-guard", "yes")
		writeCLIState(t, p, "sessions", "[sess-a] ep-a | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")

		// 预先在迟到守卫登记 prior，顺便验证 StopEndpointVerified 成功后同步剔除 prior。
		owner := "ops@example.invalid"
		p.initialIdentity.Store(&owner)
		guard := p.lateGuard(ctx)
		guard.remember(p, &cliBillingBaseline{known: map[string]string{"ep-a": "sess-a"}}, map[string]string{"late-other": "G4"})

		stopper, ok := any(p).(singleLockStopper)
		if !ok {
			// 先实测记录旧背靠背路径确为 9 次命令，然后报红证实缺少 StopEndpointVerified。
			s, err := p.FindSessionVerified(ctx, "ep-a", "ops@example.invalid")
			if err != nil || s == nil {
				t.Fatalf("旧路径 FindSessionVerified 失败：%v", err)
			}
			if err := p.StopVerified(ctx, s.Name, s.Endpoint, "ops@example.invalid"); err != nil {
				t.Fatalf("旧路径 StopVerified 失败：%v", err)
			}
			t.Fatalf("CLIProfile 尚未提供单锁合并停卡方法 StopEndpointVerified（旧背靠背路径实测命令数=%d，序列=%v）", len(readCommands(t, p)), readCommands(t, p))
		}
		if err := stopper.StopEndpointVerified(ctx, "ep-a", "sess-a", "ops@example.invalid"); err != nil {
			t.Fatalf("单锁合并停卡失败：%v", err)
		}
		want := []string{"whoami", "sessions", "stop", "sessions", "usage", "sessions", "usage"}
		if got := readCommands(t, p); !slices.Equal(got, want) {
			t.Fatalf("在线停卡命令序列应严格为 7 次 %v，实际 %d 次 %v", want, len(got), got)
		}
		guard.mu.Lock()
		_, stillInPrior := guard.prior["ep-a"]
		guard.mu.Unlock()
		if stillInPrior {
			t.Fatal("StopEndpointVerified 确认停卡后未同步从迟到守卫 prior 剔除 ep-a")
		}
	})

	t.Run("已离线快路径_单锁合并严格4次", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sync-email", "ops@example.invalid")
		writeCLIState(t, p, "late-guard", "yes")
		writeCLIState(t, p, "sessions", "")

		stopper, ok := any(p).(singleLockStopper)
		if !ok {
			t.Fatal("CLIProfile 缺少 StopEndpointVerified")
		}
		if err := stopper.StopEndpointVerified(t.Context(), "ep-gone", "sess-gone", "ops@example.invalid"); err != nil {
			t.Fatalf("已离线快路径应成功确认离线：%v", err)
		}
		want := []string{"whoami", "sessions", "usage", "sessions"}
		if got := readCommands(t, p); !slices.Equal(got, want) {
			t.Fatalf("已离线快路径命令序列应严格为 4 次 %v，实际 %d 次 %v", want, len(got), got)
		}
	})

	t.Run("首次清单漏报二次复查现身_单锁内顺手停卡并双查", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sync-email", "ops@example.invalid")
		writeCLIState(t, p, "late-guard", "yes")
		writeCLIState(t, p, "s53", "s54-o04-omit-once")
		writeCLIState(t, p, "sessions", "[sess-b] ep-b | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")

		stopper, ok := any(p).(singleLockStopper)
		if !ok {
			t.Fatal("CLIProfile 缺少 StopEndpointVerified")
		}
		if err := stopper.StopEndpointVerified(t.Context(), "ep-b", "sess-b", "ops@example.invalid"); err != nil {
			t.Fatalf("首次漏报二次复查现身时应在同锁内停卡确认：%v", err)
		}
		want := []string{"whoami", "sessions", "usage", "sessions", "stop", "sessions", "usage", "sessions", "usage"}
		if got := readCommands(t, p); !slices.Equal(got, want) {
			t.Fatalf("首次漏报顺手停卡命令序列不符：want=%v got=%v", want, got)
		}
	})

	t.Run("外部切号与会话名不匹配严格拦截", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sync-email", "other@example.invalid")
		writeCLIState(t, p, "late-guard", "yes")
		writeCLIState(t, p, "sessions", "[sess-a] ep-a | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")

		stopper, ok := any(p).(singleLockStopper)
		if !ok {
			t.Fatal("CLIProfile 缺少 StopEndpointVerified")
		}
		if err := stopper.StopEndpointVerified(t.Context(), "ep-a", "sess-a", "ops@example.invalid"); !errors.Is(err, ErrCLIIdentityMismatch) {
			t.Fatalf("外部切号应返回 ErrCLIIdentityMismatch，实际：%v", err)
		}

		// 切回正确邮箱但会话名不匹配或为无名实例均须拦截且不执行 stop。
		writeCLIState(t, p, "sync-email", "ops@example.invalid")
		if err := stopper.StopEndpointVerified(t.Context(), "ep-a", "wrong-name", "ops@example.invalid"); err == nil || !strings.Contains(err.Error(), "没有该实例的匹配会话") {
			t.Fatalf("会话名不匹配应拦截并提示无匹配会话，实际：%v", err)
		}
		writeCLIState(t, p, "sessions", "[?] ep-anon | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
		if err := stopper.StopEndpointVerified(t.Context(), "ep-anon", "", "ops@example.invalid"); err == nil || !strings.Contains(err.Error(), "没有该实例的匹配会话") {
			t.Fatalf("无名跨控制台卡不应走常规停卡，应提示无匹配会话，实际：%v", err)
		}
	})
}
