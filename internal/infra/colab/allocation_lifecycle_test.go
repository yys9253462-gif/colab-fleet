package colab

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func awaitSignal(t *testing.T, f func() bool) {
	t.Helper()
	end := time.Now().Add(6 * time.Second)
	for !f() {
		if time.Now().After(end) {
			t.Fatal("等待测试同步点超时")
		}
		time.Sleep(time.Millisecond * 10)
	}
}

func TestA100ReceiptWaitsForPeerUnlockBeforeTelemetry(t *testing.T) {
	p := fixtureCLIProfile(t)
	_, leave, err := p.joinAllocations(t.Context(), "other", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	const name = "parallel-wait-direct"
	if err := os.WriteFile(filepath.Join(p.home, name+".continue"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		s, e := p.AllocateConcurrentWithReceipt(t.Context(), name, "A100", false, nil, nil)
		if e == nil && (s == nil || s.Accelerator != "A100") {
			e = errors.New("未取到 A100")
		}
		if e == nil {
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			unlock, err := p.lock(ctx)
			if err != nil {
				e = err
			} else {
				unlock()
			}
		}
		result <- e
	}()
	awaitSignal(t, func() bool { _, err := os.Stat(filepath.Join(p.home, "sessions.json")); return err == nil })
	select {
	case err := <-result:
		t.Fatalf("同批仍持锁，已开始显存核验：%v", err)
	case <-time.After(350 * time.Millisecond):
	}
	leave()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("最后一路退出后仍未开始核验")
	}
}

func TestCLICancelledLeaderDoesNotAbortOtherPreflight(t *testing.T) {
	p := fixtureCLIProfile(t)
	unlock, err := p.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request := func(ctx context.Context, name string) <-chan error {
		ch := make(chan error, 1)
		go func() {
			_, done, err := p.joinAllocations(ctx, name, nil)
			if done != nil {
				done()
			}
			ch <- err
		}()
		return ch
	}
	wait := func(n int) {
		awaitSignal(t, func() bool {
			cliAllocations.Lock()
			defer cliAllocations.Unlock()
			g := cliAllocations.byHome[p.home]
			return g != nil && g.active == n
		})
	}
	first := request(ctx, "first")
	wait(1)
	other := request(t.Context(), "second")
	wait(2)
	cancel()
	time.Sleep(100 * time.Millisecond)
	unlock()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("首路取消未生效：%v", err)
	}
	if err := <-other; err != nil {
		t.Fatalf("其他线路被首路取消连带中止：%v", err)
	}
}

func TestProxyBridgeCloseCancelsPendingDial(t *testing.T) {
	for _, req := range []string{"CONNECT colab.research.google.com:443", "GET http://colab.research.google.com:443/"} {
		t.Run(req, func(t *testing.T) {
			started, abort := make(chan struct{}), make(chan struct{})
			defer close(abort)
			b, err := startCLIProxyBridge(func(ctx context.Context, network, addr string) (net.Conn, error) {
				close(started)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-abort:
					return nil, errors.New("测试结束")
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			conn, err := net.Dial("tcp", b.listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "%s HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: %s\r\n\r\n", req, b.expectedAuth)
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("未到达隔离拨号器")
			}
			closed := make(chan struct{})
			go func() { _ = b.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("关闭时未中断在途拨号")
			}
		})
	}
}
