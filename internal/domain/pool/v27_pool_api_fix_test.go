// 本文件验证 v2.2.27 显卡池服务接口与自有安全外壳（SSH）状态护栏修复：
// 1）收口 UpdateNode 修改自有安全外壳节点 status 旁路（禁止通过局部更新直接置为 stopped 或从非在线态切回 running/warm，保留在线态 running/warm 互切）；
// 2）演练模式 ForceDeleteNode 绝不覆写共享账号表的实机燃烧率，实机模式正常重算；
// 3）核对接口 POST /api/pool/nodes/{id}/reconcile 的 OpenAPI 契约不再暴露无效 force 查询参数；
// 4）验证 SetOnNodeDeleted、SetHasActiveTraining 与 UnlockNode 跨模块钩子行为。
package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestV27UpdateNodeSSHStatusGuard(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()

	var invalidated []string
	env.svc.SetOnNodeInvalidated(func(nodeID string) {
		invalidated = append(invalidated, nodeID)
	})

	createRec := env.doJSON(t, http.MethodPost, "/api/pool/ssh-nodes", map[string]any{
		"name":           "自建安全外壳4090",
		"gpu_type":       "RTX-4090",
		"vram_total_gb":  24.0,
		"ssh_host":       "203.0.113.50",
		"ssh_port":       2222,
		"ssh_user":       "gpuops",
		"ssh_auth_type":  "password",
		"ssh_credential": "FAKE-SSH-PASS-V27-TEST-ONLY",
	}, true)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("创建自有安全外壳节点失败: %d %s", createRec.Code, createRec.Body.String())
	}
	var created NodeOut
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析节点失败: %v", err)
	}

	// 为该节点挂载独占锁与活跃部署，确保被拦截的局部更新不会误改状态、部署或触发隧道失效。
	if _, ok, err := env.svc.ClaimNodeLock(ctx, created.ID, "workbench-user"); err != nil || !ok {
		t.Fatalf("加锁失败: ok=%v err=%v", ok, err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, logs_json, mode, created_at)
		VALUES ('dep-ssh-v27', 'rec-v27', '测试模型', ?, ?, 'running', '[]', 'live', ?)`,
		created.ID, created.Name, env.svc.nowISO()); err != nil {
		t.Fatalf("写入关联部署失败: %v", err)
	}

	// 1. 反向验证：禁止通过 PATCH 将 running 状态 SSH 节点直接置为 stopped（且夹带主机变更也不得半途生效）。
	badStopRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"ssh_host": "198.51.100.77",
		"status":   "stopped",
	}, true)
	if badStopRec.Code != http.StatusConflict || !strings.Contains(badStopRec.Body.String(), "/stop") {
		t.Fatalf("PATCH 置为 stopped 应返回 409 并指引 /stop，实际 %d %s", badStopRec.Code, badStopRec.Body.String())
	}
	afterBadStop, err := env.svc.GetNode(ctx, created.ID)
	if err != nil {
		t.Fatalf("回查节点失败: %v", err)
	}
	if afterBadStop.Status != "running" || derefStr(afterBadStop.SSHHost) != "203.0.113.50" || derefStr(afterBadStop.LockHolder) != "workbench-user" {
		t.Fatalf("被拦截的 PATCH 不得改动状态、主机或独占锁: %+v", afterBadStop)
	}
	if len(invalidated) != 0 {
		t.Fatalf("被拦截的 PATCH 不得触发隧道失效，实际: %v", invalidated)
	}
	var depStatus string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = 'dep-ssh-v27'`).Scan(&depStatus)
	if depStatus != "running" {
		t.Fatalf("被拦截的 PATCH 不得影响关联部署状态，实际: %s", depStatus)
	}

	// 2. 反向验证：非法状态值必须返回 400。
	badEnumRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"status": "orphan",
	}, true)
	if badEnumRec.Code != http.StatusBadRequest {
		t.Fatalf("PATCH 传入非法状态应返 400，实际 %d %s", badEnumRec.Code, badEnumRec.Body.String())
	}

	// 3. 正向验证：在线态允许 running <-> warm 互切。
	warmRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"status": "warm",
	}, true)
	if warmRec.Code != http.StatusOK {
		t.Fatalf("在线 SSH 节点切换为 warm 应成功，实际 %d %s", warmRec.Code, warmRec.Body.String())
	}
	var warmNode NodeOut
	_ = json.Unmarshal(warmRec.Body.Bytes(), &warmNode)
	if warmNode.Status != "warm" {
		t.Fatalf("期望状态为 warm，实际 %s", warmNode.Status)
	}

	// warm 状态下同样禁止 PATCH 直接置为 stopped。
	warmStopRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"status": "stopped",
	}, true)
	if warmStopRec.Code != http.StatusConflict || !strings.Contains(warmStopRec.Body.String(), "/stop") {
		t.Fatalf("warm 态 PATCH 置 stopped 应返 409 并指引 /stop，实际 %d %s", warmStopRec.Code, warmStopRec.Body.String())
	}

	// warm 切回 running 应成功。
	backRunningRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"status": "running",
	}, true)
	if backRunningRec.Code != http.StatusOK {
		t.Fatalf("warm 态切回 running 应成功，实际 %d %s", backRunningRec.Code, backRunningRec.Body.String())
	}

	// 4. 走标准生命周期 POST /stop 下线节点，验证部署级联停止与清锁。
	stopRec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/"+created.ID+"/stop", map[string]any{
		"force":  true,
		"reason": "状态护栏测试停机",
	}, true)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("标准 /stop 停机失败: %d %s", stopRec.Code, stopRec.Body.String())
	}
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = 'dep-ssh-v27'`).Scan(&depStatus)
	if depStatus != "stopped" {
		t.Fatalf("标准 /stop 应级联下线部署，实际: %s", depStatus)
	}

	// 5. 反向验证：已停用节点严禁通过 PATCH 切回 running、warm 或再传 stopped。
	for _, targetStatus := range []string{"running", "warm", "stopped"} {
		rec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
			"status": targetStatus,
		}, true)
		if rec.Code != http.StatusConflict {
			t.Fatalf("已停用节点 PATCH 切为 %s 应返 409，实际 %d %s", targetStatus, rec.Code, rec.Body.String())
		}
		if targetStatus != "stopped" && !strings.Contains(rec.Body.String(), "/start") {
			t.Fatalf("已停用节点切回 %s 报错应指引 /start，实际: %s", targetStatus, rec.Body.String())
		}
	}

	// 6. 正向验证：已停用节点不传 status 时仍可正常编辑备注与安全外壳凭据，便于修复后再调用 /start。
	invalidated = nil
	editStoppedRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"note":           "已更换端口待重启",
		"ssh_port":       22022,
		"ssh_credential": "FAKE-SSH-PASS-V27-NEXT-TEST-ONLY",
	}, true)
	if editStoppedRec.Code != http.StatusOK {
		t.Fatalf("已停用节点仅修改凭据与备注应成功，实际 %d %s", editStoppedRec.Code, editStoppedRec.Body.String())
	}
	var editedStopped NodeOut
	_ = json.Unmarshal(editStoppedRec.Body.Bytes(), &editedStopped)
	if editedStopped.Status != "stopped" || editedStopped.SSHPort != 22022 || editedStopped.Note != "已更换端口待重启" {
		t.Fatalf("已停用节点编辑后字段异常: %+v", editedStopped)
	}
	if len(invalidated) != 1 || invalidated[0] != created.ID {
		t.Fatalf("修改安全外壳端口凭据应触发隧道失效，实际: %v", invalidated)
	}

	// 7. 反向验证：error 故障态同样禁止通过 PATCH 跳过探活直接切为 running 或 warm。
	if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status = 'error' WHERE id = ?`, created.ID); err != nil {
		t.Fatalf("构造故障态失败: %v", err)
	}
	for _, targetStatus := range []string{"running", "warm"} {
		rec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
			"status": targetStatus,
		}, true)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "/start") {
			t.Fatalf("故障态节点 PATCH 切为 %s 应返 409 并指引 /start，实际 %d %s", targetStatus, rec.Code, rec.Body.String())
		}
	}

	// 8. 并发窗口 TOCTOU 原子护栏验证：GetNode 读到 running 后、事务落库前节点已被停机，UPDATE 必须返回冲突且绝不复活节点。
	if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status = 'running' WHERE id = ?`, created.ID); err != nil {
		t.Fatalf("恢复 running 状态失败: %v", err)
	}
	origNow := env.svc.nowFunc
	injectedStop := false
	env.svc.SetNowFunc(func() time.Time {
		if !injectedStop {
			injectedStop = true
			_, _ = env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status = 'stopped' WHERE id = ?`, created.ID)
		}
		return origNow()
	})
	defer env.svc.SetNowFunc(origNow)

	raceRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"status": "warm",
	}, true)
	if raceRec.Code != http.StatusConflict {
		t.Fatalf("并发停机窗口内的 PATCH running->warm 必须被原子护栏拦截返回 409，实际 %d %s", raceRec.Code, raceRec.Body.String())
	}
	afterRace, err := env.svc.GetNode(ctx, created.ID)
	if err != nil || afterRace.Status != "stopped" {
		t.Fatalf("原子护栏拦截后节点必须保持 stopped，实际 status=%q err=%v", afterRace.Status, err)
	}
}

