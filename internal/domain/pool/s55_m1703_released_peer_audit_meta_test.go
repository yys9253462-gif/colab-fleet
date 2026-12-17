package pool

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestS55M1703ReleasedPeerRemovalWritesFiveTupleAuditForGuard 验证 M17-03（S55-P2-43）：
// RemoveReleasedPeerInTxWithIDs 物理删除提前纳管的同伴云卡后，必须写入包含五元组
// （mode/verified_stopped/stopped_at/account_id/colab_endpoint）的 pool.node_deleted 审计元数据，
// 确保 72 小时内同端点复用时 hasStoppedEndpointAtOrAfter 能回溯拦截旧会话开卡时间污染。
func TestS55M1703ReleasedPeerRemovalWritesFiveTupleAuditForGuard(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	roundStarted := now.Add(-30 * time.Second)
	nodeCreated := now.Add(-15 * time.Second)
	e.svc.SetNowFunc(func() time.Time { return now.Add(5 * time.Minute) })

	seedAccountAndColabNode(t, e.store, "acc-m1703", "n-base-m1703", 100, 1.96, now.Add(-2*time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-base-m1703'`); err != nil {
		t.Fatal(err)
	}
	createdISO := nodeCreated.Format(time.RFC3339)
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
		(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,cli_session_name,mode,last_heartbeat_at,created_at,updated_at)
		VALUES ('node-adopt-peer-m1703','提前纳管同伴卡','colab','acc-m1703','L4-24GB',24,4.82,'running',0,'ep-peer-m1703','sess-peer-m1703','live',?,?,?)`,
		createdISO, createdISO, createdISO); err != nil {
		t.Fatal(err)
	}

	tx, err := e.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := RemoveReleasedPeerInTxWithIDs(ctx, tx, "acc-m1703", "ep-peer-m1703", "sess-peer-m1703", roundStarted)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("RemoveReleasedPeerInTxWithIDs 执行失败：%v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "node-adopt-peer-m1703" {
		t.Fatalf("期望物理删除同伴卡 node-adopt-peer-m1703，实得=%v", ids)
	}

	// 1. 审计元数据必须包含完整五元组。
	var rawMeta string
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='pool.node_deleted' AND resource='node-adopt-peer-m1703'`).Scan(&rawMeta); err != nil {
		t.Fatalf("未查到同伴退卡删除审计：%v", err)
	}
	var meta stoppedEndpointAuditMeta
	if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
		t.Fatal(err)
	}
	if !meta.VerifiedStopped || meta.Mode != "live" || meta.AccountID != "acc-m1703" || meta.ColabEndpoint != "ep-peer-m1703" || strings.TrimSpace(meta.StoppedAt) == "" {
		t.Fatalf("同伴退卡删除审计缺少五元组元数据：meta=%+v raw=%s", meta, rawMeta)
	}

	// 2. 防污染卫兵必须回溯命中。
	hit, err := hasStoppedEndpointAtOrAfter(ctx, e.store.SQL, "acc-m1703", "live", "ep-peer-m1703", roundStarted)
	if err != nil || !hit {
		t.Fatalf("同伴退卡物理删行后 hasStoppedEndpointAtOrAfter 必须命中拦截，hit=%v err=%v", hit, err)
	}

	// 3. 5 分钟后同端点复用上报旧会话开卡时间时，防污染卫兵拦截并回退 node-orphan- 纳管。
	staleCreated := roundStarted.Format(time.RFC3339)
	e.op.orphans["acc-m1703"] = []RemoteAssignment{
		{ColabEndpoint: "ep-peer-m1703", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82, CreatedAt: staleCreated},
	}
	out, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1703"}, "admin")
	if err != nil || out.OrphansFound != 1 {
		t.Fatalf("后续复用端点扫描纳管失败：out=%+v err=%v", out, err)
	}
	var newID, newCreated string
	var runtimeStarted *string
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT id, created_at, runtime_started_at FROM pool_nodes WHERE colab_endpoint='ep-peer-m1703'`).Scan(&newID, &newCreated, &runtimeStarted); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(newID, "node-orphan-") || newCreated == staleCreated || runtimeStarted != nil {
		t.Fatalf("旧会话开卡时间穿透防污染卫兵：id=%s created_at=%s runtime_started_at=%v", newID, newCreated, runtimeStarted)
	}
}
