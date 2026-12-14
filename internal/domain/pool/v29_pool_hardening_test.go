// 本文件为 v2.2.29 混合显卡池全量加固专项回归测试，覆盖：
// - P-08：不可变 stopped_at 与 updated_at 解耦（72h 保留窗、多卡分摊、旧端点防污染卫兵、复活与重启清零）；
// - P-09 & P-13：ScanAccountsForUntracked 新卡纳管与未核实停机复活接入 72h 旧端点卫兵，复活同步清退避与旧告警；
// - P-10：ReconcileNode 实机转 72h 护账留痕并补做停机结算；StopNode 并发遭遇 SessionGone / ReconcileNode 零漏结算；
// - P-11：UpdateNode 禁覆写 lock_holder；ClaimNodeLock 单事务检活跃训练与 training_node_guards；UnlockNodeByHolder 原子 CAS；非强制删卡拦锁与训练；
// - P-12：演练模式 ScanAccountsForUntracked 立即短路不外联谷歌；全量写接口严格隔离 live/simulation 模式；
// - P-14：远端观测秒级对齐防同秒反杀、RemoteModels 纳入过期守卫与 InvalidateRemoteNodeLocal；
// - E-05：72h 已确认停机留痕卡删号不误标 AccountMissing，且不污染 TotalNodes；
// - POOL-09/10/11/12/13：CPU/TPU/新型号停机卡可清理、统一停机清零字段与真实操作者、非 SSH 无变更不推 updated_at 与 StartNode 核验 RowsAffected、HeartbeatNode 不泄露英文 sql: no rows、RemoveReleasedPeerInTx 失效远端观测缓存。
package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type combinedStopReconcileOp struct {
	fakePoolOperator
	release func(context.Context, ReleaseRuntimeRequest) (bool, error)
	check   func(account, endpoint string) (bool, error)
}

func (o *combinedStopReconcileOp) ReleaseRuntime(ctx context.Context, req ReleaseRuntimeRequest) (bool, error) {
	return o.release(ctx, req)
}

func (o *combinedStopReconcileOp) ConfirmRuntimeAbsent(_ context.Context, account, endpoint string) (bool, error) {
	return o.check(account, endpoint)
}

