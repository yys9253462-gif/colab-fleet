package accounts

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type stagedSyncResponse struct {
	balance, rate float64
	nodes         []colab.ListedAssignment
	unavailable   bool
	failure       error
	wait          func(context.Context) error
}

func (a stagedSyncResponse) GetCCUInfo(context.Context, string) (*colab.CCUInfo, error) {
	return &colab.CCUInfo{CurrentBalance: a.balance, ConsumptionRateHourly: a.rate, AssignmentsCount: len(a.nodes), BalanceUnavailable: a.unavailable}, nil
}
func (a stagedSyncResponse) ListAssignments(ctx context.Context, _ string) ([]colab.ListedAssignment, error) {
	if a.wait != nil {
		if err := a.wait(ctx); err != nil {
			return nil, err
		}
	}
	return a.nodes, a.failure
}

type syncedAccountState struct {
	balance, rate, official, batches, charges, adjustments float64
	nodes, entries, batchCount, successes                  int
	lastError                                              string
}

func readSyncedState(t *testing.T, store *db.Store, id string) syncedAccountState {
	t.Helper()
	var s syncedAccountState
	err := store.Reader().QueryRow(`SELECT cu_balance, burn_rate_per_hour, last_cu_observed_balance, COALESCE(last_error,''),
		(SELECT COUNT(*) FROM pool_nodes WHERE account_id=a.id AND status='running'),
		(SELECT COUNT(*) FROM cu_batches WHERE account_id=a.id),
		(SELECT COALESCE(SUM(remaining_cu),0) FROM cu_batches WHERE account_id=a.id),
		(SELECT COUNT(*) FROM ledger_records WHERE account_id=a.id),
		(SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id=a.id),
		(SELECT COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id=a.id),
		(SELECT COUNT(*) FROM audit_logs WHERE action='account.sync_live' AND resource=a.id AND status='ok')
		FROM accounts a WHERE id=?`, id).Scan(&s.balance, &s.rate, &s.official, &s.lastError, &s.nodes, &s.batchCount, &s.batches, &s.entries, &s.charges, &s.adjustments, &s.successes)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConcurrentSyncKeepsLatestConfirmedSnapshot(t *testing.T) {
	for _, kind := range []string{"同秒", "跨秒", "较早的失败", "较新的失败", "未公开余额的新快照", "导入账号本次余额不可用"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			base := time.Now().UTC().Truncate(time.Second)
			second := base.Add(300 * time.Millisecond)
			if kind == "跨秒" {
				second = base.Add(2 * time.Second)
			}
			old := stagedSyncResponse{balance: 100, rate: 1, nodes: []colab.ListedAssignment{{Endpoint: "shared-local", Accelerator: "T4"}, {Endpoint: "old-only-local", Accelerator: "T4"}}}
			newer := stagedSyncResponse{balance: 80, rate: 5, nodes: []colab.ListedAssignment{{Endpoint: "shared-local", Accelerator: "L4"}}}
			const oldErr = "模拟旧请求失败"
			const newErr = "模拟新请求失败"
			if kind == "较早的失败" {
				old.failure = errors.New(oldErr)
			}
			if kind == "较新的失败" {
				newer.failure = errors.New(newErr)
			}
			if kind == "未公开余额的新快照" || kind == "导入账号本次余额不可用" {
				newer.unavailable = true
				newer.balance = 0
				newer.rate = 0
			}
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			var enter sync.Once
			old.wait = func(ctx context.Context) error {
				enter.Do(func() { close(entered) })
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			factory := func(a stagedSyncResponse) ServiceOption {
				return WithColabClientFactory(func(string) (ColabAPI, error) { return a, nil })
			}
			first, store, vault, locks := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return base }), factory(old))
			next := NewService(store, vault, locks, first.settings, WithClock(func() time.Time { return second }), factory(newer))
			creds := map[string]any{"access_token": "fixture", "expires_at": base.Add(24 * time.Hour).Format(time.RFC3339)}
			if newer.unavailable {
				creds["colab_api"] = "public_v1beta"
			}
			acc, err := first.CreateAccount(ctx, AccountCreateInput{Alias: "顺序测试", Email: "order@example.invalid", Role: "compute", Tier: "pro", CUBalance: 120, CredentialsJSON: creds}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if kind == "未公开余额的新快照" {
				if _, err := store.SQL.Exec(`INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES (?,'live','sync-fixture')`, acc.ID); err != nil {
					t.Fatal(err)
				}
			}
			initial := readSyncedState(t, store, acc.ID)
			type response struct {
				result *SyncAccountResult
				err    error
			}
			oldDone := make(chan response, 1)
			go func() { result, err := first.SyncAccount(ctx, acc.ID, "test-old"); oldDone <- response{result, err} }()
			select {
			case <-entered:
			case early := <-oldDone:
				t.Fatalf("首个请求未到达测试上游：%v", early.err)
			case <-time.After(5 * time.Second):
				t.Fatal("首个请求未到达测试上游")
			}
			callCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			newResult, err := next.SyncAccount(callCtx, acc.ID, "test-new")
			cancel()
			if (err != nil) != (newer.failure != nil) {
				t.Fatalf("新请求未按预期完成：%v", err)
			}
			fresh := readSyncedState(t, store, acc.ID)
			resume()
			oldResult := <-oldDone
			final := readSyncedState(t, store, acc.ID)
			if newer.failure != nil {
				if fresh.balance != initial.balance || fresh.entries != initial.entries || !strings.Contains(fresh.lastError, newErr) {
					t.Errorf("新请求失败时未保留原余额或错误原因：%+v", fresh)
				}
				if oldResult.err != nil || final.balance != old.balance || final.rate != old.rate || !strings.Contains(final.lastError, newErr) {
					t.Errorf("旧请求是唯一成功观测，应保存其数据并保留较新的错误；得到 %+v，错误 %v", final, oldResult.err)
				}
				return
			}
			if old.failure != nil && oldResult.err == nil {
				t.Error("旧请求的上游错误应返回给原调用方")
			}
			if old.failure == nil {
				r := oldResult.result
				if oldResult.err != nil || r == nil || !r.OK || r.CCUInfo.CurrentBalance != newResult.CCUInfo.CurrentBalance ||
					r.CCUInfo.ConsumptionRateHourly != newResult.CCUInfo.ConsumptionRateHourly || r.CCUInfo.BalanceUnavailable != newResult.CCUInfo.BalanceUnavailable ||
					r.CCUInfo.AssignmentsCount != newResult.CCUInfo.AssignmentsCount || r.CCUInfo.LoggedCUConsumed != 0 {
					t.Error("迟到请求未向调用方返回最新的确认数据")
				}
			}
			if newer.unavailable {
				if fresh.balance != initial.balance || fresh.entries != initial.entries {
					t.Error("无余额的新快照改变了账本")
				}
			} else if fresh.balance != 80 || fresh.rate != 5 || fresh.nodes != 1 {
				t.Fatalf("新快照未生效：%+v", fresh)
			}
			if final != fresh {
				t.Errorf("迟到的同步改变了较新成功快照：之前 %+v，之后 %+v", fresh, final)
			}
			var gpu string
			var rate float64
			err = store.Reader().QueryRow("SELECT gpu_type,cu_per_hour FROM pool_nodes WHERE account_id=? AND colab_endpoint='shared-local'", acc.ID).Scan(&gpu, &rate)
			if err != nil || (!newer.unavailable && (!strings.Contains(gpu, "L4") || rate != 5)) {
				t.Errorf("共用端点的 GPU 型号或费率被改写：%s %.2f，错误 %v", gpu, rate, err)
			}
			if kind == "同秒" || kind == "跨秒" {
				if _, err := next.SyncAccount(ctx, acc.ID, "test-repeat"); err != nil {
					t.Fatal(err)
				}
				repeat := readSyncedState(t, store, acc.ID)
				if repeat.entries != fresh.entries || repeat.charges != fresh.charges || repeat.adjustments != fresh.adjustments {
					t.Error("再次同步同一官方余额后出现重复流水")
				}
			}
		})
	}
}

