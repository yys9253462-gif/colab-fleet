package accounts

import (
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// P1-12：本周期手工追加的批次在下次同步前到期，不能与手工净变动双重扣减而吞掉真实官方扣费。
func TestS53P112ExpiredManualBatchKeepsOfficialCharge(t *testing.T) {
	for _, observer := range []string{"同步自己发现到期", "账号列表先落库", "清理过期批次", "手工删批前落库"} {
		t.Run(observer, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			upstream := &stagedSyncResponse{balance: 100, rate: 3, nodes: []colab.ListedAssignment{{Endpoint: "ep-p112", Accelerator: "L4"}}}
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }))
			a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "手工临期", Email: "p112@example.invalid", CUBalance: 100, CredentialsJSON: map[string]any{
				"access_token": "fixture", "expires_at": now.Add(72 * time.Hour).Format(time.RFC3339),
			}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.SyncAccount(ctx, a.ID, "test"); err != nil {
				t.Fatal(err)
			}
			before := readSyncedState(t, store, a.ID)
			if _, err := svc.AddBatch(ctx, a.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1, Note: "手工临期"}, "test"); err != nil {
				t.Fatal(err)
			}
			now = now.Add(2 * 24 * time.Hour)
			switch observer {
			case "账号列表先落库":
				if _, err := svc.ListAccounts(ctx); err != nil {
					t.Fatal(err)
				}
			case "清理过期批次":
				if _, err := svc.DeleteExpiredBatches(ctx, a.ID, "test"); err != nil {
					t.Fatal(err)
				}
			case "手工删批前落库":
				// 再追加一笔并删掉，删批前的重算会先清零到期批次。
				out, err := svc.AddBatch(ctx, a.ID, AddBatchInput{GrantedCU: 5, Note: "临时"}, "test")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := svc.DeleteBatch(ctx, a.ID, out.ID, "test"); err != nil {
					t.Fatal(err)
				}
			}
			upstream.balance = 80
			if _, err := svc.SyncAccount(ctx, a.ID, "test"); err != nil {
				t.Fatal(err)
			}
			after := readSyncedState(t, store, a.ID)
			if charge := after.charges - before.charges; charge != 20 || after.balance != 80 {
				t.Fatalf("真实官方扣费被吞：charge=%.2f want=20 balance=%.2f adjustments=%.2f", charge, after.balance, after.adjustments-before.adjustments)
			}
		})
	}
}
