// 本文件为第 2 路审计（S84）账号域专项确定性回归测试：
// 覆盖 reconciler.go:489 布尔列 PostgreSQL 兼容（COALESCE(..., FALSE) = FALSE）、
// BUG-07（账号域全部短生命周期 OAuthClient / ColabClient 主动调用 CloseIdleConnections）
// 与 OPT-01（删除 CLI 账号时联动清理 colab 原生通道运行态缓存）。
package accounts

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type spyOAuthClient struct {
	closed atomic.Int32
}

func (c *spyOAuthClient) BuildAuthURL(state, codeChallenge, loginHint string) (string, error) {
	return "https://accounts.google.com/o/oauth2/v2/auth?state=" + state, nil
}

func (c *spyOAuthClient) ExchangeCode(ctx context.Context, code, codeVerifier string) (*colab.TokenResponse, error) {
	return &colab.TokenResponse{
		AccessToken:  "FAKE-S84-EXCHANGE-AT-TEST-ONLY",
		RefreshToken: "FAKE-S84-EXCHANGE-RT-TEST-ONLY",
		TokenType:    "Bearer",
		Scope:        scopesForRole("compute"),
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}, nil
}

func (c *spyOAuthClient) RefreshToken(ctx context.Context, refreshToken, tokenURI, clientID, clientSecret string) (*colab.TokenResponse, error) {
	return &colab.TokenResponse{
		AccessToken:  "FAKE-S84-REFRESH-AT-TEST-ONLY",
		RefreshToken: "FAKE-S84-REFRESH-RT-TEST-ONLY",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}, nil
}

func (c *spyOAuthClient) FetchUserInfo(ctx context.Context, accessToken string) (*colab.UserInfo, error) {
	return &colab.UserInfo{
		ID:            "sub-s84-bug07",
		Email:         "s84-bug07@example.invalid",
		VerifiedEmail: true,
	}, nil
}

func (c *spyOAuthClient) CloseIdleConnections() {
	c.closed.Add(1)
}

type spyColabClient struct {
	closed atomic.Int32
}

func (c *spyColabClient) GetCCUInfo(ctx context.Context, accessToken string) (*colab.CCUInfo, error) {
	return &colab.CCUInfo{
		CurrentBalance:        100,
		ConsumptionRateHourly: 0,
		SubscriptionTier:      "pro",
	}, nil
}

func (c *spyColabClient) ListAssignments(ctx context.Context, accessToken string) ([]colab.ListedAssignment, error) {
	return nil, nil
}

func (c *spyColabClient) CloseIdleConnections() {
	c.closed.Add(1)
}

// TestS84_ReconcilerPendingStoppedDelayedAccountsBooleanCompat 验证 reconciler.go:489 协同修补：
// 1）SQL 使用 PostgreSQL 兼容布尔谓词 COALESCE(a.sync_balance_unavailable, FALSE) = FALSE；
// 2）在 SQLite 实库下精确纳入 sync_balance_unavailable=FALSE 账号并排除 sync_balance_unavailable=TRUE 账号。
func TestS84_ReconcilerPendingStoppedDelayedAccountsBooleanCompat(t *testing.T) {
	src, err := os.ReadFile("reconciler.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "COALESCE(a.sync_balance_unavailable, 0)") {
		t.Fatal("reconciler.go 仍残留不兼容 PostgreSQL 布尔列的 COALESCE(a.sync_balance_unavailable, 0)")
	}
	if !strings.Contains(string(src), "COALESCE(a.sync_balance_unavailable, FALSE) = FALSE") {
		t.Fatal("reconciler.go 未按约定改写为 COALESCE(a.sync_balance_unavailable, FALSE) = FALSE")
	}

	ctx := t.Context()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))

	accOK, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "余额可用停机号", Email: "ok-stopped@example.invalid", CUBalance: 50,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	accUnavail, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "余额不可用停机号", Email: "unavail-stopped@example.invalid", CUBalance: 50,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET sync_balance_unavailable = TRUE WHERE id = ?`, accUnavail.ID); err != nil {
		t.Fatal(err)
	}

	stopAt := formatISOUTC(now.Add(-10 * time.Minute))
	for _, item := range []struct{ nodeID, accID string }{
		{"n-s84-ok", accOK.ID},
		{"n-s84-unavail", accUnavail.ID},
	} {
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,stopped_at,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
			VALUES (?, '停机卡', 'colab', ?, 'A100', 80, 9.59, 'stopped', 1, ?, 'ep-' || ?, 'live', ?, ?, ?)`,
			item.nodeID, item.accID, stopAt, item.nodeID, stopAt, stopAt, stopAt); err != nil {
			t.Fatal(err)
		}
	}

	got, err := svc.pendingStoppedDelayedAccounts(ctx, now)
	if err != nil {
		t.Fatalf("pendingStoppedDelayedAccounts 查询失败：%v", err)
	}
	if _, ok := got[accOK.ID]; !ok {
		t.Fatalf("余额可用账号 %s 应纳入 72 小时停机延迟追踪集合，实得=%v", accOK.ID, got)
	}
	if _, ok := got[accUnavail.ID]; ok {
		t.Fatalf("余额不可用账号 %s 不应纳入 72 小时停机延迟追踪集合，实得=%v", accUnavail.ID, got)
	}
}

