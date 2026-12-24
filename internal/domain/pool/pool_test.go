// 本文件验证混合算力池自有 SSH 节点管理、显卡遥测、防双重记账结算、停费二次复核、分布式锁保活与游离卡扫描。
package pool

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type fakePoolOperator struct {
	releaseVerified bool
	releaseErr      error
	releaseCalls    int
	keepAliveResult KeepAliveResult
	keepAliveErr    error
	keepAliveCalls  int
	orphans         map[string][]RemoteAssignment
}

func (f *fakePoolOperator) ReleaseRuntime(_ context.Context, _ ReleaseRuntimeRequest) (bool, error) {
	f.releaseCalls++
	return f.releaseVerified, f.releaseErr
}

func (f *fakePoolOperator) PingKeepAlive(_ context.Context, _ KeepAliveRequest) (KeepAliveResult, error) {
	f.keepAliveCalls++
	return f.keepAliveResult, f.keepAliveErr
}

func (f *fakePoolOperator) ScanRemoteAssignments(_ context.Context, accountID string) ([]RemoteAssignment, error) {
	return f.orphans[accountID], nil
}

type poolTestEnv struct {
	store   *db.Store
	vault   *core.Vault
	memBus  *bus.MemoryBus
	authSvc *auth.Service
	svc     *Service
	op      *fakePoolOperator
	router  chi.Router
	token   string
}

func newPoolTestEnv(t *testing.T) *poolTestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "pool_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(filepath.Join(tmpDir, "vault"), "FAKE-POOL-MASTER-KEY-TEST-ONLY")
	memBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = memBus.Close() })

	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化测试管理员口令失败: %v", err)
	}

	op := &fakePoolOperator{
		releaseVerified: true,
		keepAliveResult: KeepAliveResult{Alive: true},
		orphans:         make(map[string][]RemoteAssignment),
	}
	svc := NewService(store, vault, memBus, memBus, core.ModeLive, op)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("算力池测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	return &poolTestEnv{
		store:   store,
		vault:   vault,
		memBus:  memBus,
		authSvc: authSvc,
		svc:     svc,
		op:      op,
		router:  r,
		token:   tok,
	}
}