func TestFirstAccountSyncReportsPersistenceFailure(t *testing.T) {
	ctx := t.Context()
	cfg := colab.OAuthConfig{ClientID: "fixture", ClientSecret: "fixture", RedirectURI: "https://fixture.example.invalid/oauth/callback"}
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(cfg),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) {
			return consentFixture{scope: colab.DefaultGoogleScopes, refresh: "fixture"}, nil
		}),
		WithColabClientFactory(func(string) (ColabAPI, error) {
			return stagedSyncResponse{balance: 20, rate: 1, nodes: []colab.ListedAssignment{{Endpoint: "fixture-local", Accelerator: "T4"}}}, nil
		}))
	if _, err := store.SQL.Exec(`CREATE TRIGGER r27_reject_node BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(FAIL, '模拟节点快照保存失败'); END`); err != nil {
		t.Fatal(err)
	}
	start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "记录首同步故障", Role: "compute"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	out, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "fixture"}, "test")
	if err != nil {
		t.Fatal("合成授权应保存账号")
	}
	if out.Account.LastError == nil || strings.TrimSpace(*out.Account.LastError) == "" ||
		strings.Contains(*out.Account.LastError, "constraint failed") || !strings.Contains(out.Message, "重试") {
		t.Errorf("首次同步的数据库错误应在账号卡反馈脱敏后的可读提示且提示重试，实际 last_error=%v msg=%q", out.Account.LastError, out.Message)
	}
	state := readSyncedState(t, store, out.Account.ID)
	if state.nodes != 0 || state.entries != 0 || state.successes != 0 {
		t.Error("失败的首次快照留下了部分数据")
	}
}
