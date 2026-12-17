// 本文件为统一修复波次 2A（#1658 与 #1649 共 19 项缺陷）的红变绿行为回归测试。
package colab

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// runA45CLIFixture 仅在测试可执行文件子进程中模拟官方 CLI 行为，绝不含任何真实凭据。
func runA45CLIFixture(dir, sessionsPath, mode string, args []string) (int, bool) {
	verb := args[2]
	switch mode {
	case "p0-1-update403-then-timeout":
		if verb == "usage" {
			fmt.Println("Current balance: 20.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
			return 0, true
		}
		if verb != "new" {
			return 0, false
		}
		rawProxy := strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
		pu, err := url.Parse(rawProxy)
		if err != nil || pu.User == nil {
			fmt.Fprintln(os.Stderr, "missing bridge proxy")
			return 2, true
		}
		pw, _ := pu.User.Password()
		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw))
		// 步骤一：先访问非白名单更新地址，触发代理桥 HTTP 403 拦截。
		c1, err := net.DialTimeout("tcp", pu.Host, 3*time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ProxyError: Cannot connect to proxy")
			return 1, true
		}
		_ = c1.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.WriteString(c1, "CONNECT updates.outside.invalid:443 HTTP/1.1\r\nHost: updates.outside.invalid:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
		_, _ = bufio.NewReader(c1).ReadString('\n')
		_ = c1.Close()

		// 步骤二：再经白名单连接谷歌后端并发送字节，随后模拟远端分配读超时。
		c2, err := net.DialTimeout("tcp", pu.Host, 3*time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ProxyError: Cannot connect to proxy")
			return 1, true
		}
		_ = c2.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.WriteString(c2, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
		br := bufio.NewReader(c2)
		statusLine, _ := br.ReadString('\n')
		for {
			l, e := br.ReadString('\n')
			if e != nil || l == "\r\n" || l == "\n" {
				break
			}
		}
		if !strings.Contains(statusLine, "200") {
			_ = c2.Close()
			fmt.Fprintln(os.Stderr, "ProxyError: Tunnel connection failed")
			return 1, true
		}
		_, _ = io.WriteString(c2, "POST /tun/m/assign\n")
		time.Sleep(60 * time.Millisecond)
		_ = c2.Close()
		fmt.Fprintln(os.Stderr, "[colab] Allocation request for G4 GPU timed out (timeout=45).")
		return 1, true

	case "p0-2-cancelled-timeout", "p0-2-cancelled-504":
		if verb == "usage" {
			fmt.Println("Current balance: 20.00 compute units\nUsage rate: 12.35/hr\nActive assignments: 1")
			return 0, true
		}
		if verb != "new" {
			return 0, false
		}
		name := args[4]
		_ = os.WriteFile(filepath.Join(dir, name+".started"), nil, 0600)
		end := time.Now().Add(8 * time.Second)
		for time.Now().Before(end) {
			if _, err := os.Stat(filepath.Join(dir, name+".continue")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if mode == "p0-2-cancelled-timeout" {
			fmt.Fprintln(os.Stderr, "requests.exceptions.ReadTimeout: Read timed out.")
		} else {
			fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 504 while allocating G4.")
		}
		return 1, true

	case "p0-3-local-pruned-on-sessions":
		switch verb {
		case "sessions":
			// 模拟官方 sessions 剪除未出现在云端清单的本地 sessions.json 别名。
			_ = os.WriteFile(filepath.Join(dir, "sessions.json"), []byte("{}"), 0600)
			_ = os.WriteFile(filepath.Join(dir, "sessions-called"), []byte("1"), 0600)
			body, _ := os.ReadFile(sessionsPath)
			s := strings.TrimSpace(string(body))
			if s == "" {
				fmt.Println("[colab] No active sessions found on server.")
			} else {
				fmt.Println(s)
			}
			return 0, true
		case "new":
			name := args[4]
			accel := args[6]
			if err := os.WriteFile(filepath.Join(dir, "sessions.json"),
				[]byte(fmt.Sprintf(`{"%s":{"name":"%s","endpoint":"ep-local-fresh","accelerator":"%s"}}`, name, name, accel)), 0600); err != nil {
				return 2, true
			}
			// 模拟进程非正常退出但本地已落盘新卡。
			fmt.Fprintln(os.Stderr, "post-write transient warning")
			return 1, true
		}
		return 0, false

	case "p0-3-timeout-with-local-new":
		switch verb {
		case "sessions":
			// 模拟官方 sessions 清空本地未上云的会话记录。
			_ = os.WriteFile(filepath.Join(dir, "sessions.json"), []byte("{}"), 0600)
			fmt.Println("[colab] No active sessions found on server.")
			return 0, true
		case "usage":
			fmt.Println("Current balance: 20.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
			return 0, true
		case "new":
			// 模拟远端超时，但本地 sessions.json 已写入一条未知别名。
			_ = os.WriteFile(filepath.Join(dir, "sessions.json"),
				[]byte(`{"other-local":{"name":"other-local","endpoint":"ep-local-mystery","accelerator":"G4"}}`), 0600)
			fmt.Fprintln(os.Stderr, "requests.exceptions.ReadTimeout: Read timed out.")
			return 1, true
		}
		return 0, false

	case "p0-3-after-extra-unattributed":
		if verb != "new" {
			return 0, false
		}
		name := args[4]
		accel := args[6]
		lines := fmt.Sprintf("[%s] ep-owned-new | Hardware: %s | Shape: STANDARD | Variant: GPU\n[?] ep-stray-unattributed | Hardware: %s | Shape: STANDARD | Variant: GPU\n", name, accel, accel)
		_ = os.WriteFile(sessionsPath, []byte(lines), 0600)
		fmt.Fprintln(os.Stderr, "network closed before reply")
		return 1, true

	case "p0-3-reused-local-endpoint":
		if verb != "new" {
			return 0, false
		}
		name := args[4]
		accel := args[6]
		// 模拟云端返回与申请前本地旧别名完全相同的端点。
		lines := fmt.Sprintf("[%s] ep-old-local | Hardware: %s | Shape: STANDARD | Variant: GPU\n", name, accel)
		_ = os.WriteFile(sessionsPath, []byte(lines), 0600)
		return 0, true

	case "p1-4-status-errors":
		customErr, _ := os.ReadFile(filepath.Join(dir, "fixture-custom-stderr"))
		if len(customErr) > 0 {
			fmt.Fprintln(os.Stderr, string(customErr))
			return 1, true
		}
		return 0, false

	case "p1-6-usage-errors":
		if verb == "usage" {
			customErr, _ := os.ReadFile(filepath.Join(dir, "fixture-usage-stderr"))
			if len(customErr) > 0 {
				fmt.Fprintln(os.Stderr, string(customErr))
				return 1, true
			}
		}
		return 0, false

	case "p1-9-proxy-errors":
		if verb == "sessions" {
			if target, err := os.ReadFile(filepath.Join(dir, "fixture-dial-bridge")); err == nil && strings.TrimSpace(string(target)) == "1" {
				rawProxy := strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
				if pu, pErr := url.Parse(rawProxy); pErr == nil && pu.User != nil {
					pw, _ := pu.User.Password()
					auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw))
					if c, dErr := net.DialTimeout("tcp", pu.Host, 3*time.Second); dErr == nil {
						_ = c.SetDeadline(time.Now().Add(3 * time.Second))
						_, _ = io.WriteString(c, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
						_, _ = bufio.NewReader(c).ReadString('\n')
						_ = c.Close()
					}
				}
				fmt.Fprintln(os.Stderr, "generic transport failure without proxy keyword")
				return 1, true
			}
			fmt.Fprintln(os.Stderr, "urllib3.exceptions.ProtocolError: ('Connection aborted.', RemoteDisconnected('Remote end closed connection without response'))")
			return 1, true
		}
		return 0, false

	case "p2-11-slow-timeout-recheck":
		switch verb {
		case "whoami":
			fmt.Println("Email: fixture@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory")
			return 0, true
		case "sessions":
			stamp := fmt.Sprintf("%d\n", time.Now().UnixNano())
			f, err := os.OpenFile(filepath.Join(dir, "session-stamps"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err == nil {
				_, _ = io.WriteString(f, stamp)
				_ = f.Close()
			}
			fmt.Println("[colab] No active sessions found on server.")
			return 0, true
		case "usage":
			// 首次 usage 故意超过采样间隔，验证后续采样不会退化为 0 间隔连续执行。
			countFile := filepath.Join(dir, "usage-count")
			b, _ := os.ReadFile(countFile)
			_ = os.WriteFile(countFile, append(b, 'x'), 0600)
			if len(b) == 0 {
				time.Sleep(80 * time.Millisecond)
			}
			fmt.Println("Current balance: 20.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
			return 0, true
		}
		return 0, false

	case "p1-5-tunnel-env-capture":
		if verb == "ssh" {
			_ = os.WriteFile(filepath.Join(dir, "captured-https-proxy"), []byte(os.Getenv("HTTPS_PROXY")), 0600)
			fmt.Fprintln(os.Stderr, "[colab] Authentication failed (HTTP 401): test stop")
			return 1, true
		}
		return 0, false

	case "p2-7-drive-chunked":
		if verb == "drivemount" {
			// 分两块向 stdout 写完整 URL，同时向 stderr 并发插花。
			_, _ = io.WriteString(os.Stdout, "请打开链接 (https://accounts.google.com/o/oauth2/v2/auth?client_id=fake-part1")
			go func() {
				time.Sleep(100 * time.Millisecond)
				_, _ = io.WriteString(os.Stderr, "stderr warning interleaved\n")
			}()
			time.Sleep(450 * time.Millisecond)
			_, _ = io.WriteString(os.Stdout, "&scope=drive&state=fake-part2).\n请按回车继续\n")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			return 0, true
		}
		return 0, false

	case "p2-7-drive-invalid-slow-exit":
		if verb == "drivemount" {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return 2, true
			}
			defer ln.Close()
			_ = os.WriteFile(filepath.Join(dir, "drive-child-addr"), []byte(ln.Addr().String()), 0600)
			_ = os.WriteFile(filepath.Join(dir, "drive-proxy-env"), []byte(os.Getenv("HTTPS_PROXY")), 0600)
			_, _ = io.WriteString(os.Stdout, "https://accounts.google.com/o/oauth2/auth?a=1#bad-fragment\n")
			_, _ = io.ReadAll(os.Stdin)
			return 1, true
		}
		return 0, false
	}
	return 0, false
}

// TestA45_1658_P0_1_Bridge403DoesNotOverwriteAllocationTimeout 验证 #1658-1 [P0]：
// 1）代理桥先拦截非白名单 403，随后向谷歌白名单上游成功转发字节时，LastDialError 必须为 nil；
// 2）并发与传统代理路径遇到远端分配超时时，绝不被先前 403 覆写为 ErrCLIProxyFailed / ErrCLIProxyIdle。
func TestA45_1658_P0_1_Bridge403DoesNotOverwriteAllocationTimeout(t *testing.T) {
	// 子用例 1：代理桥拆分真实上游故障与非白名单 403 拦截。
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()
	go func() {
		for {
			c, aErr := upstreamLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	var failNext atomic.Bool
	bridge, err := startCLIProxyBridge(func(ctx context.Context, _, _ string) (net.Conn, error) {
		if failNext.Load() {
			return nil, errors.New("simulated upstream proxy dial refused")
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", upstreamLn.Addr().String())
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	pu, _ := url.Parse(bridge.ProxyURL())
	pw, _ := pu.User.Password()
	validAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw))

	// 先触发非白名单 403 拦截
	c403, err := net.DialTimeout("tcp", pu.Host, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c403, "CONNECT evil.update.invalid:443 HTTP/1.1\r\nHost: evil.update.invalid:443\r\nProxy-Authorization: "+validAuth+"\r\n\r\n")
	_, _ = bufio.NewReader(c403).ReadString('\n')
	_ = c403.Close()

	// 尚未向白名单转发字节时，LastDialError 仍保留 403 诊断。
	if dialErr := bridge.LastDialError(); dialErr == nil || !strings.Contains(dialErr.Error(), "403") {
		t.Fatalf("仅发生 403 拦截时应保留 403 诊断，实际：%v", dialErr)
	}

	// 再向白名单成功转发字节：先前的 403 绝不得再污染 LastDialError。
	cOK, err := net.DialTimeout("tcp", pu.Host, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(cOK, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+validAuth+"\r\n\r\n")
	br := bufio.NewReader(cOK)
	_, _ = br.ReadString('\n')
	for {
		l, e := br.ReadString('\n')
		if e != nil || l == "\r\n" || l == "\n" {
			break
		}
	}
	_, _ = io.WriteString(cOK, "HELLO_GOOGLE\n")
	time.Sleep(50 * time.Millisecond)
	_ = cOK.Close()

	if dialErr := bridge.LastDialError(); dialErr != nil {
		t.Fatalf("已成功向白名单上游转发字节后，先前的 403 拦截不得污染 LastDialError，实际：%v", dialErr)
	}

	// 若后续发生真实上游拨号故障，LastDialError 必须记录真实拨号错而非先前的 403。
	failNext.Store(true)
	cFail, err := net.DialTimeout("tcp", pu.Host, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(cFail, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+validAuth+"\r\n\r\n")
	_, _ = bufio.NewReader(cFail).ReadString('\n')
	_ = cFail.Close()
	if dialErr := bridge.LastDialError(); dialErr == nil || !strings.Contains(dialErr.Error(), "simulated upstream proxy dial refused") {
		t.Fatalf("真实上游拨号故障被先前的 403 锁死吞没，实际：%v", dialErr)
	}

	// 子用例 2：并发路径与传统路径遇 403 + 远端分配超时，绝不覆写为 ErrCLIProxyFailed。
	goodDial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", upstreamLn.Addr().String())
	}

	for _, concurrent := range []bool{false, true} {
		t.Run(fmt.Sprintf("concurrent=%v", concurrent), func(t *testing.T) {
			p := fixtureCLIProfile(t)
			writeCLIState(t, p, "a45", "p0-1-update403-then-timeout")
			var err error
			if concurrent {
				if _, wErr := p.WhoAmI(t.Context()); wErr != nil {
					t.Fatal(wErr)
				}
				// 启用持久复核避免测试耗时 60 秒，同时验证 cause 未被覆写为代理故障。
				rec := AllocationReceipt{RecordClaim: func(string, string) error { return nil }}
				_, err = p.AllocateConcurrentWithReceipt(t.Context(), "timeout-after-403", "G4", false, goodDial, &rec)
			} else {
				_, err = p.AllocateViaProxy(t.Context(), "timeout-after-403", "G4", false, goodDial)
			}
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrCLIProxyFailed) || !strings.Contains(err.Error(), "等待分配回执超时") {
				t.Fatalf("403 后发生远端分配超时被错误覆写为代理故障：%v", err)
			}
		})
	}
}

// TestA45_1658_P0_2_CancelledPeersExcludeTimeoutAndGateway502504 验证 #1658-2 [P0]：
// 首胜取消并发组时，同伴遇远端超时或 HTTP 504 绝不能进入 6 秒 cancelledPeers 分支，
// 不得把超时误判为 ErrCLITimeoutNoAllocation，也不得把 504 吞成 context.Canceled。
func TestA45_1658_P0_2_CancelledPeersExcludeTimeoutAndGateway502504(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      string
		wantSub   string
		forbidErr error
	}{
		{"远端超时不可6秒放行无库存", "p0-2-cancelled-timeout", "等待分配回执超时", ErrNoCapacity},
		{"网关504不可吞为取消", "p0-2-cancelled-504", "HTTP 504", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			if _, err := p.WhoAmI(t.Context()); err != nil {
				t.Fatal(err)
			}
			writeCLIState(t, p, "a45", tc.mode)
			group, leave, err := p.joinAllocations(t.Context(), "winner", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer leave()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, allocErr := p.AllocateConcurrentWithReceipt(ctx, "peer-other", "G4", false, func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("测试替身无需拨号")
				}, nil)
				done <- allocErr
			}()
			awaitSignal(t, func() bool { _, statErr := os.Stat(filepath.Join(p.home, "peer-other.started")); return statErr == nil })

			if _, err := group.accept("winner", CLIListedSession{Name: "winner", Endpoint: "won-ep", Accelerator: "G4"}, nil); err != nil {
				t.Fatal(err)
			}
			writeCLIState(t, p, "sessions", "[winner] won-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
			cancel()
			_ = os.WriteFile(filepath.Join(p.home, "peer-other.continue"), nil, 0600)
			leave()

			err = <-done
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, tc.forbidErr) || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("首胜取消并发同伴未保留待核对告警：err=%v", err)
			}
		})
	}
}

// TestA45_1658_P0_3_AllocateDirectLockedLocalSnapshotAndFullScan 验证 #1658-3 [P0]：
// 直连分配申请前合并本地旧端点进 known，new 后优先读本地防 sessions 剪枝，
// 超时复核前核对本地快照防销毁证据，且完整扫描 after 避免漏报额外无归属实例。
func TestA45_1658_P0_3_AllocateDirectLockedLocalSnapshotAndFullScan(t *testing.T) {
	t.Run("优先读本地会话避免sessions剪枝", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "a45", "p0-3-local-pruned-on-sessions")
		got, err := p.Allocate(t.Context(), "direct-fresh", "G4", false)
		if err != nil || got == nil || got.Endpoint != "ep-local-fresh" {
			t.Fatalf("new 已落盘本地会话应直接返回而不被 sessions 剪除：got=%+v err=%v", got, err)
		}
	})

	t.Run("超时且本地已有未知别名时禁止进入60秒空读误判无库存", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "a45", "p0-3-timeout-with-local-new")
		start := time.Now()
		got, err := p.Allocate(t.Context(), "direct-timeout", "G4", false)
		if got != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrCLITimeoutNoAllocation) {
			t.Fatalf("本地存在未入基线新别名时绝不可误判无库存：got=%+v err=%v", got, err)
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("前置 onlyKnownLocal 拦截后不应再耗时进入 60 秒循环，实际耗时 %v", time.Since(start))
		}
	})

	t.Run("完整扫描after不吞后续无归属实例告警", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "a45", "p0-3-after-extra-unattributed")
		var rec AllocationReceipt
		got, err := p.AllocateViaProxyWithReceipt(t.Context(), "direct-owned", "G4", false, nil, &rec)
		if err != nil || got == nil || got.Endpoint != "ep-owned-new" {
			t.Fatalf("应返回本次明确归属新卡：got=%+v err=%v", got, err)
		}
		if rec.CleanupWarning == "" {
			t.Fatal("完整扫描 after 应发现并上报额外无归属实例告警，但 CleanupWarning 为空")
		}
	})

	t.Run("申请前合并本地旧别名端点进known防止误认旧卡", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if err := os.WriteFile(filepath.Join(p.home, "sessions.json"),
			[]byte(`{"old-alias":{"name":"old-alias","endpoint":"ep-old-local","accelerator":"G4"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "a45", "p0-3-reused-local-endpoint")
		got, err := p.Allocate(t.Context(), "direct-reuse", "G4", false)
		if got != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("不应将申请前本地已知旧端点当作本次新卡：got=%+v err=%v", got, err)
		}
	})
}

// TestA45_1658_P1_4_NonNewHTTPStatusMappingAndNewLoginPrompt 验证 #1658-4 [P1]：
// 非 new 的 503/412/400 不映射分配哨兵错误，429 兼容无数字文本，new 的未登录提示返回 ErrCLILoginRequired。
func TestA45_1658_P1_4_NonNewHTTPStatusMappingAndNewLoginPrompt(t *testing.T) {
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "a45", "p1-4-status-errors")

	// 1. 非 new 命令 HTTP 503 -> *APIError{StatusCode:503}，绝非 ErrNoCapacity。
	writeCLIState(t, p, "custom-stderr", "ColabRequestError: Failed to issue request GET https://colab.research.google.com/tun/m/assignments: HTTP 503 Service Unavailable")
	_, err := p.Sessions(t.Context())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable || errors.Is(err, ErrNoCapacity) {
		t.Fatalf("非 new 命令 503 应返回 StatusCode=503 的 APIError 且非 ErrNoCapacity，实际：%v", err)
	}

	// 2. 非 new 命令 412 / 400 不映射分配专用哨兵。
	writeCLIState(t, p, "custom-stderr", "HTTP 412 Precondition Failed")
	_, err = p.Sessions(t.Context())
	if errors.Is(err, ErrTooManyAssignments) || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("非 new 命令 412 不应映射 ErrTooManyAssignments，实际：%v", err)
	}
	writeCLIState(t, p, "custom-stderr", "HTTP 400 Bad Request")
	_, err = p.Sessions(t.Context())
	if errors.Is(err, ErrAcceleratorRejected) || !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("非 new 命令 400 不应映射 ErrAcceleratorRejected，实际：%v", err)
	}

	// 3. 非 new 命令无数字 429 文本 -> ErrRateLimit。
	writeCLIState(t, p, "custom-stderr", "ColabRequestError: Failed to issue request GET https://colab.research.google.com/tun/m/assignments: Too Many Requests")
	_, err = p.Sessions(t.Context())
	if !errors.Is(err, ErrRateLimit) {
		t.Fatalf("非 new 命令无数字 Too Many Requests 应映射 ErrRateLimit，实际：%v", err)
	}

	// 4. new 命令输出未发起分配的 authorization code 提示 -> ErrCLILoginRequired。
	writeCLIState(t, p, "custom-stderr", "Visit the URL and enter the authorization code:")
	_, err = p.run(t.Context(), "new", "-s", "login-needed", "--gpu", "G4")
	if !errors.Is(err, ErrCLILoginRequired) {
		t.Fatalf("new 阶段未登录授权提示应返回 ErrCLILoginRequired，实际：%v", err)
	}
}

// TestA45_1658_P1_5_SharedPreflightDoesNotUseCancelledLeaderCtx 验证 #1658-5 [P1]：
// 并发批组共享预检时，首路在锁等待期被取消不得毒死同批健康出口的 checkLocalAliases。
func TestA45_1658_P1_5_SharedPreflightDoesNotUseCancelledLeaderCtx(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 构造本地已超过 10 分钟的过期旧别名及其历史记录。
	if err := os.WriteFile(filepath.Join(p.home, "sessions.json"),
		[]byte(`{"stale-old":{"name":"stale-old","endpoint":"ep-stale-old","accelerator":"T4"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	histDir := filepath.Join(p.home, ".config", "colab-cli", "history")
	if err := os.MkdirAll(histDir, 0700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().UTC().Add(-30 * time.Minute).Format(time.RFC3339Nano)
	histLine := fmt.Sprintf(`{"timestamp":%q,"event_type":"session_created","endpoint":"ep-stale-old"}`+"\n", oldTime)
	if err := os.WriteFile(filepath.Join(histDir, "stale-old.jsonl"), []byte(histLine), 0600); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "late-guard", "yes")

	// 先占住账号文件锁，让首路与同伴同时排队进入批组。
	unlock, err := p.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rootCtx := WithCLIAllocationShutdown(t.Context(), t.Context())
	leaderCtx, cancelLeader := context.WithCancel(rootCtx)
	defer cancelLeader()

	rec1 := AllocationReceipt{ReviewRate: 0, RecordClaim: func(string, string) error { return nil }}
	rec2 := AllocationReceipt{ReviewRate: 0, RecordClaim: func(string, string) error { return nil }}

	firstCh := make(chan error, 1)
	secondCh := make(chan error, 1)
	go func() {
		_, leave, jErr := p.joinWithReceipt(leaderCtx, "leader-route", nil, &rec1)
		if leave != nil {
			leave()
		}
		firstCh <- jErr
	}()
	awaitSignal(t, func() bool {
		cliAllocations.Lock()
		defer cliAllocations.Unlock()
		g := cliAllocations.byHome[p.home]
		return g != nil && g.active == 1
	})
	go func() {
		_, leave, jErr := p.joinWithReceipt(rootCtx, "healthy-peer", nil, &rec2)
		if leave != nil {
			leave()
		}
		secondCh <- jErr
	}()
	awaitSignal(t, func() bool {
		cliAllocations.Lock()
		defer cliAllocations.Unlock()
		g := cliAllocations.byHome[p.home]
		return g != nil && g.active == 2
	})

	// 在释放文件锁执行共享预检之前，取消首路上下文。
	cancelLeader()
	time.Sleep(50 * time.Millisecond)
	unlock()

	if err := <-firstCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("被取消的首路应返回 context.Canceled，实际：%v", err)
	}
	if err := <-secondCh; err != nil {
		t.Fatalf("健康同伴的共享预检被已取消首路毒死，期望成功实际：%v", err)
	}
}

// TestA45_1658_P1_6_ReadUsageAndRecheckPassthroughAuthProxyCancel 验证 #1658-6 [P1]：
// readUsage、readBaseline 与 checkNoExtraSessions 透传 401/403 认证失效、代理故障与取消/超时错误。
func TestA45_1658_P1_6_ReadUsageAndRecheckPassthroughAuthProxyCancel(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "a45", "p1-6-usage-errors")
	reader := cliRecheckReader{profile: p, routes: []cliReadRoute{{}}}

	// 1. 401 认证失败透传 ErrAuth，绝不包成 ErrAllocationPreflight + ErrCLIUsageRead。
	writeCLIState(t, p, "usage-stderr", "HTTP 401 Unauthorized")
	if _, err := reader.readUsage(t.Context()); !errors.Is(err, ErrAuth) {
		t.Fatalf("readUsage 未透传 ErrAuth：%v", err)
	}
	if _, err := reader.readBaseline(t.Context(), nil, true); !errors.Is(err, ErrAuth) || errors.Is(err, ErrAllocationPreflight) {
		t.Fatalf("readBaseline 将 401 误判为预检重读：%v", err)
	}
	if _, _, err := reader.checkNoExtraSessions(t.Context(), nil, map[string]string{}); !errors.Is(err, ErrAuth) {
		t.Fatalf("checkNoExtraSessions 未透传 ErrAuth：%v", err)
	}

	// 2. 代理中断透传 ErrCLIProxyFailed。
	writeCLIState(t, p, "usage-stderr", "ProxyError: Tunnel connection failed: 502 Bad Gateway")
	if _, err := reader.readBaseline(t.Context(), nil, true); !errors.Is(err, ErrCLIProxyFailed) || errors.Is(err, ErrAllocationPreflight) {
		t.Fatalf("readBaseline 将代理故障误判为预检重读：%v", err)
	}

	// 3. 上下文取消透传 context.Canceled。
	cCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reader.readBaseline(cCtx, nil, true); !errors.Is(err, context.Canceled) || errors.Is(err, ErrAllocationPreflight) {
		t.Fatalf("readBaseline 未透传 context.Canceled：%v", err)
	}
}

// TestA45_1658_P1_7_LateGuardTracksAcceptedCardsAndForbidsBlindAnonymousStop 验证 #1658-7 [P1]：
// 合法新卡入池后登记进 cliLateGuard.prior 不再触发归属冲突锁死，且发生卡池变更后禁止盲停同型无名 [?] 实例。
func TestA45_1658_P1_7_LateGuardTracksAcceptedCardsAndForbidsBlindAnonymousStop(t *testing.T) {
	ctx := WithCLIAllocationTracking(t.Context())
	p := lateTestProfile(t)
	guard := p.lateGuard(ctx)
	guard.remember(p, &cliBillingBaseline{known: map[string]string{"old-ep": "old"}}, map[string]string{"late-g4": "G4"})
	writeCLIState(t, p, "sessions", "[old] old-ep | Hardware: T4 | Shape: STANDARD | Variant: GPU\n")

	// 本轮合法抢到并接受一张新卡（并发路径）。
	got, err := p.AllocateConcurrentWithReceipt(ctx, "legit-card", "G4", false, nil, nil)
	if err != nil || got == nil || got.Name != "legit-card" {
		t.Fatalf("合法新卡分配失败：got=%+v err=%v", got, err)
	}

	// 下一轮预检：云端同时列出 old 与 legit-card，绝不能因冻结旧 prior 报归属冲突锁死。
	rows, err := p.sessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.checkLateBeforeBaseline(ctx, nil, rows, nil, nil); err != nil {
		t.Fatalf("合法新卡入池后被冻结旧基线误判归属冲突锁死：%v", err)
	}

	// 随后云端出现同卡型无名 [?] 实例：因跨轮已发生合法卡池变更，禁止仅凭卡型名额盲停！
	writeCLIState(t, p, "sessions",
		"[old] old-ep | Hardware: T4 | Shape: STANDARD | Variant: GPU\n"+
			"[legit-card] endpoint-legit-card | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"+
			"[?] anon-mystery-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
	rows, err = p.sessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.checkLateBeforeBaseline(ctx, nil, rows, nil, nil); !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("卡池变更后遇到无名实例必须转交人工核对而非放行或盲停：%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(p.home, "late-stopped")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("卡池变更后竟盲停了无名实例！")
	}
}

// TestA45_1658_P1_8_ProxyBridgeCloseDoesNotPolluteLastDialError 验证 #1658-8 [P1]：
// Close() 取消在途拨号时，不得将 context.Canceled 反向写入 lastDialErr。
func TestA45_1658_P1_8_ProxyBridgeCloseDoesNotPolluteLastDialError(t *testing.T) {
	for _, reqLine := range []string{"CONNECT colab.research.google.com:443", "GET http://colab.research.google.com:80/"} {
		t.Run(reqLine, func(t *testing.T) {
			started := make(chan struct{})
			bridge, err := startCLIProxyBridge(func(ctx context.Context, _, _ string) (net.Conn, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			})
			if err != nil {
				t.Fatal(err)
			}
			conn, err := net.DialTimeout("tcp", bridge.listener.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_, _ = fmt.Fprintf(conn, "%s HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: %s\r\n\r\n", reqLine, bridge.expectedAuth)
			<-started
			_ = bridge.Close()
			if dialErr := bridge.LastDialError(); dialErr != nil {
				t.Fatalf("代理桥主动 Close 取消在途拨号后污染了 LastDialError：%v", dialErr)
			}
		})
	}
}

// TestA45_1658_P1_9_RunWithEnvDetectsDefaultAndEnvProxyErrors 验证 #1658-9 [P1]：
// 账号默认代理、环境代理与域名代理内部桥的断流/拨号错必须归类为 ErrCLIProxyFailed。
func TestA45_1658_P1_9_RunWithEnvDetectsDefaultAndEnvProxyErrors(t *testing.T) {
	t.Run("SetDefaultProxy_IP代理断流识别为ErrCLIProxyFailed", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "a45", "p1-9-proxy-errors")
		if err := p.SetDefaultProxy("http://198.51.100.10:8080"); err != nil {
			t.Fatal(err)
		}
		_, err := p.Sessions(t.Context())
		if !errors.Is(err, ErrCLIProxyFailed) {
			t.Fatalf("默认 IP 代理断流未识别为 ErrCLIProxyFailed：%v", err)
		}
	})

	t.Run("环境变量代理断流识别为ErrCLIProxyFailed", func(t *testing.T) {
		t.Setenv("HTTPS_PROXY", "http://198.51.100.11:8080")
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "a45", "p1-9-proxy-errors")
		_, err := p.Sessions(t.Context())
		if !errors.Is(err, ErrCLIProxyFailed) {
			t.Fatalf("环境变量代理断流未识别为 ErrCLIProxyFailed：%v", err)
		}
	})

	t.Run("域名默认代理内部桥拨号失败透传ErrCLIProxyFailed", func(t *testing.T) {
		// 构造一个立即拒绝连接的本地监听端口模拟故障上游代理。
		deadLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, deadPort, _ := net.SplitHostPort(deadLn.Addr().String())
		_ = deadLn.Close()

		restore := setProxyResolverForTest(&stubProxyResolver{
			records: map[string][]netip.Addr{"broken-proxy.test": {netip.MustParseAddr("127.0.0.1")}},
		})
		defer restore()

		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "a45", "p1-9-proxy-errors")
		writeCLIState(t, p, "dial-bridge", "1")
		if err := p.SetDefaultProxy("http://broken-proxy.test:" + deadPort); err != nil {
			t.Fatal(err)
		}
		_, err = p.Sessions(t.Context())
		if !errors.Is(err, ErrCLIProxyFailed) {
			t.Fatalf("域名默认代理内部桥拨号失败未被 runWithEnv 识别为 ErrCLIProxyFailed：%v", err)
		}
	})
}

