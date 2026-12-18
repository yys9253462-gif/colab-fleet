package app

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS59ReviewP1AsyncFallbackResetClaimAllowsAnonymousRecovery 端到端跨包验收审查项 P1：
// 走真实 colab 异步降级 -> app (trackClaim/RecordClaim) -> racer (continuousRun.claimForRound 写 SQLite 检查点)
// -> app (ReviewAllocation / reviewCLIWithOpChecker) 全链路：
//  1. 异步通道先登记临时 Endpoint（nexus-...）与 Operation（operations/op-...）；
//  2. 长轮询收到 RATE_LIMIT_EXCEEDED（或 POST 收到 403 SERVICE_DISABLED）降级回退同步前调用 RecordClaim("", "")；
//  3. 持久化检查点 review_json 中的 Endpoint 与 Operation 必须均已真正清空；
//  4. 降级后的同步 POST 发出后遇代理断流，但云端实际已建出无名 G4 实例（本地 sessions.json 未落盘）：
//     后台复核绝不误查旧异步 Operation，且能经 reviewCLIWithOpChecker 准确认领无名实例胜出/回收，绝不永久死锁 Uncertain！
func TestS59ReviewP1AsyncFallbackResetClaimAllowsAnonymousRecovery(t *testing.T) {
	cases := []struct {
		name         string
		mode         string // "poll_429" 或 "post_403"
		accID        string
		accEmail     string
		envID        string
		quotaProj    string
		anonymousEnd string
	}{
		{
			name:         "长轮询RATE_LIMIT_EXCEEDED降级同步断流后无名卡可正常认领且不误查旧Operation",
			mode:         "poll_429",
			accID:        "acc-s59-p1-poll429",
			accEmail:     "s59-p1-poll429@example.invalid",
			envID:        "cli-59115911591159115911591159115911",
			quotaProj:    "colab-nexus-p1poll429",
			anonymousEnd: "m-s-s59p1anon429",
		},
		{
			name:         "POST_403配额失效降级同步断流后无名卡可正常认领",
			mode:         "post_403",
			accID:        "acc-s59-p1-post403",
			accEmail:     "s59-p1-post403@example.invalid",
			envID:        "cli-59125912591259125912591259125912",
			quotaProj:    "colab-nexus-p1post403",
			anonymousEnd: "m-s-s59p1anon403",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			colab.ResetAsyncQuotaLimiterForTest(t)
			ctx := t.Context()

			var (
				mu                  sync.Mutex
				cloudHasAnonCard    bool
				opPollCalls         atomic.Int32
				syncPostHit         atomic.Int32
				staleOpRequeried    atomic.Int32
				firstFallbackDone   atomic.Bool
				observedResetClaims []racer.ReviewClaim
			)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/tokeninfo":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"email": tc.accEmail,
						"scope": colab.GoogleColabScope + " https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/cloud-platform",
					})
				case r.URL.Path == "/tun/m/ccu-info":
					mu.Lock()
					hasCard := cloudHasAnonCard
					mu.Unlock()
					cnt, rate := 0, 0.0
					if hasCard {
						cnt, rate = 1, 12.35
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"currentBalance":        500,
						"consumptionRateHourly": rate,
						"assignmentsCount":      cnt,
						"eligibleGpus":          []string{"G4", "T4"},
					})
				case r.URL.Path == "/tun/m/assignments":
					mu.Lock()
					hasCard := cloudHasAnonCard
					mu.Unlock()
					list := []map[string]any{}
					if hasCard {
						list = append(list, map[string]any{
							"endpoint":    tc.anonymousEnd,
							"accelerator": "G4",
							"variant":     1,
							"runtimeProxyInfo": map[string]any{
								"url":                   "https://anon-runtime.example.invalid",
								"token":                 "FAKE-S59-P1-ANON-TOK",
								"tokenExpiresInSeconds": 3600,
							},
						})
					}
					raw, _ := json.Marshal(map[string]any{"assignments": list})
					_, _ = w.Write(append([]byte(")]}'\n"), raw...))
				case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
					if tc.mode == "post_403" {
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"SERVICE_DISABLED for project"}}`))
						return
					}
					rtID := r.URL.Query().Get("runtimeId")
					_ = json.NewEncoder(w).Encode(map[string]any{"name": "operations/op-" + rtID, "done": false})
				case strings.HasPrefix(r.URL.Path, "/v1/operations/op-") && r.Method == http.MethodGet:
					n := opPollCalls.Add(1)
					if firstFallbackDone.Load() {
						// 降级后若复核仍用残留的旧 Operation 查询，立刻记账以便精准抓虫。
						staleOpRequeried.Add(1)
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte(`{"error":{"code":500,"status":"INTERNAL","message":"stale operation queried after fallback"}}`))
						return
					}
					opName := strings.TrimPrefix(r.URL.Path, "/v1/")
					if n == 1 {
						firstFallbackDone.Store(true)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"name": opName,
							"done": true,
							"error": map[string]any{
								"code":    8,
								"message": "Quota exceeded for quota metric 'create_runtime_requests'",
								"details": []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "RATE_LIMIT_EXCEEDED"}},
							},
						})
						return
					}
					http.NotFound(w, r)
				case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-p1-sync"}`))
				case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
					syncPostHit.Add(1)
					// 模拟云端已成功建卡，但返回响应前出口代理突然断流（Hijack 强断连接），本地 sessions.json 尚未落盘，
					// 从而在云端产生真实无名 G4 实例（row.Name == ""）。
					mu.Lock()
					cloudHasAnonCard = true
					mu.Unlock()
					if hj, ok := w.(http.Hijacker); ok {
						conn, _, hErr := hj.Hijack()
						if hErr == nil {
							_ = conn.Close()
							return
						}
					}
					w.WriteHeader(http.StatusBadGateway)
				case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/") && r.Method == http.MethodGet:
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-p1-unassign"}`))
				case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/") && r.Method == http.MethodPost:
					mu.Lock()
					cloudHasAnonCard = false
					mu.Unlock()
					_, _ = w.Write([]byte(")]}'\n{}"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			colab.OverrideNativeEndpointsForTest(t, srv.URL)
			a := newTestApp(t, core.RoleAll, core.ModeLive)
			seedS58NativeCLIAccount(t, a, tc.accID, tc.accEmail, tc.envID, 500)
			seedS58ReadyQuotaProject(t, a, tc.accID, tc.quotaProj)

			// 1. 直接验证真实 trackClaim + RecordClaim("", "") 会向 OnReviewClaim 传递 ResetBinding=true，
			//    以及在持续抢卡不限轮引擎中，经过真实 continuousRun.claimForRound 持久化清空后，
			//    复核能直接认领云端无名卡而不死锁 Uncertain。
			var rawDialer net.Dialer
			regions := &s59StaticRegionProvider{slots: []racer.RegionExitSlot{{
				RegionCode:  "US",
				RegionLabel: "美国",
				Candidates: []racer.RegionCandidate{{
					NodeID:     "us-p1-node",
					NodeName:   "美国P1节点",
					RegionCode: "US",
					OpenDialer: func(context.Context) (racer.DialFunc, func() error, error) {
						return func(dctx context.Context, network, addr string) (net.Conn, error) {
							return rawDialer.DialContext(dctx, network, addr)
						}, func() error { return nil }, nil
					},
				}},
			}}}

			// 使用代理包装器把 OnReviewClaim 送往真实不限轮引擎的同时抓包核验 ResetBinding。
			racerSvc := racer.NewService(a.Store, a.Vault, a.Bus, a.Settings.Mode, &s59ClaimSpyBridge{
				inner: a.bridge,
				onClaim: func(claim racer.ReviewClaim) {
					mu.Lock()
					observedResetClaims = append(observedResetClaims, claim)
					mu.Unlock()
				},
			}, regions)

			// 先用不限轮任务跑出降级断流落盘 review_json，确认持久化检查点已彻底清空 Endpoint 与 Operation，
			// 随后立刻用该持久化线索直接调用真实 a.bridge.ReviewAllocation（即 reviewCLIWithOpChecker）验证无名卡认领！
			taskCtx, cancelTask := context.WithTimeout(ctx, 25*time.Second)
			defer cancelTask()
			noDirect := false
			task, err := racerSvc.StartTask(taskCtx, racer.StartRacerRequest{
				Name:                   "S59 P1 异步降级重置线索端到端",
				AccountIDs:             []string{tc.accID},
				GPUPriority:            []string{"G4-Blackwell-96GB"},
				MultiRegionEnabled:     true,
				RegionCodes:            []string{"US"},
				RegionProbeConcurrency: 1,
				IncludeDirectRegion:    &noDirect,
				MaxAttempts:            0,
				IntervalSeconds:        0.05,
			}, "test")
			if err != nil {
				t.Fatalf("启动不限轮测试任务失败：%v", err)
			}

			// 等待同步降级断流落盘 review_json（或在后端复核后直接胜出/入池），然后读取持久化线索与复核行为。
			deadline := time.Now().Add(15 * time.Second)
			var persistedClaims []racer.ReviewClaim
			for time.Now().Before(deadline) {
				var rawReview, status string
				if err := a.Store.SQL.QueryRowContext(ctx, `SELECT status, COALESCE(review_json, '') FROM racer_tasks WHERE id = ?`, task.ID).Scan(&status, &rawReview); err == nil {
					if syncPostHit.Load() > 0 && rawReview != "" {
						var parsed struct {
							Accounts map[string]struct {
								Claims []racer.ReviewClaim `json:"claims"`
							} `json:"accounts"`
						}
						if json.Unmarshal([]byte(rawReview), &parsed) == nil {
							if accRec, ok := parsed.Accounts[tc.accID]; ok && len(accRec.Claims) > 0 {
								persistedClaims = accRec.Claims
								break
							}
						}
					}
					if status == "succeeded" {
						break
					}
				}
				time.Sleep(30 * time.Millisecond)
			}
			_, _ = racerSvc.StopTask(ctx, task.ID, "test")
			racerSvc.Shutdown()

			if syncPostHit.Load() == 0 {
				t.Fatalf("未触发降级后的同步 POST /tun/m/assign")
			}
			mu.Lock()
			claimsCopy := append([]racer.ReviewClaim(nil), observedResetClaims...)
			mu.Unlock()
			sawResetCall := false
			for _, cl := range claimsCopy {
				if cl.ResetBinding && cl.Endpoint == "" && cl.Operation == "" {
					sawResetCall = true
					break
				}
			}
			if !sawResetCall {
				t.Fatalf("P1 复现：降级同步前未通过 ResetBinding=true 显式重置异步绑定，已观测调用=%+v", claimsCopy)
			}
			if len(persistedClaims) == 0 {
				t.Fatalf("未能从持久化 review_json 读取到降级同步后的线索")
			}
			for _, cl := range persistedClaims {
				if cl.Endpoint != "" || cl.Operation != "" {
					t.Fatalf("P1 复现：持久化 review_json 仍残留旧异步 Endpoint=%q Operation=%q（必须均为空）", cl.Endpoint, cl.Operation)
				}
			}

			// 用真实持久化出来的线索调用 a.bridge.ReviewAllocation（真实执行 reviewCLIWithOpChecker）：
			// 绝不可再查旧 Operation，且必须精准认领云端无名 G4 实例（Uncertain=false, Owned=[m-s-s59p1anon...]）！
			snap, revErr := a.bridge.ReviewAllocation(ctx, racer.ReviewRequest{
				Mode:        string(core.ModeLive),
				AccountID:   tc.accID,
				SkipMeasure: true,
				Baseline: &racer.ReviewSnapshot{
					Kind:  "cli",
					Owner: core.HashToken(strings.ToLower(tc.accEmail)),
				},
				Claims: persistedClaims,
			})
			if revErr != nil {
				t.Fatalf("调用 ReviewAllocation 失败：%v", revErr)
			}
			if staleOpRequeried.Load() != 0 {
				t.Fatalf("P1 复现：降级同步后复核仍错误查询了旧异步 Operation（次数=%d）", staleOpRequeried.Load())
			}
			if snap.Uncertain {
				t.Fatalf("P1 复现：无名同步卡因线索残留未能认领而卡死 Uncertain=true：%+v", snap)
			}
			if len(snap.Owned) != 1 || snap.Owned[0].ColabEndpoint != tc.anonymousEnd {
				t.Fatalf("P1 复现：复核未能精准认领降级后建出的无名同步实例，期望=%s 实际=%+v", tc.anonymousEnd, snap.Owned)
			}
		})
	}
}

type s59ClaimSpyBridge struct {
	inner   *colabRuntimeBridge
	onClaim func(racer.ReviewClaim)
}

func (b *s59ClaimSpyBridge) Allocate(ctx context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	if orig := req.OnReviewClaim; orig != nil {
		req.OnReviewClaim = func(c racer.ReviewClaim) error {
			if b.onClaim != nil {
				b.onClaim(c)
			}
			return orig(c)
		}
	}
	return b.inner.Allocate(ctx, req)
}

func (b *s59ClaimSpyBridge) Release(ctx context.Context, req racer.ReleaseRequest) (bool, error) {
	return b.inner.Release(ctx, req)
}

func (b *s59ClaimSpyBridge) ReviewAllocation(ctx context.Context, req racer.ReviewRequest) (racer.ReviewSnapshot, error) {
	return b.inner.ReviewAllocation(ctx, req)
}
