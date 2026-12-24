package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

// seedS58ReadyQuotaProject 在测试数据库中直接写入已就绪配额项目，供 P0-3 / P0-4 回归单测直接命中公开接口核对与停机链路。
func seedS58ReadyQuotaProject(t *testing.T, a *Application, accountID, quotaProj string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"async_quota_project": quotaProj,
		"async_quota_source":  accounts.AsyncQuotaSourceAuto,
		"async_api_status":    accounts.AsyncQuotaStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.ExecContext(t.Context(), `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(raw), accountID); err != nil {
		t.Fatalf("写入已就绪测试配额项目失败：%v", err)
	}
	gotProj, _, gotStatus := a.Accounts.ResolveAccountQuotaProject(t.Context(), accountID)
	if gotProj != quotaProj || gotStatus != accounts.AsyncQuotaStatusReady {
		t.Fatalf("测试夹具配额项目未生效：proj=%q status=%q", gotProj, gotStatus)
	}
}

// TestS58P03ReviewCLIOperationConvergence 验证审查项 P0-3（app 侧操作态安全收敛）：
// 1. 后台异步操作明确失败（Failed）时安全收敛，绝不让账号永久卡死在 Uncertain；
// 2. 后台异步操作成功且 GET /v1beta/runtimes/{id} 查到存活运行时（即使旧清单暂未列出），纳入 Owned 并记忆 PublicRuntimeID 防双扣；
// 3. 后台异步操作成功但 GET 返回结构化 404 时，窗口内保持 Uncertain、超窗后安全收敛；
// 4. 后台异步操作仍在排队（Pending）或查询报错时保持 Uncertain 防双扣。
func TestS58P03ReviewCLIOperationConvergence(t *testing.T) {
	ctx := t.Context()
	const (
		accID     = "acc-s58-p03-review"
		accEmail  = "s58-p03@example.invalid"
		envID     = "cli-58035803580358035803580358035803"
		quotaProj = "colab-nexus-p03proj"
	)

	var (
		mu       sync.Mutex
		opResp   = map[string]int{}
		opBodies = map[string]string{}
		rtResp   = map[string]int{}
		rtBodies = map[string]string{}
		opChecks atomic.Int32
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
		case strings.HasPrefix(r.URL.Path, "/v1/operations/") && r.Method == http.MethodGet:
			if r.Header.Get(colab.HeaderGoogleUserProject) != quotaProj {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"missing quota project header"}}`))
				return
			}
			opChecks.Add(1)
			opName := strings.TrimPrefix(r.URL.Path, "/v1/")
			mu.Lock()
			code := opResp[opName]
			body := opBodies[opName]
			mu.Unlock()
			if code == 0 {
				code = http.StatusNotFound
				body = `{"error":{"code":404,"status":"NOT_FOUND","message":"operation not found"}}`
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		case strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/") && r.Method == http.MethodGet:
			if r.Header.Get(colab.HeaderGoogleUserProject) != quotaProj {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"missing quota project header"}}`))
				return
			}
			rtID := strings.TrimPrefix(r.URL.Path, "/v1beta/runtimes/")
			mu.Lock()
			code := rtResp[rtID]
			body := rtBodies[rtID]
			mu.Unlock()
			if code == 0 {
				code = http.StatusNotFound
				body = `{"error":{"code":404,"status":"NOT_FOUND","message":"runtime not found"}}`
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)
	seedS58ReadyQuotaProject(t, a, accID, quotaProj)

	baseline := &racer.ReviewSnapshot{
		Kind:  "cli",
		Owner: core.HashToken(strings.ToLower(accEmail)),
	}

	t.Run("操作明确失败安全收敛不再永久卡Uncertain", func(t *testing.T) {
		mu.Lock()
		opResp["operations/op-p03-fail"] = http.StatusOK
		opBodies["operations/op-p03-fail"] = `{"name":"operations/op-p03-fail","done":true,"error":{"code":8,"message":"RESOURCE_EXHAUSTED"}}`
		mu.Unlock()

		snap, err := a.bridge.ReviewAllocation(ctx, racer.ReviewRequest{
			Mode:        string(core.ModeLive),
			AccountID:   accID,
			Baseline:    baseline,
			SkipMeasure: true,
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-p03-fail",
				Endpoint:    "nexus-p03-fail",
				Operation:   "operations/op-p03-fail",
				Accelerator: "G4",
				ObservedAt:  time.Now().UTC(),
			}},
		})
		if err != nil {
			t.Fatalf("复核调用失败：%v", err)
		}
		if snap.Uncertain {
			t.Fatalf("P0-3 复现：后台异步操作已明确失败，复核仍卡在 Uncertain 无法收敛：%+v", snap)
		}
		if len(snap.Owned) != 0 {
			t.Fatalf("操作失败不应认领实例：%+v", snap.Owned)
		}
	})

	t.Run("操作成功且公开接口存在运行时纳入Owned并记忆PublicRuntimeID防双扣", func(t *testing.T) {
		mu.Lock()
		opResp["operations/op-p03-live"] = http.StatusOK
		opBodies["operations/op-p03-live"] = `{"name":"operations/op-p03-live","done":true}`
		rtResp["nexus-p03-live"] = http.StatusOK
		rtBodies["nexus-p03-live"] = `{"name":"runtimes/nexus-p03-live","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"connectionInfo":{"endpoint":"gpu-g4-s-p03live","url":"https://runtime.example.invalid","token":"FAKE-P03-TOK","expireTime":"2099-01-01T00:00:00Z"}}`
		mu.Unlock()

		snap, err := a.bridge.ReviewAllocation(ctx, racer.ReviewRequest{
			Mode:        string(core.ModeLive),
			AccountID:   accID,
			Baseline:    baseline,
			SkipMeasure: true,
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-p03-live",
				Endpoint:    "nexus-p03-live",
				Operation:   "operations/op-p03-live",
				Accelerator: "G4",
				ObservedAt:  time.Now().UTC(),
			}},
		})
		if err != nil {
			t.Fatalf("复核调用失败：%v", err)
		}
		if len(snap.Owned) != 1 {
			t.Fatalf("P0-3 复现：异步操作已成功且云端存在运行时，但未纳入 Owned 回收清单：%+v", snap)
		}
		card := snap.Owned[0]
		if card.ColabEndpoint != "gpu-g4-s-p03live" || !card.ManagedCLI || card.PublicV1Beta {
			t.Fatalf("认领卡信息不符：%+v", card)
		}
		if pubID := a.bridge.lookupPublicRuntimeID(ctx, accID, "gpu-g4-s-p03live"); pubID != "nexus-p03-live" {
			t.Fatalf("P0-3 复现：复核认领公开异步运行时后未记住 PublicRuntimeID，got=%q", pubID)
		}
	})

	t.Run("操作成功但公开GET返回结构化404按一致性窗口收敛", func(t *testing.T) {
		mu.Lock()
		opResp["operations/op-p03-gone"] = http.StatusOK
		opBodies["operations/op-p03-gone"] = `{"name":"operations/op-p03-gone","done":true}`
		rtResp["nexus-p03-gone"] = http.StatusNotFound
		rtBodies["nexus-p03-gone"] = `{"error":{"code":404,"status":"NOT_FOUND","message":"runtime deleted"}}`
		mu.Unlock()

		// 窗口内（<5分钟）保持 Uncertain。
		snapInWin, err := a.bridge.ReviewAllocation(ctx, racer.ReviewRequest{
			Mode:        string(core.ModeLive),
			AccountID:   accID,
			Baseline:    baseline,
			SkipMeasure: true,
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-p03-gone",
				Endpoint:    "nexus-p03-gone",
				Operation:   "operations/op-p03-gone",
				Accelerator: "G4",
				ObservedAt:  time.Now().UTC(),
			}},
		})
		if err != nil {
			t.Fatalf("窗口内复核失败：%v", err)
		}
		if !snapInWin.Uncertain {
			t.Fatalf("一致性窗口内遇到成功+404应保持 Uncertain：%+v", snapInWin)
		}

		// 超窗（>5分钟）且严格 404 时安全收敛。
		snapExpired, err := a.bridge.ReviewAllocation(ctx, racer.ReviewRequest{
			Mode:        string(core.ModeLive),
			AccountID:   accID,
			Baseline:    baseline,
			SkipMeasure: true,
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-p03-gone",
				Endpoint:    "nexus-p03-gone",
				Operation:   "operations/op-p03-gone",
				Accelerator: "G4",
				ObservedAt:  time.Now().UTC().Add(-10 * time.Minute),
			}},
		})
		if err != nil {
			t.Fatalf("超窗复核失败：%v", err)
		}
		if snapExpired.Uncertain {
			t.Fatalf("P0-3 复现：超窗且公开接口返回结构化 404 时应安全收敛，实际仍 Uncertain：%+v", snapExpired)
		}
	})

	t.Run("操作排队中或查询报错保持Uncertain防双扣", func(t *testing.T) {
		mu.Lock()
		opResp["operations/op-p03-pending"] = http.StatusOK
		opBodies["operations/op-p03-pending"] = `{"name":"operations/op-p03-pending","done":false}`
		opResp["operations/op-p03-err"] = http.StatusInternalServerError
		opBodies["operations/op-p03-err"] = `{"error":{"code":500,"status":"INTERNAL","message":"boom"}}`
		mu.Unlock()

		for _, tc := range []struct {
			name string
			op   string
			rt   string
		}{
			{name: "排队中", op: "operations/op-p03-pending", rt: "nexus-p03-pending"},
			{name: "查询报错", op: "operations/op-p03-err", rt: "nexus-p03-err"},
		} {
			snap, err := a.bridge.ReviewAllocation(ctx, racer.ReviewRequest{
				Mode:        string(core.ModeLive),
				AccountID:   accID,
				Baseline:    baseline,
				SkipMeasure: true,
				Claims: []racer.ReviewClaim{{
					Kind:        "cli",
					Name:        tc.rt,
					Endpoint:    tc.rt,
					Operation:   tc.op,
					Accelerator: "G4",
					ObservedAt:  time.Now().UTC().Add(-10 * time.Minute),
				}},
			})
			if err != nil {
				t.Fatalf("%s 复核意外上抛错误：%v", tc.name, err)
			}
			if !snap.Uncertain {
				t.Fatalf("%s 必须保持 Uncertain 防双扣：%+v", tc.name, snap)
			}
		}
	})
	t.Run("unknown POST response with no operation cannot close on old inventory", func(t *testing.T) {
		const pendingID = "nexus-p03-no-operation"
		const realEP = "gpu-g4-s-p03-no-operation"
		if err := a.bridge.setPublicCreateIntent(ctx, accID, pendingID, true); err != nil {
			t.Fatal(err)
		}
		req := racer.ReviewRequest{Mode: string(core.ModeLive), AccountID: accID, Baseline: baseline, SkipMeasure: true,
			Claims: []racer.ReviewClaim{{Kind: "cli", Name: "nexus-no-op-session", Endpoint: pendingID, Accelerator: "G4", ObservedAt: time.Now().Add(-10 * time.Minute)}}}
		// Explicit 404 plus an empty legacy inventory is still uncertain:
		// an operation whose response was lost may be pending.
		snap, err := a.bridge.ReviewAllocation(ctx, req)
		if err != nil || !snap.Uncertain || len(snap.Owned) != 0 {
			t.Fatalf("unknown create reconciled by empty inventory: %+v err=%v", snap, err)
		}
		var pending int
		if err := a.Store.SQL.QueryRowContext(ctx, "SELECT pending_create FROM colab_public_runtime_links WHERE account_id=? AND runtime_id=? AND endpoint=?", accID, pendingID, pendingID).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("pending intent lost pending=%d err=%v", pending, err)
		}
		mu.Lock()
		rtResp[pendingID] = http.StatusOK
		rtBodies[pendingID] = `{"name":"runtimes/nexus-p03-no-operation","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"connectionInfo":{"endpoint":"gpu-g4-s-p03-no-operation","url":"https://runtime.example.invalid","token":"FAKE-TEST-ONLY","expireTime":"2099-01-01T00:00:00Z"}}`
		mu.Unlock()
		snap, err = a.bridge.ReviewAllocation(ctx, req)
		if err != nil || len(snap.Owned) != 1 || snap.Owned[0].ColabEndpoint != realEP {
			t.Fatalf("could not recover late public runtime: %+v err=%v", snap, err)
		}
		if got := a.bridge.lookupPublicRuntimeID(ctx, accID, realEP); got != pendingID {
			t.Fatalf("late runtime identity=%q", got)
		}
		if err := a.Store.SQL.QueryRowContext(ctx, "SELECT pending_create FROM colab_public_runtime_links WHERE account_id=? AND runtime_id=? AND endpoint=?", accID, pendingID, pendingID).Scan(&pending); err != nil || pending != 0 {
			t.Fatalf("located runtime still anonymous pending=%d err=%v", pending, err)
		}
	})

}