// TestA45_1658_P2_10_FollowerValidatesDispatchBaseline 验证 #1658-10 [P2]：
// 并发批组 follower 开启持久复核时，必须校验本批已完成完整复核且自身基线匹配。
func TestA45_1658_P2_10_FollowerValidatesDispatchBaseline(t *testing.T) {
	t.Run("首路未开启持久复核时同伴要求复核必须返回ErrAllocationPreflight", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "late-guard", "yes")
		// 首路不带 RecordClaim 加入并占批（未封批）
		_, leaveLeader, err := p.joinWithReceipt(t.Context(), "leader-noreview", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer leaveLeader()

		recFollower := AllocationReceipt{ReviewRate: 0, RecordClaim: func(string, string) error { return nil }}
		_, leaveFollower, err := p.joinWithReceipt(t.Context(), "follower-review", nil, &recFollower)
		if leaveFollower != nil {
			leaveFollower()
		}
		if !errors.Is(err, ErrAllocationPreflight) {
			t.Fatalf("首路未做完整复核时，开启复核的 follower 必须返回 ErrAllocationPreflight，实际：%v", err)
		}
	})

	t.Run("同伴携带不匹配基线快照必须返回ErrAllocationPreflight", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "late-guard", "yes")
		recLeader := AllocationReceipt{ReviewRate: 0, RecordClaim: func(string, string) error { return nil }}
		_, leaveLeader, err := p.joinWithReceipt(t.Context(), "leader-match", nil, &recLeader)
		if err != nil {
			t.Fatal(err)
		}
		defer leaveLeader()

		recMismatch := AllocationReceipt{
			ReviewEndpoints: []string{"ep-missing"},
			ReviewRate:      12.35,
			RecordClaim:     func(string, string) error { return nil },
		}
		_, leaveFollower, err := p.joinWithReceipt(t.Context(), "follower-mismatch", nil, &recMismatch)
		if leaveFollower != nil {
			leaveFollower()
		}
		if !errors.Is(err, ErrAllocationPreflight) {
			t.Fatalf("基线不匹配的 follower 必须返回 ErrAllocationPreflight，实际：%v", err)
		}
	})
}

