package accounts

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M1303PendingUnlocatedWinnerAlignsWithSyncBoundary 验证 S55-P2-32（M13-03）：
// 后台对账筛选未定位胜卡告警账号时，必须对齐 pool 同步核销边界：
// 1. 排除空邮箱账号、旧邮箱归属（owner 不匹配）与换绑前无主旧告警；
// 2. 标签型/空端点告警仅在尚无晚于告警时刻的成功同步时兜底核对一次，确认云端零实例零燃速后不再 7 天盲同步。
func TestS55M1303PendingUnlocatedWinnerAlignsWithSyncBoundary(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))

	insertNotice := func(id, accID, ep, owner string, isLabel bool, at time.Time) {
		t.Helper()
		meta := map[string]any{
			"mode":              "live",
			"account_id":        accID,
			"endpoint":          ep,
			"owner":             owner,
			"endpoint_is_label": isLabel,
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			VALUES (?, 'racer', 'racer.winner_unlocated', ?, 'warning', '测试未定位胜卡', ?, ?)`,
			id, accID, string(raw), at.UTC().Format(time.RFC3339Nano),
		); err != nil {
			t.Fatal(err)
		}
	}
	mkAcc := func(alias, email string) string {
		t.Helper()
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: alias, Email: email, Role: "compute", Tier: "pro", CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		return acc.ID
	}

	// 1. 应纳入：当前邮箱匹配的真实端点告警。
	accValid := mkAcc("m1303-valid", "valid@example.invalid")
	insertNotice("n-m1303-valid", accValid, "ep-m1303-real", core.HashToken("valid@example.invalid"), false, now.Add(-2*time.Hour))

	// 2. 应排除：旧邮箱归属告警（owner 与当前邮箱不匹配）。
	accOldOwner := mkAcc("m1303-old-owner", "new-owner@example.invalid")
	insertNotice("n-m1303-old-owner", accOldOwner, "ep-m1303-old", core.HashToken("old-owner@example.invalid"), false, now.Add(-2*time.Hour))

	// 3. 应排除：换绑前产生的无主历史告警（owner="" 且 created_at <= account.registered_email_changed）。
	accRebound := mkAcc("m1303-rebound", "after-rebind@example.invalid")
	insertNotice("n-m1303-pre-rebind", accRebound, "ep-m1303-pre", "", false, now.Add(-4*time.Hour))
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES ('aud-m1303-rebind', 'admin', 'account.registered_email_changed', ?, 'ok', '换绑', '{}', ?)`,
		accRebound, now.Add(-3*time.Hour).UTC().Format("2006-01-02T15:04:05.000000000Z"),
	); err != nil {
		t.Fatal(err)
	}

	// 4. 应排除：空邮箱账号（同步核销逻辑严格跳过）。
	accEmptyEmail := mkAcc("m1303-empty-email", "temp-empty@example.invalid")
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET email='' WHERE id=?`, accEmptyEmail); err != nil {
		t.Fatal(err)
	}
	insertNotice("n-m1303-empty-email", accEmptyEmail, "ep-m1303-empty", "", false, now.Add(-2*time.Hour))

	// 5. 应纳入一次：标签型/空端点告警且尚无晚于告警时刻的成功同步记录。
	accLabelFresh := mkAcc("m1303-label-fresh", "label-fresh@example.invalid")
	insertNotice("n-m1303-label-fresh", accLabelFresh, "CLI 会话 sess-fresh", core.HashToken("label-fresh@example.invalid"), true, now.Add(-2*time.Hour))

	// 6. 应排除：标签型或空端点告警，在告警产生后已完成成功同步且云端零实例零燃速，不得 7 天盲同步。
	accLabelChecked := mkAcc("m1303-label-checked", "label-checked@example.invalid")
	insertNotice("n-m1303-label-checked", accLabelChecked, "未定位的 T4 创建请求", core.HashToken("label-checked@example.invalid"), true, now.Add(-3*time.Hour))
	insertNotice("n-m1303-empty-ep-checked", accLabelChecked, "", core.HashToken("label-checked@example.invalid"), false, now.Add(-3*time.Hour))
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES ('aud-m1303-sync-ok', 'system', 'account.sync_live', ?, 'ok', '已核对零实例', '{"assignments_count":0,"consumption_rate_hourly":0}', ?)`,
		accLabelChecked, now.Add(-2*time.Hour).UTC().Format("2006-01-02T15:04:05.000000000Z"),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		UPDATE accounts SET inventory_observation=? WHERE id=?`,
		`{"assignments_count":0,"consumption_rate_hourly":0,"observed_at":"`+formatISOUTC(now.Add(-2*time.Hour))+`"}`,
		accLabelChecked,
	); err != nil {
		t.Fatal(err)
	}

	ids, err := svc.ListActiveColabAccountIDsForReconcile(ctx)
	if err != nil {
		t.Fatalf("筛选后台对账账号失败：%v", err)
	}
	got := make(map[string]bool, len(ids))
	for _, id := range ids {
		got[id] = true
	}
	if !got[accValid] || !got[accLabelFresh] {
		t.Fatalf("合法真实端点告警或尚未兜底核对的标签告警被误漏：got=%v want包含[%s, %s]", ids, accValid, accLabelFresh)
	}
	for _, tc := range []struct {
		label, id string
	}{
		{"旧邮箱告警账号", accOldOwner},
		{"换绑前无主告警账号", accRebound},
		{"空邮箱账号", accEmptyEmail},
		{"已同步确认零实例的标签/空端点告警账号", accLabelChecked},
	} {
		if got[tc.id] {
			t.Fatalf("%s（%s）不应再被后台对账反复盲同步，实际筛选清单=%v", tc.label, tc.id, ids)
		}
	}
}

// TestS55M1304SyncResolveWinnerNoticeKeepsSameEndpointOtherOwnerOpen 验证 S55-P2-33（M13-04）：
// 同一端点同时存在当前邮箱告警与旧邮箱告警并真实触发 pool.ResolveWinnerNoticesForEndpoint 核销分支时，
// 必须核销当前邮箱告警且严格保留同端点旧邮箱告警（wack- 计数为 0）。
func TestS55M1304SyncResolveWinnerNoticeKeepsSameEndpointOtherOwnerOpen(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC)
	upstream := &stagedSyncResponse{
		balance: 95,
		rate:    1.96,
		nodes:   []colab.ListedAssignment{{Endpoint: "ep-m1304-shared", Accelerator: "T4"}},
	}
	svc, store, _, _ := newTestEnv(
		t, core.ModeLive,
		WithClock(func() time.Time { return now }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "m1304-owner-guard", Email: "curr-m1304@example.invalid",
		Role: "compute", Tier: "pro", CUBalance: 100,
		CredentialsJSON: map[string]any{
			"access_token": "FAKE-TOK-M1304-TEST-ONLY",
			"expires_at":   now.Add(24 * time.Hour).Format(time.RFC3339),
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	addNotice44(t, store, "notice-m1304-current", acc.ID, "ep-m1304-shared", core.HashToken("curr-m1304@example.invalid"), now.Add(-5*time.Minute))
	addNotice44(t, store, "notice-m1304-old-owner", acc.ID, "ep-m1304-shared", core.HashToken("old-m1304@example.invalid"), now.Add(-10*time.Minute))

	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatalf("账号同步失败：%v", err)
	}
	var currentAck, otherOwnerAck int
	if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-notice-m1304-current'`).Scan(&currentAck); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-notice-m1304-old-owner'`).Scan(&otherOwnerAck); err != nil {
		t.Fatal(err)
	}
	if currentAck != 1 || otherOwnerAck != 0 {
		t.Fatalf("同端点当前邮箱告警应核销、旧邮箱告警不得误关：currentAck=%d otherOwnerAck=%d", currentAck, otherOwnerAck)
	}
}
