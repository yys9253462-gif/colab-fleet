package accounts

import (
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 手工入批与删批都不能改变官方扣费的计算起点。
func TestP1A04ManualBatchDoesNotShiftOfficialBaseline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		second        float64
		deleteBatches bool
		wantCharge    float64
	}{
		{"手工入批后官方不变", 100, false, 0},
		{"删除批次后官方下降", 99, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			upstream := &stagedSyncResponse{balance: 100, rate: 3, nodes: []colab.ListedAssignment{{Endpoint: "ep-a04", Accelerator: "L4"}}}
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }))
			a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "手工批次", Email: "a04@example.invalid", CUBalance: 100, CredentialsJSON: map[string]any{
				"access_token": "fixture", "expires_at": now.Add(2 * time.Hour).Format(time.RFC3339),
			}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.SyncAccount(ctx, a.ID, "test"); err != nil {
				t.Fatal(err)
			}
			before := readSyncedState(t, store, a.ID)
			if tc.deleteBatches {
				rows, err := store.Reader().Query(`SELECT id FROM cu_batches WHERE account_id=?`, a.ID)
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for rows.Next() {
					var id string
					_ = rows.Scan(&id)
					ids = append(ids, id)
				}
				rows.Close()
				for _, id := range ids {
					if _, err := svc.DeleteBatch(ctx, a.ID, id, "test"); err != nil {
						t.Fatal(err)
					}
				}
			} else if _, err := svc.AddBatch(ctx, a.ID, AddBatchInput{GrantedCU: 1, Note: "手工补"}, "test"); err != nil {
				t.Fatal(err)
			}
			now = now.Add(20 * time.Minute)
			upstream.balance = tc.second
			if _, err := svc.SyncAccount(ctx, a.ID, "test"); err != nil {
				t.Fatal(err)
			}
			after := readSyncedState(t, store, a.ID)
			charge := after.charges - before.charges
			if charge != tc.wantCharge || after.official != tc.second {
				t.Fatalf("官方扣费起点被本地批次改写：official=100->%.0f syncDebit=%.2f want=%.2f balance=%.2f", tc.second, charge, tc.wantCharge, after.balance)
			}
		})
	}
}