func (e *poolTestEnv) doJSON(t *testing.T, method, path string, body any, withAuth bool) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func seedAccountAndColabNode(
	t *testing.T,
	store *db.Store,
	accID, nodeID string,
	cuBalance, cuPerHour float64,
	createdAtISO string,
	lockHolder string,
) {
	t.Helper()
	ctx := context.Background()
	now := createdAtISO
	_, err := store.SQL.ExecContext(ctx, `
		INSERT OR REPLACE INTO accounts (
			id, alias, email, tier, role, status, cu_balance, cu_total_granted,
			burn_rate_per_hour, created_at, updated_at
		) VALUES (?, ?, 'fake@example.test', 'pro_plus', 'compute', 'active', ?, 500.0, ?, ?, ?)`,
		accID, "账号-"+accID, cuBalance, cuPerHour, now, now)
	if err != nil {
		t.Fatalf("写入测试账号失败: %v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT OR REPLACE INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
		VALUES (?, ?, ?, ?, ?, '2099-01-01T00:00:00Z', '测试批次')`,
		"bat-"+accID, accID, cuBalance, cuBalance, now)
	if err != nil {
		t.Fatalf("写入测试批次失败: %v", err)
	}
	var lockArg any
	if lockHolder != "" {
		lockArg = lockHolder
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, account_id, gpu_type,
			vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
			gpu_util_percent, cu_per_hour, status, lock_holder,
			colab_endpoint, cli_session_name, keep_alive_enabled,
			keep_alive_interval_seconds, mode, verified_stopped,
			last_heartbeat_at, created_at, updated_at
		) VALUES (?, ?, '', 'colab', ?, 'G4-Blackwell-96GB',
		          96.0, 24.0, 200.0, 40.0, 35.0, ?, 'running', ?,
		          ?, ?, 1, 120, 'live', 0, ?, ?, ?)`,
		nodeID, "云卡-"+nodeID, accID, cuPerHour, lockArg,
		"m-s-"+nodeID, "sess-"+nodeID, createdAtISO, createdAtISO, createdAtISO)
	if err != nil {
		t.Fatalf("写入测试云端节点失败: %v", err)
	}
}

func TestPoolSSHNodeCRUDTelemetryAndAuthGuard(t *testing.T) {
	env := newPoolTestEnv(t)

	// 反向验证：未鉴权严返 401
	if rec := env.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未鉴权应返 401，实际 %d", rec.Code)
	}

	// 新增自有 SSH 显卡节点并验证凭据加密零明文回显
	createRec := env.doJSON(t, http.MethodPost, "/api/pool/ssh-nodes", map[string]any{
		"name":           "自建RTX4090机房",
		"gpu_type":       "RTX-4090",
		"vram_total_gb":  24.0,
		"ssh_host":       "203.0.113.10",
		"ssh_port":       2222,
		"ssh_user":       "gpuops",
		"ssh_auth_type":  "password",
		"ssh_credential": "FAKE-SSH-PASS-SECRET-TEST-ONLY",
	}, true)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("创建自有 SSH 节点失败: %d %s", createRec.Code, createRec.Body.String())
	}
	if strings.Contains(createRec.Body.String(), "FAKE-SSH-PASS-SECRET-TEST-ONLY") {
		t.Fatalf("响应体绝不允许回显 SSH 明文凭据")
	}
	var created NodeOut
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析节点失败: %v", err)
	}
	if !created.HasSSHCredential || created.SourceType != "ssh" || created.SSHPort != 2222 {
		t.Fatalf("SSH 节点字段异常: %+v", created)
	}

	// 更新显存、利用率与温度遥测并核验 vram_percent 精准计算
	patchRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"name":              "自建4090主力节点",
		"vram_used_gb":      18.0,
		"gpu_util_percent":  78.5,
		"gpu_temperature_c": 68.5,
	}, true)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("更新节点失败: %d %s", patchRec.Code, patchRec.Body.String())
	}

	listRec := env.doJSON(t, http.MethodGet, "/api/pool/nodes?source_type=ssh", nil, true)
	if listRec.Code != http.StatusOK {
		t.Fatalf("列表查询失败: %d", listRec.Code)
	}
	var listBody struct {
		Items []NodeOut `json:"items"`
		Stats PoolStats `json:"stats"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("解析列表响应失败: %v", err)
	}
	if len(listBody.Items) != 1 || listBody.Items[0].VRAMPercent != 75.0 {
		t.Fatalf("显存百分比计算不符预期: %+v", listBody.Items)
	}
	if listBody.Items[0].GPUTemperatureC == nil || *listBody.Items[0].GPUTemperatureC != 68.5 {
		t.Fatalf("显卡温度遥测未回传: %+v", listBody.Items[0].GPUTemperatureC)
	}

	// 反向验证：禁止直接删除运行中的计费云端卡
	seedAccountAndColabNode(t, env.store, "acc-del", "node-colab-live", 100.0, 12.35, "2026-12-09T01:00:00Z", "")
	if delBad := env.doJSON(t, http.MethodDelete, "/api/pool/nodes/node-colab-live", nil, true); delBad.Code != http.StatusConflict {
		t.Fatalf("直接删除运行中云端卡应返 409，实际 %d", delBad.Code)
	}

	// 正向删除自有 SSH 节点
	for i := 0; i < 2; i++ {
		res, err := env.svc.StopNode(context.Background(), created.ID, StopNodeRequest{}, "test")
		if err != nil || !strings.Contains(res.Message, "已在站内停用") || env.op.releaseCalls != 0 {
			t.Fatalf("SSH stop should only deactivate the local node: %+v, err=%v", res, err)
		}
	}
	if delOK := env.doJSON(t, http.MethodDelete, "/api/pool/nodes/"+created.ID, nil, true); delOK.Code != http.StatusOK {
		t.Fatalf("删除自有 SSH 节点失败: %d %s", delOK.Code, delOK.Body.String())
	}
}

func TestPoolStopAntiDoubleBillingAndVerification(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	stopTime := baseTime.Add(60 * time.Minute) // 精确运行 1 小时，理论耗电 12.35 CU
	env.svc.SetNowFunc(func() time.Time { return stopTime })

	// 场景 1：会话期间已有谷歌官方同步实扣 12.35 CU -> 停机必须防重扣跳过记账，且同事务级联下线推理部署
	seedAccountAndColabNode(t, env.store, "acc-dedup", "node-dedup", 87.65, 12.35, baseTime.Format(time.RFC3339), "")
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, mode, note, created_at)
		VALUES ('led-sync-1', 'acc-dedup', '账号-acc-dedup', NULL, 'G4-Blackwell-96GB', 60.0, 12.35, 'live',
		        '谷歌官方账单余额同步实扣（2026-12-09）', ?)`,
		baseTime.Add(58*time.Minute).Format("2006-01-02T15:04:05Z"))
	if err != nil {
		t.Fatalf("插入官方同步流水失败: %v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, logs_json, mode, created_at)
		VALUES ('dep-1', 'qwen', '测试模型', 'node-dedup', '云卡', 'running', '["已启动"]', 'live', ?)`,
		baseTime.Format("2006-01-02T15:04:05Z"))
	if err != nil {
		t.Fatalf("插入关联部署失败: %v", err)
	}

	rec1 := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-dedup/stop", map[string]any{"reason": "防重扣演练"}, true)
	if rec1.Code != http.StatusOK {
		t.Fatalf("停机释放失败: %d %s", rec1.Code, rec1.Body.String())
	}
	var res1 StopNodeResult
	_ = json.Unmarshal(rec1.Body.Bytes(), &res1)
	if !res1.DedupSkipped || res1.SettledCU != 0 || res1.AlreadySyncedCU != 12.35 || res1.CascadedDeployments != 1 {
		t.Fatalf("防重扣结算或级联下线不符预期: %+v", res1)
	}
	var balAfter1 float64
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = 'acc-dedup'`).Scan(&balAfter1)
	if balAfter1 != 87.65 {
		t.Fatalf("已全额官方同步的账号绝不可重扣余额，期望 87.65 实际 %.4f", balAfter1)
	}
	var depStatus string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = 'dep-1'`).Scan(&depStatus)
	if depStatus != "stopped" {
		t.Fatalf("关联部署应级联置 stopped，实际 %s", depStatus)
	}

	// 场景 2：会话运行 60m、在 T+40m 官方已同步 8.00 CU -> 停机尾差按「上次官方扣费至今 20m」窗口估算 20/60*12.35=4.1167 CU（不倒扣前 40m 豁免差额）
	seedAccountAndColabNode(t, env.store, "acc-tail", "node-tail", 92.0, 12.35, baseTime.Format(time.RFC3339), "")
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, mode, note, created_at)
		VALUES ('led-sync-2', 'acc-tail', '账号-acc-tail', 'node-tail', 'G4-Blackwell-96GB', 38.0, 8.0, 'live',
		        '谷歌官方账单余额同步实扣（尾差前同步）', ?)`,
		baseTime.Add(40*time.Minute).Format("2006-01-02T15:04:05Z"))

	rec2 := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-tail/stop", map[string]any{}, true)
	if rec2.Code != http.StatusOK {
		t.Fatalf("尾差停机失败: %d %s", rec2.Code, rec2.Body.String())
	}
	var res2 StopNodeResult
	_ = json.Unmarshal(rec2.Body.Bytes(), &res2)
	if res2.DedupSkipped || res2.SettledCU != 4.1167 || res2.AlreadySyncedCU != 8.0 {
		t.Fatalf("尾差结算不准确，期望按上次官方扣费至今 20m 窗口 settled=4.1167 实际 %+v", res2)
	}
	var balAfter2 float64
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = 'acc-tail'`).Scan(&balAfter2)
	if balAfter2 != 87.8833 {
		t.Fatalf("账号余额应精准扣除 4.1167 至 87.8833，实际 %.4f", balAfter2)
	}

	// 场景 3（反向拦截）：加锁节点未传 force=true 严返 409
	seedAccountAndColabNode(t, env.store, "acc-lock", "node-locked", 100.0, 4.82, baseTime.Format(time.RFC3339), "workbench")
	if recLock := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-locked/stop", map[string]any{"force": false}, true); recLock.Code != http.StatusConflict {
		t.Fatalf("锁定节点未强制释放应返 409，实际 %d", recLock.Code)
	}

	// 场景 4（反向拦截）：远端停费二次复核失败（verified_stopped=false）严返 502 且绝不伪标停机
	env.op.releaseVerified = false
	recBadStop := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-locked/stop", map[string]any{"force": true}, true)
	if recBadStop.Code != http.StatusBadGateway {
		t.Fatalf("停费复核未通过应返 502，实际 %d %s", recBadStop.Code, recBadStop.Body.String())
	}
	var stillStatus string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id = 'node-locked'`).Scan(&stillStatus)
	if stillStatus != "running" {
		t.Fatalf("复核未通过不得篡改节点为 stopped，实际 %s", stillStatus)
	}
}

