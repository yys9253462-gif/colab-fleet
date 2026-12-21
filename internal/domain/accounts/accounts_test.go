package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func newTestEnv(t *testing.T, mode core.RuntimeMode, opts ...ServiceOption) (*Service, *db.Store, *core.Vault, *bus.MemoryBus) {
	t.Helper()
	tmpDir := t.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(tmpDir, "test_accounts.db"), "")
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(filepath.Join(tmpDir, "vault"), "FAKE-MASTER-KEY-TEST-ONLY-1234567890")
	memBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = memBus.Close() })

	settings := core.Settings{
		Mode:                        mode,
		DataDir:                     tmpDir,
		BillingReconcileIntervalSec: 900,
	}
	svc := NewService(store, vault, memBus, settings, opts...)
	// LIFO 清理顺序：先优雅退出后台静默配额协程，再关闭数据库连接与临时目录。
	t.Cleanup(svc.Shutdown)
	return svc, store, vault, memBus
}

func TestOfficialBurnRateDistribution(t *testing.T) {
	single := DistributeOfficialBurnRate([]rateNode{{ID: "n1", GPUType: "G4-Blackwell-96GB", CUPerHour: 24.5}}, 13.72)
	if single["n1"] != 13.72 {
		t.Fatalf("单卡必须 100%% 直写官方燃速 13.72，实际得到 %v", single["n1"])
	}

	multi := DistributeOfficialBurnRate([]rateNode{
		{ID: "n-a", GPUType: "G4-Blackwell-96GB", CUPerHour: 12.35},
		{ID: "n-b", GPUType: "L4-24GB", CUPerHour: 4.82},
		{ID: "n-c", GPUType: "T4-16GB", CUPerHour: 1.96},
	}, 20.01)
	sum := round2(multi["n-a"] + multi["n-b"] + multi["n-c"])
	if sum != 20.01 {
		t.Fatalf("多卡按权分摊与余数修正总和必须严格守恒为 20.01，实际 %v (%+v)", sum, multi)
	}
	if !(multi["n-a"] > multi["n-b"] && multi["n-b"] > multi["n-c"]) {
		t.Fatalf("分摊权重顺序异常：%v", multi)
	}
	if empty := DistributeOfficialBurnRate(nil, 12.35); len(empty) != 0 {
		t.Fatalf("无节点时应返回空映射")
	}
}

