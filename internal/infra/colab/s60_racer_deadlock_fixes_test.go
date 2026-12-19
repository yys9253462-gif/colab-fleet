package colab

import (
	"context"
	"encoding/json"
	"errors"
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
)

// TestS60AsyncResolveRealTunnelEndpointWhenConnEndpointMissing 复现瑞典线上事故：
// 谷歌 GET /v1beta/runtimes/{id} 未返回 connectionInfo.endpoint 时，必须反查 /tun/m/assignments
// 解析出真实隧道端点（如 gpu-g4-s-...），绝不能把 runtimeId（nexus-<uuid>）写入会话或 sessions.json，
// 否则真卡会被游离扫描重复纳管且同批兄弟路复核误报 unattributed。
func TestS60AsyncResolveRealTunnelEndpointWhenConnEndpointMissing(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var (
		mu        sync.Mutex
		createdID string
		listed    bool
		listCalls atomic.Int32
	)
	const (
		wantProj = "proj-s60-resolve"
		realEP   = "gpu-g4-s-s60real001"
		proxyURL = "https://8080-gpu-g4-s-s60real001.prod.colab.dev"
		proxyTok = "rt-tok-s60-fake-only"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			n := listCalls.Add(1)
			mu.Lock()
			ready := listed
			mu.Unlock()
			if !ready || n < 2 {
				_, _ = w.Write([]byte(")]}'\n{\"assignments\":[]}"))
				return
			}
			// 模拟谷歌返回真实隧道端点与匹配的连接信息
			_ = json.NewEncoder(w).Encode(map[string]any{
				"assignments": []map[string]any{
					{
						"endpoint":    realEP,
						"accelerator": "G4",
						"runtimeProxyInfo": map[string]any{
							"url":                   proxyURL + "/",
							"token":                 proxyTok,
							"tokenExpiresInSeconds": 3600,
						},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":2500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			mu.Lock()
			createdID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"name":"operations/s60-op-1","done":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/s60-op-1":
			mu.Lock()
			listed = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"name":"operations/s60-op-1","done":true}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			mu.Lock()
			id := createdID
			mu.Unlock()
			// 关键：故意省略 connectionInfo.endpoint，与瑞典真实谷歌响应完全一致
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "runtimes/" + id,
				"runtimeSpec": map[string]any{
					"variant":     "VARIANT_GPU",
					"accelerator": "G4",
					"shape":       "SHAPE_STANDARD",
				},
				"connectionInfo": map[string]any{
					"url":        proxyURL,
					"token":      proxyTok,
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		default:
			t.Errorf("未预期请求：%s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.s60-fake",
		"refresh_token": "rt-s60-fake",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-s60-fake",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("s60@example.com")
	p.SetQuotaProject(wantProj)

	rec := &AllocationReceipt{}
	sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s60-g4", "G4", false, nil, rec)
	if err != nil {
		t.Fatalf("异步抢卡失败：%v", err)
	}
	mu.Lock()
	wantID := createdID
	mu.Unlock()
	if sess == nil || sess.Endpoint != realEP || sess.PublicRuntimeID != wantID {
		t.Fatalf("未解析出真实隧道端点：gotEndpoint=%q wantEndpoint=%q gotPubID=%q wantPubID=%q", sess.Endpoint, realEP, sess.PublicRuntimeID, wantID)
	}
	raw, err := os.ReadFile(filepath.Join(home, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]cliSessionStateFileEntry
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc["nexus-s60-g4"].Endpoint; got != realEP {
		t.Fatalf("sessions.json 写入了错误端点：got=%q want=%q", got, realEP)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS60ExpiredStaleLocalAliasPrunedOnReviewAndSnapshot 复现瑞典 B2/A2 永久死锁：
// 云端 0 实例而 sessions.json 残留超过 10 分钟的死记录时，必须持锁原子剪除并同步清理旁路映射，
// 后续并发批组绝不能反复秒报 ErrAllocationPreflight；同时年轻（<10 分钟）与未知创建时间的别名绝不能误删。
func TestS60ExpiredStaleLocalAliasPrunedOnReviewAndSnapshot(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"b2@example.com","scope":"` + GoogleColabScope + ` https://www.googleapis.com/auth/userinfo.email"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n{\"assignments\":[]}"))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":2496,"consumptionRateHourly":0,"assignmentsCount":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.s60-b2",
		"refresh_token": "rt-s60-b2",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-s60-b2",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("b2@example.com")

	// 写入两条不在云端但创建时间不同的本地记录 + 一条无历史记录的未知记录
	const (
		staleName = "nexus-stale-old"
		staleEP   = "nexus-561c1a16-dead-0000-0000-000000000001"
		freshName = "nexus-fresh-keep"
		freshEP   = "gpu-g4-s-freshkeep01"
		unkName   = "nexus-unk-keep"
		unkEP     = "gpu-g4-s-unknownkeep"
	)
	writeHist := func(name, ep string, ts time.Time) {
		dir := filepath.Join(home, ".config", "colab-cli", "history")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		line, _ := json.Marshal(cliHistoryEventRecord{
			Timestamp:   ts.UTC().Format(time.RFC3339Nano),
			EventType:   "session_created",
			Endpoint:    ep,
			Variant:     "GPU",
			Accelerator: "G4",
		})
		if err := os.WriteFile(filepath.Join(dir, name+".jsonl"), append(line, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeHist(staleName, staleEP, time.Now().Add(-2*time.Hour))

	// 子场景 1：仅含陈年死记录时，TryReviewInventorySnapshot 必须将其从磁盘 sessions.json 与旁路映射原子剪除
	staleDoc := map[string]cliSessionStateFileEntry{
		staleName: {Name: staleName, Endpoint: staleEP, Accelerator: "G4"},
	}
	rawStale, _ := json.Marshal(staleDoc)
	if err := os.WriteFile(filepath.Join(home, "sessions.json"), rawStale, 0o600); err != nil {
		t.Fatal(err)
	}
	sidecar := filepath.Join(home, ".nexus-public-runtimes.json")
	if err := os.WriteFile(sidecar, []byte(`{"`+staleEP+`":"`+staleEP+`","keep-other":"keep-rt"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	rows, local, info, err := p.TryReviewInventorySnapshot(t.Context(), "b2@example.com")
	if err != nil {
		t.Fatalf("陈年死别名核对不应报错：%v", err)
	}
	if len(rows) != 0 || len(local) != 0 || info == nil {
		t.Fatalf("期望剪除后清单与本地快照均为空：rows=%d local=%d", len(rows), len(local))
	}
	afterLocal, err := p.localSessionIndex()
	if err != nil {
		t.Fatal(err)
	}
	if len(afterLocal) != 0 {
		t.Fatalf("磁盘 sessions.json 未原子剪除陈年死别名：仍余 %+v", afterLocal)
	}
	rawSidecar, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	var sc map[string]string
	if err := json.Unmarshal(rawSidecar, &sc); err != nil {
		t.Fatal(err)
	}
	if _, exists := sc[staleEP]; exists {
		t.Fatalf("旁路文件 .nexus-public-runtimes.json 未移除过期死端点：%v", sc)
	}
	if sc["keep-other"] != "keep-rt" {
		t.Fatalf("旁路文件误删了其他未过期键：%v", sc)
	}

	// 子场景 2：年轻（2 分钟前）和未知创建时间的本地别名绝不能被误删
	writeHist(freshName, freshEP, time.Now().Add(-2*time.Minute))
	protectDoc := map[string]cliSessionStateFileEntry{
		freshName: {Name: freshName, Endpoint: freshEP, Accelerator: "G4"},
		unkName:   {Name: unkName, Endpoint: unkEP, Accelerator: "G4"},
	}
	rawProtect, _ := json.Marshal(protectDoc)
	if err := os.WriteFile(filepath.Join(home, "sessions.json"), rawProtect, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = p.TryReviewInventorySnapshot(t.Context(), "b2@example.com")
	if !errors.Is(err, ErrAllocationPreflight) {
		t.Fatalf("含年轻/未知别名时必须返回 ErrAllocationPreflight，实际：%v", err)
	}
	keptLocal, err := p.localSessionIndex()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := keptLocal[freshName]; !ok {
		t.Fatalf("误删了创建不到 10 分钟的本地别名 %s", freshName)
	}
	if _, ok := keptLocal[unkName]; !ok {
		t.Fatalf("误删了创建时间未知的本地别名 %s", unkName)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS60SnapshotFallbackAlsoPrunesExpiredLocalAlias 确保即使未命中预检复用窗口，
// g.snapshot() 回退全量查清单后也能原子剪除超 10 分钟死别名，不陷入永久 ErrAllocationPreflight 死循环。
func TestS60SnapshotFallbackAlsoPrunesExpiredLocalAlias(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n{\"assignments\":[]}"))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assign":
			// 预检放行后到达 GET /tun/m/assign 时返回无库存 503，避免继续真申请
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.s60-snap",
		"refresh_token": "rt-s60-snap",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-s60-snap",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	const (
		staleName = "nx-g4-586cd8"
		staleEP   = "gpu-g4-s-use5c2-stale001"
	)
	histDir := filepath.Join(home, ".config", "colab-cli", "history")
	if err := os.MkdirAll(histDir, 0o700); err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(cliHistoryEventRecord{
		Timestamp:   time.Now().Add(-10 * 24 * time.Hour).UTC().Format(time.RFC3339Nano),
		EventType:   "session_created",
		Endpoint:    staleEP,
		Variant:     "GPU",
		Accelerator: "G4",
	})
	if err := os.WriteFile(filepath.Join(histDir, staleName+".jsonl"), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	rawStale, _ := json.Marshal(map[string]cliSessionStateFileEntry{
		staleName: {Name: staleName, Endpoint: staleEP, Accelerator: "G4"},
	})
	if err := os.WriteFile(filepath.Join(home, "sessions.json"), rawStale, 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("a2@example.com")

	rec := &AllocationReceipt{
		ReviewEndpoints: nil,
		ReviewRate:      0,
		RecordClaim:     func(string, string) error { return nil },
	}
	_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s60-a2-next", "G4", false, nil, rec)
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("g.snapshot() 回退路径剪除 10 天前死别名后应到达无库存 503，实际：%v", err)
	}
	afterLocal, lErr := p.localSessionIndex()
	if lErr != nil || len(afterLocal) != 0 {
		t.Fatalf("g.snapshot() 回退后 sessions.json 仍残留死别名：err=%v local=%+v", lErr, afterLocal)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS60PreflightSharedFailureStopsLateFollowersReopeningBatch 验证首路预检发生账号/基线级失败封批后，
// 晚到兄弟路必须直接返回 ErrAllocationPeerPreflightSkipped，绝不能重开新批重复查预检并刷满假错误。
func TestS60PreflightSharedFailureStopsLateFollowersReopeningBatch(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var (
		listCalls   atomic.Int32
		leaderIn    = make(chan struct{}, 1)
		releaseLead = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			n := listCalls.Add(1)
			if n == 1 {
				select {
				case leaderIn <- struct{}{}:
				default:
				}
				<-releaseLead
			}
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"gpu-l4-s-existing01","accelerator":"L4"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			// 云端真实有 1 张 L4（2.73/h），与传入基线 ReviewRate=0 不一致，稳定触发 ErrAllocationPreflight
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":2.73,"assignmentsCount":1}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.s60-batch",
		"refresh_token": "rt-s60-batch",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-s60-batch",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("batch@example.com")

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// 先启动首路并等它进入 snapshot 且已封入第一批
	leadErrCh := make(chan error, 1)
	go func() {
		rec := &AllocationReceipt{ReviewRate: 0, RecordClaim: func(string, string) error { return nil }}
		_, e := p.AllocateConcurrentWithReceipt(ctx, "nexus-s60-lead", "G4", false, nil, rec)
		leadErrCh <- e
	}()
	<-leaderIn

	// 放行首路使其以 ErrAllocationPreflight 封批；几乎同时启动晚到兄弟路
	close(releaseLead)
	leadErr := <-leadErrCh
	if !errors.Is(leadErr, ErrAllocationPreflight) {
		t.Fatalf("期望首路返回 ErrAllocationPreflight，实际：%v", leadErr)
	}

	// 启动紧接着进入的兄弟路：模拟真实生产中微秒级落后进 joinWithReceipt 的场景
	peerDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	recPeer := &AllocationReceipt{ReviewRate: 0, RecordClaim: func(string, string) error { return nil }}
	// 为了在无共享标记时也稳定复现竞态，先验证首路封批的同时排队等待的兄弟路不会重开新批
	leaderIn = make(chan struct{}, 1)
	releaseLead = make(chan struct{})
	listCalls.Store(0)

	go func() {
		rec := &AllocationReceipt{ReviewRate: 0, RecordClaim: func(string, string) error { return nil }}
		_, e := p.AllocateConcurrentWithReceipt(ctx, "nexus-s60-lead2", "G4", false, nil, rec)
		leadErrCh <- e
	}()
	<-leaderIn

	// 强行模拟首路已完成 snapshot 并调用了 leave()（g.sealed = true），此时兄弟路还在 joinWithReceipt 等 g.released
	cliAllocations.Lock()
	g := cliAllocations.byHome[p.home]
	if g != nil {
		g.sealed = true
	}
	cliAllocations.Unlock()

	peerErrCh := make(chan error, 1)
	go func() {
		_, e := p.AllocateConcurrentWithReceipt(ctx, "nexus-s60-peer", "G4", false, peerDial, recPeer)
		peerErrCh <- e
	}()

	// 给兄弟路时间进入 <-g.released 等待分支
	time.Sleep(50 * time.Millisecond)
	close(releaseLead)

	lead2Err := <-leadErrCh
	peerErr := <-peerErrCh
	if !errors.Is(lead2Err, ErrAllocationPreflight) {
		t.Fatalf("期望第二批首路返回 ErrAllocationPreflight，实际：%v", lead2Err)
	}
	if !errors.Is(peerErr, ErrAllocationPeerPreflightSkipped) {
		t.Fatalf("晚到兄弟路必须直接跳过返回 ErrAllocationPeerPreflightSkipped，绝不能重开新批或报取消：%v", peerErr)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("晚到兄弟路重开了新批导致重复查询预检：assignments 请求次数=%d（期望 1）", got)
	}
	assertPoisonNotCalled(t, marker)
}