func TestV29P08ImmutableStoppedAtDecoupledFromUpdatedAt(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()
	t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	now := t0
	env.svc.SetNowFunc(func() time.Time { return now })

	// 1. 实机卡 A 在 T0 开卡，T0+1h 确认停机，写入不可变 stopped_at = T0+1h。
	seedAccountAndColabNode(t, env.store, "acc-p08", "node-a", 200.0, 10.0, t0.Format(time.RFC3339), "")
	if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-p08' WHERE id='node-a'`); err != nil {
		t.Fatal(err)
	}
	stopA := t0.Add(time.Hour)
	now = stopA
	if _, err := env.svc.StopNode(ctx, "node-a", StopNodeRequest{Reason: "首次停机"}, "admin"); err != nil {
		t.Fatalf("停机 node-a 失败: %v", err)
	}
	wantStoppedA := stopA.Format("2006-01-02T15:04:05Z")
	gotA, err := env.svc.GetNode(ctx, "node-a")
	if err != nil || gotA.StoppedAt == nil || *gotA.StoppedAt != wantStoppedA {
		t.Fatalf("停机后 stopped_at 期望 %s，实际 %v err=%v", wantStoppedA, gotA.StoppedAt, err)
	}

	// 2. T0+3h 编辑已停机卡 A 的备注：updated_at 推进至 T0+3h，但 stopped_at 必须保持 T0+1h 不可变。
	editAt := t0.Add(3 * time.Hour)
	now = editAt
	note := "补记备注不影响护账时刻"
	editedA, err := env.svc.UpdateNode(ctx, "node-a", UpdateNodeRequest{Note: &note}, "admin")
	if err != nil {
		t.Fatalf("编辑已停机卡备注失败: %v", err)
	}
	if editedA.UpdatedAt != editAt.Format("2006-01-02T15:04:05Z") {
		t.Fatalf("备注更新应推进 updated_at，实际 %s", editedA.UpdatedAt)
	}
	if editedA.StoppedAt == nil || *editedA.StoppedAt != wantStoppedA {
		t.Fatalf("编辑备注绝不能篡改不可变 stopped_at，期望 %s 实际 %v", wantStoppedA, editedA.StoppedAt)
	}

	// 3. 多卡分摊不受改备注污染：卡 B 在 T0+1h30m 开卡，T0+2h 收到 10 CU 无 node_id 同步流水，T0+4h 停机。
	//    因卡 A 的 stopped_at (T0+1h) < T0+2h（尽管其 updated_at=T0+3h > T0+2h），卡 B 应全额抵扣 10 CU。
	startB := t0.Add(90 * time.Minute)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour,
			status, colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-b', '云卡-b', '', 'colab', 'acc-p08', 'G4-Blackwell-96GB', 96, 10.0,
			'running', 'ep-p08-b', 'live', 0, ?, ?, ?)`,
		startB.Format(time.RFC3339), startB.Format(time.RFC3339), startB.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, mode, note, created_at)
		VALUES ('led-p08-sync', 'acc-p08', '账号-acc-p08', NULL, 'G4-Blackwell-96GB', 30, 10.0, 'live', ?, ?)`,
		LiveBalanceSyncLedgerNotePrefix+"（单卡期间）", t0.Add(2*time.Hour).Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(4 * time.Hour)
	resB, err := env.svc.StopNode(ctx, "node-b", StopNodeRequest{Reason: "卡B停机"}, "admin")
	if err != nil || resB.AlreadySyncedCU != 10.0 {
		t.Fatalf("改备注后的旧卡 A 不得参与 T0+2h 多卡分摊，期望卡 B 抵扣 10.0，实际 res=%+v err=%v", resB, err)
	}

	// 4. 旧端点防污染卫兵同样按 stopped_at (T0+1h) 判断：
	//    T0+2h 复用 ep-p08 开新卡 D，其真实开卡时间为 T0+1h30m（晚于停机 T0+1h、早于改备注 T0+3h）应允许写入。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour,
			status, colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-d', '复用新卡D', 'colab', 'acc-p08', 'G4-Blackwell-96GB', 96, 10.0,
			'running', 'ep-p08', 'live', 0, ?, ?, ?)`,
		t0.Add(2*time.Hour).Format(time.RFC3339), t0.Add(2*time.Hour).Format(time.RFC3339), t0.Add(2*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	tx, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := RecordRuntimeStart(ctx, tx, "acc-p08", "live", "ep-p08", t0.Add(30*time.Minute)); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var startedD sql.NullString
	_ = env.store.Reader().QueryRowContext(ctx, `SELECT runtime_started_at FROM pool_nodes WHERE id='node-d'`).Scan(&startedD)
	if startedD.Valid {
		t.Fatalf("早于 stopped_at(T0+1h) 的旧会话时间不得写入新卡 D，实际 %q", startedD.String)
	}
	tx2, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	validNewStart := t0.Add(90 * time.Minute)
	if err := RecordRuntimeStart(ctx, tx2, "acc-p08", "live", "ep-p08", validNewStart); err != nil {
		_ = tx2.Rollback()
		t.Fatal(err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = env.store.Reader().QueryRowContext(ctx, `SELECT runtime_started_at FROM pool_nodes WHERE id='node-d'`).Scan(&startedD)
	if !startedD.Valid || startedD.String != validNewStart.Format(time.RFC3339) {
		t.Fatalf("晚于 stopped_at(T0+1h) 的合法新开卡时间不应被改备注 updated_at(T0+3h) 误拦，实际 %+v", startedD)
	}

	// 5. 72 小时保留窗严格以 stopped_at (T0+1h) 起算：T0+1h+72h+1s（早于 T0+3h+72h）即应自动清理卡 A。
	now = stopA.Add(72*time.Hour + time.Second)
	if removed := env.svc.PurgeStoppedCloudNodes(ctx, "test"); removed != 1 {
		t.Fatalf("应按不可变 stopped_at 精准清理超 72h 的 node-a，实际清理 %d", removed)
	}
	if _, err := env.svc.GetNode(ctx, "node-a"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("超 72h 的 node-a 应已被清理，err=%v", err)
	}
	if _, err := env.svc.GetNode(ctx, "node-b"); err != nil {
		t.Fatalf("未超 72h 的 node-b 应继续保留，err=%v", err)
	}

	// 6. 自有 SSH 节点停机写入 stopped_at，重新启用 StartNode 后清空 stopped_at。
	sshNode, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name: "P08测试机", GPUType: "RTX-4090", VRAMTotalGB: 24,
		SSHHost: "203.0.113.18", SSHPort: 22, SSHUser: "ops",
		SSHAuthType: "password", SSHCredential: "FAKE-P08-PASS-TEST-ONLY",
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.StopNode(ctx, sshNode.ID, StopNodeRequest{}, "admin"); err != nil {
		t.Fatal(err)
	}
	stoppedSSH, err := env.svc.GetNode(ctx, sshNode.ID)
	if err != nil || stoppedSSH.StoppedAt == nil || *stoppedSSH.StoppedAt == "" {
		t.Fatalf("SSH 节点停机后应写入 stopped_at，实际 %v err=%v", stoppedSSH.StoppedAt, err)
	}
	env.svc.SetSSHReachabilityProbe(func(context.Context, colab.SSHDirectOptions) error { return nil })
	restartedSSH, err := env.svc.StartNode(ctx, sshNode.ID, "admin")
	if err != nil || restartedSSH.Status != "running" || restartedSSH.StoppedAt != nil {
		t.Fatalf("SSH 节点重新启用后应清空 stopped_at，实际 status=%s stoppedAt=%v err=%v", restartedSSH.Status, restartedSSH.StoppedAt, err)
	}
}

func TestV29P09ScanEndpointReuseGuardAndRevivalCleanup(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()
	t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	stopAt := t0.Add(time.Hour)
	scanAt := t0.Add(2 * time.Hour)
	env.svc.SetNowFunc(func() time.Time { return scanAt })

	// 场景 A：旧卡在 ep-reuse-new 上于 T0+1h 确认停机；T0+2h 扫描新卡复用该端点且 CLI 返旧时间 T0。
	seedAccountAndColabNode(t, env.store, "acc-p09", "old-stopped-1", 100, 10, t0.Format(time.RFC3339), "")
	if _, err := env.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET status='stopped', verified_stopped=1, colab_endpoint='ep-reuse-new',
		       stopped_at=?, updated_at=? WHERE id='old-stopped-1'`,
		stopAt.Format(time.RFC3339), stopAt.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	// 场景 B：同一账号在 ep-reuse-revive 上同时有历史确认停机卡（stopped_at=T0+1h）与待复核停机卡（含残留退避与告警）。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour,
			status, colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
		) VALUES
		('old-stopped-2', '旧停机卡2', 'colab', 'acc-p09', 'L4-24GB', 24, 4.82,
		 'stopped', 'ep-reuse-revive', 'live', 1, ?, ?, ?, ?),
		('unverified-revive', '待复核卡', 'colab', 'acc-p09', 'L4-24GB', 24, 4.82,
		 'stopped', 'ep-reuse-revive', 'live', 0, ?, ?, ?, ?)`,
		stopAt.Format(time.RFC3339), t0.Format(time.RFC3339), t0.Format(time.RFC3339), stopAt.Format(time.RFC3339),
		stopAt.Format(time.RFC3339), t0.Format(time.RFC3339), t0.Format(time.RFC3339), stopAt.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET keep_alive_enabled=0, heartbeat_failed_at=?, last_keep_alive_error='旧退避告警'
		WHERE id='unverified-revive'`, stopAt.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	env.op.orphans["acc-p09"] = []RemoteAssignment{
		{ColabEndpoint: "ep-reuse-new", GPUType: "G4-Blackwell-96GB", VRAMTotalGB: 96, CUPerHour: 12.35, CreatedAt: t0.Format(time.RFC3339)},
		{ColabEndpoint: "ep-reuse-revive", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82, CreatedAt: t0.Format(time.RFC3339)},
	}
	out, err := env.svc.ScanAccountsForUntracked(ctx, []string{"acc-p09"}, "admin")
	if err != nil || out.OrphansFound != 2 {
		t.Fatalf("扫描应纳管 1 新卡并复活 1 待复核卡，实际 res=%+v err=%v", out, err)
	}

	// 验证场景 A：新卡绝不得回拨 created_at 到 T0，runtime_started_at 为空，ID 前缀退回 node-orphan-。
	var newID, newCreated string
	var newStart sql.NullString
	if err := env.store.Reader().QueryRowContext(ctx, `
		SELECT id, created_at, runtime_started_at FROM pool_nodes
		WHERE colab_endpoint='ep-reuse-new' AND status='running'`).Scan(&newID, &newCreated, &newStart); err != nil {
		t.Fatalf("查询新纳管卡失败: %v", err)
	}
	if !strings.HasPrefix(newID, "node-orphan-") || newCreated != scanAt.Format("2006-01-02T15:04:05Z") || newStart.Valid {
		t.Fatalf("旧端点卫兵未拦截新卡回拨: id=%s created=%s runtime_started_at=%+v", newID, newCreated, newStart)
	}

	// 验证场景 B：复活卡清空 stopped_at、heartbeat_failed_at、last_keep_alive_error，重开保活，且 runtime_started_at 不被旧 T0 污染。
	revived, err := env.svc.GetNode(ctx, "unverified-revive")
	if err != nil {
		t.Fatal(err)
	}
	if revived.Status != "running" || !revived.KeepAliveEnabled || revived.StoppedAt != nil ||
		revived.RuntimeStartedAt != nil || revived.LastKeepAliveError != nil ||
		revived.LastHeartbeatAt != scanAt.Format("2006-01-02T15:04:05Z") {
		t.Fatalf("复活卡状态、保活或防污染卫兵异常: %+v", revived)
	}
	var hbFailed sql.NullString
	_ = env.store.Reader().QueryRowContext(ctx, `SELECT heartbeat_failed_at FROM pool_nodes WHERE id='unverified-revive'`).Scan(&hbFailed)
	if hbFailed.Valid && hbFailed.String != "" {
		t.Fatalf("复活卡必须清空 heartbeat_failed_at，实际 %q", hbFailed.String)
	}
	requireClearCount(t, env, 1, "SELECT COUNT(*) FROM audit_logs WHERE resource='unverified-revive' AND action='pool.node_revived'")
}

