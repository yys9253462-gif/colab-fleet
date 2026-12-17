// 本文件为 S55-P1-22（M15-04/X6-03）跨包一致性回归测试：验证账号列表、账本汇总与 MCP pool_overview/get_billing_summary 四者续航口径 100% 同源。
package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
)

func TestS55M1504MCPRunwayDenominatorMatchesAccountsAndLedger(t *testing.T) {
	ctx := context.Background()
	store, router, _, key, _ := setupMCPTest(t)

	// 清空默认夹具账号与节点，构造精准隔离场景。
	for _, q := range []string{`DELETE FROM pool_nodes`, `DELETE FROM cu_batches`, `DELETE FROM accounts`} {
		if _, err := store.SQL.ExecContext(ctx, q); err != nil {
			t.Fatalf("清理夹具失败 %s: %v", q, err)
		}
	}

	now := time.Now().UTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	futureExp := now.AddDate(0, 0, 30).Format("2006-01-02T15:04:05Z")

	// 插入：1 个零余额已上报活跃算力号（无卡）、1 个未同步 CLI 账号（持卡 6.0 CU/h）、1 个冻结账号（持卡 4.0 CU/h）。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, cu_balance, cu_total_granted, created_at, updated_at) VALUES
		('acc-zero', '零余额算力号', 'zero@example.invalid', 'pro', 'compute', 'active', '', 0.0, 50.0, ?, ?),
		('acc-cli-unsynced', '未同步CLI号', 'cli@example.invalid', 'pro', 'compute', 'active', 'env-mcp-unsynced', 0.0, 0.0, ?, ?),
		('acc-frozen', '冻结持卡号', 'frz@example.invalid', 'pro', 'compute', 'frozen', '', 100.0, 100.0, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatalf("写入测试账号失败：%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id, balance_synced)
		VALUES ('env-mcp-unsynced', '未同步CLI号', ?, 'registered', 'acc-cli-unsynced', 0)`, futureExp); err != nil {
		t.Fatalf("写入未同步 CLI 环境失败：%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at) VALUES
		('node-cli', '未同步卡', 'colab', 'acc-cli-unsynced', 'L4-24GB', 6.0, 'running', 'live', ?, ?, ?),
		('node-frz', '冻结号卡', 'colab', 'acc-frozen', 'T4-16GB', 4.0, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatalf("写入测试节点失败：%v", err)
	}

	vault := core.NewVaultWithSecret(t.TempDir(), "s55-m1504-test-secret-only")
	accSvc := accounts.NewService(store, vault, nil, core.Settings{Mode: core.ModeLive})
	ledgerSvc := ledger.NewService(store, nil, core.Settings{Mode: core.ModeLive})

	assertFourWayParity := func(t *testing.T, label string, wantBurn float64, wantRunway *float64) {
		t.Helper()
		accList, err := accSvc.ListAccounts(ctx)
		if err != nil {
			t.Fatalf("%s ListAccounts 失败：%v", label, err)
		}
		ledSum, err := ledgerSvc.GetSummary(ctx, "live", 7)
		if err != nil {
			t.Fatalf("%s ledger.GetSummary 失败：%v", label, err)
		}

		// MCP pool_overview
		ovRec := postRPC(router, key, `{"jsonrpc":"2.0","id":101,"method":"tools/call","params":{"name":"pool_overview","arguments":{}}}`)
		var ovResp struct {
			Result struct {
				IsError bool `json:"isError"`
				Data    struct {
					BurnRate float64  `json:"total_burn_rate_per_hour"`
					Runway   *float64 `json:"estimated_runway_hours"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(ovRec.Body.Bytes(), &ovResp); err != nil || ovRec.Code != http.StatusOK || ovResp.Result.IsError {
			t.Fatalf("%s pool_overview 调用失败：HTTP=%d err=%v body=%s", label, ovRec.Code, err, ovRec.Body.String())
		}

		// MCP get_billing_summary
		billRec := postRPC(router, key, `{"jsonrpc":"2.0","id":102,"method":"tools/call","params":{"name":"get_billing_summary","arguments":{"days":7}}}`)
		var billResp struct {
			Result struct {
				IsError bool `json:"isError"`
				Data    struct {
					BurnRate float64  `json:"burn_rate_per_hour"`
					Runway   *float64 `json:"estimated_runway_hours"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(billRec.Body.Bytes(), &billResp); err != nil || billRec.Code != http.StatusOK || billResp.Result.IsError {
			t.Fatalf("%s get_billing_summary 调用失败：HTTP=%d err=%v body=%s", label, billRec.Code, err, billRec.Body.String())
		}

		// 1. 四处全池实际总燃速展示必须保持一致。
		if accList.TotalBurnRateCUPerHour != wantBurn || ledSum.ActiveBurnRatePerHour != wantBurn ||
			ovResp.Result.Data.BurnRate != wantBurn || billResp.Result.Data.BurnRate != wantBurn {
			t.Fatalf("%s 全池总燃速展示分裂（期望 %.4f）：accounts=%.4f ledger=%.4f pool_overview=%.4f billing_summary=%.4f",
				label, wantBurn, accList.TotalBurnRateCUPerHour, ledSum.ActiveBurnRatePerHour,
				ovResp.Result.Data.BurnRate, billResp.Result.Data.BurnRate)
		}

		// 2. 四处预计续航必须严格一致。
		samePtr := func(a, b *float64) bool {
			if a == nil && b == nil {
				return true
			}
			if a == nil || b == nil {
				return false
			}
			return *a == *b
		}
		if !samePtr(accList.PoolRunwayHoursAtCurrentBurn, wantRunway) ||
			!samePtr(ledSum.EstimatedRunwayHours, wantRunway) ||
			!samePtr(ovResp.Result.Data.Runway, wantRunway) ||
			!samePtr(billResp.Result.Data.Runway, wantRunway) {
			t.Fatalf("%s 预计续航口径分裂（期望 %v）：accounts=%v ledger=%v pool_overview=%v billing_summary=%v",
				label, fmtPtr(wantRunway),
				fmtPtr(accList.PoolRunwayHoursAtCurrentBurn),
				fmtPtr(ledSum.EstimatedRunwayHours),
				fmtPtr(ovResp.Result.Data.Runway),
				fmtPtr(billResp.Result.Data.Runway))
		}
	}

	assertFourWayParity(t, "仅未同步CLI与冻结号持卡", 10.0, nil)

	// 场景 2：增加已上报余额 25.0 CU 的活跃算力号并持卡 2.5 CU/h => 总燃速 12.5，续航 25.0 / 2.5 = 10.0h。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-ok', '正常算力号', 'ok@example.invalid', 'pro_plus', 'compute', 'active', '', 25.0, 100.0, ?, ?)`,
		nowISO, nowISO); err != nil {
		t.Fatalf("写入正常算力号失败：%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-ok', '正常算力卡', 'colab', 'acc-ok', 'T4-16GB', 2.5, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO); err != nil {
		t.Fatalf("写入正常算力卡失败：%v", err)
	}
	want10 := 10.0
	assertFourWayParity(t, "混合场景对齐同源分母", 12.5, &want10)
}

func fmtPtr(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}
