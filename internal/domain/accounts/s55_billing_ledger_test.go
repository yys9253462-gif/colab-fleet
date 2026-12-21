package accounts

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type hookColabClient struct {
	getCCU func(ctx context.Context) (*colab.CCUInfo, error)
	list   func(ctx context.Context) ([]colab.ListedAssignment, error)
}

func (c *hookColabClient) GetCCUInfo(ctx context.Context, _ string) (*colab.CCUInfo, error) {
	return c.getCCU(ctx)
}

func (c *hookColabClient) ListAssignments(ctx context.Context, _ string) ([]colab.ListedAssignment, error) {
	return c.list(ctx)
}

// TestS55M1302ZeroActiveCandidateFiltersUnstoppedInflightNode 验证 S55-P1-17（M13-02/M14-01）：
// 当本轮官方清单无在线实例进入 case 0 时，本观测窗停机候选查询必须限定 status='stopped' AND verified_stopped=1，
// 隔绝同步期间并发落库的运行中在途新卡与未核实停机卡。
func TestS55M1302ZeroActiveCandidateFiltersUnstoppedInflightNode(t *testing.T) {
	t.Run("路径甲_旧卡本轮停机叠加同步期并发新卡落库不降级余额调整", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		t1 := t0.Add(20 * time.Minute)
		curNow := t0

		var client hookColabClient
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return &client, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1302-path-a", Email: "m1302-a@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1302A-TEST-ONLY",
				"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 首轮同步（T0）：旧卡在线，官方余额 100，燃速 13.08。
		client.getCCU = func(context.Context) (*colab.CCUInfo, error) {
			return &colab.CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 13.08, AssignmentsCount: 1}, nil
		}
		client.list = func(context.Context) ([]colab.ListedAssignment, error) {
			return []colab.ListedAssignment{{Endpoint: "ep-m1302-old", Accelerator: "A100"}}, nil
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("T0 同步失败：%v", err)
		}
		var oldNodeID string
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT id FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-m1302-old'`,
			acc.ID,
		).Scan(&oldNodeID); err != nil {
			t.Fatalf("未找到旧卡节点：%v", err)
		}

		// 第二轮同步（T1）：旧卡已消失，实扣 2.0 CU（100 -> 98）；
		// 但在向谷歌拉取清单期间，抢卡协程并发落库了一张运行中在途新卡（未推进 sync_applied_revision）。
		curNow = t1
		injected := false
		client.getCCU = func(context.Context) (*colab.CCUInfo, error) {
			return &colab.CCUInfo{CurrentBalance: 98, ConsumptionRateHourly: 0, AssignmentsCount: 0}, nil
		}
		client.list = func(context.Context) ([]colab.ListedAssignment, error) {
			if !injected {
				injected = true
				nowISO := formatISOUTC(curNow)
				if _, execErr := store.SQL.ExecContext(ctx, `
					INSERT INTO pool_nodes (
						id, name, source_type, account_id, gpu_type, cu_per_hour, status,
						colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
					) VALUES ('node-m1302-inflight-a', '在途新卡A', 'colab', ?, 'H100-80GB', 22.01, 'running',
						'ep-m1302-inflight-a', 'live', 0, '', ?, ?, ?)`,
					acc.ID, nowISO, nowISO, nowISO,
				); execErr != nil {
					return nil, execErr
				}
			}
			return nil, nil
		}
		got, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil {
			t.Fatalf("T1 同步失败：%v", err)
		}
		if got.CCUInfo.LoggedCUConsumed != 2.0 {
			t.Fatalf("旧卡本轮停机 2.0 CU 实扣被并发新卡污染降级：logged=%.4f want=2.0", got.CCUInfo.LoggedCUConsumed)
		}

		var gotNodeID string
		var gotCU, gotAdj float64
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(node_id,''), cu_consumed, balance_adjustment_cu FROM ledger_records WHERE account_id=? ORDER BY created_at DESC LIMIT 1`,
			acc.ID,
		).Scan(&gotNodeID, &gotCU, &gotAdj); err != nil {
			t.Fatalf("读取账本流水失败：%v", err)
		}
		if gotNodeID != oldNodeID || gotCU != 2.0 || gotAdj != 0 {
			t.Fatalf("期望实扣 2.0 CU 归属旧卡 %s，实际 node_id=%q cu=%.4f adj=%.4f", oldNodeID, gotNodeID, gotCU, gotAdj)
		}
	})

	t.Run("路径乙_旧卡早于T0停机叠加同步期并发新卡落库仍走72小时回溯不挂账新卡", func(t *testing.T) {
		ctx := t.Context()
		tStart := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
		tStop := tStart.Add(30 * time.Minute)
		t0 := tStart.Add(time.Hour)
		t1 := t0.Add(15 * time.Minute)
		curNow := t0

		var client hookColabClient
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return &client, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1302-path-b", Email: "m1302-b@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1302B-TEST-ONLY",
				"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 预置一张早于 T0 已核实停机的旧卡（运行 30 分钟，A100 13.08 CU/h，可覆盖 4.0 CU 延迟出账）。
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
			) VALUES ('node-m1302-old-b', '早停旧卡', 'colab', ?, 'A100-40GB', 13.08, 'stopped',
				'ep-m1302-old-b', 'live', 1, ?, ?, ?, ?)`,
			acc.ID, formatISOUTC(tStop), formatISOUTC(tStop), formatISOUTC(tStart), formatISOUTC(tStop),
		); err != nil {
			t.Fatal(err)
		}

		// 确立 T0 观测基线（余额 100、上次观测燃速 13.08，模拟前次观测后旧卡已停机且尚有延迟出账未结）。
		if _, err := store.SQL.ExecContext(ctx, `
			UPDATE accounts
			SET last_cu_observed_at = ?, last_cu_observed_balance = 100.0, last_cu_observed_rate = 13.08,
				last_cu_official_snapshot = '{"current_balance":100,"observed_stop_ids":[]}'
			WHERE id = ?`,
			formatISOUTC(t0), acc.ID,
		); err != nil {
			t.Fatal(err)
		}

		// T1 同步：旧卡延迟出账 4.0 CU（100 -> 96），同时同步在途期间并发插入一张运行中新卡（不推进 sync_applied_revision）。
		// 若本观测窗停机候选查询漏滤 status='stopped' AND verified_stopped=1，会单独命中在途新卡并把旧卡延迟扣费错挂账到新卡上。
		curNow = t1
		injected := false
		client.getCCU = func(context.Context) (*colab.CCUInfo, error) {
			return &colab.CCUInfo{CurrentBalance: 96, ConsumptionRateHourly: 0, AssignmentsCount: 0}, nil
		}
		client.list = func(context.Context) ([]colab.ListedAssignment, error) {
			if !injected {
				injected = true
				nowISO := formatISOUTC(curNow)
				if _, execErr := store.SQL.ExecContext(ctx, `
					INSERT INTO pool_nodes (
						id, name, source_type, account_id, gpu_type, cu_per_hour, status,
						colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
					) VALUES ('node-m1302-inflight-b', '在途新卡B', 'colab', ?, 'H100-80GB', 22.01, 'running',
						'ep-m1302-inflight-b', 'live', 0, '', ?, ?, ?)`,
					acc.ID, nowISO, nowISO, nowISO,
				); execErr != nil {
					return nil, execErr
				}
			}
			return nil, nil
		}
		got, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil {
			t.Fatalf("T1 同步失败：%v", err)
		}
		if got.CCUInfo.LoggedCUConsumed != 4.0 {
			t.Fatalf("期望延迟出账 4.0 CU 记入旧卡，实际 logged=%.4f", got.CCUInfo.LoggedCUConsumed)
		}

		var gotNodeID string
		var gotCU, gotAdj float64
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(node_id,''), cu_consumed, balance_adjustment_cu FROM ledger_records WHERE account_id=? ORDER BY created_at DESC LIMIT 1`,
			acc.ID,
		).Scan(&gotNodeID, &gotCU, &gotAdj); err != nil {
			t.Fatalf("读取账本流水失败：%v", err)
		}
		if gotNodeID != "node-m1302-old-b" || gotCU != 4.0 || gotAdj != 0 {
			t.Fatalf("旧卡延迟出账错归属或在途新卡抢占记账：node_id=%q cu=%.4f adj=%.4f (want node-m1302-old-b, 4.0, 0)",
				gotNodeID, gotCU, gotAdj)
		}
	})
}

// TestS55M1402SingleActiveAndWindowStoppedTPUFallbackRate 验证 S55-P1-18（M14-02）：
// 当谷歌本轮返回 officialRate=0 且张量处理器尚未校准（cu_per_hour=0）时，
// 单活跃卡分支（case 1）与本观测窗唯一停机卡分支（case 0）均须回退 fallbackDelayedBillingRate，
// 不得因 a.rate<=0 退化为未确认「账号余额调整」。
func TestS55M1402SingleActiveAndWindowStoppedTPUFallbackRate(t *testing.T) {
	t.Run("单活跃未校准V6E1在官方零燃速下回退TPU参考费率记实扣", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		t1 := t0.Add(20 * time.Minute)
		curNow := t1

		var client hookColabClient
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return &client, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1402-single-active", Email: "m1402-active@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1402A-TEST-ONLY",
				"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 预置 T0 基线（上次观测燃速 8.0）与一张尚未校准费率（cu_per_hour=0）的活跃 V6E1 节点。
		if _, err := store.SQL.ExecContext(ctx, `
			UPDATE accounts
			SET last_cu_observed_at = ?, last_cu_observed_balance = 100.0, last_cu_observed_rate = 8.0,
				last_cu_official_snapshot = '{"current_balance":100,"observed_stop_ids":[]}'
			WHERE id = ?`, formatISOUTC(t0), acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES ('node-m1402-v6e1', '活跃V6E1', 'colab', ?, 'V6E1', 0, 'running',
				'ep-m1402-v6e1', 'live', 0, ?, ?, ?)`,
			acc.ID, formatISOUTC(t0), formatISOUTC(t0), formatISOUTC(t0),
		); err != nil {
			t.Fatal(err)
		}

		client.getCCU = func(context.Context) (*colab.CCUInfo, error) {
			return &colab.CCUInfo{CurrentBalance: 98.0, ConsumptionRateHourly: 0, AssignmentsCount: 1}, nil
		}
		client.list = func(context.Context) ([]colab.ListedAssignment, error) {
			return []colab.ListedAssignment{{Endpoint: "ep-m1402-v6e1", Accelerator: "V6E1"}}, nil
		}
		got, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}
		if got.CCUInfo.LoggedCUConsumed != 2.0 {
			t.Fatalf("单活跃未校准 V6E1 扣费 2.0 CU 被退化为余额调整：logged=%.4f want=2.0", got.CCUInfo.LoggedCUConsumed)
		}
		var nodeID, gpuType string
		var cuVal, adjVal float64
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(node_id,''), gpu_type, cu_consumed, balance_adjustment_cu FROM ledger_records WHERE account_id=? ORDER BY created_at DESC LIMIT 1`,
			acc.ID,
		).Scan(&nodeID, &gpuType, &cuVal, &adjVal); err != nil {
			t.Fatal(err)
		}
		if nodeID != "node-m1402-v6e1" || cuVal != 2.0 || adjVal != 0 {
			t.Fatalf("期望实扣归属 node-m1402-v6e1，实际 node_id=%q gpu=%q cu=%.4f adj=%.4f", nodeID, gpuType, cuVal, adjVal)
		}
	})

	t.Run("校准前即停机的本观测窗唯一V5E1回退TPU参考费率记实扣", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
		t1 := t0.Add(20 * time.Minute)
		curNow := t1

		var client hookColabClient
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return &client, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1402-window-stop", Email: "m1402-stop@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1402B-TEST-ONLY",
				"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			UPDATE accounts
			SET last_cu_observed_at = ?, last_cu_observed_balance = 100.0, last_cu_observed_rate = 6.0,
				last_cu_official_snapshot = '{"current_balance":100,"observed_stop_ids":[]}'
			WHERE id = ?`, formatISOUTC(t0), acc.ID); err != nil {
			t.Fatal(err)
		}
		// 预置本观测窗内运行并消失的未校准 V5E1（初始 cu_per_hour=0），由本轮同步标为 verified_stopped=1。
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES ('node-m1402-v5e1', '停机V5E1', 'colab', ?, 'V5E1', 0, 'running',
				'ep-m1402-v5e1', 'live', 0, ?, ?, ?)`,
			acc.ID, formatISOUTC(t0), formatISOUTC(t0), formatISOUTC(t0),
		); err != nil {
			t.Fatal(err)
		}

		client.getCCU = func(context.Context) (*colab.CCUInfo, error) {
			return &colab.CCUInfo{CurrentBalance: 98.5, ConsumptionRateHourly: 0, AssignmentsCount: 0}, nil
		}
		client.list = func(context.Context) ([]colab.ListedAssignment, error) {
			return nil, nil
		}
		got, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil {
			t.Fatalf("同步失败：%v", err)
		}
		if got.CCUInfo.LoggedCUConsumed != 1.5 {
			t.Fatalf("本观测窗停机未校准 V5E1 扣费 1.5 CU 被退化为余额调整：logged=%.4f want=1.5", got.CCUInfo.LoggedCUConsumed)
		}
		var nodeID, gpuType string
		var cuVal, adjVal float64
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(node_id,''), gpu_type, cu_consumed, balance_adjustment_cu FROM ledger_records WHERE account_id=? ORDER BY created_at DESC LIMIT 1`,
			acc.ID,
		).Scan(&nodeID, &gpuType, &cuVal, &adjVal); err != nil {
			t.Fatal(err)
		}
		if nodeID != "node-m1402-v5e1" || cuVal != 1.5 || adjVal != 0 {
			t.Fatalf("期望实扣归属 node-m1402-v5e1，实际 node_id=%q gpu=%q cu=%.4f adj=%.4f", nodeID, gpuType, cuVal, adjVal)
		}
	})
}