func TestV27ForceDeleteSimulationDoesNotOverwriteLiveBurnRate(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()
	nowISO := env.svc.nowISO()

	// 真实账号在实机模式下有一张 12.35 CU/h 的运行卡，并共享 accounts.burn_rate_per_hour。
	seedAccountAndColabNode(t, env.store, "acc-v27-burn", "node-live-keep", 100.0, 12.35, nowISO, "")

	// 为同一账号写入一张演练模式云端卡与演练关联部署。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, account_id, gpu_type,
			vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
			gpu_util_percent, cu_per_hour, status, colab_endpoint,
			keep_alive_enabled, keep_alive_interval_seconds, mode, verified_stopped,
			last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-sim-force', '演练云卡', '', 'colab', 'acc-v27-burn', 'L4-24GB',
			24.0, 4.0, 100.0, 10.0, 12.0, 4.82, 'running', 'm-s-sim-force',
			1, 300, 'simulation', 0, ?, ?, ?
		)`, nowISO, nowISO, nowISO); err != nil {
		t.Fatalf("写入演练云卡失败: %v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, logs_json, mode, created_at)
		VALUES ('dep-sim-force', 'rec-sim', '演练模型', 'node-sim-force', '演练云卡', 'running', '[]', 'simulation', ?)`,
		nowISO); err != nil {
		t.Fatalf("写入演练关联部署失败: %v", err)
	}

	// 切换至演练模式后强制移除演练云卡：仅删演练记录与演练部署，严禁覆写实机燃烧率或扣减真实算力余额。
	env.svc.mode = core.ModeSimulation
	if err := env.svc.ForceDeleteNode(ctx, "node-sim-force", "admin"); err != nil {
		t.Fatalf("强制移除演练云卡失败: %v", err)
	}
	var burnRate, balance, remaining float64
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour, cu_balance FROM accounts WHERE id = 'acc-v27-burn'`).Scan(&burnRate, &balance); err != nil {
		t.Fatalf("查询账号失败: %v", err)
	}
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT remaining_cu FROM cu_batches WHERE account_id = 'acc-v27-burn'`).Scan(&remaining); err != nil {
		t.Fatalf("查询批次失败: %v", err)
	}
	if burnRate != 12.35 || balance != 100.0 || remaining != 100.0 {
		t.Fatalf("演练模式强制移除不得篡改实机燃烧率或算力余额，期望 burn=12.35/bal=100/rem=100，实际 burn=%.4f bal=%.4f rem=%.4f", burnRate, balance, remaining)
	}
	var simDepStatus string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = 'dep-sim-force'`).Scan(&simDepStatus)
	if simDepStatus != "stopped" {
		t.Fatalf("演练关联部署应级联停止，实际: %s", simDepStatus)
	}

	// 对照验证：切回实机模式后强制移除真实云卡仍正常重算账号燃烧率回 0。
	env.svc.mode = core.ModeLive
	if err := env.svc.ForceDeleteNode(ctx, "node-live-keep", "admin"); err != nil {
		t.Fatalf("强制移除实机云卡失败: %v", err)
	}
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id = 'acc-v27-burn'`).Scan(&burnRate); err != nil {
		t.Fatalf("查询实机燃速失败: %v", err)
	}
	if burnRate != 0 {
		t.Fatalf("实机云卡全部强制移除后燃速应回 0，实际: %.4f", burnRate)
	}
}

