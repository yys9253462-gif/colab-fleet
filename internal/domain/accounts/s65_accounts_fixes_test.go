package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS65P1026AutoSetupReusesPendingAndPreservesReturnedPID 验证 P1-026（S64-A9-03 / S64-A14-03）：
// 手动触发 action="auto" 必须复用已有 PendingAutoQuotaProject，且遇超时/错误时绝不能主动清空或丢弃底层回传的已建项目编号。
func TestS65P1026AutoSetupReusesPendingAndPreservesReturnedPID(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	accID, _ := seedS58CLIAccount(t, svc, store, "留存项目测试号", "s65-p1026@example.invalid", "compute")

	rawRights, _ := json.Marshal(entitlementCache{
		PendingAutoQuotaProject: "colab-nexus-pend1026",
		AsyncAPIStatus:          AsyncQuotaStatusUnavailable,
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(rawRights), accID); err != nil {
		t.Fatal(err)
	}

	bootCtx, bootCancel := context.WithCancel(ctx)
	defer bootCancel()
	var seenPreferred string
	svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
		fn: func(callCtx context.Context, accountID, preferredProjectID string) (*AsyncQuotaBootstrapResult, error) {
			seenPreferred = preferredProjectID
			// 模拟建项/续传启用阶段中途触发超时，但底层仍回传已建好的项目编号。
			bootCancel()
			return &AsyncQuotaBootstrapResult{
				ProjectID: "colab-nexus-pend1026",
				Source:    AsyncQuotaSourceAuto,
				Status:    AsyncQuotaStatusUnavailable,
			}, context.DeadlineExceeded
		},
	})

	_, err := svc.SetupAccountAsyncQuota(bootCtx, accID, AsyncQuotaSetupInputBody{Action: "auto"}, "admin")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("预期返回超时错误，实际：%v", err)
	}
	if seenPreferred != "colab-nexus-pend1026" {
		t.Fatalf("action=auto 未复用既有 PendingAutoQuotaProject：got=%q want=%q", seenPreferred, "colab-nexus-pend1026")
	}

	var afterRaw string
	if err := store.SQL.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, accID).Scan(&afterRaw); err != nil {
		t.Fatal(err)
	}
	after := decodeEntitlements(afterRaw)
	if after.PendingAutoQuotaProject != "colab-nexus-pend1026" {
		t.Fatalf("action=auto 超时后丢失或清空了 PendingAutoQuotaProject：got=%q", after.PendingAutoQuotaProject)
	}
}

// TestS65P1037SingleAccountSyncTimeoutAnd504Mapping 验证 P1-037（A13-01）：
// 单账号手动同步必须受 perAccountTimeout 兜底约束，且 context.DeadlineExceeded 必须映射为 HTTP 504 而非 500。
func TestS65P1037SingleAccountSyncTimeoutAnd504Mapping(t *testing.T) {
	ctx := context.Background()
	unblock := make(chan struct{})
	defer close(unblock)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
			return
		case <-time.After(3 * time.Second):
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	svc, _, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	}))
	svc.perAccountTimeout = 150 * time.Millisecond

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "单号超时测试", Email: "s65-p1037@example.invalid", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "FAKE-S65-1037-TEST-ONLY", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, syncErr := svc.syncAccount(context.Background(), acc.ID, "admin", true)
	elapsed := time.Since(start)
	if !errors.Is(syncErr, context.DeadlineExceeded) {
		t.Fatalf("单号手动同步未受 perAccountTimeout 截断：err=%v elapsed=%v", syncErr, elapsed)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("单号手动同步阻塞超过上限：elapsed=%v", elapsed)
	}

	mapped := mapAccountError(context.DeadlineExceeded)
	var statusErr huma.StatusError
	if !errors.As(mapped, &statusErr) || statusErr.GetStatus() != http.StatusGatewayTimeout {
		t.Fatalf("超时错误应映射为 HTTP 504，实际：%T %v", mapped, mapped)
	}
}

