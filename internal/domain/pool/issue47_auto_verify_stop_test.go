// 本文件为议题 #47 的真实 Service + 离线假云端提供方专项回归测试：
// 验证自动核对的手动一键停机（StopDiscoveredCloudInstance）与自动精准败方停机（auto_stop_loser）
// 在云端双查确认释放后，同步将同端点下的未确认停机历史行（stopped + verified_stopped=0）原地升级为 verified_stopped=1、
// 清零账号燃速、零重复结算、写入可供 hasStoppedEndpointAtOrAfter 识别的停机证据，并在异常/冲突路径拒绝假收敛。
package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestIssue47_AutoVerifyStopConfirmsUnverifiedStoppedRowAndZerosBurnRate(t *testing.T) {
	t.Run("手动一键停机双查成功同步确认同端点未确认停机旧行并清零燃速且零重复结算", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		t1 := t0.Add(30 * time.Minute)
		now := t1
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-i47-manual"
		otherAccID := "acc-i47-other"
		email := "i47-manual@example.test"
		ep := "gpu-g4-s-use5a3-i47m"
		otherEP := "gpu-g4-s-use5a3-i47other"
		s89SeedAccount(t, e, accID, "I47-Manual", email, t0)
		s89SeedAccount(t, e, otherAccID, "I47-Other", "i47-other@example.test", t0)

		ts0 := t0.Format(time.RFC3339)
		// 同账号预置：待确认旧行（目标端点，3.0 CU/h）、不同端点待确认旧行（2.0 CU/h，须保留）以及跨账号同端点旧行（须保留）。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
		) VALUES
			('node-i47-target', '待复核目标卡', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'stopped', ?, 'live', 0, ?, ?, ?, ?),
			('node-i47-keep',   '他端点待复核', 'colab', ?, 'T4-16GB', 16.0, 2.0, 'stopped', ?, 'live', 0, ?, ?, ?, ?),
			('node-i47-xacc',   '他账号同端点', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'stopped', ?, 'live', 0, ?, ?, ?, ?)`,
			accID, ep, ts0, ts0, ts0, ts0,
			accID, otherEP, ts0, ts0, ts0, ts0,
			otherAccID, ep, ts0, ts0, ts0, ts0); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour = 5.0, sync_revision = 4, sync_applied_revision = 4 WHERE id = ?`, accID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour = 3.0 WHERE id = ?`, otherAccID); err != nil {
			t.Fatal(err)
		}

		op := &s89AutoVerifyOperator{
			onReleaseRuntime: func(_ context.Context, req ReleaseRuntimeRequest) (bool, error) {
				if !req.EnforceDoubleCheck || req.ColabEndpoint != ep {
					t.Errorf("释放参数不符合双查契约：%+v", req)
				}
				return true, nil
			},
		}
		e.svc.operator = op

		res, err := e.svc.StopDiscoveredCloudInstance(ctx, accID, CloudVerifyStopInstanceRequest{Endpoint: ep}, "admin")
		if err != nil || !res.OK || !res.VerifiedStopped {
			t.Fatalf("一键停机失败：res=%+v err=%v", res, err)
		}

		// 核验：仅目标旧行升级为 verified_stopped=1，其余行原样保留；账号燃速 5.0 -> 2.0；同步修订推进至 5；账本零重复结算。
		var targetVer, keepVer, xaccVer int
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT verified_stopped FROM pool_nodes WHERE id='node-i47-target'`).Scan(&targetVer)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT verified_stopped FROM pool_nodes WHERE id='node-i47-keep'`).Scan(&keepVer)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT verified_stopped FROM pool_nodes WHERE id='node-i47-xacc'`).Scan(&xaccVer)
		if targetVer != 1 || keepVer != 0 || xaccVer != 0 {
			t.Fatalf("同端点确认升级范围错误：target=%d keep=%d xacc=%d；期望 1/0/0", targetVer, keepVer, xaccVer)
		}
		var burnRate float64
		var rev, applied int64
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour, sync_revision, sync_applied_revision FROM accounts WHERE id=?`, accID).Scan(&burnRate, &rev, &applied); err != nil {
			t.Fatal(err)
		}
		if burnRate != 2.0 || rev != 5 || applied != 5 {
			t.Fatalf("账号燃速或修订收敛错误：burn=%.4f rev=%d applied=%d；期望 2.0/5/5", burnRate, rev, applied)
		}
		var ledgerCnt int
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_records WHERE account_id=?`, accID).Scan(&ledgerCnt)
		if ledgerCnt != 0 {
			t.Fatalf("二次确认升级原停机旧行绝不允许重复写入账本结算流水，实得=%d", ledgerCnt)
		}

		// 核验停机证据可被 hasStoppedEndpointAtOrAfter 认可（含后续删除行后仍凭审计生效）。
		if ok, err := hasStoppedEndpointAtOrAfter(ctx, e.store.Reader(), accID, string(core.ModeLive), ep, t1.Add(-time.Minute)); err != nil || !ok {
			t.Fatalf("停机确认后应存在可供扫描认可的停机证据：ok=%v err=%v", ok, err)
		}

		// 重复幂等重试：再次调用对已确认行安全幂等，不报错、不写重复结算。
		res2, err2 := e.svc.StopDiscoveredCloudInstance(ctx, accID, CloudVerifyStopInstanceRequest{Endpoint: ep}, "admin")
		if err2 != nil || !res2.OK || !res2.VerifiedStopped {
			t.Fatalf("重复一键停机未保持幂等：res=%+v err=%v", res2, err2)
		}
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_records WHERE account_id=?`, accID).Scan(&ledgerCnt)
		if ledgerCnt != 0 {
			t.Fatalf("幂等重试不应写入账本流水，实得=%d", ledgerCnt)
		}
	})

	t.Run("双查失败时不升级未确认行且保留原燃速", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return t0.Add(10 * time.Minute) })

		accID := "acc-i47-fail"
		ep := "gpu-g4-s-use5a3-i47f"
		s89SeedAccount(t, e, accID, "I47-Fail", "i47-fail@example.test", t0)
		ts0 := t0.Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-i47-f', '待复核卡', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'stopped', ?, 'live', 0, ?, ?, ?)`,
			accID, ep, ts0, ts0, ts0); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour = 3.0 WHERE id = ?`, accID); err != nil {
			t.Fatal(err)
		}
		e.svc.operator = &s89AutoVerifyOperator{
			onReleaseRuntime: func(_ context.Context, _ ReleaseRuntimeRequest) (bool, error) {
				return false, ErrStopNotVerified
			},
		}

		if _, err := e.svc.StopDiscoveredCloudInstance(ctx, accID, CloudVerifyStopInstanceRequest{Endpoint: ep}, "admin"); !errors.Is(err, ErrStopNotVerified) {
			t.Fatalf("双查未确认必须返回 ErrStopNotVerified，实得=%v", err)
		}
		var ver int
		var burn float64
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT verified_stopped FROM pool_nodes WHERE id='node-i47-f'`).Scan(&ver)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id=?`, accID).Scan(&burn)
		if ver != 0 || burn != 3.0 {
			t.Fatalf("双查失败后不得假停机或清零燃速：verified=%d burn=%.4f", ver, burn)
		}
	})

	t.Run("停机在途期间旧行被并发复活时拒绝假收敛并返回冲突", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return t0.Add(10 * time.Minute) })

		accID := "acc-i47-race"
		ep := "gpu-g4-s-use5a3-i47r"
		s89SeedAccount(t, e, accID, "I47-Race", "i47-race@example.test", t0)
		ts0 := t0.Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-i47-r', '待复核卡', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'stopped', ?, 'live', 0, ?, ?, ?)`,
			accID, ep, ts0, ts0, ts0); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour = 3.0 WHERE id = ?`, accID); err != nil {
			t.Fatal(err)
		}
		e.svc.operator = &s89AutoVerifyOperator{
			onReleaseRuntime: func(pctx context.Context, _ ReleaseRuntimeRequest) (bool, error) {
				// 模拟云端释放返回期间，另一路扫描把该节点原地复活为 running 且推进修订号。
				_, _ = e.store.SQL.ExecContext(pctx, `UPDATE pool_nodes SET status='running', colab_presence_revision=colab_presence_revision+1 WHERE id='node-i47-r'`)
				return true, nil
			},
		}

		if _, err := e.svc.StopDiscoveredCloudInstance(ctx, accID, CloudVerifyStopInstanceRequest{Endpoint: ep}, "admin"); !errors.Is(err, ErrNodeStateConflict) {
			t.Fatalf("停机期间节点复活必须返回 ErrNodeStateConflict，实得=%v", err)
		}
		var status string
		var ver int
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT status, verified_stopped FROM pool_nodes WHERE id='node-i47-r'`).Scan(&status, &ver)
		if status != "running" || ver != 0 {
			t.Fatalf("冲突时不得覆盖复活后的节点状态：status=%s ver=%d", status, ver)
		}
	})

	t.Run("自动精准败方停机与手动一键停机共享同一确认语义", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		t1 := t0.Add(20 * time.Minute)
		e.svc.SetNowFunc(func() time.Time { return t1 })

		accID := "acc-i47-loser"
		email := "i47-loser@example.test"
		ep := "gpu-g4-s-use5a3-i47l"
		s89SeedAccount(t, e, accID, "I47-Loser", email, t0)
		ts0 := t0.Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-i47-loser', '待复核败方旧行', 'colab', ?, 'L4-24GB', 24.0, 3.0, 'stopped', ?, 'live', 0, ?, ?, ?)`,
			accID, ep, ts0, ts0, ts0); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour = 3.0 WHERE id = ?`, accID); err != nil {
			t.Fatal(err)
		}
		// 挂出精确败方待释放告警，触发 auto_verify 情况②自动双查停机。
		s89InsertNotice(t, e, "aud-i47-loser", "task-i47", map[string]any{
			"account_id": accID, "account_alias": "I47-Loser", "endpoint": ep,
			"mode": "live", "owner": core.HashToken(email),
			"source_type": "post_winner_recheck", "phase": "post_winner_recheck",
		}, t1.Add(-15*time.Second))

		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{
					ColabEndpoint: ep, GPUType: "L4-24GB", VRAMTotalGB: 24.0, CUPerHour: 3.0, CreatedAt: ts0,
				}}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 3.0}, nil
			},
			onReleaseRuntime: func(_ context.Context, _ ReleaseRuntimeRequest) (bool, error) {
				return true, nil
			},
		}

		group, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || group.Status != VerifyStatusResolvedStopped {
			t.Fatalf("自动败方停机未收敛为 resolved_stopped：status=%s err=%v", group.Status, err)
		}
		var ver int
		var burn float64
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT verified_stopped FROM pool_nodes WHERE id='node-i47-loser'`).Scan(&ver)
		_ = e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id=?`, accID).Scan(&burn)
		if ver != 1 || burn != 0.0 {
			t.Fatalf("自动败方停机后必须同步确认旧行并清零燃速：verified=%d burn=%.4f", ver, burn)
		}
	})

	t.Run("普通未登记云端实例双查停机仍写入可供扫描认可的停机证据", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		t1 := t0.Add(15 * time.Minute)
		e.svc.SetNowFunc(func() time.Time { return t1 })

		accID := "acc-i47-unreg"
		ep := "gpu-g4-s-use5a3-i47u"
		s89SeedAccount(t, e, accID, "I47-Unreg", "i47-unreg@example.test", t0)
		e.svc.operator = &s89AutoVerifyOperator{
			onReleaseRuntime: func(_ context.Context, _ ReleaseRuntimeRequest) (bool, error) {
				return true, nil
			},
		}
		res, err := e.svc.StopDiscoveredCloudInstance(ctx, accID, CloudVerifyStopInstanceRequest{Endpoint: ep}, "admin")
		if err != nil || !res.OK || !res.VerifiedStopped {
			t.Fatalf("未登记实例一键停机失败：res=%+v err=%v", res, err)
		}
		if ok, err := hasStoppedEndpointAtOrAfter(ctx, e.store.Reader(), accID, string(core.ModeLive), ep, t1.Add(-time.Minute)); err != nil || !ok {
			t.Fatalf("未登记实例停机后必须保留可被扫描认可的停机证据：ok=%v err=%v", ok, err)
		}
	})
}
