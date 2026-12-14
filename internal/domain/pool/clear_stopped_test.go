package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func seedClearNode(t *testing.T, env *poolTestEnv, id, source, gpu, status string, verified int) {
	t.Helper()
	_, err := env.store.SQL.Exec(`INSERT INTO pool_nodes
		(id,name,source_type,gpu_type,status,verified_stopped,account_id,colab_endpoint,vram_total_gb,last_heartbeat_at,created_at,updated_at)
		VALUES (?,?,?,?,?, ?,?,'shared-endpoint',0,'2026-01-01','2026-01-01','2026-01-01')`,
		id, id, source, gpu, status, verified, "account-"+id)
	if err != nil {
		t.Fatal(err)
	}
}

func requireClearCount(t *testing.T, env *poolTestEnv, want int, query string) {
	t.Helper()
	var got int
	if err := env.store.SQL.QueryRow(query).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d, want %d, err=%v", query, got, want, err)
	}
}

func TestClearStoppedNodesSnapshotAndGuards(t *testing.T) {
	env := newPoolTestEnv(t)
	const path = "/api/pool/nodes/clear-stopped"
	seedClearNode(t, env, "retired", "colab", "Tesla T4", "stopped", 1)
	seedClearNode(t, env, "resumed", "colab", "G4-Blackwell-96GB", "stopped", 1)
	seedClearNode(t, env, "untargeted", "colab", "NVIDIA RTX PRO 6000 Blackwell Server Edition", "stopped", 1)
	seedClearNode(t, env, "pending", "colab", "L4", "stopped", 0)
	seedClearNode(t, env, "cpu", "colab", "CPU", "stopped", 1)
	seedClearNode(t, env, "tpu", "colab", "V6E1", "stopped", 1)
	seedClearNode(t, env, "unknown", "colab", "unknown", "stopped", 1)
	seedClearNode(t, env, "ssh", "ssh", "T4", "stopped", 1)
	seedClearNode(t, env, "warm", "colab", "L4-24GB", "warm", 1)
	seedClearNode(t, env, "orphan", "colab", "T4", "orphan", 1)
	_, err := env.store.SQL.Exec(`INSERT INTO recipe_deployments
		(id,recipe_id,recipe_name,node_id,node_name,status,logs_json,mode,created_at)
		VALUES ('retired-model','a','a','retired','test','running','[]','live','2026-01-01'),
		       ('resumed-model','a','a','resumed','test','running','[]','live','2026-01-01')`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`INSERT INTO ledger_records (id,node_id,gpu_type,cu_consumed,created_at)
		VALUES ('historic','retired','T4',2.5,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}

	nodes, _, err := env.svc.ListNodes(context.Background(), "", "")
	if err != nil || len(nodes) != 10 {
		t.Fatalf("list count=%d, err=%v", len(nodes), err)
	}
	for _, node := range nodes {
		want := node.ID == "retired" || node.ID == "resumed" || node.ID == "untargeted" ||
			node.ID == "cpu" || node.ID == "tpu" || node.ID == "unknown"
		if node.CanClearStoppedGPU != want {
			t.Fatalf("unexpected list eligibility for %s: %t", node.ID, node.CanClearStoppedGPU)
		}
	}
	// Between the list snapshot and confirmation this card became active again.
	if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET status='running',verified_stopped=0 WHERE id='resumed'"); err != nil {
		t.Fatal(err)
	}
	req := ClearStoppedNodesRequest{NodeIDs: []string{"missing", "retired", "retired", "resumed", "pending", "cpu", "tpu", "unknown", "ssh", "warm", "orphan"}}
	if rec := env.doJSON(t, http.MethodPost, path, req, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated clear returned %d", rec.Code)
	}
	// POOL-09：CPU / TPU / 未知型号的已确认停机云卡同样允许批量清除；仅运行中/待复核/SSH/热池/游离卡被跳过。
	for _, want := range []ClearStoppedNodesResult{{Removed: 4, Skipped: 6}, {Removed: 0, Skipped: 10}} {
		rec := env.doJSON(t, http.MethodPost, path, req, true)
		var got ClearStoppedNodesResult
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got != want {
			t.Fatalf("clear: HTTP %d, result=%+v, want=%+v, err=%v", rec.Code, got, want, err)
		}
	}
	requireClearCount(t, env, 6, "SELECT COUNT(*) FROM pool_nodes")
	requireClearCount(t, env, 0, "SELECT COUNT(*) FROM pool_nodes WHERE id IN ('retired','cpu','tpu','unknown')")
	requireClearCount(t, env, 1, "SELECT COUNT(*) FROM recipe_deployments WHERE node_id='resumed' AND status='running'")
	requireClearCount(t, env, 1, "SELECT COUNT(*) FROM recipe_deployments WHERE node_id='retired' AND status='stopped'")
	requireClearCount(t, env, 1, "SELECT COUNT(*) FROM ledger_records WHERE node_id='retired' AND cu_consumed=2.5")
	requireClearCount(t, env, 1, "SELECT COUNT(*) FROM audit_logs WHERE action='pool.node_deleted' AND resource='retired'")
	requireClearCount(t, env, 4, "SELECT COUNT(*) FROM audit_logs WHERE action='pool.node_deleted'")
	if env.op.releaseCalls != 0 {
		t.Fatal("clearing local records invoked the provider release operation")
	}
}

func TestClearStoppedNodesConcurrentRetry(t *testing.T) {
	env := newPoolTestEnv(t)
	seedClearNode(t, env, "first", "colab", "L4", "stopped", 1)
	seedClearNode(t, env, "second", "colab", "G4", "stopped", 1)
	type reply struct {
		result ClearStoppedNodesResult
		err    error
	}
	start := make(chan struct{})
	replies := make(chan reply, 2)
	for _, ids := range [][]string{{"first", "second"}, {"second", "first"}} {
		go func() {
			<-start
			result, err := env.svc.ClearStoppedNodes(context.Background(), ids, "test")
			replies <- reply{result, err}
		}()
	}
	close(start)
	first, second := <-replies, <-replies
	if first.err != nil || second.err != nil || first.result.Removed+second.result.Removed != 2 ||
		first.result.Skipped+second.result.Skipped != 2 || first.result.Removed == 1 {
		t.Fatalf("overlapping batch results: %+v, %+v", first, second)
	}
	requireClearCount(t, env, 2, "SELECT COUNT(*) FROM audit_logs WHERE action='pool.node_deleted'")
}

func TestClearStoppedNodesAuditRollback(t *testing.T) {
	env := newPoolTestEnv(t)
	seedClearNode(t, env, "first", "colab", "L4", "stopped", 1)
	seedClearNode(t, env, "second", "colab", "G4", "stopped", 1)
	// Make the second audit entry fail after the first node has already been removed in this transaction.
	if _, err := env.store.SQL.Exec(`CREATE UNIQUE INDEX test_single_removal
		ON audit_logs(actor) WHERE action='pool.node_deleted'`); err != nil {
		t.Fatal(err)
	}
	result, err := env.svc.ClearStoppedNodes(context.Background(), []string{"first", "second"}, "test")
	if err == nil || result.Removed != 0 {
		t.Fatalf("expected batch failure, result=%+v, err=%v", result, err)
	}
	requireClearCount(t, env, 2, "SELECT COUNT(*) FROM pool_nodes WHERE id IN ('first','second')")
	requireClearCount(t, env, 0, "SELECT COUNT(*) FROM audit_logs WHERE action='pool.node_deleted'")
}
