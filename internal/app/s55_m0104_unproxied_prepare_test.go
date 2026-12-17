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

// TestS55M0104UnproxiedPrepareMarkerPreservesErrorChain 验证 S55-P2-03（M01-04）：
// 账号授权准备（accountCLI）与连接准备（newColabClientForAccount）全程未拨号区域代理，
// 其返回的限流、鉴权、账单限制与内部超时错误必须包装实现 UnproxiedPrepare() bool == true，
// 并完整保留 Unwrap() 错误链，供抢卡引擎按账号每轮去重且禁止调用 breaker.recordHealthy 洗白未拨号代理。
func TestS55M0104UnproxiedPrepareMarkerPreservesErrorChain(t *testing.T) {
	hasUnproxiedPrepare := func(err error) bool {
		var marker interface{ UnproxiedPrepare() bool }
		return errors.As(err, &marker) && marker.UnproxiedPrepare()
	}

	t.Run("原生命令行准备阶段限流与鉴权错误携带UnproxiedPrepare标记并保留Unwrap链", func(t *testing.T) {
		app := newTestApp(t, core.RoleAll, core.ModeLive)
		for _, tc := range []struct {
			name  string
			cause error
			check func(*testing.T, error)
		}{
			{
				name:  "429限流转RateLimitError并带未拨号准备标记",
				cause: fmt.Errorf("whoami 429: %w", colab.ErrRateLimit),
				check: func(t *testing.T, err error) {
					var rl *racer.RateLimitError
					if !errors.As(err, &rl) || rl.StatusCode != http.StatusTooManyRequests {
						t.Fatalf("期望保留 429 *racer.RateLimitError 链，实际：%T %v", err, err)
					}
				},
			},
			{
				name:  "412配额满转RateLimitError并带未拨号准备标记",
				cause: fmt.Errorf("whoami 412: %w", colab.ErrTooManyAssignments),
				check: func(t *testing.T, err error) {
					var rl *racer.RateLimitError
					if !errors.As(err, &rl) || rl.StatusCode != http.StatusPreconditionFailed {
						t.Fatalf("期望保留 412 *racer.RateLimitError 链，实际：%T %v", err, err)
					}
				},
			},
			{
				name:  "鉴权失效保留ErrAuth并带未拨号准备标记",
				cause: fmt.Errorf("whoami 401: %w", colab.ErrAuth),
				check: func(t *testing.T, err error) {
					if !errors.Is(err, colab.ErrAuth) {
						t.Fatalf("期望保留 colab.ErrAuth 链，实际：%v", err)
					}
				},
			},
			{
				name:  "账单受限保留ErrBillingRestricted并带未拨号准备标记",
				cause: fmt.Errorf("whoami billing: %w", colab.ErrBillingRestricted),
				check: func(t *testing.T, err error) {
					if !errors.Is(err, colab.ErrBillingRestricted) {
						t.Fatalf("期望保留 colab.ErrBillingRestricted 链，实际：%v", err)
					}
				},
			},
			{
				name:  "内部超时剥离DeadlineExceeded保留ErrAllocationPreflight并带未拨号准备标记",
				cause: fmt.Errorf("whoami timeout: %w", context.DeadlineExceeded),
				check: func(t *testing.T, err error) {
					if errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, colab.ErrAllocationPreflight) {
						t.Fatalf("期望剥离 DeadlineExceeded 并保留 ErrAllocationPreflight，实际：%v", err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
				done := make(chan struct{})
				close(done)
				bridge.cliVerifyInflight = map[string]*cliVerifyFlight{
					"acc-m0104": {done: done, err: tc.cause},
				}
				_, gotErr := bridge.Allocate(t.Context(), racer.AllocateRequest{
					Mode: string(core.ModeLive), AccountID: "acc-m0104", GPUPriority: []string{"L4"},
				})
				if !hasUnproxiedPrepare(gotErr) {
					t.Fatalf("准备阶段错误必须实现 UnproxiedPrepare()==true，实际：%T %v", gotErr, gotErr)
				}
				tc.check(t, gotErr)
			})
		}
	})

	t.Run("非命令行连接准备阶段鉴权失败携带UnproxiedPrepare标记且调用方取消不误包", func(t *testing.T) {
		ctx := t.Context()
		tmp := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(tmp, "m0104.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		vault := core.NewVaultWithSecret(filepath.Join(tmp, "vault"), "FAKE-M0104-KEY-TEST-ONLY")
		evBus := bus.NewMemoryBus()
		t.Cleanup(func() { _ = evBus.Close() })

		credsJSON, _ := json.Marshal(accounts.StoredCredentials{
			Type: "authorized_user", AccessToken: "FAKE-OLD-ACCESS-TEST-ONLY",
			RefreshToken: "FAKE-REFRESH-M0104-TEST-ONLY", ClientID: "FAKE-CID-TEST-ONLY",
			ClientSecret: "FAKE-CSEC-TEST-ONLY", TokenURI: "https://oauth2.example.invalid/token",
			ExpiresAt: time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339),
		})
		encCreds, err := vault.Encrypt(string(credsJSON))
		if err != nil {
			t.Fatal(err)
		}
		now := core.UTCNowISO()
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, credentials_encrypted, created_at, updated_at)
			 VALUES ('acc-m0104-web', '网页账号', 'm0104@example.invalid', 'pro_plus', 'compute', 'active', 100.0, 100.0, ?, ?, ?)`,
			encCreds, now, now,
		); err != nil {
			t.Fatal(err)
		}
		accSvc := accounts.NewService(
			store, vault, evBus, core.Settings{Mode: core.ModeLive},
			accounts.WithOAuthConfigOverride(colab.OAuthConfig{
				ClientID: "FAKE-CID-TEST-ONLY", ClientSecret: "FAKE-CSEC-TEST-ONLY",
				TokenURL: "https://oauth2.example.invalid/token",
			}),
			accounts.WithOAuthClientFactory(func(colab.OAuthConfig, string) (accounts.OAuthAPI, error) {
				return &s55FakeOAuthAPI{refreshErr: fmt.Errorf("令牌吊销: %w", colab.ErrAuth)}, nil
			}),
		)
		bridge := newColabRuntimeBridge(store, vault, accSvc, colab.NewTunnelManager())
		_, gotErr := bridge.Allocate(ctx, racer.AllocateRequest{
			Mode: string(core.ModeLive), AccountID: "acc-m0104-web", GPUPriority: []string{"L4"},
		})
		if !hasUnproxiedPrepare(gotErr) || !errors.Is(gotErr, colab.ErrAuth) {
			t.Fatalf("非命令行连接准备鉴权错必须带 UnproxiedPrepare()==true 并保留 ErrAuth，实际：%T %v", gotErr, gotErr)
		}

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		_, cancelErr := bridge.Allocate(canceledCtx, racer.AllocateRequest{
			Mode: string(core.ModeLive), AccountID: "acc-m0104-web", GPUPriority: []string{"L4"},
		})
		if !errors.Is(cancelErr, context.Canceled) || hasUnproxiedPrepare(cancelErr) {
			t.Fatalf("调用方自身取消时应原样保留 context.Canceled 且不误包 UnproxiedPrepare，实际：%T %v", cancelErr, cancelErr)
		}
	})
}