// TestS65P1038StaleForProjectGuardsEmptyEffectiveProject 验证 P1-038（S64-A14-01）：
// 当账号当前无生效自有项目（effProj==""，例如处于 tos_required 状态）时，无关项目的过期回调绝不能覆盖原有状态。
func TestS65P1038StaleForProjectGuardsEmptyEffectiveProject(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	accID, _ := seedS58CLIAccount(t, svc, store, "条款待签守卫号", "s65-p1038@example.invalid", "compute")

	stamp := formatISOUTC(now)
	raw, _ := json.Marshal(entitlementCache{
		AsyncAPIStatus:   AsyncQuotaStatusTOSRequired,
		AsyncAPIMessage:  "尚未同意条款",
		AsyncAttemptedAt: stamp,
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(raw), accID); err != nil {
		t.Fatal(err)
	}

	svc.MarkAccountQuotaProjectStaleForProject(ctx, accID, "colab-nexus-unrelated", "403")

	var afterRaw string
	if err := store.SQL.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, accID).Scan(&afterRaw); err != nil {
		t.Fatal(err)
	}
	after := decodeEntitlements(afterRaw)
	if after.AsyncAPIStatus != AsyncQuotaStatusTOSRequired {
		t.Fatalf("无关项目 403 绕过空 effProj 守卫覆写了原状态：got=%q want=%q", after.AsyncAPIStatus, AsyncQuotaStatusTOSRequired)
	}
}

