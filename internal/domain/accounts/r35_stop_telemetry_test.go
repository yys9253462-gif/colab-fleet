package accounts

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"testing"
)

func TestR35AccountSyncInvalidatesStoppedGPU(t *testing.T) {
	for _, tc := range []struct {
		name         string
		hasStoppedAt bool
	}{{"标准列", true}, {"兼容分支", false}} {
		t.Run(tc.name, func(t *testing.T) {
			_, store, _, _ := newTestEnv(t, core.ModeSimulation)
			_, err := store.SQL.Exec(`INSERT INTO pool_nodes (id,name,source_type,account_id,gpu_type,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at,gpu_temperature_c,vram_used_gb,gpu_revision,gpu_sample_revision)
 VALUES ('n','n','colab','a','T4','running','ep','live','','','',68,15,7,6)`)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := store.SQL.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var stopped []string
			if err := markVanishedNodesStoppedTx(t.Context(), tx, "a", nil, []reconcileNode{{id: "n", ep: "ep"}}, core.UTCNowISO(), tc.hasStoppedAt, &stopped); err != nil {
				t.Fatal(err)
			}
			var valid bool
			if err := tx.QueryRow(`SELECT status='stopped' AND gpu_revision=8 AND gpu_sample_revision=8 AND vram_used_gb=0 AND gpu_temperature_c IS NULL FROM pool_nodes WHERE id='n'`).Scan(&valid); err != nil || !valid || len(stopped) != 1 {
				t.Fatalf("节点停止后显卡快照未同步作废，停止数 %d，err=%v", len(stopped), err)
			}
		})
	}
}
