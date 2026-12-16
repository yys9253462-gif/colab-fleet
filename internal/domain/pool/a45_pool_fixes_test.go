// 本文件对统一修复波次 2A 中显卡池全部 8 项缺陷（3 项高优与 5 项次高优）提供端到端行为回归测试。
package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestA45P1UnlocatedWinnerNotSwallowedByStoppedRetainedCard 验证未定位胜卡告警仅按在用活跃云卡过滤，
// 绝不被 72 小时停机留痕卡、未核实停机卡或自有安全外壳节点静默吞掉。
func TestA45P1UnlocatedWinnerNotSwallowedByStoppedRetainedCard(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	// 1. 预置 72 小时已确认停机留痕云卡与未核实停机云卡。
	seedAccountAndColabNode(t, e.store, "acc-retained", "node-stopped-verified", 100, 4.82, now.Add(-2*time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes
		SET status='stopped', verified_stopped=1, stopped_at=?, colab_endpoint='m-s-reused-ep'
		WHERE id='node-stopped-verified'`, now.Add(-1*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	seedAccountAndColabNode(t, e.store, "acc-unverified", "node-stopped-unverified", 100, 4.82, now.Add(-2*time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes
		SET status='stopped', verified_stopped=0, colab_endpoint='m-s-unverified-ep'
		WHERE id='node-stopped-unverified'`); err != nil {
		t.Fatal(err)
	}
	// 预置一个同账号同端点的非云端（ssh）运行节点，确保非云卡不会误过滤告警。
	if _, err := e.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, status, colab_endpoint, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-ssh-same-ep', '自有主机', 'ssh', 'acc-ssh-ep', 'RTX-4090', 24, 'running', 'm-s-ssh-ep', 'live', ?, ?, ?)`,
		now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	writeNotice := func(id, accID, ep string) {
		raw, _ := json.Marshal(map[string]string{"account_id": accID, "endpoint": ep, "mode": "live"})
		if _, err := e.store.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs(id, action, resource, status, metadata_json, created_at)
			VALUES(?, 'racer.winner_unlocated', ?, 'warning', ?, ?)`,
			id, "task-"+id, string(raw), now.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	writeNotice("notice-retained", "acc-retained", "m-s-reused-ep")
	writeNotice("notice-unverified", "acc-unverified", "m-s-unverified-ep")
	writeNotice("notice-ssh", "acc-ssh-ep", "m-s-ssh-ep")

	fetchAlerts := func() []UnlocatedWinner {
		rec := e.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("查询显卡池列表失败：状态码=%d 响应=%s", rec.Code, rec.Body.String())
		}
		var body struct {
			UnlocatedWinners []UnlocatedWinner `json:"unlocated_winners"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("解析列表响应失败：%v", err)
		}
		return body.UnlocatedWinners
	}

	// 2. 停机留痕卡、未核实停机卡与自有主机节点均不得吞掉未定位胜卡告警。
	alerts := fetchAlerts()
	if len(alerts) != 3 {
		t.Fatalf("停机留痕卡或非云卡吞掉了未定位胜卡告警：期望 3 条，实得 %d 条（%+v）", len(alerts), alerts)
	}

	// 3. 真正存在活跃在用云卡（端点带首尾空白）时，才应过滤对应告警。
	if _, err := e.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, status, colab_endpoint, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-active-reused', '新活跃云卡', 'colab', 'acc-retained', 'L4-24GB', 24, 'running', '  m-s-reused-ep  ', 'live', ?, ?, ?)`,
		now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	alerts = fetchAlerts()
	if len(alerts) != 2 {
		t.Fatalf("已有在用活跃云卡时应过滤对应端点告警：期望剩余 2 条，实得 %d 条（%+v）", len(alerts), alerts)
	}
	for _, a := range alerts {
		if a.Endpoint == "m-s-reused-ep" {
			t.Fatalf("已有活跃云卡的端点告警未被过滤：%+v", alerts)
		}
	}
}

type a45InventoryOperator struct {
	*fakePoolOperator
	onScanInventory func(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error)
	onConfirmAbsent func(ctx context.Context, accountID, endpoint string) (bool, error)
}

func (o *a45InventoryOperator) ScanRemoteInventory(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error) {
	if o.onScanInventory != nil {
		return o.onScanInventory(ctx, accountID)
	}
	remotes, err := o.fakePoolOperator.ScanRemoteAssignments(ctx, accountID)
	return remotes, nil, err
}

func (o *a45InventoryOperator) ConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error) {
	if o.onConfirmAbsent != nil {
		return o.onConfirmAbsent(ctx, accountID, endpoint)
	}
	return false, nil
}

