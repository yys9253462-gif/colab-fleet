package app

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54REV103DeadProxyRespectsStopRetryWithoutFailover 验证 REV1-03：
//  1. 同批存在纯停止换档（如 412 配额满、胜卡实测或有限轮）时，零字节离线死代理必须返回包装
//     *racer.ProxyRouteError 且实现 NoFailover() bool == true 的错误，既熔断死代理又阻止热切同国备胎；
//  2. 常规无 StopRetry 的零字节离线死代理必须继续返回允许热切的 *racer.ProxyRouteError。
func TestS54REV103DeadProxyRespectsStopRetryWithoutFailover(t *testing.T) {
	t.Run("同批纯停止换档遇零字节死代理熔断但禁止热切备胎", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("s54-p111-ratelimit-and-dead-proxy"), 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()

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
				OnReviewClaim: func(racer.ReviewClaim) error { return nil },
			})
			ch <- outcome{card: "G4", err: err}
		}()
		for range 2 {
			got := <-ch
			if got.card == "L4" {
				continue
			}
			if errors.Is(got.err, colab.ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("纯停止换档遇离线死代理不应伪造待核对错误：%v", got.err)
			}
			var proxyErr *racer.ProxyRouteError
			if !errors.As(got.err, &proxyErr) {
				t.Fatalf("期望返回 *racer.ProxyRouteError 以熔断死代理，实际：%T %v", got.err, got.err)
			}
			var nf interface{ NoFailover() bool }
			if !errors.As(got.err, &nf) || !nf.NoFailover() {
				t.Fatalf("同批已触发 StopRetry 时，零字节死代理必须实现 NoFailover()==true 阻止热切备胎，实际：%T %v", got.err, got.err)
			}
		}
	})

	t.Run("常规单路零字节死代理未触发StopRetry时仍允许热切备胎", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("proxy-dial-fail"), 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()

		deadDial := func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("connection refused by dead proxy")
		}
		_, err := bridge.Allocate(ctx, racer.AllocateRequest{
			Mode:          string(core.ModeLive),
			AccountID:     "acc-cli-rt",
			IsDirect:      false,
			DialContext:   deadDial,
			ConcurrentCLI: true,
			GPUPriority:   []string{"G4", "T4"},
			OnReviewClaim: func(racer.ReviewClaim) error { return nil },
		})
		var proxyErr *racer.ProxyRouteError
		if !errors.As(err, &proxyErr) {
			t.Fatalf("常规零字节死代理应返回 *racer.ProxyRouteError，实际：%T %v", err, err)
		}
		var nf interface{ NoFailover() bool }
		if errors.As(err, &nf) && nf.NoFailover() {
			t.Fatalf("未触发 StopRetry 的常规零字节死代理不得禁止同国备胎热切：%T %v", err, err)
		}
	})

	t.Run("分流矩阵覆盖同批真待核对同伴与有限轮及纯停止换档", func(t *testing.T) {
		round := &racer.WebRound{}
		unlimReq := racer.AllocateRequest{
			AccountID:     "acc-rev103-peer",
			WebRound:      round,
			OnReviewClaim: func(racer.ReviewClaim) error { return nil },
		}
		peerErr := classifyCLIProxyRouteFailure(unlimReq, true, s54UnconfirmedPeerErr{err: colab.ErrCLIProxyFailed})
		if !errors.Is(peerErr, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("同批存在真待核对同伴的不限轮零字节死代理应返回待核对错误，实际：%v", peerErr)
		}
		if !errors.Is(peerErr, colab.ErrCLIProxyFailed) {
			t.Fatalf("待核对死代理错误应保留原始 ErrCLIProxyFailed 错误链，实际：%v", peerErr)
		}
		var pf interface{ ProxyFailed() bool }
		if !errors.As(peerErr, &pf) || !pf.ProxyFailed() {
			t.Fatalf("同批真待核对同伴遇零字节死代理必须实现 ProxyFailed()==true 以同步熔断死代理，实际：%T %v", peerErr, peerErr)
		}
		if !round.Blocked("acc-rev103-peer") {
			t.Fatal("同批真待核对同伴遇零字节死代理返回待核对时应同步阻断同账号本轮其余出口")
		}

		// 有限轮（OnReviewClaim==nil）即便携带同批待核对信号，也不伪造不限轮待核对，而是熔断死代理且禁止热切。
		finErr := classifyCLIProxyRouteFailure(racer.AllocateRequest{AccountID: "acc-fin"}, true, s54UnconfirmedPeerErr{err: colab.ErrCLIProxyFailed})
		if errors.Is(finErr, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("有限轮不应伪造待核对错误：%v", finErr)
		}
		var proxyErr *racer.ProxyRouteError
		var nf interface{ NoFailover() bool }
		if !errors.As(finErr, &proxyErr) || !errors.As(finErr, &nf) || !nf.NoFailover() {
			t.Fatalf("有限轮 StopRetry 死代理应熔断且禁止热切，实际：%T %v", finErr, finErr)
		}

		// 不限轮纯停止换档（isStopRetryOnly==true）不伪造待核对，熔断死代理且禁止热切。
		onlyErr := classifyCLIProxyRouteFailure(unlimReq, true, s54StopRetryOnlyErr{err: colab.ErrCLIProxyFailed})
		if errors.Is(onlyErr, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("纯停止换档不应伪造待核对错误：%v", onlyErr)
		}
		if !errors.As(onlyErr, &proxyErr) || !errors.As(onlyErr, &nf) || !nf.NoFailover() {
			t.Fatalf("纯停止换档死代理应熔断且禁止热切，实际：%T %v", onlyErr, onlyErr)
		}
	})
}
