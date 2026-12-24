package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
)

func TestPoolOverviewMatchesLedgerForBillableNodes(t *testing.T) {
	ctx := context.Background()
	store, router, _, key, _ := setupMCPTest(t)
	ledgerSvc := ledger.NewService(store, nil, core.Settings{Mode: core.ModeLive})
	// 夹具另有两张运行中的云端卡，各 12.35 CU/h。自有、已确认停机及其他模式节点即使有标称费率也不计入。
	_, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
		(id, name, source_type, gpu_type, status, verified_stopped, mode, cu_per_hour, last_heartbeat_at, created_at, updated_at) VALUES
		('warm','热池','colab','T4','warm',0,'live',1.5,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		('orphan','游离卡','colab','T4','orphan',0,'live',2.3456,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		('ssh','自有主机','ssh','T4','running',0,'live',100,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		('stopped','已停卡','colab','T4','stopped',1,'live',200,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		('simulation','演练卡','colab','T4','orphan',0,'simulation',300,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}

	check := func(t *testing.T, mode string, wantRate float64, wantRunning, wantWarm int) {
		t.Helper()
		summary, err := ledgerSvc.GetSummary(ctx, mode, 1)
		if err != nil {
			t.Fatal(err)
		}
		if summary.ActiveBurnRatePerHour != wantRate {
			t.Fatalf("账本费率=%v，应为 %v", summary.ActiveBurnRatePerHour, wantRate)
		}
		rec := postRPC(router, key, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pool_overview","arguments":{}}}`)
		var response struct {
			Result struct {
				IsError  bool `json:"isError"`
				Overview struct {
					Rate    float64  `json:"total_burn_rate_per_hour"`
					Runway  *float64 `json:"estimated_runway_hours"`
					Running int      `json:"running_nodes"`
					Warm    int      `json:"warm_nodes"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != http.StatusOK || response.Result.IsError {
			t.Fatalf("MCP 工具调用失败：HTTP %d，%v", rec.Code, err)
		}
		got := response.Result.Overview
		if got.Rate != summary.ActiveBurnRatePerHour {
			t.Errorf("MCP 费率=%v，账本=%v", got.Rate, summary.ActiveBurnRatePerHour)
		}
		bill := postRPC(router, key, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_billing_summary","arguments":{"days":1}}}`)
		var billing struct {
			Result struct {
				IsError bool `json:"isError"`
				Summary struct {
					Rate   *float64 `json:"burn_rate_per_hour"`
					Runway *float64 `json:"estimated_runway_hours"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(bill.Body.Bytes(), &billing); err != nil || bill.Code != http.StatusOK || billing.Result.IsError || billing.Result.Summary.Rate == nil {
			t.Fatalf("MCP 账单工具未返回费率：HTTP %d，%v", bill.Code, err)
		}
		if rate := *billing.Result.Summary.Rate; rate != summary.ActiveBurnRatePerHour {
			t.Errorf("MCP 账单燃速=%v，账本燃速=%v", rate, summary.ActiveBurnRatePerHour)
		}
		if want := summary.EstimatedRunwayHours; want == nil {
			if billing.Result.Summary.Runway != nil {
				t.Errorf("账本无续航折算，MCP 账单摘要却给出 %.4f 小时续航", *billing.Result.Summary.Runway)
			}
		} else if billing.Result.Summary.Runway == nil || *billing.Result.Summary.Runway != *want {
			t.Errorf("MCP 账单续航=%v，账本=%.4f 小时", billing.Result.Summary.Runway, *want)
		}
		if want := summary.EstimatedRunwayHours; want == nil {
			if got.Runway != nil {
				t.Errorf("账本无计费节点，MCP 却给出 %.4f 小时续航", *got.Runway)
			}
		} else if got.Runway == nil {
			t.Errorf("MCP 缺少续航，账本=%.4f 小时", *want)
		} else if *got.Runway != *want {
			t.Errorf("MCP 续航=%.4f，账本=%.4f 小时", *got.Runway, *want)
		}
		if got.Running != wantRunning || got.Warm != wantWarm {
			t.Errorf("节点计数 running=%d、warm=%d，应为 %d、%d", got.Running, got.Warm, wantRunning, wantWarm)
		}
	}
	t.Run("运行与游离并存", func(t *testing.T) { check(t, "live", 28.5456, 3, 1) })
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped' WHERE source_type='colab' AND mode='live' AND id<>'stopped'`); err != nil {
		t.Fatal(err)
	}
	t.Run("未确认停机云卡保留计费燃速", func(t *testing.T) { check(t, "live", 28.5456, 1, 0) })
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET verified_stopped=1 WHERE source_type='colab' AND mode='live'`); err != nil {
		t.Fatal(err)
	}
	t.Run("全部云卡已停但账号仍有旧费率", func(t *testing.T) { check(t, "live", 0, 1, 0) })
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='orphan', verified_stopped=0, cu_per_hour=0.0005 WHERE id='orphan'`); err != nil {
		t.Fatal(err)
	}
	t.Run("只剩低费率游离卡", func(t *testing.T) { check(t, "live", 0.0005, 1, 0) })
	t.Run("演练费率与真实节点隔离", func(t *testing.T) {
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, core.UTCNowISO()); err != nil {
			t.Fatal(err)
		}
		check(t, "simulation", 300, 0, 0)
	})
}
