package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS62LinuxUpdateStateNeverRevertsConvergedFailedToQueued 验证 APP-RACER-04：
// Linux 托管自更新因主机重启或超时将 running 收敛为 failed 后，残留的同版本队列文件绝不能将其覆写回 queued。
func TestS62LinuxUpdateStateNeverRevertsConvergedFailedToQueued(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	t.Run("重启收敛为failed后残留同版本request不得覆写为queued", func(t *testing.T) {
		statusJSON := `{"status":"running","tag":"v2.2.62","message":"正在更新","boot_id":"boot-old","updated_at":"2026-12-19T11:55:00Z"}`
		got := evaluateLinuxPanelUpdateState(
			[]byte(statusJSON), nil, now.Add(-5*time.Minute),
			[]byte("v2.2.62\n"), nil,
			"2.2.61", "boot-new", now,
		)
		if got.State != "failed" {
			t.Fatalf("重启收敛为 failed 后被残留队列文件覆写：期望 state=failed，实际 state=%q msg=%q", got.State, got.Message)
		}
	})

	t.Run("超时收敛为failed后残留同版本request不得覆写为queued", func(t *testing.T) {
		statusJSON := `{"status":"running","tag":"v2.2.62","message":"正在更新","boot_id":"boot-same","updated_at":"2026-12-19T11:00:00Z"}`
		got := evaluateLinuxPanelUpdateState(
			[]byte(statusJSON), nil, now.Add(-60*time.Minute),
			[]byte("v2.2.62\n"), nil,
			"2.2.61", "boot-same", now,
		)
		if got.State != "failed" {
			t.Fatalf("超时收敛为 failed 后被残留队列文件覆写：期望 state=failed，实际 state=%q msg=%q", got.State, got.Message)
		}
	})

	t.Run("重启后已运行目标版本收敛为succeeded时残留同版本request不得覆写为queued", func(t *testing.T) {
		statusJSON := `{"status":"running","tag":"v2.2.62","message":"正在更新","boot_id":"boot-old","updated_at":"2026-12-19T11:55:00Z"}`
		got := evaluateLinuxPanelUpdateState(
			[]byte(statusJSON), nil, now.Add(-5*time.Minute),
			[]byte("v2.2.62\n"), nil,
			"2.2.62", "boot-new", now,
		)
		if got.State != "succeeded" {
			t.Fatalf("重启收敛为 succeeded 后被残留队列文件覆写：期望 state=succeeded，实际 state=%q msg=%q", got.State, got.Message)
		}
	})

	t.Run("原生failed状态后用户新提交同版本request仍应正常进入queued", func(t *testing.T) {
		statusJSON := `{"status":"failed","tag":"v2.2.62","message":"上次网络失败","boot_id":"boot-same","updated_at":"2026-12-19T11:55:00Z"}`
		got := evaluateLinuxPanelUpdateState(
			[]byte(statusJSON), nil, now.Add(-5*time.Minute),
			[]byte("v2.2.62\n"), nil,
			"2.2.61", "boot-same", now,
		)
		if got.State != "queued" || got.Tag != "v2.2.62" {
			t.Fatalf("原生 failed 后重新入队应进入 queued，实际 state=%q tag=%q", got.State, got.Tag)
		}
	})
}

