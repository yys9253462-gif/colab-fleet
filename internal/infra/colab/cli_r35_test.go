package colab

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestR35SixRoutesWithRateLimit(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "recheck", "six-limit")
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
		if r.name != "jp-proxy" && !r.receipt.StopRetry {
			t.Errorf("同批限流后仍允许换档或热切：%s", r.name)
		}
		if r.name == "kr-proxy" {
			if !errors.Is(r.err, ErrCLIProxyIdle) || r.receipt.HTTPStatus != 0 {
				t.Errorf("中断出口应独立复核：%v", r.err)
			}
		} else if r.name == "jp-proxy" {
			if !errors.Is(r.err, ErrRateLimit) || r.receipt.HTTPStatus != 429 {
				t.Error("限流状态丢失")
			}
		} else if errors.Is(r.err, ErrNoCapacity) && r.receipt.HTTPStatus == 503 {
			rejected++
		} else {
			t.Errorf("无库存回执丢失 %s %v", r.name, r.err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(p.home, "recheck-usage")); len(got) != 3 {
		t.Errorf("4*503 + 429 + 断线，复核次数 %d，期望 3", len(got))
	}
	if rejected != 4 {
		t.Fatalf("明确无库存数 %d", rejected)
	}
}

func r35DropReply(context.Context, string, string) (net.Conn, error) {
	a, b := net.Pipe()
	go func() { defer b.Close(); _, _ = bufio.NewReader(b).ReadString('\n') }()
	return a, nil
}

func TestR35ReadOnlyRecheck(t *testing.T) {
	for _, mode := range []string{"slow", "single", "preflight-exit", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			p := fixtureCLIProfile(t)
			if _, err := p.WhoAmI(t.Context()); err != nil {
				t.Fatal(err)
			}
			writeCLIState(t, p, "recheck", mode)
			allocate := p.AllocateConcurrentWithReceipt
			if mode == "single" {
				allocate = p.AllocateViaProxyWithReceipt
			}
			if mode == "preflight-exit" {
				_, leave, err := p.joinAllocations(t.Context(), "unsent", r35DropReply)
				if err != nil {
					t.Fatal(err)
				}
				defer leave()
				go func() {
					defer leave()
					until := time.Now().Add(4 * time.Second)
					for time.Now().Before(until) {
						cliAllocations.Lock()
						g := cliAllocations.byHome[p.home]
						joined := g != nil && g.active == 2
						cliAllocations.Unlock()
						if joined || g == nil {
							return
						}
						time.Sleep(time.Millisecond)
					}
				}()
			}
			var rec AllocationReceipt
			got, err := allocate(t.Context(), "parallel-broken-proxy", "G4", false, r35DropReply, &rec)
			times := func(verb string) int { b, _ := os.ReadFile(filepath.Join(p.home, "recheck-"+verb)); return len(b) }
			if times("new") != 1 || !rec.Started || times("stop") != 0 || rec.HTTPStatus != 0 {
				t.Fatal("不能补开、释放或伪造回执")
			}
			if mode == "mixed" {
				if got == nil || got.Endpoint != "late-ep" || err != nil {
					t.Fatal("丢失明确归属的本次回执", err)
				}
				if rec.CleanupWarning == "" {
					t.Fatal("未报告另一个无主实例")
				}
				return
			}
			if got != nil || !errors.Is(err, ErrCLIProxyIdle) || times("usage") != 3 || times("sessions") != 4 {
				t.Errorf("空闲复核未完成，清单=%d 用量=%d 错误=%v", times("sessions"), times("usage"), err)
			}
		})
	}
}

func TestR35ExplicitDirectUsesNoDefaultProxy(t *testing.T) {
	p := fixtureCLIProfile(t)
	p.defaultProxyErr = errors.New("不应碰默认代理")
	var rec AllocationReceipt
	got, err := p.AllocateConcurrentWithReceipt(t.Context(), "gateway-504-owned", "G4", false, nil, &rec)
	if err != nil || got == nil || got.Endpoint != "endpoint-gateway-504-owned" || rec.HTTPStatus != 504 {
		t.Fatalf("显式直连应在预检、申请及复核中一致：%v", err)
	}
}

