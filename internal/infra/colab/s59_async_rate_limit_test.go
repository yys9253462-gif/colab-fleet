package colab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func overrideAsyncQuotaClockForTest(t *testing.T, initial time.Time) func(time.Duration) {
	t.Helper()
	var mu sync.Mutex
	cur := initial
	origNow := cliAsyncQuotaNow
	cliAsyncQuotaNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	t.Cleanup(func() {
		cliAsyncQuotaNow = origNow
	})
	return func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}
}

func makeS59AsyncProfile(t *testing.T, email, quotaProject string) (*CLIProfile, string) {
	t.Helper()
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-S59-ACCESS-TOKEN-TEST-ONLY",
		"refresh_token": "FAKE-S59-REFRESH-TOKEN-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-S59-CLIENT-ID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})
	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity(email)
	if quotaProject != "" {
		p.SetQuotaProject(quotaProject)
	}
	return p, marker
}

func TestS59AsyncQuotaDefaults(t *testing.T) {
	if cliAsyncCooldownInterval != 62*time.Second {
		t.Fatalf("默认单账号异步冷却间隔必须为 62 秒，实际=%v", cliAsyncCooldownInterval)
	}
	if cliAsyncRateLimitBackoff != 65*time.Second {
		t.Fatalf("默认异步 HTTP 429 独立退避时长必须为 65 秒，实际=%v", cliAsyncRateLimitBackoff)
	}
	if cliAsyncMaxInFlight != 1 {
		t.Fatalf("默认单账号异步最大并发槽位必须为 1，实际=%d", cliAsyncMaxInFlight)
	}
}