func TestV29P10ConcurrentStopWithSessionGoneAndReconcileNeverLosesSettlement(t *testing.T) {
	t.Run("StopNode并发遭遇SessionGone仍保证一次停机结算与字段清零", func(t *testing.T) {
		env := stopReceiptFixture(t)
		ctx := t.Context()
		if _, err := env.store.SQL.ExecContext(ctx, `
			UPDATE pool_nodes SET lock_holder='busy-agent', locked_at='2026-01-02T10:10:00Z',
			       proxy_token_encrypted='FAKE-ENC-TOK', jupyter_kernel_id='kern-p10'
			WHERE id='target'`); err != nil {
			t.Fatal(err)
		}

		// StopNode 在 ReleaseRuntime 外部调用期间，保活 SessionGone 抢先提交。
		env.svc.operator = &stopReceiptOperator{
			fakePoolOperator: fakePoolOperator{keepAliveResult: KeepAliveResult{SessionGone: true}},
			release: func(rCtx context.Context, _ ReleaseRuntimeRequest) (bool, error) {
				hb, err := env.svc.HeartbeatNode(rCtx, "target", "ops-manual")
				if err != nil || !hb.SessionGone {
					t.Errorf("并发 SessionGone 应成功抢先提交: hb=%+v err=%v", hb, err)
				}
				return true, nil
			},
		}
		res, err := env.svc.StopNode(ctx, "target", StopNodeRequest{Force: true, Reason: "并发释放"}, "admin")
		if err != nil || !res.OK || res.SettledCU != 0 {
			t.Fatalf("后提交的 StopNode 应幂等返回不重复结算: res=%+v err=%v", res, err)
		}
		got := readStopState(t, env, "target", "a")
		if got.nodes != 1 || got.verified != 1 || got.ledger != 1 || got.cost != 5.0 || got.balance != 95.0 || got.remaining != 95.0 || got.burn != 0 || got.onlineModels != 0 {
			t.Fatalf("并发 SessionGone 必须完整结算 5.0 CU 且保留 72h 行: %+v", got)
		}
		// POOL-10 校验：SessionGone 清空 lock_holder/locked_at/proxy_token_encrypted/jupyter_kernel_id 并写入真实 actor。
		var tok, stoppedAt string
		var holder, lockedAt, kern sql.NullString
		if err := env.store.Reader().QueryRowContext(ctx, `
			SELECT COALESCE(proxy_token_encrypted,''), stopped_at, lock_holder, locked_at, jupyter_kernel_id
			FROM pool_nodes WHERE id='target'`).Scan(&tok, &stoppedAt, &holder, &lockedAt, &kern); err != nil {
			t.Fatal(err)
		}
		if tok != "" || stoppedAt == "" || holder.Valid || lockedAt.Valid || kern.Valid {
			t.Fatalf("SessionGone 漏清锁/凭据或漏写 stopped_at: tok=%q stoppedAt=%q holder=%+v lockedAt=%+v kern=%+v", tok, stoppedAt, holder, lockedAt, kern)
		}
		requireClearCount(t, env, 1, "SELECT COUNT(*) FROM audit_logs WHERE resource='target' AND action='pool.keep_alive_session_gone' AND actor='ops-manual'")
	})

	t.Run("StopNode并发遭遇ReconcileNode仍保证一次结算并保留72h行", func(t *testing.T) {
		env := stopReceiptFixture(t)
		ctx := t.Context()

		env.svc.operator = &combinedStopReconcileOp{
			check: func(_, _ string) (bool, error) { return true, nil },
			release: func(rCtx context.Context, _ ReleaseRuntimeRequest) (bool, error) {
				recRes, recErr := env.svc.ReconcileNode(rCtx, "target", "reconciler")
				if recErr != nil || !recRes.Removed {
					t.Errorf("并发 ReconcileNode 应成功提交: res=%+v err=%v", recRes, recErr)
				}
				return true, nil
			},
		}

		res, err := env.svc.StopNode(ctx, "target", StopNodeRequest{Reason: "并发核对"}, "admin")
		if err != nil || !res.OK || res.SettledCU != 0 {
			t.Fatalf("后提交的 StopNode 应幂等返回不重复结算: res=%+v err=%v", res, err)
		}
		got := readStopState(t, env, "target", "a")
		if got.nodes != 1 || got.verified != 1 || got.ledger != 1 || got.cost != 5.0 || got.balance != 95.0 || got.remaining != 95.0 || got.burn != 0 || got.onlineModels != 0 {
			t.Fatalf("并发 ReconcileNode 必须完成一次停机结算并保留 72h 行: %+v", got)
		}
	})
}

