package accounts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M1503SyncErrorsAndLastErrorStripAndSanitizeDBDetails 验证 S55-P1-21（M15-03/X8-02）：
//  1. recordIncompleteInventory 底层写库失败不得经 errors.Join 混入业务返回错误；
//  2. 批量同步响应 SyncAllItem.Error 与持久化 accounts.last_error 必须统一剥离复核写库尾注，
//     并对纯内部数据库错误走 core.HumanizeInternalError 脱敏，绝不向前端泄露 SQLITE_BUSY/pq: 等底层报错。
func TestS55M1503SyncErrorsAndLastErrorStripAndSanitizeDBDetails(t *testing.T) {
	forbiddenTokens := []string{
		"记录实例复核结果失败",
		"SQLITE_BUSY",
		"database is locked",
		"pq: relation",
		"sqlite3:",
	}
	assertNoLeak := func(t *testing.T, label, msg string) {
		t.Helper()
		for _, tok := range forbiddenTokens {
			if strings.Contains(msg, tok) {
				t.Fatalf("%s 泄露底层数据库报错片段 %q：%q", label, tok, msg)
			}
		}
	}

	t.Run("源头与单号同步及last_error均不泄露实例复核写库底层报错", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
		provider := &entitlementProvider{
			get: func() (*colab.CCUInfo, error) {
				return &colab.CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 2.0, AssignmentsCount: 1}, nil
			},
		}
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1503-single", Email: "m1503-single@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1503A-TEST-ONLY",
				"expires_at":   now.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 注入触发器模拟 pool.RecordInventoryCheck 写 inventory_observation 时遭遇底层 SQLITE_BUSY 锁错误。
		if _, err := store.SQL.ExecContext(ctx, `
			CREATE TRIGGER trig_m1503_inv_fail
			BEFORE UPDATE OF inventory_observation ON accounts
			WHEN NEW.inventory_observation IS NOT NULL AND NEW.inventory_observation <> ''
			BEGIN
				SELECT RAISE(FAIL, 'SQLITE_BUSY: database is locked');
			END`); err != nil {
			t.Fatal(err)
		}

		_, syncErr := svc.SyncAccount(ctx, acc.ID, "admin")
		if syncErr == nil {
			t.Fatal("未定位计费会话应返回同步失败错误")
		}
		assertNoLeak(t, "SyncAccount 返回错误", syncErr.Error())
		if !isIncompleteInventoryConflict(syncErr.Error()) {
			t.Fatalf("应保留未定位计费会话业务错误，实际：%v", syncErr)
		}

		gotAcc, err := svc.GetAccount(ctx, acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotAcc.LastError == nil || !isIncompleteInventoryConflict(*gotAcc.LastError) {
			t.Fatalf("单号同步失败应落盘可读未定位会话业务错误，实际：%v", gotAcc.LastError)
		}
		assertNoLeak(t, "GET /api/accounts/{id} 的 last_error", *gotAcc.LastError)
	})

	t.Run("批量同步响应与last_error剥离写库尾注且对纯内部数据库错脱敏", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
		var callCount int
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) {
				callCount++
				return &hookColabClient{
					getCCU: func(context.Context) (*colab.CCUInfo, error) {
						return nil, errors.New(`pq: relation "pool_nodes" locked (SQLITE_BUSY: database is locked)`)
					},
					list: func(context.Context) ([]colab.ListedAssignment, error) { return nil, nil },
				}, nil
			}),
		)
		accDBErr, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1503-batch-dberr", Email: "m1503-dberr@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1503B-TEST-ONLY",
				"expires_at":   now.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		res, err := svc.SyncAllAccounts(ctx, SyncAllInputBody{AccountIDs: []string{accDBErr.ID}}, "admin")
		if err != nil {
			t.Fatalf("SyncAllAccounts 不应整体报错：%v", err)
		}
		if len(res.Items) != 1 || res.Items[0].OK {
			t.Fatalf("批量同步单项应失败：%+v", res.Items)
		}
		assertNoLeak(t, "批量同步 SyncAllItem.Error（纯内部数据库错）", res.Items[0].Error)
		if !strings.Contains(res.Items[0].Error, "数据库当前正忙") {
			t.Fatalf("纯内部数据库锁错应脱敏为中文友好提示，实际：%q", res.Items[0].Error)
		}

		gotAcc, err := svc.GetAccount(ctx, accDBErr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotAcc.LastError == nil {
			t.Fatal("期望落盘脱敏后的 last_error")
		}
		assertNoLeak(t, "持久化 accounts.last_error（纯内部数据库错）", *gotAcc.LastError)

		// 即使上层仍传入经 errors.Join 拼接写库尾注的错误，recordAccountLastError 也必须剥离尾注不落盘。
		if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET sync_revision=10, sync_applied_revision=9 WHERE id=?`, accDBErr.ID); err != nil {
			t.Fatal(err)
		}
		joined := errors.Join(
			fmt.Errorf("官方报告活跃实例数高于清单：%w", colab.ErrUnlocatedCount),
			fmt.Errorf("记录实例复核结果失败: %w", errors.New("SQLITE_BUSY: database is locked")),
		)
		svc.recordAccountLastError(ctx, accDBErr.ID, 10, joined, "{}", "{}")
		var savedLastErr string
		if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(last_error,'') FROM accounts WHERE id=?`, accDBErr.ID).Scan(&savedLastErr); err != nil {
			t.Fatal(err)
		}
		assertNoLeak(t, "recordAccountLastError（含 errors.Join 尾注）", savedLastErr)
		if !strings.Contains(savedLastErr, "官方报告活跃实例数高于清单") {
			t.Fatalf("剥离写库尾注后应保留核心中文业务原因，实际：%q", savedLastErr)
		}
	})
}