func TestS59RuntimeOperationErrorDetailsNoRuntimesAndTooManyGuard(t *testing.T) {
	const prodNoRuntimesErrJSON = `{"code":9,"message":"CreateAssignment: generic::resource_exhausted: assignWithRetry: after 1 retries: context deadline exceeded","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"NO_RUNTIMES","domain":"colaboratory.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"no_runtimes","domain":"colaboratory.googleapis.com"}]}`

	t.Run("原生异步轮询真实NO_RUNTIMES载荷精准映射ErrNoCapacity且非上限错误", func(t *testing.T) {
		ResetAsyncQuotaLimiterForTest(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":200,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				_, _ = w.Write([]byte(`{"name":"operations/op-s59-no-rt","done":false}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s59-no-rt":
				_, _ = w.Write([]byte(`{"name":"operations/op-s59-no-rt","done":true,"error":` + prodNoRuntimesErrJSON + `}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

		p, marker := makeS59AsyncProfile(t, "s59-nort@example.invalid", "colab-nexus-s59nort1")
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-nort", "G4", false, nil, &AllocationReceipt{})
		if err == nil {
			t.Fatal("预期返回无库存错误，实际为 nil")
		}
		if !errors.Is(err, ErrNoCapacity) {
			t.Fatalf("RPC 9 + NO_RUNTIMES 必须匹配 ErrNoCapacity，实际：%v", err)
		}
		if errors.Is(err, ErrTooManyAssignments) {
			t.Fatalf("RPC 9 + NO_RUNTIMES 绝不可误判为 ErrTooManyAssignments，实际：%v", err)
		}
		if errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("RPC 9 + NO_RUNTIMES 已明确失败，不应报待核对：%v", err)
		}
		var opErr *RuntimeOperationError
		if !errors.As(err, &opErr) {
			t.Fatalf("必须保留 *RuntimeOperationError，实际：%T (%v)", err, err)
		}
		if !opErr.HasReason("NO_RUNTIMES") || !opErr.HasReason("no_runtimes") || opErr.HasReason("OTHER") {
			t.Fatalf("HasReason 行为异常：reasons=%v", opErr.Reasons)
		}
		if !slices.Equal(opErr.Reasons, []string{"NO_RUNTIMES"}) {
			t.Fatalf("提取的 Reasons 必须去重规范为 [NO_RUNTIMES]，实际：%v", opErr.Reasons)
		}
		assertPoisonNotCalled(t, marker)
	})

	t.Run("原生异步POST同步返回done=true错误同样提取Reasons并识别NO_RUNTIMES", func(t *testing.T) {
		ResetAsyncQuotaLimiterForTest(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":200,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				_, _ = w.Write([]byte(`{"name":"operations/op-s59-sync-err","done":true,"error":` + prodNoRuntimesErrJSON + `}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

		p, marker := makeS59AsyncProfile(t, "s59-syncerr@example.invalid", "colab-nexus-s59synce")
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-syncerr", "G4", false, nil, &AllocationReceipt{})
		var opErr *RuntimeOperationError
		if !errors.As(err, &opErr) || !opErr.HasReason("NO_RUNTIMES") || !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrTooManyAssignments) {
			t.Fatalf("POST 同步错误未提取 Reasons 或映射失败：err=%v opErr=%+v", err, opErr)
		}
		assertPoisonNotCalled(t, marker)
	})

	t.Run("公开Client.Assign同样解析Details并识别NO_RUNTIMES", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/v1beta/runtimespecs":
				_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				_, _ = w.Write([]byte(`{"name":"operations/op-pub-nort","done":true,"error":` + prodNoRuntimesErrJSON + `}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Assign(t.Context(), "FAKE-PUB-TOKEN-TEST-ONLY", AssignOptions{Accelerator: "G4"})
		var opErr *RuntimeOperationError
		if !errors.As(err, &opErr) || !opErr.HasReason("NO_RUNTIMES") || !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrTooManyAssignments) {
			t.Fatalf("publicAssign 未正确填充 Reasons 或识别无库存：err=%v opErr=%+v", err, opErr)
		}
	})

	t.Run("RuntimeOperationError.Is边界矩阵校验", func(t *testing.T) {
		cases := []struct {
			name        string
			err         *RuntimeOperationError
			wantNoCap   bool
			wantTooMany bool
		}{
			{
				name:        "RPC9带generic::resource_exhausted无details也判无库存且不误判上限",
				err:         &RuntimeOperationError{Code: 9, Message: "CreateAssignment: generic::resource_exhausted: after maximum retries: context deadline exceeded"},
				wantNoCap:   true,
				wantTooMany: false,
			},
			{
				name:        "RPC9带NO_RUNTIMES即使正文含too_many也优先判无库存且绝不判上限",
				err:         &RuntimeOperationError{Code: 9, Message: "too many retries waiting for capacity", Reasons: []string{"NO_RUNTIMES"}},
				wantNoCap:   true,
				wantTooMany: false,
			},
			{
				name:        "RPC9明确活跃实例上限映射ErrTooManyAssignments",
				err:         &RuntimeOperationError{Code: 9, Message: "Too many active runtimes for user"},
				wantNoCap:   false,
				wantTooMany: true,
			},
			{
				name:        "RPC9明确assignment_limit映射ErrTooManyAssignments",
				err:         &RuntimeOperationError{Code: 9, Message: "User reached assignment limit"},
				wantNoCap:   false,
				wantTooMany: true,
			},
			{
				name:        "RPC9明确maximum_runtimes映射ErrTooManyAssignments",
				err:         &RuntimeOperationError{Code: 9, Message: "Exceeded maximum runtimes allowed"},
				wantNoCap:   false,
				wantTooMany: true,
			},
			{
				name:        "RPC9普通前置条件既非无库存也非上限",
				err:         &RuntimeOperationError{Code: 9, Message: "Region precondition rejected"},
				wantNoCap:   false,
				wantTooMany: false,
			},
			{
				name:        "旧结构体字面量RPC8保持兼容",
				err:         &RuntimeOperationError{Code: 8, Message: "No capacity"},
				wantNoCap:   true,
				wantTooMany: false,
			},
			{
				name:        "旧结构体字面量RPC14保持兼容",
				err:         &RuntimeOperationError{Code: 14, Message: "Backend unavailable"},
				wantNoCap:   true,
				wantTooMany: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := errors.Is(tc.err, ErrNoCapacity); got != tc.wantNoCap {
					t.Fatalf("errors.Is(ErrNoCapacity) = %v, want %v (err=%+v)", got, tc.wantNoCap, tc.err)
				}
				if got := errors.Is(tc.err, ErrTooManyAssignments); got != tc.wantTooMany {
					t.Fatalf("errors.Is(ErrTooManyAssignments) = %v, want %v (err=%+v)", got, tc.wantTooMany, tc.err)
				}
			})
		}
	})
}

func TestS59SingleAccountFiveRegionConcurrentOnlyOneAsyncFourSyncZero429(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	baseTime := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	overrideAsyncQuotaClockForTest(t, baseTime)

	var (
		asyncHits        atomic.Int32
		asyncInFlight    atomic.Int32
		maxAsyncInFlight atomic.Int32
		syncPostHits     atomic.Int32
		rateLimit429Hits atomic.Int32
	)
	asyncEntered := make(chan struct{}, 1)
	releaseAsyncOp := make(chan struct{})
	var closeAsyncOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			cur := asyncInFlight.Add(1)
			for {
				prev := maxAsyncInFlight.Load()
				if cur <= prev || maxAsyncInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			n := asyncHits.Add(1)
			if n > 1 {
				// 真实模拟谷歌单项目单用户 1/min 硬配额：同一分钟内第 2 路起秒返 HTTP 429。
				asyncInFlight.Add(-1)
				rateLimit429Hits.Add(1)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for quota metric 'Create runtime requests'","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`))
				return
			}
			select {
			case asyncEntered <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{"name":"operations/op-s59-5way","done":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s59-5way":
			select {
			case <-releaseAsyncOp:
				asyncInFlight.Add(-1)
				_, _ = w.Write([]byte(`{"name":"operations/op-s59-5way","done":true,"error":{"code":9,"message":"CreateAssignment: generic::resource_exhausted: context deadline exceeded","details":[{"reason":"NO_RUNTIMES"}]}}`))
			case <-r.Context().Done():
				return
			default:
				_, _ = w.Write([]byte(`{"name":"operations/op-s59-5way","done":false}`))
			}
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s59-sync"}`))
				return
			}
			if syncPostHits.Add(1) == 4 {
				// 4 路同步全部无需等待异步即刻并发打到服务端，验证零阻塞后再放行异步结束。
				closeAsyncOnce.Do(func() { close(releaseAsyncOp) })
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"no G4 capacity in region"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

	p, marker := makeS59AsyncProfile(t, "s59-5way@example.invalid", "colab-nexus-s595way1")

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	const lanes = 5
	receipts := make([]AllocationReceipt, lanes)
	errs := make([]error, lanes)
	// 兜底放行异步操作，避免异常回归（如节流器失效）时服务端无限等待同步计数而阻塞。
	t.Cleanup(func() { closeAsyncOnce.Do(func() { close(releaseAsyncOp) }) })
	go func() {
		select {
		case <-releaseAsyncOp:
		case <-time.After(1500 * time.Millisecond):
			closeAsyncOnce.Do(func() { close(releaseAsyncOp) })
		}
	}()
	var wg sync.WaitGroup
	for i := range lanes {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			// 第 0 路显式传 dialFn=nil 验证 directRunner() 克隆与原 profile 共享同一把配额锁。
			var routeDial DialContextFunc = dial
			if idx == 0 {
				routeDial = nil
			}
			_, errs[idx] = p.AllocateConcurrentWithReceipt(
				t.Context(),
				fmt.Sprintf("nexus-s59-lane-%d", idx),
				"G4",
				false,
				routeDial,
				&receipts[idx],
			)
		}(i)
	}
	wg.Wait()
	closeAsyncOnce.Do(func() { close(releaseAsyncOp) })

	if asyncHits.Load() != 1 || maxAsyncInFlight.Load() != 1 {
		t.Fatalf("同账号 5 路并发必须精确放行 1 路异步（在途上限 1），实际 asyncHits=%d maxInFlight=%d", asyncHits.Load(), maxAsyncInFlight.Load())
	}
	if syncPostHits.Load() != 4 {
		t.Fatalf("其余 4 路必须立即并发走同步 /tun/m/assign，实际 syncPostHits=%d", syncPostHits.Load())
	}
	if rateLimit429Hits.Load() != 0 {
		t.Fatalf("5 路并发期间应实现 0 个 HTTP 429，实际=%d", rateLimit429Hits.Load())
	}

	asyncCount, throttledSyncCount := 0, 0
	for i := range lanes {
		if !errors.Is(errs[i], ErrNoCapacity) {
			t.Fatalf("第 %d 路应归类为无库存 ErrNoCapacity，实际 err=%v", i, errs[i])
		}
		if errors.Is(errs[i], ErrRateLimit) {
			t.Fatalf("第 %d 路不应触发 ErrRateLimit，实际 err=%v", i, errs[i])
		}
		r := receipts[i]
		if r.AsyncRateLimited {
			t.Fatalf("第 %d 路未遇 429 不应置 AsyncRateLimited：%+v", i, r)
		}
		switch r.AllocChannel {
		case AllocChannelAsyncV1Beta:
			if r.AsyncThrottled {
				t.Fatalf("拿到异步槽位的第 %d 路不应置 AsyncThrottled：%+v", i, r)
			}
			asyncCount++
		case AllocChannelSyncTunnel:
			if !r.AsyncThrottled {
				t.Fatalf("被节流分流到同步通道的第 %d 路应置 AsyncThrottled=true：%+v", i, r)
			}
			throttledSyncCount++
		default:
			t.Fatalf("第 %d 路通道标识异常：%+v", i, r)
		}
	}
	if asyncCount != 1 || throttledSyncCount != 4 {
		t.Fatalf("回执分流统计不符：asyncCount=%d throttledSyncCount=%d", asyncCount, throttledSyncCount)
	}
	assertPoisonNotCalled(t, marker)
}

func TestS59AsyncCooldown62sThrottlesThenRecoversAndCanAttemptAsyncNow(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	baseTime := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	advanceClock := overrideAsyncQuotaClockForTest(t, baseTime)

	var (
		asyncHits  atomic.Int32
		syncHits   atomic.Int32
		inPollHook atomic.Bool
	)
	pollEntered := make(chan struct{}, 1)
	releasePoll := make(chan struct{})
	var closePollOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":300,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			n := asyncHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"name":"operations/op-s59-cd-%d","done":false}`, n)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/operations/op-s59-cd-"):
			opName := strings.TrimPrefix(r.URL.Path, "/v1/")
			if opName == "operations/op-s59-cd-1" && inPollHook.CompareAndSwap(false, true) {
				pollEntered <- struct{}{}
				select {
				case <-releasePoll:
				case <-r.Context().Done():
					return
				}
			}
			_, _ = fmt.Fprintf(w, `{"name":%q,"done":true,"error":{"code":9,"message":"CreateAssignment: generic::resource_exhausted","details":[{"reason":"NO_RUNTIMES"}]}}`, opName)
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-cd-sync"}`))
				return
			}
			syncHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"no capacity"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer closePollOnce.Do(func() { close(releasePoll) })

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

	p, marker := makeS59AsyncProfile(t, "s59-cd@example.invalid", "colab-nexus-s59cd001")

	// 初始可读探测：有配额项目且未禁用、无在途、无冷却 -> true；关闭开关或清空配额 -> false。
	if !p.CanAttemptAsyncNow() || !p.directRunner().CanAttemptAsyncNow() {
		t.Fatal("初始状态下 CanAttemptAsyncNow 应为 true")
	}
	t.Setenv(cliAsyncAllocEnv, "off")
	if p.CanAttemptAsyncNow() {
		t.Fatal("环境变量关闭异步时 CanAttemptAsyncNow 必须返回 false")
	}
	t.Setenv(cliAsyncAllocEnv, "")

	// 第 1 路在 t0 发出 POST，在途期间 CanAttemptAsyncNow 必须为 false。
	var rec1 AllocationReceipt
	done1 := make(chan error, 1)
	go func() {
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-cd-1", "G4", false, nil, &rec1)
		done1 <- err
	}()
	<-pollEntered
	if p.CanAttemptAsyncNow() || p.directRunner().CanAttemptAsyncNow() {
		t.Fatal("异步操作在途期间 CanAttemptAsyncNow 必须为 false")
	}
	// 模拟轮询耗时 10 秒后落定，消耗起算时刻仍应锚定在 POST 发出时刻 t0。
	advanceClock(10 * time.Second)
	closePollOnce.Do(func() { close(releasePoll) })
	if err := <-done1; !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("第 1 路应返回无库存 ErrNoCapacity，实际：%v", err)
	}
	if rec1.AllocChannel != AllocChannelAsyncV1Beta || rec1.AsyncThrottled {
		t.Fatalf("第 1 路回执应为正常异步通道：%+v", rec1)
	}

	// 推进到 t0 + 61s（距 POST 仅 61 秒，未满 62 秒）：CanAttemptAsyncNow 仍为 false，申请自动走同步。
	advanceClock(51 * time.Second)
	if p.CanAttemptAsyncNow() {
		t.Fatal("距上次异步 POST 仅 61 秒时 CanAttemptAsyncNow 必须仍为 false")
	}
	var rec2 AllocationReceipt
	if _, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-cd-2", "G4", false, nil, &rec2); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("62 秒窗内同步分流应返回 ErrNoCapacity，实际：%v", err)
	}
	if rec2.AllocChannel != AllocChannelSyncTunnel || !rec2.AsyncThrottled || asyncHits.Load() != 1 || syncHits.Load() != 1 {
		t.Fatalf("62 秒冷却窗内应自动双轨走同步：rec=%+v async=%d sync=%d", rec2, asyncHits.Load(), syncHits.Load())
	}

	// 再推进 1 秒到 t0 + 62s：冷却期满，自动恢复走异步！
	advanceClock(time.Second)
	if !p.CanAttemptAsyncNow() {
		t.Fatal("距上次异步 POST 已满 62 秒时 CanAttemptAsyncNow 应恢复为 true")
	}
	var rec3 AllocationReceipt
	if _, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-cd-3", "G4", false, nil, &rec3); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("满 62 秒恢复异步后应返回 ErrNoCapacity，实际：%v", err)
	}
	if rec3.AllocChannel != AllocChannelAsyncV1Beta || rec3.AsyncThrottled || asyncHits.Load() != 2 || syncHits.Load() != 1 {
		t.Fatalf("满 62 秒后必须恢复走异步通道：rec=%+v async=%d sync=%d", rec3, asyncHits.Load(), syncHits.Load())
	}
	assertPoisonNotCalled(t, marker)
}