// TestA45_1658_P2_11_LateGuardMutexAndTimeoutRecheckPositiveGap 验证 #1658-11 [P2]：
// 放宽超时复核预算、采样间保持最小正间隔以及 cliLateGuard 并发安全。
func TestA45_1658_P2_11_LateGuardMutexAndTimeoutRecheckPositiveGap(t *testing.T) {
	if cliTimeoutRecheckBudget < 60*time.Second+11*cliReadWindow {
		t.Fatalf("cliTimeoutRecheckBudget 过紧：%v < %v", cliTimeoutRecheckBudget, 60*time.Second+11*cliReadWindow)
	}

	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "a45", "p2-11-slow-timeout-recheck")
	r := cliRecheckReader{profile: p, routes: []cliReadRoute{{}}}
	before := &cliBillingBaseline{known: map[string]string{}, rate: 0}
	const interval = 50 * time.Millisecond
	_, idle, err := r.checkTimeout(t.Context(), nil, before, interval)
	if err != nil || !idle {
		t.Fatalf("慢速采样下 checkTimeout 应正常完成：idle=%v err=%v", idle, err)
	}
	rawStamps, err := os.ReadFile(filepath.Join(p.home, "session-stamps"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawStamps)), "\n")
	if len(lines) != 3 {
		t.Fatalf("预期 3 次后续采样，实际 %d", len(lines))
	}
	var prev int64
	for i, ln := range lines {
		var ts int64
		if _, scanErr := fmt.Sscanf(ln, "%d", &ts); scanErr != nil {
			t.Fatal(scanErr)
		}
		if i > 0 {
			gap := time.Duration(ts - prev)
			if gap < 15*time.Millisecond {
				t.Fatalf("单轮耗时超出采样间隔后，后续采样退化为近零间隔连发：gap=%v", gap)
			}
		}
		prev = ts
	}

	// 并发读写 cliLateGuard（在 -race 下验证无数据竞态）。
	ctx := WithCLIAllocationTracking(t.Context())
	guard := p.lateGuard(ctx)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			guard.remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{fmt.Sprintf("race-%d", idx): "G4"})
			_ = guard.hasPending()
			_, _ = guard.candidates(nil)
		}(i)
	}
	wg.Wait()
}