// TestS62RequestPanelInstallRechecksStateAfterCheck 验证 R3-AR-P2-3：
// requestPanelInstall 在 c.check 网络等待期间若外部状态切换为 running/queued 或不支持，必须拒绝入队。
func TestS62RequestPanelInstallRechecksStateAfterCheck(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	c := newPanelUpdateChecker("2.2.60", "2026-12-19", "")
	a.updates = c

	var state atomic.Value
	state.Store(panelUpdatePlatform{Supported: true, State: "idle"})
	c.inspect = func(core.Settings) panelUpdatePlatform { return state.Load().(panelUpdatePlatform) }

	var enqueued atomic.Int32
	c.enqueue = func(context.Context, core.Settings, *db.Store, string) error {
		enqueued.Add(1)
		return nil
	}

	var flipDuringCheck atomic.Bool
	c.client.Transport = updateRoundTripper(func(req *http.Request) (*http.Response, error) {
		if flipDuringCheck.Load() && req.URL.String() == panelReleasesAPI+"/latest" {
			state.Store(panelUpdatePlatform{Supported: true, State: "running", Tag: "v2.2.61"})
		}
		if req.URL.String() == panelReleasesAPI+"/latest" {
			return updateTestResponse(200, updateTestRelease("v2.2.61")), nil
		}
		return updateTestResponse(200, "["+updateTestRelease("v2.2.61")+"]"), nil
	})

	if err := c.check(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	flipDuringCheck.Store(true)
	if _, err := a.requestPanelInstall(t.Context(), "v2.2.61"); err == nil || enqueued.Load() != 0 {
		t.Fatalf("实时检查期间状态已变更为 running 时必须拒绝重复入队，实际 err=%v enqueued=%d", err, enqueued.Load())
	}
}

// TestS62ReleaseCacheDedupeAndSortDescending 验证 R3-AR-P2-6：
// 加载乱序与重复的磁盘发行缓存时必须按语义化版本去重并降序排列，绝不把旧版误当 Latest。
func TestS62ReleaseCacheDedupeAndSortDescending(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "github-release-cache.json")
	payload := panelReleaseCache{
		CheckedAt: time.Now().Add(-5 * time.Minute).UTC(),
		Releases: []PanelReleaseInfo{
			{Tag: "v2.2.50", Title: "旧版", PublishedAt: "2026-12-01T00:00:00Z", URL: panelReleasesURL + "/tag/v2.2.50"},
			{Tag: "v2.2.99", Title: "新版", PublishedAt: "2026-12-18T00:00:00Z", URL: panelReleasesURL + "/tag/v2.2.99"},
			{Tag: "v2.2.99", Title: "新版重复", PublishedAt: "2026-12-18T00:00:00Z", URL: panelReleasesURL + "/tag/v2.2.99"},
		},
	}
	raw, _ := json.Marshal(payload)
	if err := os.WriteFile(cachePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	c := newPanelUpdateChecker("2.2.61", "2026-12-19", dir)
	a := &Application{updates: c, Settings: core.Settings{Role: core.RoleAll}}
	st := a.panelUpdateStatus()
	if st.Comparison != "available" || st.Latest == nil || st.Latest.Tag != "v2.2.99" || len(st.Releases) != 1 {
		t.Fatalf("乱序缓存未正确去重降序：comparison=%q latest=%+v releases=%d", st.Comparison, st.Latest, len(st.Releases))
	}
}

// TestS62RacerReviewRecoveredCardDedupeSidecarAndNotFound 验证 R2-P1-2、APP-RACER-02、APP-RACER-03 与 APP-RACER-14。
func TestS62RacerReviewRecoveredCardDedupeSidecarAndNotFound(t *testing.T) {
	t.Run("recoveredCard在公开异步操作找回CLI卡时保留c.Name且支持A100测量", func(t *testing.T) {
		const (
			accID   = "acc-s62-rev-name"
			realEP  = "gpu-a100-s-s62live01"
			rtID    = "nexus-s62-a100-rt"
			opName  = "operations/op-s62-a100"
			cliName = "nexus-uuid-s62-a100"
		)
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: accID,
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        cliName,
				Endpoint:    rtID,
				Operation:   opName,
				Accelerator: "A100",
				ObservedAt:  time.Now().UTC().Add(-20 * time.Second),
			}},
		}
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 0, AssignmentsCount: 0}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, nil, info, cliPublicOpChecker{
			localSessions: map[string]colab.CLIListedSession{
				cliName: {Name: cliName, Endpoint: realEP, Accelerator: "A100"},
			},
			checkOp: func(context.Context, string, string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        realEP,
					PublicRuntimeID: rtID,
					Accelerator:     "A100",
				}, nil
			},
		})
		if err != nil || len(out.Owned) != 1 {
			t.Fatalf("期望找回 1 张卡，实际 err=%v owned=%d", err, len(out.Owned))
		}
		card := out.Owned[0]
		if card.CLISessionName != cliName || isAnonymousCLICard(card) {
			t.Fatalf("公开异步找回官方 CLI 卡必须保留原会话名 %q，实际 name=%q anon=%v", cliName, card.CLISessionName, isAnonymousCLICard(card))
		}
		dlCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		probed := 0
		measureReviewCards(dlCtx, time.Now(), out.Owned, func(context.Context, *racer.AllocateResult) { probed++ })
		if probed != 1 {
			t.Fatalf("保留会话名后的 A100 应执行 1 次显存探测，实际 %d 次", probed)
		}
	})

	t.Run("防止同端点重复bindRecovered与覆写兄弟卡旁路映射", func(t *testing.T) {
		const (
			sibTunnel = "gpu-g4-s-s62sib01"
			sibName   = "nexus-uuid-s62-sib"
			newName   = "nexus-uuid-s62-new"
			newRTID   = "nexus-s62-new-rt"
			newOpName = "operations/op-s62-new"
		)
		var remembered [][2]string
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s62-dup",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{
				{Kind: "cli", Name: sibName, Endpoint: sibTunnel, Accelerator: "G4", ObservedAt: time.Now().UTC().Add(-30 * time.Second)},
				{Kind: "cli", Name: newName, Endpoint: newRTID, Operation: newOpName, Accelerator: "G4", ObservedAt: time.Now().UTC().Add(-20 * time.Second)},
			},
		}
		rows := []colab.CLIListedSession{{Name: sibName, Endpoint: sibTunnel, Accelerator: "G4"}}
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 12.35, AssignmentsCount: 1}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, rows, info, cliPublicOpChecker{
			checkOp: func(context.Context, string, string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				// 模拟无先验反查误命中同批已认领兄弟卡。
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        sibTunnel,
					PublicRuntimeID: newRTID,
					Accelerator:     "G4",
				}, nil
			},
			rememberPubID: func(ep, rtID string) { remembered = append(remembered, [2]string{ep, rtID}) },
		})
		if err != nil {
			t.Fatalf("复核异常：%v", err)
		}
		if len(out.Owned) != 1 || !out.Uncertain || len(remembered) != 0 {
			t.Fatalf("同端点冲突必须防重复入 Owned、置 Uncertain 且禁覆写旁路映射：owned=%d uncertain=%v remembered=%v", len(out.Owned), out.Uncertain, remembered)
		}
	})

	t.Run("基线老卡撞车反查置Uncertain绝不静默放行", func(t *testing.T) {
		const (
			oldTunnel = "gpu-g4-s-s62old01"
			newRTID   = "nexus-s62-leak-rt"
			newOpName = "operations/op-s62-leak"
		)
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s62-old",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli", Endpoints: []string{oldTunnel}},
			Claims: []racer.ReviewClaim{{
				Kind: "cli", Name: "nexus-uuid-s62-leak", Endpoint: newRTID, Operation: newOpName,
				Accelerator: "G4", ObservedAt: time.Now().UTC().Add(-20 * time.Second),
			}},
		}
		rows := []colab.CLIListedSession{{Name: "nexus-old", Endpoint: oldTunnel, Accelerator: "G4"}}
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 12.35, AssignmentsCount: 1}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, rows, info, cliPublicOpChecker{
			checkOp: func(context.Context, string, string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        oldTunnel,
					PublicRuntimeID: newRTID,
					Accelerator:     "G4",
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("复核异常：%v", err)
		}
		if !out.Uncertain || len(out.Owned) != 0 {
			t.Fatalf("反查误中基线老卡时必须置 Uncertain=true 防止漏释双扣，实际 uncertain=%v owned=%d", out.Uncertain, len(out.Owned))
		}
	})

	t.Run("清单命中暂记nexus线索认领时同步记录公开运行时编号映射", func(t *testing.T) {
		const (
			cliName = "nexus-uuid-s62-sidecar"
			tempRT  = "nexus-s62-staged-rt01"
			realEP  = "gpu-g4-s-s62real01"
		)
		var remembered [][2]string
		out := racer.ReviewSnapshot{Kind: "cli"}
		req := racer.ReviewRequest{
			AccountID: "acc-s62-sidecar",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind: "cli", Name: cliName, Endpoint: tempRT, Accelerator: "G4",
				ObservedAt: time.Now().UTC().Add(-20 * time.Second),
			}},
		}
		rows := []colab.CLIListedSession{{Name: cliName, Endpoint: realEP, Accelerator: "G4"}}
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 12.35, AssignmentsCount: 1}
		err := reviewCLIWithOpChecker(t.Context(), req, &out, rows, info, cliPublicOpChecker{
			rememberPubID: func(ep, rtID string) { remembered = append(remembered, [2]string{ep, rtID}) },
		})
		if err != nil || len(out.Owned) != 1 {
			t.Fatalf("期望认领 1 张卡，实际 err=%v owned=%d", err, len(out.Owned))
		}
		if len(remembered) != 1 || remembered[0] != [2]string{realEP, tempRT} {
			t.Fatalf("认领暂记 nexus- 线索时必须调用 rememberPubID(%q, %q)，实际 remembered=%v", realEP, tempRT, remembered)
		}
	})

	t.Run("isPublicOperationNotFoundErr消除假阴性与假阳性", func(t *testing.T) {
		makeErr := func(body string) error {
			cli := receiptClient(t, true, func(*http.Request) (*http.Response, error) {
				resp := replyReceipt(body)
				resp.StatusCode = http.StatusNotFound
				return resp, nil
			})
			_, err := cli.PublicOperationState(t.Context(), "FAKE-S62-TOKEN-TEST-ONLY", "operations/op-s62-404")
			return err
		}
		// 1) 谷歌省略 status 仅返回 code:404 与标准操作不存在文案 -> 应判为 true（修复假阴性）
		omittedStatusErr := makeErr(`{"error":{"code":404,"message":"Operation not found"}}`)
		if !isPublicOperationNotFoundErr(omittedStatusErr) {
			t.Fatalf("省略 status 的标准 404（code=404, message=Operation not found）应判为 true，实际 false：%v", omittedStatusErr)
		}
		// 2) 非标准状态 UNKNOWN 且消息里夹带 NOT_FOUND -> 应判为 false（修复假阳性）
		fakeUnknownErr := makeErr(`{"error":{"code":404,"status":"UNKNOWN","message":"upstream route NOT_FOUND"}}`)
		if isPublicOperationNotFoundErr(fakeUnknownErr) {
			t.Fatalf("status=UNKNOWN 且正文夹带 NOT_FOUND 属于非标准网关错误，应判为 false，实际 true：%v", fakeUnknownErr)
		}
		// 3) 标准 status=NOT_FOUND -> true
		stdErr := makeErr(`{"error":{"code":404,"status":"NOT_FOUND","message":"Requested entity was not found."}}`)
		if !isPublicOperationNotFoundErr(stdErr) {
			t.Fatalf("标准 status=NOT_FOUND 应判为 true：%v", stdErr)
		}
		// 4) 非结构化 HTML 404 -> false
		htmlErr := makeErr(`<html><body>404 NOT_FOUND</body></html>`)
		if isPublicOperationNotFoundErr(htmlErr) {
			t.Fatalf("HTML 404 应判为 false：%v", htmlErr)
		}
	})
}

