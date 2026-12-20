package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS65P004PublicRuntimeKeepAliveAndConfirmAbsent 验证 P0-04（A11-01）：
// 公开异步接口创建的官方 CLI 卡在保活与离线确认时必须先查 /v1beta/runtimes/{id}，
// 绝不能因旧清单 /tun/m/assignments 滞后返空而误杀在线真卡；缺配额项目时也必须失效关闭。
func TestS65P004PublicRuntimeKeepAliveAndConfirmAbsent(t *testing.T) {
	ctx := t.Context()
	const (
		accID     = "acc-s65-p004"
		accEmail  = "s65-p004@example.invalid"
		envID     = "cli-65046504650465046504650465046504"
		quotaProj = "colab-nexus-s65p004"
		tunnelEP  = "gpu-g4-s-s65-p004"
		pubRTID   = "nexus-s65-p004-live"
	)

	var (
		mu            sync.Mutex
		publicAlive   = true
		publicGetHits atomic.Int64
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tokeninfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": accEmail,
				"scope": colab.GoogleColabScope + " https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/cloud-platform",
			})
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0,"eligibleGpus":["G4","T4"]}`))
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/v1beta/runtimes/"+pubRTID && r.Method == http.MethodGet:
			if r.Header.Get(colab.HeaderGoogleUserProject) != quotaProj {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"missing quota project"}}`))
				return
			}
			publicGetHits.Add(1)
			mu.Lock()
			alive := publicAlive
			mu.Unlock()
			if alive {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": "runtimes/" + pubRTID,
					"runtimeSpec": map[string]string{
						"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD",
					},
					"connectionInfo": map[string]string{
						"endpoint":   tunnelEP,
						"url":        "https://runtime.example.invalid",
						"token":      "FAKE-S65-P004-TOK",
						"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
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
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)
	seedS58ReadyQuotaProject(t, a, accID, quotaProj)
	a.bridge.rememberPublicRuntimeID(ctx, accID, tunnelEP, pubRTID)

	t.Run("公开接口在线而旧清单为空时保活与缺席确认绝不误杀", func(t *testing.T) {
		publicGetHits.Store(0)
		ka, err := a.bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{
			NodeID:         "node-s65-p004",
			AccountID:      accID,
			ColabEndpoint:  tunnelEP,
			CLISessionName: "sess-g4-live",
			Mode:           string(core.ModeLive),
		})
		if err != nil || ka.SessionGone || !ka.Alive {
			t.Fatalf("公开接口仍在线时保活误判离线：res=%+v err=%v", ka, err)
		}
		if publicGetHits.Load() < 1 {
			t.Fatalf("保活未优先查询公开接口，publicGetHits=%d", publicGetHits.Load())
		}

		hitsBefore := publicGetHits.Load()
		absent, absErr := a.bridge.ConfirmRuntimeAbsent(ctx, accID, tunnelEP)
		if absErr != nil || absent {
			t.Fatalf("公开接口仍在线时缺席确认误判离线：absent=%t err=%v", absent, absErr)
		}
		if publicGetHits.Load() <= hitsBefore {
			t.Fatalf("缺席确认未查询公开接口，hitsBefore=%d hitsAfter=%d", hitsBefore, publicGetHits.Load())
		}
	})

	t.Run("公开接口返回结构化404且旧清单为空时才确认离线", func(t *testing.T) {
		mu.Lock()
		publicAlive = false
		mu.Unlock()

		absent, absErr := a.bridge.ConfirmRuntimeAbsent(ctx, accID, tunnelEP)
		if absErr != nil || !absent {
			t.Fatalf("双通道均确认离线时应返回 absent=true：absent=%t err=%v", absent, absErr)
		}
		ka, kaErr := a.bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{
			NodeID:         "node-s65-p004",
			AccountID:      accID,
			ColabEndpoint:  tunnelEP,
			CLISessionName: "sess-g4-live",
			Mode:           string(core.ModeLive),
		})
		if kaErr != nil || !ka.SessionGone {
			t.Fatalf("双通道均确认离线时保活应返回 SessionGone=true：res=%+v err=%v", ka, kaErr)
		}
	})

	t.Run("配额项目为空但存在公开旁路映射时必须失效关闭拒绝判离线", func(t *testing.T) {
		mu.Lock()
		publicAlive = true
		mu.Unlock()
		a.Accounts.MarkAccountQuotaProjectStale(ctx, accID, "模拟配额项目临时清空")

		absent, absErr := a.bridge.ConfirmRuntimeAbsent(ctx, accID, tunnelEP)
		if absent || absErr == nil {
			t.Fatalf("缺少配额项目时绝不能判离线：absent=%t err=%v", absent, absErr)
		}
		ka, kaErr := a.bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{
			NodeID:         "node-s65-p004",
			AccountID:      accID,
			ColabEndpoint:  tunnelEP,
			CLISessionName: "sess-g4-live",
			Mode:           string(core.ModeLive),
		})
		if ka.SessionGone || kaErr == nil {
			t.Fatalf("缺少配额项目时保活绝不能判 SessionGone=true：res=%+v err=%v", ka, kaErr)
		}
	})
}

