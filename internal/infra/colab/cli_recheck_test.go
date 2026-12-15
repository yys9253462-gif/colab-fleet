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
	"testing"
	"time"
)

func lenMustRead(dir, name string) int {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return len(b)
}

// 仅在 CLI 子进程替身中模拟同一出口的回执，记录命令种类，不记录参数。
func runRecheckTestCommand(dir, mode, verb string) (int, bool) {
	preflight := verb == "sessions" || verb == "usage" && lenMustRead(dir, "recheck-usage") == 0
	if mode != "direct-late" && !(strings.HasPrefix(mode, "six") && preflight) && !strings.Contains(os.Getenv("HTTPS_PROXY"), "127.0.0.1:") {
		return 3, true
	}
	path := filepath.Join(dir, "recheck-"+verb)
	body, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(body, 'x'), 0600); err != nil {
		return 3, true
	}
	if mode == "six-fallback" && ((verb != "sessions" && verb != "usage") || len(body) > 0) {
		probe := filepath.Join(dir, "recheck-probe")
		if os.WriteFile(probe, nil, 0600) != nil {
			return 4, true
		}
		if runProfileCLIProxyNewFixture(probe, "probe", "G4") != 0 {
			return 1, true
		}
	}
	if mode == "slow" && (verb == "sessions" || verb == "usage" || verb == "whoami") {
		time.Sleep(2 * time.Second)
	}
	switch verb {
	case "sessions":
		// 首次读取是批组预检，第二次是申请刚断开时的空快照。
		if len(body) >= 2 {
			switch mode {
			case "direct-late":
				fmt.Println("[late-direct] direct-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU")
				return 0, true
			case "mixed":
				fmt.Println("[parallel-broken-proxy] late-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU")
				fmt.Println("[?] mystery-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU")
				return 0, true
			case "late":
				fmt.Println("[parallel-broken-proxy] late-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU")
				return 0, true
			case "foreign":
				fmt.Println("[?] mystery-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU")
				return 0, true
			case "broken":
				fmt.Println("invalid")
				return 0, true
			}
		}
	case "whoami":
		if mode == "changed" {
			fmt.Println("Email: changed@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory")
			return 0, true
		}
	case "usage":
		count, rate := 0, "0.00"
		if mode == "active" || mode == "existing" || mode == "rate-drift" || mode == "transient" && len(body) == 1 {
			count = 1
		}
		if mode == "existing" || mode == "rate-drift" {
			rate = "1.96"
		}
		if mode == "billing" || mode == "rate-drift" && len(body) == 1 {
			rate = "12.35"
		}
		if mode == "missing" {
			return 1, true
		}
		fmt.Printf("Current balance: 20.00 compute units\nUsage rate: %s/hr\nActive assignments: %d\n", rate, count)
		return 0, true
	}
	return 0, false
}

func TestR34ConcurrentProxyRecovery(t *testing.T) {
	for _, mode := range []string{"idle", "late", "active", "billing", "changed", "foreign", "broken", "missing", "noIdentity"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			p := fixtureCLIProfile(t)
			if mode != "noIdentity" {
				if _, err := p.WhoAmI(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			writeCLIState(t, p, "recheck", mode)
			dial := func(context.Context, string, string) (net.Conn, error) {
				local, remote := net.Pipe()
				go func() { defer remote.Close(); _, _ = bufio.NewReader(remote).ReadString('\n') }()
				return local, nil
			}
			var receipt AllocationReceipt
			got, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-broken-proxy", "G4", false, dial, &receipt)
			times := func(verb string) int { b, _ := os.ReadFile(filepath.Join(p.home, "recheck-"+verb)); return len(b) }
			if times("new") != 1 || !receipt.Started || receipt.HTTPStatus != 0 || times("stop") != 0 {
				t.Fatal("重复申请、误停或虚报了 HTTP 回执")
			}
			switch mode {
			case "idle":
				if got != nil || !errors.Is(err, ErrCLIProxyFailed) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrNoCapacity) || times("usage") != 4 || times("sessions") != 4 {
					t.Fatalf("账号连续空闲时应只隔离异常出口，清单=%d 用量=%d 错误=%v", times("sessions"), times("usage"), err)
				}
			case "late":
				if err != nil || got == nil || got.Endpoint != "late-ep" {
					t.Fatalf("未取回延迟可见的本次回执 %v", err)
				}
			default:
				if got != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrCLIProxyFailed) {
					t.Fatalf("证据不足时误继续 %v", err)
				}
				if mode == "foreign" && !strings.Contains(err.Error(), "无法归属") {
					t.Fatal("漏报延迟出现的无主实例")
				}
			}
		})
	}
}