// TestA45_1649_P1_1_Strict4xxAndPublicListRejects206AndNull 验证 #1649-1 [P1]：
// 创建 POST 遇 206/302/408 不得豁免云端核对与补释，公开清单拒绝 206 与 null。
func TestA45_1649_P1_1_Strict4xxAndPublicListRejects206AndNull(t *testing.T) {
	for _, status := range []int{http.StatusPartialContent, http.StatusFound, http.StatusRequestTimeout} {
		t.Run(fmt.Sprintf("旧网页POST_%d不豁免待核对", status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(")]}'\n{\"acc\":\"T4\",\"token\":\"fake-xsrf\",\"variant\":\"GPU\"}"))
					return
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"message":"partial or redirect or timeout"}}`))
			}))
			defer srv.Close()
			c, err := NewClient(ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Assign(t.Context(), "fake-tok", AssignOptions{Accelerator: "T4"})
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("旧接口 POST 收到 %d 必须返回 ErrRuntimeCleanupUnconfirmed，实际：%v", status, err)
			}
		})

		t.Run(fmt.Sprintf("公开接口POST_%d不豁免待核对与补释", status), func(t *testing.T) {
			var deleted atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v1beta/runtimespecs":
					_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":{"code":408,"status":"ABORTED","message":"ambiguous"}}`))
				case r.Method == http.MethodDelete:
					deleted.Add(1)
					_, _ = w.Write([]byte(`{}`))
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND"}}`))
				}
			}))
			defer srv.Close()
			c, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			// 复核模式必须返回 ErrRuntimeCleanupUnconfirmed
			rec := AllocationReceipt{RecordClaim: func(string, string) error { return nil }}
			_, err = c.Assign(t.Context(), "fake-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("公开接口复核模式 POST 收到 %d 必须返回 ErrRuntimeCleanupUnconfirmed，实际：%v", status, err)
			}
			// 非复核模式必须触发 abandonPublicCreate（发起 DELETE 补释）
			_, err = c.Assign(t.Context(), "fake-tok", AssignOptions{Accelerator: "T4"})
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || deleted.Load() < 1 {
				t.Fatalf("公开接口非复核模式 POST 收到 %d 必须触发补释并返回待核对：deleted=%d err=%v", status, deleted.Load(), err)
			}
		})
	}

	// 公开清单拒绝 206、顶层 null、runtimes 为 null 以及空数组中的 null 项。
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"206部分内容", http.StatusPartialContent, `{"runtimes":[]}`},
		{"顶层null", http.StatusOK, `null`},
		{"runtimes为null", http.StatusOK, `{"runtimes":null}`},
		{"runtimes含null元素", http.StatusOK, `{"runtimes":[null]}`},
	} {
		t.Run("公开清单_"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			if list, err := c.ListAssignments(t.Context(), "fake-tok"); err == nil || list != nil {
				t.Fatalf("公开清单遇 %s 必须报错拒绝，实际 list=%v err=%v", tc.name, list, err)
			}
		})
	}
}