// TestS62CLIProxyIdleGuardAndObserverPriority 验证 APP-RACER-01 与 APP-RACER-08。
func TestS62CLIProxyIdleGuardAndObserverPriority(t *testing.T) {
	t.Run("不限轮ErrCLIProxyIdle经classifyCLIProxyRouteFailure保留NoFailover守卫", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("s54-p111-ratelimit-and-dead-proxy"), 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()

		// 模拟已建连并收到首字节后中途断流，触发底层 ErrCLIProxyIdle，同时同批直连路触发 412 StopRetry。
		midDropDial := func(context.Context, string, string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				buf := make([]byte, 64)
				_ = serverConn.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, _ = serverConn.Read(buf)
			}()
			return clientConn, nil
		}

		type outcome struct {
			card string
			err  error
		}
		ch := make(chan outcome, 2)
		go func() {
			_, err := bridge.Allocate(ctx, racer.AllocateRequest{
				Mode:          string(core.ModeLive),
				AccountID:     "acc-cli-rt",
				IsDirect:      true,
				ConcurrentCLI: true,
				GPUPriority:   []string{"L4", "T4"},
				OnReviewClaim: func(racer.ReviewClaim) error { return nil },
			})
			ch <- outcome{card: "L4", err: err}
		}()
		go func() {
			_, err := bridge.Allocate(ctx, racer.AllocateRequest{
				Mode:          string(core.ModeLive),
				AccountID:     "acc-cli-rt",
				IsDirect:      false,
				DialContext:   midDropDial,
				ConcurrentCLI: true,
				GPUPriority:   []string{"G4", "T4"},
				OnReviewClaim: func(racer.ReviewClaim) error { return nil },
			})
			ch <- outcome{card: "G4", err: err}
		}()
		for range 2 {
			got := <-ch
			if got.card != "G4" {
				continue
			}
			if !errors.Is(got.err, colab.ErrCLIProxyIdle) {
				t.Fatalf("期望返回 ErrCLIProxyIdle，实际：%T %v", got.err, got.err)
			}
			var nf interface{ NoFailover() bool }
			if !errors.As(got.err, &nf) || !nf.NoFailover() {
				t.Fatalf("不限轮 ErrCLIProxyIdle 叠加同批 StopRetry 必须走 classifyCLIProxyRouteFailure 返回 NoFailover()==true，实际：%T %v", got.err, got.err)
			}
		}
	})

	t.Run("观测器优先上报unconfirmed并修复准备阶段API与无库存及RPC限流分类", func(t *testing.T) {
		runFailed := func(receipt colab.AllocationReceipt, err error) racer.AllocationAttempt {
			var got racer.AllocationAttempt
			a := cardAttempt{
				emit:    func(ev racer.AllocationAttempt) { got = ev },
				cards:   []string{"G4"},
				index:   0,
				receipt: receipt,
			}
			a.failed(err, false)
			return got
		}
		// 1) 同批待核对同伴包装 ErrCLIProxyIdle -> 必须报 unconfirmed 而非 checked_idle
		ev1 := runFailed(colab.AllocationReceipt{Started: true}, unconfirmedProxyPeerError{cause: colab.ErrCLIProxyIdle})
		if ev1.Outcome != "unconfirmed" {
			t.Fatalf("复合待核对错误不得误报为 checked_idle，期望 unconfirmed，实际 %q（%s）", ev1.Outcome, ev1.Detail)
		}
		// 2) 准备阶段 API 错误（!Started）携带 ErrRateLimit -> 保留限流业务语义
		ev2 := runFailed(colab.AllocationReceipt{Started: false}, errors.Join(colab.ErrRateLimit, &colab.APIError{StatusCode: 429}))
		if !strings.Contains(ev2.Detail, "限流") {
			t.Fatalf("准备阶段 429 API 错误丢失限流业务语义：detail=%q", ev2.Detail)
		}
		// 3) 非 503 HTTPStatus 的 ErrNoCapacity -> 仍报 no_capacity
		ev3 := runFailed(colab.AllocationReceipt{Started: true, HTTPStatus: 0}, colab.ErrNoCapacity)
		if ev3.Outcome != "no_capacity" {
			t.Fatalf("非 503 状态码的 ErrNoCapacity 不应误落入红错，期望 no_capacity，实际 %q（%s）", ev3.Outcome, ev3.Detail)
		}
		// 4) RuntimeOperationError 包装 ErrRateLimit -> 识别为限流而非笼统失败
		ev4 := runFailed(colab.AllocationReceipt{Started: true}, errors.Join(colab.ErrRateLimit, &colab.RuntimeOperationError{Code: 8}))
		if !strings.Contains(ev4.Detail, "限流") {
			t.Fatalf("包装限流的 RuntimeOperationError 应识别为限流，实际 detail=%q", ev4.Detail)
		}
	})
}