func TestRecheckingUnverifiedReleaseDoesNotSettleAgain(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	started := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	seedAccountAndColabNode(t, env.store, "acc-recheck", "node-recheck", 100, 5, started, "")
	off := false
	env.op.releaseVerified = false
	first, err := env.svc.StopNode(ctx, "node-recheck", StopNodeRequest{EnforceDoubleCheck: &off}, "test")
	if err != nil || first.VerifiedStopped || first.SettledCU <= 0 || !strings.Contains(first.Message, "尚待确认运行时状态") || !strings.Contains(first.Message, "按估算补记") {
		t.Fatalf("unexpected initial release receipt: %+v err=%v", first, err)
	}
	if res := env.doJSON(t, http.MethodDelete, "/api/pool/nodes/node-recheck", nil, true); res.Code != http.StatusConflict {
		t.Fatalf("unverified release must remain available for recheck, deletion returned %d", res.Code)
	}
	var rate float64
	if err := env.store.SQL.QueryRowContext(ctx, "SELECT burn_rate_per_hour FROM accounts WHERE id='acc-recheck'").Scan(&rate); err != nil || rate != 5 {
		t.Fatalf("unverified node omitted from burn rate: %v err=%v", rate, err)
	}
	_, stats, err := env.svc.ListNodes(ctx, "", "")
	if err != nil || stats.ActiveBillingNodes != 1 || stats.TotalBurnRatePerHr != 5 {
		t.Fatalf("unverified billing node missing: %+v err=%v", stats, err)
	}
	env.op.releaseVerified = true
	second, err := env.svc.StopNode(ctx, "node-recheck", StopNodeRequest{}, "test")
	if err != nil || !second.VerifiedStopped || second.SettledCU != 0 || !strings.Contains(second.Message, "运行时已释放") {
		t.Fatalf("confirmation must not repeat billing: %+v err=%v", second, err)
	}
	if err := env.store.SQL.QueryRowContext(ctx, "SELECT burn_rate_per_hour FROM accounts WHERE id='acc-recheck'").Scan(&rate); err != nil || rate != 0 {
		t.Fatalf("verified stop did not clear burn risk: %v err=%v", rate, err)
	}
	var entries int
	if err := env.store.SQL.QueryRow("SELECT COUNT(*) FROM ledger_records WHERE node_id = ?", "node-recheck").Scan(&entries); err != nil || entries != 1 {
		t.Fatalf("ledger entries = %d, err=%v", entries, err)
	}
	// 实机确认释放后记录保留 72 小时对账结算窗（账单流水保留），用户可随时手动清除。
	if !strings.Contains(second.Message, "保留 72 小时") {
		t.Fatalf("实机确认释放应提示保留 72 小时对账记录：%s", second.Message)
	}
	retained, err := env.svc.GetNode(ctx, "node-recheck")
	if err != nil || retained.Status != "stopped" || !retained.VerifiedStopped || !retained.CanClearStoppedGPU {
		t.Fatalf("实机确认释放后应在结算窗内保留已确认停机记录：%+v err=%v", retained, err)
	}
	if cleared, cErr := env.svc.ClearStoppedNodes(ctx, []string{"node-recheck"}, "test"); cErr != nil || cleared.Removed != 1 {
		t.Fatalf("用户主动清除已停机记录应立即生效：%+v err=%v", cleared, cErr)
	}
	if _, err := env.svc.GetNode(ctx, "node-recheck"); err == nil {
		t.Fatal("手动清除后节点记录应被删除")
	}
}

