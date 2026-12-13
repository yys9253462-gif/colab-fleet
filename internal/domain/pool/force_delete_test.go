// 本文件验证无主云端显卡识别、显式强制移除本地记录及默认删除保护规则。
package pool

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestForceDeleteCloudNodeAndMissingAccountVisibility(t *testing.T) {
	env := stopReceiptFixture(t)
	ctx := t.Context()

	// 制造一张“所属账号已不存在”的无主运行中云端显卡及其挂接的活跃模型部署。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			colab_endpoint, keep_alive_enabled, keep_alive_interval_seconds, keep_alive_count,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-missing-acc', '云端实例 L4-24GB（无主测试）', '', 'colab', 'acc-gone-001',
			'L4-24GB', 24.0, 0.0, 100.0, 0.0, 0.0, 2.73, 'running',
			'gpu-l4-s-fake-gone', 1, 300, 0,
			'live', 0, '2026-12-13T10:00:00Z', '2026-12-13T10:00:00Z', '2026-12-13T10:00:00Z'
		)`); err != nil {
		t.Fatalf("写入无主云卡失败: %v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (
			id, recipe_id, recipe_name, node_id, node_name, status, logs_json, mode, created_at
		) VALUES (
			'dep-missing-acc', 'rec-fake', 'FakeModel/Test-7B', 'node-missing-acc',
			'云端实例 L4-24GB（无主测试）', 'running', '[]', 'live', '2026-12-13T10:00:00Z'
		)`); err != nil {
		t.Fatalf("写入无主卡关联部署失败: %v", err)
	}

	// 1. 列表查询必须权威标记 account_missing，避免前端靠异步账号列表误判。
	listRec := env.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, true)
	if listRec.Code != http.StatusOK {
		t.Fatalf("读取显卡列表失败: %d %s", listRec.Code, listRec.Body.String())
	}
	var listBody struct {
		Items []struct {
			ID             string `json:"id"`
			AccountMissing bool   `json:"account_missing"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("解析列表响应失败: %v", err)
	}
	seen := map[string]bool{}
	for _, item := range listBody.Items {
		seen[item.ID] = item.AccountMissing
	}
	if !seen["node-missing-acc"] {
		t.Fatalf("无主云卡必须标记 account_missing=true，实际: %+v", seen)
	}
	if seen["target"] || seen["other"] {
		t.Fatalf("正常归属账号的云卡不得标记 account_missing=true，实际: %+v", seen)
	}

	// 2. 无主云卡点击核对并清理时，应明确提示所属账号不存在并引导移除本地记录。
	recRec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-missing-acc/reconcile", nil, true)
	if recRec.Code != http.StatusConflict || !strings.Contains(recRec.Body.String(), "所属账号已不存在") {
		t.Fatalf("无主云卡核对应返回 409 并说明账号不存在，实际: %d %s", recRec.Code, recRec.Body.String())
	}

	// 3. 未传 force=true 的默认删除仍须严格拦住运行中云端卡（无论是否有主）。
	for _, id := range []string{"node-missing-acc", "target"} {
		delNoForce := env.doJSON(t, http.MethodDelete, "/api/pool/nodes/"+id, nil, true)
		if delNoForce.Code != http.StatusConflict {
			t.Fatalf("默认删除运行中云卡 %s 应返回 409，实际: %d %s", id, delNoForce.Code, delNoForce.Body.String())
		}
	}

	// 4. 传入 force=true 强制移除无主卡：清理记录、级联下线部署、写审计、不补扣账单、不触发云端释放、不伤及其他正常卡。
	otherBefore := readStopState(t, env, "other", "b")
	invalidated := []string{}
	env.svc.SetOnNodeInvalidated(func(nodeID string) { invalidated = append(invalidated, nodeID) })

	delMissing := env.doJSON(t, http.MethodDelete, "/api/pool/nodes/node-missing-acc?force=true", nil, true)
	if delMissing.Code != http.StatusOK {
		t.Fatalf("强制移除无主卡失败: %d %s", delMissing.Code, delMissing.Body.String())
	}
	requireClearCount(t, env, 0, "SELECT COUNT(*) FROM pool_nodes WHERE id='node-missing-acc'")
	requireClearCount(t, env, 0, "SELECT COUNT(*) FROM recipe_deployments WHERE node_id='node-missing-acc' AND status='running'")
	requireClearCount(t, env, 0, "SELECT COUNT(*) FROM ledger_records WHERE node_id='node-missing-acc'")
	requireClearCount(t, env, 1, "SELECT COUNT(*) FROM audit_logs WHERE resource='node-missing-acc' AND action='pool.node_deleted'")
	if readStopState(t, env, "other", "b") != otherBefore {
		t.Fatal("强制移除无主卡影响了其他正常卡的状态")
	}

	// 5. 账号被封/失联场景：对仍有账号关联的运行中云卡执行 force=true 强制移除，须同步重算该账号燃烧率回 0 且不调用云端停卡。
	delTarget := env.doJSON(t, http.MethodDelete, "/api/pool/nodes/target?force=true", nil, true)
	if delTarget.Code != http.StatusOK {
		t.Fatalf("强制移除失联云卡失败: %d %s", delTarget.Code, delTarget.Body.String())
	}
	gotTarget := readStopState(t, env, "target", "a")
	if gotTarget.nodes != 0 || gotTarget.onlineModels != 0 || gotTarget.enabled != 0 || gotTarget.ledger != 0 || gotTarget.burn != 0 || gotTarget.balance != 100 || gotTarget.remaining != 100 {
		t.Fatalf("强制移除后残留部署、未清燃烧率或误扣账单: %+v", gotTarget)
	}
	if env.op.releaseCalls != 0 {
		t.Fatalf("强制移除本地记录不得向云端发送停机请求，实际调用次数: %d", env.op.releaseCalls)
	}
	if len(invalidated) != 2 || invalidated[0] != "node-missing-acc" || invalidated[1] != "target" {
		t.Fatalf("强制移除节点未回收底层隧道缓存: %v", invalidated)
	}
}