// TestA45P1ScanAccountsRefreshesAccountAndRechecksEmailInTx 验证游离卡扫描逐账号实时重读最新邮箱、
// 同步修订号与当前时间，并在入库事务内复核账号活跃且邮箱未换绑。
func TestA45P1ScanAccountsRefreshesAccountAndRechecksEmailInTx(t *testing.T) {
	t.Run("前序扫描耗时期间后序账号换绑邮箱并推进修订号与时钟", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
		curNow := t0
		e.svc.SetNowFunc(func() time.Time { return curNow })

		// 按创建时间排序：先扫描 acc-1，再扫描 acc-2。
		if _, err := e.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, sync_applied_revision, created_at, updated_at)
			VALUES
				('acc-1', '先扫账号', 'first@example.test', 'pro', 'compute', 'active', 1, '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
				('acc-2', '后扫账号', 'old-owner@example.test', 'pro', 'compute', 'active', 1, '2026-12-02T00:00:00Z', '2026-12-02T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if accountID == "acc-1" {
					// 模拟扫描 acc-1 耗时 10 分钟期间：acc-2 换绑了邮箱、完成了后台同步（修订号升至 5）、且时钟已推进。
					curNow = t0.Add(10 * time.Minute)
					if _, err := e.store.SQL.ExecContext(ctx, `
						UPDATE accounts SET email='new-owner@example.test', sync_applied_revision=5 WHERE id='acc-2'`); err != nil {
						t.Fatal(err)
					}
					return nil, nil, nil
				}
				// 轮到 acc-2 时，远端返回新邮箱下的无开卡时间游离卡，且官方计数报告存在 1 个未定位实例。
				return []RemoteAssignment{
						{ColabEndpoint: "m-s-acc2-fresh", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
					}, &colab.CCUInfo{
						AssignmentsCount:      2,
						ConsumptionRateHourly: 9.64,
					}, nil
			},
		}

		res, err := e.svc.ScanOrphans(ctx, "admin")
		if err != nil {
			t.Fatalf("游离卡扫描执行失败：%v", err)
		}
		if res.OrphansFound != 1 {
			t.Fatalf("后序账号推进修订号后不应被旧修订号吞掉新卡：实得 OrphansFound=%d 错误=%v", res.OrphansFound, res.Errors)
		}

		var ownerHash, createdAt string
		if err := e.store.SQL.QueryRowContext(ctx, `
			SELECT account_owner_hash, created_at FROM pool_nodes WHERE account_id='acc-2' AND colab_endpoint='m-s-acc2-fresh'`).
			Scan(&ownerHash, &createdAt); err != nil {
			t.Fatalf("未查到后序账号纳管的新卡：%v", err)
		}
		wantHash := core.HashToken("new-owner@example.test")
		if ownerHash != wantHash {
			t.Fatalf("新邮箱实例被错绑旧邮箱哈希：期望 %s，实得 %s", wantHash, ownerHash)
		}
		wantCreated := t0.Add(10 * time.Minute).Format("2006-01-02T15:04:05Z")
		if createdAt != wantCreated {
			t.Fatalf("后序账号无开卡时间新纳管使用了循环起点过期时间：期望 %s，实得 %s", wantCreated, createdAt)
		}

		var obsRaw string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id='acc-2'`).Scan(&obsRaw); err != nil {
			t.Fatal(err)
		}
		obs := ReadInventoryObservation(obsRaw)
		if obs.Unlocated != 1 || obs.Count != 2 {
			t.Fatalf("后序账号推进修订号后独立清单复核结果被旧修订号静默丢弃：实得 %+v", obs)
		}
	})

	t.Run("远端扫描返回后至入库写事务前换绑邮箱必须放弃按旧快照写库", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		// 预置一个老卡（已过 5 分钟宽限期）以在远端清单返回后触发 markVanishedCloudNodes -> ConfirmRuntimeAbsent，
		// 借该精确时机在入库写事务执行前修改账号邮箱，检验写事务内的原子邮箱复核。
		seedAccountAndColabNode(t, e.store, "acc-tx-rebind", "node-old-vanish", 100, 4.82, now.Add(-30*time.Minute).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='before@example.test' WHERE id='acc-tx-rebind'`); err != nil {
			t.Fatal(err)
		}

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{
					{ColabEndpoint: "m-s-stale-ep", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
				}, nil, nil
			},
			onConfirmAbsent: func(ctx context.Context, accountID, _ string) (bool, error) {
				if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='after@example.test' WHERE id=?`, accountID); err != nil {
					t.Fatal(err)
				}
				return false, nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-tx-rebind"}, "admin")
		if err != nil {
			t.Fatalf("扫描失败：%v", err)
		}
		if res.OrphansFound != 0 {
			t.Fatalf("入库事务前已换绑邮箱，旧快照实例不得入库：OrphansFound=%d", res.OrphansFound)
		}
		var count int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='m-s-stale-ep'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("入库写事务未拦截换绑后的旧快照写入：实得记录数=%d", count)
		}
	})

	t.Run("远端扫描执行期间本账号换绑邮箱或前序耗时期间后序账号被停用均安全跳过", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		if _, err := e.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, sync_applied_revision, created_at, updated_at)
			VALUES
				('acc-live-1', '先扫账号', 'one@example.test', 'pro', 'compute', 'active', 1, '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
				('acc-live-2', '将被停用号', 'two@example.test', 'pro', 'compute', 'active', 1, '2026-12-02T00:00:00Z', '2026-12-02T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}

		acc2Called := false
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if accountID == "acc-live-1" {
					// 扫描期间把自身换绑邮箱，并把后序账号停用。
					if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='one-new@example.test' WHERE id='acc-live-1'`); err != nil {
						t.Fatal(err)
					}
					if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET status='disabled' WHERE id='acc-live-2'`); err != nil {
						t.Fatal(err)
					}
					return []RemoteAssignment{
						{ColabEndpoint: "m-s-old-one-ep", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
					}, &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 9.64}, nil
				}
				acc2Called = true
				return nil, nil, nil
			},
		}

		res, err := e.svc.ScanOrphans(ctx, "admin")
		if err != nil {
			t.Fatalf("扫描失败：%v", err)
		}
		if acc2Called {
			t.Fatal("前序扫描期间已停用的后序账号仍被重复扫描")
		}
		if res.OrphansFound != 0 {
			t.Fatalf("扫描期间已换绑邮箱的旧快照实例不得入库：OrphansFound=%d", res.OrphansFound)
		}
		var obsRaw string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id='acc-live-1'`).Scan(&obsRaw); err != nil {
			t.Fatal(err)
		}
		if obsRaw != "" {
			t.Fatalf("扫描期间换绑邮箱后不得写入旧邮箱清单观测：%s", obsRaw)
		}
	})
}