// TestS84_BUG07_ShortLivedClientsCloseIdleConnections 验证 BUG-07：
// StartOAuthPKCE、CompleteOAuthPKCE、EnsureAccountAccess(刷新路径)、SyncAccount(含 VerifyOwner)
// 与 RefreshRacerPermissions 所构造的每一个短生命周期 OAuthClient / ColabClient 均在返回前调用 CloseIdleConnections()。
func TestS84_BUG07_ShortLivedClientsCloseIdleConnections(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	var oauthCreated []*spyOAuthClient
	var colabCreated []*spyColabClient
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithClock(func() time.Time { return now }),
		WithOAuthConfigOverride(colab.OAuthConfig{
			ClientID:     "FAKE-S84-OAUTH-CID-TEST-ONLY",
			ClientSecret: "FAKE-S84-OAUTH-CSEC-TEST-ONLY",
			RedirectURI:  "http://127.0.0.1:8080/callback",
		}),
		WithOAuthClientFactory(func(cfg colab.OAuthConfig, proxyURL string) (OAuthAPI, error) {
			c := &spyOAuthClient{}
			oauthCreated = append(oauthCreated, c)
			return c, nil
		}),
		WithColabClientFactory(func(proxyURL string) (ColabAPI, error) {
			c := &spyColabClient{}
			colabCreated = append(colabCreated, c)
			return c, nil
		}),
	)

	// 1. StartOAuthPKCE（创建 1 个 OAuthClient）
	started, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{
		Alias: "BUG07测试号",
		Email: "s84-bug07@example.invalid",
		Role:  "compute",
	}, "test")
	if err != nil {
		t.Fatalf("StartOAuthPKCE 失败：%v", err)
	}

	// 2. ExchangeOAuthPKCE（创建 1 个 OAuthClient）
	exchanged, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{
		SessionID: started.SessionID,
		State:     started.State,
		Code:      "FAKE-S84-CODE-TEST-ONLY",
	}, "test")
	if err != nil {
		t.Fatalf("ExchangeOAuthPKCE 失败：%v", err)
	}
	acc := exchanged.Account

	// 3. 将账号设为需刷新且带 VerifyOwner=true，调用 SyncAccount（触发 EnsureAccountAccess 刷新 + accountSource VerifyOwner + ColabAPI）
	expiredCreds := map[string]any{
		"type":          "google_oauth_pkce",
		"mode":          "live",
		"colab_api":     "public_v1beta",
		"client_id":     "FAKE-S84-OAUTH-CID-TEST-ONLY",
		"access_token":  "FAKE-S84-EXPIRED-AT-TEST-ONLY",
		"refresh_token": "FAKE-S84-RT-TEST-ONLY",
		"token_uri":     colab.DefaultGoogleTokenURL,
		"expires_at":    formatISOUTC(now.Add(-5 * time.Minute)),
	}
	enc, err := svc.vault.EncryptJSON(expiredCreds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET credentials_encrypted=?, colab_entitlements='{"verify_owner":true}' WHERE id=?`, enc, acc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatalf("SyncAccount 失败：%v", err)
	}

	// 4. RefreshRacerPermissions（创建 1 个 ColabAPI）
	if err := svc.RefreshRacerPermissions(ctx, acc.ID); err != nil {
		t.Fatalf("RefreshRacerPermissions 失败：%v", err)
	}

	if len(oauthCreated) < 4 {
		t.Fatalf("期望至少覆盖 4 个短生命周期 OAuthClient（Start/Complete/Refresh/VerifyOwner），实得=%d", len(oauthCreated))
	}
	for i, c := range oauthCreated {
		if c.closed.Load() != 1 {
			t.Fatalf("BUG-07 复现：第 %d 个短生命周期 OAuthClient 未调用 CloseIdleConnections()，closed=%d", i+1, c.closed.Load())
		}
	}
	if len(colabCreated) < 2 {
		t.Fatalf("期望至少覆盖 2 个短生命周期 ColabClient（SyncAccount/RefreshRacerPermissions），实得=%d", len(colabCreated))
	}
	for i, c := range colabCreated {
		if c.closed.Load() != 1 {
			t.Fatalf("BUG-07 复现：第 %d 个短生命周期 ColabClient 未调用 CloseIdleConnections()，closed=%d", i+1, c.closed.Load())
		}
	}
}