func TestR35LockWaitSeparateFromSnapshot(t *testing.T) {
	t.Parallel()
	p := fixtureCLIProfile(t)
	unlock, err := p.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(20500*time.Millisecond, unlock)
	defer func() {
		if timer.Stop() {
			unlock()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, leave, err := p.joinAllocations(ctx, "next", nil)
	if err != nil {
		t.Fatal("前批占锁不应消耗清单读取预算", err)
	}
	leave()
}

func TestR35ShutdownPrioritizesRelease(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "recheck", "idle")
	shutdown, stop := context.WithCancel(t.Context())
	defer stop()
	ctx := WithCLIAllocationShutdown(t.Context(), shutdown)
	result := make(chan error, 1)
	go func() {
		_, err := p.AllocateConcurrentWithReceipt(ctx, "parallel-broken-proxy", "G4", false, r35DropReply, nil)
		result <- err
	}()
	awaitSignal(t, func() bool { _, err := os.Stat(filepath.Join(p.home, "recheck-usage")); return err == nil })
	stop()
	release, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	unlock, err := p.lock(release)
	if err != nil {
		<-result
		t.Fatal("停机后仍占账号锁", err)
	}
	unlock()
	if err = <-result; !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
		t.Fatal("停机不得把不足三次的复核当作空闲", err)
	}
}

func TestR35NoRetryIntoUnresolvedBatch(t *testing.T) {
	p := fixtureCLIProfile(t)
	old, leave, err := p.joinAllocations(t.Context(), "wait", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	_, leavePeer, err := p.joinAllocations(t.Context(), "other", nil)
	if err != nil {
		t.Fatal(err)
	}
	leavePeer()
	var next AllocationReceipt
	result := make(chan error, 1)
	go func() {
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "capacity081", "G4", false, nil, &next)
		result <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cliAllocations.Lock()
	old.retryBlocked = true
	cliAllocations.Unlock()
	leave()
	if err := <-result; err == nil || next.Started {
		t.Fatal("前批受限仍发送了下一次申请", err)
	}
}

func TestR35CancelledOnlyWaiterReleasesQuickly(t *testing.T) {
	p := fixtureCLIProfile(t)
	unlock, err := p.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, leave, err := p.joinAllocations(ctx, "cancel", nil)
		if leave != nil {
			leave()
		}
		result <- err
	}()
	awaitSignal(t, func() bool {
		cliAllocations.Lock()
		defer cliAllocations.Unlock()
		return cliAllocations.byHome[p.home] != nil
	})
	cancel()
	select {
	case err := <-result:
		unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		unlock()
		<-result
		t.Fatal("没有其他等待者时仍阻塞账号锁")
	}
}

func TestR35RecheckProxyLeaseAndFallback(t *testing.T) {
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "recheck", "six-fallback")
	var bad, good, expired atomic.Int32
	results := make(chan error, 6)
	for _, name := range []string{"kr-proxy", "jp-proxy", "us-proxy", "se-proxy", "sg-proxy", "local"} {
		go func() {
			var ended atomic.Bool
			var dial DialContextFunc
			if name != "local" {
				dial = func(ctx context.Context, netw, host string) (net.Conn, error) {
					if ended.Load() {
						expired.Add(1)
						return nil, errors.New("租约已回收")
					}
					switch name {
					case "kr-proxy":
						return r35DropReply(ctx, netw, host)
					case "jp-proxy":
						bad.Add(1)
						return nil, errors.New("出口已断开")
					default:
						good.Add(1)
						a, b := net.Pipe()
						go func() {
							defer b.Close()
							_, _ = bufio.NewReader(b).ReadString('\n')
							_, _ = io.WriteString(b, "PONG\n")
						}()
						return a, nil
					}
				}
			}
			var receipt AllocationReceipt
			_, err := p.AllocateConcurrentWithReceipt(t.Context(), name, "G4", false, dial, &receipt)
			ended.Store(true)
			results <- err
		}()
	}
	idle := 0
	for range 6 {
		err := <-results
		if errors.Is(err, ErrCLIProxyIdle) {
			idle++
		} else if !errors.Is(err, ErrNoCapacity) {
			t.Error("异常申请结果", err)
		}
	}
	if idle != 1 || expired.Load() != 0 || bad.Load() != 1 || good.Load() != 7 {
		t.Fatalf("空闲=%d 过期租约=%d 失败拨号=%d 成功拨号=%d", idle, expired.Load(), bad.Load(), good.Load())
	}
}
