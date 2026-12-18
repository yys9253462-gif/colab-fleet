package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// seedS58NativeCLIAccount 在测试应用中构造一个完整的原生官方命令行账号（带加密库记录与明文钥匙串测试凭据），
// 确保全部测试均离线命中本地 httptest 服务器，绝不触碰外部网络。
func seedS58NativeCLIAccount(t *testing.T, a *Application, accountID, email, envID string, cuBalance float64) string {
	t.Helper()
	ctx := t.Context()
	now := core.UTCNowISO()
	farExpiry := time.Now().UTC().Add(2 * time.Hour).Format("2006-01-02T15:04:05Z")

	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", exePath)

	profilesRoot := filepath.Join(a.Settings.DataDir, "cli_profiles")
	profileDir := filepath.Join(profilesRoot, envID)
	if err := os.MkdirAll(profilesRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(profilesRoot, 0o700)
	_ = os.Chmod(profileDir, 0o700)

	// 写入 keyrings.alt 兼容格式明文测试凭据（均为假值占位符，绝非真实密钥）。
	krDir := filepath.Join(profileDir, ".local", "share", "python_keyring")
	if err := os.MkdirAll(krDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credJSON, err := json.Marshal(map[string]any{
		"token":         "FAKE-S58-NATIVE-ACCESS-TOKEN-TEST-ONLY",
		"refresh_token": "FAKE-S58-NATIVE-REFRESH-TOKEN-TEST-ONLY",
		"token_uri":     "https://oauth2.example.invalid/token",
		"client_id":     "FAKE-S58-CLIENT-ID-TEST-ONLY",
		"client_secret": "FAKE-S58-CLIENT-SECRET-TEST-ONLY",
		"scopes":        []string{colab.GoogleColabScope, "https://www.googleapis.com/auth/userinfo.email", "https://www.googleapis.com/auth/cloud-platform"},
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	encodedCred := base64.StdEncoding.EncodeToString(credJSON)
	iniBody := fmt.Sprintf("[google_2Dcolab_2Dcli]\noauth_5Ftoken = %s\n", encodedCred)
	if err := os.WriteFile(filepath.Join(krDir, "keyring_pass.cfg"), []byte(iniBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "settings.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cli_profile_dir, created_at, updated_at)
		VALUES (?, '原生异步号', ?, 'pro_plus', 'compute', 'active', ?, ?, ?, ?)`,
		accountID, email, cuBalance, envID, now, now,
	); err != nil {
		t.Fatalf("插入原生命令行测试账号失败：%v", err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id, balance_synced, login_revision)
		VALUES (?, '原生异步号', ?, 'registered', ?, 1, 1)`,
		envID, farExpiry, accountID,
	); err != nil {
		t.Fatalf("插入命令行环境记录失败：%v", err)
	}
	return profileDir
}

// TestS58EndToEndAsyncBridgeLifecycle 端到端跨包验收：
//  1. 首次对未引导账号抢卡零阻塞走同步通道发车，并在后台静默完成配额项目懒引导与落库；
//  2. 下轮抢卡自动注入已就绪配额头 → 走异步 POST /v1beta/runtimes + 轮询 → 落盘真实隧道端点与旁路 PublicRuntimeID →
//     事件流输出「异步通道」且严守 ManagedCLI=true, PublicV1Beta=false；
//  3. 释放兜底：清空内存缓存模拟重启后，传统 /tun/m/unassign 返回 500 失败时自动通过旁路 PublicRuntimeID 调
//     DELETE /v1beta/runtimes/{id} 并经单锁二次离线核验确认释放成功；
//  4. 账号同步（SyncAccount）透传已就绪配额项目头到 /v1beta/subscription 恢复 PRO_PLUS 档位识别；
//  5. 403 降级回退：异步接口返回 HTTP 403 SERVICE_DISABLED 时当场无缝降级回退同步 /tun/m/assign 拿卡成功、
//     事件流输出「异步通道配额失效已回退同步通道」且自动将账号配额缓存标为 unavailable 并清理内存缓存。
func TestS58EndToEndAsyncBridgeLifecycle(t *testing.T) {
	ctx := t.Context()
	const (
		accID      = "acc-s58-e2e"
		accEmail   = "s58-e2e@example.invalid"
		envID      = "cli-58585858585858585858585858585858"
		quotaProj  = "colab-nexus-auto88"
		realTunnel = "gpu-g4-s-s58e2e001"
		syncTunnel = "m-s-s58fallback002"
	)

	var (
		mu                   sync.Mutex
		activeAssignments    []map[string]any
		publicDeleted        map[string]bool
		lastPublicRuntimeID  string
		async403Mode         atomic.Bool
		unassignFailMode     atomic.Bool
		seenBootstrapHeader  atomic.Bool
		seenSubQuotaHeader   atomic.Bool
		seenAsyncPostHeader  atomic.Bool
		seenDeletePubCalled  atomic.Int32
		seenSyncAssignCalled atomic.Int32
		opPollCount          atomic.Int32
		releaseBoot          = make(chan struct{})
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tokeninfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": accEmail,
				"scope": colab.GoogleColabScope + " https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/cloud-platform",
			})
		case r.URL.Path == "/v1/projects" && r.Method == http.MethodGet:
			select {
			case <-releaseBoot:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []map[string]any{{"projectId": quotaProj, "lifecycleState": "ACTIVE"}},
			})
		case r.URL.Path == "/v1/projects/"+quotaProj+"/services/colaboratory.googleapis.com" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "ENABLED"})
		case r.URL.Path == "/v1beta/runtimespecs" && r.Method == http.MethodGet:
			if r.Header.Get(colab.HeaderGoogleUserProject) == quotaProj {
				seenBootstrapHeader.Store(true)
			}
			_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
		case r.URL.Path == "/v1beta/subscription" && r.Method == http.MethodGet:
			if r.Header.Get(colab.HeaderGoogleUserProject) == quotaProj {
				seenSubQuotaHeader.Store(true)
			}
			_, _ = w.Write([]byte(`{"tier":"SUBSCRIPTION_TIER_PRO_PLUS"}`))
		case r.URL.Path == "/tun/m/ccu-info" && r.Method == http.MethodGet:
			mu.Lock()
			cnt := len(activeAssignments)
			mu.Unlock()
			_, _ = fmt.Fprintf(w, ")]}'\n"+`{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":%d,"eligibleGpus":["G4","T4"]}`, cnt)
		case r.URL.Path == "/tun/m/assignments" && r.Method == http.MethodGet:
			mu.Lock()
			list := make([]map[string]any, len(activeAssignments))
			copy(list, activeAssignments)
			mu.Unlock()
			raw, _ := json.Marshal(map[string]any{"assignments": list})
			_, _ = w.Write(append([]byte(")]}'\n"), raw...))
		case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
			if r.Header.Get(colab.HeaderGoogleUserProject) == quotaProj {
				seenAsyncPostHeader.Store(true)
			}
			if async403Mode.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"SERVICE_DISABLED for project"}}`))
				return
			}
			rtID := r.URL.Query().Get("runtimeId")
			mu.Lock()
			if publicDeleted == nil {
				publicDeleted = make(map[string]bool)
			}
			delete(publicDeleted, rtID)
			lastPublicRuntimeID = rtID
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "operations/op-" + rtID, "done": false})
		case strings.HasPrefix(r.URL.Path, "/v1/operations/op-") && r.Method == http.MethodGet:
			opName := strings.TrimPrefix(r.URL.Path, "/v1/")
			n := opPollCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"name": opName, "done": n >= 2})
		case strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/") && r.Method == http.MethodGet:
			rtID := strings.TrimPrefix(r.URL.Path, "/v1beta/runtimes/")
			mu.Lock()
			deleted := publicDeleted[rtID]
			if !deleted {
				activeAssignments = []map[string]any{{
					"endpoint":    realTunnel,
					"accelerator": "G4",
					"variant":     1,
					"runtimeProxyInfo": map[string]any{
						"url":                   "https://runtime.example.invalid",
						"token":                 "FAKE-S58-PROXY-TOKEN-TEST-ONLY",
						"tokenExpiresInSeconds": 3600,
					},
				}}
			}
			mu.Unlock()
			if deleted {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"runtime deleted"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "runtimes/" + rtID,
				"runtimeSpec": map[string]string{
					"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD",
				},
				"connectionInfo": map[string]string{
					"endpoint":   realTunnel,
					"url":        "https://runtime.example.invalid",
					"token":      "FAKE-S58-PROXY-TOKEN-TEST-ONLY",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		case strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/") && r.Method == http.MethodDelete:
			if r.Header.Get(colab.HeaderGoogleUserProject) != quotaProj {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			rtID := strings.TrimPrefix(r.URL.Path, "/v1beta/runtimes/")
			seenDeletePubCalled.Add(1)
			mu.Lock()
			if publicDeleted == nil {
				publicDeleted = make(map[string]bool)
			}
			publicDeleted[rtID] = true
			activeAssignments = nil
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/") && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-unassign-test"}`))
		case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/") && r.Method == http.MethodPost:
			if unassignFailMode.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`internal tunnel unassign error`))
				return
			}
			mu.Lock()
			activeAssignments = nil
			mu.Unlock()
			_, _ = w.Write([]byte(")]}'\n{}"))
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-sync-assign-test"}`))
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
			seenSyncAssignCalled.Add(1)
			mu.Lock()
			activeAssignments = []map[string]any{{
				"endpoint":    syncTunnel,
				"accelerator": "G4",
				"variant":     1,
				"runtimeProxyInfo": map[string]any{
					"url":                   "https://sync-runtime.example.invalid",
					"token":                 "FAKE-S58-SYNC-PROXY-TOKEN-TEST-ONLY",
					"tokenExpiresInSeconds": 3600,
				},
			}}
			mu.Unlock()
			_, _ = w.Write([]byte(")]}'\n" + `{"endpoint":"` + syncTunnel + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://sync-runtime.example.invalid","token":"FAKE-S58-SYNC-PROXY-TOKEN-TEST-ONLY","tokenExpiresInSeconds":3600}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)

	// 1a. 首次对未引导账号抢卡零阻塞直接走同步通道发车，并在后台静默触发配额项目懒引导。
	firstRes, firstErr := a.bridge.Allocate(ctx, racer.AllocateRequest{
		AccountID:    accID,
		AccountAlias: "原生异步号",
		GPUPriority:  []string{"G4-Blackwell-96GB"},
		IsDirect:     true,
		Mode:         string(core.ModeLive),
	})
	if firstErr != nil || firstRes == nil || firstRes.ColabEndpoint != syncTunnel || !firstRes.ManagedCLI || firstRes.PublicV1Beta {
		t.Fatalf("首次未引导账号零阻塞同步抢卡失败或结果异常：res=%+v err=%v", firstRes, firstErr)
	}
	if seenSyncAssignCalled.Load() != 1 {
		t.Fatalf("期望首轮未就绪时直接走 1 次同步 /tun/m/assign，实际=%d", seenSyncAssignCalled.Load())
	}
	if verifiedFirst, relFirstErr := a.bridge.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
		AccountID:          accID,
		ColabEndpoint:      syncTunnel,
		CLISessionName:     firstRes.CLISessionName,
		EnforceDoubleCheck: true,
		Mode:               string(core.ModeLive),
	}); relFirstErr != nil || !verifiedFirst {
		t.Fatalf("释放首轮同步测试实例失败：verified=%t err=%v", verifiedFirst, relFirstErr)
	}
	// 放行后台非阻塞懒引导并等待其落库完成。
	close(releaseBoot)
	bootDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(bootDeadline) {
		gotProj, gotSrc, gotStatus := a.Accounts.ResolveAccountQuotaProject(ctx, accID)
		if gotProj == quotaProj && gotSrc == accounts.AsyncQuotaSourceAuto && gotStatus == accounts.AsyncQuotaStatusReady {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	gotProj, gotSrc, gotStatus := a.Accounts.ResolveAccountQuotaProject(ctx, accID)
	if gotProj != quotaProj || gotSrc != accounts.AsyncQuotaSourceAuto || gotStatus != accounts.AsyncQuotaStatusReady {
		t.Fatalf("后台懒引导结果未正确落库：proj=%q src=%q status=%q", gotProj, gotSrc, gotStatus)
	}

	// 1b. 下轮抢卡自动注入已就绪配额头 → 走异步接口分配 G4 并记录旁路 PublicRuntimeID。
	var asyncEvents []racer.AllocationAttempt
	res, err := a.bridge.Allocate(ctx, racer.AllocateRequest{
		AccountID:    accID,
		AccountAlias: "原生异步号",
		GPUPriority:  []string{"G4-Blackwell-96GB"},
		IsDirect:     true,
		Mode:         string(core.ModeLive),
		OnAttempt:    func(step racer.AllocationAttempt) { asyncEvents = append(asyncEvents, step) },
	})
	if err != nil {
		t.Fatalf("端到端异步抢卡失败：%v", err)
	}
	if res == nil || res.ColabEndpoint != realTunnel || !res.ManagedCLI || res.PublicV1Beta || res.CLISessionName == "" {
		t.Fatalf("异步命令行分配结果违背契约或互斥不变量：%+v", res)
	}
	if !seenBootstrapHeader.Load() || !seenAsyncPostHeader.Load() {
		t.Fatalf("配额项目请求头未完整贯通：bootstrap=%t asyncPost=%t", seenBootstrapHeader.Load(), seenAsyncPostHeader.Load())
	}
	sawAsyncStart, sawAsyncWin := false, false
	for _, ev := range asyncEvents {
		if ev.Outcome == "started" && strings.Contains(ev.Detail, "异步通道") {
			sawAsyncStart = true
		}
		if ev.Outcome == "allocated" && strings.Contains(ev.Detail, "异步通道") && strings.Contains(ev.Detail, "官方 CLI 会话确认已分配 G4") {
			sawAsyncWin = true
		}
	}
	if !sawAsyncStart || !sawAsyncWin {
		t.Fatalf("抢卡事件流未清晰输出异步通道标识：%+v", asyncEvents)
	}

	// 2. 验证释放兜底（清空内存映射模拟进程重启，仅靠私有旁路文件找回 PublicRuntimeID；传统 /tun/m/unassign 报 500 时走 DeletePublicRuntime + 二次核验）。
	a.bridge.publicRuntimeMu.Lock()
	clear(a.bridge.publicRuntimeIDs)
	a.bridge.publicRuntimeMu.Unlock()
	unassignFailMode.Store(true)

	verified, relErr := a.bridge.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
		AccountID:          accID,
		ColabEndpoint:      realTunnel,
		CLISessionName:     res.CLISessionName,
		EnforceDoubleCheck: true,
		Mode:               string(core.ModeLive),
	})
	if relErr != nil || !verified {
		t.Fatalf("PublicRuntimeID 兜底释放应成功并完成二次核验：verified=%t err=%v", verified, relErr)
	}
	if seenDeletePubCalled.Load() != 1 {
		t.Fatalf("期望触发 1 次公开接口兜底删除，实际=%d", seenDeletePubCalled.Load())
	}
	mu.Lock()
	savedRTID := lastPublicRuntimeID
	mu.Unlock()
	if savedRTID == "" {
		t.Fatal("未记录异步公开运行时编号")
	}

	// 3. 验证账号同步（SyncAccount）透传已就绪配额项目头到 /v1beta/subscription 恢复 PRO_PLUS 档位识别。
	syncRes, syncErr := a.Accounts.SyncAccount(ctx, accID, "test")
	if syncErr != nil {
		t.Fatalf("账号同步失败：%v", syncErr)
	}
	if !seenSubQuotaHeader.Load() {
		t.Fatal("账号同步未向 /v1beta/subscription 透传已就绪的配额项目头")
	}
	if syncRes.Account.Entitlements == nil || syncRes.Account.Entitlements.SubscriptionTier != "pro_plus" {
		t.Fatalf("账号同步未借由配额项目头恢复真实订阅档位：%+v", syncRes.Account.Entitlements)
	}

	// 4. 验证异步接口 403 SERVICE_DISABLED 时当场无缝降级回退同步通道，事件流标明「同步回退」且自动将账号配额标为失效。
	// 同账号刚刚完成一次异步申请，测试内显式重置 62 秒单号节流窗以覆盖 403 失效回退分支。
	colab.ResetAsyncQuotaLimiterForTest(t)
	unassignFailMode.Store(false)
	async403Mode.Store(true)
	var fallbackEvents []racer.AllocationAttempt
	fallbackRes, fbErr := a.bridge.Allocate(ctx, racer.AllocateRequest{
		AccountID:    accID,
		AccountAlias: "原生异步号",
		GPUPriority:  []string{"G4-Blackwell-96GB"},
		IsDirect:     true,
		Mode:         string(core.ModeLive),
		OnAttempt:    func(step racer.AllocationAttempt) { fallbackEvents = append(fallbackEvents, step) },
	})
	if fbErr != nil || fallbackRes == nil || fallbackRes.ColabEndpoint != syncTunnel || !fallbackRes.ManagedCLI || fallbackRes.PublicV1Beta {
		t.Fatalf("403 降级回退同步分配失败或结果异常：res=%+v err=%v", fallbackRes, fbErr)
	}
	if seenSyncAssignCalled.Load() != 2 {
		t.Fatalf("期望 403 后无缝降级追加调用 1 次同步 /tun/m/assign（累计 2 次），实际=%d", seenSyncAssignCalled.Load())
	}
	sawFallbackLog := false
	for _, ev := range fallbackEvents {
		if ev.Outcome == "allocated" && strings.Contains(ev.Detail, "回退同步通道") {
			sawFallbackLog = true
		}
	}
	if !sawFallbackLog {
		t.Fatalf("降级回退后事件流未输出同步回退标识：%+v", fallbackEvents)
	}
	staleProj, _, staleStatus := a.Accounts.ResolveAccountQuotaProject(ctx, accID)
	if staleProj != "" || staleStatus != accounts.AsyncQuotaStatusUnavailable {
		t.Fatalf("403 降级后账号配额项目未标记失效：proj=%q status=%q", staleProj, staleStatus)
	}
}