func TestSyncAccountLiveBillingAndLedger(t *testing.T) {
	var mu sync.Mutex
	curBalance := 2802.89
	curRate := 12.35
	curAssignments := []map[string]any{
		{
			"accelerator":  "G4",
			"endpoint":     "m-s-g4-live-1",
			"variant":      1,
			"machineShape": 0,
			"runtimeProxyInfo": map[string]any{
				"token":                 "FAKE-RT-PROXY-TOKEN-TEST-ONLY",
				"tokenExpiresInSeconds": 3600,
				"url":                   "https://8080-m-s-g4-live-1.prod.colab.dev",
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Colab-Client-Agent") != "colab-cli" || r.URL.Query().Get("authuser") != "0" {
			http.Error(w, "invalid colab headers", http.StatusBadRequest)
			return
		}
		mu.Lock()
		bal, rate, list := curBalance, curRate, curAssignments
		mu.Unlock()

		switch r.URL.Path {
		case "/tun/m/ccu-info":
			raw, _ := json.Marshal(map[string]any{
				"currentBalance":        bal,
				"consumptionRateHourly": rate,
				"assignmentsCount":      len(list),
			})
			_, _ = w.Write(append([]byte(")]}'\n"), raw...))
		case "/tun/m/assignments":
			raw, _ := json.Marshal(map[string]any{"assignments": list})
			_, _ = w.Write(append([]byte(")]}'\n"), raw...))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(_ string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	}))

	ctx := context.Background()
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "A2-主算力",
		Email: "a2@example.invalid",
		Tier:  "enterprise",
		Role:  "compute",
		CredentialsJSON: map[string]any{
			"access_token": "FAKE-LIVE-ACCESS-TEST-ONLY",
			"expires_at":   time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		},
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}

	// 1. 首次同步建档：应直写官方燃速 12.35，且绝不误写消耗流水。
	res1, err := svc.SyncAccount(ctx, acc.ID, "admin")
	if err != nil {
		t.Fatalf("首次同步失败: %v", err)
	}
	if len(res1.SyncedNodes) != 1 || res1.SyncedNodes[0].CUPerHour != 12.35 {
		t.Fatalf("首次同步单卡燃速未校准为 12.35: %+v", res1.SyncedNodes)
	}
	if res1.CCUInfo.LoggedCUConsumed != 0 {
		t.Fatalf("首次同步建档不应记录消耗流水，实际 %v", res1.CCUInfo.LoggedCUConsumed)
	}

	// 2. 微抖测试（下降 0.003 <= 0.005）：不应触发实扣记账。
	mu.Lock()
	curBalance = 2802.887
	mu.Unlock()
	resJitter, err := svc.SyncAccount(ctx, acc.ID, "admin")
	if err != nil || resJitter.CCUInfo.LoggedCUConsumed != 0 {
		t.Fatalf("微抖 0.003 CU 不应误记账: res=%+v err=%v", resJitter, err)
	}

	// 3. 真实余额下降（相对初始 2802.89 共降 5.15 = 前次微抖 0.003 + 本次 5.147）且官方燃速升至 13.72：
	// S68 微抖累计机制将前序 0.003 并入本笔实扣，确保余额降幅精确守恒为 5.15。
	mu.Lock()
	curBalance = 2797.74
	curRate = 13.72
	mu.Unlock()
	res2, err := svc.SyncAccount(ctx, acc.ID, "admin")
	if err != nil {
		t.Fatalf("二次余额降额同步失败: %v", err)
	}
	if res2.SyncedNodes[0].CUPerHour != 13.72 || res2.Account.BurnRatePerHour != 13.72 {
		t.Fatalf("动态燃速反写失败：node=%v acc=%v", res2.SyncedNodes[0].CUPerHour, res2.Account.BurnRatePerHour)
	}
	if math.Abs(res2.CCUInfo.LoggedCUConsumed-5.15) > 0.001 {
		t.Fatalf("自动实扣金额不符：got=%v want~5.15", res2.CCUInfo.LoggedCUConsumed)
	}

	var ledCount int
	var ledMode, ledNote string
	var ledCU float64
	if err := store.SQL.QueryRowContext(
		ctx,
		`SELECT COUNT(1), COALESCE(MAX(mode), ''), COALESCE(MAX(note), ''), COALESCE(SUM(cu_consumed), 0)
		 FROM ledger_records WHERE account_id = ?`,
		acc.ID,
	).Scan(&ledCount, &ledMode, &ledNote, &ledCU); err != nil {
		t.Fatalf("查询账单流水失败: %v", err)
	}
	if ledCount != 1 || ledMode != "live" || !strings.HasPrefix(ledNote, LiveBalanceSyncLedgerNotePrefix) || math.Abs(ledCU-5.15) > 0.001 {
		t.Fatalf("账单实扣落库断言失败: count=%d mode=%q note=%q cu=%v", ledCount, ledMode, ledNote, ledCU)
	}

	// 4. 充值增额（余额升至 3000.00）：绝不误记消耗流水，且余额更新为 3000.00。
	mu.Lock()
	curBalance = 3000.00
	mu.Unlock()
	resTopup, err := svc.SyncAccount(ctx, acc.ID, "admin")
	if err != nil || resTopup.CCUInfo.LoggedCUConsumed != 0 || resTopup.Account.CUBalance != 3000.00 {
		t.Fatalf("充值增额同步异常: res=%+v err=%v", resTopup, err)
	}

	// 5. 多卡（G4 + L4）同步与云端节点下线验证。
	mu.Lock()
	curRate = 17.17
	curAssignments = append(curAssignments, map[string]any{
		"accelerator":  "L4",
		"endpoint":     "m-s-l4-live-2",
		"variant":      1,
		"machineShape": 0,
		"runtimeProxyInfo": map[string]any{
			"token":                 "FAKE-RT-PROXY-L4-TEST-ONLY",
			"tokenExpiresInSeconds": 3600,
			"url":                   "https://8080-m-s-l4-live-2.prod.colab.dev",
		},
	})
	mu.Unlock()
	resMulti, err := svc.SyncAccount(ctx, acc.ID, "admin")
	if err != nil || len(resMulti.SyncedNodes) != 2 {
		t.Fatalf("双卡同步失败: res=%+v err=%v", resMulti, err)
	}
	sumRate := round2(resMulti.SyncedNodes[0].CUPerHour + resMulti.SyncedNodes[1].CUPerHour)
	if sumRate != 17.17 {
		t.Fatalf("双卡分摊费率之和必须等于 17.17，实际 %v", sumRate)
	}

	// 不完整的官方列表不能证明实例已经释放。
	mu.Lock()
	curAssignments = nil
	curRate = 0
	mu.Unlock()
	if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err == nil {
		t.Fatal("缺少官方实例列表时仍然报告同步成功")
	}
	var confirmed int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM pool_nodes WHERE account_id = ? AND verified_stopped = 1`, acc.ID).Scan(&confirmed); err != nil || confirmed != 0 {
		t.Fatalf("实例列表无效后错误地确认已停机: count=%d err=%v", confirmed, err)
	}
	// 只有明确返回空数组才确认远端全停。
	mu.Lock()
	curAssignments = []map[string]any{}
	mu.Unlock()
	resStopped, err := svc.SyncAccount(ctx, acc.ID, "admin")
	if err != nil || len(resStopped.SyncedNodes) != 0 {
		t.Fatalf("云端全停后活跃列表应清空: res=%+v err=%v", resStopped, err)
	}
	var verifiedStoppedCnt int
	_ = store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM pool_nodes WHERE account_id = ? AND status = 'stopped' AND verified_stopped = 1`, acc.ID).Scan(&verifiedStoppedCnt)
	if verifiedStoppedCnt != 2 {
		t.Fatalf("2 张云端消失节点应全部置为 stopped 且 verified_stopped=1，实际 %d", verifiedStoppedCnt)
	}
}