func TestS59ZeroByteProxyDialFailureDoesNotConsumeAsyncQuota(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	baseTime := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)
	overrideAsyncQuotaClockForTest(t, baseTime)

	var (
		mu        sync.Mutex
		createdID string
		asyncHits atomic.Int32
		syncHits  atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":300,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			asyncHits.Add(1)
			mu.Lock()
			createdID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"name":"operations/op-s59-0byte-ok","done":true}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			mu.Lock()
			id := createdID
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + id,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"endpoint":   "gpu-g4-s-s59relay01",
					"url":        "https://gpu-g4-s-s59relay01.colab.example",
					"token":      "FAKE-S59-RELAY-TOK",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		case r.URL.Path == "/tun/m/assign":
			syncHits.Add(1)
			http.Error(w, "should relay via async without sync", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

	p, marker := makeS59AsyncProfile(t, "s59-0byte@example.invalid", "colab-nexus-s590byte")

	badDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("socks5 dial connection refused")
	}
	goodDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	pre := &CLIPreflightSnapshot{
		VerifiedAt: time.Now().UTC(),
		Rows:       []CLIListedSession{},
		Local:      map[string]CLIListedSession{},
		Info:       &CCUInfo{CurrentBalance: 300, ConsumptionRateHourly: 0, AssignmentsCount: 0},
	}

	// 第 1 路坏代理 0 字节拨号失败：绝不消耗异步配额，不推进冷却窗口。
	recBad := &AllocationReceipt{
		Preflight:       pre,
		RecordClaim:     func(string, string) error { return nil },
		ReviewEndpoints: []string{},
		ReviewRate:      0,
	}
	_, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-bad", "G4", false, badDial, recBad)
	if !errors.Is(err, ErrCLIProxyFailed) || recBad.Started {
		t.Fatalf("0 字节拨号失败应返回 ErrCLIProxyFailed 且 Started=false：err=%v started=%v", err, recBad.Started)
	}
	if !p.CanAttemptAsyncNow() {
		t.Fatal("0 字节拨号失败绝不可消耗异步配额或置冷却窗，CanAttemptAsyncNow 必须仍为 true")
	}

	// 同毫秒内第 2 路健康代理立刻接棒走异步并拿卡成功！
	recGood := &AllocationReceipt{
		Preflight:       pre,
		RecordClaim:     func(string, string) error { return nil },
		ReviewEndpoints: []string{},
		ReviewRate:      0,
	}
	sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-good", "G4", false, goodDial, recGood)
	if err != nil || sess == nil || sess.Endpoint != "gpu-g4-s-s59relay01" || sess.AllocChannel != AllocChannelAsyncV1Beta {
		t.Fatalf("健康备胎应立刻接棒走异步拿卡成功：sess=%+v err=%v", sess, err)
	}
	if recGood.AllocChannel != AllocChannelAsyncV1Beta || recGood.AsyncThrottled || asyncHits.Load() != 1 || syncHits.Load() != 0 {
		t.Fatalf("接棒统计异常：rec=%+v async=%d sync=%d", recGood, asyncHits.Load(), syncHits.Load())
	}
	assertPoisonNotCalled(t, marker)
}

