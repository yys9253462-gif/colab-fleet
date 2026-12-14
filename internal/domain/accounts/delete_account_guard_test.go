// 本文件验证删除账号前的在用云端显卡防呆拦截逻辑，避免产生无主孤儿卡。
package accounts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

func TestDeleteAccountBlocksActiveCloudNodesAndAllowsClearedAccount(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))

	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-DEL-GUARD-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("删除账号保护测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	doDelete := func(accountID string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/api/accounts/"+accountID, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "带卡测试号", Role: "hybrid",
		Email:     "active-gpu@example.invalid",
		CUBalance: 100.0,
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}

	// 创建一个关联了存储账号引用的计算号，验证显式解除存储关联后方可删除。
	computeAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:            "关联存储的计算号",
		Email:            "compute-linked@example.invalid",
		CUBalance:        50.0,
		StorageAccountID: &acc.ID,
	}, "admin")
	if err != nil {
		t.Fatalf("创建关联计算号失败: %v", err)
	}

	// 写入一张运行中云端显卡。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			colab_endpoint, keep_alive_enabled, keep_alive_interval_seconds, keep_alive_count,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-guard-1', '测试云卡 L4', '', 'colab', ?,
			'L4-24GB', 24.0, 0.0, 100.0, 0.0, 0.0, 2.73, 'running',
			'gpu-l4-guard-1', 1, 300, 0,
			'live', 0, '2026-12-13T10:00:00Z', '2026-12-13T10:00:00Z', '2026-12-13T10:00:00Z'
		)`, acc.ID); err != nil {
		t.Fatalf("写入测试云卡失败: %v", err)
	}

	// 1. 名下有运行中云卡时，必须返回 409 拦截删除并保留账号。
	recRunning := doDelete(acc.ID)
	if recRunning.Code != http.StatusConflict || !strings.Contains(recRunning.Body.String(), "云端显卡") {
		t.Fatalf("运行中云卡未拦截删号: %d %s", recRunning.Code, recRunning.Body.String())
	}

	// 2. 即使标成 stopped 但未通过停机复核（verified_stopped=0），仍须返回 409 拦截。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=0 WHERE id='node-guard-1'`); err != nil {
		t.Fatalf("更新云卡状态失败: %v", err)
	}
	recUnverified := doDelete(acc.ID)
	if recUnverified.Code != http.StatusConflict {
		t.Fatalf("未复核停机云卡未拦截删号: %d %s", recUnverified.Code, recUnverified.Body.String())
	}

	// 3. 核实停机后（status='stopped', verified_stopped=1），有存储引用仍需显式解除。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='node-guard-1'`); err != nil {
		t.Fatalf("更新云卡已复核状态失败: %v", err)
	}
	if r := doDelete(acc.ID); r.Code != http.StatusConflict {
		t.Fatal("仍有存储引用时不应删除")
	}
	if _, err := store.SQL.Exec("UPDATE accounts SET storage_account_id=NULL WHERE id=?", computeAcc.ID); err != nil {
		t.Fatal(err)
	}
	recOK := doDelete(acc.ID)
	if recOK.Code != http.StatusOK {
		t.Fatalf("已释放停机后仍无法删除账号: %d %s", recOK.Code, recOK.Body.String())
	}
	var remaining int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE id=?`, acc.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("账号未删除: count=%d err=%v", remaining, err)
	}
	var storageVal string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(storage_account_id, '') FROM accounts WHERE id=?`, computeAcc.ID).Scan(&storageVal); err != nil || storageVal != "" {
		t.Fatalf("删除存储账号后未清空其他账号的悬空 storage_account_id 引用: value=%q err=%v", storageVal, err)
	}
}
