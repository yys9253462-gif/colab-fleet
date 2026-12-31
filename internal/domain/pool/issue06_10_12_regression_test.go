// 本文件为算力池三条核心议题的真实 Service + 离线假云端提供方回归测试：
// - #06：未确认停机的旧节点同端点重新纳管时原地复活单计燃速（绝不重复插行双计），以及旧库重复行保守审计修复；
// - #10：手动纳管严禁盲信陈旧发现缓存，必须强制实时探测云端并在失效/报错/并发停机时拒绝写入；
// - #12：多个公开创建意向混合核对时，单项探查/二次确认异常或通道忙立即清空该意向连续 404 计数，严禁跨错拼凑提前退场。
package pool

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestIssue06_UnverifiedStoppedReAdoptRevivesSingleRowAndBurnRate(t *testing.T) {
	t.Run("未确认停机旧节点远端仍在线时自动核对原地复活并保持燃速单计", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		t1 := t0.Add(30 * time.Minute)
		now := t1
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-i06-revive"
		email := "i06@example.test"
		ep := "gpu-g4-s-use5a3-i06a"
		s89SeedAccount(t, e, accID, "I06-Acc", email, t0)

		// 预置未确认停机的旧节点（cu_per_hour=3.0，手工关闭保活 keep_alive_manual=0，实测显存 22.49 GB）。
		oldCreated := t0.Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, keep_alive_enabled, keep_alive_manual, mode, verified_stopped,
			last_heartbeat_at, created_at, updated_at, runtime_started_at
		) VALUES ('node-old-i06', '待复核旧L4', 'colab', ?, 'L4-24GB', 22.49, 3.0, 'stopped',
			?, 0, 0, 'live', 0, ?, ?, ?, ?)`,
			accID, ep, oldCreated, oldCreated, oldCreated, oldCreated); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour = 3.0 WHERE id = ?`, accID); err != nil {
			t.Fatal(err)
		}
		// 挂出同端点待核对告警，触发 auto_verify 核对并走纳管分支。
		s89InsertNotice(t, e, "aud-i06-1", "task-i06", map[string]any{
			"account_id": accID, "account_alias": "I06-Acc", "endpoint": ep,
			"mode": "live", "owner": core.HashToken(email),
		}, t1.Add(-15*time.Second))

		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{
					ColabEndpoint: ep, GPUType: "L4-24GB", VRAMTotalGB: 24.0, CUPerHour: 3.0, CreatedAt: oldCreated,
				}}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 3.0}, nil
			},
		}

		group, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || group.Status != VerifyStatusResolvedAdopted {
			t.Fatalf("自动核对复活待复核旧节点失败：status=%s err=%v", group.Status, err)
		}

		// 核验：同端点只能保留 1 条行，不能插出第二条行；原旧行复活为 running，保留人工保活选择 0 与实测显存 22.49，重设计费边界 created_at=t1，燃速单计 3.0。
		var totalRows int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint=?`, accID, ep).Scan(&totalRows); err != nil || totalRows != 1 {
			t.Fatalf("绝不允许重复插入第二条同端点节点，实得行数=%d err=%v", totalRows, err)
		}
		var id, status, createdAt string
		var keepAlive int
		var vram, burnRate float64
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT id, status, created_at, keep_alive_enabled, vram_total_gb FROM pool_nodes WHERE account_id=? AND colab_endpoint=?`, accID, ep).
			Scan(&id, &status, &createdAt, &keepAlive, &vram); err != nil {
			t.Fatal(err)
		}
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id=?`, accID).Scan(&burnRate); err != nil {
			t.Fatal(err)
		}
		if id != "node-old-i06" || status != "running" {
			t.Fatalf("应原地复活原旧节点 node-old-i06 为 running，实际 id=%s status=%s", id, status)
		}
		if keepAlive != 0 {
			t.Fatalf("复活必须保留用户手工关闭保活的选择（keep_alive_manual=0），实际=%d", keepAlive)
		}
		if vram != 22.49 {
			t.Fatalf("复活不得用名义显存 24 覆盖已实测显存 22.49，实际=%.2f", vram)
		}
		if createdAt != t1.Format("2006-01-02T15:04:05Z") {
			t.Fatalf("复活必须重置本地计费时间边界以防重复结算，预期=%s 实际=%s", t1.Format("2006-01-02T15:04:05Z"), createdAt)
		}
		if burnRate != 3.0 {
			t.Fatalf("账号活跃燃速必须单计 3.0（严禁双计 6.0），实际=%.4f", burnRate)
		}

		// 再次并发/重复调用手动纳管与 adoptRemoteAssignmentTx 均幂等返回同一旧节点且燃速不变。
		var wg sync.WaitGroup
		ids := make([]string, 4)
		errs := make([]error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ids[idx], errs[idx] = e.svc.adoptRemoteAssignmentTx(ctx, accID, "I06-Acc", email, 0,
					RemoteAssignment{ColabEndpoint: ep, GPUType: "L4-24GB", VRAMTotalGB: 24.0, CUPerHour: 3.0}, t1, "admin")
			}(i)
		}
		wg.Wait()
		for i := 0; i < 4; i++ {
			if errs[i] != nil || ids[i] != "node-old-i06" {
				t.Fatalf("并发重复纳管未保持幂等：idx=%d id=%s err=%v", i, ids[i], errs[i])
			}
		}
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint=?`, accID, ep).Scan(&totalRows); err != nil || totalRows != 1 {
			t.Fatalf("并发重复纳管后仍应仅有 1 条节点，实得=%d", totalRows)
		}
	})

	t.Run("已确认停机旧节点的合法端点复用允许新建运行行且单计燃速", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
		tStop := t0.Add(time.Hour)
		tReuse := t0.Add(2 * time.Hour)
		e.svc.SetNowFunc(func() time.Time { return tReuse })

		accID := "acc-i06-reuse"
		email := "i06reuse@example.test"
		ep := "gpu-g4-s-use5a3-reuse1"
		s89SeedAccount(t, e, accID, "I06-Reuse", email, t0)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-stopped-ok', '已确认停机旧卡', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'stopped',
			?, 'live', 1, ?, ?, ?, ?)`,
			accID, ep, tStop.Format(time.RFC3339), tStop.Format(time.RFC3339), t0.Format(time.RFC3339), tStop.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		newID, err := e.svc.adoptRemoteAssignmentTx(ctx, accID, "I06-Reuse", email, 0,
			RemoteAssignment{ColabEndpoint: ep, GPUType: "L4-24GB", VRAMTotalGB: 24.0, CUPerHour: 3.0, CreatedAt: tReuse.Add(-5 * time.Minute).Format(time.RFC3339)},
			tReuse, "admin")
		if err != nil || newID == "" || newID == "node-stopped-ok" {
			t.Fatalf("已确认停机旧端点的新会话应合法创建新运行行，实得 id=%s err=%v", newID, err)
		}
		var burnRate float64
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id=?`, accID).Scan(&burnRate); err != nil || burnRate != 3.0 {
			t.Fatalf("复用后活跃燃速应单计 3.0，实际=%.4f err=%v", burnRate, err)
		}
	})

	t.Run("旧库已生成的重复行保守审计与修复不触碰云端且不伪造退款", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })
		ts := now.Format(time.RFC3339)

		accID := "acc-i06-legacy"
		ep := "gpu-g4-s-use5a3-dup1"
		s89SeedAccount(t, e, accID, "I06-Legacy", "legacy@example.test", now.Add(-time.Hour))
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES
			('dup-old', '旧未确认停机', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'stopped', ?, 'live', 0, ?, ?, ?),
			('dup-new', '重复运行行', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'running', ?, 'live', 0, ?, ?, ?)`,
			accID, ep, ts, ts, ts, accID, ep, ts, ts, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour = 6.0 WHERE id = ?`, accID); err != nil {
			t.Fatal(err)
		}

		op := &s89AutoVerifyOperator{}
		e.svc.operator = op

		auditItems, err := e.svc.AuditDuplicateActiveEndpoints(ctx)
		if err != nil || len(auditItems) != 1 || !auditItems[0].CanConservativelyFix || auditItems[0].CurrentBurnRateSum != 6.0 {
			t.Fatalf("旧库重复行审计结果不符：%+v err=%v", auditItems, err)
		}
		repaired, err := e.svc.RepairDuplicateUnverifiedStoppedRows(ctx, "admin")
		if err != nil || repaired != 1 {
			t.Fatalf("保守收敛重复未确认停机行失败：repaired=%d err=%v", repaired, err)
		}
		if op.releaseCalls != 0 {
			t.Fatalf("保守修复严禁凭本地状态直接释放云端实例，releaseCalls=%d", op.releaseCalls)
		}
		var burnRate float64
		var oldVerified, ledgerCnt, auditCnt int
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id=?`, accID).Scan(&burnRate)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT verified_stopped FROM pool_nodes WHERE id='dup-old'`).Scan(&oldVerified)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_records WHERE account_id=?`, accID).Scan(&ledgerCnt)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='pool.duplicate_endpoint_reconciled' AND resource=?`, ep).Scan(&auditCnt)
		if burnRate != 3.0 || oldVerified != 1 || ledgerCnt != 0 || auditCnt != 1 {
			t.Fatalf("保守修复结果异常：burn=%.2f oldVerified=%d ledgerCnt=%d auditCnt=%d", burnRate, oldVerified, ledgerCnt, auditCnt)
		}
	})

	t.Run("人工手动一键纳管面对未确认停机旧节点时原地复活并单计燃速", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 11, 30, 0, 0, time.UTC)
		t1 := t0.Add(20 * time.Minute)
		e.svc.SetNowFunc(func() time.Time { return t1 })

		accID := "acc-i06-manual"
		email := "i06manual@example.test"
		ep := "gpu-g4-s-use5a3-i06man"
		s89SeedAccount(t, e, accID, "I06-Manual", email, t0)
		oldTS := t0.Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, keep_alive_enabled, keep_alive_manual, mode, verified_stopped,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-old-i06-man', '待核实旧卡', 'colab', ?, 'L4-24GB', 22.49, 3.0, 'stopped',
			?, 0, 0, 'live', 0, ?, ?, ?)`, accID, ep, oldTS, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour = 3.0 WHERE id = ?`, accID); err != nil {
			t.Fatal(err)
		}

		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{ColabEndpoint: ep, GPUType: "L4-24GB", VRAMTotalGB: 24.0, CUPerHour: 3.0}},
					&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 3.0}, nil
			},
		}
		res, err := e.svc.AdoptDiscoveredCloudInstance(ctx, accID, CloudVerifyAdoptInstanceRequest{Endpoint: ep}, "admin")
		if err != nil || !res.OK || res.NodeID != "node-old-i06-man" {
			t.Fatalf("手动纳管未原地复活旧节点：res=%+v err=%v", res, err)
		}
		var rowsCnt int
		var burnRate float64
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint=?`, accID, ep).Scan(&rowsCnt)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id=?`, accID).Scan(&burnRate)
		if rowsCnt != 1 || burnRate != 3.0 {
			t.Fatalf("手动纳管后同端点应仅保留 1 行且单计燃速 3.0，实际 rows=%d burn=%.2f", rowsCnt, burnRate)
		}
	})
}

