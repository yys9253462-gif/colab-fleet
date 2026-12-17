// 本文件补齐第 1 轮核心死角测试：cli_runtime.go 全链路桩件测试（含 60s 缓存与删号主动驱逐）、排水态 SSE/WS 返 503 与 CSP 安全头校验。
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestMain 在子进程被模拟为官方 colab CLI 执行时拦截 --config 参数，跨平台免外部依赖运行 cli_runtime.go 全路径。
func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == "-I" && os.Args[2] == "-c" {
		os.Exit(runExactUsageFixture())
	}
	if len(os.Args) >= 4 && os.Args[1] == "--config" {
		os.Exit(runAppCLIFixture(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func runAppCLIFixture(args []string) int {
	dir := filepath.Dir(args[1])
	if len(args) == 6 && strings.Join(args[2:], " ") == "--auth adc --public-api whoami" && os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") == filepath.Join(dir, "web-adc.json") {
		args = append(args[:2], "whoami")
	}
	if len(args) == 6 && args[2] == "drivemount" {
		return runDriveFixture(dir)
	}
	statePath := filepath.Join(dir, "fixture-sessions")
	body, err := os.ReadFile(statePath)
	if err != nil {
		return 2
	}
	sessions := strings.TrimSpace(string(body))
	subCmd := args[2]
	if trace, err := os.OpenFile(filepath.Join(dir, "fixture-command-log"), os.O_WRONLY|os.O_APPEND, 0600); err == nil {
		fmt.Fprintln(trace, subCmd)
		trace.Close()
	}

	// 计数调用次数，供测试断言 60 秒核验缓存生效及驱逐后重新调用。
	if subCmd == "whoami" {
		cntPath := filepath.Join(dir, "whoami-count")
		cur, _ := os.ReadFile(cntPath)
		_ = os.WriteFile(cntPath, append(cur, '1'), 0600)
		emailBytes, _ := os.ReadFile(filepath.Join(dir, "fixture-email"))
		email := strings.TrimSpace(string(emailBytes))
		if email == "" {
			email = "cli-fixture@example.invalid"
		}
		fmt.Printf("Email:  %s\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory\n", email)
		return 0
	}

	switch subCmd {
	case "usage":
		if _, err := os.Stat(filepath.Join(dir, "fixture-usage-failed")); err == nil {
			return 1
		}
		n := 0
		rate := 0.0
		if sessions != "" {
			n = len(strings.Split(sessions, "\n"))
			rate = 1.96
		}
		if _, err := os.Stat(filepath.Join(dir, "fixture-usage-lag")); err == nil {
			n++
		}
		if _, err := os.Stat(filepath.Join(dir, "fixture-usage-behind")); err == nil {
			n, rate = 0, 0
		}
		fmt.Printf("Current balance: 88.5 compute units\nUsage rate: %.2f/hr\nActive assignments: %d\n", rate, n)
		return 0
	case "sessions":
		// 超时复核第 4 次用量确认之后，只有下一轮申请前的清单出现无名迟到实例。
		if mode, _ := os.ReadFile(filepath.Join(dir, "fixture-new-mode")); string(mode) == "late-after-timeout" {
			calls, _ := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
			if strings.Count(string(calls), "usage\n") == 5 {
				sessions = "[?] late-before-round | Hardware: G4 | Shape: STANDARD | Variant: GPU"
				if os.WriteFile(statePath, []byte(sessions+"\n"), 0600) != nil || os.WriteFile(filepath.Join(dir, "fixture-new-mode"), nil, 0600) != nil {
					return 2
				}
			}
		}
		if sessions == "" {
			fmt.Println("[colab] No active sessions found on server.")
		} else {
			fmt.Println(sessions)
		}
		return 0
	case "new":
		if len(args) < 7 || args[3] != "-s" || args[5] != "--gpu" {
			return 2
		}
		modeBytes, _ := os.ReadFile(filepath.Join(dir, "fixture-new-mode"))
		switch strings.TrimSpace(string(modeBytes)) {
		case "s54-p111-win-and-503", "s54-p111-ratelimit-and-503", "s54-p111-ratelimit-and-dead-proxy":
			return runS54P111CLINewFixture(dir, strings.TrimSpace(string(modeBytes)), args[4], args[6])
		case "review-uncertain-peer":
			if err := os.WriteFile(filepath.Join(dir, "entered-"+args[4]), nil, 0600); err != nil {
				return 2
			}
			end := time.Now().Add(10 * time.Second)
			for {
				names, _ := filepath.Glob(filepath.Join(dir, "entered-*"))
				if len(names) >= 2 {
					break
				}
				if time.Now().After(end) {
					return 2
				}
				time.Sleep(5 * time.Millisecond)
			}
			if args[6] == "G4" {
				fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. capacity temporarily unavailable.")
				return 1
			}
			return 2
		case "parallel-round":
			return runRacerCLINewFixture(dir, args[4], args[6])
		case "empty-g4":
			if args[6] == "G4" {
				fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating G4. capacity temporarily unavailable.")
				return 1
			}
		case "timeout-first", "late-after-timeout":
			if args[6] == "G4" {
				fmt.Fprintln(os.Stderr, "[colab] Allocation request for G4 GPU timed out (timeout=45). Run colab sessions to check.")
				return 1
			}
		case "ratelimit":
			fmt.Fprintln(os.Stderr, "[colab] Allocation refused (precondition failed). This can mean too many active sessions.")
			return 1
		case "nocap":
			fmt.Fprintln(os.Stderr, "[colab] Backend returned HTTP 503 while allocating L4. capacity temporarily unavailable.")
			return 1
		case "reject-h100":
			if args[6] == "H100" {
				fmt.Fprintln(os.Stderr, "[colab] Backend rejected accelerator 'H100'.")
				return 1
			}
		case "reject-all":
			fmt.Fprintf(os.Stderr, "[colab] Backend rejected accelerator '%s'.\n", args[6])
			return 1
		case "proxy-dial-fail":
			// 经由环境变量中注入的本地代理桥真实发起一次目标白名单请求，触发代理拨号失败且零字节发往上游。
			proxyClient := &http.Client{
				Timeout:   5 * time.Second,
				Transport: &http.Transport{Proxy: http.ProxyFromEnvironment},
			}
			_, _ = proxyClient.Get("https://colab.research.google.com/tun/m/assign")
			fmt.Fprintln(os.Stderr, "requests.exceptions.ProxyError: Cannot connect to proxy.")
			return 1
		}
		f, err := os.OpenFile(statePath, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return 2
		}
		fmt.Fprintf(f, "[%s] m-s-ep-%s | Hardware: %s | Shape: STANDARD | Variant: GPU\n", args[4], args[4][:6], args[6])
		_ = f.Close()
		return 0
	case "stop":
		if len(args) != 5 || args[3] != "-s" {
			return 2
		}
		if _, err := os.Stat(filepath.Join(dir, "fixture-still-active")); err == nil {
			return 0
		}
		// 官方 0.8.1 优先匹配本地名称，仅当没有同名会话时才按云端端点释放。
		byName := strings.Contains("\n"+sessions, "\n["+args[4]+"] ")
		var keep []string
		for _, line := range strings.Split(sessions, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "["+args[4]+"]") ||
				(!byName && strings.Contains(trimmed, "] "+args[4]+" |")) {
				continue
			}
			keep = append(keep, trimmed)
		}
		_ = os.WriteFile(statePath, []byte(strings.Join(keep, "\n")+"\n"), 0600)
		return 0
	default:
		return 2
	}
}

func cliRuntimeFixture(t *testing.T) (*Application, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	binPath, err := os.Executable()
	if err != nil {
		t.Fatalf("获取测试可执行文件路径失败: %v", err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", binPath)

	application, err := New(ctx, core.Settings{
		Role:         core.RoleAll,
		Mode:         core.ModeLive,
		DataDir:      tmp,
		DBPath:       filepath.Join(tmp, "cli_rt.db"),
		VaultDir:     filepath.Join(tmp, "vault"),
		MasterKeyEnv: "FAKE-CLIRT-KEY-TEST-ONLY",
	})
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	t.Cleanup(func() { _ = application.Close() })

	// 准备合规的 CLI 环境目录（置于 DataDir/cli_profiles/<id> 下以满足 NativeCLIProfile 路径校验）。
	envID := "cli-0000000000000000000000000000000a"
	profileDir := filepath.Join(tmp, "cli_profiles", envID)
	if err := os.MkdirAll(profileDir, 0700); err != nil {
		t.Fatalf("创建模拟 CLI 环境目录失败: %v", err)
	}
	_ = os.WriteFile(filepath.Join(profileDir, "fixture-sessions"), []byte(""), 0600)
	_ = os.WriteFile(filepath.Join(profileDir, "fixture-email"), []byte("cli-fixture@example.invalid"), 0600)

	nowISO := core.UTCNowISO()
	_, err = application.Store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cli_profile_dir, created_at, updated_at)
		VALUES ('acc-cli-rt', '原生测试号', 'cli-fixture@example.invalid', 'pro', 'compute', 'active', 88.5, ?, ?, ?)`,
		envID, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入原生账号失败: %v", err)
	}
	_, err = application.Store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, account_id, result_status, balance_synced, expires_at)
		VALUES (?, '原生测试号', 'acc-cli-rt', 'registered', 1, '2099-01-01T00:00:00Z')`,
		envID)
	if err != nil {
		t.Fatalf("注册原生环境失败: %v", err)
	}
	return application, profileDir
}

func TestR1CLIRuntimeFullCoverageCacheAndEviction(t *testing.T) {
	ctx := t.Context()
	application, profileDir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(application.Store, application.Vault, application.Accounts, application.Tunnels)
	application.Accounts.SetOnAccountMutated(bridge.EvictAccountCLICache)

	// 1. 首次调用 accountCLI 触发真实 WhoAmI 校验；60 秒内二次调用命中缓存不再跑 WhoAmI。
	cli1, err := bridge.accountCLI(ctx, "acc-cli-rt")
	if err != nil || cli1 == nil {
		t.Fatalf("首次 accountCLI 失败: cli=%v err=%v", cli1, err)
	}
	cli2, err := bridge.accountCLI(ctx, "acc-cli-rt")
	if err != nil || cli2 == nil {
		t.Fatalf("缓存命中 accountCLI 失败: err=%v", err)
	}
	cnt1, _ := os.ReadFile(filepath.Join(profileDir, "whoami-count"))
	if len(cnt1) != 1 {
		t.Fatalf("60 秒核验缓存未生效，期望 whoami 调用 1 次实际 %d 次", len(cnt1))
	}

	// 2. 更新账号后通过 onAccountMutated 自动驱逐 cliVerifyCache，再次调用应重新校验。
	newNote := "更新备注触发缓存驱逐"
	if _, err := application.Accounts.UpdateAccount(ctx, "acc-cli-rt", accounts.AccountUpdateInput{Note: &newNote}, "admin"); err != nil {
		t.Fatalf("更新账号失败: %v", err)
	}
	if _, err := bridge.accountCLI(ctx, "acc-cli-rt"); err != nil {
		t.Fatalf("驱逐后重载 accountCLI 失败: %v", err)
	}
	cnt2, _ := os.ReadFile(filepath.Join(profileDir, "whoami-count"))
	if len(cnt2) != 2 {
		t.Fatalf("更新账号后未主动驱逐 cliVerifyCache，期望 whoami=2 实际 %d", len(cnt2))
	}

	// 3. 热路径快速加载 accountCLIUnverifiedFast 跳过外部 WhoAmI（计数仍为 2）。
	fastCLI, err := bridge.accountCLIUnverifiedFast(ctx, "acc-cli-rt")
	if err != nil || fastCLI == nil {
		t.Fatalf("accountCLIUnverifiedFast 失败: err=%v", err)
	}
	cnt3, _ := os.ReadFile(filepath.Join(profileDir, "whoami-count"))
	if len(cnt3) != 2 {
		t.Fatalf("热路径快速加载不应触发 WhoAmI，实际 %d", len(cnt3))
	}

	// 4. allocateCLI 正向分配 + scanCLI 回填 CLISessionName + findCLIRuntime 命中 + releaseCLI 停机并复核消失。
	allocRes, err := allocateCLI(ctx, cli1, racer.AllocateRequest{
		AccountID:   "acc-cli-rt",
		GPUPriority: []string{"L4-24GB"},
		RegionLabel: "测试区",
	})
	if err != nil || allocRes == nil || allocRes.CLISessionName == "" || allocRes.ColabEndpoint == "" {
		t.Fatalf("allocateCLI 正向分配失败: res=%+v err=%v", allocRes, err)
	}

	scanned, err := scanCLI(ctx, cli1)
	if err != nil || len(scanned) != 1 || scanned[0].CLISessionName != allocRes.CLISessionName {
		t.Fatalf("scanCLI 未正确回填 CLISessionName: scanned=%+v err=%v", scanned, err)
	}

	foundSess, err := findCLIRuntime(ctx, cli1, allocRes.ColabEndpoint)
	if err != nil || foundSess == nil || foundSess.Name != allocRes.CLISessionName {
		t.Fatalf("findCLIRuntime 查找失败: found=%+v err=%v", foundSess, err)
	}

	// 反向验证：传入不匹配的会话名时 releaseCLI 必须拒绝误杀。
	if _, err := releaseCLI(ctx, cli1, pool.ReleaseRuntimeRequest{
		ColabEndpoint:      allocRes.ColabEndpoint,
		CLISessionName:     "wrong-session-name",
		EnforceDoubleCheck: true,
	}); !errors.Is(err, pool.ErrStopNotVerified) {
		t.Fatalf("会话名不匹配时应返回 ErrStopNotVerified，实际 %v", err)
	}

	verified, err := releaseCLI(ctx, cli1, pool.ReleaseRuntimeRequest{
		ColabEndpoint:      allocRes.ColabEndpoint,
		CLISessionName:     allocRes.CLISessionName,
		EnforceDoubleCheck: true,
	})
	if err != nil || !verified {
		t.Fatalf("releaseCLI 正常停机失败: verified=%v err=%v", verified, err)
	}
	// 停机后再查应返回 nil 且再调 releaseCLI 幂等成功。
	if after, err := findCLIRuntime(ctx, cli1, allocRes.ColabEndpoint); err != nil || after != nil {
		t.Fatalf("停机后会话应已消失: after=%+v err=%v", after, err)
	}

	// 5. allocateCLI 限流与无容量映射分支验证。
	_ = os.WriteFile(filepath.Join(profileDir, "fixture-new-mode"), []byte("ratelimit"), 0600)
	if _, err := allocateCLI(ctx, cli1, racer.AllocateRequest{AccountID: "acc-cli-rt", GPUPriority: []string{"L4"}}); err == nil {
		t.Fatal("限流场景必须返回 RateLimitError")
	} else {
		var rlErr *racer.RateLimitError
		if !errors.As(err, &rlErr) || rlErr.StatusCode != http.StatusPreconditionFailed {
			t.Fatalf("限流错误映射异常: %T %v", err, err)
		}
	}
	_ = os.WriteFile(filepath.Join(profileDir, "fixture-new-mode"), []byte("nocap"), 0600)
	if _, err := allocateCLI(ctx, cli1, racer.AllocateRequest{AccountID: "acc-cli-rt", GPUPriority: []string{"L4"}}); !errors.Is(err, colab.ErrNoCapacity) {
		t.Fatalf("无容量场景应返 ErrNoCapacity，实际 %v", err)
	}

	// 6. 反向验证：CLI 登录邮箱与账号登记邮箱不匹配时必须拦截。
	_ = os.WriteFile(filepath.Join(profileDir, "fixture-email"), []byte("other-user@example.invalid"), 0600)
	bridge.EvictAccountCLICache("acc-cli-rt")
	if _, err := bridge.accountCLI(ctx, "acc-cli-rt"); err == nil || !strings.Contains(err.Error(), "不同") {
		t.Fatalf("CLI 邮箱不匹配时必须拦截，实际 err=%v", err)
	}

	// 7. 补齐过期缓存清理与隧道开启前提校验覆盖，消除 cli_runtime.go 全部 0% 函数。
	bridge.cliVerifyMu.Lock()
	bridge.cliVerifyCache["expired-acc"] = cliVerifyCacheEntry{}
	bridge.pruneExpiredCLICacheLocked(bridge.cliVerifyCache["expired-acc"].expiresAt.Add(1))
	_, expiredStill := bridge.cliVerifyCache["expired-acc"]
	bridge.cliVerifyMu.Unlock()
	if expiredStill {
		t.Fatal("pruneExpiredCLICacheLocked 未清理已过期缓存项")
	}
	if canOpenColabTunnel(colab.TunnelConnectOptions{}) {
		t.Fatal("空隧道参数 canOpenColabTunnel 应返 false")
	}
	if !canOpenColabTunnel(colab.TunnelConnectOptions{CLIProfile: cli1, CLISessionName: "nexus-r1"}) {
		t.Fatal("带 CLIProfile 与会话名的参数 canOpenColabTunnel 应返 true")
	}
}

func TestCLITimeoutDoesNotStartSecondGPU(t *testing.T) {
	dir := privateCLITempDir(t)
	for name, value := range map[string]string{"fixture-new-mode": "timeout-first", "fixture-sessions": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := colab.NewCLIProfile(bin, dir)
	if err != nil {
		t.Fatal(err)
	}
	result, err := allocateCLI(t.Context(), profile, racer.AllocateRequest{GPUPriority: []string{"G4-Blackwell-96GB", "L4-24GB"}})
	if result != nil || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("首选 G4 未收到回执时应停止申请，实际中签=%t，错误=%v", result != nil, err)
	}
}

func TestR1DrainingRejectsNewSSEAndWSWith503AndCSPHeader(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	application, err := New(ctx, core.Settings{
		Role:         core.RoleAll,
		Mode:         core.ModeSimulation,
		DBPath:       filepath.Join(tmp, "drain503.db"),
		VaultDir:     filepath.Join(tmp, "vault"),
		MasterKeyEnv: "FAKE-DRAIN503-KEY-TEST-ONLY",
	})
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	t.Cleanup(func() { _ = application.Close() })

	tok, _, err := application.Auth.SetupAdmin(ctx, "FAKE-DRAIN503-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}

	// 1. 验证首页与 API 响应均附带合理 CSP 安全头且不拦内联脚本与 blob/data 媒体。
	recHome := httptest.NewRecorder()
	application.Router.ServeHTTP(recHome, httptest.NewRequest(http.MethodGet, "/", nil))
	csp := recHome.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "object-src 'none'") || !strings.Contains(csp, "frame-ancestors 'self'") || !strings.Contains(csp, "blob:") {
		t.Fatalf("CSP 安全头缺失关键防线或媒体兼容项: %q", csp)
	}

	// 2. 触发停机排水态后，新连 SSE（/api/racer/stream）与 WebSocket（/api/workbench/ws/{id}）均必须立刻返回 503。
	application.MarkShuttingDown()

	sseTicket, _, _, err := application.Auth.IssueStreamTicket("racer_sse", tok)
	if err != nil {
		t.Fatalf("签发 SSE 票据失败: %v", err)
	}
	recSSE := httptest.NewRecorder()
	application.Router.ServeHTTP(recSSE, httptest.NewRequest(http.MethodGet, "/api/racer/stream?ticket="+sseTicket, nil))
	if recSSE.Code != http.StatusServiceUnavailable {
		t.Fatalf("停机排水态新连 SSE 应严返 503，实际 %d body=%s", recSSE.Code, recSSE.Body.String())
	}

	wsTicket, _, _, err := application.Auth.IssueStreamTicket("workbench_ws", tok)
	if err != nil {
		t.Fatalf("签发 WS 票据失败: %v", err)
	}
	recWS := httptest.NewRecorder()
	application.Router.ServeHTTP(recWS, httptest.NewRequest(http.MethodGet, "/api/workbench/ws/node-any?ticket="+wsTicket, nil))
	if recWS.Code != http.StatusServiceUnavailable {
		t.Fatalf("停机排水态新连 WebSocket 应严返 503，实际 %d body=%s", recWS.Code, recWS.Body.String())
	}
}

func TestFindCLIRuntimeAfterSessionPrune(t *testing.T) {
	const notice = "[colab] Pruned 1 stale local session(s)."
	const endpoint = "gpu-test-running"
	const active = "[owner] " + endpoint + " | Hardware: G4 | Shape: STANDARD | Variant: GPU"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		reply     string
		wantFound bool
	}{
		{"仍有目标实例", notice + "\n" + active, true},
		{"只有清理提示", notice, false},
		{"目标行之后清单截断", notice + "\n" + active + "\n[other] incomplete", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateCLITempDir(t)
			if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte(tc.reply), 0600); err != nil {
				t.Fatal(err)
			}
			profile, err := colab.NewCLIProfile(executable, dir)
			if err != nil {
				t.Fatal(err)
			}
			found, err := findCLIRuntime(t.Context(), profile, endpoint)
			if tc.wantFound {
				if err != nil || found == nil || found.Name != "owner" || found.Endpoint != endpoint {
					t.Fatalf("有效清单未找到在线实例：found=%v err=%v", found, err)
				}
			} else if err == nil || found != nil {
				t.Fatalf("不完整清单应返回核验错误：found=%v err=%v", found, err)
			}
		})
	}
}
