// 本文件为 v2.2.27 显卡池核心状态机专项回归测试：
// 1. [P0-01] 演练模式严禁扣减真实账号算力批次与余额，严禁覆写实机燃烧率；
// 2. [P1-11] 实机确认停机保留 72 小时对账结算窗，保障延迟出账归属、多卡分摊与旧端点复用防污染；
// 3. [P1-31] 未核实停机云卡被巡检复活后自动重新开启保活心跳；
// 4. [P2] 远端观测缓存主动失效（InvalidateRemoteNode）、重置显存防旧缓存回显、持久化失败解耦与单卡失联复核不短路；
// 5. 与显卡池接口层协同：非强制停机拦截正在训练的节点。
package pool

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestV27SimulationModeNeverDeductsRealBatchesOrOverwritesBurnRate(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	stopAt := start.Add(2 * time.Hour)
	env.svc.SetNowFunc(func() time.Time { return stopAt })

	// 账号同时持有一张运行中的实机云卡（12.35 CU/h）与真实余额 100 CU。
	seedAccountAndColabNode(t, env.store, "acc-p0", "node-live-1", 100.0, 12.35, start.Format(time.RFC3339), "")

	// 在演练模式下基于同一真实账号创建两张演练云卡。
	for _, sim := range []struct {
		id, status string
	}{
		{"node-sim-1", "running"},
		{"node-sim-2", "stopped"},
	} {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, note, source_type, account_id, gpu_type,
				vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
				gpu_util_percent, cu_per_hour, status, colab_endpoint,
				keep_alive_enabled, keep_alive_interval_seconds, mode, verified_stopped,
				last_heartbeat_at, created_at, updated_at
			) VALUES (?, ?, '', 'colab', 'acc-p0', 'L4-24GB',
				24.0, 4.0, 100.0, 10.0, 10.0, 4.82, ?, ?, 1, 300, 'simulation', 0, ?, ?, ?)`,
			sim.id, "演练卡-"+sim.id, sim.status, "sim-ep-"+sim.id,
			start.Format(time.RFC3339), start.Format(time.RFC3339), start.Format(time.RFC3339),
		); err != nil {
			t.Fatalf("写入演练云卡 %s 失败: %v", sim.id, err)
		}
	}

	// 切换运行模式为演练模式后停机 node-sim-1。
	env.svc.mode = core.ModeSimulation
	res, err := env.svc.StopNode(ctx, "node-sim-1", StopNodeRequest{Reason: "演练停机护账验证"}, "admin")
	if err != nil || !res.OK || res.SettledCU <= 0 {
		t.Fatalf("演练停机应正常记录演练估算回执，实际 res=%+v err=%v", res, err)
	}
	// 演练模式不涉及谷歌官方对账，确认停用后应自动清除记录。
	if _, err := env.svc.GetNode(ctx, "node-sim-1"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("演练停机云卡应立即自动清除，实际 err=%v", err)
	}

	// 核验：演练账本写入 1 条 simulation 流水，但真实账号余额、90 天批次剩余与实机燃烧率均纹丝不动！
	var simLedgerCnt int
	var accBal, batchRem, burnRate float64
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM ledger_records WHERE account_id='acc-p0' AND mode='simulation' AND node_id='node-sim-1'),
		(SELECT cu_balance FROM accounts WHERE id='acc-p0'),
		(SELECT remaining_cu FROM cu_batches WHERE id='bat-acc-p0'),
		(SELECT burn_rate_per_hour FROM accounts WHERE id='acc-p0')`).Scan(&simLedgerCnt, &accBal, &batchRem, &burnRate); err != nil {
		t.Fatal(err)
	}
	if simLedgerCnt != 1 {
		t.Fatalf("演练停机应写入 1 条演练模式流水，实际 %d", simLedgerCnt)
	}
	if accBal != 100.0 || batchRem != 100.0 {
		t.Fatalf("演练模式严禁扣减真实账号余额与算力批次，期望 100.0/100.0，实际 %.4f/%.4f", accBal, batchRem)
	}
	if burnRate != 12.35 {
		t.Fatalf("演练模式严禁覆写实机账号燃烧率，期望 12.35，实际 %.4f", burnRate)
	}

	// 演练模式核对清理（ReconcileNode）与直接调用 RecalculateAccountBurnRateInTx 也不得改动实机燃烧率。
	recRes, err := env.svc.ReconcileNode(ctx, "node-sim-2", "admin")
	if err != nil || !recRes.Removed {
		t.Fatalf("演练核对清理失败: res=%+v err=%v", recRes, err)
	}
	tx, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := RecalculateAccountBurnRateInTx(ctx, tx, "acc-p0", string(core.ModeSimulation), stopAt.Format(time.RFC3339)); err != nil {
		_ = tx.Rollback()
		t.Fatalf("演练模式调用燃速重算不应报错: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id='acc-p0'`).Scan(&burnRate); err != nil {
		t.Fatal(err)
	}
	if burnRate != 12.35 {
		t.Fatalf("演练模式核对与燃速重算后实机燃烧率被污染，期望 12.35，实际 %.4f", burnRate)
	}

	// 对照正向验证：切回实机模式停机真实云卡，应准确扣除余额与批次并将燃烧率归零。
	env.svc.mode = core.ModeLive
	liveRes, err := env.svc.StopNode(ctx, "node-live-1", StopNodeRequest{Reason: "实机停机对照"}, "admin")
	if err != nil || !liveRes.OK || liveRes.SettledCU != 24.7 {
		t.Fatalf("实机停机应按 2 小时×12.35=24.70 结算，实际 res=%+v err=%v", liveRes, err)
	}
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT
		(SELECT cu_balance FROM accounts WHERE id='acc-p0'),
		(SELECT remaining_cu FROM cu_batches WHERE id='bat-acc-p0'),
		(SELECT burn_rate_per_hour FROM accounts WHERE id='acc-p0')`).Scan(&accBal, &batchRem, &burnRate); err != nil {
		t.Fatal(err)
	}
	if accBal != 75.3 || batchRem != 75.3 || burnRate != 0 {
		t.Fatalf("实机停机扣减或燃速重算异常：余额=%.4f 批次=%.4f 燃速=%.4f", accBal, batchRem, burnRate)
	}
}

func TestV27LiveStoppedCardRetained72hProtectsSettlementAndEndpointReuse(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	now := t0
	env.svc.SetNowFunc(func() time.Time { return now })

	// 同账号并行两张实机卡（各 10 CU/h），node-a 携带代理令牌密文与内核编号。
	seedAccountAndColabNode(t, env.store, "acc-72h", "node-a", 200.0, 10.0, t0.Format(time.RFC3339), "")
	if _, err := env.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET colab_endpoint='ep-shared', proxy_token_encrypted='FAKE-ENC-TOKEN', jupyter_kernel_id='kern-old'
		WHERE id='node-a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, account_id, gpu_type,
			vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
			gpu_util_percent, cu_per_hour, status, colab_endpoint, cli_session_name,
			keep_alive_enabled, keep_alive_interval_seconds, mode, verified_stopped,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-b', '云卡-b', '', 'colab', 'acc-72h', 'G4-Blackwell-96GB',
			96.0, 12.0, 200.0, 20.0, 15.0, 10.0, 'running', 'ep-other', 'sess-b',
			1, 120, 'live', 0, ?, ?, ?)`,
		t0.Format(time.RFC3339), t0.Format(time.RFC3339), t0.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	// T0+30m 写入一笔无 node_id 的历史官方同步实扣流水 10.0 CU（两卡同速并行，每卡应分摊 5.0 CU）。
	syncAt := t0.Add(30 * time.Minute).Format("2006-01-02T15:04:05Z")
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, mode, note, created_at)
		VALUES ('led-shared-sync', 'acc-72h', '账号-acc-72h', NULL, 'G4-Blackwell-96GB', 30.0, 10.0, 'live', ?, ?)`,
		LiveBalanceSyncLedgerNotePrefix+"（多卡并发）", syncAt); err != nil {
		t.Fatal(err)
	}

	// 1. T0+1h 停机 node-a：记录保留在 72 小时结算窗内，且清理代理令牌密文与内核编号。
	stopA := t0.Add(time.Hour)
	now = stopA
	resA, err := env.svc.StopNode(ctx, "node-a", StopNodeRequest{Reason: "首卡停机"}, "admin")
	if err != nil || !resA.OK || !resA.VerifiedStopped || resA.AlreadySyncedCU != 5.0 || resA.SettledCU != 5.0 {
		t.Fatalf("首卡停机分摊结算异常: res=%+v err=%v", resA, err)
	}
	var stA, tokA string
	var verA int
	var kernA sql.NullString
	if err := env.store.Reader().QueryRowContext(ctx, `
		SELECT status, verified_stopped, COALESCE(proxy_token_encrypted,''), jupyter_kernel_id
		FROM pool_nodes WHERE id='node-a'`).Scan(&stA, &verA, &tokA, &kernA); err != nil {
		t.Fatalf("实机确认停机节点在 72 小时窗内应保留记录，查询失败: %v", err)
	}
	if stA != "stopped" || verA != 1 || tokA != "" || kernA.Valid {
		t.Fatalf("停机留痕状态或凭据清理异常: status=%s verified=%d tok=%q kern=%+v", stA, verA, tokA, kernA)
	}

	// 2. T0+1h10m 停机 node-b：因 node-a 仍留存在 72h 结算窗，分摊分母完整，node-b 仅抵扣 5.0 CU 并补记尾差。
	stopB := stopA.Add(10 * time.Minute)
	now = stopB
	resB, err := env.svc.StopNode(ctx, "node-b", StopNodeRequest{Reason: "次卡停机"}, "admin")
	if err != nil || !resB.OK || resB.AlreadySyncedCU != 5.0 {
		t.Fatalf("次卡停机应识别先停机留痕卡并按 5.0 CU 分摊，实际 res=%+v err=%v", resB, err)
	}

	// 3. T0+2h 同账号复用旧端点 ep-shared 开出新卡，RecordRuntimeStart 必须被留痕行拦截，绝不回填旧会话开卡时间 t0。
	reuseAt := t0.Add(2 * time.Hour)
	now = reuseAt
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour,
			status, colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-a-reused', '新卡复用旧端点', 'colab', 'acc-72h', 'G4-Blackwell-96GB', 96.0, 10.0,
			'running', 'ep-shared', 'live', 0, ?, ?, ?)`,
		reuseAt.Format(time.RFC3339), reuseAt.Format(time.RFC3339), reuseAt.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	tx, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := RecordRuntimeStart(ctx, tx, "acc-72h", "live", "ep-shared", t0); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var reusedStart sql.NullString
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT runtime_started_at FROM pool_nodes WHERE id='node-a-reused'`).Scan(&reusedStart); err != nil {
		t.Fatal(err)
	}
	if reusedStart.Valid {
		t.Fatalf("72 小时留痕卫兵应阻止旧会话开卡时间污染新卡，实际写入 %q", reusedStart.String)
	}

	// 4. 自动清理 72 小时边界校验：恰好 72h 保留，超过 72h 仅删已超窗的 node-a，未超窗的 node-b 继续保留。
	now = stopA.Add(72 * time.Hour)
	if removed := env.svc.PurgeStoppedCloudNodes(ctx, "test"); removed != 0 {
		t.Fatalf("恰好 72 小时边界内不得自动删除，实际删除 %d", removed)
	}
	now = stopA.Add(72*time.Hour + time.Second)
	if removed := env.svc.PurgeStoppedCloudNodes(ctx, "test"); removed != 1 {
		t.Fatalf("仅 node-a 超过 72 小时结算窗，期望自动删除 1 条，实际 %d", removed)
	}
	if _, err := env.svc.GetNode(ctx, "node-a"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("超窗节点 node-a 应已自动删除，err=%v", err)
	}
	if _, err := env.svc.GetNode(ctx, "node-b"); err != nil {
		t.Fatalf("尚未超过 72 小时窗口的 node-b 不得被自动删除，err=%v", err)
	}

	// 5. 用户主动点击「清除已停止」仍可随时删除仍在 72 小时窗内的已停机记录。
	cleared, err := env.svc.ClearStoppedNodes(ctx, []string{"node-b"}, "admin")
	if err != nil || cleared.Removed != 1 {
		t.Fatalf("用户手动清除 72 小时窗内已停机记录应立即生效: res=%+v err=%v", cleared, err)
	}
}

func TestV27ScanReviveUnverifiedStoppedCardReenablesKeepAlive(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	scanAt := t0.Add(10 * time.Minute)
	now := scanAt
	env.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, env.store, "acc-revive", "node-revive", 100.0, 4.82, t0.Format(time.RFC3339), "")
	// 模拟未核实停机状态：status='stopped', verified_stopped=0, keep_alive_enabled=0, last_keep_alive_at=NULL。
	if _, err := env.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes
		SET status='stopped', verified_stopped=0, keep_alive_enabled=0, last_keep_alive_at=NULL,
		    keep_alive_interval_seconds=120, cli_session_name='sess-revive'
		WHERE id='node-revive'`); err != nil {
		t.Fatal(err)
	}

	// 云端扫描发现该端点仍然在线，应将其复活为 running 并重新开启自动保活。
	env.op.orphans["acc-revive"] = []RemoteAssignment{
		{ColabEndpoint: "m-s-node-revive", GPUType: "G4-Blackwell-96GB", VRAMTotalGB: 96, CUPerHour: 4.82},
	}
	out, err := env.svc.ScanAccountsForUntracked(ctx, []string{"acc-revive"}, "test")
	if err != nil || out.OrphansFound != 1 {
		t.Fatalf("云端扫描复活未核实停机卡失败: res=%+v err=%v", out, err)
	}

	node, err := env.svc.GetNode(ctx, "node-revive")
	if err != nil {
		t.Fatal(err)
	}
	if node.Status != "running" || !node.KeepAliveEnabled {
		t.Fatalf("复活云卡必须恢复 running 且开启自动保活，实际 status=%s keep_alive=%v", node.Status, node.KeepAliveEnabled)
	}
	wantKA := scanAt.Format("2006-01-02T15:04:05Z")
	if node.LastKeepAliveAt == nil || *node.LastKeepAliveAt != wantKA {
		t.Fatalf("复活云卡必须写入 last_keep_alive_at=%s，实际 %v", wantKA, node.LastKeepAliveAt)
	}
	if node.CLISessionName == nil || *node.CLISessionName != "sess-revive" {
		t.Fatalf("复活云卡不得丢失原 cli_session_name，实际 %v", node.CLISessionName)
	}

	// 推进时钟至保活周期到期后运行保活巡检，确认复活后的计费卡真实进入自动保活循环。
	now = scanAt.Add(180 * time.Second)
	env.op.keepAliveResult = KeepAliveResult{Alive: true}
	processed, err := env.svc.RunKeepAliveTick(ctx)
	if err != nil || processed != 1 || env.op.keepAliveCalls != 1 {
		t.Fatalf("复活云卡到期后应真实触发保活心跳，processed=%d calls=%d err=%v", processed, env.op.keepAliveCalls, err)
	}
}

