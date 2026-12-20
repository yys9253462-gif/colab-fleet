package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS65_Cross_CliRuntimeFixes 验证本组独占文件 internal/app/cli_runtime.go 与 racer_adapter.go 承接的三项跨组协作修复：
// 1）S64-A9-03（cli_runtime.go:62-64）：BootstrapCLIQuotaProject 遇错误但底层已建项目时透传 ProjectID 防孤儿项目；
// 2）S64-A10-05 / S64-A14-01（cli_runtime.go:176）：attachCLIQuotaProject 调用 MarkAccountQuotaProjectStaleForProject 保护新手动项目；
// 3）A11-02（cli_runtime.go:1072-1084 与 racer_adapter.go:398-406）：有旁路映射但配额项目临时清空时，
//
//	严禁跳过公开删除直接假停机并销毁 .nexus-public-runtimes.json 映射。
func TestS65_Cross_CliRuntimeFixes(t *testing.T) {
	t.Run("A9-03_BootstrapCLIQuotaProject遇错仍回传已建ProjectID", func(t *testing.T) {
		app, _ := cliRuntimeFixture(t)
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		bridge.quotaBootstrapFn = func(ctx context.Context, profile *colab.CLIProfile, preferred string) (*colab.QuotaProjectBootstrapResult, error) {
			return &colab.QuotaProjectBootstrapResult{
				ProjectID: "colab-nexus-new999",
				Source:    "auto",
				Status:    colab.QuotaStatusUnavailable,
				Message:   "已建项目但启用超时",
			}, context.DeadlineExceeded
		}
		res, err := bridge.BootstrapCLIQuotaProject(t.Context(), "acc-cli-rt", "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("期望保留超时错误，实际 err=%v", err)
		}
		if res == nil || res.ProjectID != "colab-nexus-new999" {
			t.Fatalf("S64-A9-03 复现：BootstrapCLIQuotaProject 报错时丢失已建项目编号：res=%+v", res)
		}
	})

	t.Run("A10-05_attachCLIQuotaProject调用按项目精准失效回调不误伤新手动项目", func(t *testing.T) {
		app, _ := cliRuntimeFixture(t)
		// 数据库中管理员刚配置了新的健康手动配额项目 manual-healthy-02
		if _, err := app.Store.SQL.ExecContext(t.Context(), `
			UPDATE accounts SET colab_entitlements = ? WHERE id = 'acc-cli-rt'
		`, `{"async_api_status":"ready","async_quota_project":"manual-healthy-02","async_quota_source":"manual","manual_quota_project":"manual-healthy-02"}`); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		profile, err := bridge.loadCLIProfileRaw(t.Context(), "acc-cli-rt")
		if err != nil {
			t.Fatal(err)
		}
		bridge.attachCLIQuotaProject(t.Context(), "acc-cli-rt", profile, false)

		// 模拟迟到的旧项目 colab-old-01 返回 403 SERVICE_DISABLED 触发失效回调
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
				_, _ = w.Write([]byte(`{"email":"cli-fixture@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Service disabled","details":[{"reason":"SERVICE_DISABLED"}]}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		// 直接用 profile 上挂好的失效机制通过真实旧项目名触发：先将 profile 指向旧项目再走异步 403
		colab.OverrideNativeEndpointsForTest(t, srv.URL)
		colab.ResetAsyncQuotaLimiterForTest(t)
		// 通过在目录写合法 token.json 让其可触发原生异步请求
		dir := filepath.Join(app.Settings.DataDir, "cli_profiles", "cli-0000000000000000000000000000000a")
		if err := os.MkdirAll(filepath.Join(dir, ".config", "colab-cli"), 0o700); err != nil {
			t.Fatal(err)
		}
		tokJSON := `{"token":"FAKE-A1005-TOK-TEST-ONLY","refresh_token":"FAKE-A1005-RT-TEST-ONLY","token_uri":"` + colab.DefaultGoogleTokenURL + `","client_id":"FAKE-CID","expiry":"` + time.Now().UTC().Add(time.Hour).Format(time.RFC3339) + `"}`
		if err := os.WriteFile(filepath.Join(dir, ".config", "colab-cli", "token.json"), []byte(tokJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		profile.SetQuotaProject("colab-old-01")
		_, _ = profile.AllocateViaProxyWithReceipt(t.Context(), "nexus-s65-stale", "G4", false, nil, &colab.AllocationReceipt{})

		proj, _, st := app.Accounts.ResolveAccountQuotaProject(t.Context(), "acc-cli-rt")
		if proj != "manual-healthy-02" || st != accounts.AsyncQuotaStatusReady {
			t.Fatalf("S64-A10-05 复现：旧项目失效回调误抹管理员新配手动项目！got proj=%q status=%q", proj, st)
		}
	})

	t.Run("A11-02_有旁路映射但配额项目清空时禁止假停机并销毁旁路映射", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		const ep = "gpu-g4-s-s65a1102"
		const pubID = "nexus-s65-a1102-bill"
		nowISO := time.Now().UTC().Format(time.RFC3339)
		if _, err := app.Store.SQL.ExecContext(t.Context(), `
			INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, cli_session_name, gpu_type, status, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-s65-a1102', 'live', '无名异步G4', 'colab', 'acc-cli-rt', ?, '', 'G4', 'running', ?, ?, ?)
		`, ep, nowISO, nowISO, nowISO); err != nil {
			t.Fatal(err)
		}
		// 账号配额项目临时清空
		if _, err := app.Store.SQL.ExecContext(t.Context(), `
			UPDATE accounts SET colab_entitlements = '{}' WHERE id = 'acc-cli-rt'
		`); err != nil {
			t.Fatal(err)
		}
		// 写入原生 token.json 并模拟旧清单滞后返空（使 StopAdopted 成功返 nil）
		if err := os.MkdirAll(filepath.Join(dir, ".config", "colab-cli"), 0o700); err != nil {
			t.Fatal(err)
		}
		tokJSON := `{"token":"FAKE-A1102-TOK-TEST-ONLY","refresh_token":"FAKE-A1102-RT-TEST-ONLY","token_uri":"` + colab.DefaultGoogleTokenURL + `","client_id":"FAKE-CID","expiry":"` + time.Now().UTC().Add(time.Hour).Format(time.RFC3339) + `"}`
		if err := os.WriteFile(filepath.Join(dir, ".config", "colab-cli", "token.json"), []byte(tokJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
				_, _ = w.Write([]byte(`{"email":"cli-fixture@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		colab.OverrideNativeEndpointsForTest(t, srv.URL)

		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		bridge.rememberPublicRuntimeID(t.Context(), "acc-cli-rt", ep, pubID)
		cli, err := bridge.loadCLIProfileRaw(t.Context(), "acc-cli-rt")
		if err != nil {
			t.Fatal(err)
		}
		cli.SetQuotaProject("")

		// 路径 1：releaseAdoptedCLI（cli_runtime.go:1072-1084）
		verified, relErr := bridge.releaseAdoptedCLI(t.Context(), cli, pool.ReleaseRuntimeRequest{
			NodeID:             "node-s65-a1102",
			AccountID:          "acc-cli-rt",
			ColabEndpoint:      ep,
			EnforceDoubleCheck: true,
		})
		if relErr == nil || !errors.Is(relErr, pool.ErrStopNotVerified) || verified {
			t.Fatalf("A11-02 复现(cli_runtime)：配额项目清空时带旁路映射的卡不得假停机成功！verified=%v err=%v", verified, relErr)
		}
		if gotPub := bridge.lookupPublicRuntimeID(t.Context(), "acc-cli-rt", ep); gotPub != pubID {
			t.Fatalf("A11-02 复现(cli_runtime)：旁路映射被提前销毁！got=%q want=%q", gotPub, pubID)
		}

		// 路径 2：racer_adapter.go:398-406（先移除 pool_nodes 让其通过 ErrInPool 检查以测匿名复核释放）
		if _, err := app.Store.SQL.ExecContext(t.Context(), `DELETE FROM pool_nodes WHERE id='node-s65-a1102'`); err != nil {
			t.Fatal(err)
		}
		verified2, relErr2 := bridge.Release(t.Context(), racer.ReleaseRequest{
			Reviewed:           true,
			Mode:               "live",
			AccountID:          "acc-cli-rt",
			ColabEndpoint:      ep,
			EnforceDoubleCheck: true,
		})
		if relErr2 == nil || !errors.Is(relErr2, pool.ErrStopNotVerified) || verified2 {
			t.Fatalf("A11-02 复现(racer_adapter)：配额项目清空时带旁路映射的卡不得假停机成功！verified=%v err=%v", verified2, relErr2)
		}
		if gotPub := bridge.lookupPublicRuntimeID(t.Context(), "acc-cli-rt", ep); gotPub != pubID {
			t.Fatalf("A11-02 复现(racer_adapter)：旁路映射被提前销毁！got=%q want=%q", gotPub, pubID)
		}
	})
}
