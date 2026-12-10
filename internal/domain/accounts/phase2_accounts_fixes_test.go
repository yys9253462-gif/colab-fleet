// 本文件验证阶段二账号域核心修复：删除算力批次重算余额、单号/全池解除冷却、清空专属代理以及动态对账周期热生效。
package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

func TestPhase2BatchDeleteClearCooldownClearProxyAndDynamicInterval(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))

	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-ACC-PHASE2-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("账号阶段二测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			buf = bytes.NewReader(raw)
		} else {
			buf = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, buf)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. 创建带专属代理与初始 100 CU 的账号，再额外补录 1 笔 50 CU 批次
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "阶段二测试号",
		Email:     "phase2-acc@example.invalid",
		CUBalance: 100.0,
		ProxyURL:  strPtr("http://user:FAKE-PROXY-PASS-TEST-ONLY@198.51.100.2:8080"),
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}
	if acc.ProxyURLMasked == nil || *acc.ProxyURLMasked == "" {
		t.Fatal("创建带代理账号后 ProxyURLMasked 应非空")
	}

	b2, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 50.0, Note: "误录批次"}, "admin")
	if err != nil {
		t.Fatalf("补录第二批次失败: %v", err)
	}

	// 2. 删除错误补录的第二批次 -> 余额精准回落到 100.0
	delRec := doJSON(http.MethodDelete, "/api/accounts/"+acc.ID+"/batches/"+b2.ID, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("删除批次失败: %d %s", delRec.Code, delRec.Body.String())
	}
	var delOut struct {
		OK            bool    `json:"ok"`
		ActiveBalance float64 `json:"active_balance"`
	}
	_ = json.Unmarshal(delRec.Body.Bytes(), &delOut)
	if !delOut.OK || delOut.ActiveBalance != 100.0 {
		t.Fatalf("删批次后重算余额异常: %+v", delOut)
	}

	// 反向验证：删除不存在的批次必须返回 404
	delMissing := doJSON(http.MethodDelete, "/api/accounts/"+acc.ID+"/batches/non-existent-batch", nil)
	if delMissing.Code != http.StatusNotFound {
		t.Fatalf("删不存在批次应返 404，实际 %d", delMissing.Code)
	}

	// 删除仅剩的第一批次 -> 余额安全归零
	batches, err := svc.ListBatches(ctx, acc.ID)
	if err != nil || len(batches.Items) != 1 {
		t.Fatalf("剩余批次数量异常: %+v err=%v", batches, err)
	}
	delLast := doJSON(http.MethodDelete, "/api/accounts/"+acc.ID+"/batches/"+batches.Items[0].ID, nil)
	if delLast.Code != http.StatusOK {
		t.Fatalf("删空全部批次失败: %d %s", delLast.Code, delLast.Body.String())
	}
	_ = json.Unmarshal(delLast.Body.Bytes(), &delOut)
	if delOut.ActiveBalance != 0 {
		t.Fatalf("删空全部批次后余额应归零，实际 %.2f", delOut.ActiveBalance)
	}

	// 3. 测试 clear_proxy: true 与 proxy_url: "" 两种方式清空专属代理
	clearRec := doJSON(http.MethodPatch, "/api/accounts/"+acc.ID, map[string]any{"clear_proxy": true})
	if clearRec.Code != http.StatusOK {
		t.Fatalf("clear_proxy 清空代理失败: %d %s", clearRec.Code, clearRec.Body.String())
	}
	var afterClear AccountOut
	_ = json.Unmarshal(clearRec.Body.Bytes(), &afterClear)
	if afterClear.ProxyURLMasked != nil && *afterClear.ProxyURLMasked != "" {
		t.Fatalf("clear_proxy=true 后 ProxyURLMasked 仍非空: %v", *afterClear.ProxyURLMasked)
	}

	// 重新写入代理，再通过传空串 proxy_url:"" 清空
	_, err = svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{ProxyURL: strPtr("socks5://198.51.100.3:1080")}, "admin")
	if err != nil {
		t.Fatalf("重新绑定代理失败: %v", err)
	}
	emptyRec := doJSON(http.MethodPatch, "/api/accounts/"+acc.ID, map[string]any{"proxy_url": ""})
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("空串清空代理失败: %d %s", emptyRec.Code, emptyRec.Body.String())
	}
	afterClear = AccountOut{}
	_ = json.Unmarshal(emptyRec.Body.Bytes(), &afterClear)
	if afterClear.ProxyURLMasked != nil && *afterClear.ProxyURLMasked != "" {
		t.Fatalf("传空 proxy_url 后 ProxyURLMasked 仍非空: %v", *afterClear.ProxyURLMasked)
	}

	// 4. 测试单号解除冷却与全池一键解除冷却
	acc2, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "冷却二号", Email: "cool2@example.invalid"}, "admin")
	if err != nil {
		t.Fatalf("创建第二个测试账号失败: %v", err)
	}
	futureISO := formatISOUTC(fixedNow.Add(30 * time.Minute))
	_, _ = store.SQL.ExecContext(ctx, `UPDATE accounts SET cooldown_until = ? WHERE id IN (?, ?)`, futureISO, acc.ID, acc2.ID)

	// 单号解冷却
	c1 := doJSON(http.MethodPost, "/api/accounts/"+acc.ID+"/clear-cooldown", nil)
	if c1.Code != http.StatusOK {
		t.Fatalf("单号解除冷却失败: %d %s", c1.Code, c1.Body.String())
	}
	got1, _ := svc.GetAccount(ctx, acc.ID)
	if got1.CooldownUntil != nil {
		t.Fatalf("单号解除冷却后 cooldown_until 仍非空: %v", *got1.CooldownUntil)
	}
	// 反向验证：解不存在账号返 404
	c404 := doJSON(http.MethodPost, "/api/accounts/acc-missing/clear-cooldown", nil)
	if c404.Code != http.StatusNotFound {
		t.Fatalf("解除不存在账号冷却应返 404，实际 %d", c404.Code)
	}

	// 全池解冷却（应精确命中剩余的 acc2 共 1 个账号）
	cAll := doJSON(http.MethodPost, "/api/accounts/clear-all-cooldowns", nil)
	if cAll.Code != http.StatusOK {
		t.Fatalf("全池解除冷却失败: %d %s", cAll.Code, cAll.Body.String())
	}
	var cAllOut struct {
		ClearedCount int64 `json:"cleared_count"`
	}
	_ = json.Unmarshal(cAll.Body.Bytes(), &cAllOut)
	if cAllOut.ClearedCount != 1 {
		t.Fatalf("全池解除冷却数量异常，预期 1 实际 %d", cAllOut.ClearedCount)
	}

	// 5. 动态账单对账周期从 system_settings 热生效
	_, _ = store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('billing_reconcile_interval_seconds', '180', ?)`, formatISOUTC(fixedNow))
	if iv := svc.resolveReconcileInterval(ctx); iv != 180*time.Second {
		t.Fatalf("动态对账周期未从 system_settings 生效，预期 180s 实际 %v", iv)
	}
	// 越界保护：非法过小值（如 10 秒）必须安全忽略并回退默认周期
	_, _ = store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('billing_reconcile_interval_seconds', '10', ?)`, formatISOUTC(fixedNow))
	if iv := svc.resolveReconcileInterval(ctx); iv != DefaultBillingReconcileInterval {
		t.Fatalf("非法对账周期应安全回退默认周期 %v，实际 %v", DefaultBillingReconcileInterval, iv)
	}

	// 6. 第 1 轮性能与止漏验证：批量预取 ListAccounts 多账号装配准确 + 删号/更新触发 onAccountMutated 回调
	var mutatedIDs []string
	svc.SetOnAccountMutated(func(id string) { mutatedIDs = append(mutatedIDs, id) })
	acc3, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "批量装配号", Email: "batch3@example.invalid", CUBalance: 42.5}, "admin")
	if err != nil {
		t.Fatalf("创建第三账号失败: %v", err)
	}
	summary, err := svc.ListAccounts(ctx)
	if err != nil || len(summary.Items) < 3 {
		t.Fatalf("ListAccounts 批量装配失败: summary=%+v err=%v", summary, err)
	}
	foundAcc3 := false
	for _, it := range summary.Items {
		if it.ID == acc3.ID && it.CUBalance == 42.5 && len(it.Batches) == 1 {
			foundAcc3 = true
		}
	}
	if !foundAcc3 {
		t.Fatalf("批量预取未正确装配账号批次与余额: %+v", summary.Items)
	}
	if err := svc.DeleteAccount(ctx, acc3.ID, "admin"); err != nil {
		t.Fatalf("删除第三账号失败: %v", err)
	}
	if len(mutatedIDs) != 1 || mutatedIDs[0] != acc3.ID {
		t.Fatalf("删除账号未触发 onAccountMutated 回调: %v", mutatedIDs)
	}
}

func strPtr(s string) *string { return &s }
