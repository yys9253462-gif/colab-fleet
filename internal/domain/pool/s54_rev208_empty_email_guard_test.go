package pool

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54REV208EmptyEmailNeverClosesWinnerNotices 验证：
// 账号登记邮箱为空或纯空白时，WinnerNoticesForSync、loadWinnerNoticesForScan、
// CloseMissingWinnerNotices 与游离扫描端到端路径均早退拒关无 owner 历史未定位胜卡告警，
// 与 ResolveWinnerNoticesForEndpoint 的空邮箱拒关口径保持严格一致。
func TestS54REV208EmptyEmailNeverClosesWinnerNotices(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, e.store, "acc-empty-mail", "n-empty-mail", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='' WHERE id='acc-empty-mail'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-empty-mail'`); err != nil {
		t.Fatal(err)
	}
	s53SeedWinnerNotice(t, e, "aud-empty-mail-legacy", "acc-empty-mail", "m-s-empty-ep", now.Add(-10*time.Minute))

	// 1) WinnerNoticesForSync 空邮箱 / 纯空白邮箱必须早退返回空。
	for _, blank := range []string{"", "   "} {
		got, err := WinnerNoticesForSync(ctx, e.store.Reader(), "acc-empty-mail", blank, now)
		if err != nil {
			t.Fatalf("WinnerNoticesForSync 返回错误：%v", err)
		}
		if len(got) != 0 {
			t.Fatalf("空邮箱 %q 时 WinnerNoticesForSync 不应返回待核销告警，实得=%+v", blank, got)
		}
	}

	// 2) loadWinnerNoticesForScan 空邮箱 / 纯空白邮箱必须早退返回空快照。
	for _, blank := range []string{"", " \t "} {
		snap, err := loadWinnerNoticesForScan(ctx, e.store.Reader(), "acc-empty-mail", blank, now)
		if err != nil {
			t.Fatalf("loadWinnerNoticesForScan 返回错误：%v", err)
		}
		if len(snap.forMissing) != 0 || len(snap.byEndpoint) != 0 {
			t.Fatalf("空邮箱 %q 时 loadWinnerNoticesForScan 不应返回待核销快照，实得=%+v", blank, snap)
		}
	}

	// 3) CloseMissingWinnerNotices 当入参或库内邮箱为空时绝不关闭告警。
	tx, err := e.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = CloseMissingWinnerNotices(ctx, tx, "acc-empty-mail", "", []UnlocatedWinner{
		{NoticeID: "aud-empty-mail-legacy", Endpoint: "m-s-empty-ep"},
	}, map[string]bool{}, now)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("CloseMissingWinnerNotices 返回错误：%v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if s53Acked(t, e, "aud-empty-mail-legacy") {
		t.Fatal("库内与入参邮箱均为空时 CloseMissingWinnerNotices 误关了无 owner 历史告警")
	}

	// 4) 端到端游离扫描：即使拿到完整空清单背书，空邮箱账号的旧告警也绝不被自动关闭。
	e.svc.operator = &a45InventoryOperator{
		fakePoolOperator: e.op,
		onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
			return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
		},
	}
	if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-empty-mail"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if s53Acked(t, e, "aud-empty-mail-legacy") {
		t.Fatal("空邮箱账号执行游离扫描后无 owner 历史告警被误关")
	}
}