func TestV29P11LockBypassTrainingTOCTOUAndCASUnlock(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()
	fixedNow := time.Date(2026, 12, 12, 10, 30, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })

	sshNode, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name: "P11独占锁机", GPUType: "RTX-4090", VRAMTotalGB: 24,
		SSHHost: "203.0.113.11", SSHPort: 22, SSHUser: "ops",
		SSHAuthType: "password", SSHCredential: "FAKE-P11-PASS-TEST-ONLY",
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	// 1. UpdateNode 严禁通过公开接口覆写或清空 lock_holder。
	if _, ok, err := env.svc.ClaimNodeLock(ctx, sshNode.ID, "agent-A"); err != nil || !ok {
		t.Fatalf("认领独占锁失败: ok=%v err=%v", ok, err)
	}
	claimedNode, err := env.svc.GetNode(ctx, sshNode.ID)
	if err != nil || claimedNode.LockedAt == nil || *claimedNode.LockedAt != fixedNow.Format("2006-01-02T15:04:05Z") {
		t.Fatalf("ClaimNodeLock 应使用注入时钟 s.nowISO()，实际 locked_at=%v", claimedNode.LockedAt)
	}
	for _, payload := range []map[string]any{
		{"lock_holder": "attacker"},
		{"lock_holder": ""},
	} {
		rec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+sshNode.ID, payload, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("PATCH 传 lock_holder 应返 400，实际 %d %s", rec.Code, rec.Body.String())
		}
	}
	afterPatch, _ := env.svc.GetNode(ctx, sshNode.ID)
	if derefStr(afterPatch.LockHolder) != "agent-A" {
		t.Fatalf("被拒绝的 PATCH 不得改动原锁持有者，实际 %q", derefStr(afterPatch.LockHolder))
	}

	// 2. UnlockNodeByHolder 原子 CAS：错误持有者返冲突、正确持有者成功解锁、重复调用幂等、不存在返 404。
	if ok, err := env.svc.UnlockNodeByHolder(ctx, sshNode.ID, "agent-B"); ok || !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("错误持有者应拒解返 ErrNodeStateConflict，实际 ok=%v err=%v", ok, err)
	}
	if ok, err := env.svc.UnlockNodeByHolder(ctx, sshNode.ID, "agent-A"); !ok || err != nil {
		t.Fatalf("匹配持有者应原子解锁成功，实际 ok=%v err=%v", ok, err)
	}
	if ok, err := env.svc.UnlockNodeByHolder(ctx, sshNode.ID, "agent-A"); ok || err != nil {
		t.Fatalf("已无锁节点重复解锁应幂等返回 false,nil，实际 ok=%v err=%v", ok, err)
	}
	if ok, err := env.svc.UnlockNodeByHolder(ctx, "node-missing-cas", "agent-A"); ok || !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("不存在节点应返 ErrNodeNotFound，实际 ok=%v err=%v", ok, err)
	}

	// 3. ClaimNodeLock 单事务内直接拦截库内活跃 training_jobs 与 training_node_guards（即便未注入 hasActiveTraining 回调）。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO training_jobs (id, name, node_id, status, finished_at, created_at, updated_at)
		VALUES ('job-p11', '活跃训练', ?, 'training', '', ?, ?)`,
		sshNode.ID, fixedNow.Format(time.RFC3339), fixedNow.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := env.svc.ClaimNodeLock(ctx, sshNode.ID, "agent-C"); err != nil || ok {
		t.Fatalf("库内存在活跃训练任务时 ClaimNodeLock 必须在事务内拒绝认领，实际 ok=%v err=%v", ok, err)
	}
	if err := env.svc.DeleteNode(ctx, sshNode.ID, "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("库内存在活跃训练任务时非强制 DeleteNode 必须在事务内拦截，实际 err=%v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET status='done', finished_at=? WHERE id='job-p11'`, fixedNow.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	// 存在 478d0e7 training_node_guards 进行中节点保护时，ClaimNodeLock 不得趁机加锁。
	_, unguard, err := env.store.GuardTrainingReservation(ctx, sshNode.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := env.svc.ClaimNodeLock(ctx, sshNode.ID, "agent-C"); err != nil || ok {
		unguard()
		t.Fatalf("存在 training_node_guards 保护时 ClaimNodeLock 不得加锁，实际 ok=%v err=%v", ok, err)
	}
	unguard()

	if _, ok, err := env.svc.ClaimNodeLock(ctx, sshNode.ID, "agent-C"); err != nil || !ok {
		t.Fatalf("训练与保护均结束后 ClaimNodeLock 应成功，实际 ok=%v err=%v", ok, err)
	}
	if ok, err := env.svc.UnlockNodeByHolder(ctx, sshNode.ID, "agent-C"); !ok || err != nil {
		t.Fatalf("解锁 agent-C 失败: ok=%v err=%v", ok, err)
	}
	// 注入 hasActiveTraining 回调时，ClaimNodeLock 仍持 GuardTrainingReservation 保护回调窗口，
	// 既不误拦自身保护，也能拦截外部并发保护。
	env.svc.SetHasActiveTraining(func(hCtx context.Context, id string) (bool, error) {
		var cnt int
		if qErr := env.store.Reader().QueryRowContext(hCtx, `SELECT COUNT(1) FROM training_node_guards WHERE node_id = ?`, id).Scan(&cnt); qErr != nil {
			return false, qErr
		}
		if cnt == 0 {
			return false, errors.New("回调窗口缺少 training_node_guards 保护")
		}
		return false, nil
	})
	_, extUnguard, err := env.store.GuardTrainingReservation(ctx, sshNode.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := env.svc.ClaimNodeLock(ctx, sshNode.ID, "agent-D"); err != nil || ok {
		extUnguard()
		t.Fatalf("注入回调且存在外部保护时应拦截认领，实际 ok=%v err=%v", ok, err)
	}
	extUnguard()
	if _, ok, err := env.svc.ClaimNodeLock(ctx, sshNode.ID, "agent-D"); err != nil || !ok {
		t.Fatalf("注入回调且无外部保护时不应误拦自身 guard，实际 ok=%v err=%v", ok, err)
	}
	if ok, err := env.svc.UnlockNodeByHolder(ctx, sshNode.ID, "agent-D"); !ok || err != nil {
		t.Fatalf("解锁 agent-D 失败: ok=%v err=%v", ok, err)
	}

	// 并发回归（#1444 BLOCKER-2）：
	// 1) 确定性窗口：协程 A 暂停在 hasActiveTraining 回调（持有认领保护）期间，协程 B 认领同一空闲节点
	//    绝不得被协程 A 的认领保护误判为外部停删维护而失败，协程 B 必须立即胜出，随后协程 A 恢复后因锁被占正常落败。
	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var firstCall atomic.Bool
	env.svc.SetHasActiveTraining(func(hCtx context.Context, _ string) (bool, error) {
		if firstCall.CompareAndSwap(false, true) {
			close(enteredA)
			select {
			case <-releaseA:
			case <-hCtx.Done():
				return false, hCtx.Err()
			}
		}
		return false, nil
	})
	type claimOutcome struct {
		holder string
		ok     bool
		err    error
	}
	resA := make(chan claimOutcome, 1)
	go func() {
		_, ok, cErr := env.svc.ClaimNodeLock(ctx, sshNode.ID, "paused-agent-A")
		resA <- claimOutcome{holder: "paused-agent-A", ok: ok, err: cErr}
	}()
	<-enteredA
	_, okB, errB := env.svc.ClaimNodeLock(ctx, sshNode.ID, "fast-agent-B")
	close(releaseA)
	outA := <-resA
	if errB != nil || !okB {
		t.Fatalf("协程 A 仅持有认领保护时，并发协程 B 必须立即胜出认领空闲卡，实际 okB=%v errB=%v（A 结果 ok=%v err=%v）", okB, errB, outA.ok, outA.err)
	}
	if outA.err != nil || outA.ok {
		t.Fatalf("协程 B 已持锁后，恢复的协程 A 必须安全落败，实际 okA=%v errA=%v", outA.ok, outA.err)
	}
	if ok, err := env.svc.UnlockNodeByHolder(ctx, sshNode.ID, "fast-agent-B"); !ok || err != nil {
		t.Fatalf("解锁 fast-agent-B 失败: ok=%v err=%v", ok, err)
	}

	// 2) 多协程齐发并发争抢：注入 SetHasActiveTraining 后，6 路并发认领同一空闲节点必须严格恰有 1 胜 5 负。
	const racers = 6
	var arrived atomic.Int32
	allEntered := make(chan struct{})
	env.svc.SetHasActiveTraining(func(hCtx context.Context, id string) (bool, error) {
		if arrived.Add(1) == racers {
			close(allEntered)
		}
		select {
		case <-allEntered:
		case <-hCtx.Done():
			return false, hCtx.Err()
		}
		return false, nil
	})
	results := make(chan claimOutcome, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		h := "concurrent-agent-" + string(rune('A'+i))
		go func(holder string) {
			defer wg.Done()
			_, ok, cErr := env.svc.ClaimNodeLock(ctx, sshNode.ID, holder)
			results <- claimOutcome{holder: holder, ok: ok, err: cErr}
		}(h)
	}
	wg.Wait()
	close(results)
	winners := make([]string, 0, 1)
	for r := range results {
		if r.err != nil {
			t.Fatalf("并发 ClaimNodeLock(%s) 返回意外错误: %v", r.holder, r.err)
		}
		if r.ok {
			winners = append(winners, r.holder)
		}
	}
	if len(winners) != 1 {
		t.Fatalf("注入 SetHasActiveTraining 后 %d 路并发 ClaimNodeLock 争抢同一空闲卡必须恰有 1 胜，实际胜者=%v（双败回归）", racers, winners)
	}
	finalNode, err := env.svc.GetNode(ctx, sshNode.ID)
	if err != nil || derefStr(finalNode.LockHolder) != winners[0] {
		t.Fatalf("最终锁持有者应等于唯一胜者 %q，实际 %q err=%v", winners[0], derefStr(finalNode.LockHolder), err)
	}
}

func TestV29P12SimulationModeIsolationAndScanShortCircuit(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, env.store, "acc-live-iso", "node-live-active", 100, 10, now.Format(time.RFC3339), "holder-live")
	seedClearNode(t, env, "node-live-stopped", "colab", "T4", "stopped", 1)
	sshLive, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name: "实盘SSH", GPUType: "RTX-4090", VRAMTotalGB: 24,
		SSHHost: "203.0.113.12", SSHPort: 22, SSHUser: "ops",
		SSHAuthType: "password", SSHCredential: "FAKE-P12-PASS-TEST-ONLY",
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped' WHERE id=?`, sshLive.ID); err != nil {
		t.Fatal(err)
	}

	var scanCalls atomic.Int32
	env.svc.operator = &flakyOperator{script: func(_ int32) []RemoteAssignment {
		scanCalls.Add(1)
		return []RemoteAssignment{{ColabEndpoint: "real-cloud-ep", GPUType: "A100", CUPerHour: 12}}
	}}

	// 切换至演练模式：ScanAccountsForUntracked 必须立即短路返回空结果，严禁调用远端扫描。
	env.svc.mode = core.ModeSimulation
	scanRes, err := env.svc.ScanAccountsForUntracked(ctx, nil, "admin")
	if err != nil || scanRes.ScannedAccounts != 0 || scanRes.OrphansFound != 0 || scanCalls.Load() != 0 {
		t.Fatalf("演练模式扫描必须短路不外联云端，实际 res=%+v calls=%d err=%v", scanRes, scanCalls.Load(), err)
	}

	// 演练模式下对实盘节点调用全部写接口均必须被隔离拒绝。
	if _, err := env.svc.StopNode(ctx, "node-live-active", StopNodeRequest{Force: true}, "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 StopNode 应返冲突，实际 %v", err)
	}
	if _, err := env.svc.StartNode(ctx, sshLive.ID, "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 StartNode 应返冲突，实际 %v", err)
	}
	newName := "跨模式篡改"
	if _, err := env.svc.UpdateNode(ctx, "node-live-active", UpdateNodeRequest{Name: &newName}, "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 UpdateNode 应返冲突，实际 %v", err)
	}
	if err := env.svc.DeleteNode(ctx, "node-live-stopped", "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 DeleteNode 应返冲突，实际 %v", err)
	}
	if err := env.svc.ForceDeleteNode(ctx, "node-live-active", "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 ForceDeleteNode 应返冲突，实际 %v", err)
	}
	if _, err := env.svc.UnlockNode(ctx, "node-live-active", "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 UnlockNode 应返冲突，实际 %v", err)
	}
	if ok, err := env.svc.UnlockNodeByHolder(ctx, "node-live-active", "holder-live"); ok || !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 UnlockNodeByHolder 应返冲突，实际 ok=%v err=%v", ok, err)
	}
	if _, err := env.svc.ToggleKeepAlive(ctx, "node-live-active", KeepAliveToggleRequest{Enabled: false}, "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 ToggleKeepAlive 应返冲突，实际 %v", err)
	}
	if _, err := env.svc.HeartbeatNode(ctx, "node-live-active", "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 HeartbeatNode 应返冲突，实际 %v", err)
	}
	if _, ok, err := env.svc.ClaimNodeLock(ctx, "node-live-active", "sim-agent"); err != nil || ok {
		t.Fatalf("跨模式 ClaimNodeLock 不得认领实盘节点，实际 ok=%v err=%v", ok, err)
	}
	clearRes, err := env.svc.ClearStoppedNodes(ctx, []string{"node-live-stopped"}, "admin")
	if err != nil || clearRes.Removed != 0 || clearRes.Skipped != 1 {
		t.Fatalf("跨模式 ClearStoppedNodes 不得清除实盘停机卡，实际 res=%+v err=%v", clearRes, err)
	}
	requireClearCount(t, env, 1, "SELECT COUNT(*) FROM pool_nodes WHERE id='node-live-stopped'")
}