// TestS55M1508StripInventoryErrPrefixAndRunwayBurnStats 验证 S55-P2-38（M15-08）：
// 1. stripInventoryRecordErr 统一处理含换行、首行及非换行拼接的复核写库尾注，替代 handler.go 中 apiErr 的冗余二次判断；
// 2. queryPoolRunwayBurnStatsExec 覆盖极低燃速（0.0001 CU/h）续航计算，取代已废弃的死函数 queryPoolBurnStatsExec。
func TestS55M1508StripInventoryErrPrefixAndRunwayBurnStats(t *testing.T) {
	// 无前导换行直接拼接的复核写库尾注也必须由 stripInventoryRecordErr 统一剥离，不依赖调用方二次补丁。
	got := stripInventoryRecordErr("上游异常；记录实例复核结果失败: SQLITE_BUSY: database is locked")
	if strings.Contains(got, "记录实例复核结果失败") || strings.Contains(got, "SQLITE_BUSY") {
		t.Fatalf("无前导换行的复核写库尾注未被 stripInventoryRecordErr 统一剥离：%q", got)
	}
	if !strings.Contains(got, "上游异常") {
		t.Fatalf("剥离后应保留业务前缀，实际：%q", got)
	}

	// 验证 mapAccountError 在 fmt.Errorf("记录实例复核结果失败: %w", apiErr) 首行前缀场景下同样干净返回 apiErr 业务文案。
	wrappedAPI := fmt.Errorf("记录实例复核结果失败: %w", &colab.APIError{StatusCode: 503, Method: "GET", Endpoint: "/tun/m/ccu-info", Message: "谷歌接口暂不可用"})
	mapped := mapAccountError(wrappedAPI)
	if strings.Contains(mapped.Error(), "记录实例复核结果失败") || !strings.Contains(mapped.Error(), "谷歌接口暂不可用") {
		t.Fatalf("mapAccountError 处理首行前缀包裹的 APIError 异常：%q", mapped.Error())
	}

	// 验证现役 queryPoolRunwayBurnStatsExec 的极低燃速续航计算（与 billing_windows_test.go 对齐）。
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	id := managedAccount(t, svc, "m1508-tiny")
	if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,source_type,status,mode,cu_per_hour,gpu_type,created_at,updated_at,last_heartbeat_at) VALUES('n-m1508','n',?,'colab','running','live',0.0001,'T4','2026','2026','2026')`, id); err != nil {
		t.Fatal(err)
	}
	cnt, totalBurn, reportedCnt, reportedBurn, err := queryPoolRunwayBurnStatsExec(t.Context(), store.Reader(), "live")
	if err != nil || cnt != 1 || totalBurn != 0.0001 || reportedCnt != 1 || reportedBurn != 0.0001 {
		t.Fatalf("queryPoolRunwayBurnStatsExec 统计异常：cnt=%d total=%g repCnt=%d repBurn=%g err=%v", cnt, totalBurn, reportedCnt, reportedBurn, err)
	}
	runway, _ := formatBurnForecast(reportedCnt, reportedBurn, 1)
	if runway == nil || *runway != 10000 {
		t.Fatalf("极低燃速续航计算异常：runway=%v", runway)
	}
}