// TestA45P1SSHLifecycleAdvancesHeartbeatRevisionAgainstStaleReceipts 验证自有安全外壳节点在停用、
// 重启用与改配断隧道时均推进心跳修订号，旧在途心跳的回收、失败与迟到采样全部被拦截。
func TestA45P1SSHLifecycleAdvancesHeartbeatRevisionAgainstStaleReceipts(t *testing.T) {
	createSSH := func(t *testing.T, e *poolTestEnv) NodeOut {
		t.Helper()
		e.svc.SetSSHReachabilityProbe(func(_ context.Context, _ colab.SSHDirectOptions) error { return nil })
		node, err := e.svc.CreateSSHNode(t.Context(), CreateSSHNodeRequest{
			Name:          "自有4090测试机",
			GPUType:       "RTX-4090",
			VRAMTotalGB:   24,
			SSHHost:       "192.168.10.20",
			SSHPort:       22,
			SSHUser:       "gpuops",
			SSHAuthType:   "password",
			SSHCredential: "FAKE-SSH-PASS-A45-V1",
		}, "admin")
		if err != nil {
			t.Fatalf("创建自有主机失败：%v", err)
		}
		return node
	}

	startGatedSSHHeartbeat := func(t *testing.T, e *poolTestEnv, nodeID string, at time.Time, result KeepAliveResult) func() pingReceipt {
		t.Helper()
		ctx := t.Context()
		op := &orderedPing{&fakePoolOperator{keepAliveResult: result}, make(chan struct{}), make(chan struct{})}
		svc := NewService(e.store, e.vault, nil, nil, core.ModeLive, op)
		svc.SetNowFunc(func() time.Time { return at })
		done := make(chan pingReceipt, 1)
		go func() {
			hb, err := svc.HeartbeatNode(ctx, nodeID, "test")
			done <- pingReceipt{hb, err}
		}()
		select {
		case <-op.started:
		case r := <-done:
			t.Fatalf("预期中的在途心跳未启动：%v %s", r.err, r.hb.Message)
		case <-time.After(5 * time.Second):
			t.Fatal("等待在途心跳启动超时")
		}
		return func() pingReceipt {
			close(op.finish)
			select {
			case r := <-done:
				if r.err != nil {
					t.Fatal(r.err)
				}
				return r
			case <-time.After(5 * time.Second):
				t.Fatal("等待在途心跳结束超时")
				return pingReceipt{}
			}
		}
	}

	t.Run("停机并重启用后旧在途回收回执不得反杀重启节点与部署", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return at })
		node := createSSH(t, e)

		// 1. 先发起旧心跳并卡在远端探测中。
		finishStaleGone := startGatedSSHHeartbeat(t, e, node.ID, at, KeepAliveResult{SessionGone: true})
		// 2. 执行停机并重新启用，且在重启后的节点上挂载新推理部署。
		if _, err := e.svc.StopNode(ctx, node.ID, StopNodeRequest{Reason: "维护停机"}, "admin"); err != nil {
			t.Fatalf("停机失败：%v", err)
		}
		if _, err := e.svc.StartNode(ctx, node.ID, "admin"); err != nil {
			t.Fatalf("重新启用失败：%v", err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `
			INSERT INTO recipe_deployments(id, recipe_id, recipe_name, node_id, status, mode, created_at)
			VALUES('dep-after-restart', 'r1', '重启后部署', ?, 'running', 'live', ?)`, node.ID, at.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		// 3. 放行停机前旧在途心跳返回 SessionGone，绝不能把刚重启的节点反杀为 stopped。
		r := finishStaleGone()
		if r.hb.SessionGone {
			t.Fatalf("停机前的旧在途回收回执击穿守卫反杀了重启后的节点：%+v", r.hb)
		}
		got, err := e.svc.GetNode(ctx, node.ID)
		if err != nil || got.Status != "running" {
			t.Fatalf("重启后的节点被旧心跳反杀：status=%q err=%v", got.Status, err)
		}
		var depStatus string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id='dep-after-restart'`).Scan(&depStatus); err != nil || depStatus != "running" {
			t.Fatalf("重启后新部署被旧心跳误级联下线：status=%q err=%v", depStatus, err)
		}
	})

	t.Run("停机并重启用后旧在途失败回执不得写入报错或触发退避", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return at })
		node := createSSH(t, e)

		finishStaleFail := startGatedSSHHeartbeat(t, e, node.ID, at, KeepAliveResult{Alive: false, ErrorMessage: "停机前旧隧道断开报错"})
		if _, err := e.svc.StopNode(ctx, node.ID, StopNodeRequest{Reason: "维护停机"}, "admin"); err != nil {
			t.Fatalf("停机失败：%v", err)
		}
		if _, err := e.svc.StartNode(ctx, node.ID, "admin"); err != nil {
			t.Fatalf("重新启用失败：%v", err)
		}
		finishStaleFail()

		got, err := e.svc.GetNode(ctx, node.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.LastKeepAliveError != nil {
			t.Fatalf("旧在途失败回执污染了重启后节点的报错：%q", *got.LastKeepAliveError)
		}
		var failedAt string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(heartbeat_failed_at, '') FROM pool_nodes WHERE id=?`, node.ID).Scan(&failedAt); err != nil {
			t.Fatal(err)
		}
		if failedAt != "" {
			t.Fatalf("旧在途失败回执污染了重启后节点的退避时间：%q", failedAt)
		}
	})

	t.Run("改配断隧道后旧在途迟到成功与失败回执均被拦截且新心跳生效", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return at })
		node := createSSH(t, e)

		finishStaleSuccess := startGatedSSHHeartbeat(t, e, node.ID, at, KeepAliveResult{
			Alive: true,
			Telemetry: &TelemetrySnapshot{
				VRAMTotalGB: 24, VRAMUsedGB: 18, GPUUtilPercent: 75,
				DiskTotalGB: 200, DiskUsedGB: 180,
			},
		})
		finishStaleFail := startGatedSSHHeartbeat(t, e, node.ID, at, KeepAliveResult{
			Alive: false, ErrorMessage: "换机前旧连接断开",
		})

		newHost := "192.168.10.99"
		if _, err := e.svc.UpdateNode(ctx, node.ID, UpdateNodeRequest{SSHHost: &newHost}, "admin"); err != nil {
			t.Fatalf("修改主机地址失败：%v", err)
		}

		finishStaleFail()
		finishStaleSuccess()

		got, err := e.svc.GetNode(ctx, node.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.LastKeepAliveError != nil {
			t.Fatalf("换机前旧失败回执覆盖了改配后的节点：%q", *got.LastKeepAliveError)
		}
		if got.DiskUsedGB != 0 || got.VRAMUsedGB != 0 {
			t.Fatalf("换机前旧迟到成功回执把旧主机遥测写入了新主机：disk=%.2f vram=%.2f", got.DiskUsedGB, got.VRAMUsedGB)
		}

		// 改配后发起的新心跳必须正常采纳。
		e.op.keepAliveResult = KeepAliveResult{
			Alive: true,
			Telemetry: &TelemetrySnapshot{
				VRAMTotalGB: 24, VRAMUsedGB: 6, GPUUtilPercent: 25,
				DiskTotalGB: 200, DiskUsedGB: 50,
			},
		}
		hb, err := e.svc.HeartbeatNode(ctx, node.ID, "admin")
		if err != nil || !hb.OK || hb.DiskUsedGB != 50 || hb.VRAMUsedGB != 6 {
			t.Fatalf("改配后的新心跳未能正常生效：hb=%+v err=%v", hb, err)
		}
	})
}

