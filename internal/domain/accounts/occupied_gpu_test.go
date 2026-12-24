package accounts

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestAccountViewsReportOccupiedGPUsInCurrentMode(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	busy, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "占用", Email: "busy@example.invalid"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	idle, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "空闲", Email: "idle@example.invalid"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
		(id,name,account_id,source_type,gpu_type,status,mode,verified_stopped,last_heartbeat_at,created_at,updated_at)
		VALUES
		('online','n',?1,'colab','Tesla T4','running','live',0,'','',''),
		('warm','n',?1,'colab','A100','warm','live',0,'','',''),
		('orphan','n',?1,'colab','L4','orphan','live',0,'','',''),
		('ssh','n',?2,'ssh','H100','running','live',0,'','',''),
		('cpu','n',?2,'colab','CPU','running','live',0,'','',''),
		('tpu','n',?2,'colab','V6E1','running','live',0,'','',''),
		('stopped','n',?2,'colab','G4','stopped','live',0,'','',''),
		('simulation','n',?2,'colab','H100','running','simulation',0,'','','')`, busy.ID, idle.ID)
	if err != nil {
		t.Fatal(err)
	}
	check := func(account AccountOut, want int) {
		t.Helper()
		b, err := json.Marshal(account)
		if err != nil {
			t.Fatal(err)
		}
		var view struct {
			Count *int `json:"active_gpu_count"`
		}
		if err := json.Unmarshal(b, &view); err != nil {
			t.Fatal(err)
		}
		if view.Count == nil {
			t.Fatalf("账号 %s 缺少 active_gpu_count", account.Alias)
		}
		if *view.Count != want {
			t.Errorf("账号 %s 的占用显卡数为 %d，预期 %d", account.Alias, *view.Count, want)
		}
	}
	list, err := svc.ListAccounts(ctx)
	if err != nil || len(list.Items) != 2 {
		t.Fatalf("读取账号列表失败，err=%v", err)
	}
	for _, account := range list.Items {
		check(account, map[string]int{busy.ID: 3, idle.ID: 1}[account.ID])
	}
	detail, err := svc.GetAccount(ctx, busy.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(*detail, 3)
	updated, err := svc.UpdateAccount(ctx, busy.ID, AccountUpdateInput{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	check(*updated, 3)

	// A stopped but unverified cloud GPU is still occupied. SSH, CPU, TPU and
	// simulation-mode rows must not inflate the live GPU count.
	detail, err = svc.GetAccount(ctx, idle.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(*detail, 1)
	updated, err = svc.UpdateAccount(ctx, idle.ID, AccountUpdateInput{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	check(*updated, 1)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET verified_stopped=1 WHERE id='stopped' AND account_id=?`, idle.ID); err != nil {
		t.Fatal(err)
	}
	detail, err = svc.GetAccount(ctx, idle.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(*detail, 0)
	list, err = svc.ListAccounts(ctx)
	if err != nil || len(list.Items) != 2 {
		t.Fatalf("list after verified stop: err=%v", err)
	}
	for _, account := range list.Items {
		check(account, map[string]int{busy.ID: 3, idle.ID: 0}[account.ID])
	}

	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE account_id=?`, busy.ID); err != nil {
		t.Fatal(err)
	}
	detail, err = svc.GetAccount(ctx, busy.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(*detail, 0)
}
