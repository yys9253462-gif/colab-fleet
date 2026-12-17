package accounts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestPhase2FixesCascadeAllStatusesReadOnlyListAndRestoreOriginalBatch(t *testing.T) {
	// 1. BUG-V2-06：云端节点消失时，级联停服必须覆盖全部 6 种活跃状态（含 deployed/loading/downloading）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n{\"currentBalance\":97.5,\"consumptionRateHourly\":0.0,\"assignmentsCount\":0}"))
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n{\"assignments\":[]}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return fixedNow }),
		WithColabClientFactory(func(_ string) (ColabAPI, error) {
			return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
		}),
	)
	ctx := context.Background()

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "修复验真号", Email: "phase2@example.invalid", CUBalance: 100.0,
		CredentialsJSON: map[string]any{
			"access_token": "FAKE-PHASE2-TOK-TEST-ONLY",
			"expires_at":   fixedNow.Add(time.Hour).Format(time.RFC3339),
		},
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}

	// BUG-V2-02：兜底读取 system_settings.key='mode'。
	_, _ = store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('mode', '"simulation"', ?)`, formatISOUTC(fixedNow))
	if got := svc.ResolveRuntimeMode(ctx); got != core.ModeSimulation {
		t.Fatalf("ResolveRuntimeMode 应兼容兜底 key='mode' 返回 simulation，实际 %q", got)
	}
	_, _ = store.SQL.ExecContext(ctx, `DELETE FROM system_settings WHERE key = 'mode'`)

	// BUG-V2-02：正常批次状态下 GET ListAccounts/GetAccount 绝不无故修改 updated_at（证明零无故写事务）。
	fixedNow = fixedNow.Add(5 * time.Minute)
	beforeUpdatedAt := acc.UpdatedAt
	if _, err := svc.ListAccounts(ctx); err != nil {
		t.Fatalf("只读 ListAccounts 失败: %v", err)
	}
	var afterUpdatedAt string
	_ = store.SQL.QueryRowContext(ctx, `SELECT updated_at FROM accounts WHERE id = ?`, acc.ID).Scan(&afterUpdatedAt)
	if afterUpdatedAt != beforeUpdatedAt {
		t.Fatalf("只读 ListAccounts 在批次健康时不应触发 UPDATE 改写 updated_at: before=%q after=%q", beforeUpdatedAt, afterUpdatedAt)
	}

	// 制造 1 个本地活跃云端节点及 6 种活跃部署状态（含 deployed/loading/downloading）。
	nowISO := formatISOUTC(fixedNow)
	_, err = store.SQL.ExecContext(
		ctx,
		`INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status, colab_endpoint, mode, last_heartbeat_at, created_at, updated_at)
		 VALUES ('node-vanish-1', '失联G4', 'colab', ?, 'G4-Blackwell-96GB', 96.0, 12.35, 'running', 'm-s-vanish-ep', 'live', ?, ?, ?)`,
		acc.ID, nowISO, nowISO, nowISO,
	)
	if err != nil {
		t.Fatalf("插入节点失败: %v", err)
	}
	for idx, st := range core.ActiveDeploymentStatuses {
		keyID := "key-vanish-" + string(rune('a'+idx))
		modelName := "model-vanish-" + string(rune('a'+idx))
		allowedJSON := `["` + modelName + `"]`
		if _, err = store.SQL.ExecContext(ctx, `INSERT INTO gateway_keys (id, name, key_hash, key_prefix, allowed_models_json, scopes_json, enabled, created_at) VALUES (?, '部署专属', ?, 'nx', ?, '["chat"]', 1, ?)`,
			keyID, "hash-"+keyID, allowedJSON, nowISO); err != nil {
			t.Fatalf("插入专属密钥失败: %v", err)
		}
		_, err = store.SQL.ExecContext(
			ctx,
			`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, model_name, node_id, status, mode, api_key_id, created_at)
			 VALUES (?, 'rec-1', '测试模型', ?, 'node-vanish-1', ?, 'live', ?, ?)`,
			"dep-st-"+string(rune('a'+idx)), modelName, st, keyID, nowISO,
		)
		if err != nil {
			t.Fatalf("插入活跃部署 %s 失败: %v", st, err)
		}
	}
	if _, err = store.SQL.ExecContext(ctx, `INSERT INTO gateway_keys (id, name, key_hash, key_prefix, enabled, created_at) VALUES ('key-manual', '手工通用', 'hash-manual', 'nx', 1, ?)`, nowISO); err != nil {
		t.Fatalf("插入通用密钥失败: %v", err)
	}

	// BUG-V2-15：先模拟手动停机按时间估算扣掉 10 CU（原批次剩余 90 < 100），再同步官方余额 97.5 CU（多出 +7.5 正差额）。
	// 正确行为：直接回补原批次至 97.5，批次总数保持 1 条且不延长原到期日！
	_, err = store.SQL.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu = 90.0 WHERE account_id = ?`, acc.ID)
	if err != nil {
		t.Fatalf("模拟预扣批次失败: %v", err)
	}
	_, _ = store.SQL.ExecContext(ctx, `UPDATE accounts SET cu_balance = 90.0 WHERE id = ?`, acc.ID)

	var origBatchID, origExpiresAt string
	_ = store.SQL.QueryRowContext(ctx, `SELECT id, expires_at FROM cu_batches WHERE account_id = ?`, acc.ID).Scan(&origBatchID, &origExpiresAt)

	if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
		t.Fatalf("同步账号失败: %v", err)
	}

	// 验证 BUG-V2-06：6 种活跃部署状态全部被级联置为 stopped。
	var remainActive int
	_ = store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM recipe_deployments WHERE node_id = 'node-vanish-1' AND status <> 'stopped'`).Scan(&remainActive)
	if remainActive != 0 {
		t.Fatalf("BUG-V2-06 断言失败：全部 6 种活跃部署均应被级联停服，仍残余 %d 条", remainActive)
	}
	// 云端实例消失后，这些部署的专属密钥必须一并停用；手工通用密钥不受影响。
	var leakedKeys, manualEnabled int
	_ = store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM gateway_keys WHERE id LIKE 'key-vanish-%' AND enabled = 1`).Scan(&leakedKeys)
	_ = store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = 'key-manual'`).Scan(&manualEnabled)
	if leakedKeys != 0 || manualEnabled != 1 {
		t.Fatalf("实例消失后专属密钥仍启用 %d 把（应为 0），通用密钥 enabled=%d（应为 1）", leakedKeys, manualEnabled)
	}

	// 验证 BUG-V2-15：正差额 +7.5 优先回补原批次（总批次仍为 1、原批次 ID 与到期日不变、remaining_cu=97.5）。
	batches, err := svc.ListBatches(ctx, acc.ID)
	if err != nil {
		t.Fatalf("查询批次失败: %v", err)
	}
	if batches.Total != 1 || batches.Items[0].ID != origBatchID || batches.Items[0].ExpiresAt != origExpiresAt || batches.Items[0].RemainingCU != 97.5 {
		t.Fatalf("BUG-V2-15 断言失败：正差额应优先回补原批次而非新建 90 天批次，实际 %+v", batches)
	}

	// 再验证超出原授信额度的真实充值（如目标 120.0 CU > 原授信 100.0）：先把原批次补满至 100.0，剩余 +20.0 才新建 90 天批次！
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开启事务失败: %v", err)
	}
	if _, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 120.0, 0, true, fixedNow.Add(time.Hour)); err != nil {
		_ = tx.Rollback()
		t.Fatalf("真实增额对账失败: %v", err)
	}
	_ = tx.Commit()

	batchesAfterTopup, _ := svc.ListBatches(ctx, acc.ID)
	if batchesAfterTopup.Total != 2 || batchesAfterTopup.ActiveBalance != 120.0 || batchesAfterTopup.Items[0].RemainingCU != 100.0 || batchesAfterTopup.Items[1].GrantedCU != 20.0 {
		t.Fatalf("原批次补满后超出部分才应建新批次，实际 %+v", batchesAfterTopup)
	}
}
