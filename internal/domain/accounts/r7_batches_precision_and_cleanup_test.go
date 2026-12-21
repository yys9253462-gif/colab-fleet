// 本文件为第 7 轮收官专项单测：覆盖 90 天算力批次防呆上限、幽灵零批拦截、清理过期批路由、观测余额同步校准、回调钩子与微余额防抹零。
package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

// TestR7BatchValidationCleanupObservedCalibrationAndCallback 验证 0.00001/1e9 拦截、删除校准、一键清理过期批与变更回调。
func TestR7BatchValidationCleanupObservedCalibrationAndCallback(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))
	authSvc := auth.NewService(store, 24)
	ctx := context.Background()

	adminToken, _, err := authSvc.SetupAdmin(ctx, "FAKE-R7-ACC-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化测试管理员口令失败：%v", err)
	}

	var cbHits atomic.Int32
	svc.SetOnBatchesChanged(func() { cbHits.Add(1) })

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("第7轮算力批次单测", "2.0.0-test"))
	RegisterRoutes(api, svc, authSvc)

	doReq := func(method, path string, body any, token string) *httptest.ResponseRecorder {
		var reader *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		} else {
			reader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "R7-批次测试号",
		Email:     "r7batch@example.invalid",
		Tier:      "pro",
		Role:      "compute",
		CUBalance: 0,
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败：%v", err)
	}

	// 1. 0.00001 经 round4 会截零，必须严返 400 禁止写入幽灵空批次
	recTiny := doReq(http.MethodPost, "/api/accounts/"+acc.ID+"/batches", map[string]any{
		"granted_cu": 0.00001,
		"valid_days": 90,
	}, adminToken)
	if recTiny.Code != http.StatusBadRequest {
		t.Fatalf("0.00001 幽灵空批次必须被 400 拦截，实际=%d body=%s", recTiny.Code, recTiny.Body.String())
	}

	// 2. 1e9 超过 1,000,000 合理上限，必须严返 400
	recHuge := doReq(http.MethodPost, "/api/accounts/"+acc.ID+"/batches", map[string]any{
		"granted_cu": 1e9,
		"valid_days": 90,
	}, adminToken)
	if recHuge.Code != http.StatusBadRequest {
		t.Fatalf("1e9 荒诞超限批次必须被 400 拦截，实际=%d body=%s", recHuge.Code, recHuge.Body.String())
	}

	// 3. 合法小数批次正常入库，并验证触发变更回调与 UTC RFC3339 格式
	recValid := doReq(http.MethodPost, "/api/accounts/"+acc.ID+"/batches", map[string]any{
		"granted_cu": 10.1234,
		"valid_days": 30,
		"note":       "有效批甲",
	}, adminToken)
	if recValid.Code != http.StatusOK {
		t.Fatalf("合法批次创建失败：%d %s", recValid.Code, recValid.Body.String())
	}
	var added CUBatchOut
	_ = json.Unmarshal(recValid.Body.Bytes(), &added)
	if added.GrantedCU != 10.1234 || !strings.HasSuffix(added.ExpiresAt, "Z") || !strings.Contains(added.ExpiresAt, "T") {
		t.Fatalf("新批金额或时间戳格式异常：%+v", added)
	}
	if cbHits.Load() < 1 {
		t.Fatalf("新增批次成功后必须触发 SetOnBatchesChanged 回调")
	}

	// 再追加一笔将被删除的批次，并预设观测基准余额检验 DeleteBatch 不改写 last_cu_observed_balance 且累计授信无浮尾误差
	added2, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 0.2, ValidDays: 30, Note: "误录批乙"}, "admin")
	if err != nil {
		t.Fatalf("追加第二笔批次失败：%v", err)
	}
	nowISO := formatISOUTC(fixedNow)
	_, _ = store.SQL.ExecContext(ctx, `UPDATE accounts SET last_cu_observed_at = ?, last_cu_observed_balance = 10.3234 WHERE id = ?`, nowISO, acc.ID)

	balAfterDel, err := svc.DeleteBatch(ctx, acc.ID, added2.ID, "admin")
	if err != nil {
		t.Fatalf("删除批次失败：%v", err)
	}
	if balAfterDel != 10.1234 {
		t.Fatalf("删批后有效余额期望 10.1234，实际=%.6f", balAfterDel)
	}
	var obsBal, totalGranted float64
	_ = store.SQL.QueryRowContext(ctx, `SELECT last_cu_observed_balance, cu_total_granted FROM accounts WHERE id = ?`, acc.ID).Scan(&obsBal, &totalGranted)
	// 官方观测基准只由官方同步写入，删批不得改写（P1 A04）。
	if obsBal != 10.3234 || totalGranted != 10.1234 {
		t.Fatalf("删批后应保留官方观测基准且 cu_total_granted 按 round4 校准：obs=%.6f total=%.6f", obsBal, totalGranted)
	}

	// 4. 注入 1 笔非标准空格时间戳已过期残批 + 1 笔剩余为 0 的已耗尽批 + 1 笔非标准空格时间戳未过期有效批，
	// 调用 DELETE /api/accounts/{id}/batches/expired 检验仅删过期/已耗尽两笔、完好保留有效批并规范化时间戳！
	pastSpace := fixedNow.Add(-2 * time.Hour).Format("2006-01-02 15:04:05")
	futureSpace := fixedNow.Add(48 * time.Hour).Format("2006-01-02 15:04:05")
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
			('batch-r7-expired', ?, 50.0, 25.0, ?, ?, '已过期残批', 1),
			('batch-r7-zero', ?, 20.0, 0.0, ?, ?, '已耗尽批', 1),
			('batch-r7-space-active', ?, 5.0, 5.0, ?, ?, '历史空格格式有效批', 1)
	`, acc.ID, nowISO, pastSpace, acc.ID, nowISO, futureSpace, acc.ID, nowISO, futureSpace)
	if err != nil {
		t.Fatalf("插入混合测试批次失败：%v", err)
	}

	// 未鉴权必须返回 401
	if recUnauth := doReq(http.MethodDelete, "/api/accounts/"+acc.ID+"/batches/expired", nil, ""); recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("未鉴权清理过期批次必须返回 401，实际=%d", recUnauth.Code)
	}

	beforeCleanCB := cbHits.Load()
	recClean := doReq(http.MethodDelete, "/api/accounts/"+acc.ID+"/batches/expired", nil, adminToken)
	if recClean.Code != http.StatusOK {
		t.Fatalf("清理过期批次接口失败：%d %s", recClean.Code, recClean.Body.String())
	}
	var cleanOut struct {
		Deleted   int    `json:"deleted"`
		AccountID string `json:"account_id"`
	}
	_ = json.Unmarshal(recClean.Body.Bytes(), &cleanOut)
	if cleanOut.Deleted != 2 || cleanOut.AccountID != acc.ID {
		t.Fatalf("一键清理期望删除 2 笔（已过期+已耗尽），实际=%+v", cleanOut)
	}
	if cbHits.Load() <= beforeCleanCB {
		t.Fatalf("清理过期批次后必须触发 SetOnBatchesChanged 回调")
	}

	// 验证有效批次均完好保留且历史空格时间戳已自动规范为 YYYY-MM-DDTHH:MM:SSZ
	summary, err := svc.ListBatches(ctx, acc.ID)
	if err != nil {
		t.Fatalf("查询清理后批次失败：%v", err)
	}
	if len(summary.Items) != 2 || summary.ActiveBalance != 15.1234 {
		t.Fatalf("清理后应保留 2 笔有效批次（总余额 15.1234），实际 len=%d bal=%.4f", len(summary.Items), summary.ActiveBalance)
	}
	var normExp string
	_ = store.SQL.QueryRowContext(ctx, `SELECT expires_at FROM cu_batches WHERE id = 'batch-r7-space-active'`).Scan(&normExp)
	if !strings.Contains(normExp, "T") || !strings.HasSuffix(normExp, "Z") {
		t.Fatalf("非标准空格时间戳未被规范化为 RFC3339 UTC：%q", normExp)
	}
}

// TestR7TinyBalance0001NotRoundedToZeroOrExhausted 验证 0.001 CU 合法微余额不被提前 round2 抹零或误判已耗尽。
func TestR7TinyBalance0001NotRoundedToZeroOrExhausted(t *testing.T) {
	fixedNow := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))
	ctx := context.Background()
	nowISO := formatISOUTC(fixedNow)

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "微余额测试号",
		Email:     "tiny0001@example.invalid",
		Tier:      "pro",
		Role:      "compute",
		CUBalance: 0.001,
	}, "admin")
	if err != nil {
		t.Fatalf("创建微余额账号失败：%v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, account_id, source_type, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-tiny-burn', '活跃G4', ?, 'colab', 'L4-24GB', 6.5, 'running', 'live', ?, ?, ?)
	`, acc.ID, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入活跃计费卡失败：%v", err)
	}

	list, err := svc.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("查询账号列表失败：%v", err)
	}
	if list.TotalCUBalance != 0.001 || list.UsableCUBalance != 0.001 {
		t.Fatalf("0.001 CU 微余额不得被抹零，期望 0.001，实际 total=%.6f usable=%.6f", list.TotalCUBalance, list.UsableCUBalance)
	}
	if list.PoolRunwayHoursAtCurrentBurn == nil || *list.PoolRunwayHoursAtCurrentBurn <= 0 {
		t.Fatalf("0.001 CU 挂卡 6.5 CU/h 的预计续航不得被抹成 0，实际=%+v", list.PoolRunwayHoursAtCurrentBurn)
	}
	if strings.Contains(list.BurnForecastText, "已耗尽") {
		t.Fatalf("0.001 CU 合法正余额绝不得误报「已耗尽」，实际文案=%q", list.BurnForecastText)
	}
	if !strings.Contains(list.BurnForecastText, "不足 0.1 小时") {
		t.Fatalf("微余额短续航应准确提示不足 0.1 小时，实际文案=%q", list.BurnForecastText)
	}
}
