package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// runS54P111CLINewFixture 为 P1-11 并发批组场景提供确定性本地子进程桩（零外网）。
func runS54P111CLINewFixture(dir, mode, name, accel string) int {
	if err := os.WriteFile(filepath.Join(dir, "entered-"+name), []byte(accel), 0o600); err != nil {
		return 2
	}
	end := time.Now().Add(10 * time.Second)
	for {
		names, _ := filepath.Glob(filepath.Join(dir, "entered-*"))
		if len(names) >= 2 {
			break
		}
		if time.Now().After(end) {
			return 2
		}
		time.Sleep(5 * time.Millisecond)
	}
	switch mode {
	case "s54-p111-win-and-503":
		if accel == "G4" {
			fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. capacity temporarily unavailable.")
			return 1
		}
		ep := "m-s-win-" + name[:6]
		statePath := filepath.Join(dir, "fixture-sessions")
		f, err := os.OpenFile(statePath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return 2
		}
		_, wErr := fmt.Fprintf(f, "[%s] %s | Hardware: %s | Shape: STANDARD | Variant: GPU\n", name, ep, accel)
		if f.Close() != nil || wErr != nil {
			return 2
		}
		body := fmt.Sprintf(`{"%s":{"name":"%s","endpoint":"%s","accelerator":"%s"}}`, name, name, ep, accel)
		if os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(body), 0o600) != nil {
			return 2
		}
		return 0
	case "s54-p111-ratelimit-and-503":
		if accel == "G4" {
			fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. capacity temporarily unavailable.")
			return 1
		}
		fmt.Fprintln(os.Stderr, "[colab] Allocation refused (precondition failed). This can mean too many active sessions.")
		return 1
	case "s54-p111-ratelimit-and-dead-proxy":
		if accel == "G4" {
			proxyClient := &http.Client{
				Timeout:   5 * time.Second,
				Transport: &http.Transport{Proxy: http.ProxyFromEnvironment},
			}
			_, _ = proxyClient.Get("https://colab.research.google.com/tun/m/assign")
			fmt.Fprintln(os.Stderr, "requests.exceptions.ProxyError: Cannot connect to proxy.")
			return 1
		}
		fmt.Fprintln(os.Stderr, "[colab] Allocation refused (precondition failed). This can mean too many active sessions.")
		return 1
	default:
		return 2
	}
}