func TestS59AsyncHTTP429Backoffs65sAndSeamlessFallbackToSyncWithoutAccountLock(t *testing.T) {
	t.Run("POST遇HTTP429退避异步65秒当场无缝降级同步拿卡且不锁整号", func(t *testing.T) {
		ResetAsyncQuotaLimiterForTest(t)
		baseTime := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
		advanceClock := overrideAsyncQuotaClockForTest(t, baseTime)

		var (
			mu          sync.Mutex
			createdID   string
			asyncHits   atomic.Int32
			syncHits    atomic.Int32
			return429   atomic.Bool
			syncHasCard atomic.Bool
		)
		return429.Store(true)
		syncHasCard.Store(true)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				asyncHits.Add(1)
				if return429.Load() {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for quota metric 'Create runtime requests' and limit 'Create runtime requests per minute per user'","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","domain":"googleapis.com"}]}}`))
					return
				}
				mu.Lock()
				createdID = r.URL.Query().Get("runtimeId")
				mu.Unlock()
				_, _ = w.Write([]byte(`{"name":"operations/op-s59-after429","done":true}`))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
				mu.Lock()
				id := createdID
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":        "runtimes/" + id,
					"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
					"connectionInfo": map[string]any{
						"endpoint":   "gpu-g4-s-s59recover",
						"url":        "https://gpu-g4-s-s59recover.colab.example",
						"token":      "FAKE-S59-RECOVER-TOK",
						"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
				})
			case r.URL.Path == "/tun/m/assign":
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s59-429fb"}`))
					return
				}
				syncHits.Add(1)
				if syncHasCard.Load() {
					_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"m-s-s59-429sync","variant":1,"runtimeProxyInfo":{"token":"FAKE-SYNC-TOK","tokenExpiresInSeconds":3600,"url":"https://sync-429.example"}}`))
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"message":"no capacity on sync"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

		const quotaProj = "colab-nexus-s5942901"
		p, marker := makeS59AsyncProfile(t, "s59-429@example.invalid", quotaProj)

		var claims [][2]string
		pre := &CLIPreflightSnapshot{
			VerifiedAt: time.Now().UTC(),
			Rows:       []CLIListedSession{},
			Local:      map[string]CLIListedSession{},
			Info:       &CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 0, AssignmentsCount: 0},
		}
		rec1 := &AllocationReceipt{
			Preflight:       pre,
			ReviewEndpoints: []string{},
			ReviewRate:      0,
			RecordClaim: func(ep, op string) error {
				claims = append(claims, [2]string{ep, op})
				return nil
			},
		}

		// 1. 异步遇 HTTP 429：不返 ErrRateLimit、不清空配额项目、当场无缝降级同步拿卡成功！
		sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-429-1", "G4", false, nil, rec1)
		if err != nil || sess == nil || sess.Endpoint != "m-s-s59-429sync" || sess.AllocChannel != AllocChannelSyncTunnel {
			t.Fatalf("异步 429 应无缝降级同步成功拿卡，不应报错或锁整号：sess=%+v err=%v", sess, err)
		}
		if !rec1.AsyncRateLimited || rec1.AsyncThrottled || rec1.AllocChannel != AllocChannelSyncTunnel {
			t.Fatalf("429 降级回执字段异常：%+v", rec1)
		}
		if rec1.AsyncFallbackReason != cliAsyncRateLimitFallbackReason {
			t.Fatalf("429 降级原因文案不符：got=%q want=%q", rec1.AsyncFallbackReason, cliAsyncRateLimitFallbackReason)
		}
		if p.QuotaProject() != quotaProj {
			t.Fatalf("HTTP 429 绝不可清空账号配额项目缓存，实际=%q", p.QuotaProject())
		}
		if len(claims) < 3 || !strings.HasPrefix(claims[len(claims)-2][0], "nexus-") || claims[len(claims)-1] != [2]string{"", ""} {
			t.Fatalf("429 降级同步前必须把 nexus-ID 线索重置为 ('','')，实际 claims=%v", claims)
		}

		// 2. 64 秒仍在 65 秒退避窗内：CanAttemptAsyncNow=false，直接走同步不触碰 /v1beta/runtimes。
		syncHasCard.Store(false)
		return429.Store(false)
		advanceClock(64 * time.Second)
		if p.CanAttemptAsyncNow() {
			t.Fatal("429 退避第 64 秒时 CanAttemptAsyncNow 必须仍为 false")
		}
		rec2 := &AllocationReceipt{}
		_, err2 := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-429-2", "G4", false, nil, rec2)
		if !errors.Is(err2, ErrNoCapacity) || errors.Is(err2, ErrRateLimit) {
			t.Fatalf("退避窗内走同步无库存应返回 ErrNoCapacity 而非 ErrRateLimit，实际：%v", err2)
		}
		if rec2.AllocChannel != AllocChannelSyncTunnel || !rec2.AsyncThrottled || rec2.AsyncRateLimited || asyncHits.Load() != 1 || syncHits.Load() != 2 {
			t.Fatalf("64 秒退避窗内应仅走同步不访问异步接口：rec=%+v async=%d sync=%d", rec2, asyncHits.Load(), syncHits.Load())
		}

		// 3. 满 65 秒自动解除异步退避，重新走异步通道成功拿卡！
		advanceClock(time.Second)
		if !p.CanAttemptAsyncNow() {
			t.Fatal("满 65 秒退避期后 CanAttemptAsyncNow 必须恢复为 true")
		}
		rec3 := &AllocationReceipt{}
		sess3, err3 := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-429-3", "G4", false, nil, rec3)
		if err3 != nil || sess3 == nil || sess3.Endpoint != "gpu-g4-s-s59recover" || sess3.AllocChannel != AllocChannelAsyncV1Beta {
			t.Fatalf("满 65 秒后应自动恢复异步通道并成功拿卡：sess=%+v err=%v", sess3, err3)
		}
		if asyncHits.Load() != 2 || rec3.AllocChannel != AllocChannelAsyncV1Beta || rec3.AsyncRateLimited || rec3.AsyncThrottled {
			t.Fatalf("恢复异步后的统计或回执异常：async=%d rec=%+v", asyncHits.Load(), rec3)
		}
		assertPoisonNotCalled(t, marker)
	})

	t.Run("HTTP412活跃实例满绝不误走429降级同步", func(t *testing.T) {
		ResetAsyncQuotaLimiterForTest(t)
		var syncHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = w.Write([]byte(`{"error":{"code":412,"status":"FAILED_PRECONDITION","message":"Too many active runtimes"}}`))
			case r.URL.Path == "/tun/m/assign":
				syncHits.Add(1)
				http.Error(w, "412 must not fallback to sync", http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

		p, marker := makeS59AsyncProfile(t, "s59-412@example.invalid", "colab-nexus-s5941201")
		rec := &AllocationReceipt{}
		_, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-412", "G4", false, nil, rec)
		if !errors.Is(err, ErrTooManyAssignments) {
			t.Fatalf("HTTP 412 必须透传 ErrTooManyAssignments，实际：%v", err)
		}
		if syncHits.Load() != 0 || rec.AsyncRateLimited {
			t.Fatalf("HTTP 412 绝不可降级同步或置 AsyncRateLimited：sync=%d rec=%+v", syncHits.Load(), rec)
		}
		assertPoisonNotCalled(t, marker)
	})

	t.Run("同步操作封套返回RPC限流RATE_LIMIT_EXCEEDED同样退避65秒无缝降级同步", func(t *testing.T) {
		ResetAsyncQuotaLimiterForTest(t)
		baseTime := time.Date(2026, 12, 18, 19, 0, 0, 0, time.UTC)
		overrideAsyncQuotaClockForTest(t, baseTime)

		var syncHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				_, _ = w.Write([]byte(`{"name":"operations/op-s59-rpc-rl","done":true,"error":{"code":8,"message":"Quota exceeded for quota metric create_runtime_requests","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`))
			case r.URL.Path == "/tun/m/assign":
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-rpc-rl"}`))
					return
				}
				syncHits.Add(1)
				_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"m-s-s59-rpcrl-sync","variant":1,"runtimeProxyInfo":{"token":"FAKE-RPC-RL-TOK","tokenExpiresInSeconds":3600,"url":"https://rpcrl.example"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

		p, marker := makeS59AsyncProfile(t, "s59-rpcrl@example.invalid", "colab-nexus-s59rpcrl")
		rec := &AllocationReceipt{}
		sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s59-rpcrl", "G4", false, nil, rec)
		if err != nil || sess == nil || sess.Endpoint != "m-s-s59-rpcrl-sync" || !rec.AsyncRateLimited || syncHits.Load() != 1 {
			t.Fatalf("RPC 限流应触发 65 秒退避并降级同步成功：sess=%+v rec=%+v sync=%d err=%v", sess, rec, syncHits.Load(), err)
		}
		if p.CanAttemptAsyncNow() {
			t.Fatal("RPC 限流退避期间 CanAttemptAsyncNow 必须为 false")
		}
		assertPoisonNotCalled(t, marker)
	})
}

func TestS59ResetAsyncQuotaLimiterForTestHook(t *testing.T) {
	baseTime := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	overrideAsyncQuotaClockForTest(t, baseTime)

	p, _ := makeS59AsyncProfile(t, "s59-reset@example.invalid", "colab-nexus-s59rst01")
	lease, ok := defaultCLIAsyncQuotaLimiter.tryAcquireAsyncSlot(p.home, baseTime)
	if !ok {
		t.Fatal("首次获取异步槽位应成功")
	}
	lease.markConsumed(baseTime)
	lease.release()
	if p.CanAttemptAsyncNow() {
		t.Fatal("消耗配额后冷却期内 CanAttemptAsyncNow 应为 false")
	}

	ResetAsyncQuotaLimiterForTest(t)
	if !p.CanAttemptAsyncNow() {
		t.Fatal("调用 ResetAsyncQuotaLimiterForTest 后应立即恢复 CanAttemptAsyncNow=true")
	}

	t.Run("传入nil句柄触发panic拦截", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("ResetAsyncQuotaLimiterForTest(nil) 必须 panic")
			}
		}()
		ResetAsyncQuotaLimiterForTest(nil)
	})
}
