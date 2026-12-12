package pool

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestScanRetainsLateRuntimeStartWithoutChangingSettlement(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	const acct = "fixture-source"
	const ep = "fixture-t4-endpoint"
	observed := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	actual := observed.Add(-2 * time.Hour)
	current := observed
	e.svc.SetNowFunc(func() time.Time { return current })
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO accounts(id,alias,email,tier,role,status,cu_balance,created_at,updated_at)
		VALUES(?,'演练来源','fixture@example.invalid','free','compute','active',100,?,?)`, acct, observed.Format(time.RFC3339), observed.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	returned := RemoteAssignment{ColabEndpoint: ep, CLISessionName: "fixture-session", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 2}
	e.op.orphans[acct] = []RemoteAssignment{returned}
	first, err := e.svc.ScanOrphans(ctx, "fixture")
	if err != nil || first.OrphansFound != 1 {
		t.Fatal("首次无时间扫描没有纳管演练卡", err)
	}
	type nodeView struct {
		ID, Status string
		CreatedAt  string  `json:"created_at"`
		Started    *string `json:"runtime_started_at"`
		CUPerHour  float64 `json:"cu_per_hour"`
	}
	listHTTP := func() nodeView {
		t.Helper()
		res := e.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, true)
		if res.Code != 200 {
			t.Fatalf("节点列表 HTTP %d", res.Code)
		}
		var page struct{ Items []nodeView }
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil || len(page.Items) != 1 {
			t.Fatalf("期望原端点唯一一条记录：%d", len(page.Items))
		}
		return page.Items[0]
	}
	before := listHTTP()
	if !strings.HasPrefix(before.ID, "node-orphan-") || before.Started != nil || before.CreatedAt != observed.Format(time.RFC3339) || before.Status != "running" {
		t.Fatal("首次发现时间或初始状态不同于预期")
	}
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,mode,created_at)
		VALUES('fixture-model','fixture-recipe','演练模型',?,'running','live',?)`, before.ID, observed.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO ledger_records(id,account_id,node_id,gpu_type,cu_consumed,mode,note,created_at)
		VALUES('fixture-line',?,?,'T4',0.125,'live','演练既有流水',?)`, acct, before.ID, observed.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	returned.CreatedAt = actual.Format(time.RFC3339)
	e.op.orphans[acct] = []RemoteAssignment{returned}
	current = observed.Add(10 * time.Minute)
	second, err := e.svc.ScanOrphans(ctx, "fixture")
	if err != nil || second.OrphansFound != 0 {
		t.Fatal("重复巡检错误创建了额外的节点", err)
	}
	after := listHTTP()
	var unchangedModel string
	if err := e.store.Reader().QueryRowContext(ctx, "SELECT node_id FROM recipe_deployments WHERE id='fixture-model' AND status='running'").Scan(&unchangedModel); err != nil {
		t.Fatal(err)
	}
	if before.ID != after.ID || after.Status != "running" || unchangedModel != after.ID {
		t.Fatal("正在运行的模型与已纳管节点的原有关联发生变化")
	}
	var count int
	var amount float64
	if err := e.store.Reader().QueryRowContext(ctx, "SELECT COUNT(*), SUM(cu_consumed) FROM ledger_records WHERE account_id=? AND node_id=?", acct, before.ID).Scan(&count, &amount); err != nil {
		t.Fatal(err)
	}
	if count != 1 || amount != 0.125 {
		t.Error("补充分配时间改动了原账本流水")
	}
	// 只运行已有的只读估算函数，既不调用停机，也不向账本写记录。
	tx, err := e.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	settleAt := observed.Add(30 * time.Minute)
	calculate := func(start string) float64 {
		t.Helper()
		plan, err := ComputeStopSettlement(ctx, tx, acct, after.ID, "live", after.CUPerHour, start, settleAt)
		if err != nil {
			t.Fatal(err)
		}
		return plan.SettledCU
	}
	baseline, backdated := calculate(after.CreatedAt), calculate(returned.CreatedAt)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if baseline != 1 || backdated != 5 {
		t.Errorf("2 CU/h 估算对照预期 1 和 5 CU，实得 %.2f 和 %.2f", baseline, backdated)
	}
	if got := after.Started; got == nil || *got != actual.Format(time.RFC3339) {
		t.Error("相同运行端点第二次拿到的可信开卡时间没有出现在节点视图中")
	}
	if after.CreatedAt != before.CreatedAt {
		t.Error("迟到开卡证据改动了原登记与结算基准")
	}
	returned.CreatedAt = actual.Add(-time.Hour).Format(time.RFC3339)
	e.op.orphans[acct] = []RemoteAssignment{returned}
	again, err := e.svc.ScanOrphans(ctx, "fixture")
	if err != nil || again.OrphansFound != 0 {
		t.Fatal("重复扫描异常")
	}
	if got := listHTTP().Started; got == nil || *got != actual.Format(time.RFC3339) {
		t.Error("后续不同时间不应覆盖首次可信回执")
	}
}

func TestScanRuntimeStartRequiresMatchingActiveCloudNode(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	e.svc.SetNowFunc(func() time.Time { return now })
	observed := now.Add(-time.Hour)
	start := observed.Add(-30 * time.Hour)
	iso := func(d time.Time) string { return d.Format(time.RFC3339) }
	for _, account := range []string{"one", "other"} {
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO accounts(id,alias,email,role,status,created_at,updated_at) VALUES(?,?,?,'compute','active',?,?)`, account, account, account+"@example.invalid", iso(observed), iso(observed)); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []struct{ id, owner, mode, source, status, ep string }{
		{"running", "one", "live", "colab", "running", "same"},
		{"warm", "one", "live", "colab", "warm", "warm"},
		{"other-owner", "other", "live", "colab", "running", "same"},
		{"other-mode", "one", "simulation", "colab", "running", "same"},
		{"self-hosted", "one", "live", "ssh", "orphan", "same"},
		{"stopped", "one", "live", "colab", "stopped", "same"},
		{"different-endpoint", "one", "live", "colab", "running", "none"},
		{"after-seen", "one", "live", "colab", "running", "contradicts"},
		{"future", "one", "live", "colab", "running", "future"},
		{"invalid", "one", "live", "colab", "running", "invalid"},
	} {
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,gpu_type,account_id,mode,source_type,status,
			colab_endpoint,last_heartbeat_at,created_at,updated_at) VALUES(?,?,'T4',?,?,?,?,?,?,?,?)`,
			n.id, n.id, n.owner, n.mode, n.source, n.status, n.ep, iso(observed), iso(observed), iso(observed)); err != nil {
			t.Fatal(err)
		}
	}
	e.op.orphans["one"] = []RemoteAssignment{
		{ColabEndpoint: "same", CreatedAt: iso(start)}, {ColabEndpoint: "warm", CreatedAt: start.In(time.FixedZone("fixture", 8*3600)).Format(time.RFC3339)},
		{ColabEndpoint: "none"}, {ColabEndpoint: "contradicts", CreatedAt: iso(observed.Add(10 * time.Minute))},
		{ColabEndpoint: "future", CreatedAt: iso(now.Add(time.Hour))}, {ColabEndpoint: "invalid", CreatedAt: "格式无效"},
		{ColabEndpoint: "new-good", CreatedAt: iso(start)}, {ColabEndpoint: "new-future", CreatedAt: iso(now.Add(2 * time.Hour))},
	}
	result, err := e.svc.ScanAccountsForUntracked(ctx, []string{"one"}, "fixture")
	if err != nil || len(result.Errors) > 0 || result.OrphansFound != 2 {
		t.Fatalf("应仅新建两条云卡记录，实得 %d，诊断 %d，错误 %v", result.OrphansFound, len(result.Errors), err)
	}
	for _, id := range []string{"running", "warm", "other-owner", "other-mode", "self-hosted", "stopped", "different-endpoint", "after-seen", "future", "invalid"} {
		var stored sql.NullString
		var created, updated, status string
		if err := e.store.Reader().QueryRowContext(ctx, "SELECT runtime_started_at,created_at,updated_at,status FROM pool_nodes WHERE id=?", id).Scan(&stored, &created, &updated, &status); err != nil {
			t.Fatal(err)
		}
		want := id == "running" || id == "warm"
		if stored.Valid != want || (want && stored.String != iso(start)) || created != iso(observed) || updated != iso(observed) || (id == "self-hosted" && status != "orphan") {
			t.Errorf("节点 %s 补证范围或原有状态不符", id)
		}
	}
	for _, item := range result.Items {
		n, err := e.svc.GetNode(ctx, item.RegisteredID)
		if err != nil {
			t.Fatal(err)
		}
		if item.ColabEndpoint == "new-good" && (n.RuntimeStartedAt == nil || *n.RuntimeStartedAt != iso(start) || !strings.HasPrefix(n.ID, "node-adopt-")) {
			t.Error("第一次见到的可信长会话未保存真实开卡时间")
		}
		if item.ColabEndpoint == "new-future" && (n.RuntimeStartedAt != nil || !strings.HasPrefix(n.ID, "node-orphan-")) {
			t.Error("未来时间不应被当作新卡真实开卡时间")
		}
	}
}