// 六条申请全部到达后才放行。五路给出明确 503，最后一路在发送后断线。
func runSixWayRecheck(dir, path, name, accelerator string) int {
	if os.WriteFile(filepath.Join(dir, name+".sent"), nil, 0600) != nil {
		return 2
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		hits, _ := filepath.Glob(filepath.Join(dir, "*.sent"))
		if len(hits) == 6 {
			break
		}
		if time.Now().After(deadline) {
			return 2
		}
		time.Sleep(10 * time.Millisecond)
	}
	mode, _ := os.ReadFile(filepath.Join(dir, "fixture-recheck"))
	if string(mode) == "six-limit" && name == "jp-proxy" {
		fmt.Fprintln(os.Stderr, "ColabRequestError: Failed to issue request POST https://colab.research.google.com/tun/m/assign: Too Many Requests")
		return 1
	}
	if name == "kr-proxy" && string(mode) == "six-timeout" {
		fmt.Fprintln(os.Stderr, "[colab] Allocation request for G4 GPU timed out.")
		return 1
	}
	if name == "kr-proxy" {
		return runProfileCLIProxyNewFixture(path, name, accelerator)
	}
	fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. wait and retry.")
	return 1
}

func TestR34SixRoutesNoDuplicateAllocation(t *testing.T) {
	testSixRoutes(t, "six")
}
func TestSixRoutesTimeoutConfirmsNoAllocation(t *testing.T) {
	t.Parallel()
	testSixRoutes(t, "six-timeout")
}
func testSixRoutes(t *testing.T, mode string) {
	start := time.Now()
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "recheck", mode)
	type result struct {
		name    string
		err     error
		receipt AllocationReceipt
	}
	done := make(chan result, 6)
	for _, name := range []string{"kr-proxy", "jp-proxy", "us-proxy", "se-proxy", "sg-proxy", "local"} {
		go func() {
			r := result{name: name}
			var dial DialContextFunc
			if name != "local" {
				dial = func(context.Context, string, string) (net.Conn, error) {
					a, b := net.Pipe()
					go func() { defer b.Close(); _, _ = bufio.NewReader(b).ReadString('\n') }()
					return a, nil
				}
			}
			_, r.err = p.AllocateConcurrentWithReceipt(t.Context(), name, "G4", false, dial, &r.receipt)
			done <- r
		}()
	}
	rejected := 0
	for range 6 {
		r := <-done
		if mode == "six-timeout" && r.receipt.StopRetry {
			t.Errorf("%s 误停同批申请", r.name)
		}
		if r.name == "kr-proxy" && mode == "six-timeout" {
			if !errors.Is(r.err, ErrNoCapacity) || errors.Is(r.err, ErrRuntimeCleanupUnconfirmed) || r.receipt.HTTPStatus != 0 {
				t.Errorf("超时复核后未恢复换档，待核对=%v 无库存=%v", errors.Is(r.err, ErrRuntimeCleanupUnconfirmed), errors.Is(r.err, ErrNoCapacity))
			}
		} else if r.name == "kr-proxy" {
			if !errors.Is(r.err, ErrCLIProxyIdle) || r.receipt.HTTPStatus != 0 {
				t.Errorf("中断出口应独立复核：%v", r.err)
			}
		} else if errors.Is(r.err, ErrNoCapacity) && r.receipt.HTTPStatus == 503 {
			rejected++
		} else {
			t.Errorf("无库存回执丢失 %s %v", r.name, r.err)
		}
	}
	if mode == "six-timeout" {
		reads, bills := lenMustRead(p.home, "recheck-sessions"), lenMustRead(p.home, "recheck-usage")
		if reads < 4 || bills < 4 || time.Since(start) < 60*time.Second || lenMustRead(p.home, "recheck-stop") != 0 {
			t.Errorf("未完整比对申请前后清单和用量，清单 %d 次，用量 %d 次", reads, bills)
		}
	}
	if rejected != 5 {
		t.Fatalf("明确无库存数 %d", rejected)
	}
}

