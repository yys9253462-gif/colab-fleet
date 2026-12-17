package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS54P127AccountCLIPrepareTimeoutDoesNotTripHealthyProxies 验证 P1-27：
// 账号授权准备阶段（b.accountCLI，全程零次拨号区域代理）因内部 30 秒超时返回 context.DeadlineExceeded 时，
// 必须剥离 context.DeadlineExceeded 错误链并包装为 colab.ErrAllocationPreflight，杜绝连环误熔断健康区域代理与备胎；
// 遇 colab.ErrRateLimit 转为 *racer.RateLimitError。
func TestS54P127AccountCLIPrepareTimeoutDoesNotTripHealthyProxies(t *testing.T) {
	t.Run("账号准备阶段内部超时剥离DeadlineExceeded且不熔断健康区域代理", func(t *testing.T) {
		ctx := t.Context()
		tmp := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(tmp, "p127.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		vault := core.NewVaultWithSecret(filepath.Join(tmp, "vault"), "FAKE-P127-KEY-TEST-ONLY")
		evBus := bus.NewMemoryBus()
		defer evBus.Close()

		now := core.UTCNowISO()
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			 VALUES ('acc-p127', '账号甲', 'p127@example.invalid', 'pro_plus', 'compute', 'active', 200.0, 200.0, ?, ?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}

		// 构造处于 in-flight 结束且内部返回 DeadlineExceeded 的 accountCLI 场景。
		app := newTestApp(t, core.RoleAll, core.ModeLive)
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		done := make(chan struct{})
		close(done)
		bridge.cliVerifyInflight = map[string]*cliVerifyFlight{
			"acc-p127": {done: done, err: fmt.Errorf("等待账号 CLI 文件锁超时: %w", context.DeadlineExceeded)},
		}

		_, gotErr := bridge.Allocate(ctx, racer.AllocateRequest{
			Mode:        string(core.ModeLive),
			AccountID:   "acc-p127",
			GPUPriority: []string{"G4-Blackwell-96GB"},
			RegionCode:  "US",
			RegionLabel: "美国",
			CandidateID: "node-us-1",
		})
		if gotErr == nil {
			t.Fatal("预期返回账号准备超时错误，实际 nil")
		}
		if errors.Is(gotErr, context.DeadlineExceeded) {
			t.Fatalf("账号授权准备阶段（未拨号区域代理）不得透传 context.DeadlineExceeded，实际：%v", gotErr)
		}
		if !errors.Is(gotErr, colab.ErrAllocationPreflight) {
			t.Fatalf("账号授权准备阶段内部超时应包装为 colab.ErrAllocationPreflight，实际：%v", gotErr)
		}

		// 端到端放进真实抢卡引擎验证：第 1 轮返回该错误后绝不熔断健康主代理 node-us-1，第 2 轮仍走 node-us-1。
		regProv := &r5FixedRegionProvider{
			slots: []racer.RegionExitSlot{{
				RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸",
				Candidates: []racer.RegionCandidate{
					{NodeID: "node-us-1", NodeName: "美国主节点", RegionCode: "US", RegionLabel: "美国"},
					{NodeID: "node-us-2", NodeName: "美国备胎", RegionCode: "US", RegionLabel: "美国"},
				},
			}},
		}
		alloc := &r5AllocStub{
			fn: func(_ context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
				if req.AttemptIndex == 1 {
					return nil, gotErr
				}
				return &racer.AllocateResult{
					ManagedCLI: true, RuntimeID: "node-p127-win", AccountID: req.AccountID,
					GPUType: "G4-Blackwell-96GB", VRAMTotalGB: 96, VerifiedVRAMGB: 96,
					DiskTotalGB: 195, CUPerHour: 12.35, Mode: string(core.ModeLive),
					CLISessionName: "nexus-p127", ColabEndpoint: "m-s-p127", AllocatedRegion: req.RegionLabel,
				}, nil
			},
		}
		svc := racer.NewService(store, vault, evBus, core.ModeLive, alloc, regProv)
		defer svc.Shutdown()
		includeDirect := false
		task, startErr := svc.StartTask(ctx, racer.StartRacerRequest{
			Name: "P1-27准备超时不熔断验证", AccountIDs: []string{"acc-p127"},
			GPUPriority: []string{"G4-Blackwell-96GB"}, MultiRegionEnabled: true,
			RegionCodes: []string{"US"}, RegionProbeConcurrency: 1, IncludeDirectRegion: &includeDirect,
			MaxAttempts: 2, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "p127-tester")
		if startErr != nil || task.Status != "succeeded" {
			t.Fatalf("期望第 2 轮抢卡成功，实际 err=%v status=%s", startErr, task.Status)
		}
		if len(alloc.seenIDs) != 2 || alloc.seenIDs[0] != "node-us-1" || alloc.seenIDs[1] != "node-us-1" {
			t.Fatalf("准备超时绝不应熔断健康主代理 node-us-1，实际路由=%v", alloc.seenIDs)
		}
	})

	t.Run("准备阶段遇限流错误转换为RateLimitError且调用方自身超时仍保留原错", func(t *testing.T) {
		app := newTestApp(t, core.RoleAll, core.ModeLive)
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		done := make(chan struct{})
		close(done)
		bridge.cliVerifyInflight = map[string]*cliVerifyFlight{
			"acc-rl": {done: done, err: fmt.Errorf("whoami: %w", colab.ErrRateLimit)},
		}
		_, err := bridge.Allocate(t.Context(), racer.AllocateRequest{
			Mode: string(core.ModeLive), AccountID: "acc-rl", GPUPriority: []string{"L4"},
		})
		var rl *racer.RateLimitError
		if !errors.As(err, &rl) || rl.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("准备阶段遇 ErrRateLimit 应转为 429 *racer.RateLimitError，实际：%T %v", err, err)
		}

		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		_, err = bridge.Allocate(expiredCtx, racer.AllocateRequest{
			Mode: string(core.ModeLive), AccountID: "acc-rl", GPUPriority: []string{"L4"},
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("调用方自身上下文已超时时应保留 DeadlineExceeded，实际：%v", err)
		}
	})
}
