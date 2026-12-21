// 本文件为第 7 轮收官专项单测：验证 MCP 总览与账单摘要严格与账本/账号池口径一致（排除冻结/暂停/未上报/过期批次及余额校准调整）。
package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestR7MCPOverviewAndBillingSummaryParityWithLedger 验证 MCP 总览与账单严格对齐账本口径。
func TestR7MCPOverviewAndBillingSummaryParityWithLedger(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_r7_parity.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	defer store.Close()

	gwSvc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	keyRes, err := gwSvc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "R7只读钥匙", Scopes: []string{"mcp"}})
	if err != nil {
		t.Fatalf("创建 MCP 钥匙失败：%v", err)
	}
	mcpSvc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeLive),
		mcp.WithKeyVerifier(func(vCtx context.Context, rawKey, scope string) (string, int, error) {
			k, err := gwSvc.VerifyGatewayKey(vCtx, rawKey, scope)
			if err != nil {
				return "", http.StatusUnauthorized, err
			}
			return k.ID, http.StatusOK, nil
		}),
	)
	r := chi.NewRouter()
	mcp.MountMCP(r, mcpSvc)

	now := time.Now().UTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	futureExp := now.AddDate(0, 0, 30).Format("2006-01-02T15:04:05Z")
	pastExp := now.AddDate(0, 0, -3).Format("2006-01-02T15:04:05Z")

	// 构造与账本对账一致的混态账号池：
	// - acc-act: active/compute，有效批 400.5 + 过期批 200.0 => 有效 400.5
	// - acc-store: active/storage，裸余额 300.0 => 计入总余额，不计入可调度
	// - acc-frozen: frozen/compute，999.0 => 排除
	// - acc-paused: paused/compute，888.0 => 排除
	// - acc-unsynced: active/compute，未同步 CLI 余额 777.0 => 排除
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at) VALUES
			('acc-act', '活跃号', 'act@example.invalid', 'pro', 'compute', 'active', '', 600.5, 600.5, 0.0, ?, ?),
			('acc-store', '存储号', 'store@example.invalid', 'free', 'storage', 'active', '', 300.0, 300.0, 0.0, ?, ?),
			('acc-frozen', '冻结号', 'frz@example.invalid', 'pro', 'compute', 'frozen', '', 999.0, 999.0, 5.0, ?, ?),
			('acc-paused', '暂停号', 'pau@example.invalid', 'pro', 'compute', 'paused', '', 888.0, 888.0, 5.0, ?, ?),
			('acc-unsynced', '未上报号', 'uns@example.invalid', 'pro', 'compute', 'active', 'env-mcp-unsynced', 777.0, 777.0, 0.0, ?, ?)
	`, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入混态账号失败：%v", err)
	}
	_, _ = store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
			('b-mcp-ok', 'acc-act', 400.5, 400.5, ?, ?, '有效', 1),
			('b-mcp-exp', 'acc-act', 200.0, 200.0, ?, ?, '已过期', 1)
	`, nowISO, futureExp, nowISO, pastExp)
	_, _ = store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id, balance_synced)
		VALUES ('env-mcp-unsynced', '未上报号', ?, 'registered', 'acc-unsynced', 0)
	`, futureExp)
	_, _ = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-mcp-burn', '活跃G4', 'colab', 'acc-act', 'G4-96GB', 10.0, 'running', 'live', ?, ?, ?)
	`, nowISO, nowISO, nowISO)
	// 写入 1 条真实算力消耗（12.5 CU）+ 1 条余额校准调整（cu_consumed=99.0 但 balance_adjustment_cu=99.0，不得计入真实消耗！）
	_, _ = store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
			('led-mcp-real', 'acc-act', '活跃号', 'G4-96GB', 60.0, 12.5, 0.0, 'live', '真实推理消耗', ?),
			('led-mcp-adj', 'acc-act', '活跃号', 'BALANCE_SYNC', 0.0, 99.0, 99.0, 'live', '系统外余额校准', ?)
	`, nowISO, nowISO)

	// 1. 校验 pool_overview 口径：total_cu_balance=700.5、dispatchable_cu_remaining=400.5、estimated_runway_hours=40.1
	recOv := postRPC(r, keyRes.RawKey, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pool_overview","arguments":{}}}`)
	if recOv.Code != http.StatusOK {
		t.Fatalf("调用 pool_overview 失败：%d %s", recOv.Code, recOv.Body.String())
	}
	var ovResp struct {
		Result struct {
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recOv.Body.Bytes(), &ovResp)
	scOv := ovResp.Result.StructuredContent
	if scOv["total_cu_balance"] != 700.5 {
		t.Fatalf("MCP pool_overview total_cu_balance 期望 700.5，实际=%v", scOv["total_cu_balance"])
	}
	if scOv["dispatchable_cu_remaining"] != 400.5 {
		t.Fatalf("MCP pool_overview dispatchable_cu_remaining 期望 400.5，实际=%v", scOv["dispatchable_cu_remaining"])
	}
	if scOv["estimated_runway_hours"] != 40.1 {
		t.Fatalf("MCP pool_overview 续航应按可调度 400.5/10=40.1h 计算，实际=%v", scOv["estimated_runway_hours"])
	}

	// 2. 校验 get_billing_summary 口径：剔除 balance_adjustment_cu!=0（仅 12.5 CU），且总余额 700.5 与可调度 400.5 与账本 100% 统一
	recBill := postRPC(r, keyRes.RawKey, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_billing_summary","arguments":{"days":30}}}`)
	if recBill.Code != http.StatusOK {
		t.Fatalf("调用 billing_summary 失败：%d %s", recBill.Code, recBill.Body.String())
	}
	var billResp struct {
		Result struct {
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recBill.Body.Bytes(), &billResp)
	scBill := billResp.Result.StructuredContent
	if scBill["today_cu_spent"] != 12.5 || scBill["window_cu_spent"] != 12.5 {
		t.Fatalf("MCP billing_summary 必须排除 balance_adjustment_cu!=0 流水（期望 12.5），实际 today=%v window=%v",
			scBill["today_cu_spent"], scBill["window_cu_spent"])
	}
	if scBill["total_cu_balance"] != 700.5 || scBill["dispatchable_cu_remaining"] != 400.5 {
		t.Fatalf("MCP billing_summary 余额口径与账本不一致，实际 total=%v dispatchable=%v",
			scBill["total_cu_balance"], scBill["dispatchable_cu_remaining"])
	}
}