func TestSimulationStopReceipt(t *testing.T) {
	env := newPoolTestEnv(t)
	seedAccountAndColabNode(t, env.store, "acc-sim-stop", "node-sim-stop", 100, 5, time.Now().UTC().Format(time.RFC3339), "")
	if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET mode='simulation' WHERE id='node-sim-stop'"); err != nil {
		t.Fatal(err)
	}
	env.svc.mode = core.ModeSimulation
	res, err := env.svc.StopNode(context.Background(), "node-sim-stop", StopNodeRequest{}, "test")
	if err != nil || !strings.Contains(res.Message, "演练节点") || !strings.Contains(res.Message, "已在站内停用") {
		t.Fatalf("unexpected simulation stop receipt: %+v err=%v", res, err)
	}
	// 停用确认后记录自动删除，再次停机返回"未找到"。
	if _, err := env.svc.GetNode(context.Background(), "node-sim-stop"); err == nil {
		t.Fatal("stopped simulation cloud node should be auto-cleared")
	}
}

func TestOrphanScanReportsOnlyCommittedNodes(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"insert", "BEFORE INSERT ON pool_nodes WHEN NEW.colab_endpoint='remote-bad'"},
		{"burn-rate update", "BEFORE UPDATE OF burn_rate_per_hour ON accounts WHEN EXISTS (SELECT 1 FROM pool_nodes WHERE colab_endpoint='remote-bad')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPoolTestEnv(t)
			ctx := context.Background()
			seedAccountAndColabNode(t, env.store, "acc-orphan", "original-node", 100, 3, time.Now().UTC().Format(time.RFC3339), "")
			if _, err := env.store.SQL.Exec("CREATE TRIGGER reject_orphan " + tc.trigger + " BEGIN SELECT RAISE(ABORT, 'database write rejected'); END"); err != nil {
				t.Fatal(err)
			}
			env.op.orphans["acc-orphan"] = []RemoteAssignment{{ColabEndpoint: "remote-bad", CUPerHour: 8}, {ColabEndpoint: "remote-good", CUPerHour: 4}}
			out, err := env.svc.ScanOrphans(ctx, "test")
			if err != nil || out.OrphansFound != 1 || len(out.Items) != 1 || out.Items[0].ColabEndpoint != "remote-good" || len(out.Errors) != 1 {
				t.Fatalf("partial scan: %+v err=%v", out, err)
			}
			var status string
			var bad, good int
			err = env.store.SQL.QueryRow("SELECT COUNT(*) FILTER (WHERE colab_endpoint='remote-bad'), COUNT(*) FILTER (WHERE colab_endpoint='remote-good') FROM pool_nodes").Scan(&bad, &good)
			if err != nil || bad != 0 || good != 1 {
				t.Fatalf("persisted nodes bad=%d good=%d err=%v", bad, good, err)
			}
			err = env.store.SQL.QueryRow("SELECT status FROM audit_logs WHERE action='pool.orphan_scanned'").Scan(&status)
			if err != nil || status != "warning" {
				t.Fatalf("audit status=%q err=%v", status, err)
			}
		})
	}
}