// TestA45_1649_P1_2_PublicErrorUnstructuredFallbackAndIncompleteReceipt 验证 #1649-2 [P1]：
// 公开接口非结构化错误体回退原始正文保留地区/账单分类，且 POST 遇非结构化正文不置 HTTPComplete=true。
func TestA45_1649_P1_2_PublicErrorUnstructuredFallbackAndIncompleteReceipt(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want error
	}{
		{"HTML地区受限", `<html><body>Sorry, Colab is not available in your country.</body></html>`, ErrGeoRestricted},
		{"HTML账单风控", `<html><body>Your account suspended due to billing issue.</body></html>`, ErrBillingRestricted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			// 订阅档位已改为可选探测（S53 P1-22），地区与账单拒绝由必经的实例清单请求暴露。
			_, err = c.ListAssignments(t.Context(), "fake-tok")
			if !errors.Is(err, tc.want) {
				t.Fatalf("公开接口非结构化 403 未回退正文准确分类：want=%v got=%v", tc.want, err)
			}
		})
	}

	// POST /v1beta/runtimes 遇代理返回 HTML 403/503：HTTPComplete 必须为 false，且强制进入待核对。
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("POST非结构化HTML_%d不置HTTPComplete", status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1beta/runtimespecs" {
					_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
					return
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `<html><body>Proxy Gateway Blocked</body></html>`)
			}))
			defer srv.Close()
			c, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			rec := AllocationReceipt{RecordClaim: func(string, string) error { return nil }}
			_, err = c.Assign(t.Context(), "fake-tok", AssignOptions{Accelerator: "T4", Receipt: &rec})
			if rec.HTTPComplete {
				t.Fatalf("非结构化 HTML %d 错误体绝不可置 HTTPComplete=true", status)
			}
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("非结构化 HTML %d 必须强制进入待核对，实际：%v", status, err)
			}
		})
	}
}