// TestS62CLIVerifyCacheCloneAndAsyncQuotaIdentityAndSidecar 验证 R2-P1-3、APP-RACER-05 与 APP-RACER-07。
func TestS62CLIVerifyCacheCloneAndAsyncQuotaIdentityAndSidecar(t *testing.T) {
	t.Run("cliVerifyCache返回不可变独立副本且取消上下文不清空有效配额", func(t *testing.T) {
		const (
			accID     = "acc-s62-clone"
			accEmail  = "s62-clone@example.invalid"
			envID     = "cli-62116211621162116211621162116211"
			quotaProj = "colab-nexus-s62clone"
		)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)
		seedS58ReadyQuotaProject(t, a, accID, quotaProj)

		p, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
		if err != nil {
			t.Fatal(err)
		}
		a.bridge.cliVerifyMu.Lock()
		a.bridge.cliVerifyCache[accID] = cliVerifyCacheEntry{
			profile:   p,
			dir:       profileDir,
			email:     accEmail,
			expiresAt: time.Now().Add(time.Minute),
		}
		a.bridge.cliVerifyMu.Unlock()

		p1, err := a.bridge.accountCLI(t.Context(), accID)
		if err != nil {
			t.Fatal(err)
		}
		p2, err := a.bridge.accountCLI(t.Context(), accID)
		if err != nil {
			t.Fatal(err)
		}
		if p1 == p2 {
			t.Fatal("accountCLI 命中缓存不得返回同一共享可变 *CLIProfile 指针")
		}
		if p1.QuotaProject() != quotaProj || p2.QuotaProject() != quotaProj {
			t.Fatalf("副本应继承有效配额项目 %q，实际 p1=%q p2=%q", quotaProj, p1.QuotaProject(), p2.QuotaProject())
		}
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		a.bridge.attachCLIQuotaProject(canceledCtx, accID, p2, false)
		_ = p2.SetDefaultProxy("http://169.254.169.254:8080")
		if p1.QuotaProject() != quotaProj {
			t.Fatalf("并发副本 p2 的异常修改污染了 p1 配额项目：got=%q want=%q", p1.QuotaProject(), quotaProj)
		}
		if p2.QuotaProject() != quotaProj {
			t.Fatalf("已取消上下文引发的读库失败不得清空 p2 既有有效配额项目：got=%q want=%q", p2.QuotaProject(), quotaProj)
		}
	})

	t.Run("后台配额引导退出删键比对条目身份防误删新任务取消句柄", func(t *testing.T) {
		const (
			accID    = "acc-s62-qflight"
			accEmail = "s62-qflight@example.invalid"
			envID    = "cli-62226222622262226222622262226222"
		)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)

		var calls atomic.Int32
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		firstExited := make(chan struct{})
		secondStarted := make(chan struct{})
		secondCanceled := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseFirst) }) })

		a.bridge.asyncQuotaRunFn = func(bctx context.Context, _ string) {
			n := calls.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
				close(firstExited)
				return
			}
			close(secondStarted)
			<-bctx.Done()
			close(secondCanceled)
		}

		// 1) 启动旧引导协程 A 并等待其进入引导函数
		a.bridge.triggerAsyncQuotaBootstrapBackground(accID)
		select {
		case <-firstStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("旧引导协程 A 未启动")
		}
		// 2) 驱逐缓存，移除了 A 在映射中的键，但 A 尚未执行 defer 退出
		a.bridge.EvictAccountCLICache(accID)
		// 3) 启动新引导协程 B 占用同账号键并等待 B 进入运行态
		a.bridge.triggerAsyncQuotaBootstrapBackground(accID)
		select {
		case <-secondStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("新引导协程 B 未启动")
		}
		// 4) 放行旧协程 A 退出并执行 defer（若缺条目身份比对，A 的 defer 会把 B 的句柄从映射中误删）
		releaseOnce.Do(func() { close(releaseFirst) })
		<-firstExited
		time.Sleep(40 * time.Millisecond)
		// 5) 停机取消验证 B 句柄仍在映射中且能立刻被取消回收
		a.bridge.cancelCLIVerification()
		select {
		case <-secondCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("旧引导协程退出误删了新引导协程 B 的取消句柄，导致停机无法取消 B")
		}
	})

	t.Run("已取消上下文下旁路运行时映射仍可靠落盘与清理", func(t *testing.T) {
		const (
			accID    = "acc-s62-sc-ctx"
			accEmail = "s62-sc-ctx@example.invalid"
			envID    = "cli-62336233623362336233623362336233"
		)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		a.bridge.rememberPublicRuntimeID(canceledCtx, accID, "gpu-g4-s-s62ctx1", "nexus-s62-rt1")
		if got := a.bridge.readPublicRuntimeSidecar(profileDir, "gpu-g4-s-s62ctx1"); got != "nexus-s62-rt1" {
			t.Fatalf("已取消上下文下 rememberPublicRuntimeID 未能落盘旁路映射：got=%q", got)
		}
		a.bridge.forgetPublicRuntimeID(canceledCtx, accID, "gpu-g4-s-s62ctx1")
		if got := a.bridge.readPublicRuntimeSidecar(profileDir, "gpu-g4-s-s62ctx1"); got != "" {
			t.Fatalf("已取消上下文下 forgetPublicRuntimeID 未能清理磁盘旁路映射：got=%q", got)
		}
	})
}