func TestConcurrentOrphanScansRegisterOnce(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, env.store, "acc-orphan", "original-node", 100, 3, time.Now().UTC().Format(time.RFC3339), "")
	env.op.orphans["acc-orphan"] = []RemoteAssignment{{ColabEndpoint: "remote-concurrent", CUPerHour: 4}}
	const workers = 8
	type scan struct {
		out OrphanScanResult
		err error
	}
	start := make(chan struct{})
	done := make(chan scan, workers)
	for range workers {
		go func() {
			<-start
			out, err := env.svc.ScanOrphans(ctx, "test")
			done <- scan{out, err}
		}()
	}
	close(start)
	reported := 0
	for range workers {
		result := <-done
		if result.err != nil || len(result.out.Errors) != 0 || len(result.out.Items) != result.out.OrphansFound {
			t.Fatalf("unexpected concurrent result: %+v, err=%v", result.out, result.err)
		}
		reported += result.out.OrphansFound
	}
	var count int
	err := env.store.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='remote-concurrent'").Scan(&count)
	if err != nil || count != 1 || reported != 1 {
		t.Fatalf("registered=%d reported=%d err=%v", count, reported, err)
	}
}

func TestOrphanScanReportsFailedAuditAndFullyFailedInspection(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, env.store, "acc-orphan", "original-node", 100, 3, time.Now().UTC().Format(time.RFC3339), "")
	env.op.orphans["acc-orphan"] = []RemoteAssignment{{ColabEndpoint: ""}}
	out, err := env.svc.ScanOrphans(ctx, "test")
	if err != nil || out.OrphansFound != 0 || len(out.Errors) != 1 {
		t.Fatalf("full failure not reported: %+v err=%v", out, err)
	}
	var status string
	err = env.store.SQL.QueryRow("SELECT status FROM audit_logs WHERE action='pool.orphan_scanned'").Scan(&status)
	if err != nil || status != "error" {
		t.Fatalf("full failure audit status=%q err=%v", status, err)
	}
	if _, err := env.store.SQL.Exec("CREATE TRIGGER reject_scan_audit BEFORE INSERT ON audit_logs WHEN NEW.action='pool.orphan_scanned' BEGIN SELECT RAISE(ABORT, 'audit write rejected'); END"); err != nil {
		t.Fatal(err)
	}
	env.op.orphans["acc-orphan"] = []RemoteAssignment{{ColabEndpoint: "remote-good", CUPerHour: 4}}
	out, err = env.svc.ScanOrphans(ctx, "test")
	if err != nil || out.OrphansFound != 1 || len(out.Errors) != 1 || !strings.Contains(out.Errors[0], "审计") {
		t.Fatalf("audit failure or committed node lost: %+v err=%v", out, err)
	}
}