// TestA45_1649_P1_3_LookupNotebookAssignmentAcceleratorAndVariant 验证 #1649-3 [P1]：
// LookupNotebookAssignment 优先取 accelerator 再回退 acc，并按加速器推导 variant。
func TestA45_1649_P1_3_LookupNotebookAssignmentAcceleratorAndVariant(t *testing.T) {
	nbh := GenerateNotebookHash()
	var gotVariant, gotAccel string
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVariant = r.URL.Query().Get("variant")
		gotAccel = r.URL.Query().Get("accelerator")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c, err := NewClient(ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 服务端返回已分配标准字段 accelerator="A100"
	body = fmt.Sprintf(")]}'\n{\"nbh\":%q,\"endpoint\":\"m-s-a100\",\"accelerator\":\"A100\"}", nbh)
	item, err := c.LookupNotebookAssignment(t.Context(), "fake-tok", nbh, "A100")
	if err != nil || item == nil || item.Accelerator != "A100" || gotVariant != "GPU" || gotAccel != "A100" {
		t.Fatalf("未能读取 accelerator 字段或查询参数异常：item=%+v variant=%q accel=%q err=%v", item, gotVariant, gotAccel, err)
	}

	// 2. 回退旧字段 acc="L4"
	body = fmt.Sprintf(")]}'\n{\"nbh\":%q,\"endpoint\":\"m-s-l4\",\"acc\":\"L4\"}", nbh)
	item, err = c.LookupNotebookAssignment(t.Context(), "fake-tok", nbh, "L4")
	if err != nil || item == nil || item.Accelerator != "L4" {
		t.Fatalf("acc 回退失败：item=%+v err=%v", item, err)
	}

	// 3. accel="NONE" 时按 client.go 规则发送 variant=DEFAULT 且不传 accelerator
	body = fmt.Sprintf(")]}'\n{\"nbh\":%q,\"endpoint\":\"m-s-cpu\",\"accelerator\":\"NONE\"}", nbh)
	item, err = c.LookupNotebookAssignment(t.Context(), "fake-tok", nbh, "NONE")
	if err != nil || item == nil || gotVariant != "DEFAULT" || gotAccel != "" {
		t.Fatalf("NONE 推导 variant 失败：variant=%q accel=%q err=%v", gotVariant, gotAccel, err)
	}
}

// TestA45_1649_P1_4_ProxyURLParseNoCredLeakPublicNetRedactAndRedactSecrets 验证 #1649-4 [P1]：
// 代理 URL 解析错剥离明文账密，公开接口网络错脱敏，RedactSecrets 补齐漏网规则。
func TestA45_1649_P1_4_ProxyURLParseNoCredLeakPublicNetRedactAndRedactSecrets(t *testing.T) {
	// 1. 畸形带账密代理（密码含斜杠与非法百分号转义）不得在解析报错中泄露账密。
	badProxies := []string{
		"http://fakeuser:My/Secret%ZZ@198.51.100.1:8080",
		"http://fakeuser:SuperSecretPass@198.51.100.1:badport",
	}
	for _, raw := range badProxies {
		_, _, _, err := parseAndValidateOutboundProxyURL(raw)
		if err == nil {
			t.Fatalf("畸形代理 %q 必须报错", raw)
		}
		if strings.Contains(err.Error(), "fakeuser") || strings.Contains(err.Error(), "Secret") {
			t.Fatalf("代理 URL 解析报错泄露明文账密：%s", err.Error())
		}
	}

	// 2. 公开接口网络错必须脱敏（保留 context.Canceled）。
	hc := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Context().Err() != nil {
			return nil, r.Context().Err()
		}
		return nil, errors.New("proxyconnect tcp: http://fakeu:FAKEPASS99@198.51.100.2:8080 Bearer FAKE_BEARER_888 failed")
	})}
	c, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: "https://colaboratory.googleapis.com", HTTPClient: hc})
	if err != nil {
		t.Fatal(err)
	}
	// 订阅档位已改为可选探测（S53 P1-22），这里用必经的实例清单请求核对公开接口错误脱敏。
	_, err = c.ListAssignments(t.Context(), "fake-tok")
	if err == nil || strings.Contains(err.Error(), "FAKEPASS99") || strings.Contains(err.Error(), "FAKE_BEARER_888") {
		t.Fatalf("公开接口网络错未脱敏：%v", err)
	}
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.ListAssignments(cancelCtx, "fake-tok"); !errors.Is(err, context.Canceled) {
		t.Fatalf("公开接口网络取消未保留 context.Canceled：%v", err)
	}

	// 3. RedactSecrets 补齐 Basic、GOCSPX-、client_secret/code、X-Goog-Colab-Token 与多段点号 ya29.。
	raw := strings.Join([]string{
		"Proxy-Authorization: Basic ZmFrZXVzZXI6ZmFrZXBhc3M=",
		"oauth secret GOCSPX-FAKE_CLIENT_SECRET_ABC",
		"form client_secret=FAKE_FORM_SEC&code=4/0AF_FAKE_AUTH_CODE&grant_type=authorization_code",
		"header X-Goog-Colab-Token: FAKE_XSRF_HEADER_VAL",
		"dotted token ya29.FAKE_TEST_ONLY.SECOND_PART.THIRD_PART done",
	}, " | ")
	got := RedactSecrets(raw)
	for _, leaked := range []string{
		"ZmFrZXVzZXI6ZmFrZXBhc3M=",
		"FAKE_CLIENT_SECRET_ABC",
		"FAKE_FORM_SEC",
		"0AF_FAKE_AUTH_CODE",
		"FAKE_XSRF_HEADER_VAL",
		"SECOND_PART",
		"THIRD_PART",
	} {
		if strings.Contains(got, leaked) {
			t.Errorf("RedactSecrets 漏网敏感凭据 %q，输出=%q", leaked, got)
		}
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestA45_1649_P1_5_OpenPublicCLITunnelPinsProxyAndChecksCmdErr 验证 #1649-5 [P1]：
// openPublicCLITunnel 固定已读 IP 代理防止并发降级，并校验 cliCmd.Err 且同步回收内部代理桥。
func TestA45_1649_P1_5_OpenPublicCLITunnelPinsProxyAndChecksCmdErr(t *testing.T) {
	t.Run("默认IP代理注入extraEnv后并发清空默认代理不得降级直连", func(t *testing.T) {
		t.Setenv("HTTPS_PROXY", "")
		t.Setenv("HTTP_PROXY", "")
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sessions", "[qa-owned] owned-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
		writeCLIState(t, p, "a45", "p1-5-tunnel-env-capture")
		const wantProxy = "http://198.51.100.77:8888"
		if err := p.SetDefaultProxy(wantProxy); err != nil {
			t.Fatal(err)
		}
		prevHook := beforePublicCLITunnelCommand
		beforePublicCLITunnelCommand = func() { _ = p.SetDefaultProxy("") }
		t.Cleanup(func() { beforePublicCLITunnelCommand = prevHook })

		_, err := openPublicCLITunnel(t.Context(), TunnelConnectOptions{
			NodeID:         "n-pin",
			RuntimeID:      "owned-ep",
			CLIProfile:     p,
			CLISessionName: "qa-owned",
		})
		if !errors.Is(err, ErrTunnelAuth) {
			t.Fatalf("预期子进程走到测试 401 退出点，实际：%v", err)
		}
		gotProxy, readErr := os.ReadFile(filepath.Join(p.home, "captured-https-proxy"))
		if readErr != nil || string(gotProxy) != wantProxy {
			t.Fatalf("并发清空默认代理后子进程被静默降级直连：got=%q want=%q err=%v", string(gotProxy), wantProxy, readErr)
		}
	})

	t.Run("并发期间默认代理失效时立即返回安全错而非笼统启动失败", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sessions", "[qa-owned] owned-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
		prevHook := beforePublicCLITunnelCommand
		beforePublicCLITunnelCommand = func() { _ = p.SetDefaultProxy("http://169.254.169.254:80") }
		t.Cleanup(func() { beforePublicCLITunnelCommand = prevHook })

		_, err := openPublicCLITunnel(t.Context(), TunnelConnectOptions{
			NodeID:         "n-err",
			RuntimeID:      "owned-ep",
			CLIProfile:     p,
			CLISessionName: "qa-owned",
		})
		if !errors.Is(err, ErrProxyAddressBlocked) {
			t.Fatalf("并发命中黑名单代理时应立即返回 ErrProxyAddressBlocked，不得被吞为笼统启动错，实际：%v", err)
		}
	})

	t.Run("并发期间切为域名代理时内部桥在握手失败后同步关闭不残留监听", func(t *testing.T) {
		restore := setProxyResolverForTest(&stubProxyResolver{
			records: map[string][]netip.Addr{"tunnel-domain.test": {netip.MustParseAddr("198.51.100.88")}},
		})
		defer restore()
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sessions", "[qa-owned] owned-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
		writeCLIState(t, p, "a45", "p1-5-tunnel-env-capture")
		prevHook := beforePublicCLITunnelCommand
		beforePublicCLITunnelCommand = func() { _ = p.SetDefaultProxy("http://tunnel-domain.test:9010") }
		t.Cleanup(func() { beforePublicCLITunnelCommand = prevHook })

		_, err := openPublicCLITunnel(t.Context(), TunnelConnectOptions{
			NodeID:         "n-bridge",
			RuntimeID:      "owned-ep",
			CLIProfile:     p,
			CLISessionName: "qa-owned",
		})
		if !errors.Is(err, ErrTunnelAuth) {
			t.Fatalf("预期子进程走到测试 401 退出点，实际：%v", err)
		}
		gotProxy, readErr := os.ReadFile(filepath.Join(p.home, "captured-https-proxy"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		pu, parseErr := url.Parse(strings.TrimSpace(string(gotProxy)))
		if parseErr != nil || !strings.HasPrefix(pu.Host, "127.0.0.1:") {
			t.Fatalf("未启动内部域名代理桥：%q", string(gotProxy))
		}
		if c, dErr := net.DialTimeout("tcp", pu.Host, 300*time.Millisecond); dErr == nil {
			_ = c.Close()
			t.Fatalf("openPublicCLITunnel 失败返回后，内部代理桥 %s 仍在监听未同步回收", pu.Host)
		}
	})
}

// TestA45_1649_P2_6_TunnelTempHTTPClientCloseIdleAndPublicDeleteEOF 验证 #1649-6 [P2]：
// 隧道临时 HTTP 客户端握手失败立即清理空闲连接，公开接口删除调用校验完整 EOF。
func TestA45_1649_P2_6_TunnelTempHTTPClientCloseIdleAndPublicDeleteEOF(t *testing.T) {
	// 1. 隧道临时 HTTP 客户端遇 401 握手失败后必须关闭空闲连接池。
	// 先创建未启动测试服务器并配置 ConnState 回调，再调用 Start 避免与服务协程产生数据竞态。
	closedCh := make(chan struct{}, 2)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "12")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "unauthorized")
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closedCh <- struct{}{}:
			default:
			}
		}
	}
	srv.Start()
	defer srv.Close()

	_, err := openNodeTunnel(t.Context(), TunnelConnectOptions{
		NodeID:           "n-idle",
		ProxyURL:         srv.URL,
		ProxyToken:       "fake-expired",
		HandshakeTimeout: 3 * time.Second,
	})
	if !errors.Is(err, ErrTunnelAuth) {
		t.Fatalf("预期返回 ErrTunnelAuth，实际：%v", err)
	}
	select {
	case <-closedCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("临时 HTTP 客户端握手失败后未调用 CloseIdleConnections，空闲 TCP 连接残留")
	}

	// 2. publicDelete 收到 200 但正文未达 Content-Length 即断流，必须报错。
	truncSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("不支持 Hijacker")
			return
		}
		conn, buf, hjErr := hj.Hijack()
		if hjErr != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 50\r\n\r\npartial")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer truncSrv.Close()
	c, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: truncSrv.URL, HTTPClient: truncSrv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Unassign(t.Context(), "fake-tok", "rt-trunc"); err == nil {
		t.Fatal("publicDelete 在 200 响应头后断流（未读至 EOF）竟返回成功")
	}
}