// TestS65P1030ReleasePublicRuntimePreservesSidecarWhenQuotaEmpty 验证 P1-030（A11-02）：
// 配额项目临时清空时释放带旁路映射的非 nexus- 端点，绝不能跳过公开删除返回假停机，更不能销毁旁路映射。
func TestS65P1030ReleasePublicRuntimePreservesSidecarWhenQuotaEmpty(t *testing.T) {
	ctx := t.Context()
	const (
		accID    = "acc-s65-p1030"
		accEmail = "s65-p1030@example.invalid"
		envID    = "cli-65306530653065306530653065306530"
		tunnelEP = "gpu-g4-s-s65-a1102"
		pubRTID  = "nexus-s65-a1102-bill"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tokeninfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": accEmail,
				"scope": colab.GoogleColabScope + " https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/cloud-platform",
			})
		case "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0,"eligibleGpus":["G4","T4"]}`))
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)
	// 先写入旁路映射，再使配额项目为空（模拟运行期 403 标失效或管理员清空）。
	a.bridge.rememberPublicRuntimeID(ctx, accID, tunnelEP, pubRTID)
	a.Accounts.MarkAccountQuotaProjectStale(ctx, accID, "403")

	verified, err := a.bridge.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
		AccountID:          accID,
		ColabEndpoint:      tunnelEP,
		CLISessionName:     "sess-g4-bill",
		EnforceDoubleCheck: true,
		Mode:               string(core.ModeLive),
	})
	if verified || !errors.Is(err, pool.ErrStopNotVerified) {
		t.Fatalf("配额项目为空时释放公开运行时发生假停机：verified=%t err=%v", verified, err)
	}
	if got := a.bridge.lookupPublicRuntimeID(ctx, accID, tunnelEP); got != pubRTID {
		t.Fatalf("未完成公开删除与核验前旁路映射遭到销毁：got=%q want=%q", got, pubRTID)
	}
}

// TestS65P1031CachedRouteInternalDeadlineInvalidatesAndSelfHeals 验证 P1-031（A11-03）：
// 调用方上下文未超时但缓存路由触发底层隧道内部超时时，必须失效热路由缓存并推进代次自愈；
// 同时账号缓存失效必须联动清理受影响节点的热路由缓存。
func TestS65P1031CachedRouteInternalDeadlineInvalidatesAndSelfHeals(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	bridge := a.bridge

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听测试回环端口失败：%v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			// 保持连接挂起直至测试结束，触发隧道内部握手超时。
			defer c.Close()
		}
	}()

	const (
		accID       = "acc-s65-p1031"
		depID       = "dep-s65-p1031"
		nodeID      = "node-s65-p1031"
		endpointURL = "http://runtime.example.invalid"
		protocol    = "openai"
	)
	now := core.UTCNowISO()
	if _, err := a.Store.SQL.ExecContext(t.Context(), `
		INSERT INTO pool_nodes (id, name, account_id, mode, source_type, gpu_type, vram_total_gb, status, last_heartbeat_at, created_at, updated_at)
		VALUES (?, '测试路由自愈卡', ?, 'live', 'colab', 'G4', 96, 'running', ?, ?, ?)`,
		nodeID, accID, now, now, now,
	); err != nil {
		t.Fatalf("插入测试节点失败：%v", err)
	}

	cacheKey := depID + "|" + nodeID + "|" + protocol + "|" + endpointURL
	genBefore := bridge.routeCache.gen(nodeID)
	bridge.routeCache.putIfGen(cacheKey, nodeID, genBefore, resolvedRoute{
		sourceType: "colab",
		opts: colab.TunnelConnectOptions{
			NodeID:           nodeID,
			ProxyURL:         "http://" + ln.Addr().String(),
			ProxyToken:       "FAKE-S65-A1103-TOK",
			SSHUser:          "root",
			HandshakeTimeout: 60 * time.Millisecond,
		},
		remotePort: 8000,
	})

	reqCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, resolveErr := bridge.ResolveEndpointForDeployment(reqCtx, depID, nodeID, endpointURL, protocol)
	if resolveErr == nil {
		t.Fatal("预期解析失败并触发缓存失效回退，但返回 nil")
	}
	if reqCtx.Err() != nil {
		t.Fatalf("测试外层上下文不应超时：%v", reqCtx.Err())
	}
	if genAfter := bridge.routeCache.gen(nodeID); genAfter <= genBefore {
		t.Fatalf("底层隧道内部超时未推进节点路由代次：genBefore=%d genAfter=%d", genBefore, genAfter)
	}
	if _, stillCached := bridge.routeCache.get(cacheKey); stillCached {
		t.Fatal("底层隧道内部超时后坏路由仍滞留在热缓存中")
	}

	// 验证账号缓存失效同步驱逐关联节点的热路由缓存。
	gen2 := bridge.routeCache.gen(nodeID)
	bridge.routeCache.putIfGen(cacheKey, nodeID, gen2, resolvedRoute{
		sourceType: "colab",
		opts:       colab.TunnelConnectOptions{NodeID: nodeID, ProxyURL: endpointURL, ProxyToken: "FAKE-TOK"},
		remotePort: 8000,
	})
	a.invalidateAccountCache(accID)
	if bridge.routeCache.gen(nodeID) <= gen2 {
		t.Fatal("invalidateAccountCache 未推进该账号关联节点的路由代次")
	}
	if _, stillCached := bridge.routeCache.get(cacheKey); stillCached {
		t.Fatal("invalidateAccountCache 未清除该账号关联节点的热路由缓存")
	}
}