// TestS58P04ReleaseNoFalseStopRequiresPublicDeleteAndStructured404 验证审查项 P0-4（app 侧防假停机闭环）：
// 无论经由 ReleaseRuntime（常规/nexus- 端点）、releaseAdoptedCLI（纳管无别名节点）还是 racer.Release（复核无别名回收），
// 当命中 PublicRuntimeID 或 nexus- 前缀且传统旧清单为空返回 nil 时，绝不可假停机跳过公开删除或删掉旁路映射；
// 必须先调用 DeletePublicRuntimeWithEndpoint，再由 ConfirmPublicRuntimeAbsent 确认谷歌结构化 404 后方才清理映射并判已停机。
func TestS58P04ReleaseNoFalseStopRequiresPublicDeleteAndStructured404(t *testing.T) {
	ctx := t.Context()
	const (
		accID     = "acc-s58-p04-stop"
		accEmail  = "s58-p04@example.invalid"
		envID     = "cli-58045804580458045804580458045804"
		quotaProj = "colab-nexus-p04proj"
	)

	var (
		mu             sync.Mutex
		publicAlive    = map[string]bool{}
		stickyAlive    = map[string]bool{} // 为 true 时 DELETE 不移除运行时，用于模拟删卡未生效（GET 仍返回 200）
		deleteCalls    = map[string]int{}
		getPublicCalls = map[string]int{}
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
			// 传统旧接口返回 0，精确复现旧清单未见 nexus- 或同步滞后场景！
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0,"eligibleGpus":["G4","T4"]}`))
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/") && r.Method == http.MethodDelete:
			if r.Header.Get(colab.HeaderGoogleUserProject) != quotaProj {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"missing quota project header"}}`))
				return
			}
			rtID := strings.TrimPrefix(r.URL.Path, "/v1beta/runtimes/")
			mu.Lock()
			deleteCalls[rtID]++
			if !stickyAlive[rtID] {
				delete(publicAlive, rtID)
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/") && r.Method == http.MethodGet:
			if r.Header.Get(colab.HeaderGoogleUserProject) != quotaProj {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"missing quota project header"}}`))
				return
			}
			rtID := strings.TrimPrefix(r.URL.Path, "/v1beta/runtimes/")
			mu.Lock()
			getPublicCalls[rtID]++
			alive := publicAlive[rtID]
			mu.Unlock()
			if alive {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": "runtimes/" + rtID,
					"runtimeSpec": map[string]string{
						"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD",
					},
					"connectionInfo": map[string]string{
						"endpoint":   "gpu-g4-s-still-alive",
						"url":        "https://runtime.example.invalid",
						"token":      "FAKE-P04-ALIVE-TOK",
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

	t.Run("ReleaseRuntime常规路径遇nexus前缀端点绝不假停机", func(t *testing.T) {
		const rtID = "nexus-p04-direct-01"
		mu.Lock()
		publicAlive[rtID] = true
		stickyAlive[rtID] = true
		mu.Unlock()
		a.bridge.rememberPublicRuntimeID(ctx, accID, rtID, rtID)

		// 1) 云端仍存活（GET 200）时绝不能因旧清单为空而判已停机，也不能删掉旁路映射。
		verified, err := a.bridge.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
			AccountID:          accID,
			ColabEndpoint:      rtID,
			CLISessionName:     rtID,
			EnforceDoubleCheck: true,
			Mode:               string(core.ModeLive),
		})
		if verified || !errors.Is(err, pool.ErrStopNotVerified) {
			t.Fatalf("P0-4 复现：旧清单未见 nexus- 端点时发生假停机或未报 ErrStopNotVerified：verified=%t err=%v", verified, err)
		}
		mu.Lock()
		dels, gets := deleteCalls[rtID], getPublicCalls[rtID]
		stickyAlive[rtID] = false
		mu.Unlock()
		if dels < 1 || gets < 1 {
			t.Fatalf("P0-4 复现：未走 DeletePublicRuntimeWithEndpoint + ConfirmPublicRuntimeAbsent，dels=%d gets=%d", dels, gets)
		}

		// 2) 允许 DELETE 生效并返回结构化 404 后，方才确认已停机并清理旁路映射。
		verified, err = a.bridge.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
			AccountID:          accID,
			ColabEndpoint:      rtID,
			CLISessionName:     rtID,
			EnforceDoubleCheck: true,
			Mode:               string(core.ModeLive),
		})
		if err != nil || !verified {
			t.Fatalf("结构化 404 核验通过后应确认已停机：verified=%t err=%v", verified, err)
		}
	})

	t.Run("releaseAdoptedCLI纳管无别名节点绝不假停机并清理旁路映射", func(t *testing.T) {
		const (
			nodeID   = "node-p04-adopted"
			tunnelEP = "gpu-g4-s-adopted-p04"
			rtID     = "nexus-p04-adopted-02"
		)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, account_id, mode, source_type, gpu_type, vram_total_gb, colab_endpoint, cli_session_name, status, last_heartbeat_at, created_at, updated_at)
			VALUES (?, '测试纳管无别名节点', ?, 'live', 'colab', 'G4-Blackwell-96GB', 96, ?, '', 'idle', ?, ?, ?)`,
			nodeID, accID, tunnelEP, now, now, now,
		); err != nil {
			t.Fatalf("插入纳管测试节点失败：%v", err)
		}
		mu.Lock()
		publicAlive[rtID] = true
		stickyAlive[rtID] = true
		mu.Unlock()
		a.bridge.rememberPublicRuntimeID(ctx, accID, tunnelEP, rtID)

		verified, err := a.bridge.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
			NodeID:             nodeID,
			AccountID:          accID,
			ColabEndpoint:      tunnelEP,
			CLISessionName:     "",
			EnforceDoubleCheck: true,
			Mode:               string(core.ModeLive),
		})
		if verified || !errors.Is(err, pool.ErrStopNotVerified) {
			t.Fatalf("P0-4 复现：releaseAdoptedCLI 发生假停机：verified=%t err=%v", verified, err)
		}
		if got := a.bridge.lookupPublicRuntimeID(ctx, accID, tunnelEP); got != rtID {
			t.Fatalf("核验未通过前绝不可清除旁路映射：got=%q", got)
		}

		mu.Lock()
		stickyAlive[rtID] = false
		mu.Unlock()
		verified, err = a.bridge.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
			NodeID:             nodeID,
			AccountID:          accID,
			ColabEndpoint:      tunnelEP,
			CLISessionName:     "",
			EnforceDoubleCheck: true,
			Mode:               string(core.ModeLive),
		})
		if err != nil || !verified {
			t.Fatalf("releaseAdoptedCLI 经公开删除与结构化 404 后应成功：verified=%t err=%v", verified, err)
		}
		if got := a.bridge.lookupPublicRuntimeID(ctx, accID, tunnelEP); got != "" {
			t.Fatalf("停机核验完成后应清理旁路映射：got=%q", got)
		}
	})

	t.Run("racer.Release复核无别名回收同样必走公开删卡与结构化404核验", func(t *testing.T) {
		const (
			tunnelEP = "gpu-g4-s-racer-p04"
			rtID     = "nexus-p04-racer-03"
		)
		mu.Lock()
		publicAlive[rtID] = true
		stickyAlive[rtID] = true
		mu.Unlock()
		a.bridge.rememberPublicRuntimeID(ctx, accID, tunnelEP, rtID)

		verified, err := a.bridge.Release(ctx, racer.ReleaseRequest{
			AccountID:          accID,
			ColabEndpoint:      tunnelEP,
			CLISessionName:     "",
			Reviewed:           true,
			EnforceDoubleCheck: true,
			Mode:               string(core.ModeLive),
		})
		if verified || !errors.Is(err, pool.ErrStopNotVerified) {
			t.Fatalf("P0-4 复现：racer.Release 复核无别名回收发生假停机：verified=%t err=%v", verified, err)
		}

		mu.Lock()
		stickyAlive[rtID] = false
		mu.Unlock()
		verified, err = a.bridge.Release(ctx, racer.ReleaseRequest{
			AccountID:          accID,
			ColabEndpoint:      tunnelEP,
			CLISessionName:     "",
			Reviewed:           true,
			EnforceDoubleCheck: true,
			Mode:               string(core.ModeLive),
		})
		if err != nil || !verified {
			t.Fatalf("racer.Release 经公开删除与结构化 404 后应成功：verified=%t err=%v", verified, err)
		}
		if got := a.bridge.lookupPublicRuntimeID(ctx, accID, tunnelEP); got != "" {
			t.Fatalf("racer.Release 停机完成后应清理旁路映射：got=%q", got)
		}
	})
}