// TestA45_1649_P2_7_DriveMountSplitStreamsLineTerminatedURLAndWait 验证 #1649-7 [P2]：
// 云盘挂载分流 stdout/stderr、等待换行/空白完整提取授权链接并剥离尾部标点，且无效链接分支等待子进程退出。
func TestA45_1649_P2_7_DriveMountSplitStreamsLineTerminatedURLAndWait(t *testing.T) {
	t.Run("分块写入且stderr插花时不截断授权链接并剥离尾部标点", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "a45", "p2-7-drive-chunked")
		m, err := p.StartDriveMount("drive-ok", "/content/drive")
		if err != nil {
			t.Fatalf("启动云盘挂载失败：%v", err)
		}
		defer m.Close()
		const want = "https://accounts.google.com/o/oauth2/v2/auth?client_id=fake-part1&scope=drive&state=fake-part2"
		if m.AuthURL != want {
			t.Fatalf("授权链接被提前截断或混入标点/stderr：got=%q want=%q", m.AuthURL, want)
		}
		if err := m.Continue(3 * time.Second); err != nil {
			t.Fatalf("确认挂载失败：%v", err)
		}
	})

	t.Run("无效授权链接分支必须等待子进程与代理桥回收完成后再返回", func(t *testing.T) {
		restore := setProxyResolverForTest(&stubProxyResolver{
			records: map[string][]netip.Addr{"drive-proxy.test": {netip.MustParseAddr("198.51.100.66")}},
		})
		defer restore()
		p := fixtureCLIProfile(t)
		if err := p.SetDefaultProxy("http://drive-proxy.test:9010"); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "a45", "p2-7-drive-invalid-slow-exit")
		_, err := p.StartDriveMount("drive-bad", "/content/drive")
		if err == nil {
			t.Fatal("含 fragment 的无效授权链接必须报错")
		}
		childAddr, readErr := os.ReadFile(filepath.Join(p.home, "drive-child-addr"))
		if readErr != nil || strings.TrimSpace(string(childAddr)) == "" {
			t.Fatalf("未记录子进程监听地址：%v", readErr)
		}
		if c, dErr := net.DialTimeout("tcp", strings.TrimSpace(string(childAddr)), 200*time.Millisecond); dErr == nil {
			_ = c.Close()
			t.Fatalf("无效授权链接返回后子进程端口 %s 仍在监听，说明未等待 <-m.done", string(childAddr))
		}
		proxyRaw, pReadErr := os.ReadFile(filepath.Join(p.home, "drive-proxy-env"))
		if pReadErr != nil {
			t.Fatal(pReadErr)
		}
		if pu, pErr := url.Parse(strings.TrimSpace(string(proxyRaw))); pErr == nil && strings.HasPrefix(pu.Host, "127.0.0.1:") {
			if c, dErr := net.DialTimeout("tcp", pu.Host, 200*time.Millisecond); dErr == nil {
				_ = c.Close()
				t.Fatalf("无效授权链接返回后内部代理桥 %s 仍在监听", pu.Host)
			}
		}
	})
}

// TestA45_1649_P2_8_IPv6ZoneDoesNotBypassBlocklist 验证 #1649-8 [P2]：
// 带 IPv6 区域标识（Zone）的受限地址绝不能绕过代理与 SSH 地址前缀黑名单。
func TestA45_1649_P2_8_IPv6ZoneDoesNotBypassBlocklist(t *testing.T) {
	blocked := []string{
		"fd00:ec2::254%eth0",
		"64:ff9b::169.254.169.254%eth0",
		"2002:a9fe:a9fe::1%lo0",
		"2001:0:4136:e378:8000:63bf:3fff:fdd2%eth0",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		if err := validateOutboundProxyAddrAllowed(addr); !errors.Is(err, ErrProxyAddressBlocked) {
			t.Errorf("带 Zone 地址 %s 绕过了代理前缀黑名单：%v", raw, err)
		}
		if err := validateSSHAddrAllowed(addr, false); err == nil {
			t.Errorf("带 Zone 地址 %s 绕过了 SSH 前缀黑名单", raw)
		}
	}
}
