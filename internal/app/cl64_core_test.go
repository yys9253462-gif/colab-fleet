package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func seedCL64NativeTokenJSON(t *testing.T, dir string) {
	t.Helper()
	cfgDir := filepath.Join(dir, ".config", "colab-cli")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokJSON, _ := json.Marshal(map[string]any{
		"token":         "FAKE-CL64-APP-TOK-TEST-ONLY",
		"refresh_token": "FAKE-CL64-APP-RT-TEST-ONLY",
		"token_uri":     colab.DefaultGoogleTokenURL,
		"client_id":     "FAKE-CL64-APP-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})
	if err := os.WriteFile(filepath.Join(cfgDir, "token.json"), tokJSON, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestCL64_B03_04_MissingBaselineStillQueriesPoolAndMatchesExactClaims 验证 B03-04：
// 缺少发起前基线（Baseline == nil）且存在未闭合线索时，ReviewAllocation 严禁一刀切早退：
// 1）必须查询显卡池并在 out.Registered 中返回在池端点；
// 2）必须继续核对云端具名会话与精确端点，在 out.Owned 中找回多余计费卡供引擎止损释放；
// 3）云端仅剩在池卡且快照健康一致时返回 nil 错误与 out.Uncertain=true，绝不误报 ErrCLIUsageRead；
// 4）对无名未知卡绝不走按型号启发式误认领。
func TestCL64_B03_04_MissingBaselineStillQueriesPoolAndMatchesExactClaims(t *testing.T) {
	const pooledEP = "gpu-g4-s-cl64pooled"
	const extraEP = "gpu-g4-s-cl64extra"
	const anonEP = "gpu-g4-s-cl64anon"

	var mode atomic.Int32 // 1=在池+具名多余卡，2=仅在池卡，3=在池+无名未知卡
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"cli-fixture@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			switch mode.Load() {
			case 1:
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[
					{"endpoint":"` + pooledEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-pooled.prod.colab.dev","token":"FAKE-P-TEST-ONLY","tokenExpiresInSeconds":3600}},
					{"endpoint":"` + extraEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-extra.prod.colab.dev","token":"FAKE-E-TEST-ONLY","tokenExpiresInSeconds":3600}}
				]}`))
			case 2:
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[
					{"endpoint":"` + pooledEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-pooled.prod.colab.dev","token":"FAKE-P-TEST-ONLY","tokenExpiresInSeconds":3600}}
				]}`))
			default:
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[
					{"endpoint":"` + pooledEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-pooled.prod.colab.dev","token":"FAKE-P-TEST-ONLY","tokenExpiresInSeconds":3600}},
					{"endpoint":"` + anonEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-anon.prod.colab.dev","token":"FAKE-A-TEST-ONLY","tokenExpiresInSeconds":3600}}
				]}`))
			}
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			cnt := 2
			if mode.Load() == 2 {
				cnt = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"currentBalance":        500,
				"consumptionRateHourly": 12.0,
				"assignmentsCount":      cnt,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	app, dir := cliRuntimeFixture(t)
	seedCL64NativeTokenJSON(t, dir)

	// 写入本地会话索引，令 extraEP 对应具名会话 nexus-cl64-extra。
	sessRaw, _ := json.Marshal(map[string]any{
		"nexus-cl64-extra": map[string]any{"endpoint": extraEP, "accelerator": "G4"},
	})
	if err := os.WriteFile(filepath.Join(dir, "sessions.json"), sessRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	nowISO := time.Now().UTC().Format(time.RFC3339)
	if _, err := app.Store.SQL.ExecContext(t.Context(), `
		INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, gpu_type, status, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-cl64-b0304', 'live', '在池G4', 'colab', 'acc-cli-rt', ?, 'G4', 'running', ?, ?, ?)
	`, pooledEP, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)

	// 场景 1：缺基线但存在在池卡 + 具名多余卡 -> 返回 Registered 与精确找回的 Owned，保持 Uncertain=true。
	mode.Store(1)
	snap1, err := bridge.ReviewAllocation(t.Context(), racer.ReviewRequest{
		AccountID: "acc-cli-rt",
		Mode:      "live",
		Baseline:  nil,
		Claims: []racer.ReviewClaim{{
			Kind:        "cli",
			Name:        "nexus-cl64-extra",
			Accelerator: "G4",
			ObservedAt:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("场景 1 不应报错：%v", err)
	}
	if !slices.Contains(snap1.Registered, pooledEP) {
		t.Fatalf("B03-04 复现：缺基线早退导致未查显卡池，Registered=%v", snap1.Registered)
	}
	if len(snap1.Owned) != 1 || snap1.Owned[0].ColabEndpoint != extraEP {
		t.Fatalf("B03-04 复现：缺基线未能精确找回具名多余卡，Owned=%+v", snap1.Owned)
	}
	if !snap1.Uncertain {
		t.Fatal("缺基线必须保持 Uncertain=true 禁止空读解除隔离")
	}

	// 场景 2：缺基线且云端仅剩在池卡（本地 sessions.json 与云端一致）-> 返回 nil 错、Registered 完整且 Uncertain=true。
	if err := os.Remove(filepath.Join(dir, "sessions.json")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	mode.Store(2)
	snap2, err := bridge.ReviewAllocation(t.Context(), racer.ReviewRequest{
		AccountID: "acc-cli-rt",
		Mode:      "live",
		Baseline:  nil,
		Claims: []racer.ReviewClaim{{
			Kind:        "cli",
			Name:        "nexus-cl64-missing",
			Accelerator: "G4",
			ObservedAt:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("场景 2 缺基线但快照健康不应误报 ErrCLIUsageRead：%v", err)
	}
	if !slices.Contains(snap2.Registered, pooledEP) || len(snap2.Owned) != 0 || !snap2.Uncertain {
		t.Fatalf("场景 2 断言失败：Registered=%v Owned=%+v Uncertain=%v", snap2.Registered, snap2.Owned, snap2.Uncertain)
	}

	// 场景 3：缺基线且云端存在无名未知卡 -> 绝不走无名启发式误认领。
	mode.Store(3)
	snap3, err := bridge.ReviewAllocation(t.Context(), racer.ReviewRequest{
		AccountID: "acc-cli-rt",
		Mode:      "live",
		Baseline:  nil,
		Claims: []racer.ReviewClaim{{
			Kind:        "cli",
			Name:        "nexus-cl64-missing",
			Accelerator: "G4",
			ObservedAt:  time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatalf("场景 3 不应报错：%v", err)
	}
	if len(snap3.Owned) != 0 || !snap3.Uncertain {
		t.Fatalf("场景 3 缺基线绝不允许启发式认领无名卡：Owned=%+v Uncertain=%v", snap3.Owned, snap3.Uncertain)
	}
}

// TestCL64_B03_08_CLI4xxRequiresHTTPCompleteExcludes408AndJoinsCause 验证 B03-08：
// 1）CLI 线索在 HTTPComplete=false、HTTP 408 Request Timeout 或非结构化 HTML 4xx 时绝不可提前闭合删除防双计费线索；
// 2）进入待核对兜底时必须用 errors.Join 保留原始错误链；
// 3）完整且结构化的非 408 4xx 仍安全闭合线索。
func TestCL64_B03_08_CLI4xxRequiresHTTPCompleteExcludes408AndJoinsCause(t *testing.T) {
	// 通过真实 httptest 响应构造非结构化 HTML 403 *colab.APIError（验证 unstructuredBody=true）。
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><body>403 Proxy Forbidden</body></html>`))
	}))
	defer htmlSrv.Close()
	cli, err := colab.NewClient(colab.ClientOptions{BaseURL: htmlSrv.URL, HTTPClient: htmlSrv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, unstructured403Err := cli.ListAssignments(t.Context(), "FAKE-CL64-TOK-TEST-ONLY")
	var checkAPI *colab.APIError
	if !errors.As(unstructured403Err, &checkAPI) || !checkAPI.IsUnstructuredBody() {
		t.Fatalf("前置条件失败：期望拿到非结构化 *colab.APIError，实际=%v", unstructured403Err)
	}

	origCancel := errors.New("上游原始取消原因")
	cases := []struct {
		name         string
		receipt      colab.AllocationReceipt
		cause        error
		wantResolved bool
		wantJoinOrig bool
	}{
		{
			name:         "截断4xx未收完完整响应绝不闭合且保留原错",
			receipt:      colab.AllocationReceipt{Started: true, HTTPStatus: http.StatusBadRequest, HTTPComplete: false},
			cause:        origCancel,
			wantResolved: false,
			wantJoinOrig: true,
		},
		{
			name:         "HTTP_408请求超时绝不闭合且保留原错",
			receipt:      colab.AllocationReceipt{Started: true, HTTPStatus: http.StatusRequestTimeout, HTTPComplete: true},
			cause:        origCancel,
			wantResolved: false,
			wantJoinOrig: true,
		},
		{
			name:         "代理伪造非结构化HTML_403绝不闭合且保留APIError",
			receipt:      colab.AllocationReceipt{Started: true, HTTPStatus: http.StatusForbidden, HTTPComplete: true},
			cause:        unstructured403Err,
			wantResolved: false,
			wantJoinOrig: true,
		},
		{
			name:         "500兜底分支保留原始错误链不吞错",
			receipt:      colab.AllocationReceipt{Started: true, HTTPStatus: http.StatusInternalServerError, HTTPComplete: true},
			cause:        context.Canceled,
			wantResolved: false,
			wantJoinOrig: true,
		},
		{
			name:         "完整结构化400客户端拒绝安全闭合线索",
			receipt:      colab.AllocationReceipt{Started: true, HTTPStatus: http.StatusBadRequest, HTTPComplete: true},
			cause:        &colab.APIError{StatusCode: http.StatusBadRequest, Message: "参数无效"},
			wantResolved: true,
			wantJoinOrig: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resolvedCalled bool
			ac := &allocationClaim{
				claim:    racer.ReviewClaim{Kind: "cli", Name: "nexus-cl64-claim"},
				recorded: true,
			}
			req := racer.AllocateRequest{
				AccountID: "acc-b0308",
				OnReviewClaim: func(c racer.ReviewClaim) error {
					if c.Resolved {
						resolvedCalled = true
					}
					return nil
				},
			}
			gotErr := ac.resolve(req, tc.receipt, tc.cause)
			if resolvedCalled != tc.wantResolved {
				t.Fatalf("线索闭合状态不符：got=%v want=%v err=%v", resolvedCalled, tc.wantResolved, gotErr)
			}
			if !tc.wantResolved {
				if !errors.Is(gotErr, colab.ErrRuntimeCleanupUnconfirmed) {
					t.Fatalf("未闭合分支必须包含 ErrRuntimeCleanupUnconfirmed，实际=%v", gotErr)
				}
				if tc.wantJoinOrig && !errors.Is(gotErr, tc.cause) {
					t.Fatalf("B03-08 复现：待核对兜底吞掉了原始错误链：got=%v wantWrapped=%v", gotErr, tc.cause)
				}
			} else if gotErr != nil {
				t.Fatalf("完整结构化 400 闭合后不应返回错误，实际=%v", gotErr)
			}
		})
	}
}

