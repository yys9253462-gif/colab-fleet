package accounts

import (
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 旧网页同步路径：CPU 会话（加速器 NONE/CPU/空）不能登记成 T4 显卡节点。
func TestP1A03LegacySyncSkipsCPUSessions(t *testing.T) {
	for _, acc := range []string{"NONE", "CPU", ""} {
		t.Run("acc="+acc, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			upstream := stagedSyncResponse{balance: 100, rate: 0, nodes: []colab.ListedAssignment{{Endpoint: "ep-cpu", Accelerator: acc}}}
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return upstream, nil }))
			a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "CPU 会话", Email: "cpu@example.invalid", CUBalance: 100, CredentialsJSON: map[string]any{
				"access_token": "fixture", "expires_at": now.Add(time.Hour).Format(time.RFC3339),
			}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.SyncAccount(ctx, a.ID, "test"); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE account_id=?`, a.ID).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				var gpu string
				var vram, rate float64
				_ = store.Reader().QueryRow(`SELECT gpu_type,vram_total_gb,cu_per_hour FROM pool_nodes WHERE account_id=?`, a.ID).Scan(&gpu, &vram, &rate)
				t.Fatalf("CPU 会话被登记进显卡池：nodes=%d gpu=%s vram=%.0f rate=%.2f", count, gpu, vram, rate)
			}
		})
	}
}