func TestOAuthPKCEEndToEndAndReplayGuard(t *testing.T) {
	var tokenRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenRequests.Add(1)
			_ = r.ParseForm()
			if r.FormValue("code") != "FAKE-PKCE-CODE-TEST-ONLY" {
				http.Error(w, "invalid code", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "FAKE-PKCE-ACCESS-TEST-ONLY",
				"refresh_token": "FAKE-PKCE-REFRESH-TEST-ONLY",
				"expires_in":    3600,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "fixture-identity", "email": "pkce-user@example.invalid", "verified_email": true})
		case "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n{\"currentBalance\":500.0,\"consumptionRateHourly\":0.0,\"assignmentsCount\":0}"))
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n{\"assignments\":[]}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oauthCfg := colab.OAuthConfig{
		ClientID:     "FAKE-CLIENT-ID-TEST-ONLY",
		ClientSecret: "FAKE-CLIENT-SECRET-TEST-ONLY",
		RedirectURI:  srv.URL + colab.OAuthCallbackPath,
		AuthURL:      srv.URL + "/auth",
		TokenURL:     srv.URL + "/token",
		UserInfoURL:  srv.URL + "/userinfo",
		HTTPClient:   srv.Client(),
	}
	svc, _, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithOAuthConfigOverride(oauthCfg),
		WithOAuthClientFactory(func(cfg colab.OAuthConfig, _ string) (OAuthAPI, error) {
			cfg.HTTPClient = srv.Client()
			return colab.NewOAuthClient(cfg)
		}),
		WithColabClientFactory(func(_ string) (ColabAPI, error) {
			return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
		}),
	)

	ctx := context.Background()
	started, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "A3-新号", Tier: "pro_plus", Email: "hint@example.invalid"}, "admin")
	if err != nil || started.SessionID == "" || !strings.Contains(started.AuthURL, "code_challenge_method=S256") {
		t.Fatalf("启动 PKCE 失败: res=%+v err=%v", started, err)
	}

	// 反向断言：state 不匹配必须拦截防 CSRF。
	if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{
		SessionID: started.SessionID,
		State:     "wrong-state",
		Code:      "FAKE-PKCE-CODE-TEST-ONLY",
	}, "admin"); !errors.Is(err, ErrPKCEInvalid) {
		t.Fatalf("反向断言失败：错误 state 应返回 ErrPKCEInvalid，实际 %v", err)
	}

	// 正向换证：支持粘贴完整回调 URL，并自动拉取 userinfo 邮箱与首次余额。
	callbackURL := oauthCfg.RedirectURI + "?code=FAKE-PKCE-CODE-TEST-ONLY&state=" + started.State
	for _, invalid := range []string{"?error=access_denied&state=" + started.State, "?error=server_error", "?state=" + started.State, "?code=TEST_ONLY_CODE"} {
		if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: started.SessionID, State: started.State, Code: oauthCfg.RedirectURI + invalid}, "admin"); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid callback should be rejected before exchange: %v", err)
		}
	}
	if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{
		SessionID: started.SessionID, State: started.State,
		Code: strings.Replace(callbackURL, started.State, "another-session", 1),
	}, "admin"); !errors.Is(err, ErrPKCEInvalid) {
		t.Fatalf("回调 URL 与当前会话 state 不一致，仍然允许换证: %v", err)
	}
	now := svc.clock
	svc.clock = func() time.Time { return now().Add(16 * time.Minute) }
	if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: started.SessionID, State: started.State, Code: callbackURL}, "admin"); !errors.Is(err, ErrPKCEInvalid) {
		t.Fatalf("expired session should be rejected before exchange: %v", err)
	}
	svc.clock = now
	if tokenRequests.Load() != 0 {
		t.Fatalf("invalid callbacks caused %d token requests", tokenRequests.Load())
	}
	exchanged, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{
		SessionID: started.SessionID,
		State:     started.State,
		Code:      callbackURL,
	}, "admin")
	if err != nil {
		t.Fatalf("PKCE 换证失败: %v", err)
	}
	if exchanged.Account.Email != "pkce-user@example.invalid" || !exchanged.Account.HasCredentials || exchanged.Account.CUBalance != 500.0 {
		t.Fatalf("PKCE 换证结果异常: %+v", exchanged.Account)
	}

	// 反向断言：同一会话禁止二次重放。
	if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{
		SessionID: started.SessionID,
		State:     started.State,
		Code:      callbackURL,
	}, "admin"); !errors.Is(err, ErrPKCEInvalid) {
		t.Fatalf("反向断言失败：重复消费 PKCE 会话应返回 ErrPKCEInvalid，实际 %v", err)
	}
}

func TestPKCERequiresVerifiedGoogleIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"userinfo unavailable", http.StatusServiceUnavailable, "{}"},
		{"unverified email", http.StatusOK, `{"email":"unverified@example.invalid","verified_email":false}`},
		{"missing email", http.StatusOK, `{"verified_email":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"access_token":"test-access","expires_in":3600}`))
			})
			mux.HandleFunc("/userinfo", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(colab.OAuthConfig{
				ClientType: "desktop", ClientID: "test-only-client", RedirectURI: srv.URL + colab.OAuthCallbackPath,
				TokenURL: srv.URL + "/token", UserInfoURL: srv.URL + "/userinfo",
			}), WithColabClientFactory(func(string) (ColabAPI, error) {
				return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL})
			}))
			ctx := context.Background()
			started, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "identity-check", Email: "hint@example.invalid"}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			_, err = svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{
				SessionID: started.SessionID, State: started.State, Code: "test-code",
			}, "admin")
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("binding an unconfirmed identity returned %v", err)
			}
			var count int
			if err := store.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&count); err != nil || count != 0 {
				t.Fatalf("persisted accounts: %d, err=%v", count, err)
			}
		})
	}
}

func TestCLIIdentityClassificationHidesCLIOutput(t *testing.T) {
	const identity = "Email:         test@example.invalid\n"
	const scopes = "https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"
	failed := errors.New("exit 1")
	for _, tc := range []struct {
		output string
		err    error
		status string
	}{
		{identity + scopes, nil, "authorized"},
		{identity, nil, "missing_scope"},
		{"no identity returned", nil, "unavailable"},
		{"test-only authorize URL; Enter the authorization code:", failed, "login_required"},
		{"unexpected diagnostic text", failed, "unavailable"},
	} {
		got := classifyCLIIdentity(tc.output, tc.err)
		if got.Status != tc.status || strings.Contains(got.Message, tc.output) || strings.Contains(got.Message, "test@example.invalid") {
			t.Fatalf("unexpected verification status: %+v", got)
		}
	}
}

func TestExpiredAccessTokenRequiresReauthorization(t *testing.T) {
	svc, _, vault, _ := newTestEnv(t, core.ModeLive)
	for _, tc := range []struct {
		name      string
		remaining time.Duration
		expired   bool
	}{
		{"expired", -time.Minute, true},
		{"still valid within refresh window", time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc, err := vault.EncryptJSON(map[string]any{
				"access_token": "test-access", "expires_at": formatISOUTC(svc.now().Add(tc.remaining)),
			})
			if err != nil {
				t.Fatal(err)
			}
			token, err := svc.ensureValidAccessToken(context.Background(), "test-account", enc, "")
			if tc.expired {
				if token != "" || !errors.Is(err, colab.ErrAuth) {
					t.Fatalf("expired token accepted or missing reauthorization error: %v", err)
				}
			} else if err != nil || token != "test-access" {
				t.Fatalf("valid token rejected: %v", err)
			}
		})
	}
}