// TestA45P2ScanBindsOwnerOnReviveAndExistingActive 验证游离卡扫描在停机复活与既有活跃卡核验分支
// 均于同事务内补齐缺失的账号归属哈希。
func TestA45P2ScanBindsOwnerOnReviveAndExistingActive(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, e.store, "acc-owner", "node-revive-nohash", 100, 4.82, now.Add(-1*time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='owner@example.test' WHERE id='acc-owner'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes
		SET status='stopped', verified_stopped=0, colab_endpoint='m-s-revive-ep', account_owner_hash=''
		WHERE id='node-revive-nohash'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status, colab_endpoint, account_owner_hash, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-active-nohash', '既有活跃老卡', 'colab', 'acc-owner', 'L4-24GB', 24, 4.82, 'running', 'm-s-active-ep', '', 'live', ?, ?, ?)`,
		now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	e.op.orphans["acc-owner"] = []RemoteAssignment{
		{ColabEndpoint: "m-s-revive-ep", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
		{ColabEndpoint: "m-s-active-ep", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
	}

	if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-owner"}, "admin"); err != nil {
		t.Fatalf("游离卡扫描失败：%v", err)
	}

	wantHash := core.HashToken("owner@example.test")
	for _, nodeID := range []string{"node-revive-nohash", "node-active-nohash"} {
		var gotHash string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT account_owner_hash FROM pool_nodes WHERE id=?`, nodeID).Scan(&gotHash); err != nil {
			t.Fatal(err)
		}
		if gotHash != wantHash {
			t.Fatalf("节点 %s 漏补账号归属哈希：期望 %s，实得 %q", nodeID, wantHash, gotHash)
		}
	}
}

// TestA45P2KeepAliveTogglePreservesIntervalAndScanUsesDefaultWithoutFakingTimestamp 验证：
// 1）ToggleKeepAlive 未传周期时不覆盖并发修改后的库内合法周期；
// 2）游离卡扫描新纳管读取全局默认保活周期，且复活与游离升级均不伪刷最近保活时间。
func TestA45P2KeepAliveTogglePreservesIntervalAndScanUsesDefaultWithoutFakingTimestamp(t *testing.T) {
	t.Run("并发切开关未传周期时保留库内最新合法周期", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
		seedAccountAndColabNode(t, e.store, "acc-ka", "node-ka", 100, 4.82, now.Add(-1*time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET keep_alive_enabled=0, keep_alive_interval_seconds=300 WHERE id='node-ka'`); err != nil {
			t.Fatal(err)
		}

		// 使用独立服务在 ToggleKeepAlive 读到旧值 300 之后、写事务之前，先将周期并发修改为 600。
		toggle := NewService(e.store, e.vault, e.memBus, e.memBus, e.svc.mode, e.op)
		var once sync.Once
		toggle.SetNowFunc(func() time.Time {
			once.Do(func() {
				interval600 := 600
				if _, err := e.svc.ToggleKeepAlive(ctx, "node-ka", KeepAliveToggleRequest{Enabled: true, IntervalSeconds: &interval600}, "admin"); err != nil {
					t.Fatalf("并发改周期失败：%v", err)
				}
			})
			return now
		})

		res, err := toggle.ToggleKeepAlive(ctx, "node-ka", KeepAliveToggleRequest{Enabled: true}, "admin")
		if err != nil {
			t.Fatalf("仅切开关请求失败：%v", err)
		}
		if res.Node.KeepAliveIntervalSeconds != 600 {
			t.Fatalf("未传周期的并发开关请求把新周期 600 覆写回了 %d", res.Node.KeepAliveIntervalSeconds)
		}
		if res.Message == "" || !strings.Contains(res.Message, "600") {
			t.Fatalf("响应消息未采用数据库回读的实际周期 600：%q", res.Message)
		}
	})

	t.Run("游离卡扫描使用全局默认周期且复活和升级不伪刷保活时间", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
		scanAt := t0.Add(30 * time.Minute)
		e.svc.SetNowFunc(func() time.Time { return scanAt })

		if _, err := e.store.SQL.ExecContext(ctx, `
			INSERT OR REPLACE INTO system_settings (key, value_json, updated_at)
			VALUES ('keep_alive_default_interval_seconds', '240', ?)`, scanAt.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		seedAccountAndColabNode(t, e.store, "acc-ka-scan", "node-revive-ka", 100, 4.82, t0.Format(time.RFC3339), "")
		oldKA := t0.Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `
			UPDATE pool_nodes
			SET status='stopped', verified_stopped=0, keep_alive_enabled=0, keep_alive_interval_seconds=120,
			    last_keep_alive_at=?, colab_endpoint='m-s-revive-ka'
			WHERE id='node-revive-ka'`, oldKA); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status, colab_endpoint, keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-orphan-ka', '游离实例 L4', 'colab', 'acc-ka-scan', 'L4-24GB', 24, 4.82, 'orphan', 'm-s-orphan-ka', 0, 120, ?, 'live', ?, ?, ?)`,
			oldKA, oldKA, oldKA, oldKA); err != nil {
			t.Fatal(err)
		}

		e.op.orphans["acc-ka-scan"] = []RemoteAssignment{
			{ColabEndpoint: "m-s-revive-ka", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
			{ColabEndpoint: "m-s-orphan-ka", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
			{ColabEndpoint: "m-s-brand-new", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
		}

		if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-ka-scan"}, "admin"); err != nil {
			t.Fatalf("游离卡扫描失败：%v", err)
		}

		// 新纳管卡必须采用系统默认周期 240 秒。
		var newInterval int
		if err := e.store.SQL.QueryRowContext(ctx, `
			SELECT keep_alive_interval_seconds FROM pool_nodes WHERE colab_endpoint='m-s-brand-new'`).Scan(&newInterval); err != nil {
			t.Fatal(err)
		}
		if newInterval != 240 {
			t.Fatalf("游离卡扫描新纳管忽略全局默认周期：期望 240，实得 %d", newInterval)
		}

		// 复活卡与游离升级卡的 last_keep_alive_at 均应保留原值 oldKA，不被伪刷为 scanAt。
		for _, id := range []string{"node-revive-ka", "node-orphan-ka"} {
			n, err := e.svc.GetNode(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if n.LastKeepAliveAt == nil || *n.LastKeepAliveAt != oldKA {
				t.Fatalf("节点 %s 被伪刷了最近保活时间：期望保留 %s，实得 %v", id, oldKA, n.LastKeepAliveAt)
			}
		}

		// 立即运行保活巡检：两张到期老卡应立刻触发心跳，而非被推迟一整轮周期。
		e.op.keepAliveCalls = 0
		processed, err := e.svc.RunKeepAliveTick(ctx)
		if err != nil || processed != 2 || e.op.keepAliveCalls != 2 {
			t.Fatalf("复活与升级后的到期节点应立即触发保活：processed=%d calls=%d err=%v", processed, e.op.keepAliveCalls, err)
		}
	})
}

// TestA45P2SSHUpdateCASIncludesCredentialAndStartFailGuard 验证自有安全外壳主机更新的比较并交换
// 包含加密凭据列，且重启用探活失败写回报错带五列连接配置快照校验。
func TestA45P2SSHUpdateCASIncludesCredentialAndStartFailGuard(t *testing.T) {
	t.Run("并发先改密码再改主机地址必须被五列快照校验拦截", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })
		e.svc.SetSSHReachabilityProbe(func(_ context.Context, _ colab.SSHDirectOptions) error { return nil })

		node, err := e.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
			Name:          "并发改配测试机",
			GPUType:       "RTX-4090",
			VRAMTotalGB:   24,
			SSHHost:       "192.168.20.10",
			SSHPort:       22,
			SSHUser:       "gpuops",
			SSHAuthType:   "password",
			SSHCredential: "FAKE-SSH-PASS-OLD-1",
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}

		// 模拟请求 B（仅切换主机地址）在读取旧快照后、写入前，请求 A 已并发更换了旧主机密码。
		updaterB := NewService(e.store, e.vault, e.memBus, e.memBus, e.svc.mode, e.op)
		var once sync.Once
		updaterB.SetNowFunc(func() time.Time {
			once.Do(func() {
				newPass := "FAKE-SSH-PASS-NEW-2"
				if _, err := e.svc.UpdateNode(ctx, node.ID, UpdateNodeRequest{SSHCredential: &newPass}, "admin"); err != nil {
					t.Fatalf("并发请求 A 更换密码失败：%v", err)
				}
			})
			return now
		})

		newHost := "192.168.20.99"
		_, err = updaterB.UpdateNode(ctx, node.ID, UpdateNodeRequest{SSHHost: &newHost}, "admin")
		if !errors.Is(err, ErrNodeStateConflict) {
			t.Fatalf("仅更换密码并发先提交后，旧快照改主机请求应被拦截返回冲突，实际 err=%v", err)
		}
		after, err := e.svc.GetNode(ctx, node.ID)
		if err != nil || after.SSHHost == nil || *after.SSHHost != "192.168.20.10" {
			t.Fatalf("旧快照改主机请求不应错配写入新主机地址：got=%v err=%v", after.SSHHost, err)
		}
	})

	t.Run("重启用探活超时窗口内用户修正配置后旧超时报错不得覆写", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })
		e.svc.SetSSHReachabilityProbe(func(_ context.Context, _ colab.SSHDirectOptions) error {
			return errors.New("初次连通探活不可达")
		})
		node, err := e.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
			Name:          "探活失败守卫机",
			GPUType:       "RTX-4090",
			VRAMTotalGB:   24,
			SSHHost:       "192.168.20.11",
			SSHPort:       22,
			SSHUser:       "gpuops",
			SSHAuthType:   "password",
			SSHCredential: "FAKE-SSH-PASS-BAD",
		}, "admin")
		if err != nil || node.Status != "stopped" {
			t.Fatalf("建档失败：status=%s err=%v", node.Status, err)
		}
		// 清空初检报错，方便观测探活失败是否把旧报错覆写进来。
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET last_keep_alive_error=NULL WHERE id=?`, node.ID); err != nil {
			t.Fatal(err)
		}

		// 探活期间管理员已通过 UpdateNode 修正主机与凭据，随后旧探活超时返回。
		e.svc.SetSSHReachabilityProbe(func(ctx context.Context, _ colab.SSHDirectOptions) error {
			fixedHost := "192.168.20.88"
			fixedCred := "FAKE-SSH-PASS-GOOD"
			if _, upErr := e.svc.UpdateNode(ctx, node.ID, UpdateNodeRequest{
				SSHHost:       &fixedHost,
				SSHCredential: &fixedCred,
			}, "admin"); upErr != nil {
				t.Fatalf("探活期间修正配置失败：%v", upErr)
			}
			return errors.New("dial tcp 192.168.20.11:22: i/o timeout")
		})

		_, startErr := e.svc.StartNode(ctx, node.ID, "admin")
		if !errors.Is(startErr, ErrInvalidInput) {
			t.Fatalf("旧探活失败应向本次调用返回不可连通，实际 err=%v", startErr)
		}
		after, err := e.svc.GetNode(ctx, node.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.LastKeepAliveError != nil {
			t.Fatalf("探活超时期间配置已更新，旧超时报错仍覆写进了新配置节点：%q", *after.LastKeepAliveError)
		}
	})
}

// TestA45P2UpdateStaticVRAMNoopAndNoFakeHeartbeat 验证静态总显存原样回传跳过写库，
// 修改静态总显存不伪推进心跳时间也不推进遥测修订号。
func TestA45P2UpdateStaticVRAMNoopAndNoFakeHeartbeat(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	oldTime := "2026-12-15T08:00:00Z"
	now := time.Date(2026, 12, 15, 8, 30, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	if _, err := e.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, keep_alive_enabled, keep_alive_interval_seconds, gpu_revision, gpu_sample_revision, mode, last_heartbeat_at, created_at, updated_at)
		VALUES
			('node-vram-run', '运行主机', 'ssh', 'RTX-4090', 24, 'running', 1, 180, 3, 3, 'live', ?, ?, ?),
			('node-vram-stop', '停机主机', 'ssh', 'RTX-4090', 24, 'stopped', 0, 180, 3, 3, 'live', ?, ?, ?)`,
		oldTime, oldTime, oldTime, oldTime, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 1. 原样回传总显存 24GB：应判定无变更，连 updated_at 都不推进。
	sameVRAM := 24.0
	gotSame, err := e.svc.UpdateNode(ctx, "node-vram-run", UpdateNodeRequest{VRAMTotalGB: &sameVRAM}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if gotSame.UpdatedAt != oldTime || gotSame.LastHeartbeatAt != oldTime {
		t.Fatalf("原样回传静态显存不应写库：updated_at=%s last_heartbeat_at=%s", gotSame.UpdatedAt, gotSame.LastHeartbeatAt)
	}

	// 2. 修改运行节点总显存 24 -> 48GB：更新显存与 updated_at，但不得伪推进 last_heartbeat_at 或 gpu 修订号。
	newVRAM := 48.0
	gotUpdated, err := e.svc.UpdateNode(ctx, "node-vram-run", UpdateNodeRequest{VRAMTotalGB: &newVRAM}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if gotUpdated.VRAMTotalGB != 48 || gotUpdated.LastHeartbeatAt != oldTime {
		t.Fatalf("修改静态总显存伪推进了心跳时间：vram=%.2f last_heartbeat_at=%s", gotUpdated.VRAMTotalGB, gotUpdated.LastHeartbeatAt)
	}
	var gpuRev, gpuSampleRev int64
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT gpu_revision, gpu_sample_revision FROM pool_nodes WHERE id='node-vram-run'`).Scan(&gpuRev, &gpuSampleRev); err != nil {
		t.Fatal(err)
	}
	if gpuRev != 3 || gpuSampleRev != 3 {
		t.Fatalf("修改静态总显存不应作废在途遥测修订号：gpu_revision=%d gpu_sample_revision=%d", gpuRev, gpuSampleRev)
	}

	// 3. 首次自动保活不得因修改静态总显存而被推迟。
	processed, err := e.svc.RunKeepAliveTick(ctx)
	if err != nil || processed != 1 || e.op.keepAliveCalls != 1 {
		t.Fatalf("修改静态总显存推迟了到期节点的首次自动保活：processed=%d calls=%d err=%v", processed, e.op.keepAliveCalls, err)
	}

	// 4. 修改已停机节点总显存也不得伪写在线心跳时间。
	gotStop, err := e.svc.UpdateNode(ctx, "node-vram-stop", UpdateNodeRequest{VRAMTotalGB: &newVRAM}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if gotStop.VRAMTotalGB != 48 || gotStop.LastHeartbeatAt != oldTime {
		t.Fatalf("修改已停机节点静态显存伪写了在线心跳时间：vram=%.2f last_heartbeat_at=%s", gotStop.VRAMTotalGB, gotStop.LastHeartbeatAt)
	}
}

type a45ReleaseHookOperator struct {
	*fakePoolOperator
	onRelease func(ctx context.Context, req ReleaseRuntimeRequest) (bool, error)
}

func (o *a45ReleaseHookOperator) ReleaseRuntime(ctx context.Context, req ReleaseRuntimeRequest) (bool, error) {
	if o.onRelease != nil {
		return o.onRelease(ctx, req)
	}
	return o.fakePoolOperator.ReleaseRuntime(ctx, req)
}

// TestA45P2StopNodeUsesLiveRateAndClaimGuardChecksExistence 验证：
// 1）StopNode 停机结算使用事务内 RETURNING 读取的最新单价而非远端释放前的过期单价；
// 2）SQLite 下 guardClaimTrainingReservation 校验节点存在性，对不存在节点不写孤儿保护且不触发回调。
func TestA45P2StopNodeUsesLiveRateAndClaimGuardChecksExistence(t *testing.T) {
	t.Run("StopNode结算使用事务内最新单价", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		start := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
		stopAt := start.Add(1 * time.Hour)
		e.svc.SetNowFunc(func() time.Time { return stopAt })

		seedAccountAndColabNode(t, e.store, "acc-live-rate", "node-live-rate", 100.0, 2.0, start.Format(time.RFC3339), "")
		e.svc.operator = &a45ReleaseHookOperator{
			fakePoolOperator: e.op,
			onRelease: func(ctx context.Context, _ ReleaseRuntimeRequest) (bool, error) {
				// 模拟远端释放期间后台同步按官方燃速将该节点单价校准为 10.0 CU/时。
				if _, err := e.store.SQL.ExecContext(ctx, `
					UPDATE pool_nodes SET cu_per_hour=10.0, gpu_type='A100-80GB', name='校准后A100' WHERE id='node-live-rate'`); err != nil {
					t.Fatal(err)
				}
				return true, nil
			},
		}

		res, err := e.svc.StopNode(ctx, "node-live-rate", StopNodeRequest{Reason: "手动停机"}, "admin")
		if err != nil {
			t.Fatalf("停机失败：%v", err)
		}
		if res.SettledCU < 9.99 || res.SettledCU > 10.01 {
			t.Fatalf("StopNode 未按事务内最新单价 10.0 结算（运行 1 小时）：实得 SettledCU=%.4f", res.SettledCU)
		}
		var ledgerCU float64
		var ledgerGPU string
		if err := e.store.SQL.QueryRowContext(ctx, `
			SELECT cu_consumed, gpu_type FROM ledger_records WHERE node_id='node-live-rate'`).Scan(&ledgerCU, &ledgerGPU); err != nil {
			t.Fatalf("读取停机账本流水失败：%v", err)
		}
		if ledgerCU < 9.99 || ledgerCU > 10.01 || ledgerGPU != "A100-80GB" {
			t.Fatalf("账本流水未使用最新单价或型号：cu=%.4f gpu=%s", ledgerCU, ledgerGPU)
		}
	})

	t.Run("单文件库认领保护校验节点存在性避免登记孤儿保护", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()

		callbackCalls := 0
		e.svc.SetHasActiveTraining(func(_ context.Context, _ string) (bool, error) {
			callbackCalls++
			return false, nil
		})

		_, claimed, err := e.svc.ClaimNodeLock(ctx, "node-does-not-exist-a45", "agent-a")
		if err != nil || claimed {
			t.Fatalf("不存在的节点认领应返回 claimed=false, err=nil，实际 claimed=%v err=%v", claimed, err)
		}
		if callbackCalls != 0 {
			t.Fatalf("不存在的节点在认领保护阶段就应拦截，不得触发活跃训练回调：实得回调次数=%d", callbackCalls)
		}
		var guardCount int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM training_node_guards WHERE node_id='node-does-not-exist-a45'`).Scan(&guardCount); err != nil {
			t.Fatal(err)
		}
		if guardCount != 0 {
			t.Fatalf("不存在的节点被写入了孤儿保护记录：count=%d", guardCount)
		}
	})
}