// TestS65P1039FreeZeroCUT4ExcludedFromDelayedAndActiveZeroRateBilling 验证 P1-039（S64-A14-02）：
// 1) 停机 0 CU 免费 T4 不得凭兜底费率抢占延迟扣费归属，亦不得污染同区间付费 G4 归属；
// 2) 运行中 0 CU 免费 T4 在 officialRate==0 时不得抢占刚停机付费卡的实扣归属；
// 3) case 0 多停机卡且唯一卡有未抵消冲回证据时应准确归属该卡。
func TestS65P1039FreeZeroCUT4ExcludedFromDelayedAndActiveZeroRateBilling(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(20 * time.Minute)
	t2 := t0.Add(30 * time.Minute)

	t.Run("停机免费0CU_T4不得抢占归属且不得污染同区间付费G4", func(t *testing.T) {
		_, store, _, _ := newTestEnv(t, core.ModeLive)
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			VALUES ('acc-free', '免费T4隔离号', 'free@example.invalid', 'compute', 'active', 100, 100, ?, ?)`,
			formatISOUTC(t0), formatISOUTC(t0),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, zero_cu_t4, status, verified_stopped, mode, colab_endpoint, last_heartbeat_at, created_at, stopped_at, updated_at)
			VALUES ('node-free-t4', '免费T4', 'colab', 'acc-free', 'T4-16GB', 16, 0, 1, 'stopped', 1, 'live', 'ep-free', ?, ?, ?, ?)`,
			formatISOUTC(t1), formatISOUTC(t0), formatISOUTC(t1), formatISOUTC(t1),
		); err != nil {
			t.Fatal(err)
		}

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		cand, err := lookupStoppedNodeForDelayedBillingWithEndpointsTx(ctx, tx, "acc-free", t0, t2, 0.5, nil)
		_ = tx.Rollback()
		if err != nil {
			t.Fatal(err)
		}
		if cand != nil {
			t.Fatalf("已停机 0 CU 免费 T4 不应抢占延迟扣费归属：got=%+v", cand)
		}

		// 再插入同区间停机的付费 G4：免费 T4 不得污染 intervalRows 导致付费 G4 丢失归属。
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, zero_cu_t4, status, verified_stopped, mode, colab_endpoint, last_heartbeat_at, created_at, stopped_at, updated_at)
			VALUES ('node-paid-g4', '付费G4', 'colab', 'acc-free', 'G4-Blackwell-96GB', 96, 12.0, 0, 'stopped', 1, 'live', 'ep-g4', ?, ?, ?, ?)`,
			formatISOUTC(t1), formatISOUTC(t0), formatISOUTC(t1), formatISOUTC(t1),
		); err != nil {
			t.Fatal(err)
		}
		tx2, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		cand2, err := lookupStoppedNodeForDelayedBillingWithEndpointsTx(ctx, tx2, "acc-free", t0, t2, 4.0, nil)
		_ = tx2.Rollback()
		if err != nil {
			t.Fatal(err)
		}
		if cand2 == nil || cand2.id != "node-paid-g4" {
			t.Fatalf("免费 0 CU T4 污染了付费 G4 归属：got=%+v", cand2)
		}
	})

	t.Run("运行中免费0CU_T4在officialRate为0时不抢占已停机付费A100实扣", func(t *testing.T) {
		_, store, _, _ := newTestEnv(t, core.ModeLive)
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			VALUES ('acc-mix', '混跑免费T4号', 'mix@example.invalid', 'compute', 'active', 100, 100, ?, ?)`,
			formatISOUTC(t0), formatISOUTC(t0),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, zero_cu_t4, status, verified_stopped, mode, colab_endpoint, last_heartbeat_at, created_at, stopped_at, updated_at)
			VALUES
				('node-free-run', '运行免费T4', 'colab', 'acc-mix', 'T4-16GB', 16, 0, 1, 'running', 0, 'live', 'ep-free-run', ?, ?, '', ?),
				('node-a100-stop', '停机A100', 'colab', 'acc-mix', 'A100-40GB', 40, 13.08, 0, 'stopped', 1, 'live', 'ep-a100', ?, ?, ?, ?)`,
			formatISOUTC(t2), formatISOUTC(t0), formatISOUTC(t2),
			formatISOUTC(t1), formatISOUTC(t0), formatISOUTC(t1), formatISOUTC(t1),
		); err != nil {
			t.Fatal(err)
		}

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		logged, err := writeBalanceSyncLedgerWithEndpointsTx(ctx, tx, "acc-mix", 100, 95.64, 4.36, 0, formatISOUTC(t2), formatISOUTC(t2), formatISOUTC(t0), nil, map[string]bool{"ep-free-run": true})
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if logged != 4.36 {
			t.Fatalf("预期记录 4.36 CU 实扣，实际 logged=%.4f", logged)
		}
		var billedNodeID string
		if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(node_id, '') FROM ledger_records WHERE account_id = 'acc-mix' AND cu_consumed > 0`).Scan(&billedNodeID); err != nil {
			t.Fatal(err)
		}
		if billedNodeID != "node-a100-stop" {
			t.Fatalf("运行中免费 T4 抢占了已停机 A100 实扣归属：got node_id=%q want=%q", billedNodeID, "node-a100-stop")
		}
	})

	t.Run("case0_多停机付费卡且唯一卡有未抵消冲回证据时应准确归属该卡", func(t *testing.T) {
		_, store, _, _ := newTestEnv(t, core.ModeLive)
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			VALUES ('acc-multi-stop', '多停机冲回号', 'multi@example.invalid', 'compute', 'active', 100, 100, ?, ?)`,
			formatISOUTC(t0), formatISOUTC(t0),
		); err != nil {
			t.Fatal(err)
		}
		// 两张付费卡均在 [t0, t2] 区间内停机，但只有 node-paid-b 存在尚未抵消的停机估算冲回记录。
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, zero_cu_t4, status, verified_stopped, mode, colab_endpoint, last_heartbeat_at, created_at, stopped_at, updated_at)
			VALUES
				('node-paid-a', '付费A', 'colab', 'acc-multi-stop', 'G4-Blackwell-96GB', 96, 12.0, 0, 'stopped', 1, 'live', 'ep-a', ?, ?, ?, ?),
				('node-paid-b', '付费B', 'colab', 'acc-multi-stop', 'G4-Blackwell-96GB', 96, 12.0, 0, 'stopped', 1, 'live', 'ep-b', ?, ?, ?, ?)`,
			formatISOUTC(t1), formatISOUTC(t0.Add(-30*time.Minute)), formatISOUTC(t1), formatISOUTC(t1),
			formatISOUTC(t1), formatISOUTC(t0.Add(-30*time.Minute)), formatISOUTC(t1), formatISOUTC(t1),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records (id, account_id, node_id, gpu_type, cu_consumed, duration_minutes, mode, note, created_at)
			VALUES ('led-off-b', 'acc-multi-stop', 'node-paid-b', 'G4-Blackwell-96GB', -6.0, 0, 'live', '停机估算冲回（等待官方延迟出账）', ?)`,
			formatISOUTC(t1.Add(time.Minute)),
		); err != nil {
			t.Fatal(err)
		}

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		logged, err := writeBalanceSyncLedgerWithEndpointsTx(ctx, tx, "acc-multi-stop", 100, 94.0, 6.0, 0, formatISOUTC(t2), formatISOUTC(t2), formatISOUTC(t0), nil, nil)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if logged != 6.0 {
			t.Fatalf("预期记录 6.0 CU 实扣，实际 logged=%.4f", logged)
		}
		var billedNodeID string
		if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(node_id, '') FROM ledger_records WHERE account_id = 'acc-multi-stop' AND cu_consumed > 0`).Scan(&billedNodeID); err != nil {
			t.Fatal(err)
		}
		if billedNodeID != "node-paid-b" {
			t.Fatalf("case 0 多停机卡未按唯一冲回证据归属 node-paid-b：got=%q", billedNodeID)
		}
	})
}