// TestS54P111StopRetryDecoupledFromUnconfirmed 验证 P1-11：
// 同批一路胜卡或命中限流/配额设置 StopRetry=true 时，同伴 503 无库存应仅停止换档并返回原业务错误，
// 0 字节离线死代理应放行返回 *racer.ProxyRouteError，绝不可伪造待核对错误。
func TestS54P111StopRetryDecoupledFromUnconfirmed(t *testing.T) {
	t.Run("同批胜卡与503无库存并发时503同伴不误报待核对且不换档", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("s54-p111-win-and-503"), 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()

		type outcome struct {
			card string
			res  *racer.AllocateResult
			err  error
		}
		ch := make(chan outcome, 2)
		for _, first := range []string{"G4", "L4"} {
			go func(card string) {
				res, err := bridge.Allocate(ctx, racer.AllocateRequest{
					Mode:          string(core.ModeLive),
					AccountID:     "acc-cli-rt",
					IsDirect:      true,
					ConcurrentCLI: true,
					GPUPriority:   []string{card, "T4"},
					OnReviewClaim: func(racer.ReviewClaim) error { return nil },
				})
				ch <- outcome{card: card, res: res, err: err}
			}(first)
		}
		for range 2 {
			got := <-ch
			if got.card == "L4" {
				if got.err != nil || got.res == nil {
					t.Fatalf("L4 胜卡路应成功分配，实际 err=%v res=%+v", got.err, got.res)
				}
				continue
			}
			if errors.Is(got.err, colab.ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("同批正常胜卡时，503 无库存同伴绝不可伪造待核对错误：%v", got.err)
			}
			if !errors.Is(got.err, colab.ErrNoCapacity) {
				t.Fatalf("503 无库存同伴应保留原 ErrNoCapacity 错误，实际：%v", got.err)
			}
		}
		files, _ := filepath.Glob(filepath.Join(dir, "entered-*"))
		if len(files) != 2 {
			t.Fatalf("收到 StopRetry 的 503 同伴不得继续换档申请 T4，期望进入 2 次，实际 %d 次", len(files))
		}
	})

	t.Run("同批412配额满与503无库存并发时503同伴不误报待核对且不换档", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("s54-p111-ratelimit-and-503"), 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()

		type outcome struct {
			card string
			err  error
		}
		ch := make(chan outcome, 2)
		for _, first := range []string{"G4", "L4"} {
			go func(card string) {
				_, err := bridge.Allocate(ctx, racer.AllocateRequest{
					Mode:          string(core.ModeLive),
					AccountID:     "acc-cli-rt",
					IsDirect:      true,
					ConcurrentCLI: true,
					GPUPriority:   []string{card, "T4"},
					OnReviewClaim: func(racer.ReviewClaim) error { return nil },
				})
				ch <- outcome{card: card, err: err}
			}(first)
		}
		for range 2 {
			got := <-ch
			if got.card == "L4" {
				var rl *racer.RateLimitError
				if !errors.As(got.err, &rl) {
					t.Fatalf("412 配额满路应返回 *racer.RateLimitError，实际：%T %v", got.err, got.err)
				}
				continue
			}
			if errors.Is(got.err, colab.ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("同批 412 配额满时，503 无库存同伴绝不可伪造待核对错误：%v", got.err)
			}
			if !errors.Is(got.err, colab.ErrNoCapacity) {
				t.Fatalf("503 无库存同伴应保留原 ErrNoCapacity 错误，实际：%v", got.err)
			}
		}
		files, _ := filepath.Glob(filepath.Join(dir, "entered-*"))
		if len(files) != 2 {
			t.Fatalf("收到 StopRetry 的 503 同伴不得继续换档申请 T4，期望进入 2 次，实际 %d 次", len(files))
		}
	})

	t.Run("同批412配额满与离线死代理并发时死代理保留ProxyRouteError熔断不伪造待核对", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("s54-p111-ratelimit-and-dead-proxy"), 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()

		var deadResolved atomic.Int32
		deadDial := func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("connection refused by dead proxy")
		}
		type outcome struct {
			card string
			err  error
		}
		ch := make(chan outcome, 2)
		go func() {
			_, err := bridge.Allocate(ctx, racer.AllocateRequest{
				Mode:          string(core.ModeLive),
				AccountID:     "acc-cli-rt",
				IsDirect:      true,
				ConcurrentCLI: true,
				GPUPriority:   []string{"L4", "T4"},
				OnReviewClaim: func(racer.ReviewClaim) error { return nil },
			})
			ch <- outcome{card: "L4", err: err}
		}()
		go func() {
			_, err := bridge.Allocate(ctx, racer.AllocateRequest{
				Mode:          string(core.ModeLive),
				AccountID:     "acc-cli-rt",
				IsDirect:      false,
				DialContext:   deadDial,
				ConcurrentCLI: true,
				GPUPriority:   []string{"G4", "T4"},
				OnReviewClaim: func(c racer.ReviewClaim) error {
					if c.Resolved {
						deadResolved.Add(1)
					}
					return nil
				},
			})
			ch <- outcome{card: "G4", err: err}
		}()
		for range 2 {
			got := <-ch
			if got.card == "L4" {
				continue
			}
			if errors.Is(got.err, colab.ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("离线死代理不得在 StopRetry 下被伪造为待核对错误：%v", got.err)
			}
			var proxyErr *racer.ProxyRouteError
			if !errors.As(got.err, &proxyErr) {
				t.Fatalf("离线死代理必须保留 *racer.ProxyRouteError 触发熔断，实际：%T %v", got.err, got.err)
			}
		}
		if deadResolved.Load() != 1 {
			t.Fatalf("未转发上游的离线死代理线索应安全闭合 1 次，实际 %d 次", deadResolved.Load())
		}
	})

	t.Run("跨组鸭子类型信号精确区分纯停止换档与真待核对同伴", func(t *testing.T) {
		only := s54StopRetryOnlyErr{err: colab.ErrNoCapacity}
		if !isStopRetryOnly(only) || isUnconfirmedPeerErr(only) {
			t.Fatalf("纯停止换档信号判定异常：stopRetryOnly=%t unconfirmedPeer=%t", isStopRetryOnly(only), isUnconfirmedPeerErr(only))
		}
		peer := s54UnconfirmedPeerErr{err: colab.ErrNoCapacity}
		if isStopRetryOnly(peer) || !isUnconfirmedPeerErr(peer) {
			t.Fatalf("同批真待核对同伴信号判定异常：stopRetryOnly=%t unconfirmedPeer=%t", isStopRetryOnly(peer), isUnconfirmedPeerErr(peer))
		}
	})
}

type s54StopRetryOnlyErr struct{ err error }

func (e s54StopRetryOnlyErr) Error() string       { return e.err.Error() }
func (e s54StopRetryOnlyErr) Unwrap() error       { return e.err }
func (e s54StopRetryOnlyErr) StopRetryOnly() bool { return true }

type s54UnconfirmedPeerErr struct{ err error }

func (e s54UnconfirmedPeerErr) Error() string         { return e.err.Error() }
func (e s54UnconfirmedPeerErr) Unwrap() error         { return e.err }
func (e s54UnconfirmedPeerErr) HasUnconfirmed() bool  { return true }
func (e s54UnconfirmedPeerErr) UnconfirmedPeer() bool { return true }
func (e s54UnconfirmedPeerErr) StopRetryOnly() bool   { return false }