func TestIssue10_ManualAdoptRequiresFreshCloudObservation(t *testing.T) {
	t.Run("发现缓存命中但云端已释放时严禁重新登记为运行中并清理过期缓存", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
		now := t0
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-i10-stale"
		email := "i10stale@example.test"
		ep := "gpu-g4-s-jp1-i10stale"
		s89SeedAccount(t, e, accID, "I10-Stale", email, t0.Add(-2*time.Hour))

		// 本地存在更早的已确认停机记录，且当前存在待核对告警使首次扫描将 ep 写入 discoveredInstances 缓存。
		earlyStop := t0.Add(-30 * time.Minute).Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-old-stopped-i10', '旧已停机卡', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'stopped',
			?, 'live', 1, ?, ?, ?, ?)`,
			accID, ep, earlyStop, earlyStop, t0.Add(-time.Hour).Format(time.RFC3339), earlyStop); err != nil {
			t.Fatal(err)
		}
		s89InsertNotice(t, e, "aud-i10-1", "task-i10", map[string]any{
			"account_id": accID, "account_alias": "I10-Stale", "endpoint": ep,
			"source_type": "force_delete", "phase": "pool_force_delete",
			"mode": "live", "owner": core.HashToken(email),
		}, t0.Add(-20*time.Second))

		cloudAlive := true
		var cloudErr error
		op := &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if cloudErr != nil {
					return nil, nil, cloudErr
				}
				if !cloudAlive {
					return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
				}
				return []RemoteAssignment{{ColabEndpoint: ep, GPUType: "L4-24GB", VRAMTotalGB: 24.0, CUPerHour: 3.0}},
					&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 3.0}, nil
			},
		}
		e.svc.operator = op

		// T0：核对发现候选进入 found_running 缓存。
		g1, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || g1.Status != VerifyStatusFoundRunning || len(g1.DiscoveredInstances) != 1 {
			t.Fatalf("首轮核对未进入 found_running：%+v err=%v", g1, err)
		}

		// T1（10 分钟后）：云端探测出错（500）→ 严禁凭缓存写入 running！
		now = t0.Add(10 * time.Minute)
		cloudErr = errors.New("upstream 503 service unavailable")
		if _, err := e.svc.AdoptDiscoveredCloudInstance(ctx, accID, CloudVerifyAdoptInstanceRequest{Endpoint: ep}, "admin"); err == nil {
			t.Fatalf("实时探测异常时严禁凭陈旧缓存写入运行节点")
		}
		var runCnt int
		var burnRate float64
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND status='running'`, accID).Scan(&runCnt)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id=?`, accID).Scan(&burnRate)
		if runCnt != 0 || burnRate != 0 {
			t.Fatalf("探测异常后不应写入运行节点或恢复燃速：runCnt=%d burn=%.2f", runCnt, burnRate)
		}

		// T2：云端清单为空（实例已释放）→ 必须返回 ErrNodeNotFound，严禁写入 running，且清理过期缓存！
		cloudErr = nil
		cloudAlive = false
		_, err = e.svc.AdoptDiscoveredCloudInstance(ctx, accID, CloudVerifyAdoptInstanceRequest{Endpoint: ep}, "admin")
		if !errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("实例已在云端释放时手动纳管必须返回 ErrNodeNotFound，实际 err=%v", err)
		}
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND status='running'`, accID).Scan(&runCnt)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id=?`, accID).Scan(&burnRate)
		if runCnt != 0 || burnRate != 0 {
			t.Fatalf("已释放实例严禁重新登记成 running 或恢复燃速：runCnt=%d burn=%.2f", runCnt, burnRate)
		}
		mgr := e.svc.ensureAutoVerify()
		mgr.mu.Lock()
		cachedLeft := len(mgr.states[accID].discoveredInstances)
		mgr.mu.Unlock()
		if cachedLeft != 0 {
			t.Fatalf("实时确认实例已释放后应清理过期发现缓存，剩余=%d", cachedLeft)
		}
	})

	t.Run("实时探测确认在线时允许纳管且重复调用幂等", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 31, 9, 30, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-i10-live"
		email := "i10live@example.test"
		ep := "gpu-g4-s-jp1-i10live"
		s89SeedAccount(t, e, accID, "I10-Live", email, now.Add(-time.Hour))
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{
					ColabEndpoint: ep, GPUType: "L4-24GB", VRAMTotalGB: 24.0, CUPerHour: 2.73,
					CreatedAt: now.Add(-5 * time.Minute).Format(time.RFC3339),
				}}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 2.73}, nil
			},
		}
		res1, err := e.svc.AdoptDiscoveredCloudInstance(ctx, accID, CloudVerifyAdoptInstanceRequest{Endpoint: ep}, "admin")
		if err != nil || !res1.OK || res1.NodeID == "" {
			t.Fatalf("新鲜在线实例纳管失败：%+v err=%v", res1, err)
		}
		res2, err := e.svc.AdoptDiscoveredCloudInstance(ctx, accID, CloudVerifyAdoptInstanceRequest{Endpoint: ep}, "admin")
		if err != nil || !res2.OK || res2.NodeID != res1.NodeID {
			t.Fatalf("重复纳管必须幂等返回同一节点：first=%s second=%s err=%v", res1.NodeID, res2.NodeID, err)
		}
	})
}

func TestIssue12_MixedPublicIntentsErrorResetsSingleIntentStreak(t *testing.T) {
	runMixedScenario := func(t *testing.T, round70FailureMode string) {
		t.Helper()
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 13, 0, 0, 0, time.UTC)
		now := t0
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-i12-" + round70FailureMode
		email := "i12-" + round70FailureMode + "@example.test"
		ownerHash := core.HashToken(email)
		rtA := "pci-nexus-i12-a-" + round70FailureMode
		rtB := "pci-nexus-i12-b-" + round70FailureMode
		epB := "gpu-g4-s-use5a3-i12b-" + round70FailureMode
		s89SeedAccount(t, e, accID, "I12-Acc", email, t0.Add(-time.Hour))

		for _, rt := range []string{rtA, rtB} {
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
				(account_id, endpoint, runtime_id, owner_hash, released, pending_create, updated_at)
				VALUES (?, ?, ?, ?, 0, 1, ?)`, accID, rt, rt, ownerHash, t0.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
		}

		stage := "t30"
		retired := map[string]bool{}
		op := &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
			},
			onProbePublic: func(_ context.Context, _, runtimeID string) (*RemoteAssignment, error) {
				switch runtimeID {
				case rtA:
					if stage == "t70" {
						switch round70FailureMode {
						case "probe_err":
							return nil, errors.New("HTTP 500 internal error")
						case "probe_busy":
							return nil, colab.ErrCLIProfileBusy
						case "probe_online":
							return &RemoteAssignment{ColabEndpoint: "gpu-g4-s-use5a3-temp-" + round70FailureMode, GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.5}, nil
						}
					}
					return nil, nil // 结构化 404
				case rtB:
					if stage == "t70" {
						// t=70s 同轮 B 被发现在线可纳管。
						return &RemoteAssignment{ColabEndpoint: epB, GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 2.73}, nil
					}
					return nil, nil
				}
				return nil, nil
			},
			onConfirmPubAbs: func(_ context.Context, _, runtimeID string) (bool, error) {
				if runtimeID == rtA && stage == "t70" {
					switch round70FailureMode {
					case "confirm_err":
						return false, errors.New("HTTP 502 bad gateway")
					case "confirm_busy":
						return false, colab.ErrCLIProfileBusy
					case "confirm_false":
						return false, nil
					}
				}
				if runtimeID == rtB && stage == "t30" {
					// t=30s 时 B 尚不确定缺失，避免提前推进 B 计数。
					return false, nil
				}
				return true, nil
			},
			onPersistPublic: func(_ context.Context, acc, ep, rt string) error {
				_, err := e.store.SQL.ExecContext(ctx, `UPDATE colab_public_runtime_links SET endpoint=?, pending_create=0 WHERE account_id=? AND runtime_id=?`, ep, acc, rt)
				return err
			},
			onRetirePublic: func(_ context.Context, acc, _, rt string) error {
				retired[rt] = true
				_, err := e.store.SQL.ExecContext(ctx, `UPDATE colab_public_runtime_links SET released=1, pending_create=0 WHERE account_id=? AND runtime_id=?`, acc, rt)
				return err
			},
		}
		e.svc.operator = op

		// t=30s：A 结构化 404 且二次确认缺失通过 => A 连续计数 = [30]。
		now = t0.Add(30 * time.Second)
		stage = "t30"
		if _, err := e.svc.RecheckAccountVerification(ctx, accID); err != nil {
			t.Fatalf("t=30s 核对失败：%v", err)
		}
		if retired[rtA] {
			t.Fatalf("t=30s 仅一次 404 且未满 120s 不得退场")
		}

		// t=70s：A 发生异常/忙/未知，同轮 B 发现在线并正常纳管。
		now = t0.Add(70 * time.Second)
		stage = "t70"
		if _, err := e.svc.RecheckAccountVerification(ctx, accID); err != nil {
			t.Fatalf("t=70s 混合核对失败：%v", err)
		}
		var bNodeCnt int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint=? AND status='running'`, accID, epB).Scan(&bNodeCnt); err != nil || bNodeCnt != 1 {
			t.Fatalf("t=70s 正常在线意向 B 应独立成功纳管进显卡池，bNodeCnt=%d err=%v", bNodeCnt, err)
		}
		if retired[rtA] {
			t.Fatalf("t=70s A 处于异常/非确认状态不得退场")
		}

		// t=130s：虽然已满 120s 且本次 A 为结构化 404，但 70s 错误已清零 A 的连续计数，此时仅算第 1 次，严禁退场！
		now = t0.Add(130 * time.Second)
		stage = "t130"
		g130, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil {
			t.Fatalf("t=130s 核对失败：%v", err)
		}
		if retired[rtA] || g130.Status == VerifyStatusResolvedClear {
			t.Fatalf("缺陷复现（mode=%s）：t=70s 异常未清空连续 404 计数，导致 t=130s 跨越异常拼凑 2 次提前退场！status=%s", round70FailureMode, g130.Status)
		}

		// t=165s：距 130s 满 35s (>=30s) 第二次连续干净 404 => 满足 2/2 连续红线，合法退场归档！
		now = t0.Add(165 * time.Second)
		stage = "t165"
		g165, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil {
			t.Fatalf("t=165s 核对失败：%v", err)
		}
		if !retired[rtA] || g165.Status != VerifyStatusResolvedClear {
			t.Fatalf("t=165s 满足连续 2 次干净 404 后应正常退场归档（mode=%s），retired=%v status=%s", round70FailureMode, retired[rtA], g165.Status)
		}
		var retireAuditCnt int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='pool.public_create_intent_verified' AND resource=?`, rtA).Scan(&retireAuditCnt); err != nil || retireAuditCnt < 1 {
			t.Fatalf("退场归档后应写入公开意向核对审计日志，cnt=%d err=%v", retireAuditCnt, err)
		}
	}

	t.Run("混合核对_A探查500异常且B在线", func(t *testing.T) { runMixedScenario(t, "probe_err") })
	t.Run("混合核对_A二次确认502异常且B在线", func(t *testing.T) { runMixedScenario(t, "confirm_err") })
	t.Run("混合核对_A探查通道忙且B在线", func(t *testing.T) { runMixedScenario(t, "probe_busy") })
	t.Run("混合核对_A二次确认通道忙且B在线", func(t *testing.T) { runMixedScenario(t, "confirm_busy") })
	t.Run("混合核对_A二次确认未知false且B在线", func(t *testing.T) { runMixedScenario(t, "confirm_false") })
}