// TestS65P1032SafeRemoteDirPreludeConcurrentSafe 验证 P1-032（A11-04）：
// buildSafeRemoteDirPrelude 在并发建目录时必须幂等不因 File exists 中断，同时保留防符号链接与属主护栏。
func TestS65P1032SafeRemoteDirPreludeConcurrentSafe(t *testing.T) {
	cmd := buildSafeRemoteDirPrelude(true, []string{"voice-alpha"}, true)
	if strings.Contains(cmd, `then mkdir -m 0700 "$d";`) ||
		strings.Contains(cmd, `then mkdir -m 0700 "$BASE";`) ||
		strings.Contains(cmd, `then mkdir -m 0700 "$CUR";`) {
		t.Fatalf("远端建目录前导脚本仍包含裸非幂等 mkdir -m 0700：%s", cmd)
	}
	if runtime.GOOS == "windows" {
		return
	}
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("当前环境未安装 bash，跳过并发外壳实测")
	}
	tmpHome := t.TempDir()
	for round := 0; round < 30; round++ {
		if err := os.RemoveAll(filepath.Join(tmpHome, ".cache")); err != nil {
			t.Fatalf("清理临时缓存目录失败：%v", err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c := exec.Command(bashPath, "-c", cmd)
				c.Env = append(os.Environ(), "HOME="+tmpHome)
				if out, rErr := c.CombinedOutput(); rErr != nil {
					errs <- errors.New(string(out) + ": " + rErr.Error())
				}
			}()
		}
		wg.Wait()
		close(errs)
		for rErr := range errs {
			t.Fatalf("第 %d 轮 4 路并发建目录撞毁：%v", round+1, rErr)
		}
	}
	// 反向校验：若目标子目录被替换为符号链接，脚本必须拒绝退出。
	decoy := t.TempDir()
	linkPath := filepath.Join(tmpHome, ".cache", "colab-nexus", "voice_loras", "voice-alpha")
	if err := os.RemoveAll(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, linkPath); err != nil {
		t.Fatal(err)
	}
	symCmd := exec.Command(bashPath, "-c", cmd)
	symCmd.Env = append(os.Environ(), "HOME="+tmpHome)
	if out, rErr := symCmd.CombinedOutput(); rErr == nil {
		t.Fatalf("符号链接目录本应被拒绝，却返回成功：%s", string(out))
	}
}

// TestS65P2027ExecNodeIOTimeoutBoundsLoadTunnelOpts 验证 P2-027（A11-06）：
// execNodeIO 首次加载隧道选项必须纳入传入 timeout 预算，冷启慢上游不得突破短超时阻塞。
func TestS65P2027ExecNodeIOTimeoutBoundsLoadTunnelOpts(t *testing.T) {
	ctx := t.Context()
	const (
		accID    = "acc-s65-p2027"
		accEmail = "s65-p2027@example.invalid"
		envID    = "cli-65276527652765276527652765276527"
		nodeID   = "node-s65-p2027"
	)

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

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 100)
	now := core.UTCNowISO()
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, account_id, mode, source_type, gpu_type, vram_total_gb, colab_endpoint, cli_session_name, status, last_heartbeat_at, created_at, updated_at)
		VALUES (?, '测试短超时卡', ?, 'live', 'colab', 'T4', 16, 'gpu-t4-s-s65-2027', '', 'running', ?, ?, ?)`,
		nodeID, accID, now, now, now,
	); err != nil {
		t.Fatalf("插入测试节点失败：%v", err)
	}

	start := time.Now()
	_, _, _, err := a.bridge.ExecNodeCommand(context.Background(), nodeID, "echo ok", 150*time.Millisecond)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("预期受 150ms 超时约束报错，但返回 nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("预期返回 context.DeadlineExceeded，实际：%v", err)
	}
	if elapsed > 900*time.Millisecond {
		t.Fatalf("loadTunnelOpts 未受传入 150ms timeout 约束，实际阻塞 %v", elapsed)
	}
}