// TestCL64_B03_09_AdoptedCLIReleaseWithDoubleCheckDisabled 验证 B03-09：
// 无名纳管官方命令行卡（cli_session_name=""）在 EnforceDoubleCheck=false 时：
// 1）不再跳过 releaseAdoptedCLI 报「没有匹配会话」必败；
// 2）存在旁路公开映射时将 EnforceDoubleCheck=false 透传至 deleteAndConfirmPublicRuntime，执行 DELETE 后跳过 404 核验并返回 (false, nil)。
func TestCL64_B03_09_AdoptedCLIReleaseWithDoubleCheckDisabled(t *testing.T) {
	const adoptedEP = "gpu-g4-s-cl64adopted"
	const pubID = "nexus-cl64-adopted-rt"

	var deleteHits atomic.Int32
	var getAbsentHits atomic.Int32
	var remainsOnline atomic.Bool
	remainsOnline.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"cli-fixture@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+pubID:
			deleteHits.Add(1)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+pubID:
			getAbsentHits.Add(1)
			if remainsOnline.Load() {
				_, _ = w.Write([]byte(`{"name":"runtimes/nexus-cl64-adopted-rt","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4"}}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"not found"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	app, dir := cliRuntimeFixture(t)
	seedCL64NativeTokenJSON(t, dir)

	nowISO := time.Now().UTC().Format(time.RFC3339)
	if _, err := app.Store.SQL.ExecContext(t.Context(), `
		INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, cli_session_name, gpu_type, status, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-cl64-adopted', 'live', '无名纳管卡', 'colab', 'acc-cli-rt', ?, '', 'G4', 'running', ?, ?, ?)
	`, adoptedEP, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Store.SQL.ExecContext(t.Context(), `
		UPDATE accounts SET colab_entitlements = ? WHERE id = 'acc-cli-rt'
	`, `{"async_api_status":"ready","async_quota_project":"colab-nexus-cl64b0309"}`); err != nil {
		t.Fatal(err)
	}

	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	bridge.rememberPublicRuntimeID(t.Context(), "acc-cli-rt", adoptedEP, pubID)

	verified, err := bridge.ReleaseRuntime(t.Context(), pool.ReleaseRuntimeRequest{
		Mode:               "live",
		AccountID:          "acc-cli-rt",
		NodeID:             "node-cl64-adopted",
		ColabEndpoint:      adoptedEP,
		CLISessionName:     "",
		EnforceDoubleCheck: false,
	})
	if err != nil {
		t.Fatalf("B03-09 复现：无名纳管卡在 EnforceDoubleCheck=false 时释放失败：%v", err)
	}
	if verified {
		t.Fatalf("公开映射透传 EnforceDoubleCheck=false 时应跳过 404 核验并返回 verified=false")
	}
	if deleteHits.Load() != 1 || getAbsentHits.Load() != 0 {
		t.Fatalf("期望执行 1 次 DELETE 且 0 次 404 核验：delete=%d getAbsent=%d", deleteHits.Load(), getAbsentHits.Load())
	}
	if left := bridge.lookupPublicRuntimeID(t.Context(), "acc-cli-rt", adoptedEP); left != pubID {
		t.Fatalf("unchecked deletion lost identity: %q", left)
	}
	// New bridge and no sidecar: only the persisted database identity remains.
	sidecarPath := filepath.Join(dir, cliPublicRuntimesSidecarName)
	if err := os.Remove(sidecarPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	bridge = newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	if left := bridge.lookupPublicRuntimeID(t.Context(), "acc-cli-rt", adoptedEP); left != pubID {
		t.Fatalf("restart lost public identity: %q", left)
	}
	req := pool.ReleaseRuntimeRequest{Mode: "live", AccountID: "acc-cli-rt", NodeID: "node-cl64-adopted", ColabEndpoint: adoptedEP, EnforceDoubleCheck: true}
	if yes, err := bridge.ReleaseRuntime(t.Context(), req); yes || err == nil {
		t.Fatalf("DELETE accepted but runtime still online verified=%v err=%v", yes, err)
	}
	if left := bridge.lookupPublicRuntimeID(t.Context(), "acc-cli-rt", adoptedEP); left != pubID {
		t.Fatalf("lost unverified identity %q", left)
	}
	remainsOnline.Store(false)
	if yes, err := bridge.ReleaseRuntime(t.Context(), req); !yes || err != nil {
		t.Fatalf("final structured 404 verified=%v err=%v", yes, err)
	}
	if left := bridge.lookupPublicRuntimeID(t.Context(), "acc-cli-rt", adoptedEP); left != "" {
		t.Fatalf("verified delete retained active mapping %q", left)
	}

}

// TestCL64_B03_12_LoadTunnelOptsForceRefreshKeepsKnownNameAndVerifiesPublicOnline 验证 B03-12：
// 1）库中已有有效 cli_session_name 且存在公开异步映射时，forceRefresh=true 不应依赖滞后的旧 /tun/m/assignments，
//
//	只要公开接口确认仍在线即保留已知会话名成功返回；
//
// 2）公开接口确认已 404 离线时明确报错无会话；
// 3）库中 cli_session_name 为空时改走 FindSessionVerified 核验邮箱，外部切号邮箱失配时报错并驱逐缓存。
func TestCL64_B03_12_LoadTunnelOptsForceRefreshKeepsKnownNameAndVerifiesPublicOnline(t *testing.T) {
	const ep = "gpu-g4-s-cl64tunnel"
	const pubID = "nexus-cl64-tunnel-rt"

	var publicOnline atomic.Bool
	publicOnline.Store(true)
	var tokenEmail atomic.Value
	tokenEmail.Store("cli-fixture@example.invalid")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
			em, _ := tokenEmail.Load().(string)
			_, _ = w.Write([]byte(`{"email":"` + em + `","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			// 刻意模拟旧清单滞后为空，验证有已知会话名且公开在线时不再被旧清单误杀。
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+pubID:
			if publicOnline.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":        "runtimes/" + pubID,
					"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"runtime not found"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	app, dir := cliRuntimeFixture(t)
	seedCL64NativeTokenJSON(t, dir)

	nowISO := time.Now().UTC().Format(time.RFC3339)
	if _, err := app.Store.SQL.ExecContext(t.Context(), `
		INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, cli_session_name, gpu_type, status, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-cl64-tun', 'live', '异步隧道卡', 'colab', 'acc-cli-rt', ?, 'nexus-known-sess', 'G4', 'running', ?, ?, ?)
	`, ep, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Store.SQL.ExecContext(t.Context(), `
		UPDATE accounts SET colab_entitlements = ? WHERE id = 'acc-cli-rt'
	`, `{"async_api_status":"ready","async_quota_project":"colab-nexus-cl64tun"}`); err != nil {
		t.Fatal(err)
	}

	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	bridge.rememberPublicRuntimeID(t.Context(), "acc-cli-rt", ep, pubID)

	// 场景 1：旧清单滞后为空但公开接口确认在线 -> forceRefresh=true 保留已知会话名成功返回。
	opts, src, err := bridge.loadTunnelOpts(t.Context(), "node-cl64-tun", true)
	if err != nil {
		t.Fatalf("B03-12 复现：已知会话名且公开接口在线时 forceRefresh 误报失败：%v", err)
	}
	if src != "colab" || opts.CLISessionName != "nexus-known-sess" {
		t.Fatalf("期望保留已知会话名 nexus-known-sess，实际 src=%q name=%q", src, opts.CLISessionName)
	}

	// 场景 2：公开接口已严格 404 离线 -> 返回无会话错误。
	publicOnline.Store(false)
	if _, _, err := bridge.loadTunnelOpts(t.Context(), "node-cl64-tun", true); err == nil || !strings.Contains(err.Error(), "没有可连接的官方 CLI 会话") {
		t.Fatalf("公开接口确认 404 离线时应返回无会话错误，实际=%v", err)
	}

	// 场景 3：库中 cli_session_name 为空且外部已切号 -> FindSessionVerified 必须抓出邮箱失配。
	if _, err := app.Store.SQL.ExecContext(t.Context(), `UPDATE pool_nodes SET cli_session_name='' WHERE id='node-cl64-tun'`); err != nil {
		t.Fatal(err)
	}
	// 先让 accountCLI 缓存预热后再切号，验证 FindSessionVerified 的单锁邮箱核验兜底。
	tokenEmail.Store("hijacked-other@example.invalid")
	if _, _, err := bridge.loadTunnelOpts(t.Context(), "node-cl64-tun", true); !errors.Is(err, colab.ErrCLIIdentityMismatch) {
		t.Fatalf("空会话名经 FindSessionVerified 遇外部切号应报 ErrCLIIdentityMismatch，实际=%v", err)
	}
}