// TestS65P1040CLIReauthorizeAndRefreshPreserveRuntimeState 验证 P1-040（A15-01）：
// 终端原地刷新 FinalizeRegisteredCLIRefresh 与网页定向重授权 completeCLIReauthorization
// 均必须保留在线显卡运行态文件（sessions.json、.nexus-public-runtimes.json、.nexus-cli-history.json 及 .config/colab-cli/history/*.jsonl）。
func TestS65P1040CLIReauthorizeAndRefreshPreserveRuntimeState(t *testing.T) {
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	writeRuntimeFixtures := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(`{"sess-g4":{"name":"sess-g4","endpoint":"gpu-g4-s-live"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".nexus-public-runtimes.json"), []byte(`{"gpu-g4-s-live":"nexus-g4-pub01"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".nexus-cli-history.json"), []byte(`{"sess-g4":{"endpoint":"gpu-g4-s-live","at":"2026-12-19T10:00:00Z"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		histDir := filepath.Join(dir, ".config", "colab-cli", "history")
		if err := os.MkdirAll(histDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(histDir, "sess-g4.jsonl"), []byte(`{"event_type":"session_created","endpoint":"gpu-g4-s-live","timestamp":"2026-12-19T10:00:00Z"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	assertRuntimeFixturesPresent := func(t *testing.T, dir, label string) {
		t.Helper()
		for _, rel := range []string{
			"sessions.json",
			".nexus-public-runtimes.json",
			".nexus-cli-history.json",
			filepath.Join(".config", "colab-cli", "history", "sess-g4.jsonl"),
		} {
			raw, rErr := os.ReadFile(filepath.Join(dir, rel))
			if rErr != nil || !strings.Contains(string(raw), "gpu-g4-s-live") {
				t.Fatalf("%s 丢失或清空了运行态文件 %s：raw=%q err=%v", label, rel, string(raw), rErr)
			}
		}
	}

	t.Run("终端原地刷新保留运行态三件套与历史日志", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive)
		env, err := svc.startCLIEnvironment(ctx, "终端原地刷新保态")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, dir, "whoami", "Email: refresh-keep@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email\n")
		writeCLIReply(t, dir, "usage", "Current balance: 100.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
		writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")
		if _, err := svc.completeCLIEnvironment(ctx, env.EnvironmentID); err != nil {
			t.Fatal(err)
		}
		writeRuntimeFixtures(t, dir)

		staging, cleanup, err := PrepareRegisteredCLIRefreshStaging(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		// 模拟新登录 stagingDir 仅含新凭据及空 sessions.json。
		if err := os.WriteFile(filepath.Join(staging, "sessions.json"), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(staging, ".local", "share", "python_keyring"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staging, ".local", "share", "python_keyring", "keyring_pass.cfg"), []byte("[colab]\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := FinalizeRegisteredCLIRefresh(ctx, store, dir, staging, env.EnvironmentID, "refresh-keep@example.test"); err != nil {
			t.Fatalf("FinalizeRegisteredCLIRefresh 失败：%v", err)
		}
		assertRuntimeFixturesPresent(t, dir, "FinalizeRegisteredCLIRefresh")
	})

	t.Run("网页定向重授权迁移旧目录运行态文件至新目录", func(t *testing.T) {
		svc, _, _, _ := newTestEnv(t, core.ModeLive)
		t.Cleanup(svc.Shutdown)

		env1, err := svc.startCLIEnvironment(ctx, "重授权迁移保态")
		if err != nil {
			t.Fatal(err)
		}
		origDir, err := checkedCLIProfile(svc.settings.DataDir, env1.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, origDir, "whoami", "Email: reauth-keep@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email\n")
		writeCLIReply(t, origDir, "usage", "Current balance: 100.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
		writeCLIReply(t, origDir, "sessions", "[colab] No active sessions found on server.")
		comp1, err := svc.completeCLIEnvironment(ctx, env1.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeRuntimeFixtures(t, origDir)

		env2, err := svc.startCLIEnvironmentForAccount(ctx, "重授权迁移保态", comp1.AccountID)
		if err != nil {
			t.Fatal(err)
		}
		newDir, err := checkedCLIProfile(svc.settings.DataDir, env2.EnvironmentID)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, newDir, "web-login", "code-keep|reauth-keep@example.test")
		writeCLIReply(t, newDir, "usage", "Current balance: 100.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
		writeCLIReply(t, newDir, "sessions", "[colab] No active sessions found on server.")

		if _, err := svc.StartCLIWebLogin(ctx, env2.EnvironmentID, false); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SubmitCLIWebLoginCode(ctx, env2.EnvironmentID, "code-keep"); err != nil {
			t.Fatalf("定向重授权失败：%v", err)
		}
		assertRuntimeFixturesPresent(t, newDir, "completeCLIReauthorization")
	})
}

// TestS65P2030RacerReviewReferencesPostCreateAndReleasedAt 验证 P2-030（A13-02）：
// racerReviewReferencesAccount 必须识别 PostCreateReview、ReleasedAt 与 Inventory.Kind，防止删号/降级打断未结清抢卡。
func TestS65P2030RacerReviewReferencesPostCreateAndReleasedAt(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"PostCreateReview为真", `{"Accounts":{"acc-a":{"PostCreateReview":true,"Isolated":false}}}`},
		{"ReleasedAt非空", `{"Accounts":{"acc-a":{"ReleasedAt":"2026-12-19T16:00:00Z","Isolated":false}}}`},
		{"release-grace宽限期", `{"Accounts":{"acc-a":{"Inventory":{"Kind":"release-grace"},"Isolated":false}}}`},
	}
	for _, tc := range cases {
		if !racerReviewReferencesAccount(tc.raw, "acc-a") {
			t.Errorf("%s 应拦截未结清账号，但返回 false", tc.name)
		}
	}
}

// TestS65P2031HotReadsUseReaderPoolWithoutWriteLockStall 验证 P2-031（A13-03）：
// 持有 SQLite 主写连接事务时，resolveReconcileInterval / resolveSystemDefaultProxy / accountEgressProxy / listAccountColabNodes 走只读池不阻塞。
func TestS65P2031HotReadsUseReaderPoolWithoutWriteLockStall(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "读池测试号", Email: "s65-reader@example.invalid", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "FAKE-READER-TEST-ONLY"},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	readCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if _, err := svc.accountEgressProxy(readCtx, acc.ID); err != nil {
		t.Fatalf("accountEgressProxy 被主写连接阻塞或失败：%v", err)
	}
	if _, err := svc.resolveSystemDefaultProxy(readCtx); err != nil {
		t.Fatalf("resolveSystemDefaultProxy 被主写连接阻塞或失败：%v", err)
	}
	if _, err := svc.listAccountColabNodes(readCtx, acc.ID, "live"); err != nil {
		t.Fatalf("listAccountColabNodes 被主写连接阻塞或失败：%v", err)
	}
	done := make(chan time.Duration, 1)
	go func() {
		done <- svc.resolveReconcileInterval(readCtx)
	}()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("resolveReconcileInterval 被主写连接阻塞")
	}
}

// TestS65P2032UnverifiedManualBatchExitDoesNotInflateTotalGranted 验证 P2-032（S64-A14-04）：
// 未获官方印证的手工批次在「一键清理过期/已耗尽」「自然到期清零」「零余到期再同步」三条路径下均不得使 cu_total_granted 永久虚高。
func TestS65P2032UnverifiedManualBatchExitDoesNotInflateTotalGranted(t *testing.T) {
	ctx := context.Background()

	t.Run("路径1与3_一键清理未印证过期手工批次同步扣减cu_total_granted", func(t *testing.T) {
		curNow := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return curNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "手工批虚高测试", Email: "s65-p2032a@example.invalid", Role: "compute",
			CredentialsJSON: map[string]any{"access_token": "FAKE-P2032A-TEST-ONLY"},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 100, ValidDays: 1, Note: "误录短效手工批"}, "admin"); err != nil {
			t.Fatal(err)
		}
		curNow = curNow.Add(48 * time.Hour)
		deleted, err := svc.DeleteExpiredBatches(ctx, acc.ID, "admin")
		if err != nil || deleted != 1 {
			t.Fatalf("DeleteExpiredBatches 异常：deleted=%d err=%v", deleted, err)
		}
		var bal, totalGranted float64
		if err := store.SQL.QueryRowContext(ctx, `SELECT cu_balance, cu_total_granted FROM accounts WHERE id = ?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
			t.Fatal(err)
		}
		if bal != 0 || totalGranted != 0 {
			t.Fatalf("未印证过期手工批清理后 cu_total_granted 虚高：bal=%.2f total_granted=%.2f", bal, totalGranted)
		}
	})

	t.Run("路径1_自然到期经ReleaseManualExpiry即扣减cu_total_granted且不双减", func(t *testing.T) {
		curNow := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return curNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "自然到期测试", Email: "s65-p2032b@example.invalid", Role: "compute",
			CredentialsJSON: map[string]any{"access_token": "FAKE-P2032B-TEST-ONLY"},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		batch, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 50, ValidDays: 1, Note: "短效手工批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		curNow = curNow.Add(25 * time.Hour)
		if _, err := svc.GetAccount(ctx, acc.ID); err != nil {
			t.Fatal(err)
		}
		var totalGranted float64
		if err := store.SQL.QueryRowContext(ctx, `SELECT cu_total_granted FROM accounts WHERE id = ?`, acc.ID).Scan(&totalGranted); err != nil {
			t.Fatal(err)
		}
		if totalGranted != 0 {
			t.Fatalf("未印证手工批自然到期后 cu_total_granted 应归零，实际=%.2f", totalGranted)
		}
		// 后续手工删批不应双减或报错。
		if _, err := svc.DeleteBatch(ctx, acc.ID, batch.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		if err := store.SQL.QueryRowContext(ctx, `SELECT cu_total_granted FROM accounts WHERE id = ?`, acc.ID).Scan(&totalGranted); err != nil {
			t.Fatal(err)
		}
		if totalGranted != 0 {
			t.Fatalf("删已缩减过期批后 cu_total_granted 异常：%.2f", totalGranted)
		}
	})

	t.Run("路径2_零余到期后ShrinkGrantedIDs仍能撤回未印证授信", func(t *testing.T) {
		now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
		bs := cu.Batches{
			{ID: "b-man", GrantedCU: 50, RemainingCU: 0, GrantedAt: "2026-12-01T00:00:00Z", ExpiresAt: "2026-12-02T00:00:00Z"},
		}
		bs.Prepare(now)
		shrunk := bs.ShrinkGrantedIDs(50, map[string]bool{"b-man": true})
		if shrunk != 50 || bs[0].GrantedCU != 0 {
			t.Fatalf("ShrinkGrantedIDs 跳过了已过期零余手工批：shrunk=%.2f granted=%.2f", shrunk, bs[0].GrantedCU)
		}
	})

	t.Run("对照_官方已印证过期批次清理不误减且已耗尽未过期未印证手工批清理会同步扣减", func(t *testing.T) {
		curNow := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return curNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "官方与已耗尽手工批对照", Email: "s65-p2032c@example.invalid", Role: "compute",
			CredentialsJSON: map[string]any{"access_token": "FAKE-P2032C-TEST-ONLY"},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 写入 1 笔官方已印证过期批次（granted=100, rem=0）+ 1 笔未印证已耗尽手工批（granted=40, rem=0）。
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
			VALUES
				('bat-official-exp', ?, 100, 0, '2026-11-01T00:00:00Z', '2026-11-15T00:00:00Z', '谷歌官方首次同步余额'),
				('bat-manual-zero', ?, 40, 0, '2026-12-01T00:00:00Z', '2026-12-30T00:00:00Z', '未印证手工批')`,
			acc.ID, acc.ID,
		); err != nil {
			t.Fatal(err)
		}
		snap, _ := json.Marshal(officialBalanceSnapshot{ManualBatchIDs: []string{"bat-manual-zero"}})
		if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET cu_balance = 0, cu_total_granted = 140, last_cu_official_snapshot = ? WHERE id = ?`, string(snap), acc.ID); err != nil {
			t.Fatal(err)
		}
		deleted, err := svc.DeleteExpiredBatches(ctx, acc.ID, "admin")
		if err != nil || deleted != 2 {
			t.Fatalf("应清理 2 笔过期/已耗尽批次，实际 deleted=%d err=%v", deleted, err)
		}
		var totalGranted float64
		if err := store.SQL.QueryRowContext(ctx, `SELECT cu_total_granted FROM accounts WHERE id = ?`, acc.ID).Scan(&totalGranted); err != nil {
			t.Fatal(err)
		}
		if totalGranted != 100 {
			t.Fatalf("官方已印证批次应保留 100 且未印证已耗尽手工批应扣减 40，实际 cu_total_granted=%.2f", totalGranted)
		}
	})
}

// TestS65P2033LedgerRangeQueryUsesCompositeIndex 验证 P2-033（S64-A14-05）：
// settlementEntries 与 cu.StopCharges 改写为 created_at 范围比较后，SQLite EXPLAIN QUERY PLAN 命中三列复合索引裁剪。
func TestS65P2033LedgerRangeQueryUsesCompositeIndex(t *testing.T) {
	ctx := context.Background()
	_, store, _, _ := newTestEnv(t, core.ModeLive)

	srcLedger, err := os.ReadFile("billing_ledger.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(srcLedger), "substr(trim(created_at),1,10)") {
		t.Fatal("billing_ledger.go 仍包含破坏复合索引的 substr(trim(created_at),1,10)")
	}
	srcStop, err := os.ReadFile(filepath.Join("..", "cu", "stop_charges.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(srcStop), "substr(trim(created_at),1,10)") {
		t.Fatal("cu/stop_charges.go 仍包含破坏复合索引的 substr(trim(created_at),1,10)")
	}

	rows, err := store.SQL.QueryContext(ctx, `EXPLAIN QUERY PLAN
		SELECT id, node_id, gpu_type, cu_consumed, created_at FROM ledger_records
		WHERE account_id = 'acc-1' AND mode = 'live' AND created_at >= '2026-12-16' AND created_at < '2026-12-21'
		  AND ((note LIKE '节点停机估算%' AND cu_consumed > 0) OR (note LIKE '停机估算冲回%' AND cu_consumed < 0))`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "\n")
	}
	if !strings.Contains(plan.String(), "idx_ledger_account_mode_created") || !strings.Contains(plan.String(), "created_at>?") {
		t.Fatalf("账本范围查询未命中三列索引范围裁剪，执行计划：\n%s", plan.String())
	}
}

// TestS65P2034MergeObservedEntitlementsUnlocksSubscriptionProbe 验证 P2-034（A15-02）：
// 并发合并新就绪配额项目与空项目探测失败结果后，新项目绝不能被锁死 24 小时。
func TestS65P2034MergeObservedEntitlementsUnlocksSubscriptionProbe(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	prevRaw := `{}`
	currBytes, _ := json.Marshal(entitlementCache{
		AsyncQuotaProject: "colab-nexus-newlyready",
		AsyncQuotaSource:  AsyncQuotaSourceAuto,
		AsyncAPIStatus:    AsyncQuotaStatusReady,
		AsyncCheckedAt:    formatISOUTC(now),
	})
	nextRaw := decodeEntitlements(prevRaw).observeWithQuotaProject(&colab.CCUInfo{
		SubscriptionStatus: "api_disabled",
	}, now, true, "")

	merged, ok := mergeObservedEntitlements(prevRaw, string(currBytes), nextRaw, true)
	if !ok {
		t.Fatal("mergeObservedEntitlements 应成功合并")
	}
	got := decodeEntitlements(merged)
	if !got.subscriptionDueForProject(now.Add(10*time.Minute), "colab-nexus-newlyready") {
		t.Fatalf("新就绪配额项目的订阅探测被误锁死 24 小时：%+v", got)
	}
}

// TestS65P2035CancelCLIWebLoginUnblocksAliasModeSwitchAndCancelEnv 验证 P2-035（A15-03）：
// CancelCLIWebLogin 后以同别名在「新建 ↔ 定向重授权」间切换不得被 409 阻塞 30 分钟，且提供显式取消环境接口。
func TestS65P2035CancelCLIWebLoginUnblocksAliasModeSwitchAndCancelEnv(t *testing.T) {
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	t.Cleanup(svc.Shutdown)
	accID, _ := seedS58CLIAccount(t, svc, store, "主力A", "s65-a1503@example.invalid", "compute")

	// 1) 先以同别名「主力A」发起新建环境并取消登录，再立即改用定向重授权，不得被 409 阻塞。
	envNew, err := svc.startCLIEnvironmentForAccount(ctx, "主力A", "")
	if err != nil {
		t.Fatalf("创建新建环境失败：%v", err)
	}
	if _, err := svc.CancelCLIWebLogin(ctx, envNew.EnvironmentID); err != nil {
		t.Fatalf("CancelCLIWebLogin 失败：%v", err)
	}
	envReauth, err := svc.startCLIEnvironmentForAccount(ctx, "主力A", accID)
	if err != nil {
		t.Fatalf("取消登录后同别名切换定向重授权被 409 阻塞：%v", err)
	}
	if envReauth.EnvironmentID == envNew.EnvironmentID {
		t.Fatal("切换模式后应创建新环境而非复用旧环境")
	}

	// 2) 反向：显式废除定向重授权环境后立即切回新建，同时物理目录已回收。
	reauthDir, err := checkedCLIProfile(svc.settings.DataDir, envReauth.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelCLIEnvironment(ctx, envReauth.EnvironmentID); err != nil {
		t.Fatalf("显式取消环境失败：%v", err)
	}
	if st, err := svc.cliEnvironmentStatus(ctx, envReauth.EnvironmentID); !errors.Is(err, ErrNotFound) && (err != nil || st.Status != "expired") {
		t.Fatalf("显式取消环境后应已清理或置为 expired，实际：%+v err=%v", st, err)
	}
	if _, statErr := os.Stat(reauthDir); !os.IsNotExist(statErr) {
		t.Fatalf("显式取消环境后临时目录应已回收，实际 statErr=%v", statErr)
	}
	if _, err := svc.startCLIEnvironmentForAccount(ctx, "主力A", ""); err != nil {
		t.Fatalf("取消环境后同别名新建仍失败：%v", err)
	}
}