func TestV29P14RemoteObservationSameSecondGuardModelsAndLocalInvalidate(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()
	createdAt := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	probeTime := time.Date(2026, 12, 12, 12, 0, 5, 200_000_000, time.UTC) // 含 200ms 纳秒
	now := probeTime
	env.svc.SetNowFunc(func() time.Time { return now })

	const nodeID = "node-colab-p14"
	seedAccountAndColabNode(t, env.store, "acc-p14", nodeID, 100, 12.35, createdAt.Format(time.RFC3339), "")
	if _, err := env.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET vram_used_gb=0, gpu_util_percent=0, vram_used_observed=FALSE, gpu_util_observed=FALSE
		WHERE id=?`, nodeID); err != nil {
		t.Fatal(err)
	}

	env.svc.SetRemoteNodeProbe(ctx, func(_ context.Context, _ RemoteNodeTarget) (RemoteNodeObservation, error) {
		return RemoteNodeObservation{
			Models:    []string{"Qwen/Stale-Model"},
			Telemetry: &TelemetrySnapshot{VRAMTotalGB: 96, VRAMUsedGB: 80, GPUUtilPercent: 70},
		}, nil
	})
	if err := env.svc.RefreshRemoteNodes(ctx, "acc-p14"); err != nil {
		t.Fatal(err)
	}
	c := env.svc.remote.Load()
	for deadline := time.Now().Add(2 * time.Second); ; {
		c.mu.Lock()
		idle := len(c.slots) == 0 && len(c.pending) == 0
		c.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待远端观测超时")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// 同秒内（12:00:05.700Z -> 秒级落库 "2026-12-12T12:00:05Z"）发生节点重置回写 0GB。
	now = time.Date(2026, 12, 12, 12, 0, 5, 700_000_000, time.UTC)
	sameSecISO := now.UTC().Format("2006-01-02T15:04:05Z")
	if _, err := env.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET vram_used_gb=0.0, gpu_util_percent=0.0, vram_used_observed=TRUE, gpu_util_observed=TRUE,
		       last_heartbeat_at=?, updated_at=? WHERE id=?`, sameSecISO, sameSecISO, nodeID); err != nil {
		t.Fatal(err)
	}
	afterSameSec, err := env.svc.GetNode(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if afterSameSec.VRAMUsedGB != 0 || len(afterSameSec.RemoteModels) != 0 || afterSameSec.RemoteObservedAt != nil {
		t.Fatalf("同秒重置不得被旧观测反杀回显旧显存或旧模型: vram=%.1f models=%v observed=%v",
			afterSameSec.VRAMUsedGB, afterSameSec.RemoteModels, afterSameSec.RemoteObservedAt)
	}

	// 验证 InvalidateRemoteNodeLocal 仅清本机观测缓存而不触发外发 onNodeInvalidated 回调。
	var outerInvalidated []string
	env.svc.SetOnNodeInvalidated(func(id string) { outerInvalidated = append(outerInvalidated, id) })
	env.svc.InvalidateRemoteNodeLocal(nodeID)
	c.mu.Lock()
	remaining := len(c.records)
	c.mu.Unlock()
	if remaining != 0 || len(outerInvalidated) != 0 {
		t.Fatalf("InvalidateRemoteNodeLocal 应清空本地缓存且不触发外发回调: remaining=%d outer=%v", remaining, outerInvalidated)
	}
}