// TestS58ZeroCUT4RemainsStrictSyncWithoutAsyncQuota 验证 0 CU T4 路径即使在账号配置了配额项目时，
// 也严格走原有直连同步通道，绝不向 /v1beta/runtimes 发起异步请求。
func TestS58ZeroCUT4RemainsStrictSyncWithoutAsyncQuota(t *testing.T) {
	ctx := t.Context()
	const (
		accID    = "acc-s58-zerocu"
		accEmail = "s58-zerocu@example.invalid"
		envID    = "cli-59595959595959595959595959595959"
	)

	var (
		asyncCalls atomic.Int32
		syncCalls  atomic.Int32
		assigned   atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tokeninfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": accEmail,
				"scope": colab.GoogleColabScope + " https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/cloud-platform",
			})
		case r.URL.Path == "/v1beta/runtimes":
			asyncCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/tun/m/ccu-info":
			cnt := 0
			if assigned.Load() {
				cnt = 1
			}
			_, _ = fmt.Fprintf(w, ")]}'\n"+`{"currentBalance":0,"consumptionRateHourly":0,"assignmentsCount":%d,"eligibleGpus":["T4"]}`, cnt)
		case r.URL.Path == "/tun/m/assignments":
			if !assigned.Load() {
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
				return
			}
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"m-s-zerocu-t4","accelerator":"T4","variant":1}]}`))
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-zero-cu"}`))
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
			syncCalls.Add(1)
			assigned.Store(true)
			_, _ = w.Write([]byte(")]}'\n" + `{"endpoint":"m-s-zerocu-t4","accelerator":"T4","runtimeProxyInfo":{"url":"https://zero.example.invalid","token":"FAKE-ZERO-TOK-TEST-ONLY","tokenExpiresInSeconds":3600}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 0)
	// 为 exactUsage 提供同目录 python 替身，离线跑通完整 ZeroCUT4 链路并校验绝不触发异步通道。
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binBytes, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	cliBin := filepath.Join(binDir, "colab"+suffix)
	for _, dst := range []string{cliBin, filepath.Join(binDir, "python"+suffix)} {
		if err := os.WriteFile(dst, binBytes, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", cliBin)
	for k, v := range map[string]string{
		"fixture-sessions": "",
		"fixture-before":   `{"balance":0,"rate":0,"count":0}`,
		"fixture-after":    `{"balance":0,"rate":0,"count":1}`,
	} {
		if err := os.WriteFile(filepath.Join(profileDir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 人为给账号配置全局兜底配额项目，验证 ZeroCUT4 依然强制清空并走同步通道。
	if _, err := a.Store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings(key, value_json, updated_at) VALUES (?, '"colab-nexus-global01"', ?)`,
		accounts.GlobalAsyncQuotaSettingKey, core.UTCNowISO(),
	); err != nil {
		t.Fatal(err)
	}

	var events []racer.AllocationAttempt
	res, err := a.bridge.Allocate(ctx, racer.AllocateRequest{
		AccountID:   accID,
		GPUPriority: []string{"T4-16GB"},
		ZeroCUT4:    true,
		IsDirect:    true,
		Mode:        string(core.ModeLive),
		OnAttempt:   func(step racer.AllocationAttempt) { events = append(events, step) },
	})
	if err != nil || res == nil || res.ColabEndpoint != "m-s-zerocu-t4" || !res.ManagedCLI || res.PublicV1Beta {
		t.Fatalf("0 CU T4 同步分配失败：res=%+v err=%v", res, err)
	}
	if asyncCalls.Load() != 0 || syncCalls.Load() != 1 {
		t.Fatalf("0 CU T4 必须严格走同步通道：async=%d sync=%d", asyncCalls.Load(), syncCalls.Load())
	}
	for _, ev := range events {
		if strings.Contains(ev.Detail, "异步通道") {
			t.Fatalf("0 CU T4 不应进入异步通道：%+v", ev)
		}
	}
}