func TestPoolKeepAliveDistLockSessionGoneAndOrphanScan(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	startAt := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	seedAccountAndColabNode(t, env.store, "acc-ka", "node-ka", 100.0, 12.35, startAt.Format("2006-01-02T15:04:05Z"), "")
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, logs_json, mode, created_at)
		VALUES ('dep-ka', 'qwen', '保活测试模型', 'node-ka', '云卡', 'running', '[]', 'live', ?)`,
		startAt.Format("2006-01-02T15:04:05Z"))

	// 反向验证：非法保活周期 30 秒应返 400
	if badKA := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-ka/keep-alive", map[string]any{
		"enabled": true, "interval_seconds": 30,
	}, true); badKA.Code != http.StatusBadRequest {
		t.Fatalf("非法保活周期应返 400，实际 %d", badKA.Code)
	}

	// 正向修改周期为 120 秒
	if okKA := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-ka/keep-alive", map[string]any{
		"enabled": true, "interval_seconds": 120,
	}, true); okKA.Code != http.StatusOK {
		t.Fatalf("设置保活失败: %d %s", okKA.Code, okKA.Body.String())
	}

	// 推进时钟至 5 分钟后，先抢占 DistLock 验证互斥保护生效
	env.svc.SetNowFunc(func() time.Time { return startAt.Add(5 * time.Minute) })
	release, acquired, _ := env.memBus.TryLock(ctx, KeepAliveLockKey, time.Minute)
	if !acquired {
		t.Fatalf("测试获取互斥锁失败")
	}
	if cnt, err := env.svc.RunKeepAliveTick(ctx); err != nil || cnt != 0 {
		t.Fatalf("互斥锁被占用时应跳过执行返回 0，实际 cnt=%d err=%v", cnt, err)
	}
	release()

	// 释放锁后执行心跳：刷新温度与计数 +1
	temp := 54.2
	env.op.keepAliveResult = KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB: 96.0, VRAMUsedGB: 48.0, GPUUtilPercent: 82.0, GPUTemperatureC: &temp,
			DiskTotalGB: 200.0, DiskUsedGB: 60.0,
		},
	}
	if cnt, err := env.svc.RunKeepAliveTick(ctx); err != nil || cnt != 1 {
		t.Fatalf("应执行 1 次保活心跳，实际 cnt=%d err=%v", cnt, err)
	}
	nodeAfter, _ := env.svc.GetNode(ctx, "node-ka")
	if nodeAfter.KeepAliveCount != 1 || nodeAfter.VRAMPercent != 50.0 || nodeAfter.GPUTemperatureC == nil || *nodeAfter.GPUTemperatureC != 54.2 {
		t.Fatalf("保活后遥测与计数未刷新: %+v", nodeAfter)
	}

	// 模拟云端会话回收（SessionGone=true）：自动停机 + 级联下线部署 + 广播事件
	subCh, unsub := env.memBus.Subscribe(ctx, TopicPoolEvents)
	defer unsub()
	env.svc.SetNowFunc(func() time.Time { return startAt.Add(10 * time.Minute) })
	env.op.keepAliveResult = KeepAliveResult{SessionGone: true}
	if cnt, err := env.svc.RunKeepAliveTick(ctx); err != nil || cnt != 1 {
		t.Fatalf("SessionGone 巡检应命中 1 个节点，实际 %d %v", cnt, err)
	}
	// 会话回收后实机节点标记为已确认停机，72 小时对账结算窗内保留护账，超窗后自动清理。
	goneNode, err := env.svc.GetNode(ctx, "node-ka")
	if err != nil || goneNode.Status != "stopped" || !goneNode.VerifiedStopped || goneNode.KeepAliveEnabled {
		t.Fatalf("会话回收后节点应标记为已确认停机并保留 72 小时结算窗: %+v err=%v", goneNode, err)
	}
	// 推进至超过 72 小时结算窗，自动清理应删除该已停机实机记录。
	env.svc.SetNowFunc(func() time.Time { return startAt.Add(10*time.Minute + 72*time.Hour + time.Second) })
	if purged := env.svc.PurgeStoppedCloudNodes(ctx, "keepalive-worker"); purged != 1 {
		t.Fatalf("超过 72 小时结算窗后应自动删除 1 条已停机实机卡，实际 %d", purged)
	}
	if _, err := env.svc.GetNode(ctx, "node-ka"); err == nil {
		t.Fatal("超窗自动清理后节点记录应已删除")
	}
	var depSt string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = 'dep-ka'`).Scan(&depSt)
	if depSt != "stopped" {
		t.Fatalf("会话回收应级联下线部署，实际 %s", depSt)
	}
	select {
	case ev := <-subCh:
		if !strings.Contains(string(ev.Payload), "keep_alive_session_gone") {
			t.Fatalf("事件内容异常: %s", string(ev.Payload))
		}
	case <-time.After(time.Second):
		t.Fatalf("未收到保活失联告警事件广播")
	}

	// 游离卡扫描测试
	env.op.orphans["acc-ka"] = []RemoteAssignment{
		{ColabEndpoint: "m-s-orphan-999", GPUType: "L4-24GB", VRAMTotalGB: 24.0, CUPerHour: 4.82, EndpointURL: "https://orphan.example.test"},
	}
	scanRec := env.doJSON(t, http.MethodPost, "/api/pool/scan-orphans", nil, true)
	if scanRec.Code != http.StatusOK {
		t.Fatalf("游离卡扫描失败: %d %s", scanRec.Code, scanRec.Body.String())
	}
	var scanRes OrphanScanResult
	_ = json.Unmarshal(scanRec.Body.Bytes(), &scanRes)
	if scanRes.ScannedAccounts != 1 || scanRes.OrphansFound != 1 || len(scanRes.Items) != 1 {
		t.Fatalf("游离卡扫描结果不符预期: %+v", scanRes)
	}
}