func TestV27RemoteNodeCacheInvalidationResetGuardAndRetry(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })

	const nodeID = "node-colab-obs"
	seedAccountAndColabNode(t, env.store, "acc-obs", nodeID, 100.0, 12.35, now.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := env.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET vram_used_gb=0, gpu_util_percent=0, vram_used_observed=FALSE, gpu_util_observed=FALSE
		WHERE id=?`, nodeID); err != nil {
		t.Fatal(err)
	}

	waitProbeIdle := func() {
		t.Helper()
		c := env.svc.remote.Load()
		deadline := time.Now().Add(2 * time.Second)
		for {
			c.mu.Lock()
			idle := len(c.slots) == 0 && len(c.pending) == 0
			c.mu.Unlock()
			if idle {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("等待远端观测协程完成超时")
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	// 1. 远端观测落缓存后，校验模型与显存已生效；再模拟重置显卡回写 updated_at（不推进 last_heartbeat_at）防旧显存覆盖。
	env.svc.SetRemoteNodeProbe(ctx, func(_ context.Context, _ RemoteNodeTarget) (RemoteNodeObservation, error) {
		return RemoteNodeObservation{
			Models:    []string{"Qwen/Old-Model"},
			StartedAt: now.Add(-2 * time.Hour),
			Telemetry: &TelemetrySnapshot{VRAMTotalGB: 96, VRAMUsedGB: 72, GPUUtilPercent: 45},
		}, nil
	})
	if err := env.svc.RefreshRemoteNodes(ctx, "acc-obs"); err != nil {
		t.Fatal(err)
	}
	waitProbeIdle()

	got, err := env.svc.GetNode(ctx, nodeID)
	if err != nil || len(got.RemoteModels) != 1 || got.RemoteModels[0] != "Qwen/Old-Model" || got.VRAMUsedGB != 72 {
		t.Fatalf("远端观测缓存未命中预期样本: %+v err=%v", got, err)
	}

	// 模拟 recipes/node_reset.go:98 重置显卡后回写 vram_used_gb=0、vram_used_observed=TRUE 并推进 updated_at（不改 last_heartbeat_at）。
	resetAt := now.Add(10 * time.Second)
	now = resetAt
	if _, err := env.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET vram_used_gb=0.0, vram_used_observed=TRUE, updated_at=? WHERE id=?`,
		resetAt.Format(time.RFC3339), nodeID); err != nil {
		t.Fatal(err)
	}
	afterReset, err := env.svc.GetNode(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if afterReset.VRAMUsedGB != 0 {
		t.Fatalf("重置显卡推进 updated_at 后，旧远端观测缓存不得将 72 GB 满显存盖回视图，实际 %.1f GB", afterReset.VRAMUsedGB)
	}

	// 2. 主动调用 InvalidateRemoteNode 后，旧模型与观测时间戳必须立即清空。
	env.svc.InvalidateRemoteNode(nodeID)
	afterInvalidate, err := env.svc.GetNode(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterInvalidate.RemoteModels) != 0 || afterInvalidate.RemoteObservedAt != nil {
		t.Fatalf("InvalidateRemoteNode 未清除旧模型缓存: models=%v observed=%v", afterInvalidate.RemoteModels, afterInvalidate.RemoteObservedAt)
	}

	// 3. 模拟持久化 runtime_started_at 落库失败时与内存样本解耦：仍必须保留刚采回来的模型和显存样本。
	const nodeID2 = "node-colab-persist-fail"
	seedAccountAndColabNode(t, env.store, "acc-obs2", nodeID2, 100.0, 12.35, now.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := env.store.SQL.ExecContext(ctx, `
		CREATE TRIGGER reject_runtime_start_write
		BEFORE UPDATE OF runtime_started_at ON pool_nodes
		WHEN NEW.id='node-colab-persist-fail'
		BEGIN SELECT RAISE(ABORT, 'simulated sqlite write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := env.svc.RefreshRemoteNodes(ctx, "acc-obs2"); err != nil {
		t.Fatal(err)
	}
	waitProbeIdle()
	got2, err := env.svc.GetNode(ctx, nodeID2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got2.RemoteModels) != 1 || got2.RemoteModels[0] != "Qwen/Old-Model" || got2.RemoteObservedAt == nil {
		t.Fatalf("runtime_started_at 持久化写库失败不应丢弃刚采集的远端观测样本: %+v", got2)
	}

	// 4. 在途探测期间调用 InvalidateRemoteNode，旧探测返回后不得把过期快照写回缓存。
	entered := make(chan struct{})
	release := make(chan struct{})
	env.svc.SetRemoteNodeProbe(ctx, func(_ context.Context, _ RemoteNodeTarget) (RemoteNodeObservation, error) {
		close(entered)
		<-release
		return RemoteNodeObservation{Models: []string{"Stale/InFlight"}}, nil
	})
	if err := env.svc.RefreshRemoteNodes(ctx, "acc-obs"); err != nil {
		t.Fatal(err)
	}
	<-entered
	env.svc.InvalidateRemoteNode(nodeID)
	close(release)
	waitProbeIdle()
	gotAfterInFlight, err := env.svc.GetNode(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotAfterInFlight.RemoteModels) != 0 || gotAfterInFlight.RemoteObservedAt != nil {
		t.Fatalf("在途旧探测在缓存失效后返回，不应重新污染缓存: %+v", gotAfterInFlight)
	}
}

func TestV27StopNodeBlocksActiveTrainingUnlessForced(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return start.Add(10 * time.Minute) })
	seedAccountAndColabNode(t, env.store, "acc-train", "node-train", 100.0, 4.82, start.Format(time.RFC3339), "")

	env.svc.SetHasActiveTraining(func(_ context.Context, nodeID string) (bool, error) {
		return nodeID == "node-train", nil
	})

	// 未传 force=true 时必须拦截停机且不调用云端释放。
	if _, err := env.svc.StopNode(ctx, "node-train", StopNodeRequest{Force: false}, "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("存在活跃训练任务的节点非强制停机应返回 ErrNodeStateConflict，实际 %v", err)
	}
	if env.op.releaseCalls != 0 {
		t.Fatalf("被活跃训练拦截时不得调用云端释放，实际调用 %d 次", env.op.releaseCalls)
	}

	// 显式传 force=true 允许强制释放。
	res, err := env.svc.StopNode(ctx, "node-train", StopNodeRequest{Force: true}, "admin")
	if err != nil || !res.OK || env.op.releaseCalls != 1 {
		t.Fatalf("显式强制停机应放行，res=%+v calls=%d err=%v", res, env.op.releaseCalls, err)
	}
}

type partialFailAbsenceOperator struct {
	fakePoolOperator
	check func(account, endpoint string) (bool, error)
}

func (o *partialFailAbsenceOperator) ConfirmRuntimeAbsent(_ context.Context, account, endpoint string) (bool, error) {
	return o.check(account, endpoint)
}

func TestV27MarkVanishedContinuesAfterSingleNodeAbsenceCheckError(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, env.store, "acc-r16", "n-tmp", 100, 3, now.Format(time.RFC3339), "")
	if _, err := env.store.SQL.Exec(`DELETE FROM pool_nodes WHERE id='n-tmp'`); err != nil {
		t.Fatal(err)
	}
	seedRunningCardAt(t, env, "node-err-first", "ep-err-first", now, time.Hour)
	seedRunningCardAt(t, env, "node-gone-second", "ep-gone-second", now, time.Hour)

	env.svc.operator = &partialFailAbsenceOperator{
		check: func(_, ep string) (bool, error) {
			if ep == "ep-err-first" {
				return false, errors.New("模拟单卡复核瞬时超时")
			}
			return true, nil
		},
	}

	res, err := env.svc.ScanAccountsForUntracked(ctx, []string{"acc-r16"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors) == 0 || !strings.Contains(res.Errors[0], "未完成离线复核") {
		t.Fatalf("首卡瞬时失败应记录扫描诊断提示，实际 errors=%v", res.Errors)
	}
	// 首卡保留 running 等待下轮重试，次卡不得被首卡错误短路，必须成功标记为已确认停机。
	n1, err := env.svc.GetNode(ctx, "node-err-first")
	if err != nil || n1.Status != "running" {
		t.Fatalf("复核报错的首卡应保守保留 running，实际 %+v err=%v", n1, err)
	}
	n2, err := env.svc.GetNode(ctx, "node-gone-second")
	if err != nil || n2.Status != "stopped" || !n2.VerifiedStopped {
		t.Fatalf("同账号第二张已消失云卡不得因首卡超时被短路漏清，实际 %+v err=%v", n2, err)
	}
}
