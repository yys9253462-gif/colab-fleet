package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestMCPAccountBalancesMatchActiveBatchesWithoutWriting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(12 * time.Hour)
		now := time.Now().UTC()
		ctx := t.Context()
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "balances.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		gw := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
		key, err := gw.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "本地只读", Scopes: []string{"mcp_read"}})
		if err != nil {
			t.Fatal(err)
		}
		svc := mcp.NewService(store, mcp.WithDefaultMode(core.ModeLive), mcp.WithScopedKeyVerifier(func(ctx context.Context, raw string) (string, bool, int, error) {
			k, err := gw.VerifyGatewayKey(ctx, raw, "mcp_read")
			if err != nil {
				return "", false, http.StatusUnauthorized, err
			}
			return k.ID, true, http.StatusOK, nil
		}))
		router := chi.NewRouter()
		mcp.MountMCP(router, svc)
		add := func(query string, args ...any) {
			t.Helper()
			if _, err := store.SQL.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		for _, a := range []struct {
			id     string
			cached float64
		}{{"micro", 900}, {"high", 1}, {"zero", 0}, {"unknown", 999}} {
			add("INSERT INTO accounts(id,alias,email,cu_balance,created_at,updated_at) VALUES(?,?,?,?,?,?)", a.id, a.id, a.id+"@example.invalid", a.cached, now.Format(time.RFC3339), now.Format(time.RFC3339))
		}
		add("UPDATE accounts SET cli_profile_dir='fixture-env' WHERE id='unknown'")
		add("INSERT INTO cli_account_environments(id,alias,expires_at,result_status,account_id,balance_synced) VALUES('fixture-env','测试',?,'registered','unknown',0)", now.AddDate(0, 0, 1).Format(time.RFC3339))
		for _, b := range []struct {
			id, acct, expires string
			value             float64
		}{
			{"old", "micro", now.Add(-time.Hour).Format(time.RFC3339), 899.999},
			{"tiny", "micro", now.Add(time.Hour).Format(time.RFC3339), 0.001},
			{"legacy", "high", now.Add(time.Hour).Format("2006-01-02 15:04:05"), 3},
			{"offset", "high", now.Add(-time.Hour).In(time.FixedZone("plus8", 8*3600)).Format(time.RFC3339), 100},
			{"normal", "high", now.Add(time.Hour).Format(time.RFC3339), 2},
		} {
			add("INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,note,expiry_confirmed) VALUES(?,?,?,?,?,?,'',1)", b.id, b.acct, b.value, b.value, now.AddDate(0, 0, -2).Format(time.RFC3339), b.expires)
		}
		call := func(name string, args map[string]any) map[string]any {
			t.Helper()
			request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
			if err != nil {
				t.Fatal(err)
			}
			rec := postRPC(router, key.RawKey, string(request))
			var reply struct {
				Result struct {
					IsError bool           `json:"isError"`
					Data    map[string]any `json:"structuredContent"`
				} `json:"result"`
			}
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &reply) != nil || reply.Result.IsError || reply.Result.Data == nil {
				t.Fatalf("%s 不成功", name)
			}
			return reply.Result.Data
		}
		items, ok := call("list_accounts", map[string]any{})["items"].([]any)
		if !ok {
			t.Fatal("账号列表不是数组")
		}
		wants := []struct {
			id       string
			bal      float64
			reported bool
		}{{"high", 5, true}, {"micro", 0.001, true}, {"zero", 0, true}, {"unknown", 999, false}}
		if len(items) != len(wants) {
			t.Fatalf("账号数 %d", len(items))
		}
		for i, w := range wants {
			row := items[i].(map[string]any)
			if row["id"] != w.id || row["cu_balance"] != w.bal || row["cu_balance_reported"] != w.reported {
				t.Errorf("第 %d 项：编号 %v、余额 %v、上报状态 %v", i+1, row["id"], row["cu_balance"], row["cu_balance_reported"])
			}
		}
		for _, name := range []string{"pool_overview", "get_billing_summary"} {
			got := call(name, map[string]any{})
			if got["total_cu_balance"] != 5.001 || got["dispatchable_cu_remaining"] != 5.001 {
				t.Errorf("%s 有效/可调度余额 %v/%v，应均为 5.001", name, got["total_cu_balance"], got["dispatchable_cu_remaining"])
			}
		}
		panel := ledger.NewService(store, nil, core.Settings{Mode: core.ModeLive})
		panel.SetNowFunc(func() time.Time { return now })
		summary, err := panel.GetSummary(ctx, "live", 7)
		if err != nil || summary.TotalCUBalance != 5.001 {
			t.Errorf("账本页总余额 %v，错误 %v", summary.TotalCUBalance, err)
		}
		var cached, expired float64
		if err := store.Reader().QueryRow("SELECT cu_balance,remaining_cu FROM accounts JOIN cu_batches ON cu_batches.account_id=accounts.id WHERE accounts.id='micro' AND cu_batches.id='old'").Scan(&cached, &expired); err != nil || cached != 900 || expired != 899.999 {
			t.Fatalf("只读调用改写了余额或历史批次：%v", err)
		}
		// 排在原始余额和编号末尾的账号，在套用状态过滤与 200 条上限时仍有机会入选。
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for i := range 205 {
			id := fmt.Sprintf("frozen-%03d", i)
			if _, err := tx.ExecContext(ctx, "INSERT INTO accounts(id,alias,email,status,cu_balance,created_at,updated_at) VALUES(?,?,?,'frozen',1,'','')", id, id, id+"@example.invalid"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,note) VALUES('rank','frozen-204',50,50,'',?,'')", now.Add(time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		filtered := call("list_accounts", map[string]any{"status": "frozen"})
		ranked, ok := filtered["items"].([]any)
		if !ok || len(ranked) != 200 || filtered["total"] != float64(200) || ranked[0].(map[string]any)["id"] != "frozen-204" {
			t.Fatalf("状态过滤后未按有效余额取前 200 项，数量 %d", len(ranked))
		}
	})
}