func TestV29E05RetainedStoppedCloudNoAccountMissingAndCleanStats(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()
	nowISO := env.svc.nowISO()

	// 写入 3 张关联已删除账号的云卡：已确认停机 72h 留痕卡、未核实停机卡、运行中卡。
	for _, tc := range []struct {
		id, status string
		verified   int
	}{
		{"n-e05-retained", "stopped", 1},
		{"n-e05-unverified", "stopped", 0},
		{"n-e05-running", "running", 0},
	} {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour,
				status, colab_endpoint, mode, verified_stopped, stopped_at,
				last_heartbeat_at, created_at, updated_at
			) VALUES (?, ?, 'colab', 'acc-deleted-e05', 'L4-24GB', 24, 4.82,
				?, ?, 'live', ?, ?, ?, ?, ?)`,
			tc.id, tc.id, tc.status, "ep-"+tc.id, tc.verified, nowISO, nowISO, nowISO, nowISO); err != nil {
			t.Fatal(err)
		}
	}

	items, stats, err := env.svc.ListNodes(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]NodeOut{}
	for _, it := range items {
		byID[it.ID] = it
	}
	if byID["n-e05-retained"].AccountMissing {
		t.Fatal("72 小时已确认停机留痕卡在删号后不得误标 AccountMissing=true")
	}
	if !byID["n-e05-unverified"].AccountMissing || !byID["n-e05-running"].AccountMissing {
		t.Fatalf("未核实停机卡与运行中无主卡仍必须标记 AccountMissing=true: unverified=%v running=%v",
			byID["n-e05-unverified"].AccountMissing, byID["n-e05-running"].AccountMissing)
	}
	if stats.TotalNodes != 2 || stats.RetainedStoppedNodes != 1 || stats.RunningNodes != 1 {
		t.Fatalf("72 小时留痕卡不得污染 TotalNodes，期望 TotalNodes=2 RetainedStoppedNodes=1 RunningNodes=1，实际 %+v", stats)
	}
}

func TestV29PoolP2CleanupSSHGuardsHeartbeatAndReleasedPeerCache(t *testing.T) {
	t.Run("POOL-09超窗自动清理涵盖CPU_TPU与未知新型号停机卡", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := t.Context()
		oldStop := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		env.svc.SetNowFunc(func() time.Time { return oldStop.Add(73 * time.Hour) })
		for _, tc := range []struct{ id, gpu string }{
			{"p09-cpu", "CPU"},
			{"p09-tpu", "V6E1"},
			{"p09-b200", "B200-192GB"},
		} {
			seedClearNode(t, env, tc.id, "colab", tc.gpu, "stopped", 1)
			if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET stopped_at=?, updated_at=? WHERE id=?`,
				oldStop.Format(time.RFC3339), oldStop.Format(time.RFC3339), tc.id); err != nil {
				t.Fatal(err)
			}
		}
		if removed := env.svc.PurgeStoppedCloudNodes(ctx, "keepalive-worker"); removed != 3 {
			t.Fatalf("超 72h 自动清理应清除全部 3 张 CPU/TPU/新型号卡，实际 %d", removed)
		}
	})

	t.Run("POOL-10停机清零温度与退避", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		env.svc.SetNowFunc(func() time.Time { return t0.Add(time.Hour) })
		seedAccountAndColabNode(t, env.store, "acc-p10-f", "node-p10-f", 100, 5, t0.Format(time.RFC3339), "")
		if _, err := env.store.SQL.ExecContext(ctx, `
			UPDATE pool_nodes SET gpu_temperature_c=77.5, heartbeat_failed_at=?, last_keep_alive_error='旧超时'
			WHERE id='node-p10-f'`, t0.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.svc.StopNode(ctx, "node-p10-f", StopNodeRequest{}, "admin"); err != nil {
			t.Fatal(err)
		}
		got, err := env.svc.GetNode(ctx, "node-p10-f")
		if err != nil {
			t.Fatal(err)
		}
		var hbFail sql.NullString
		_ = env.store.Reader().QueryRowContext(ctx, `SELECT heartbeat_failed_at FROM pool_nodes WHERE id='node-p10-f'`).Scan(&hbFail)
		if got.GPUTemperatureC != nil || got.LastKeepAliveError != nil || (hbFail.Valid && hbFail.String != "") {
			t.Fatalf("StopNode 后必须清零温度、旧告警与退避时间: temp=%v err=%v hbFail=%+v", got.GPUTemperatureC, got.LastKeepAliveError, hbFail)
		}
	})

	t.Run("POOL-11非SSH无变更不推updated_at与StartNode并发变更核验RowsAffected", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		now := t0
		env.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, env.store, "acc-p11-u", "node-colab-u", 100, 5, t0.Format(time.RFC3339), "")
		now = t0.Add(2 * time.Hour)

		// 非 SSH 节点传 status / ssh_host 拒绝 400 且不推进 updated_at。
		badStatus := "stopped"
		if _, err := env.svc.UpdateNode(ctx, "node-colab-u", UpdateNodeRequest{Status: &badStatus}, "admin"); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("非 SSH 节点传 status 应返 ErrInvalidInput，实际 %v", err)
		}
		// 非 SSH 节点无实际变更（空请求或同名备注）不推进 updated_at。
		sameName := "云卡-node-colab-u"
		resNoOp, err := env.svc.UpdateNode(ctx, "node-colab-u", UpdateNodeRequest{Name: &sameName}, "admin")
		if err != nil || resNoOp.UpdatedAt != t0.Format(time.RFC3339) {
			t.Fatalf("无实际变更的 UpdateNode 不得推进 updated_at，期望 %s 实际 %s err=%v", t0.Format(time.RFC3339), resNoOp.UpdatedAt, err)
		}

		// 已停机 SSH 节点禁止写入在线遥测。
		sshNode, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
			Name: "P11启动竞态机", GPUType: "RTX-4090", VRAMTotalGB: 24,
			SSHHost: "203.0.113.21", SSHPort: 22, SSHUser: "ops",
			SSHAuthType: "password", SSHCredential: "FAKE-P11-START-TEST-ONLY",
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.svc.StopNode(ctx, sshNode.ID, StopNodeRequest{}, "admin"); err != nil {
			t.Fatal(err)
		}
		used := 12.0
		if _, err := env.svc.UpdateNode(ctx, sshNode.ID, UpdateNodeRequest{VRAMUsedGB: &used}, "admin"); !errors.Is(err, ErrNodeStateConflict) {
			t.Fatalf("已停机节点写在线遥测应返 ErrNodeStateConflict，实际 %v", err)
		}

		// StartNode 探活期间节点被修改主机地址或被删除：必须校验 RowsAffected 并拒绝幽灵启用审计。
		env.svc.SetSSHReachabilityProbe(func(pCtx context.Context, _ colab.SSHDirectOptions) error {
			_, _ = env.store.SQL.ExecContext(pCtx, `UPDATE pool_nodes SET ssh_host='198.51.100.99' WHERE id=?`, sshNode.ID)
			return nil
		})
		if _, err := env.svc.StartNode(ctx, sshNode.ID, "admin"); !errors.Is(err, ErrNodeStateConflict) {
			t.Fatalf("StartNode 探活期间主机被并发篡改应返 ErrNodeStateConflict，实际 %v", err)
		}
		requireClearCount(t, env, 0, "SELECT COUNT(*) FROM audit_logs WHERE resource='"+sshNode.ID+"' AND action='pool.ssh_node_started'")

		env.svc.SetSSHReachabilityProbe(func(pCtx context.Context, _ colab.SSHDirectOptions) error {
			_, _ = env.store.SQL.ExecContext(pCtx, `DELETE FROM pool_nodes WHERE id=?`, sshNode.ID)
			return nil
		})
		if _, err := env.svc.StartNode(ctx, sshNode.ID, "admin"); !errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("StartNode 探活期间节点被并发删除应返 ErrNodeNotFound，实际 %v", err)
		}
		requireClearCount(t, env, 0, "SELECT COUNT(*) FROM audit_logs WHERE resource='"+sshNode.ID+"' AND action='pool.ssh_node_started'")
	})

	t.Run("POOL-12并发删卡HeartbeatNode不以200泄露sql_no_rows且RemoveReleasedPeerInTx失效观测缓存", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		env.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, env.store, "acc-p12-hb", "node-hb-race", 100, 5, now.Add(-time.Minute).Format(time.RFC3339), "")
		// 在 PingKeepAlive 执行期间并发删除节点，HTTP 接口必须返回 404，严禁以 200 泄露 "sql: no rows"。
		var once sync.Once
		env.svc.operator = &orderedPing{
			fakePoolOperator: &fakePoolOperator{keepAliveResult: KeepAliveResult{Alive: false, ErrorMessage: "临时抖动"}},
			started:          make(chan struct{}),
			finish:           make(chan struct{}),
		}
		pingOp := env.svc.operator.(*orderedPing)
		var rec *http.Response
		var bodyStr string
		done := make(chan struct{})
		go func() {
			defer close(done)
			rr := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-hb-race/heartbeat", nil, true)
			rec = rr.Result()
			bodyStr = rr.Body.String()
		}()
		<-pingOp.started
		once.Do(func() {
			_, _ = env.store.SQL.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id='node-hb-race'`)
			close(pingOp.finish)
		})
		<-done
		if rec.StatusCode == http.StatusOK || strings.Contains(strings.ToLower(bodyStr), "sql: no rows") {
			t.Fatalf("并发删除节点时 HeartbeatNode 绝不能以 200 泄露 sql: no rows，实际 status=%d body=%s", rec.StatusCode, bodyStr)
		}
		if rec.StatusCode != http.StatusNotFound {
			t.Fatalf("并发删除节点时 HeartbeatNode 应返 404，实际 %d body=%s", rec.StatusCode, bodyStr)
		}

		// 验证 RemoveReleasedPeerInTx 删副卡后自动失效活跃远端观测缓存，并可通过 RemoveReleasedPeerInTxWithIDs 获取被删 ID。
		peerID := "node-colab-peer-p12"
		seedAccountAndColabNode(t, env.store, "acc-p12-peer", peerID, 100, 5, now.Format(time.RFC3339), "")
		env.svc.SetRemoteNodeProbe(ctx, func(_ context.Context, _ RemoteNodeTarget) (RemoteNodeObservation, error) {
			return RemoteNodeObservation{Models: []string{"Peer/Cached"}}, nil
		})
		cache := env.svc.remote.Load()
		cache.mu.Lock()
		cache.records[remoteNodeKey{RemoteNodeTarget: RemoteNodeTarget{NodeID: peerID}}] = &remoteRecord{
			observed: now,
			data:     RemoteNodeObservation{Models: []string{"Peer/Cached"}},
		}
		cache.mu.Unlock()

		tx, err := env.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		removedIDs, err := RemoveReleasedPeerInTxWithIDs(ctx, tx, "acc-p12-peer", "m-s-"+peerID, "sess-"+peerID, now.Add(-time.Minute))
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("RemoveReleasedPeerInTxWithIDs 失败: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if len(removedIDs) != 1 || removedIDs[0] != peerID {
			t.Fatalf("期望返回被删副卡编号 [%s]，实际 %v", peerID, removedIDs)
		}
		cache.mu.Lock()
		left := len(cache.records)
		cache.mu.Unlock()
		if left != 0 {
			t.Fatalf("RemoveReleasedPeerInTx 删副卡后必须失效远端观测缓存，实际残留 %d 条", left)
		}

		// 额外核对：JSON 编码的 heartbeatSaveFailure(sql.ErrNoRows) 绝不含英文 sql: no rows。
		hbFail := heartbeatSaveFailure("node-x", 0, sql.ErrNoRows)
		rawJSON, _ := json.Marshal(hbFail)
		if strings.Contains(strings.ToLower(string(rawJSON)), "sql: no rows") {
			t.Fatalf("heartbeatSaveFailure 不得泄露原始英文 sql: no rows: %s", string(rawJSON))
		}
	})
}
