package pool

import (
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"testing"
	"time"
)

func TestR33SettlementMixedTimes(t *testing.T) {
	e := newPoolTestEnv(t)
	tx, err := e.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO pool_nodes(id,name,account_id,gpu_type,status,verified_stopped,cu_per_hour,last_heartbeat_at,created_at,updated_at,stopped_at) VALUES
 ('old','old','a','T4','stopped',1,10,'','2026-12-10 00:00:00','2026-12-10 03:00:00','2026-12-10T01:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []string{"2026-12-10 02:00:00", "2026-12-10 10:00:00+08:00"} {
		if _, err := tx.Exec("INSERT INTO ledger_records(id,account_id,gpu_type,cu_consumed,mode,note,created_at) VALUES(?,'a','T4',4,'live',?,?)", at, LiveBalanceSyncLedgerNotePrefix, at); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := ComputeStopSettlement(t.Context(), tx, "a", "new", "live", 10, "2026-12-10T01:30:00Z", time.Date(2026, 12, 10, 2, 30, 0, 0, time.UTC))
	if err != nil || plan.AlreadySyncedCU != 8 || plan.SettledCU != 2 {
		t.Errorf("%+v %v", plan, err)
	}
	if _, balance, _, err := cu.Settle(t.Context(), tx, "deleted", 2, time.Now()); err != nil || balance != 0 {
		t.Errorf("孤儿停机结算 %v %v", balance, err)
	}
}
func TestR33SSHCredentialSwitch(t *testing.T) {
	e := newPoolTestEnv(t)
	at := "key"
	h := "example.org"
	u := "user"
	n := NodeOut{SSHAuthType: &at, SSHHost: &h, SSHUser: &u, SSHPort: 22}
	var sets []string
	var args []any
	changed, _, err := e.svc.appendSSHUpdates(t.Context(), n, &sets, &args, UpdateNodeRequest{SSHAuthType: &at, SSHHost: &h, SSHUser: &u})
	if changed || err != nil {
		t.Errorf("原样保存断开隧道 %v %v", changed, err)
	}
	password := "password"
	_, _, err = e.svc.appendSSHUpdates(t.Context(), n, &sets, &args, UpdateNodeRequest{SSHAuthType: &password})
	if !errors.Is(err, ErrInvalidInput) {
		t.Errorf("切换凭据未拦截 %v", err)
	}
}

func TestR33ProbeChangedRow(t *testing.T) {
	n := NodeOut{UpdatedAt: "2026-12-10T02:00:00Z", CreatedAt: "2026-12-10T01:00:00Z"}
	applyRemoteObservationWithChangeHint(&n, RemoteNodeObservation{Models: []string{"old"}}, time.Date(2026, 12, 10, 2, 0, 1, 0, time.UTC), true)
	if len(n.RemoteModels) > 0 {
		t.Fatal("旧观测覆盖新行")
	}
}
func TestR33StopGuardRace(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "a", "n", 100, 10, time.Now().UTC().Format(time.RFC3339), "")
	if _, err := e.store.SQL.Exec("CREATE TRIGGER raced AFTER INSERT ON training_node_guards BEGIN UPDATE pool_nodes SET lock_holder='new' WHERE id=NEW.node_id; END"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.StopNode(t.Context(), "n", StopNodeRequest{}, "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("锁已认领仍停机 %v", err)
	}
}
func TestR33ClaimReadFailure(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "a", "n", 100, 10, time.Now().UTC().Format(time.RFC3339), "")
	if _, err := e.store.SQL.Exec("CREATE TRIGGER corrupt AFTER UPDATE OF lock_holder ON pool_nodes BEGIN UPDATE pool_nodes SET vram_used_gb='bad' WHERE id=NEW.id; END"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.ClaimNodeLock(t.Context(), "n", "mine"); err == nil {
		t.Fatal("未触发回查异常")
	}
	var locked bool
	if err := e.store.SQL.QueryRow("SELECT lock_holder IS NOT NULL FROM pool_nodes WHERE id='n'").Scan(&locked); err != nil || locked {
		t.Fatalf("残留独占锁 %v %v", locked, err)
	}
}

func TestR33MissingGuardNodeMapped(t *testing.T) {
	for _, op := range []string{"stop", "delete"} {
		t.Run(op, func(t *testing.T) {
			e := newPoolTestEnv(t)
			seedAccountAndColabNode(t, e.store, "a", "n", 100, 10, time.Now().UTC().Format(time.RFC3339), "")
			if _, err := e.store.SQL.Exec(`INSERT INTO training_node_guards(token,node_id,expires_at) VALUES('old','n',0);
 CREATE TRIGGER disappear AFTER DELETE ON training_node_guards WHEN OLD.token='old' BEGIN DELETE FROM pool_nodes WHERE id='n'; END;`); err != nil {
				t.Fatal(err)
			}
			var err error
			if op == "stop" {
				_, err = e.svc.StopNode(t.Context(), "n", StopNodeRequest{}, "test")
			} else {
				err = e.svc.ForceDeleteNode(t.Context(), "n", "test")
			}
			if !errors.Is(err, ErrNodeNotFound) || e.op.releaseCalls != 0 {
				t.Errorf("并发删除未映射或错误释放 %v", err)
			}
			var n int
			if err := e.store.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE id='n'").Scan(&n); err != nil || n != 1 {
				t.Errorf("缺卡时保护事务未回滚 %d %v", n, err)
			}
		})
	}
}