// TestS62AlertsDedupAndBracketExtraction 验证 app-core/P1-1。
func TestS62AlertsDedupAndBracketExtraction(t *testing.T) {
	marshal := func(v any) []byte {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("同账号不同任务的未分类review_alert去重键互异", func(t *testing.T) {
		j1, ok1 := racerAlert(marshal(racer.RacerLogEntry{
			Type: "review_alert", TaskID: "task-s62-a", AccountID: "acc-s62-1", Message: "账号存在普通待核对异常 A",
		}))
		j2, ok2 := racerAlert(marshal(racer.RacerLogEntry{
			Type: "review_alert", TaskID: "task-s62-b", AccountID: "acc-s62-1", Message: "账号存在普通待核对异常 B",
		}))
		if !ok1 || !ok2 {
			t.Fatalf("期望两条告警均生成：ok1=%v ok2=%v", ok1, ok2)
		}
		if j1.dedupKey == j2.dedupKey {
			t.Fatalf("不同任务的待核对告警碰撞到同一账号桶导致漏报：%s", j1.dedupKey)
		}
	})

	t.Run("同账号不同节点或实例的unlocated_assignment去重键互异", func(t *testing.T) {
		p1, ok1 := poolAlert(marshal(map[string]string{
			"type": "unlocated_assignment", "account_id": "acc-s62-1", "node_id": "node-s62-1", "message": "发现未定位实例 1",
		}))
		p2, ok2 := poolAlert(marshal(map[string]string{
			"type": "unlocated_assignment", "account_id": "acc-s62-1", "node_id": "node-s62-2", "message": "发现未定位实例 2",
		}))
		if !ok1 || !ok2 {
			t.Fatalf("期望两条算力池未定位告警均生成：ok1=%v ok2=%v", ok1, ok2)
		}
		if p1.dedupKey == p2.dedupKey {
			t.Fatalf("同账号不同未定位实例去重键碰撞导致漏报：%s", p1.dedupKey)
		}
	})

	t.Run("账号名含中文括号时首胜后补查精准提取端点括号", func(t *testing.T) {
		msg1 := "账号「测试（一号）」首胜后补查到的实例释放结果尚未确认（ep-s62-1）。请人工核对。"
		msg2 := "账号「测试（一号）」首胜后补查到的实例释放结果尚未确认（ep-s62-2）。请人工核对。"
		k1, s1 := classifyReviewAlert(msg1)
		k2, s2 := classifyReviewAlert(msg2)
		if k1 != "post_winner_release" || s1 != "ep-s62-1" || k2 != "post_winner_release" || s2 != "ep-s62-2" {
			t.Fatalf("首胜后补查括号提取错配：(%q,%q) vs (%q,%q)", k1, s1, k2, s2)
		}
	})
}

// TestS62TrainingCoordinatorStartCleanupAndShutdownBounds 验证 app-core/P1-2 与 app-core/P1-3。
func TestS62TrainingCoordinatorStartCleanupAndShutdownBounds(t *testing.T) {
	t.Run("正常启动总线非空时训练协调器执行Start清理过期孤儿暂存文件与录音", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		if a.Bus == nil {
			t.Fatal("前置条件失败：正常启动总线应非空")
		}
		oldTime := time.Now().Add(-30 * time.Minute)
		archiveDir := filepath.Join(a.Settings.DataDir, "voice_loras", ".nexus-archive-s62-orphan")
		jobDir := filepath.Join(a.Settings.DataDir, "training", "train-aabbccddeeff")
		samplePart := filepath.Join(jobDir, ".sample-orphan.part")
		sourceWav := filepath.Join(jobDir, "source.wav")

		for _, dir := range []string{archiveDir, jobDir} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(archiveDir, "tmp.bin"), []byte("orphan"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(samplePart, []byte("part"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sourceWav, []byte("wav"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{archiveDir, samplePart, sourceWav} {
			if err := os.Chtimes(p, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a.StartWorkers(ctx)

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			_, e1 := os.Stat(archiveDir)
			_, e2 := os.Stat(samplePart)
			_, e3 := os.Stat(sourceWav)
			if os.IsNotExist(e1) && os.IsNotExist(e2) && os.IsNotExist(e3) {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("正常启动路径（总线非空）未执行训练孤儿清理：archive=%v part=%v wav=%v",
			existsPath(archiveDir), existsPath(samplePart), existsPath(sourceWav))
	})

	t.Run("停机流程对阻塞racerDone施加有限超时上限绝不永久死锁", func(t *testing.T) {
		tmp := t.TempDir()
		a, err := New(t.Context(), core.Settings{
			Host:                 "127.0.0.1",
			Port:                 18831,
			Role:                 core.RoleAll,
			Mode:                 core.ModeSimulation,
			DataDir:              tmp,
			DBPath:               filepath.Join(tmp, "shutdown.db"),
			VaultDir:             filepath.Join(tmp, "vault"),
			AdminSessionTTLHours: 24,
		})
		if err != nil {
			t.Fatal(err)
		}
		// 模拟抢卡收尾协程阻塞不关闭 racerDone，验证 Close() 有界收敛。
		blocked := make(chan struct{})
		t.Cleanup(func() { close(blocked) })
		a.racerStopOnce.Do(func() { a.racerDone = blocked })
		a.closeDrainTimeout = 100 * time.Millisecond
		a.closeTunnelsTimeout = 100 * time.Millisecond
		a.closeRacerTimeout = 200 * time.Millisecond

		done := make(chan error, 1)
		go func() { done <- a.Close() }()
		select {
		case closeErr := <-done:
			if closeErr != nil {
				t.Fatalf("停机收尾返回异常：%v", closeErr)
			}
		case <-time.After(1500 * time.Millisecond):
			t.Fatal("停机流程在 <-a.racerDone 处无超时上限永久阻塞")
		}
	})

	t.Run("后台协程panic被统一recover拦截绝不击穿进程", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		ran := make(chan struct{})
		if !a.launchWorker(func() {
			defer close(ran)
			panic("s62-simulated-worker-panic")
		}) {
			t.Fatal("预期 launchWorker 接受新任务")
		}
		select {
		case <-ran:
		case <-time.After(2 * time.Second):
			t.Fatal("后台协程未执行")
		}
	})
}

func existsPath(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// TestS62GatewayAdapterPortErrorsNoCrossProtoAndRefreshErr 验证 app-core/P1-4、R3-P2-1、R3-P2-2 与 R3-P2-3。
func TestS62GatewayAdapterPortErrorsNoCrossProtoAndRefreshErr(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "s62_gw_adapter.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			endpoint_url, ssh_host, ssh_port, ssh_user, ssh_auth_type, ssh_credential_encrypted,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-s62-cross', '多协议卡', '', 'colab', 'L4-24GB', 24, 0,
			195, 0, 0, 0.45, 'running',
			'https://proxy.example.invalid', NULL, 22, NULL, 'password', '',
			'live', 0, ?, ?, ?
		)`, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, gateway_protocol, params_json, logs_json, mode, created_at)
		VALUES ('dep-s62-chat', 'qwen', '文本对话', 'node-s62-cross', '多协议卡', 'running', 'openai-chat', '{"service_port":8765}', '[]', 'live', ?)`,
		now)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("禁止跨协议无过滤兜底将audio请求错路由至chat端口", func(t *testing.T) {
		bridge := newColabRuntimeBridge(store, nil, nil, nil)
		// 仅部署了 openai-chat(8765)，请求 openai-audio 绝不得无过滤兜底命中 8765！
		port, pErr := bridge.resolveDeploymentRemotePort(ctx, "", "node-s62-cross", "https://proxy.example.invalid", "openai-audio")
		if pErr != nil {
			t.Fatalf("无同协议部署时应安全回退协议默认端口而非报错：%v", pErr)
		}
		if port != 8090 {
			t.Fatalf("跨协议无过滤兜底错路由：期望 openai-audio 默认端口 8090，实际命中 chat 端口 %d", port)
		}
	})

	t.Run("指定deploymentID缺失或查库报错不得静默串连其他部署", func(t *testing.T) {
		bridge := newColabRuntimeBridge(store, nil, nil, nil)
		if port, pErr := bridge.resolveDeploymentRemotePort(ctx, "dep-s62-missing", "node-s62-cross", "https://proxy.example.invalid", "openai-chat"); pErr == nil {
			t.Fatalf("指定不存在的 deploymentID 必须报错拒绝串连，实际静默返回端口 %d", port)
		}
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if port, pErr := bridge.resolveDeploymentRemotePort(canceledCtx, "dep-s62-chat", "node-s62-cross", "https://proxy.example.invalid", "openai-chat"); pErr == nil {
			t.Fatalf("数据库上下文取消/异常必须报错而非吞错回退端口，实际返回端口 %d", port)
		}
	})

	t.Run("ensureColabForwardWithRefreshGen不吞reloadOpts真实故障错误", func(t *testing.T) {
		bridge := newColabRuntimeBridge(store, nil, nil, nil)
		reloadErr := errors.New("谷歌令牌刷新返回 503 服务不可用")
		_, _, _, gotErr := bridge.ensureColabForwardWithRefreshGen(
			ctx,
			"node-s62-cross",
			colab.TunnelConnectOptions{NodeID: "node-s62-cross", ProxyURL: "https://old.invalid", ProxyToken: "FAKE-OLD"},
			0,
			8000,
			func(context.Context, colab.TunnelConnectOptions, int) (string, error) {
				return "", colab.ErrTunnelAuth
			},
			func(context.Context, string, bool) (colab.TunnelConnectOptions, string, error) {
				return colab.TunnelConnectOptions{}, "colab", reloadErr
			},
		)
		if !errors.Is(gotErr, reloadErr) || !errors.Is(gotErr, colab.ErrTunnelAuth) {
			t.Fatalf("令牌刷新失败时必须保留原 ErrTunnelAuth 与刷新真实错误链，实际：%v", gotErr)
		}
	})
}

// TestS62HTTPMiddlewareXFFV1LimitAdminExemptAndAudit 验证 app-core/P2-1、AC2-P1-01、app-core/P1-5 与 AC2-P1-02。
func TestS62HTTPMiddlewareXFFV1LimitAdminExemptAndAudit(t *testing.T) {
	t.Run("X-Forwarded-For跳过空段不退回代理地址", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		req.RemoteAddr = "127.0.0.1:8080"
		req.Header.Set("X-Forwarded-For", "203.0.113.9, ")
		got := extractClientSource(req, core.Settings{TrustProxyHeaders: true})
		if got != "203.0.113.9" {
			t.Fatalf("X-Forwarded-For 含尾随空段应跳过空段提取真实客户端 IP，期望 203.0.113.9，实际 %q", got)
		}
	})

	t.Run("公网v1接口无效密钥来源IP限流且不误伤正常密钥", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		a.Settings.TrustProxyHeaders = true

		// 先通过管理员接口签发一把合法网关密钥，验证正常来源始终放行。
		adminTok := s62SetupAdmin(t, a, "S62-Admin-Pass-2026!")
		createKeyRec := doAppJSON(t, a, http.MethodPost, "/api/gateway/keys", adminTok, map[string]any{
			"name":   "S62合法测试密钥",
			"scopes": []string{"chat"},
		})
		if createKeyRec.Code != http.StatusOK && createKeyRec.Code != http.StatusCreated {
			t.Fatalf("创建合法测试网关密钥失败：%d %s", createKeyRec.Code, createKeyRec.Body.String())
		}
		var keyOut gateway.GatewayKeyCreateResult
		if err := json.Unmarshal(createKeyRec.Body.Bytes(), &keyOut); err != nil || keyOut.RawKey == "" {
			t.Fatalf("解析新签发网关密钥失败：%v %s", err, createKeyRec.Body.String())
		}

		// 同一攻击源连续对 /v1/models 发送伪造密钥，必须触发 429 + Retry-After。
		got429 := false
		for i := 0; i < 40; i++ {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.RemoteAddr = "198.51.100.77:54321"
			req.Header.Set("Authorization", fmt.Sprintf("Bearer sk-nexus-FAKE-INVALID-%04d", i))
			rec := httptest.NewRecorder()
			a.Router.ServeHTTP(rec, req)
			if rec.Code == http.StatusTooManyRequests {
				if rec.Header().Get("Retry-After") == "" {
					t.Fatalf("触发 /v1/* 来源限流必须返回 Retry-After 头")
				}
				got429 = true
				break
			}
		}
		if !got429 {
			t.Fatal("同一公网来源连续提交 40 次无效 sk-nexus-* 密钥未触发 429 来源限流")
		}

		// 攻击源继续打 /v1/messages 也应被拦截且返回 Anthropic 协议错误体。
		anthReq := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"x","messages":[]}`))
		anthReq.RemoteAddr = "198.51.100.77:54322"
		anthReq.Header.Set("x-api-key", "sk-nexus-FAKE-INVALID-ANTH")
		anthRec := httptest.NewRecorder()
		a.Router.ServeHTTP(anthRec, anthReq)
		if anthRec.Code != http.StatusTooManyRequests || !strings.Contains(anthRec.Body.String(), `"type":"error"`) {
			t.Fatalf("/v1/messages 被限流应返回 429 + Anthropic 错误结构，实际 %d %s", anthRec.Code, anthRec.Body.String())
		}

		// 正常来源使用合法密钥访问 /v1/models 绝不受其他攻击源波及。
		goodReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		goodReq.RemoteAddr = "203.0.113.88:44321"
		goodReq.Header.Set("Authorization", "Bearer "+keyOut.RawKey)
		goodRec := httptest.NewRecorder()
		a.Router.ServeHTTP(goodRec, goodReq)
		if goodRec.Code != http.StatusOK {
			t.Fatalf("合法密钥来源应正常返回 200，实际 %d %s", goodRec.Code, goodRec.Body.String())
		}
	})

	t.Run("防爆破2048槽预留回环与已认证管理员豁免且拒反代伪装回环", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		adminPass := "S62-Admin-Exempt-2026!"
		adminTok := s62SetupAdmin(t, a, adminPass)

		// 模拟外部公网来源填满 2016 个已锁定槽（保留最后 32 个管理员/回环急救槽）。
		for i := 0; i < 2016; i++ {
			ip := fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
			for j := 0; j < 10; j++ {
				a.Auth.RecordLoginFailure(ip)
			}
		}

		// 1) 新匿名公网来源发登录请求应被中间件预留水位直接返回 429，不占用最后 32 个急救槽！
		anonReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(`{"password":"wrong-password"}`))
		anonReq.RemoteAddr = "203.0.113.200:55555"
		anonReq.Header.Set("Content-Type", "application/json")
		anonRec := httptest.NewRecorder()
		a.Router.ServeHTTP(anonRec, anonReq)
		if anonRec.Code != http.StatusTooManyRequests {
			t.Fatalf("匿名公网来源在达到预留水位后必须被 429 拦截以保护急救槽，实际 %d %s", anonRec.Code, anonRec.Body.String())
		}

		// 2) 本机反代未配 TrustProxyHeaders 但携带 X-Forwarded-For 的请求，即便 RemoteAddr=127.0.0.1 也绝不享有回环豁免！
		proxiedLoopReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(`{"password":"wrong-password"}`))
		proxiedLoopReq.RemoteAddr = "127.0.0.1:55556"
		proxiedLoopReq.Header.Set("X-Forwarded-For", "203.0.113.201")
		proxiedLoopReq.Header.Set("Content-Type", "application/json")
		proxiedLoopRec := httptest.NewRecorder()
		a.Router.ServeHTTP(proxiedLoopRec, proxiedLoopReq)
		if proxiedLoopRec.Code != http.StatusTooManyRequests {
			t.Fatalf("携带转发头的 127.0.0.1 反代流量不得享有直连回环豁免，期望 429，实际 %d %s", proxiedLoopRec.Code, proxiedLoopRec.Body.String())
		}

		// 3) 真正直连本机回环（无任何转发头）的管理员登录必须成功！
		loopReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(fmt.Sprintf(`{"password":%q}`, adminPass)))
		loopReq.RemoteAddr = "127.0.0.1:55557"
		loopReq.Header.Set("Content-Type", "application/json")
		loopRec := httptest.NewRecorder()
		a.Router.ServeHTTP(loopRec, loopReq)
		if loopRec.Code != http.StatusOK {
			t.Fatalf("直连本机回环管理员登录必须被豁免放行，期望 200，实际 %d %s", loopRec.Code, loopRec.Body.String())
		}

		// 4) 即使来自公网 IP，已持有有效管理员会话执行修改密码也必须畅通放行！
		newPass := "S62-Admin-NewPass-2026!"
		chgReq := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", bytes.NewBufferString(fmt.Sprintf(`{"current_password":%q,"new_password":%q}`, adminPass, newPass)))
		chgReq.RemoteAddr = "203.0.113.202:55558"
		chgReq.Header.Set("Content-Type", "application/json")
		chgReq.Header.Set("Authorization", "Bearer "+adminTok)
		chgRec := httptest.NewRecorder()
		a.Router.ServeHTTP(chgRec, chgReq)
		if chgRec.Code != http.StatusOK {
			t.Fatalf("已认证管理员修改密码必须被豁免放行，期望 200，实际 %d %s", chgRec.Code, chgRec.Body.String())
		}
	})

	t.Run("高危控制面操作补齐audit_logs安全审计且绝不泄露敏感明文", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		adminTok := s62SetupAdmin(t, a, "S62-Audit-Pass-2026!")

		// 1) 网关密钥创建、修改、轮换、删除与配置变更、流水清理
		createRec := doAppJSON(t, a, http.MethodPost, "/api/gateway/keys", adminTok, map[string]any{
			"name":   "审计测试密钥",
			"scopes": []string{"chat"},
		})
		if createRec.Code != http.StatusOK && createRec.Code != http.StatusCreated {
			t.Fatalf("创建网关密钥失败：%d %s", createRec.Code, createRec.Body.String())
		}
		var keyOut gateway.GatewayKeyCreateResult
		if err := json.Unmarshal(createRec.Body.Bytes(), &keyOut); err != nil {
			t.Fatal(err)
		}
		if rec := doAppJSON(t, a, http.MethodPost, "/api/gateway/keys/"+keyOut.Key.ID+"/rotate", adminTok, nil); rec.Code != http.StatusOK {
			t.Fatalf("轮换网关密钥失败：%d %s", rec.Code, rec.Body.String())
		}
		if rec := doAppJSON(t, a, http.MethodPatch, "/api/gateway/keys/"+keyOut.Key.ID, adminTok, map[string]any{"enabled": false}); rec.Code != http.StatusOK {
			t.Fatalf("修改网关密钥失败：%d %s", rec.Code, rec.Body.String())
		}
		if rec := doAppJSON(t, a, http.MethodDelete, "/api/gateway/keys/"+keyOut.Key.ID, adminTok, nil); rec.Code != http.StatusOK {
			t.Fatalf("删除网关密钥失败：%d %s", rec.Code, rec.Body.String())
		}
		if rec := doAppJSON(t, a, http.MethodPatch, "/api/gateway/config", adminTok, map[string]any{"routing_strategy": "cache_aware"}); rec.Code != http.StatusOK {
			t.Fatalf("更新网关配置失败：%d %s", rec.Code, rec.Body.String())
		}
		if rec := doAppJSON(t, a, http.MethodDelete, "/api/gateway/requests/prune", adminTok, nil); rec.Code != http.StatusOK {
			t.Fatalf("清理网关流水失败：%d %s", rec.Code, rec.Body.String())
		}

		// 2) 抢卡放弃胜卡
		now := core.UTCNowISO()
		pendingReview := `{"pending_winner":{"endpoint":"ep-s62-abandon","gpu_type":"L4-24GB"}}`
		if _, err := a.Store.SQL.ExecContext(t.Context(), `
			INSERT INTO racer_tasks (id, name, status, mode, review_json, created_at)
			VALUES ('task-s62-abandon', '测试放弃胜卡', 'cancelled', 'live', ?, ?)`, pendingReview, now); err != nil {
			t.Fatal(err)
		}
		abandonRec := doAppJSON(t, a, http.MethodPost, "/api/racer/tasks/task-s62-abandon/abandon-winner", adminTok, map[string]any{"confirm": true})
		if abandonRec.Code == http.StatusUnauthorized || abandonRec.Code == http.StatusNotFound {
			t.Fatalf("放弃胜卡路由异常：%d %s", abandonRec.Code, abandonRec.Body.String())
		}

		// 3) 训练权重下载
		jobID := "train-112233445566"
		voiceID := "voice-112233445566"
		payload := []byte("FAKE-LORA-BYTES")
		loraFile := filepath.Join(a.Gateway.VoiceLoraDir(voiceID), training.Models["voxcpm2"].WeightFile)
		if err := os.MkdirAll(filepath.Dir(loraFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(loraFile, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.SQL.ExecContext(t.Context(), `
			INSERT INTO training_jobs (id, name, node_id, model, status, voice_id, lora_bytes, created_at, updated_at)
			VALUES (?, '审计权重任务', 'node-1', 'voxcpm2', 'done', ?, ?, ?, ?)`, jobID, voiceID, len(payload), now, now); err != nil {
			t.Fatal(err)
		}
		dlRec := doAppJSON(t, a, http.MethodGet, "/api/training/jobs/"+jobID+"/lora", adminTok, nil)
		if dlRec.Code != http.StatusOK {
			t.Fatalf("下载训练权重失败：%d %s", dlRec.Code, dlRec.Body.String())
		}

		// 4) 工作台远程文件改写（写入真实节点记录使请求通过鉴权与节点查找，即便远端执行失败也必须落安全审计且禁记正文）
		if _, err := a.Store.SQL.ExecContext(t.Context(), `
			INSERT INTO pool_nodes (
				id, name, note, source_type, gpu_type, vram_total_gb, vram_used_gb,
				disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
				endpoint_url, ssh_host, ssh_port, ssh_user, ssh_auth_type, ssh_credential_encrypted,
				mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES (
				'node-s62-wb', '审计工作台卡', '', 'colab', 'L4-24GB', 24, 0,
				195, 0, 0, 0.45, 'running',
				'https://proxy.example.invalid', NULL, 22, NULL, 'password', '',
				'live', 0, ?, ?, ?
			)`, now, now, now); err != nil {
			t.Fatal(err)
		}
		fileContent := "SECRET-FILE-BODY-MUST-NOT-APPEAR-IN-AUDIT"
		_ = doAppJSON(t, a, http.MethodPut, "/api/workbench/node-s62-wb/files/content", adminTok, map[string]any{
			"path":    "/content/test.txt",
			"content": fileContent,
		})

		// 查询 audit_logs 验证必须覆盖上述高危动作，且不含任何敏感明文。
		rows, err := a.Store.Reader().QueryContext(t.Context(), `SELECT action, resource, detail, metadata_json FROM audit_logs`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		seenActions := map[string]bool{}
		for rows.Next() {
			var action, resource, detail, meta string
			if err := rows.Scan(&action, &resource, &detail, &meta); err != nil {
				t.Fatal(err)
			}
			seenActions[action] = true
			if keyOut.RawKey != "" && (strings.Contains(detail, keyOut.RawKey) || strings.Contains(meta, keyOut.RawKey)) {
				t.Fatalf("安全审计日志泄露了网关密钥明文！action=%s", action)
			}
			if strings.Contains(detail, fileContent) || strings.Contains(meta, fileContent) {
				t.Fatalf("安全审计日志泄露了远程文件正文！action=%s", action)
			}
		}
		for _, want := range []string{
			"gateway.key_create",
			"gateway.key_update",
			"gateway.key_rotate",
			"gateway.key_delete",
			"gateway.config_update",
			"gateway.requests_prune",
			"racer.abandon_winner",
			"training.lora_download",
			"workbench.file_write",
		} {
			if !seenActions[want] {
				t.Fatalf("高危操作 %q 缺失 audit_logs 安全审计记录；已记录动作=%v", want, seenActions)
			}
		}
	})
}

func s62SetupAdmin(t *testing.T, a *Application, password string) string {
	t.Helper()
	rec := doAppJSON(t, a, http.MethodPost, "/api/auth/setup", "", map[string]string{"password": password})
	if rec.Code != http.StatusOK {
		t.Fatalf("初始化管理员失败：%d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.AccessToken == "" {
		t.Fatalf("解析管理员令牌失败：%v %s", err, rec.Body.String())
	}
	return out.AccessToken
}

var _ = sync.Mutex{}
