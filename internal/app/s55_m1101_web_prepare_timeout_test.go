package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type s55FakeOAuthAPI struct {
	refreshErr error
}

func (f *s55FakeOAuthAPI) BuildAuthURL(string, string, string) (string, error) { return "", nil }
func (f *s55FakeOAuthAPI) ExchangeCode(context.Context, string, string) (*colab.TokenResponse, error) {
	return nil, nil
}
func (f *s55FakeOAuthAPI) RefreshToken(context.Context, string, string, string, string) (*colab.TokenResponse, error) {
	return nil, f.refreshErr
}
func (f *s55FakeOAuthAPI) FetchUserInfo(context.Context, string) (*colab.UserInfo, error) {
	return nil, nil
}

// TestS55M1101NonCLIPrepareTimeoutNormalizesAndProtectsProxies 验证 S55-P1-13（M11-01）：
// 非官方命令行（旧网页）账号在 newColabClientForAccount -> EnsureAccountAccess 令牌刷新阶段
// 发生内部 20 秒超时（context.DeadlineExceeded）且全程未拨号区域代理时，必须剥离 context.DeadlineExceeded
// 并包装为 colab.ErrAllocationPreflight，杜绝连环误熔断健康主代理与备胎；遇限流转为 *racer.RateLimitError。
func TestS55M1101NonCLIPrepareTimeoutNormalizesAndProtectsProxies(t *testing.T) {
	setupWebAccount := func(t *testing.T, refreshErr error) (*colabRuntimeBridge, *db.Store, *core.Vault, bus.EventBus) {
		t.Helper()
		ctx := t.Context()
		tmp := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(tmp, "m1101.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		vault := core.NewVaultWithSecret(filepath.Join(tmp, "vault"), "FAKE-M1101-KEY-TEST-ONLY")
		evBus := bus.NewMemoryBus()
		t.Cleanup(func() { _ = evBus.Close() })

		credsJSON, err := json.Marshal(accounts.StoredCredentials{
			Type:         "authorized_user",
			AccessToken:  "FAKE-EXPIRED-ACCESS-TEST-ONLY",
			RefreshToken: "FAKE-REFRESH-M1101-TEST-ONLY",
			ClientID:     "FAKE-CLIENT-ID-TEST-ONLY",
			ClientSecret: "FAKE-CLIENT-SECRET-TEST-ONLY",
			TokenURI:     "https://oauth2.example.invalid/token",
			ExpiresAt:    time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339),
			GoogleEmail:  "web-m1101@example.invalid",
		})
		if err != nil {
			t.Fatal(err)
		}
		encCreds, err := vault.Encrypt(string(credsJSON))
		if err != nil {
			t.Fatal(err)
		}
		now := core.UTCNowISO()
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, credentials_encrypted, created_at, updated_at)
			 VALUES ('acc-m1101', '网页账号甲', 'web-m1101@example.invalid', 'pro_plus', 'compute', 'active', 120.0, 120.0, ?, ?, ?)`,
			encCreds, now, now,
		); err != nil {
			t.Fatal(err)
		}

		accSvc := accounts.NewService(
			store, vault, evBus, core.Settings{Mode: core.ModeLive},
			accounts.WithOAuthConfigOverride(colab.OAuthConfig{
				ClientID:     "FAKE-CLIENT-ID-TEST-ONLY",
				ClientSecret: "FAKE-CLIENT-SECRET-TEST-ONLY",
				TokenURL:     "https://oauth2.example.invalid/token",
			}),
			accounts.WithOAuthClientFactory(func(colab.OAuthConfig, string) (accounts.OAuthAPI, error) {
				return &s55FakeOAuthAPI{refreshErr: refreshErr}, nil
			}),
		)
		bridge := newColabRuntimeBridge(store, vault, accSvc, colab.NewTunnelManager())
		return bridge, store, vault, evBus
	}

	t.Run("旧网页令牌刷新内部超时剥离DeadlineExceeded且不熔断健康主代理", func(t *testing.T) {
		ctx := t.Context()
		bridge, store, vault, evBus := setupWebAccount(t, fmt.Errorf("调用谷歌令牌端点超时: %w", context.DeadlineExceeded))

		_, gotErr := bridge.Allocate(ctx, racer.AllocateRequest{
			Mode:        string(core.ModeLive),
			AccountID:   "acc-m1101",
			GPUPriority: []string{"L4-24GB"},
			RegionCode:  "US",
			RegionLabel: "美国",
			CandidateID: "node-us-1",
		})
		if gotErr == nil {
			t.Fatal("预期返回账号连接准备超时错误，实际 nil")
		}
		if errors.Is(gotErr, context.DeadlineExceeded) {
			t.Fatalf("非命令行连接准备阶段（未拨号区域代理）不得透传 context.DeadlineExceeded，实际：%v", gotErr)
		}
		if !errors.Is(gotErr, colab.ErrAllocationPreflight) {
			t.Fatalf("非命令行连接准备阶段内部超时必须包装为 colab.ErrAllocationPreflight，实际：%v", gotErr)
		}

		// 放进真实抢卡引擎：第 1 轮返回该错误后绝不熔断健康主代理 node-us-1，第 2 轮仍走 node-us-1。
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
					RuntimeID: "node-m1101-win", AccountID: req.AccountID,
					GPUType: "L4-24GB", VRAMTotalGB: 24, VerifiedVRAMGB: 24,
					DiskTotalGB: 195, CUPerHour: 4.82, Mode: string(core.ModeLive),
					ColabEndpoint: "m-s-m1101", AllocatedRegion: req.RegionLabel,
				}, nil
			},
		}
		svc := racer.NewService(store, vault, evBus, core.ModeLive, alloc, regProv)
		defer svc.Shutdown()
		includeDirect := false
		task, startErr := svc.StartTask(ctx, racer.StartRacerRequest{
			Name: "M11-01网页准备超时不熔断验证", AccountIDs: []string{"acc-m1101"},
			GPUPriority: []string{"L4-24GB"}, MultiRegionEnabled: true,
			RegionCodes: []string{"US"}, RegionProbeConcurrency: 1, IncludeDirectRegion: &includeDirect,
			MaxAttempts: 2, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "m1101-tester")
		if startErr != nil || task.Status != "succeeded" {
			t.Fatalf("期望第 2 轮抢卡成功，实际 err=%v status=%s", startErr, task.Status)
		}
		if len(alloc.seenIDs) != 2 || alloc.seenIDs[0] != "node-us-1" || alloc.seenIDs[1] != "node-us-1" {
			t.Fatalf("非命令行准备超时绝不应熔断健康主代理 node-us-1，实际路由=%v", alloc.seenIDs)
		}
	})

	t.Run("旧网页连接准备遇限流转为RateLimitError且调用方自身超时保留原错", func(t *testing.T) {
		bridge, _, _, _ := setupWebAccount(t, fmt.Errorf("令牌刷新限流: %w", colab.ErrRateLimit))
		_, err := bridge.Allocate(t.Context(), racer.AllocateRequest{
			Mode: string(core.ModeLive), AccountID: "acc-m1101", GPUPriority: []string{"L4"},
		})
		var rl *racer.RateLimitError
		if !errors.As(err, &rl) || rl.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("非命令行准备阶段遇限流应转为 429 *racer.RateLimitError，实际：%T %v", err, err)
		}

		expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		bridgeTO, _, _, _ := setupWebAccount(t, fmt.Errorf("调用方已超时: %w", context.DeadlineExceeded))
		_, err = bridgeTO.Allocate(expiredCtx, racer.AllocateRequest{
			Mode: string(core.ModeLive), AccountID: "acc-m1101", GPUPriority: []string{"L4"},
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("调用方自身上下文已超时时应保留 context.DeadlineExceeded，实际：%v", err)
		}
	})
}
