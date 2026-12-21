// 包 mcp S68 专项回归测试：验证 TC-08（MCP billing_summary 非标准时间戳与主账本对齐）、四层续航扩展字段及 list_nodes/list_accounts 口径收口。
package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
)

func TestS68_TC08_MCPBillingWindow_FourLayerRunway_And_NodeServerNow(t *testing.T) {
	ctx := context.Background()
	store, router, _, key, _ := setupMCPTest(t)

	for _, q := range []string{`DELETE FROM pool_nodes`, `DELETE FROM cu_batches`, `DELETE FROM ledger_records`, `DELETE FROM accounts`} {
		if _, err := store.SQL.ExecContext(ctx, q); err != nil {
			t.Fatalf("清理测试夹具失败 %s: %v", q, err)
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	nowISO := now.Format(time.RFC3339)

	// 写入 TC-06 账号池 + 1 张无主卡（排除）。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at) VALUES
		('acc-m1', '号1', 'm1@example.invalid', 'pro', 'compute', 'active', 20.0, 20.0, 10.0, ?, ?),
		('acc-m2', '号2', 'm2@example.invalid', 'pro_plus', 'compute', 'active', 100.0, 100.0, 10.0, ?, ?),
		('acc-m3', '号3闲置', 'm3@example.invalid', 'pro', 'compute', 'active', 80.0, 80.0, 0.0, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at) VALUES
		('n-m1', '卡1', 'colab', 'acc-m1', 'A100-40GB', 10.0, 'running', 'live', ?, ?, ?),
		('n-m2', '卡2', 'colab', 'acc-m2', 'A100-40GB', 10.0, 'running', 'live', ?, ?, ?),
		('n-m-orphan', '无主卡', 'colab', '', 'H100-80GB', 15.0, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	// TC-08：写入 3 条不同格式时间戳的今日消耗流水（标准 Z、空格分隔、带 +08:00 时区，对应同一 UTC 当日）。
	utcTodayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 5, 0, 0, time.UTC)
	spaceTS := utcTodayStart.Format("2006-01-02 15:04:05")
	cstLoc := time.FixedZone("CST", 8*3600)
	tzTS := utcTodayStart.In(cstLoc).Format("2006-01-02T15:04:05+08:00")
	stdTS := utcTodayStart.Format(time.RFC3339)
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records(id, account_id, account_alias, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
		('l-std', 'acc-m1', '号1', 'A100-40GB', 30, 3.0, 0, 'live', '标准Z', ?),
		('l-spc', 'acc-m1', '号1', 'A100-40GB', 30, 4.0, 0, 'live', '空格分隔', ?),
		('l-tz',  'acc-m1', '号1', 'A100-40GB', 30, 5.0, 0, 'live', '时区偏移', ?)`,
		stdTS, spaceTS, tzTS); err != nil {
		t.Fatal(err)
	}

	ledgerSvc := ledger.NewService(store, nil, core.Settings{Mode: core.ModeLive})
	ledSum, err := ledgerSvc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatalf("ledger.GetSummary 失败: %v", err)
	}

	// 1. 验证 MCP get_billing_summary 与主账本完全一致（今日 12.0、窗口 12.0 及四层扩展字段）。
	billRec := postRPC(router, key, `{"jsonrpc":"2.0","id":201,"method":"tools/call","params":{"name":"get_billing_summary","arguments":{"days":7}}}`)
	if billRec.Code != http.StatusOK {
		t.Fatalf("get_billing_summary HTTP=%d body=%s", billRec.Code, billRec.Body.String())
	}
	var billResp struct {
		Result struct {
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(billRec.Body.Bytes(), &billResp); err != nil {
		t.Fatal(err)
	}
	scBill := billResp.Result.StructuredContent
	if scBill["today_cu_spent"] != ledSum.TodayConsumedCU || scBill["today_cu_spent"] != 12.0 {
		t.Fatalf("TC-08 失败：MCP today_cu_spent(%v) 与主账本(%.4f)不一致（期望 12.0）", scBill["today_cu_spent"], ledSum.TodayConsumedCU)
	}
	if scBill["window_cu_spent"] != ledSum.WindowConsumedCU || scBill["window_cu_spent"] != 12.0 {
		t.Fatalf("TC-08 失败：MCP window_cu_spent(%v) 与主账本(%.4f)不一致（期望 12.0）", scBill["window_cu_spent"], ledSum.WindowConsumedCU)
	}
	if scBill["min_active_account_runway_hours"] != 2.0 ||
		scBill["active_pool_runway_hours"] != 6.0 ||
		scBill["idle_standby_cu_balance"] != 80.0 ||
		scBill["runway_burn_rate_cu_per_hour"] != 20.0 {
		t.Fatalf("MCP get_billing_summary 四层续航扩展字段不符预期：%+v", scBill)
	}

	// 2. 验证 MCP pool_overview 四层续航扩展字段完全同源。
	ovRec := postRPC(router, key, `{"jsonrpc":"2.0","id":202,"method":"tools/call","params":{"name":"pool_overview","arguments":{}}}`)
	var ovResp struct {
		Result struct {
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(ovRec.Body.Bytes(), &ovResp)
	scOv := ovResp.Result.StructuredContent
	if scOv["min_active_account_runway_hours"] != 2.0 ||
		scOv["active_pool_runway_hours"] != 6.0 ||
		scOv["idle_standby_cu_balance"] != 80.0 ||
		scOv["runway_burn_rate_cu_per_hour"] != 20.0 {
		t.Fatalf("MCP pool_overview 四层续航扩展字段不符预期：%+v", scOv)
	}

	// 3. 验证 MCP list_nodes 返回 estimated_runway_hours 与 server_now。
	nodesRec := postRPC(router, key, `{"jsonrpc":"2.0","id":203,"method":"tools/call","params":{"name":"list_nodes","arguments":{}}}`)
	var nodesResp struct {
		Result struct {
			StructuredContent struct {
				Items []map[string]any `json:"items"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(nodesRec.Body.Bytes(), &nodesResp)
	foundM1 := false
	for _, n := range nodesResp.Result.StructuredContent.Items {
		if n["id"] == "n-m1" {
			foundM1 = true
			if n["estimated_runway_hours"] != 2.0 || n["server_now"] == "" || n["server_now"] == nil {
				t.Fatalf("MCP list_nodes n-m1 缺少精确续航或 server_now：%+v", n)
			}
		}
	}
	if !foundM1 {
		t.Fatalf("MCP list_nodes 未返回 n-m1，body=%s", nodesRec.Body.String())
	}

	// 4. 验证演练模式下 MCP list_accounts 不残留实机旧燃速。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?) ON CONFLICT(key) DO UPDATE SET value_json='"simulation"'`, nowISO); err != nil {
		t.Fatal(err)
	}
	accRec := postRPC(router, key, `{"jsonrpc":"2.0","id":204,"method":"tools/call","params":{"name":"list_accounts","arguments":{}}}`)
	var accResp struct {
		Result struct {
			StructuredContent struct {
				Items []map[string]any `json:"items"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(accRec.Body.Bytes(), &accResp)
	for _, a := range accResp.Result.StructuredContent.Items {
		if burn, _ := a["burn_rate_per_hour"].(float64); burn != 0 {
			t.Fatalf("演练模式 MCP list_accounts 不得残留实机旧 burn_rate_per_hour=%v（账号 %v）", burn, a["id"])
		}
	}
}
