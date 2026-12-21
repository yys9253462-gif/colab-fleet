// 本文件验证阶段二账本与系统治理修复：审计模糊检索、余额剔除过期批次与调整项、CSV 导出防公式注入、历史清理、Webhook 真实投递与防内网 SSRF、以及系统就绪体检。
package ledger

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPhase2AuditFuzzySearchCSVExportPruneAndPreflight(t *testing.T) {
	env := newLedgerTestEnv(t)
	MountCSVExport(env.router, env.svc, env.authSvc)
	env.svc.SetLockoutCounter(func() int { return 2 })

	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })

	nowISO := fixedNow.Format("2006-01-02T15:04:05Z")
	oldISO := fixedNow.AddDate(0, 0, -45).Format("2006-01-02T15:04:05Z")
	soonExp := fixedNow.AddDate(0, 0, 5).Format("2006-01-02T15:04:05Z")
	pastExp := fixedNow.AddDate(0, 0, -2).Format("2006-01-02T15:04:05Z")

	// 1. 造账号与算力批次（包含 1 个 5 天后临期 80 CU 批次 + 1 个已过期 200 CU 批次）
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-p2', '=SUM(A1:A2)', 'p2@example.invalid', 'pro_plus', 'compute', 'active', 280.0, 280.0, ?, ?)`, nowISO, nowISO); err != nil {
		t.Fatalf("造测试账号失败: %v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
		('bat-soon', 'acc-p2', 80.0, 80.0, ?, ?, '临期包', 1),
		('bat-past', 'acc-p2', 200.0, 200.0, ?, ?, '已过期包', 1)`,
		nowISO, soonExp, oldISO, pastExp); err != nil {
		t.Fatalf("造算力批次失败: %v", err)
	}

	// 2. 造账本记录：1 条近期正常消费 + 1 条 45 天前旧消费 + 1 条余额核减调整（cu_consumed=0, balance_adjustment_cu=-100）
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
		('lr-new', 'acc-p2', '=SUM(A1:A2)', 'n1', 'G4-96GB', 60, 12.35, 0, 'live', '+CMD("calc")', ?),
		('lr-old', 'acc-p2', '历史号', 'n2', 'L4-24GB', 30, 2.41, 0, 'live', '过期可清理记录', ?),
		('lr-adj', 'acc-p2', '余额调整', NULL, '', 0, 0, -100.0, 'live', '官方核减', ?)`,
		nowISO, oldISO, nowISO); err != nil {
		t.Fatalf("造账本流水失败: %v", err)
	}

	// 3. 造审计日志（包含登录失败事件，用于检验模糊搜索与体检失败登录统计）
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, created_at) VALUES
		('au-1', 'anonymous', 'auth.login_failed', '203.0.113.8', 'warning', '管理员口令错误', ?),
		('au-2', 'admin', 'settings.updated', 'system_settings', 'ok', '修改系统参数', ?)`,
		nowISO, nowISO); err != nil {
		t.Fatalf("造审计日志失败: %v", err)
	}

	// 验证 A：GetSummary 余额必须剔除已过期批次（仅剩 80.0，不是 280.0），且总消耗=12.35+2.41=14.76（排除余额调整项）
	sum, err := env.svc.GetSummary(ctx, "live", 30)
	if err != nil {
		t.Fatalf("GetSummary 失败: %v", err)
	}
	if sum.TotalCUBalance != 80.0 {
		t.Fatalf("全池余额未剔除已过期批次，预期 80.0 实际 %.2f", sum.TotalCUBalance)
	}
	if sum.TotalConsumedCU != 14.76 || sum.TodayConsumedCU != 12.35 {
		t.Fatalf("账单总耗/今日已耗异常，预期 total=14.76 today=12.35 实际 total=%.2f today=%.2f", sum.TotalConsumedCU, sum.TodayConsumedCU)
	}

	// 验证 B：同时匹配夹具初始化成功与模拟登录失败记录，不依赖两条记录的时间顺序。
	audits, total, err := env.svc.ListAuditLogs(ctx, "AUTH", "", "", 0, 20, 0)
	matched := map[string]bool{}
	for _, entry := range audits {
		matched[entry.Action] = true
	}
	if err != nil || total != 2 || len(audits) != 2 || !matched["auth.login_failed"] || !matched["auth.setup"] {
		t.Fatalf("审计 action 模糊检索失败: total=%d audits=%+v err=%v", total, audits, err)
	}

	// 验证 C：CSV 导出必须含 UTF-8 BOM，且防表格公式注入（=SUM / +CMD 加前导单引号）
	csvRec := env.doJSON(t, http.MethodGet, "/api/ledger/export.csv?mode=live&days=30", nil, true)
	if csvRec.Code != http.StatusOK {
		t.Fatalf("导出 CSV 失败: %d %s", csvRec.Code, csvRec.Body.String())
	}
	csvRaw := csvRec.Body.Bytes()
	if len(csvRaw) < 3 || csvRaw[0] != 0xEF || csvRaw[1] != 0xBB || csvRaw[2] != 0xBF {
		t.Fatal("导出 CSV 缺少 UTF-8 BOM 头（Excel 打开会中文乱码）")
	}
	csvText := string(csvRaw[3:])
	if !strings.Contains(csvText, "'=SUM(A1:A2)") || !strings.Contains(csvText, "'+CMD") {
		t.Fatalf("CSV 未对表格公式危险前缀转义，输出：\n%s", csvText)
	}

	// 验证 D：清理 30 天前历史账单，精准删除 lr-old 共 1 条，保留 lr-new 与 lr-adj
	pruneRec := env.doJSON(t, http.MethodPost, "/api/ledger/records/prune", map[string]any{
		"older_than_days": 30,
		"mode":            "live",
	}, true)
	if pruneRec.Code != http.StatusOK {
		t.Fatalf("清理历史账单失败: %d %s", pruneRec.Code, pruneRec.Body.String())
	}
	var pruneOut struct {
		DeletedCount int64 `json:"deleted_count"`
	}
	_ = json.Unmarshal(pruneRec.Body.Bytes(), &pruneOut)
	if pruneOut.DeletedCount != 1 {
		t.Fatalf("清理 30 天前账单预期删除 1 条，实际 %d", pruneOut.DeletedCount)
	}

	// 验证 E：GET /api/system/preflight 汇总就绪评分、临期 80 CU、失败登录 1 次、锁定来源 2 个与表行数
	pfRec := env.doJSON(t, http.MethodGet, "/api/system/preflight", nil, true)
	if pfRec.Code != http.StatusOK {
		t.Fatalf("系统就绪体检失败: %d %s", pfRec.Code, pfRec.Body.String())
	}
	var pf PreflightReportOut
	_ = json.Unmarshal(pfRec.Body.Bytes(), &pf)
	if pf.ReadyScore <= 0 || pf.ReadyScore > 100 || len(pf.Checks) < 6 {
		t.Fatalf("系统就绪评分或检查项异常: score=%d checks=%d", pf.ReadyScore, len(pf.Checks))
	}
	if pf.ExpiringSoonCU != 80.0 || pf.ExpiringAccountsCount != 1 {
		t.Fatalf("14 天临期预警统计错误: cu=%.2f accounts=%d", pf.ExpiringSoonCU, pf.ExpiringAccountsCount)
	}
	if pf.RecentFailedLogins != 1 || pf.LockedSourcesCount != 2 {
		t.Fatalf("安全告警统计错误: failed=%d lockouts=%d", pf.RecentFailedLogins, pf.LockedSourcesCount)
	}
	if pf.TableCounts["accounts"] != 1 {
		t.Fatalf("表行数统计异常: %+v", pf.TableCounts)
	}
}

func TestPhase2WebhookTestDeliveryAndSSRFBlocking(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()

	var hitCount atomic.Int32
	var lastPayload string
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		b, _ := io.ReadAll(r.Body)
		lastPayload = string(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer hookSrv.Close()

	// 1. 反向安全验证：默认严禁向本机回环地址投递 Webhook（防内网 SSRF）
	blockRec := env.doJSON(t, http.MethodPost, "/api/settings/webhooks/test", map[string]any{
		"name":    "恶意内网探测",
		"channel": "generic",
		"url":     hookSrv.URL + "/internal",
	}, true)
	if blockRec.Code != http.StatusBadRequest {
		t.Fatalf("默认状态必须拒绝本机回环 Webhook 地址以防 SSRF，实际 %d %s", blockRec.Code, blockRec.Body.String())
	}
	if hitCount.Load() != 0 {
		t.Fatal("被 SSRF 拦截的请求绝不应实际打到本机监听端口")
	}

	// 2. 开启离线单测放行开关后，先加密保存通道再通过通道 ID 让服务端自行解密投递
	env.svc.SetAllowPrivateWebhooksForTest(true)
	hooks := []WebhookItem{{
		ID:      "wh-feishu-1",
		Name:    "飞书运维群",
		Channel: "feishu",
		URL:     hookSrv.URL + "/open-apis/bot/v2/hook/FAKE-TOKEN-TEST-ONLY",
		Enabled: true,
		Events:  []string{"billing.low_balance"},
	}}
	_, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{
		Webhooks: &hooks,
	}, "admin")
	if err != nil {
		t.Fatalf("保存加密告警通道失败: %v", err)
	}

	okRec := env.doJSON(t, http.MethodPost, "/api/settings/webhooks/test", map[string]any{
		"id": "wh-feishu-1",
	}, true)
	if okRec.Code != http.StatusOK {
		t.Fatalf("按已托管通道 ID 实测 Webhook 失败: %d %s", okRec.Code, okRec.Body.String())
	}
	var out WebhookTestResult
	_ = json.Unmarshal(okRec.Body.Bytes(), &out)
	if !out.OK || out.StatusCode != 200 || hitCount.Load() != 1 {
		t.Fatalf("Webhook 实测回执异常: %+v hits=%d", out, hitCount.Load())
	}
	if !strings.Contains(lastPayload, `"msg_type":"text"`) {
		t.Fatalf("飞书通道载荷格式不正确: %s", lastPayload)
	}

	// 3. DispatchAlert 事件路由广播：订阅匹配的事件触发投递，未订阅的事件静默跳过
	env.svc.DispatchAlert(ctx, "unrelated.event", "无关事件", "不应投递")
	if hitCount.Load() != 1 {
		t.Fatalf("未订阅事件不应触发告警投递，当前命中 %d", hitCount.Load())
	}
	env.svc.DispatchAlert(ctx, "billing.low_balance", "余额不足预警", "当前池余额告急")
	if hitCount.Load() != 2 {
		t.Fatalf("已订阅事件应触发真实投递，当前命中 %d", hitCount.Load())
	}
}

func TestR1PreflightMicroCacheAndFreshBypass(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")

	// 1. 首次访问 /api/system/preflight：账号数为 0，写入 5 秒微缓存。
	r1 := env.doJSON(t, http.MethodGet, "/api/system/preflight", nil, true)
	if r1.Code != http.StatusOK {
		t.Fatalf("首次 preflight 失败: %d %s", r1.Code, r1.Body.String())
	}
	var pf1 PreflightReportOut
	_ = json.Unmarshal(r1.Body.Bytes(), &pf1)
	if pf1.TableCounts["accounts"] != 0 {
		t.Fatalf("初始账号行数应为 0，实际 %d", pf1.TableCounts["accounts"])
	}

	// 2. 向数据库插入 1 个新账号，5 秒内再次普通访问应命中微缓存（仍返 0）。
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-cache-1', '缓存校验号', 'cache@example.invalid', 'pro', 'compute', 'active', 50, 50, ?, ?)`, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入账号失败: %v", err)
	}
	r2 := env.doJSON(t, http.MethodGet, "/api/system/preflight", nil, true)
	var pf2 PreflightReportOut
	_ = json.Unmarshal(r2.Body.Bytes(), &pf2)
	if pf2.TableCounts["accounts"] != 0 {
		t.Fatalf("5 秒微缓存窗口内未命中缓存，实际 accounts=%d", pf2.TableCounts["accounts"])
	}

	// 3. 携带 ?fresh=1 强刷必须绕过缓存，立刻看到最新 accounts=1。
	r3 := env.doJSON(t, http.MethodGet, "/api/system/preflight?fresh=1", nil, true)
	if r3.Code != http.StatusOK {
		t.Fatalf("带 fresh=1 强刷 preflight 失败: %d %s", r3.Code, r3.Body.String())
	}
	var pf3 PreflightReportOut
	_ = json.Unmarshal(r3.Body.Bytes(), &pf3)
	if pf3.TableCounts["accounts"] != 1 {
		t.Fatalf("?fresh=1 未强刷出最新账号计数，预期 1 实际 %d", pf3.TableCounts["accounts"])
	}
}