func TestR34CancelledPeerOnlyConfirmedWinnerRemains(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(fmt.Sprint(extra), func(t *testing.T) {
			t.Parallel()
			p := fixtureCLIProfile(t)
			if _, err := p.WhoAmI(t.Context()); err != nil {
				t.Fatal(err)
			}
			group, leave, err := p.joinAllocations(t.Context(), "mine", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer leave()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := p.AllocateConcurrentWithReceipt(ctx, "parallel-deadline", "G4", false, func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("模拟清单不联网")
				}, nil)
				done <- err
			}()
			awaitSignal(t, func() bool { _, err := os.Stat(filepath.Join(p.home, "parallel-deadline.started")); return err == nil })
			if _, err := group.accept("mine", CLIListedSession{Name: "mine", Endpoint: "won-ep", Accelerator: "G4"}, nil); err != nil {
				t.Fatal(err)
			}
			rows := "[mine] won-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"
			if extra {
				rows += "[?] mystery-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"
			}
			writeCLIState(t, p, "sessions", rows)
			cancel()
			leave()
			err = <-done
			if extra {
				if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
					t.Fatal("不能忽略未归属的额外实例")
				}
			} else if !errors.Is(err, context.Canceled) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("清单中仅有本批胜出卡，取消回执不应报清理失败：%v", err)
			}
		})
	}
}

func TestDirectCLITimeoutRecoversDelayedSession(t *testing.T) {
	t.Parallel()
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "recheck", "direct-late")
	writeCLIState(t, p, "read-timeout", "new")
	got, err := p.Allocate(t.Context(), "late-direct", "G4", false)
	if err != nil || got == nil || got.Endpoint != "direct-ep" {
		t.Fatalf("单路超时未取回迟到的本次会话，读取清单 %d 次", lenMustRead(p.home, "recheck-sessions"))
	}
}

func TestCLITimeoutRejectsContradictoryObservations(t *testing.T) {
	for _, mode := range []string{"existing", "rate-drift", "transient", "changed", "missing", "foreign", "late"} {
		t.Run(mode, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			if _, err := p.WhoAmI(t.Context()); err != nil {
				t.Fatal(err)
			}
			if mode == "existing" || mode == "rate-drift" {
				writeCLIState(t, p, "sessions", "[old] old-ep | Hardware: T4 | Shape: STANDARD | Variant: GPU")
			}
			writeCLIState(t, p, "recheck", mode)
			r := cliRecheckReader{profile: p, routes: []cliReadRoute{{dial: r35DropReply}}}
			start, err := r.sessions(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			before := r.billingBaseline(t.Context(), start)
			if mode == "missing" {
				if before != nil {
					t.Fatal("用量不可读不应生成基线")
				}
				return
			}
			if before == nil {
				t.Fatal("未取得测试基线")
			}
			first, err := r.sessions(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			seen, idle, err := r.checkTimeout(t.Context(), first, before, 0)
			if mode == "existing" {
				if !idle || err != nil {
					t.Fatalf("已有同一会话、计费未变应能确认无新分配 %v", err)
				}
				return
			}
			if idle || err == nil {
				t.Fatal("用量、清单或身份存在冲突时不可继续申请")
			}
			if (mode == "late" || mode == "foreign") && len(seen) != 1 {
				t.Fatal("应保留迟到会话归属线索")
			}
		})
	}
}
