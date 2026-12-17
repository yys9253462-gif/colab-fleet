package accounts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// P1-22：公开接口账号的订阅子接口未启用时，同步仍要完成实例清单；权益刷新记为 api_disabled 而非查询失败。
func TestS53P122PublicSubscriptionDisabledDoesNotBlockSync(t *testing.T) {
	ctx := context.Background()
	var subscriptionCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1beta/subscription":
			subscriptionCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Colaboratory API has not been used","details":[{"reason":"SERVICE_DISABLED"}]}}`))
		case "/v1beta/runtimes":
			w.Write([]byte(`{"runtimes":[{"name":"runtimes/p122","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{PublicV1Beta: true, BaseURL: provider.URL, HTTPClient: provider.Client()})
	}))
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "p122", Email: "p122@example.invalid", Role: "compute", Tier: "pro", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "colab_api": "public_v1beta"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES (?,'live','fixture')`, acc.ID); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		out, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil || len(out.SyncedNodes) != 1 {
			t.Fatalf("第 %d 次同步被订阅探测阻断：%+v err=%v", i+1, out, err)
		}
	}
	if err := svc.refreshEntitlement(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := store.SQL.QueryRow(`SELECT colab_entitlements FROM accounts WHERE id=?`, acc.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if cache := decodeEntitlements(raw); cache.SubscriptionStatus != "api_disabled" {
		t.Fatalf("订阅子接口未启用应记为 api_disabled：%s", raw)
	}
	// 首轮同步与权益刷新各探测一次，24 小时缓存期内的第二次同步不再请求订阅接口。
	if n := subscriptionCalls.Load(); n > 2 {
		t.Fatalf("缓存期内重复请求订阅接口 %d 次", n)
	}
}