// TestS58ReviewCLIHandlesAsyncEndpointPrefixAndPendingOperation 验证 reviewCLI 防双扣闭环：
// 1. 线索暂记 nexus- 公开运行时前缀、云端返回唯一同名会话与真实隧道端点时，能精准认领并更新绑定端点；
// 2. 线索仍带未决异步 Operation 且云端清单暂为空时，必须标记 Uncertain 禁止按空清单提前放行二次申请。
func TestS58ReviewCLIHandlesAsyncEndpointPrefixAndPendingOperation(t *testing.T) {
	t.Run("同名UUID会话兼容nexus前缀并绑定真实隧道端点", func(t *testing.T) {
		req := racer.ReviewRequest{
			AccountID: "acc-rev-1",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli", Endpoints: []string{}},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-session-001",
				Endpoint:    "nexus-public-rt-001",
				Accelerator: "G4",
			}},
		}
		rows := []colab.CLIListedSession{{
			Name:        "nexus-session-001",
			Endpoint:    "gpu-g4-s-real001",
			Accelerator: "G4",
		}}
		info := &colab.CCUInfo{CurrentBalance: 300, ConsumptionRateHourly: 12.35, AssignmentsCount: 1}
		out := racer.ReviewSnapshot{Kind: "cli"}
		if err := reviewCLI(req, &out, rows, info); err != nil {
			t.Fatalf("reviewCLI 报错：%v", err)
		}
		if out.Uncertain || len(out.Owned) != 1 || len(out.BoundClaims) != 1 {
			t.Fatalf("期望精确认领同名会话且非 Uncertain：%+v", out)
		}
		if out.Owned[0].ColabEndpoint != "gpu-g4-s-real001" || out.BoundClaims[0].Endpoint != "gpu-g4-s-real001" {
			t.Fatalf("未更新绑定为真实隧道端点：owned=%+v bound=%+v", out.Owned[0], out.BoundClaims[0])
		}
	})

	t.Run("未认领线索携带未决异步操作时保持Uncertain防双扣", func(t *testing.T) {
		req := racer.ReviewRequest{
			AccountID: "acc-rev-2",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli", Endpoints: []string{}},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-session-002",
				Operation:   "operations/op-inflight-002",
				Accelerator: "G4",
			}},
		}
		info := &colab.CCUInfo{CurrentBalance: 300, ConsumptionRateHourly: 0, AssignmentsCount: 0}
		out := racer.ReviewSnapshot{Kind: "cli"}
		if err := reviewCLI(req, &out, nil, info); err != nil {
			t.Fatalf("reviewCLI 报错：%v", err)
		}
		if !out.Uncertain {
			t.Fatal("存在未决异步后台操作时必须保持 Uncertain，严禁按空清单提前放行二次申请")
		}
	})
}
