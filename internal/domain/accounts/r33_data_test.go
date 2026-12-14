package accounts

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"testing"
	"time"
)

func TestR33DelayedMixedTimes(t *testing.T) {
	_, store, _, _ := newTestEnv(t, core.ModeLive)
	tx, err := store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO pool_nodes(id,name,account_id,gpu_type,status,cu_per_hour,verified_stopped,last_heartbeat_at,created_at,updated_at,stopped_at) VALUES
 ('old','old','a','T4','stopped',10,1,'','2026-12-10 00:00:00','2026-12-10 03:00:00','2026-12-10T01:00:00Z'),
 ('new','new','a','T4','stopped',10,1,'','2026-12-10 02:00:00','2026-12-10 03:00:00','2026-12-10T03:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	card, err := lookupStoppedNodeForDelayedBillingTx(t.Context(), tx, "a", end.Add(-150*time.Minute), end, 3)
	if err != nil || card == nil || card.id != "new" {
		t.Errorf("延迟归属 %+v %v", card, err)
	}
}
