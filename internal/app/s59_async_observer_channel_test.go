package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type s59StaticRegionProvider struct {
	slots []racer.RegionExitSlot
}

func (p *s59StaticRegionProvider) PickRegionDialer(_ context.Context, _ string) (racer.DialFunc, *racer.RegionCandidate, error) {
	return nil, nil, errors.New("未启用单节点回退")
}

func (p *s59StaticRegionProvider) ResolveRegionSlots(_ context.Context, _ []string, _ bool) ([]racer.RegionExitSlot, error) {
	return p.slots, nil
}

// TestS59ObserverClassifiesNoCapacityGoogleRPCClearly 验证尝试观测器在收到
// *colab.RuntimeOperationError 且命中 colab.ErrNoCapacity 时：
//  1. outcome 准确归类为 no_capacity；
//  2. 命中 NO_RUNTIMES 时输出「官方返回无库存（Google RPC N / NO_RUNTIMES）」，其余无库存输出「官方返回无库存（Google RPC N）」，
//     不再显示令人误解的「官方创建操作失败（Google RPC N）」；
//  3. 非无库存的 RPC 操作失败仍准确保留「官方创建操作失败（Google RPC N）」；
//  4. AsyncRateLimited / AsyncThrottled / QuotaProjectStale / AllocChannel 在结果回执中精准回显。
func TestS59ObserverClassifiesNoCapacityGoogleRPCClearly(t *testing.T) {
	t.Run("异步RPC无库存展示官方返回无库存而非官方创建操作失败", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			err      error
			wantText string
		}{
			{
				name: "RPC9_NO_RUNTIMES真实生产错误",
				err: &colab.RuntimeOperationError{
					Code:    9,
					Message: "CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded",
					Reasons: []string{"NO_RUNTIMES"},
				},
				wantText: "官方返回无库存（Google RPC 9 / NO_RUNTIMES）",
			},
			{
				name: "RPC9_无details但含generic_resource_exhausted",
				err: &colab.RuntimeOperationError{
					Code:    9,
					Message: "CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded",
				},
				wantText: "官方返回无库存（Google RPC 9）",
			},
			{
				name: "RPC8_RESOURCE_EXHAUSTED",
				err: &colab.RuntimeOperationError{
					Code:    8,
					Message: "RESOURCE_EXHAUSTED",
				},
				wantText: "官方返回无库存（Google RPC 8）",
			},
			{
				name: "RPC14_UNAVAILABLE",
				err: &colab.RuntimeOperationError{
					Code:    14,
					Message: "Backend temporarily unavailable",
				},
				wantText: "官方返回无库存（Google RPC 14）",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var got racer.AllocationAttempt
				attempt := cardAttempt{
					emit:  func(e racer.AllocationAttempt) { got = e },
					cards: []string{"G4", "T4"},
					index: 0,
					receipt: colab.AllocationReceipt{
						Started:      true,
						HTTPStatus:   200,
						HTTPComplete: true,
						AllocChannel: colab.AllocChannelAsyncV1Beta,
					},
				}
				attempt.failed(tc.err, true)
				if got.Outcome != "no_capacity" {
					t.Fatalf("%s 期望 outcome=no_capacity，实际=%q detail=%q", tc.name, got.Outcome, got.Detail)
				}
				if !strings.Contains(got.Detail, tc.wantText) || !strings.Contains(got.Detail, "异步通道") {
					t.Fatalf("%s 期望 detail 包含 %q 与 异步通道，实际=%q", tc.name, tc.wantText, got.Detail)
				}
				if strings.Contains(got.Detail, "官方创建操作失败") {
					t.Fatalf("%s 不应再显示令人误解的「官方创建操作失败」：%q", tc.name, got.Detail)
				}
			})
		}
	})

	t.Run("非无库存RPC失败保留官方创建操作失败提示", func(t *testing.T) {
		var got racer.AllocationAttempt
		attempt := cardAttempt{
			emit:  func(e racer.AllocationAttempt) { got = e },
			cards: []string{"G4"},
			index: 0,
			receipt: colab.AllocationReceipt{
				Started:      true,
				HTTPStatus:   200,
				HTTPComplete: true,
				AllocChannel: colab.AllocChannelAsyncV1Beta,
			},
		}
		attempt.failed(&colab.RuntimeOperationError{Code: 3, Message: "INVALID_ARGUMENT"}, false)
		if got.Outcome != "error" {
			t.Fatalf("非无库存 RPC 3 期望 outcome=error，实际=%q", got.Outcome)
		}
		if !strings.Contains(got.Detail, "官方创建操作失败（Google RPC 3）") {
			t.Fatalf("非无库存 RPC 3 应保留官方创建操作失败提示，实际=%q", got.Detail)
		}
	})

	t.Run("AsyncRateLimited与AsyncThrottled及同步通道回执前缀精准回显", func(t *testing.T) {
		var gotThrottled racer.AllocationAttempt
		throttledAttempt := cardAttempt{
			emit:  func(e racer.AllocationAttempt) { gotThrottled = e },
			cards: []string{"G4"},
			index: 0,
			receipt: colab.AllocationReceipt{
				Started:        true,
				HTTPStatus:     503,
				HTTPComplete:   true,
				AllocChannel:   colab.AllocChannelSyncTunnel,
				AsyncThrottled: true,
			},
		}
		throttledAttempt.failed(colab.ErrNoCapacity, false)
		if gotThrottled.Outcome != "no_capacity" || gotThrottled.Detail != "同步通道（异步节流双轨） · 官方返回无库存" {
			t.Fatalf("异步节流双轨无库存回执展示异常：%+v", gotThrottled)
		}

		var gotRateLimited racer.AllocationAttempt
		rlAttempt := cardAttempt{
			emit:  func(e racer.AllocationAttempt) { gotRateLimited = e },
			cards: []string{"G4"},
			index: 0,
			receipt: colab.AllocationReceipt{
				Started:             true,
				HTTPStatus:          503,
				HTTPComplete:        true,
				AllocChannel:        colab.AllocChannelSyncTunnel,
				AsyncRateLimited:    true,
				AsyncFallbackReason: "谷歌异步通道触发每分钟配额限流，已退避 65 秒并自动切回同步通道",
			},
		}
		rlAttempt.failed(colab.ErrNoCapacity, false)
		if gotRateLimited.Outcome != "no_capacity" || gotRateLimited.Detail != "异步通道限流退避已切回同步通道 · 官方返回无库存" {
			t.Fatalf("异步限流退避切同步无库存回执展示异常：%+v", gotRateLimited)
		}

		if got := formatReceiptChannelPrefix(colab.AllocationReceipt{
			AllocChannel:     colab.AllocChannelSyncTunnel,
			AsyncRateLimited: true,
		}, colab.AllocChannelSyncTunnel); got != "异步通道限流退避已切回同步通道" {
			t.Fatalf("限流退避切回同步通道前缀异常：%q", got)
		}
		if got := formatReceiptChannelPrefix(colab.AllocationReceipt{
			AllocChannel:   colab.AllocChannelSyncTunnel,
			AsyncThrottled: true,
		}, colab.AllocChannelSyncTunnel); got != "同步通道（异步节流双轨）" {
			t.Fatalf("异步节流双轨前缀异常：%q", got)
		}
		if got := formatReceiptChannelPrefix(colab.AllocationReceipt{
			AllocChannel: colab.AllocChannelSyncTunnel,
		}, colab.AllocChannelSyncTunnel); got != "同步通道" {
			t.Fatalf("普通同步通道前缀异常：%q", got)
		}
	})
}

