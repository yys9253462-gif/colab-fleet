package accounts

import (
	"encoding/json"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"testing"
	"time"
)

func TestR44ConfirmedEmailUpdatesOnlyBoundLiveCards(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		svc, st, _, _ := newTestEnv(t, core.ModeLive)
		ctx := t.Context()
		a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "归属", Email: "old@example.invalid", Tier: "pro", Role: "compute"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		old := core.HashToken(a.Email)
		for _, state := range []string{"running", "warm", "orphan", "stopped"} {
			verified := 0
			if state == "stopped" {
				verified = 1
			}
			if _, err = st.SQL.Exec("INSERT INTO pool_nodes(id,name,account_id,gpu_type,colab_endpoint,status,mode,verified_stopped,last_heartbeat_at,created_at,updated_at,account_owner_hash) VALUES(?, 'test', ?, 'T4',?,?,'live',?,'2026-01-01','2026-01-01','2026-01-01',?)", state, a.ID, state, state, verified, old); err != nil {
				t.Fatal(err)
			}
		}
		var in AccountUpdateInput
		raw, _ := json.Marshal(map[string]any{"email": "new@example.invalid", "confirm_node_owner_change": confirmed})
		if err = json.Unmarshal(raw, &in); err != nil {
			t.Fatal(err)
		}
		_, err = svc.UpdateAccount(ctx, a.ID, in, "admin")
		if confirmed && err != nil || !confirmed && !errors.Is(err, ErrConflict) {
			t.Errorf("持卡邮箱变更确认=%t，错误 %v", confirmed, err)
		}
		for _, state := range []string{"running", "warm", "orphan", "stopped"} {
			var got string
			want := old
			if confirmed && state != "stopped" {
				want = core.HashToken("new@example.invalid")
			}
			if err = st.Reader().QueryRow("SELECT account_owner_hash FROM pool_nodes WHERE id=?", state).Scan(&got); err != nil || got != want {
				t.Errorf("确认=%t，节点 %s 的身份未按登记变更更新", confirmed, state)
			}
		}
		tx, err := st.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = pool.BindNodeOwner(ctx, tx, a.ID, "running", "unexpected@example.invalid"); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var hash string
		if err = st.Reader().QueryRow("SELECT account_owner_hash FROM pool_nodes WHERE id='running'").Scan(&hash); err != nil || hash == core.HashToken("unexpected@example.invalid") {
			t.Error("普通同步不应覆盖身份")
		}
	}
}
func TestR44SyncClosesOnlyMissingWinnerNotices(t *testing.T) {
	for _, kind := range []string{"清单归零", "仍有其他卡", "清单读取失败", "仍有收费"} {
		t.Run(kind, func(t *testing.T) {
			fx := stagedSyncResponse{balance: 100}
			switch kind {
			case "仍有其他卡":
				fx.nodes = []colab.ListedAssignment{{Endpoint: "other", Accelerator: "T4"}}
				fx.rate = 1.96
			case "清单读取失败":
				fx.failure = errors.New("读取失败")
			case "仍有收费":
				fx.rate = 1.96
			}
			svc, st, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }))
			ctx := t.Context()
			a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "清单", Email: "sync@example.invalid", Tier: "pro", Role: "compute", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			for _, ep := range []string{"gone", "other"} {
				data, _ := json.Marshal(map[string]string{"account_id": a.ID, "mode": "live", "endpoint": ep})
				if _, err = st.SQL.Exec("INSERT INTO audit_logs(id,action,resource,status,metadata_json,created_at) VALUES(?,'racer.winner_unlocated','task','warning',?,?)", ep, string(data), time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)); err != nil {
					t.Fatal(err)
				}
			}
			_, err = svc.SyncAccount(ctx, a.ID, "admin")
			want := 0
			if kind == "清单归零" || kind == "仍有其他卡" {
				// P2-18：清单归零时两条均由缺失关闭；仍有其他卡时 gone 因缺失关闭、other 因同步纳管入池对称关闭。
				want = 2
			}
			if err != nil && want > 0 {
				t.Fatal(err)
			}
			var n int
			if err = st.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='pool.winner_reviewed' AND actor='system'").Scan(&n); err != nil || n != want {
				t.Errorf("自动关闭记录=%d，期望 %d，错误 %v", n, want, err)
			}
			if kind == "仍有其他卡" {
				var adopted int
				if err = st.Reader().QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint='other' AND status='running'", a.ID).Scan(&adopted); err != nil || adopted != 1 {
					t.Errorf("在线端点 other 未被同步纳管入池：adopted=%d err=%v", adopted, err)
				}
			}
		})
	}
}

func TestR44SyncRespectsManualKeepAliveOff(t *testing.T) {
	ctx := t.Context()
	fx := stagedSyncResponse{balance: 100, rate: 1.96, nodes: []colab.ListedAssignment{{Endpoint: "still-here", Accelerator: "T4"}}}
	svc, st, v, b := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }))
	a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "重新纳管", Email: "check@example.invalid", CUBalance: 100, CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.SyncAccount(ctx, a.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	var id string
	if err = st.Reader().QueryRow("SELECT id FROM pool_nodes WHERE account_id=?", a.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ps := pool.NewService(st, v, b, b, core.ModeLive, nil)
	if _, err = ps.ToggleKeepAlive(ctx, id, pool.KeepAliveToggleRequest{Enabled: false}, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=0,created_at='2026-01-01',updated_at='2026-01-01' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.SyncAccount(ctx, a.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	n, err := ps.GetNode(ctx, id)
	if err != nil || n.Status != "running" || n.KeepAliveEnabled {
		t.Errorf("同步恢复时覆盖手动关闭，状态=%s，保活=%v，%v", n.Status, n.KeepAliveEnabled, err)
	}
}
