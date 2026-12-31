package accounts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestZeroCUT4OfficialRateSurvivesAccountSync(t *testing.T) {
	ctx := context.Background()
	var rate float64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			_ = json.NewEncoder(w).Encode(map[string]any{"currentBalance": 0, "consumptionRateHourly": rate, "assignmentsCount": 1})
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(`{"assignments":[{"accelerator":"T4","endpoint":"zero-test","variant":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{BaseURL: upstream.URL, HTTPClient: upstream.Client()})
	}))
	account, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "零余额测试", Email: "zero@example.invalid", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	first, err := svc.SyncAccount(ctx, account.ID, "test")
	if err != nil || len(first.SyncedNodes) != 1 {
		t.Fatalf("创建普通 T4 快照失败: %v", err)
	}
	if first.SyncedNodes[0].CUPerHour <= 0 {
		t.Fatal("普通 T4 缺少参考费率")
	}
	if _, err = store.SQL.Exec("UPDATE pool_nodes SET zero_cu_t4=1 WHERE id=?", first.SyncedNodes[0].ID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []float64{0, 1.5, 0} {
		rate = want
		snapshot, err := svc.SyncAccount(ctx, account.ID, "test")
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshot.SyncedNodes[0].CUPerHour; got != want || snapshot.Account.BurnRatePerHour != want {
			t.Fatalf("官方费率 %v，节点费率 %v，账号费率 %v", want, got, snapshot.Account.BurnRatePerHour)
		}
	}
}

// TestIssue29_ZeroCUT4PositiveRateMixedGPUAndUnavailableGuard 验证议题 #29 后端全边界：
// 1）原 zero_cu_t4=1 的 T4 被官方校准为正费率 1.5 CU/h 后，即使与普通 L4 混跑，也不得凭 zero_cu_t4 标志将其强制抹零或踢出官方实扣分摊；
// 2）真正免费的 zero_cu_t4=1（cu_per_hour=0）与 L4 混跑时仍保持 0 不误分摊；
// 3）官方余额/费率不可用（无法证实）时保留既有已校准正费率 1.5，不误回落为 0；官方明确归零时才回落为 0。
func TestIssue29_ZeroCUT4PositiveRateMixedGPUAndUnavailableGuard(t *testing.T) {
	ctx := context.Background()
	curNow := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)

	upstream := &stagedSyncResponse{
		balance: 50.0,
		rate:    1.5,
		nodes:   []colab.ListedAssignment{{Endpoint: "ep-i29-t4", Accelerator: "T4"}},
	}
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "混卡费率校准号", Email: "i29mix@example.invalid", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": curNow.Add(24 * time.Hour).Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}

	// 第 1 步：登记 T4 并标为原 zero_cu_t4=1，官方先后返回 0 -> 1.5 确认其已转为正费率。
	first, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil || len(first.SyncedNodes) != 1 {
		t.Fatalf("首次同步失败：%v", err)
	}
	t4ID := first.SyncedNodes[0].ID
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET zero_cu_t4 = 1, cu_per_hour = 0 WHERE id = ?`, t4ID); err != nil {
		t.Fatal(err)
	}

	curNow = curNow.Add(5 * time.Minute)
	upstream.rate = 1.5
	snapCal, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil || snapCal.SyncedNodes[0].CUPerHour != 1.5 || snapCal.Account.BurnRatePerHour != 1.5 {
		t.Fatalf("原 0CU T4 校准正费率失败：node=%.4f acc=%.4f err=%v", snapCal.SyncedNodes[0].CUPerHour, snapCal.Account.BurnRatePerHour, err)
	}

	// 第 2 步：官方余额/费率不可用（无法证实）→ 必须保留库中已校准的 1.5 CU/h，绝不误清零。
	curNow = curNow.Add(5 * time.Minute)
	upstream.unavailable = true
	upstream.rate = 0
	_, _ = svc.SyncAccount(ctx, acc.ID, "test")
	var preservedRate, preservedAccBurn float64
	if err := store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE id = ?`, t4ID).Scan(&preservedRate); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id = ?`, acc.ID).Scan(&preservedAccBurn); err != nil {
		t.Fatal(err)
	}
	if preservedRate != 1.5 || preservedAccBurn != 1.5 {
		t.Fatalf("官方费率不可用时严禁凭 zero_cu_t4 标志误清零已校准正费率，实际 node=%.4f acc=%.4f", preservedRate, preservedAccBurn)
	}

	// 第 3 步：与普通 L4 混跑，官方总燃速 4.23 CU/h 且官方实扣 2.0 CU（余额 50 -> 48）：
	// 原 zero_cu_t4=1 但已校准正费率的 T4 不得被强制抹零，且必须参与官方实扣分摊！
	curNow = curNow.Add(20 * time.Minute)
	upstream.unavailable = false
	upstream.balance = 48.0
	upstream.rate = 4.23
	upstream.nodes = []colab.ListedAssignment{
		{Endpoint: "ep-i29-t4", Accelerator: "T4"},
		{Endpoint: "ep-i29-l4", Accelerator: "L4"},
	}
	snapMix, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil || len(snapMix.SyncedNodes) != 2 {
		t.Fatalf("混跑同步失败：len=%d err=%v", len(snapMix.SyncedNodes), err)
	}
	var t4Rate, l4Rate float64
	var t4Flag int
	if err := store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour, zero_cu_t4 FROM pool_nodes WHERE id = ?`, t4ID).Scan(&t4Rate, &t4Flag); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE account_id = ? AND colab_endpoint = 'ep-i29-l4'`, acc.ID).Scan(&l4Rate); err != nil {
		t.Fatal(err)
	}
	if t4Flag != 1 {
		t.Fatalf("应保留原 zero_cu_t4 来源标志为 1，实际=%d", t4Flag)
	}
	if t4Rate <= 0 || l4Rate <= 0 || round4(t4Rate+l4Rate) != 4.23 || snapMix.Account.BurnRatePerHour != 4.23 {
		t.Fatalf("已校准正费率的原 0CU T4 与 L4 混跑时绝不得被抹零：t4=%.4f l4=%.4f acc=%.4f", t4Rate, l4Rate, snapMix.Account.BurnRatePerHour)
	}
	var t4LedgerCU float64
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed), 0) FROM ledger_records WHERE node_id = ? AND balance_adjustment_cu = 0`, t4ID).Scan(&t4LedgerCU); err != nil {
		t.Fatal(err)
	}
	if t4LedgerCU <= 0 {
		t.Fatalf("已校准正费率的原 0CU T4 混跑时应正常分摊官方实扣，实得=%.4f", t4LedgerCU)
	}

	// 第 4 步：对照验证——真正免费（cu_per_hour=0）的 zero_cu_t4=1 与 L4 混跑，T4 仍保持 0 不误分摊。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET cu_per_hour = 0 WHERE id = ?`, t4ID); err != nil {
		t.Fatal(err)
	}
	curNow = curNow.Add(15 * time.Minute)
	upstream.rate = 2.73
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatalf("真免费 T4 混跑同步失败：%v", err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE id = ?`, t4ID).Scan(&t4Rate); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE account_id = ? AND colab_endpoint = 'ep-i29-l4'`, acc.ID).Scan(&l4Rate); err != nil {
		t.Fatal(err)
	}
	if t4Rate != 0 || l4Rate != 2.73 {
		t.Fatalf("真免费 0CU T4 与 L4 混跑应保持 t4=0 l4=2.73，实际 t4=%.4f l4=%.4f", t4Rate, l4Rate)
	}
}