// TestS59CLIStartDetailDistinguishesSingleRouteAndConcurrentMultiRegion 验证：
//  1. 单路且 CanAttemptAsyncNow()==true 时，开始申请标注「异步通道开始申请」；
//  2. 单路位于同号 62 秒节流窗内（CanAttemptAsyncNow()==false）时，开始申请标注「同步通道开始申请（异步配额节流窗内）」，
//     结果回执准确标注「同步通道（异步节流双轨）」；
//  3. 开启同号多区域并发（ConcurrentCLI=true）时，开始申请标注「多区域双轨开始申请（通道以实际回执为准）」。
func TestS59CLIStartDetailDistinguishesSingleRouteAndConcurrentMultiRegion(t *testing.T) {
	colab.ResetAsyncQuotaLimiterForTest(t)
	ctx := t.Context()
	const (
		accID     = "acc-s59-cli-start"
		accEmail  = "s59-cli@example.invalid"
		envID     = "cli-59595959595959595959595959595959"
		quotaProj = "colab-nexus-s59proj"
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
		case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
			rtID := r.URL.Query().Get("runtimeId")
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "operations/op-" + rtID, "done": false})
		case strings.HasPrefix(r.URL.Path, "/v1/operations/op-") && r.Method == http.MethodGet:
			opName := strings.TrimPrefix(r.URL.Path, "/v1/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": opName,
				"done": true,
				"error": map[string]any{
					"code":    9,
					"message": "CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded",
					"details": []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "NO_RUNTIMES"}},
				},
			})
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s59-sync"}`))
		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`no capacity`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	colab.OverrideNativeEndpointsForTest(t, srv.URL)
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)

	profile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
	if err != nil {
		t.Fatal(err)
	}
	profile.SetQuotaProject(quotaProj)

	// 1. 首次单路直连申请（可走异步）：开始事件「异步通道开始申请」，无库存结果精确标出「Google RPC 9 / NO_RUNTIMES」。
	if !profile.CanAttemptAsyncNow() {
		t.Fatal("重置节流器后单路应允许尝试异步通道")
	}
	var singleEvents []racer.AllocationAttempt
	_, _ = allocateCLIForIdentityWithHooks(ctx, profile, racer.AllocateRequest{
		AccountID:     accID,
		AccountAlias:  "S59单路号",
		GPUPriority:   []string{"G4-Blackwell-96GB"},
		IsDirect:      true,
		ConcurrentCLI: false,
		Mode:          string(core.ModeLive),
		OnAttempt:     func(step racer.AllocationAttempt) { singleEvents = append(singleEvents, step) },
	}, accEmail, cliAllocateHooks{})
	if len(singleEvents) < 2 {
		t.Fatalf("单路申请应产生开始与结果事件，实际=%+v", singleEvents)
	}
	if singleEvents[0].Outcome != "started" || singleEvents[0].Detail != "异步通道开始申请" {
		t.Fatalf("单路可走异步时开始文案异常：%+v", singleEvents[0])
	}
	if singleEvents[1].Outcome != "no_capacity" || !strings.Contains(singleEvents[1].Detail, "异步通道") || !strings.Contains(singleEvents[1].Detail, "官方返回无库存（Google RPC 9 / NO_RUNTIMES）") {
		t.Fatalf("单路异步无库存回执文案异常：%+v", singleEvents[1])
	}

	// 2. 紧接着处于 62 秒冷却窗内再次单路申请：CanAttemptAsyncNow()==false，开始事件标注「同步通道开始申请（异步配额节流窗内）」。
	if profile.CanAttemptAsyncNow() {
		t.Fatal("刚完成一次异步申请后 62 秒内 CanAttemptAsyncNow 应返回 false")
	}
	var throttledSingle []racer.AllocationAttempt
	_, _ = allocateCLIForIdentityWithHooks(ctx, profile, racer.AllocateRequest{
		AccountID:     accID,
		AccountAlias:  "S59节流窗单路号",
		GPUPriority:   []string{"G4-Blackwell-96GB"},
		IsDirect:      true,
		ConcurrentCLI: false,
		Mode:          string(core.ModeLive),
		OnAttempt:     func(step racer.AllocationAttempt) { throttledSingle = append(throttledSingle, step) },
	}, accEmail, cliAllocateHooks{})
	if len(throttledSingle) < 2 {
		t.Fatalf("节流窗内单路申请应产生开始与结果事件，实际=%+v", throttledSingle)
	}
	if throttledSingle[0].Outcome != "started" || throttledSingle[0].Detail != "同步通道开始申请（异步配额节流窗内）" {
		t.Fatalf("节流窗内单路开始文案异常：%+v", throttledSingle[0])
	}
	if throttledSingle[1].Outcome != "no_capacity" || !strings.Contains(throttledSingle[1].Detail, "同步通道（异步节流双轨）") {
		t.Fatalf("节流窗内单路结果事件未标出同步通道（异步节流双轨）：%+v", throttledSingle[1])
	}

	// 3. 重置节流窗后测试多区域并发（ConcurrentCLI=true）：开始事件绝不盲目写「异步通道开始申请」。
	colab.ResetAsyncQuotaLimiterForTest(t)
	var multiEvents []racer.AllocationAttempt
	_, _ = allocateCLIForIdentityWithHooks(ctx, profile, racer.AllocateRequest{
		AccountID:     accID,
		AccountAlias:  "S59多区并发号",
		GPUPriority:   []string{"G4-Blackwell-96GB"},
		IsDirect:      false,
		ConcurrentCLI: true,
		Mode:          string(core.ModeLive),
		OnAttempt:     func(step racer.AllocationAttempt) { multiEvents = append(multiEvents, step) },
	}, accEmail, cliAllocateHooks{})
	if len(multiEvents) < 2 {
		t.Fatalf("多区域并发申请应产生开始与结果事件，实际=%+v", multiEvents)
	}
	if multiEvents[0].Outcome != "started" || multiEvents[0].Detail != "多区域双轨开始申请（通道以实际回执为准）" {
		t.Fatalf("多区域并发开始文案异常：%+v", multiEvents[0])
	}
	if multiEvents[1].Outcome != "no_capacity" || !strings.Contains(multiEvents[1].Detail, "异步通道") || !strings.Contains(multiEvents[1].Detail, "官方返回无库存（Google RPC 9 / NO_RUNTIMES）") {
		t.Fatalf("多区域并发结果事件应依据真实回执准确标注通道与无库存：%+v", multiEvents[1])
	}
}

