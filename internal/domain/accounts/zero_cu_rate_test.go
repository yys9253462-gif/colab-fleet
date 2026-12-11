package accounts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestZeroCUT4OfficialRateSurvivesAccountSync(t *testing.T) {
	ctx := context.Background()
	var rate float64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			_ = json.NewEncoder(w).Encode(map[string]any{"currentBalance": 0, "consumptionRateHourly": rate, "assignmentsCount": 1})
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(`{"assignments":[{"accelerator":"T4","endpoint":"zero-test","variant":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{BaseURL: upstream.URL, HTTPClient: upstream.Client()})
	}))
	account, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "零余额测试", Email: "zero@example.invalid", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	first, err := svc.SyncAccount(ctx, account.ID, "test")
	if err != nil || len(first.SyncedNodes) != 1 {
		t.Fatalf("创建普通 T4 快照失败: %v", err)
	}
	if first.SyncedNodes[0].CUPerHour <= 0 {
		t.Fatal("普通 T4 缺少参考费率")
	}
	if _, err = store.SQL.Exec("UPDATE pool_nodes SET zero_cu_t4=1 WHERE id=?", first.SyncedNodes[0].ID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []float64{0, 1.5, 0} {
		rate = want
		snapshot, err := svc.SyncAccount(ctx, account.ID, "test")
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshot.SyncedNodes[0].CUPerHour; got != want || snapshot.Account.BurnRatePerHour != want {
			t.Fatalf("官方费率 %v，节点费率 %v，账号费率 %v", want, got, snapshot.Account.BurnRatePerHour)
		}
	}
}
