package colab

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestS65_P0_01_ConcurrentDualTrackAsyncDoesNotStealPeerEndpoint 验证 P0-01（S64-A6-01）：
// 双轨并发（异步公开接口 + 同步隧道接口）中，同步兄弟卡已在云端建出并进入 /tun/m/assignments
// 但同步响应尚未回到 g.accept 时，异步路反查严禁启用「唯一新增」启发式抢认同步兄弟卡端点，
// 且两路绝不能越过 beforePersist 将同一端点双写进 sessions.json。
func TestS65_P0_01_ConcurrentDualTrackAsyncDoesNotStealPeerEndpoint(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const peerEP = "gpu-g4-s-s65peerwin01"
	var (
		mu           sync.Mutex
		createdID    string
		peerWon      atomic.Bool
		postReceived = make(chan struct{})
		asyncReady   = make(chan struct{})
		releasePoll  = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			if !peerWon.Load() {
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
				return
			}
			// 此时同步兄弟卡已在云端建出并可见，但同步响应尚未回到本机 g.accept
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + peerEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-peer-sync-s65.prod.colab.dev","token":"FAKE-PEER-S65-TOK-TEST-ONLY","tokenExpiresInSeconds":3600}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			mu.Lock()
			createdID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			select {
			case <-postReceived:
			default:
				close(postReceived)
			}
			_, _ = w.Write([]byte(`{"name":"operations/op-s65-a601","done":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s65-a601":
			select {
			case <-asyncReady:
			default:
				close(asyncReady)
			}
			<-releasePoll
			_, _ = w.Write([]byte(`{"name":"operations/op-s65-a601","done":true}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			mu.Lock()
			id := createdID
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + id,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"url":        "https://8080-async-self-s65.prod.colab.dev",
					"token":      "FAKE-ASYNC-S65-TOK-TEST-ONLY",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s65-a601"}`))
				return
			}
			<-asyncReady
			// 谷歌服务端建出 peerEP 后清单立即可见，同步响应仍在远程代理回传途中（尚未抵达 g.accept）
			peerWon.Store(true)
			select {
			case <-releasePoll:
			default:
				close(releasePoll)
			}
			time.Sleep(150 * time.Millisecond)
			_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"` + peerEP + `","variant":1,"runtimeProxyInfo":{"token":"FAKE-PEER-S65-TOK-TEST-ONLY","tokenExpiresInSeconds":3600,"url":"https://8080-peer-sync-s65.prod.colab.dev"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
	prevWaits := cliAsyncEndpointResolveWaits
	cliAsyncEndpointResolveWaits = []time.Duration{0, 10 * time.Millisecond}
	t.Cleanup(func() { cliAsyncEndpointResolveWaits = prevWaits })

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-S65-A601-TOK-TEST-ONLY",
		"refresh_token": "FAKE-S65-A601-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-S65-A601-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("s65-a601@example.invalid")
	p.SetQuotaProject("colab-nexus-s65a601")

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	var (
		sessA, sessB *CLIListedSession
		errA, errB   error
		wg           sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		sessA, errA = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s65-async", "G4", false, nil, &AllocationReceipt{})
	}()
	select {
	case <-postReceived:
	case <-time.After(3 * time.Second):
		t.Fatal("等待异步路发出创建请求超时")
	}
	go func() {
		defer wg.Done()
		sessB, errB = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s65-sync", "G4", false, dial, &AllocationReceipt{})
	}()
	wg.Wait()

	if errB != nil || sessB == nil || sessB.Endpoint != peerEP {
		t.Fatalf("同步兄弟路应正常胜出并认领 %s：sessB=%+v errB=%v", peerEP, sessB, errB)
	}
	if errA != nil || sessA == nil {
		t.Fatalf("异步路应保留自身运行时编号而不得抢认冲突报错：sessA=%+v errA=%v", sessA, errA)
	}
	if sessA.Endpoint == peerEP {
		t.Fatalf("P0-01 复现：异步路竟抢认了同步兄弟在途端点 %s（PublicRuntimeID=%s）", peerEP, sessA.PublicRuntimeID)
	}
	local, lErr := p.localSessionIndex()
	if lErr != nil {
		t.Fatal(lErr)
	}
	if local["nexus-s65-async"].Endpoint == peerEP {
		t.Fatalf("sessions.json 被写脏：异步会话写入了同步兄弟端点 %s", peerEP)
	}
	if local["nexus-s65-sync"].Endpoint != peerEP {
		t.Fatalf("同步兄弟会话映射丢失：%+v", local)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P0_01_BeforePersistAtomicReservation 验证同一批组内两路并发持久化同一端点时，
// beforePersist 必须原子占位，绝不允许两路同时落盘 sessions.json 产生双别名指向同一端点。
func TestS65_P0_01_BeforePersistAtomicReservation(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const dupEP = "gpu-g4-s-s65dup0001"
	var (
		postCount atomic.Int32
		bothIn    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s65-dup"}`))
				return
			}
			if postCount.Add(1) == 2 {
				close(bothIn)
			}
			select {
			case <-bothIn:
			case <-time.After(3 * time.Second):
			}
			// 极端故障下两路同步返回相同端点，检验 beforePersist 原子占位防双写 sessions.json
			_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"` + dupEP + `","variant":1,"runtimeProxyInfo":{"token":"FAKE-DUP-TOK-TEST-ONLY","tokenExpiresInSeconds":3600,"url":"https://8080-dup-s65.prod.colab.dev"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-S65-DUP-TOK-TEST-ONLY",
		"refresh_token": "FAKE-S65-DUP-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-S65-DUP-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("s65-dup@example.invalid")

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	var (
		s1, s2 *CLIListedSession
		e1, e2 error
		wg     sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		s1, e1 = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s65-dup1", "G4", false, dial, &AllocationReceipt{})
	}()
	go func() {
		defer wg.Done()
		s2, e2 = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s65-dup2", "G4", false, dial, &AllocationReceipt{})
	}()
	wg.Wait()

	okCount := 0
	conflictCount := 0
	for _, pair := range []struct {
		s *CLIListedSession
		e error
	}{{s1, e1}, {s2, e2}} {
		if pair.e == nil && pair.s != nil {
			okCount++
		} else if errors.Is(pair.e, ErrRuntimeCleanupUnconfirmed) {
			conflictCount++
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("应恰有 1 路成功且 1 路触发归属冲突：ok=%d conflict=%d e1=%v e2=%v", okCount, conflictCount, e1, e2)
	}
	local, lErr := p.localSessionIndex()
	if lErr != nil {
		t.Fatal(lErr)
	}
	dupWriters := 0
	for _, entry := range local {
		if entry.Endpoint == dupEP {
			dupWriters++
		}
	}
	if dupWriters != 1 {
		t.Fatalf("sessions.json 绝不能出现双别名同端点（beforePersist 未原子占位）：count=%d local=%+v", dupWriters, local)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P0_02_NativePostErrorsPreservedAfterOuterCancel 验证 P0-02（S64-A6-02）：
// 原生同步/异步 POST 在脱离取消的回执上下文中运行，首胜取消外层 ctx 后：
// 1）同步 POST 收到 HTTP 504 网关异常不得洗白为 VerifiedNoExtra 取消错误，必须落入待核对保护；
// 2）同步 POST 在有老卡时收到 HTTP 503 无库存不得洗白为取消进而误隔离，必须保留 ErrNoCapacity；
// 3）异步 POST 已发字节后遇代理断流叠加首胜取消，清理阶段必须识别代理故障并立即切换直连止损。
func TestS65_P0_02_NativePostErrorsPreservedAfterOuterCancel(t *testing.T) {
	t.Run("同步504在首胜取消后不得洗白为核清取消", func(t *testing.T) {
		ResetAsyncQuotaLimiterForTest(t)
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		const winEP = "gpu-g4-s-s65win504"
		var (
			postSeq     atomic.Int32
			bothPosted  = make(chan struct{})
			outerCancel = make(chan struct{})
			cancelOnce  sync.Once
			won         atomic.Bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
				_, _ = w.Write([]byte(`{"email":"s65-504@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
				if !won.Load() {
					_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
					return
				}
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + winEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-win504.prod.colab.dev","token":"FAKE-WIN504-TEST-ONLY","tokenExpiresInSeconds":3600}}]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
				if !won.Load() {
					_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
					return
				}
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":12.35,"assignmentsCount":1}`))
			case r.URL.Path == "/tun/m/assign":
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s65-504"}`))
					return
				}
				n := postSeq.Add(1)
				if n == 2 {
					close(bothPosted)
				}
				if n == 1 {
					<-bothPosted
					won.Store(true)
					_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"` + winEP + `","variant":1,"runtimeProxyInfo":{"token":"FAKE-WIN504-TEST-ONLY","tokenExpiresInSeconds":3600,"url":"https://8080-win504.prod.colab.dev"}}`))
					return
				}
				// 路 2 等待先胜路返回并取消共享外层 ctx 后，返回谷歌真实 HTTP 504
				<-outerCancel
				w.WriteHeader(http.StatusGatewayTimeout)
				_, _ = w.Write([]byte(`{"error":{"code":504,"message":"Gateway Timeout"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "FAKE-S65-504-TOK-TEST-ONLY",
			"refresh_token": "FAKE-S65-504-RT-TEST-ONLY",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "FAKE-S65-504-CID-TEST-ONLY",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetVerifiedIdentity("s65-504@example.invalid")

		roundCtx, cancelRound := context.WithCancel(WithCLIAllocationShutdown(t.Context(), t.Context()))
		defer cancelRound()

		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}

		var (
			errs [2]error
			wg   sync.WaitGroup
		)
		names := [2]string{"nexus-s65-win1", "nexus-s65-504p"}
		wg.Add(2)
		for idx := range 2 {
			go func() {
				defer wg.Done()
				_, errs[idx] = p.AllocateConcurrentWithReceipt(roundCtx, names[idx], "G4", false, dial, &AllocationReceipt{})
				if errs[idx] == nil {
					cancelOnce.Do(func() {
						cancelRound()
						close(outerCancel)
					})
				}
			}()
		}
		wg.Wait()

		var winCount int
		var peerErr error
		for _, e := range errs {
			if e == nil {
				winCount++
			} else {
				peerErr = e
			}
		}
		if winCount != 1 {
			t.Fatalf("应恰有 1 路胜出：errs=%v", errs)
		}
		if isVerifiedNoExtraError(peerErr) {
			t.Fatalf("P0-02 复现：真实 HTTP 504 在首胜取消后被洗白成核清取消 peerErr=%v", peerErr)
		}
		if !errors.Is(peerErr, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("HTTP 504 必须触发待核对隔离 ErrRuntimeCleanupUnconfirmed，实际 peerErr=%v", peerErr)
		}
		assertPoisonNotCalled(t, marker)
	})

	t.Run("有老卡账号同步503在首胜取消后保留无库存不误隔离", func(t *testing.T) {
		ResetAsyncQuotaLimiterForTest(t)
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		const oldEP = "gpu-g4-s-s65old503"
		const winEP = "gpu-g4-s-s65win503"
		var (
			postSeq     atomic.Int32
			bothPosted  = make(chan struct{})
			outerCancel = make(chan struct{})
			won         atomic.Bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
				_, _ = w.Write([]byte(`{"email":"s65-504@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
				if !won.Load() {
					_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + oldEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-old503.prod.colab.dev","token":"FAKE-OLD503-TEST-ONLY","tokenExpiresInSeconds":3600}}]}`))
					return
				}
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + oldEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-old503.prod.colab.dev","token":"FAKE-OLD503-TEST-ONLY","tokenExpiresInSeconds":3600}},{"endpoint":"` + winEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-win503.prod.colab.dev","token":"FAKE-WIN503-TEST-ONLY","tokenExpiresInSeconds":3600}}]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
				if !won.Load() {
					_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":12.35,"assignmentsCount":1}`))
					return
				}
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":24.70,"assignmentsCount":2}`))
			case r.URL.Path == "/tun/m/assign":
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s65-503"}`))
					return
				}
				n := postSeq.Add(1)
				if n == 2 {
					close(bothPosted)
				}
				if n == 1 {
					<-bothPosted
					won.Store(true)
					_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"` + winEP + `","variant":1,"runtimeProxyInfo":{"token":"FAKE-WIN503-TEST-ONLY","tokenExpiresInSeconds":3600,"url":"https://8080-win503.prod.colab.dev"}}`))
					return
				}
				<-outerCancel
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"message":"Cannot assign backend: no capacity"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "FAKE-S65-503-TOK-TEST-ONLY",
			"refresh_token": "FAKE-S65-503-RT-TEST-ONLY",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "FAKE-S65-503-CID-TEST-ONLY",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetVerifiedIdentity("s65-503@example.invalid")
		if err := p.persistNativeSessionState(cliSessionStateFileEntry{
			Name: "nexus-old-503", Endpoint: oldEP, Accelerator: "G4", Variant: "GPU", MachineShape: "STANDARD",
			URL: "https://8080-old503.prod.colab.dev", Token: "FAKE-OLD503-TEST-ONLY",
			TokenExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}

		roundCtx, cancelRound := context.WithCancel(WithCLIAllocationShutdown(t.Context(), t.Context()))
		defer cancelRound()
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}

		var (
			errs       [2]error
			cancelOnce sync.Once
			wg         sync.WaitGroup
		)
		names := [2]string{"nexus-s65-w503", "nexus-s65-n503"}
		wg.Add(2)
		for idx := range 2 {
			go func() {
				defer wg.Done()
				_, errs[idx] = p.AllocateConcurrentWithReceipt(roundCtx, names[idx], "G4", false, dial, &AllocationReceipt{})
				if errs[idx] == nil {
					cancelOnce.Do(func() {
						cancelRound()
						close(outerCancel)
					})
				}
			}()
		}
		wg.Wait()

		var winCount int
		var peerErr error
		for _, e := range errs {
			if e == nil {
				winCount++
			} else {
				peerErr = e
			}
		}
		if winCount != 1 {
			t.Fatalf("应恰有 1 路胜出：errs=%v", errs)
		}
		if !errors.Is(peerErr, ErrNoCapacity) {
			t.Fatalf("P0-02 复现：有老卡账号收到明确 503 无库存却被洗白成 %v", peerErr)
		}
		if errors.Is(peerErr, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("明确 503 无库存不应误触发待核对隔离：peerErr=%v", peerErr)
		}
		assertPoisonNotCalled(t, marker)
	})

	t.Run("异步POST已发字节后代理断流叠加首胜取消须立即切默认出口并保留代理故障信号", func(t *testing.T) {
		ResetAsyncQuotaLimiterForTest(t)
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		var (
			outerCtx, cancelOuter = context.WithCancel(WithCLIAllocationShutdown(t.Context(), t.Context()))
			proxyDialCalls        atomic.Int32
			deleteCalls           atomic.Int32
		)
		defer cancelOuter()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				// 模拟首胜先取消外层 ctx，随后代理中途断流（劫持直接断开 TCP 连接）
				cancelOuter()
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, hErr := hj.Hijack()
					if hErr == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
				deleteCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"Runtime not found"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "FAKE-S65-APROXY-TOK-TEST-ONLY",
			"refresh_token": "FAKE-S65-APROXY-RT-TEST-ONLY",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "FAKE-S65-APROXY-CID-TEST-ONLY",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetQuotaProject("colab-nexus-s65aprx")

		// 代理首次拨号放通（让 POST 发出字节并由服务端断流），之后若仍继续用坏代理则立即报错
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			if proxyDialCalls.Add(1) > 1 {
				return nil, io.ErrUnexpectedEOF
			}
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		}

		_, _, err = p.nativeAssignSessionWithBatch(outerCtx, "nexus-s65-aprx", "G4", false, dial, &AllocationReceipt{}, nil, nil, nil)
		if err == nil {
			t.Fatal("期望返回代理故障错误，实际为 nil")
		}
		if !hasProxyFailedSignal(err) {
			t.Fatalf("P0-02 复现：异步 POST 已发字节代理断流叠加首胜取消后丢失代理故障信号（ProxyFailed），实际 err=%v", err)
		}
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("POST 回执不明且无 op.Name 时必须保留 ErrRuntimeCleanupUnconfirmed，实际 err=%v", err)
		}
		if proxyDialCalls.Load() > 1 {
			t.Fatalf("清理阶段应因识别代理故障立即切默认出口，不应再拨坏代理：proxyDialCalls=%d", proxyDialCalls.Load())
		}
		if deleteCalls.Load() < 1 {
			t.Fatalf("止损清理未通过默认出口发出 DELETE：deleteCalls=%d", deleteCalls.Load())
		}
		assertPoisonNotCalled(t, marker)
	})
}