func seedReconcileNode(t *testing.T, svc *Service, store *db.Store, alias, source, nodeMode, nodeStatus, accountStatus string) string {
	t.Helper()
	ctx := context.Background()
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: alias, Email: alias + "@example.invalid", Role: "compute", CUBalance: 100,
		CredentialsJSON: map[string]any{"access_token": "fixture-only", "expires_at": formatISOUTC(time.Now().Add(2 * time.Hour))},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, "UPDATE accounts SET status=? WHERE id=?", accountStatus, acc.ID); err != nil {
		t.Fatal(err)
	}
	now := formatISOUTC(time.Now())
	_, err = store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,account_id,source_type,mode,status,colab_endpoint,last_heartbeat_at,created_at,updated_at,gpu_type)
		 VALUES(?,?,?,?,?,?,?,?,?,?,'T4-16GB')`, "node-"+alias, alias, acc.ID, source, nodeMode, nodeStatus, "ep-"+alias, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	return acc.ID
}

func TestRestartReconcilesAtPersistedDeadlineAndSkipsFreshSync(t *testing.T) {
	calls := make(chan time.Time, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			calls <- time.Now()
			_, _ = w.Write([]byte(`{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":1}`))
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(`{"assignments":[{"endpoint":"ep-clock","accelerator":"T4"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	const interval = 15 * time.Minute
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithReconcileInterval(interval), WithColabClientFactory(func(string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	}))
	aid := seedReconcileNode(t, svc, store, "clock", "colab", "live", "running", "active")
	deadline := time.Now().UTC().Add(450 * time.Millisecond)
	_, err := store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,created_at) VALUES('fixture-clock','operator','account.sync_live',?,'ok',?)`, aid, deadline.Add(-interval).Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); svc.StartBillingReconciler(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case calledAt := <-calls:
		if calledAt.Before(deadline.Add(-20 * time.Millisecond)) {
			t.Fatalf("upstream called before persisted deadline")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("restart waited for a full cycle instead of the previous deadline")
	}
	// 等成功确认落库再模拟第二次启动。锁内筛选应阻止重复请求。
	until := time.Now().Add(3 * time.Second)
	for {
		var auditCount int
		if err := store.SQL.QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='account.sync_live' AND resource=?", aid).Scan(&auditCount); err != nil {
			t.Fatal(err)
		}
		if auditCount >= 2 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("successful sync did not persist")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	run, next, err := svc.runReconcile(context.Background(), interval)
	if err != nil || run.Checked != 0 || next < interval-3*time.Second || len(calls) != 0 {
		t.Fatalf("fresh account repeated: checked=%d next=%v err=%v", run.Checked, next, err)
	}
}

func TestReconcileOrphanEligibilityExcludesDisabledAndSimulation(t *testing.T) {
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	live := seedReconcileNode(t, svc, store, "live-orphan", "colab", "live", "orphan", "active")
	seedReconcileNode(t, svc, store, "simulation-orphan", "colab", "simulation", "orphan", "active")
	seedReconcileNode(t, svc, store, "paused-orphan", "colab", "live", "orphan", "paused")
	seedReconcileNode(t, svc, store, "ssh-orphan", "ssh", "live", "orphan", "active")
	seedReconcileNode(t, svc, store, "stopped", "colab", "live", "stopped", "active")
	// S53-P2-21：未核实停机卡（verified_stopped=0）须纳入后台对账复核，仅已确认停机卡（verified_stopped=1）应被排除。
	if _, err := store.SQL.Exec(`UPDATE pool_nodes SET verified_stopped = 1 WHERE id = 'node-stopped'`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ids, err := svc.ListActiveColabAccountIDsForReconcile(ctx)
	if err != nil || len(ids) != 1 || ids[0] != live {
		t.Fatalf("unexpected eligible targets: count=%d err=%v", len(ids), err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO system_settings(key, value_json, updated_at) VALUES('runtime_mode','"simulation"',?)`, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	run, _, err := svc.runReconcile(ctx, 15*time.Minute)
	if err != nil || !run.Skipped || run.Checked != 0 {
		t.Fatalf("simulation must remain offline: %+v err=%v", run, err)
	}
}

func TestBillingReconcilerFiltersAndDistLock(t *testing.T) {
	var syncCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			atomic.AddInt32(&syncCalls, 1)
			_, _ = w.Write([]byte(")]}'\n{\"currentBalance\":95.0,\"consumptionRateHourly\":12.35,\"assignmentsCount\":1}"))
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n{\"assignments\":[]}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc, store, _, memBus := newTestEnv(
		t,
		core.ModeLive,
		WithReconcileInterval(40*time.Millisecond),
		WithColabClientFactory(func(_ string) (ColabAPI, error) {
			return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
		}),
	)

	ctx := context.Background()
	seedAccWithNode := func(alias, role, status, nodeID string) string {
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: alias, Email: alias + "@example.invalid", Role: role, CUBalance: 100.0,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-REC-TOK-TEST-ONLY",
				"expires_at":   time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			},
		}, "admin")
		if err != nil {
			t.Fatalf("建号 %s 失败: %v", alias, err)
		}
		if status != "active" {
			st := status
			if _, err := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Status: &st}, "admin"); err != nil {
				t.Fatalf("置状态 %s 失败: %v", status, err)
			}
		}
		nowISO := core.UTCNowISO()
		_, err = store.SQL.ExecContext(
			ctx,
			`INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			 VALUES (?, ?, 'colab', ?, 'G4-Blackwell-96GB', 96.0, 12.35, 'running', 'live', ?, ?, ?)`,
			nodeID, alias+"-node", acc.ID, nowISO, nowISO, nowISO,
		)
		if err != nil {
			t.Fatalf("写入测试节点失败: %v", err)
		}
		return acc.ID
	}

	activeID := seedAccWithNode("acc-active", "compute", "active", "node-rec-1")
	frozenID := seedAccWithNode("acc-frozen", "compute", "frozen", "node-rec-2")
	_ = seedAccWithNode("acc-paused", "compute", "paused", "node-rec-3")
	_ = seedAccWithNode("acc-storage", "storage", "active", "node-rec-4")

	// 反向断言 1：冻结账号直接同步也必须被阻断。
	if _, err := svc.SyncAccount(ctx, frozenID, "admin"); !errors.Is(err, ErrAccountFrozen) {
		t.Fatalf("反向断言失败：冻结账号同步应返回 ErrAccountFrozen，实际 %v", err)
	}

	// 反向断言 2：simulation 模式严格跳过，零云端调用。
	_, _ = store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"simulation"', ?)`, core.UTCNowISO())
	simIDs, err := svc.ListActiveColabAccountIDsForReconcile(ctx)
	if err != nil || len(simIDs) != 0 {
		t.Fatalf("反向断言失败：simulation 模式应返回空账号列表，实际 %v err=%v", simIDs, err)
	}
	simRun, err := svc.ReconcileActiveAccountsOnce(ctx)
	if err != nil || !simRun.Skipped || atomic.LoadInt32(&syncCalls) != 0 {
		t.Fatalf("反向断言失败：simulation 模式对账必须跳过零请求，run=%+v calls=%d", simRun, atomic.LoadInt32(&syncCalls))
	}

	// 切回 live 模式：仅 active 计算号入选，非 active 与 storage 严格跳过。
	_, _ = store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"live"', ?)`, core.UTCNowISO())
	liveIDs, err := svc.ListActiveColabAccountIDsForReconcile(ctx)
	if err != nil || len(liveIDs) != 1 || liveIDs[0] != activeID {
		t.Fatalf("活跃对账筛选不精确：got=%v want=[%s] err=%v", liveIDs, activeID, err)
	}

	// 反向断言 3：bus.DistLock 已被占用时应跳过防多实例重复对账。
	release, acquired, err := memBus.TryLock(ctx, BillingReconcileLockKey, time.Minute)
	if err != nil || !acquired {
		t.Fatalf("测试预占锁失败: err=%v", err)
	}
	lockedRun, err := svc.ReconcileActiveAccountsOnce(ctx)
	if err != nil || !lockedRun.SkippedLocked || atomic.LoadInt32(&syncCalls) != 0 {
		t.Fatalf("反向断言失败：锁被占用时必须跳过，run=%+v calls=%d", lockedRun, atomic.LoadInt32(&syncCalls))
	}
	release()

	// 正向验证 StartBillingReconciler 后台周期协程自动触发并响应 ctx 取消优雅退出。
	bgCtx, bgCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		svc.StartBillingReconciler(bgCtx)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && atomic.LoadInt32(&syncCalls) == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	bgCancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("StartBillingReconciler 未在 ctx 取消后及时优雅退出")
	}
	if atomic.LoadInt32(&syncCalls) < 1 {
		t.Fatalf("StartBillingReconciler 应至少完成 1 次自动对账，实际 %d", atomic.LoadInt32(&syncCalls))
	}
}