// TestS55X602DistributeOfficialBurnRateUsesTPUFallbackInSyncPath 验证 S55-P1-43（X6-02）：
// 同账号 GPU + 新入池未校准 TPU 共存时，DistributeOfficialBurnRate 必须接通 TPU 兜底参考费率，
// 使首轮 SyncAccount 燃速校准与紧随其后的多卡实扣分摊均不发生严重偏斜。
func TestS55X602DistributeOfficialBurnRateUsesTPUFallbackInSyncPath(t *testing.T) {
	t.Run("燃速分摊函数首轮权重接入V6E1与V5E1兜底费率", func(t *testing.T) {
		// 包 A 权威费率权重：A100-40GB=11.77、V6E1=3.50、V5E1=2.00，四位小数最大余额法分摊守恒。
		gotV6 := DistributeOfficialBurnRate([]rateNode{
			{ID: "a100", GPUType: "A100-40GB", CUPerHour: 11.77},
			{ID: "v6e1", GPUType: "V6E1", CUPerHour: 0},
		}, 21.08)
		if gotV6["a100"] != 16.2483 || gotV6["v6e1"] != 4.8317 {
			t.Fatalf("A100+新V6E1 首轮燃速分摊偏斜：got=%+v want={a100:16.2483 v6e1:4.8317}", gotV6)
		}
		gotV5 := DistributeOfficialBurnRate([]rateNode{
			{ID: "a100", GPUType: "A100-40GB", CUPerHour: 11.77},
			{ID: "v5e1", GPUType: "V5E1", CUPerHour: 0},
		}, 19.08)
		if gotV5["a100"] != 16.3088 || gotV5["v5e1"] != 2.7712 {
			t.Fatalf("A100+新V5E1 首轮燃速分摊偏斜：got=%+v want={a100:16.3088 v5e1:2.7712}", gotV5)
		}
	})

	t.Run("SyncAccount主路径同账号A100叠加新V6E1首轮燃速与多卡实扣精确分摊", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
		t1 := t0.Add(30 * time.Minute)
		curNow := t1

		var client hookColabClient
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return &client, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "x602-gpu-tpu", Email: "x602@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-X602-TEST-ONLY",
				"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 确立 T0 基线与两张同在 T0 创建的卡：A100（13.08）+ 新入池未校准 V6E1（cu_per_hour=0）。
		if _, err := store.SQL.ExecContext(ctx, `
			UPDATE accounts
			SET last_cu_observed_at = ?, last_cu_observed_balance = 100.0, last_cu_observed_rate = 21.08,
				last_cu_official_snapshot = '{"current_balance":100,"observed_stop_ids":[]}'
			WHERE id = ?`, formatISOUTC(t0), acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES
				('node-x602-a100', 'A100卡', 'colab', ?, 'A100-40GB', 13.08, 'running', 'ep-x602-a100', 'live', 0, ?, ?, ?),
				('node-x602-v6e1', '新V6E1卡', 'colab', ?, 'V6E1', 0, 'running', 'ep-x602-v6e1', 'live', 0, ?, ?, ?)`,
			acc.ID, formatISOUTC(t0), formatISOUTC(t0), formatISOUTC(t0),
			acc.ID, formatISOUTC(t0), formatISOUTC(t0), formatISOUTC(t0),
		); err != nil {
			t.Fatal(err)
		}

		// 半小时后总扣 10.54 CU（100 -> 89.46），官方总燃速 21.08（13.08 + 8.00）。
		client.getCCU = func(context.Context) (*colab.CCUInfo, error) {
			return &colab.CCUInfo{CurrentBalance: 89.46, ConsumptionRateHourly: 21.08, AssignmentsCount: 2}, nil
		}
		client.list = func(context.Context) ([]colab.ListedAssignment, error) {
			return []colab.ListedAssignment{
				{Endpoint: "ep-x602-a100", Accelerator: "A100"},
				{Endpoint: "ep-x602-v6e1", Accelerator: "V6E1"},
			}, nil
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("同步失败：%v", err)
		}

		var a100Rate, v6Rate float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE id='node-x602-a100'`).Scan(&a100Rate); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE id='node-x602-v6e1'`).Scan(&v6Rate); err != nil {
			t.Fatal(err)
		}
		if a100Rate != 16.2483 || v6Rate != 4.8317 {
			t.Fatalf("SyncAccount 首轮燃速校准偏斜：a100=%.4f v6e1=%.4f (want 16.2483, 4.8317)", a100Rate, v6Rate)
		}

		// 核验紧随其后的多卡实扣分摊（按权威权重 16.2483 : 4.8317 分摊 10.54 CU）：A100 应摊 8.1242 CU，V6E1 应摊 2.4158 CU。
		var a100Paid, v6Paid float64
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE node_id='node-x602-a100'`,
		).Scan(&a100Paid); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE node_id='node-x602-v6e1'`,
		).Scan(&v6Paid); err != nil {
			t.Fatal(err)
		}
		if a100Paid != 8.1242 || v6Paid != 2.4158 {
			t.Fatalf("多卡实扣分摊受首轮燃速偏斜污染：a100Paid=%.4f v6Paid=%.4f (want 8.1242, 2.4158)", a100Paid, v6Paid)
		}
	})
}

// TestS55M1403DeleteOfficialBatchPlusManualBatchStillUnwindsUnconfirmed 验证 S55-P2-34（M14-03）：
// 同周期内删除存量官方批并追加短效手工批时，即使手工净变动被负向抵消（变为负值或小于手工追加额），
// 下轮官方同步余额未增时仍须按本周期追踪的手工追加总额全额撤回未印证短效手工批，避免次日到期蒸发余额。
func TestS55M1403DeleteOfficialBatchPlusManualBatchStillUnwindsUnconfirmed(t *testing.T) {
	for _, tc := range []struct {
		name              string
		deleteOfficialCU  float64
		addManualCU       float64
		officialNextBal   float64
		wantManualRemLeft float64
	}{
		{
			name:              "删官方30叠加加短效手工20净变动为负仍全额撤回手工批",
			deleteOfficialCU:  30,
			addManualCU:       20,
			officialNextBal:   100,
			wantManualRemLeft: 0,
		},
		{
			name:              "删官方10叠加加短效手工20净变动为正仍撤回全部20而非仅10",
			deleteOfficialCU:  10,
			addManualCU:       20,
			officialNextBal:   100,
			wantManualRemLeft: 0,
		},
		{
			name:              "删官方30叠加加短效手工20且官方实增5仅保留已印证5",
			deleteOfficialCU:  30,
			addManualCU:       20,
			officialNextBal:   105,
			wantManualRemLeft: 5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
			curNow := t0
			officialBal := 100.0
			client := &hookColabClient{
				getCCU: func(context.Context) (*colab.CCUInfo, error) {
					return &colab.CCUInfo{CurrentBalance: officialBal, ConsumptionRateHourly: 0, AssignmentsCount: 0}, nil
				},
				list: func(context.Context) ([]colab.ListedAssignment, error) { return nil, nil },
			}
			svc, store, _, _ := newTestEnv(
				t, core.ModeLive,
				WithClock(func() time.Time { return curNow }),
				WithColabClientFactory(func(string) (ColabAPI, error) { return client, nil }),
			)
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{
				Alias: "m1403-acc", Email: "m1403@example.invalid",
				Role: "compute", Tier: "pro", CUBalance: 100,
				CredentialsJSON: map[string]any{
					"access_token": "FAKE-TOK-M1403-TEST-ONLY",
					"expires_at":   t0.Add(72 * time.Hour).Format(time.RFC3339),
				},
			}, "test")
			if err != nil {
				t.Fatal(err)
			}

			// 将账号初始 100 CU 拆为两笔存量官方批：保留批（100-deleteOfficialCU）与待删官方批（deleteOfficialCU）。
			keepCU := round4(100 - tc.deleteOfficialCU)
			if _, err := store.SQL.ExecContext(ctx, `DELETE FROM cu_batches WHERE account_id=?`, acc.ID); err != nil {
				t.Fatal(err)
			}
			expLong := formatISOUTC(t0.AddDate(0, 0, 90))
			if _, err := store.SQL.ExecContext(ctx, `
				INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
				VALUES ('off-keep', ?, ?, ?, ?, ?, '存量官方批A'),
				       ('off-del',  ?, ?, ?, ?, ?, '存量官方批B')`,
				acc.ID, keepCU, keepCU, formatISOUTC(t0), expLong,
				acc.ID, tc.deleteOfficialCU, tc.deleteOfficialCU, formatISOUTC(t0), expLong,
			); err != nil {
				t.Fatal(err)
			}
			// T0 同步确立官方基线 100。
			if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
				t.Fatalf("T0 同步失败：%v", err)
			}

			// 同周期内删除存量官方批 off-del 并追加 1 天短效手工批。
			curNow = t0.Add(5 * time.Minute)
			if _, err := svc.DeleteBatch(ctx, acc.ID, "off-del", "admin"); err != nil {
				t.Fatalf("删除存量官方批失败：%v", err)
			}
			manualBatch, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{
				GrantedCU: tc.addManualCU, ValidDays: 1, Note: "1天短效手工批",
			}, "admin")
			if err != nil {
				t.Fatalf("追加短效手工批失败：%v", err)
			}

			// T1 官方同步。
			curNow = t0.Add(20 * time.Minute)
			officialBal = tc.officialNextBal
			if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
				t.Fatalf("T1 同步失败：%v", err)
			}

			var manualRem float64
			if err := store.Reader().QueryRowContext(ctx,
				`SELECT remaining_cu FROM cu_batches WHERE id=?`, manualBatch.ID,
			).Scan(&manualRem); err != nil {
				t.Fatal(err)
			}
			if round4(manualRem) != tc.wantManualRemLeft {
				t.Fatalf("短效手工批未印证撤回不足：remaining_cu=%.4f want=%.4f", manualRem, tc.wantManualRemLeft)
			}

			// 次日短效手工批到期后（仅测完全未印证场景），本地有效余额仍须等于官方余额，不得蒸发。
			if tc.wantManualRemLeft == 0 {
				curNow = t0.Add(36 * time.Hour)
				gotAcc, err := svc.GetAccount(ctx, acc.ID)
				if err != nil {
					t.Fatal(err)
				}
				if round4(gotAcc.CUBalance) != tc.officialNextBal {
					t.Fatalf("次日短效手工批到期后本地余额凭空蒸发：got=%.4f want=%.4f", gotAcc.CUBalance, tc.officialNextBal)
				}
			}
		})
	}
}