func TestV27ReconcileRouteOpenAPINoForceParam(t *testing.T) {
	env := newPoolTestEnv(t)
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("算力池契约检验", "2.2.27"))
	RegisterRoutes(api, env.svc, env.authSvc)

	spec := api.OpenAPI()
	reconcilePath := spec.Paths["/api/pool/nodes/{id}/reconcile"]
	if reconcilePath == nil || reconcilePath.Post == nil {
		t.Fatalf("OpenAPI 缺少 POST /api/pool/nodes/{id}/reconcile 定义")
	}
	hasID := false
	hasAuth := false
	for _, p := range reconcilePath.Post.Parameters {
		if p.Name == "force" {
			t.Fatalf("核对接口 POST /api/pool/nodes/{id}/reconcile 严禁暴露无效 force 参数: %+v", p)
		}
		if p.Name == "id" && p.In == "path" {
			hasID = true
		}
		if strings.EqualFold(p.Name, "Authorization") && p.In == "header" {
			hasAuth = true
		}
	}
	if !hasID || !hasAuth {
		t.Fatalf("核对接口 OpenAPI 参数缺失，hasID=%v hasAuth=%v params=%+v", hasID, hasAuth, reconcilePath.Post.Parameters)
	}

	// 对照验证：DELETE /api/pool/nodes/{id} 仍保留合法的 force 查询参数。
	deletePath := spec.Paths["/api/pool/nodes/{id}"]
	if deletePath == nil || deletePath.Delete == nil {
		t.Fatalf("OpenAPI 缺少 DELETE /api/pool/nodes/{id} 定义")
	}
	hasDeleteForce := false
	for _, p := range deletePath.Delete.Parameters {
		if p.Name == "force" && p.In == "query" {
			hasDeleteForce = true
		}
	}
	if !hasDeleteForce {
		t.Fatalf("DELETE /api/pool/nodes/{id} 应保留 query 参数 force")
	}
}