// TestS59CrossPackageDualTrackRateLimitAndNoRuntimesIntegration 跨包联调验收（colab -> app -> racer）：
//  1. 5 路同号多区域并发：精确 1 路走异步 + 4 路双轨走同步（零 429），事件流精确区分 1 异步 + 4 节流双轨同步；
//  2. 异步接口返回 HTTP 429 时当场退避 65 秒并无缝切回同步通道拿卡，绝不返回 RateLimitError 锁整号，
//     事件流清晰展示「异步通道限流退避已切回同步通道」，且退避窗内后续单路自动走同步；
//  3. 真实生产 RPC 9 / NO_RUNTIMES（夹带 context deadline exceeded）穿越三层，
//     事件流输出「官方返回无库存（Google RPC 9 / NO_RUNTIMES）」，绝不误报代理超时也不熔断健康代理。
func TestS59CrossPackageDualTrackRateLimitAndNoRuntimesIntegration(t *testing.T) {
	t.Run("五路并发一异步四同步零429且回执通道与NO_RUNTIMES精准展示", func(t *testing.T) {
		colab.ResetAsyncQuotaLimiterForTest(t)
		ctx := t.Context()
		const (
			accID     = "acc-s59-5way"
			accEmail  = "s59-5way@example.invalid"
			envID     = "cli-59015901590159015901590159015901"
			quotaProj = "colab-nexus-5way01"
		)

		var asyncPosts, syncPosts atomic.Int32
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
			case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
				if asyncPosts.Add(1) > 1 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"RATE_LIMIT_EXCEEDED"}}`))
					return
				}
				time.Sleep(80 * time.Millisecond)
				rtID := r.URL.Query().Get("runtimeId")
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "operations/op-" + rtID, "done": false})
			case strings.HasPrefix(r.URL.Path, "/v1/operations/op-") && r.Method == http.MethodGet:
				opName := strings.TrimPrefix(r.URL.Path, "/v1/")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": opName,
					"done": true,
					"error": map[string]any{
						"code":    9,
						"message": "CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded",
						"details": []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "NO_RUNTIMES"}},
					},
				})
			case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-5way"}`))
			case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
				syncPosts.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`no capacity`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		colab.OverrideNativeEndpointsForTest(t, srv.URL)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)

		profile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
		if err != nil {
			t.Fatal(err)
		}
		profile.SetQuotaProject(quotaProj)

		var (
			mu          sync.Mutex
			startCount  int
			asyncNoCap  int
			syncDualCap int
			wg          sync.WaitGroup
			startGate   = make(chan struct{})
		)
		for range 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				_, allocErr := allocateCLIForIdentityWithHooks(ctx, profile, racer.AllocateRequest{
					AccountID:     accID,
					AccountAlias:  "S59五路号",
					GPUPriority:   []string{"G4-Blackwell-96GB"},
					IsDirect:      false,
					ConcurrentCLI: true,
					Mode:          string(core.ModeLive),
					OnAttempt: func(step racer.AllocationAttempt) {
						mu.Lock()
						defer mu.Unlock()
						switch step.Outcome {
						case "started":
							if step.Detail != "多区域双轨开始申请（通道以实际回执为准）" {
								t.Errorf("五路并发开始文案异常：%q", step.Detail)
							}
							startCount++
						case "no_capacity":
							if strings.Contains(step.Detail, "异步通道 · 官方返回无库存（Google RPC 9 / NO_RUNTIMES）") {
								asyncNoCap++
							} else if strings.Contains(step.Detail, "同步通道（异步节流双轨） · 官方返回无库存") {
								syncDualCap++
							} else {
								t.Errorf("五路并发无库存结果文案异常：%q", step.Detail)
							}
						default:
							t.Errorf("五路并发不应出现非预期事件：%+v", step)
						}
					},
				}, accEmail, cliAllocateHooks{})
				if !errors.Is(allocErr, colab.ErrNoCapacity) {
					t.Errorf("五路并发每路均应干净返回 ErrNoCapacity，实际=%v", allocErr)
				}
			}()
		}
		close(startGate)
		wg.Wait()

		if asyncPosts.Load() != 1 || syncPosts.Load() != 4 {
			t.Fatalf("期望精确 1 异步 + 4 同步（0 次 429），实际 async=%d sync=%d", asyncPosts.Load(), syncPosts.Load())
		}
		if startCount != 5 || asyncNoCap != 1 || syncDualCap != 4 {
			t.Fatalf("事件流统计异常：start=%d asyncNoCap=%d syncDualCap=%d", startCount, asyncNoCap, syncDualCap)
		}
	})

	t.Run("异步429自动退避降级同步不锁整号且后续单路提示节流窗内", func(t *testing.T) {
		colab.ResetAsyncQuotaLimiterForTest(t)
		ctx := t.Context()
		const (
			accID      = "acc-s59-429fb"
			accEmail   = "s59-429fb@example.invalid"
			envID      = "cli-59025902590259025902590259025902"
			quotaProj  = "colab-nexus-429fb02"
			syncTunnel = "m-s-s59fallbackg4"
		)

		var asyncPosts, syncPosts atomic.Int32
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
			case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
				asyncPosts.Add(1)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for quota metric 'create_runtime_requests'","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`))
			case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-429fb"}`))
			case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
				n := syncPosts.Add(1)
				if n == 1 {
					_, _ = w.Write([]byte(")]}'\n" + `{"endpoint":"` + syncTunnel + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://sync-runtime.example.invalid","token":"FAKE-S59-TOK","tokenExpiresInSeconds":3600}}`))
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`no capacity`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		colab.OverrideNativeEndpointsForTest(t, srv.URL)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		profileDir := seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)

		profile, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), profileDir)
		if err != nil {
			t.Fatal(err)
		}
		profile.SetQuotaProject(quotaProj)

		// 第 1 次：异步 429 当场切回同步拿卡成功，绝不返回 *racer.RateLimitError 锁整号。
		var events1 []racer.AllocationAttempt
		res, allocErr := allocateCLIForIdentityWithHooks(ctx, profile, racer.AllocateRequest{
			AccountID:     accID,
			AccountAlias:  "S59限流降级号",
			GPUPriority:   []string{"G4-Blackwell-96GB"},
			IsDirect:      true,
			ConcurrentCLI: false,
			Mode:          string(core.ModeLive),
			OnAttempt:     func(step racer.AllocationAttempt) { events1 = append(events1, step) },
		}, accEmail, cliAllocateHooks{})
		var rlErr *racer.RateLimitError
		if allocErr != nil || errors.As(allocErr, &rlErr) || res == nil || res.ColabEndpoint != syncTunnel {
			t.Fatalf("异步 429 应无缝降级同步拿卡而不锁整号：res=%+v err=%v", res, allocErr)
		}
		if len(events1) < 2 || events1[1].Outcome != "allocated" || !strings.Contains(events1[1].Detail, "异步通道限流退避已切回同步通道") {
			t.Fatalf("异步 429 降级同步拿卡事件流未清晰标注限流退避切同步：%+v", events1)
		}

		// 第 2 次（65 秒独立退避窗内）：不再撞异步接口，单路开始即标注「同步通道开始申请（异步配额节流窗内）」。
		if profile.CanAttemptAsyncNow() {
			t.Fatal("异步 429 退避窗内 CanAttemptAsyncNow 必须返回 false")
		}
		var events2 []racer.AllocationAttempt
		_, allocErr2 := allocateCLIForIdentityWithHooks(ctx, profile, racer.AllocateRequest{
			AccountID:     accID,
			AccountAlias:  "S59限流降级号",
			GPUPriority:   []string{"G4-Blackwell-96GB"},
			IsDirect:      true,
			ConcurrentCLI: false,
			Mode:          string(core.ModeLive),
			OnAttempt:     func(step racer.AllocationAttempt) { events2 = append(events2, step) },
		}, accEmail, cliAllocateHooks{})
		if !errors.Is(allocErr2, colab.ErrNoCapacity) || errors.As(allocErr2, &rlErr) {
			t.Fatalf("退避窗内走同步无库存应返回 ErrNoCapacity 而非限流锁号，实际=%v", allocErr2)
		}
		if asyncPosts.Load() != 1 || syncPosts.Load() != 2 {
			t.Fatalf("退避窗内不应再触发异步请求，期望 async=1 sync=2，实际 async=%d sync=%d", asyncPosts.Load(), syncPosts.Load())
		}
		if len(events2) < 2 || events2[0].Detail != "同步通道开始申请（异步配额节流窗内）" || !strings.Contains(events2[1].Detail, "同步通道（异步节流双轨）") {
			t.Fatalf("退避窗内单路事件流文案异常：%+v", events2)
		}
	})

	t.Run("端到端RPC9_NO_RUNTIMES夹带超时文案穿越三层不误报代理超时也不熔断健康代理", func(t *testing.T) {
		colab.ResetAsyncQuotaLimiterForTest(t)
		ctx := t.Context()
		const (
			accID      = "acc-s59-e2e-nr"
			accEmail   = "s59-e2e-nr@example.invalid"
			envID      = "cli-59035903590359035903590359035903"
			quotaProj  = "colab-nexus-e2enr03"
			syncTunnel = "m-s-s59e2ewin"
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
			case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
				rtID := r.URL.Query().Get("runtimeId")
				_ = json.NewEncoder(w).Encode(map[string]any{"name": "operations/op-" + rtID, "done": false})
			case strings.HasPrefix(r.URL.Path, "/v1/operations/op-") && r.Method == http.MethodGet:
				opName := strings.TrimPrefix(r.URL.Path, "/v1/")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": opName,
					"done": true,
					"error": map[string]any{
						"code":    9,
						"message": "CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded",
						"details": []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "NO_RUNTIMES"}},
					},
				})
			case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-e2enr"}`))
			case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
				_, _ = w.Write([]byte(")]}'\n" + `{"endpoint":"` + syncTunnel + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://sync-runtime.example.invalid","token":"FAKE-S59-E2E-TOK","tokenExpiresInSeconds":3600}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		colab.OverrideNativeEndpointsForTest(t, srv.URL)
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		seedS58NativeCLIAccount(t, a, accID, accEmail, envID, 500)
		seedS58ReadyQuotaProject(t, a, accID, quotaProj)

		var (
			rawDialer    net.Dialer
			primaryDials atomic.Int32
			backupDials  atomic.Int32
		)
		regions := &s59StaticRegionProvider{slots: []racer.RegionExitSlot{{
			RegionCode:  "US",
			RegionLabel: "美国",
			Candidates: []racer.RegionCandidate{
				{
					NodeID:     "us-s59-primary",
					NodeName:   "美国主节点",
					RegionCode: "US",
					OpenDialer: func(context.Context) (racer.DialFunc, func() error, error) {
						return func(dctx context.Context, network, addr string) (net.Conn, error) {
							primaryDials.Add(1)
							return rawDialer.DialContext(dctx, network, addr)
						}, func() error { return nil }, nil
					},
				},
				{
					NodeID:     "us-s59-backup",
					NodeName:   "美国备用节点",
					RegionCode: "US",
					OpenDialer: func(context.Context) (racer.DialFunc, func() error, error) {
						return func(dctx context.Context, network, addr string) (net.Conn, error) {
							backupDials.Add(1)
							return rawDialer.DialContext(dctx, network, addr)
						}, func() error { return nil }, nil
					},
				},
			},
		}}}

		racerSvc := racer.NewService(a.Store, a.Vault, a.Bus, a.Settings.Mode, a.bridge, regions)
		noDirect := false
		task, err := racerSvc.StartTask(ctx, racer.StartRacerRequest{
			Name:                   "S59 跨包 NO_RUNTIMES 联调",
			AccountIDs:             []string{accID},
			GPUPriority:            []string{"G4-Blackwell-96GB"},
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"US"},
			RegionProbeConcurrency: 1,
			IncludeDirectRegion:    &noDirect,
			MaxAttempts:            2,
			IntervalSeconds:        0.05,
			ExecuteSync:            true,
		}, "test")
		if err != nil {
			t.Fatalf("启动跨包联调抢卡任务失败：%v", err)
		}
		if task.Status != "succeeded" {
			t.Fatalf("期望第 1 轮 NO_RUNTIMES 后第 2 轮复用原健康代理胜出，实际状态=%s 日志=%+v", task.Status, task.Logs)
		}
		if primaryDials.Load() == 0 || backupDials.Load() != 0 {
			t.Fatalf("健康主节点不应被熔断切备胎：primaryDials=%d backupDials=%d", primaryDials.Load(), backupDials.Load())
		}
		sawNoRuntimesLog := false
		for _, ev := range task.Logs {
			if ev.Type == "region_node_tripped" || ev.Type == "region_failover" {
				t.Fatalf("RPC 9 NO_RUNTIMES 绝不应触发代理熔断或备胎热切：%+v", ev)
			}
			if strings.Contains(ev.Message, "出口代理超时") || strings.Contains(ev.Message, "连接目标机房") || strings.Contains(ev.Message, "官方创建操作失败") {
				t.Fatalf("日志出现误导性超时或创建失败提示：%+v", ev)
			}
			if ev.Type == "gpu_no_capacity" && strings.Contains(ev.Message, "官方返回无库存（Google RPC 9 / NO_RUNTIMES）") {
				sawNoRuntimesLog = true
			}
		}
		if !sawNoRuntimesLog {
			t.Fatalf("缺少清晰的无库存日志（Google RPC 9 / NO_RUNTIMES）：%+v", task.Logs)
		}
	})
}