func TestV27LifecycleHooksOnNodeDeletedHasActiveTrainingAndUnlock(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := t.Context()

	sshNode, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name:          "训练与指纹测试机",
		GPUType:       "RTX-4090",
		VRAMTotalGB:   24,
		SSHHost:       "203.0.113.88",
		SSHPort:       2202,
		SSHUser:       "trainer",
		SSHAuthType:   "password",
		SSHCredential: "FAKE-SSH-PASS-HOOK-TEST-ONLY",
	}, "admin")
	if err != nil {
		t.Fatalf("创建自有安全外壳节点失败: %v", err)
	}
	seedAccountAndColabNode(t, env.store, "acc-hook", "node-colab-hook", 100.0, 2.5, env.svc.nowISO(), "")

	// 1. 验证 UnlockNode：仅清空独占锁，不改变运行状态，重复调用幂等，并写审计日志。
	locked, ok, err := env.svc.ClaimNodeLock(ctx, "node-colab-hook", "mcp-agent")
	if err != nil || !ok || derefStr(locked.LockHolder) != "mcp-agent" {
		t.Fatalf("认领独占锁失败: ok=%v err=%v holder=%q", ok, err, derefStr(locked.LockHolder))
	}
	unlocked, err := env.svc.UnlockNode(ctx, "node-colab-hook", "mcp")
	if err != nil || unlocked.LockHolder != nil || unlocked.Status != "running" {
		t.Fatalf("UnlockNode 应仅释放独占锁并保持 running，实际: %+v err=%v", unlocked, err)
	}
	if idem, err := env.svc.UnlockNode(ctx, "node-colab-hook", "mcp"); err != nil || idem.LockHolder != nil {
		t.Fatalf("UnlockNode 幂等解锁失败: %+v err=%v", idem, err)
	}
	var unlockAudits int
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE resource = 'node-colab-hook' AND action = 'pool.node_unlocked'`).Scan(&unlockAudits)
	if unlockAudits != 1 {
		t.Fatalf("期望写入 1 条解锁审计，实际: %d", unlockAudits)
	}

	// 2. 验证 SetHasActiveTraining 回调拦截逻辑与容错。
	trainingActive := map[string]bool{sshNode.ID: true}
	var probeErr error
	env.svc.SetHasActiveTraining(func(_ context.Context, nodeID string) (bool, error) {
		if probeErr != nil {
			return false, probeErr
		}
		return trainingActive[nodeID], nil
	})

	// 活跃训练节点不得被 ClaimNodeLock 抢占，但返回 ok=false, err=nil 供上层平滑跳过。
	if _, claimed, err := env.svc.ClaimNodeLock(ctx, sshNode.ID, "mcp-agent"); err != nil || claimed {
		t.Fatalf("正在训练节点不应被认领锁: claimed=%v err=%v", claimed, err)
	}
	// 非强制删除正在训练的自有节点必须返回 409 冲突。
	if err := env.svc.DeleteNode(ctx, sshNode.ID, "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("非强制删除正在训练节点应返回 ErrNodeStateConflict，实际: %v", err)
	}
	// 包内辅助方法返回一致冲突错误。
	if err := env.svc.checkActiveTrainingOnNode(ctx, sshNode.ID); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("checkActiveTrainingOnNode 应返回 ErrNodeStateConflict，实际: %v", err)
	}
	// 查询回调异常时不得静默放行。
	probeErr = errors.New("模拟训练表读取失败")
	if _, claimed, err := env.svc.ClaimNodeLock(ctx, sshNode.ID, "mcp-agent"); err == nil || claimed {
		t.Fatalf("训练检查报错时 ClaimNodeLock 必须返回错误: claimed=%v err=%v", claimed, err)
	}
	if err := env.svc.DeleteNode(ctx, sshNode.ID, "admin"); err == nil {
		t.Fatalf("训练检查报错时 DeleteNode 必须返回错误")
	}
	probeErr = nil

	// 3. 验证 SetOnNodeDeleted：删除失败不触发；非强制与强制删除成功时精准传出完整 NodeOut。
	var deletedNodes []NodeOut
	env.svc.SetOnNodeDeleted(func(_ context.Context, node NodeOut) {
		deletedNodes = append(deletedNodes, node)
	})

	// 运行中云卡非强制删除失败，绝不误触发 onNodeDeleted。
	if err := env.svc.DeleteNode(ctx, "node-colab-hook", "admin"); !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("删除运行中云卡应返冲突，实际: %v", err)
	}
	if len(deletedNodes) != 0 {
		t.Fatalf("删除失败不得触发 onNodeDeleted，实际: %+v", deletedNodes)
	}

	// 训练结束后正常删除自有安全外壳节点 -> 触发 onNodeDeleted 且携带主机与端口。
	trainingActive[sshNode.ID] = false
	if err := env.svc.DeleteNode(ctx, sshNode.ID, "admin"); err != nil {
		t.Fatalf("删除空闲自有安全外壳节点失败: %v", err)
	}
	if len(deletedNodes) != 1 || deletedNodes[0].ID != sshNode.ID || deletedNodes[0].SourceType != "ssh" ||
		derefStr(deletedNodes[0].SSHHost) != "203.0.113.88" || deletedNodes[0].SSHPort != 2202 {
		t.Fatalf("onNodeDeleted 未收到完整 SSH 节点快照: %+v", deletedNodes)
	}

	// 强制移除云卡也应触发 onNodeDeleted，并联动清除远端观测缓存。
	env.svc.SetRemoteNodeProbe(ctx, func(_ context.Context, _ RemoteNodeTarget) (RemoteNodeObservation, error) {
		return RemoteNodeObservation{Models: []string{"cached-model"}}, nil
	})
	if cache := env.svc.remote.Load(); cache != nil {
		cache.mu.Lock()
		cache.records[remoteNodeKey{RemoteNodeTarget: RemoteNodeTarget{NodeID: "node-colab-hook"}}] = &remoteRecord{
			observed: env.svc.nowUTC(),
			data:     RemoteNodeObservation{Models: []string{"cached-model"}},
		}
		cache.mu.Unlock()
	}
	if err := env.svc.ForceDeleteNode(ctx, "node-colab-hook", "admin"); err != nil {
		t.Fatalf("强制移除云卡失败: %v", err)
	}
	if len(deletedNodes) != 2 || deletedNodes[1].ID != "node-colab-hook" || deletedNodes[1].SourceType != "colab" {
		t.Fatalf("强制移除节点后 onNodeDeleted 回调异常: %+v", deletedNodes)
	}
	if cache := env.svc.remote.Load(); cache != nil {
		cache.mu.Lock()
		remainingRecords := len(cache.records)
		cache.mu.Unlock()
		if remainingRecords != 0 {
			t.Fatalf("强制移除节点后必须联动清理远端观测缓存，实际残留 %d 条", remainingRecords)
		}
	}

	// 额外核验：运行中强制删除正在训练的 SSH 节点（显式 force=true）应放行并回调清理。
	sshForceNode, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name:          "强制删除训练机",
		GPUType:       "RTX-4090",
		VRAMTotalGB:   24,
		SSHHost:       "203.0.113.99",
		SSHPort:       22,
		SSHUser:       "root",
		SSHAuthType:   "password",
		SSHCredential: "FAKE-SSH-PASS-FORCE-TEST-ONLY",
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试节点失败: %v", err)
	}
	trainingActive[sshForceNode.ID] = true
	if err := env.svc.ForceDeleteNode(ctx, sshForceNode.ID, "admin"); err != nil {
		t.Fatalf("显式 ForceDeleteNode 应允许移除节点，实际: %v", err)
	}
	if len(deletedNodes) != 3 || deletedNodes[2].ID != sshForceNode.ID || core.RuntimeMode(deletedNodes[2].Mode) != core.ModeLive {
		t.Fatalf("强制删除 SSH 节点后回调异常: %+v", deletedNodes)
	}
}
