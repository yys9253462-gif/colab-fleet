package colab

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// TestS62_P0_02_CheckPublicOperationNilPriorNoWeakHeuristic 验证 P0-02：
// 无先验端点集合时，CheckPublicOperation 严禁启用 len(uniqueNew)==1 弱启发式将既有同型号老卡误认领为新卡。
func TestS62_P0_02_CheckPublicOperationNilPriorNoWeakHeuristic(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const (
		oldEP   = "gpu-g4-s-s62oldlive01"
		newRtID = "nexus-s62-new-rt-001"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s62-p002":
			_, _ = w.Write([]byte(`{"name":"operations/op-s62-p002","done":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+newRtID:
			// 省略 connectionInfo.endpoint，与瑞典现场真实响应一致；代理 URL/Token 与老卡不同
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + newRtID,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"url":        "https://8080-new-different.prod.colab.dev",
					"token":      "FAKE-NEW-RT-TOKEN-ONLY",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			// 云端清单暂未列出新卡，仅有既有同型号老卡
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + oldEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-old-live.prod.colab.dev","token":"FAKE-OLD-TOKEN-ONLY","tokenExpiresInSeconds":3600}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-S62-TOKEN-TEST-ONLY",
		"refresh_token": "FAKE-S62-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-S62-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject("colab-nexus-s62p002a")

	st, item, err := p.CheckPublicOperation(t.Context(), "operations/op-s62-p002", newRtID)
	if err != nil {
		t.Fatalf("CheckPublicOperation 不应报错：%v", err)
	}
	if st != PublicOperationStatusSucceeded || item == nil {
		t.Fatalf("期望成功返回新运行时：st=%v item=%+v", st, item)
	}
	if item.Endpoint == oldEP {
		t.Fatalf("P0-02 误认领老卡：无先验集合时绝不能把老卡 %q 认领为新卡 %q", oldEP, newRtID)
	}
	if item.Endpoint != newRtID {
		t.Fatalf("精确匹配未命中时应保留回退运行时编号 %q，实际=%q", newRtID, item.Endpoint)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS62_P0_02_AllocateDirectLockedPassesKnownPrior 验证直连路径透传先验集合，不误认领老卡且不写脏 sessions.json。
func TestS62_P0_02_AllocateDirectLockedPassesKnownPrior(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const oldEP = "gpu-g4-s-s62directold"
	var (
		mu        sync.Mutex
		createdID string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + oldEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-direct-old.prod.colab.dev","token":"FAKE-OLD-DIRECT-TOK","tokenExpiresInSeconds":3600}}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":200,"consumptionRateHourly":12.35,"assignmentsCount":1}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			mu.Lock()
			createdID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"name":"operations/op-s62-direct","done":true}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			mu.Lock()
			id := createdID
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + id,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"url":        "https://8080-direct-new.prod.colab.dev",
					"token":      "FAKE-NEW-DIRECT-TOK",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-S62-DIRECT-TOK",
		"refresh_token": "FAKE-S62-DIRECT-RT",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-S62-DIRECT-CID",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("direct@example.invalid")
	p.SetQuotaProject("colab-nexus-s62dir01")
	if err := p.persistNativeSessionState(cliSessionStateFileEntry{
		Name: "nexus-old-sess", Endpoint: oldEP, Accelerator: "G4", Variant: "GPU", MachineShape: "STANDARD",
		URL: "https://8080-direct-old.prod.colab.dev", Token: "FAKE-OLD-DIRECT-TOK",
		TokenExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	sess, err := p.AllocateViaProxyWithReceipt(t.Context(), "nexus-new-direct", "G4", false, nil, &AllocationReceipt{})
	if err != nil {
		t.Fatalf("直连异步分配不应误认领老卡冲突失败：%v", err)
	}
	if sess == nil || sess.Endpoint == oldEP {
		t.Fatalf("直连分配误认领老卡端点：sess=%+v", sess)
	}
	local, lErr := p.localSessionIndex()
	if lErr != nil {
		t.Fatal(lErr)
	}
	if local["nexus-new-direct"].Endpoint == oldEP {
		t.Fatalf("sessions.json 被写脏：新会话指向老卡端点 %s", oldEP)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS62_P1_02_ConcurrentBatchDynamicClaimedNoDirtySessions 验证并发批组动态读取最新 g.claimed，
// 不把兄弟路新胜出的同型号卡误认领并写脏 sessions.json。
func TestS62_P1_02_ConcurrentBatchDynamicClaimedNoDirtySessions(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const peerEP = "gpu-g4-s-s62peerwin1"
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
			// 此时仅兄弟同步路胜出的卡出现在清单里
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + peerEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"https://8080-peer-sync.prod.colab.dev","token":"FAKE-PEER-TOK","tokenExpiresInSeconds":3600}}]}`))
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
			_, _ = w.Write([]byte(`{"name":"operations/op-s62-dyn","done":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s62-dyn":
			select {
			case <-asyncReady:
			default:
				close(asyncReady)
			}
			<-releasePoll
			_, _ = w.Write([]byte(`{"name":"operations/op-s62-dyn","done":true}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			mu.Lock()
			id := createdID
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + id,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"url":        "https://8080-async-self.prod.colab.dev",
					"token":      "FAKE-ASYNC-SELF-TOK",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s62-dyn"}`))
				return
			}
			<-asyncReady
			_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"` + peerEP + `","variant":1,"runtimeProxyInfo":{"token":"FAKE-PEER-TOK","tokenExpiresInSeconds":3600,"url":"https://8080-peer-sync.prod.colab.dev"}}`))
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
		"token":         "FAKE-S62-DYN-TOK",
		"refresh_token": "FAKE-S62-DYN-RT",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-S62-DYN-CID",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("dyn@example.invalid")
	p.SetQuotaProject("colab-nexus-s62dyn01")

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
		sessA, errA = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s62-async", "G4", false, nil, &AllocationReceipt{})
	}()
	// 确保异步路先拿到同账号唯一异步槽位并进入轮询，再拉起同批同步兄弟路（未封批前加入同批）
	select {
	case <-postReceived:
	case <-time.After(3 * time.Second):
		t.Fatal("等待异步路进入 POST 超时")
	}
	go func() {
		defer wg.Done()
		sessB, errB = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s62-sync", "G4", false, dial, &AllocationReceipt{})
		if errB == nil && sessB != nil {
			peerWon.Store(true)
		}
		close(releasePoll)
	}()
	wg.Wait()

	if errB != nil || sessB == nil || sessB.Endpoint != peerEP {
		t.Fatalf("同步兄弟路应正常胜出：sessB=%+v errB=%v", sessB, errB)
	}
	if errA != nil || sessA == nil {
		t.Fatalf("异步路应保留自身回退运行时编号而不误认领兄弟卡冲突报错：sessA=%+v errA=%v", sessA, errA)
	}
	if sessA.Endpoint == peerEP {
		t.Fatalf("异步路误认领了兄弟路已认领端点 %s", peerEP)
	}
	local, lErr := p.localSessionIndex()
	if lErr != nil {
		t.Fatal(lErr)
	}
	if local["nexus-s62-async"].Endpoint == peerEP {
		t.Fatalf("sessions.json 被写脏：异步会话被写入兄弟路端点 %s", peerEP)
	}
	if local["nexus-s62-sync"].Endpoint != peerEP {
		t.Fatalf("兄弟路会话映射丢失：%+v", local)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS62_P1_03_CheckLocalAliasesChecksUsageAndProtectsStagedNexus 验证 P1-3：
// 1）用量计数与清单不一致（瞬时漏项）时绝不可剪除超 10 分钟活卡；
// 2）暂落盘 nexus- 运行时编号满 10 分钟且云端仍有未归属在跑卡时绝不可误删。
func TestS62_P1_03_CheckLocalAliasesChecksUsageAndProtectsStagedNexus(t *testing.T) {
	t.Run("云端清单瞬时漏项但用量报1张实例时严禁剪除超10分钟活卡", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
				_, _ = w.Write([]byte(`{"email":"p13a@example.invalid","scope":"` + GoogleColabScope + ` https://www.googleapis.com/auth/userinfo.email"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
				// 模拟瞬时漏返
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
				// 用量明确报告仍有 1 台实例计费
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":12.35,"assignmentsCount":1}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		writeTestKeyringFile(t, home, "", map[string]any{
			"token": "FAKE-P13A-TOK", "refresh_token": "FAKE-P13A-RT",
			"token_uri": DefaultGoogleTokenURL, "client_id": "FAKE-P13A-CID",
			"expiry": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}

		const (
			liveName = "nexus-live-old"
			liveEP   = "gpu-g4-s-liveold001"
		)
		histDir := filepath.Join(home, ".config", "colab-cli", "history")
		if err := os.MkdirAll(histDir, 0o700); err != nil {
			t.Fatal(err)
		}
		hLine, _ := json.Marshal(cliHistoryEventRecord{
			Timestamp: time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339Nano),
			EventType: "session_created", Endpoint: liveEP, Variant: "GPU", Accelerator: "G4",
		})
		if err := os.WriteFile(filepath.Join(histDir, liveName+".jsonl"), append(hLine, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		rawDoc, _ := json.Marshal(map[string]cliSessionStateFileEntry{
			liveName: {Name: liveName, Endpoint: liveEP, Accelerator: "G4"},
		})
		if err := os.WriteFile(filepath.Join(home, "sessions.json"), rawDoc, 0o600); err != nil {
			t.Fatal(err)
		}
		sidecar := filepath.Join(home, ".nexus-public-runtimes.json")
		if err := os.WriteFile(sidecar, []byte(`{"`+liveEP+`":"nexus-rt-live01"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		_, _, _, _ = p.TryReviewInventorySnapshot(t.Context(), "p13a@example.invalid")
		afterLocal, err := p.localSessionIndex()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := afterLocal[liveName]; !ok {
			t.Fatalf("清单瞬时漏项但用量报 1 张实例时误删了在跑活卡 sessions.json 条目！")
		}
		if _, err := os.Stat(sidecar); err != nil {
			t.Fatalf("清单瞬时漏项时误删了旁路映射文件：%v", err)
		}
	})

	t.Run("暂落盘nexus-满10分钟且云端存在未归属实卡时严禁误删", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		const (
			stagedName = "nexus-staged-name"
			stagedEP   = "nexus-561c1a16-live-0000-0000-000000000099"
			realEP     = "gpu-g4-s-realrunning99"
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
				_, _ = w.Write([]byte(`{"email":"p13b@example.invalid","scope":"` + GoogleColabScope + ` https://www.googleapis.com/auth/userinfo.email"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + realEP + `","accelerator":"G4"}]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":12.35,"assignmentsCount":1}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+stagedEP:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":        "runtimes/" + stagedEP,
					"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
					"connectionInfo": map[string]any{
						"url": "https://8080-staged.prod.colab.dev", "token": "FAKE-TOK",
						"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		writeTestKeyringFile(t, home, "", map[string]any{
			"token": "FAKE-P13B-TOK", "refresh_token": "FAKE-P13B-RT",
			"token_uri": DefaultGoogleTokenURL, "client_id": "FAKE-P13B-CID",
			"expiry": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetQuotaProject("colab-nexus-s62p13b1")

		histDir := filepath.Join(home, ".config", "colab-cli", "history")
		if err := os.MkdirAll(histDir, 0o700); err != nil {
			t.Fatal(err)
		}
		hLine, _ := json.Marshal(cliHistoryEventRecord{
			Timestamp: time.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339Nano),
			EventType: "session_created", Endpoint: stagedEP, Variant: "GPU", Accelerator: "G4",
		})
		if err := os.WriteFile(filepath.Join(histDir, stagedName+".jsonl"), append(hLine, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		rawDoc, _ := json.Marshal(map[string]cliSessionStateFileEntry{
			stagedName: {Name: stagedName, Endpoint: stagedEP, Accelerator: "G4"},
		})
		if err := os.WriteFile(filepath.Join(home, "sessions.json"), rawDoc, 0o600); err != nil {
			t.Fatal(err)
		}
		sidecar := filepath.Join(home, ".nexus-public-runtimes.json")
		if err := os.WriteFile(sidecar, []byte(`{"`+stagedEP+`":"`+stagedEP+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		_, _, _, aliasErr := p.TryReviewInventorySnapshot(t.Context(), "p13b@example.invalid")
		if !errors.Is(aliasErr, ErrAllocationPreflight) {
			t.Fatalf("暂落盘 nexus- 仍在线时应保守返回 ErrAllocationPreflight，实际：%v", aliasErr)
		}
		afterLocal, err := p.localSessionIndex()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := afterLocal[stagedName]; !ok {
			t.Fatalf("误删了仍在运行的暂落盘 nexus- 会话！")
		}
		if _, err := os.Stat(sidecar); err != nil {
			t.Fatalf("误删了暂落盘 nexus- 旁路文件：%v", err)
		}
	})
}

// TestS62_P1_05_IsPublicQuotaProjectFallbackErrStrictWhitelist 验证配额项目失效判定严格收窄为项目级白名单。
func TestS62_P1_05_IsPublicQuotaProjectFallbackErrStrictWhitelist(t *testing.T) {
	nonProjectCases := []struct {
		name      string
		apiErr    *APIError
		wantRLAPI bool
	}{
		{
			name:      "USER_RATE_LIMIT_EXCEEDED_403",
			apiErr:    &APIError{StatusCode: 403, Message: "user rate limit exceeded", publicErrorReasons: []string{"USER_RATE_LIMIT_EXCEEDED"}},
			wantRLAPI: true,
		},
		{
			name:      "DAILY_LIMIT_EXCEEDED_403",
			apiErr:    &APIError{StatusCode: 403, Message: "daily limit exceeded", publicErrorReasons: []string{"DAILY_LIMIT_EXCEEDED"}},
			wantRLAPI: false,
		},
		{
			name:      "QUOTA_EXCEEDED_403",
			apiErr:    &APIError{StatusCode: 403, Message: "quota exceeded", publicErrorReasons: []string{"QUOTA_EXCEEDED"}},
			wantRLAPI: false,
		},
		{
			name:      "ACCESS_TOKEN_SCOPE_INSUFFICIENT_403",
			apiErr:    &APIError{StatusCode: 403, Message: "insufficient authentication scopes", publicErrorReasons: []string{"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}},
			wantRLAPI: false,
		},
		{
			name:      "LOCATION_POLICY_VIOLATED_403",
			apiErr:    &APIError{StatusCode: 403, Message: "location policy violated", publicErrorReasons: []string{"LOCATION_POLICY_VIOLATED"}},
			wantRLAPI: false,
		},
		{
			name:      "未知403不兜底清空项目",
			apiErr:    &APIError{StatusCode: 403, Message: "some account level restriction"},
			wantRLAPI: false,
		},
		{
			name:      "未知404不兜底清空项目",
			apiErr:    &APIError{StatusCode: 404, Message: "runtime resource missing"},
			wantRLAPI: false,
		},
	}
	for _, tc := range nonProjectCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPublicQuotaProjectFallbackErr(tc.apiErr); got {
				t.Fatalf("非配额项目级错误 %s 不应触发项目失效降级", tc.name)
			}
			if got := isPublicAsyncRateLimitAPIError(tc.apiErr); got != tc.wantRLAPI {
				t.Fatalf("isPublicAsyncRateLimitAPIError(%s)=%v, want %v", tc.name, got, tc.wantRLAPI)
			}
		})
	}

	projectCases := []*APIError{
		{StatusCode: 403, publicErrorReasons: []string{"SERVICE_DISABLED"}},
		{StatusCode: 403, publicErrorReasons: []string{"CONSUMER_INVALID"}},
		{StatusCode: 403, publicErrorReasons: []string{"BILLING_DISABLED"}},
		{StatusCode: 403, publicErrorReasons: []string{"USER_PROJECT_DENIED"}},
		{StatusCode: 404, publicErrorReasons: []string{"PROJECT_DELETED"}},
		{StatusCode: 403, Message: "Please enable billing on project colab-nexus-123456"},
		{StatusCode: 404, Message: "Project does not exist or has been deleted"},
	}
	for i, apiErr := range projectCases {
		if !isPublicQuotaProjectFallbackErr(apiErr) {
			t.Fatalf("真实项目级错误 #%d (%+v) 应触发配额项目失效降级", i, apiErr)
		}
	}
}

// TestS62_P1_RedactBeforeTruncateUTF8AndJSONAIza 验证全包先脱敏再按 UTF-8 字符安全截断，且补齐 JSON 与 AIza 脱敏。
func TestS62_P1_RedactBeforeTruncateUTF8AndJSONAIza(t *testing.T) {
	jwtFake := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJhdWRpdC1mYWtlLXVzZXIifQ.FAKESIG_BOUNDARY_0001"
	proxyFake := "http://audituser:FAKEPASS12345@proxy.example.invalid:8080"

	// 1. classifyTunnelHTTPError 跨 240B 边界 JWT 与代理账密不泄密
	padJWT := strings.Repeat("x", 200) + " " + jwtFake
	apiErrJWT := classifyTunnelHTTPError(http.MethodPost, "/tun/m/assign", 500, padJWT)
	if strings.Contains(apiErrJWT.Message, "eyJhbGciOiJSUzI1NiJ9") || strings.Contains(apiErrJWT.Message, "hdWRpd") {
		t.Fatalf("classifyTunnelHTTPError 跨界 JWT 泄露：%q", apiErrJWT.Message)
	}

	padProxy := strings.Repeat("p", 215) + " " + proxyFake
	apiErrProxy := classifyTunnelHTTPError(http.MethodPost, "/tun/m/assign", 500, padProxy)
	if strings.Contains(apiErrProxy.Message, "FAKEPASS12345") || strings.Contains(apiErrProxy.Message, "audituser") {
		t.Fatalf("classifyTunnelHTTPError 跨界代理账密泄露：%q", apiErrProxy.Message)
	}

	// 2. buildAsyncUnconfirmedError 与 formatQuotaUnavailableMessage 跨 180B / 160B 边界不泄密
	uErr := buildAsyncUnconfirmedError("nexus-r1", errors.New(strings.Repeat("a", 145)+" "+jwtFake), errors.New(strings.Repeat("b", 150)+" "+proxyFake))
	if strings.Contains(uErr.Error(), "eyJhbGciOiJSUzI1NiJ9") || strings.Contains(uErr.Error(), "FAKEPASS12345") {
		t.Fatalf("buildAsyncUnconfirmedError 跨界泄露：%q", uErr.Error())
	}
	qMsg := formatQuotaUnavailableMessage("失败", errors.New(strings.Repeat("c", 135)+" "+proxyFake))
	if strings.Contains(qMsg, "FAKEPASS12345") || strings.Contains(qMsg, "audituser") {
		t.Fatalf("formatQuotaUnavailableMessage 跨界泄露：%q", qMsg)
	}

	// 3. UTF-8 中文截断合法性
	zh := "a" + strings.Repeat("测试中文错误提示", 40)
	apiErrZH := classifyTunnelHTTPError(http.MethodGet, "/tun/m/ccu-info", 500, zh)
	if !utf8.ValidString(apiErrZH.Message) {
		t.Fatalf("classifyTunnelHTTPError 截断中文产生非法 UTF-8：%x", apiErrZH.Message)
	}
	if !utf8.ValidString(truncateText(zh, 200)) {
		t.Fatalf("truncateText 截断中文产生非法 UTF-8")
	}

	// 4. JSON 键值与 AIza 密钥脱敏
	rawSecrets := `{"access_token":"FAKE_ACC_001","refresh_token":"FAKE_REF_002","id_token":"FAKE_IDT_003","client_secret":"FAKE_SEC_004","api_key":"FAKE_APIKEY_005"} key=AIzaSyFAKE0000TEST0000KEY0000123456`
	redacted := RedactSecrets(rawSecrets)
	for _, secret := range []string{"FAKE_ACC_001", "FAKE_REF_002", "FAKE_IDT_003", "FAKE_SEC_004", "FAKE_APIKEY_005", "AIzaSyFAKE0000TEST0000KEY0000123456"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("RedactSecrets 漏脱敏 %q：%q", secret, redacted)
		}
	}
}

// TestS62_P1_CLIProxyBridgeCloseBoundedTimeout 验证本地代理桥 Close() 遇卡死拨号器不会永久死等 <-waitDone。
func TestS62_P1_CLIProxyBridgeCloseBoundedTimeout(t *testing.T) {
	prevCloseTimeout := cliProxyBridgeCloseTimeout
	cliProxyBridgeCloseTimeout = 150 * time.Millisecond
	t.Cleanup(func() { cliProxyBridgeCloseTimeout = prevCloseTimeout })

	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	defer close(releaseDial)

	bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
		close(dialStarted)
		<-releaseDial
		return nil, errors.New("stuck dial released")
	}, cliProxyBridgeOptions{allowTestTarget: true})
	if err != nil {
		t.Fatal(err)
	}

	// 发起已鉴权 CONNECT 触发拨号进入挂起态
	addr := strings.TrimPrefix(bridge.ProxyURL(), "http://")
	at := strings.LastIndex(addr, "@")
	hostPort := addr[at+1:]
	conn, err := net.DialTimeout("tcp", hostPort, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = fmt.Fprintf(conn, "CONNECT 127.0.0.1:443 HTTP/1.1\r\nHost: 127.0.0.1:443\r\nProxy-Authorization: %s\r\n\r\n", bridge.expectedAuth)
	<-dialStarted

	closed := make(chan struct{})
	go func() {
		_ = bridge.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("cliProxyBridge.Close() 在拨号挂起时无限阻塞死等 <-waitDone")
	}
}

// TestS62_P1_BridgeDuplexHalfOpenNoLeak 验证 bridgeDuplex 半关闭及隧道关闭时不会永久泄漏 2 协程。
func TestS62_P1_BridgeDuplexHalfOpenNoLeak(t *testing.T) {
	prevGrace := tunnelBridgeHalfCloseGrace
	tunnelBridgeHalfCloseGrace = 100 * time.Millisecond
	t.Cleanup(func() { tunnelBridgeHalfCloseGrace = prevGrace })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srvConnCh := make(chan net.Conn, 1)
	go func() {
		c, aErr := ln.Accept()
		if aErr == nil {
			srvConnCh <- c
		}
	}()
	clientSide, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer clientSide.Close()
	peerA := <-srvConnCh
	defer peerA.Close()

	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()
	srvConnCh2 := make(chan net.Conn, 1)
	go func() {
		c, aErr := ln2.Accept()
		if aErr == nil {
			srvConnCh2 <- c
		}
	}()
	peerB, err := net.Dial("tcp", ln2.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer peerB.Close()
	remoteSide := <-srvConnCh2
	defer remoteSide.Close()

	done := make(chan struct{})
	go func() {
		bridgeDuplex(peerA, peerB)
		close(done)
	}()

	// 客户端发送数据后半关闭写端，远端读到 EOF 但故意保持写端打开
	_, _ = clientSide.Write([]byte("ping"))
	if cw, ok := clientSide.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	buf := make([]byte, 16)
	_, _ = io.ReadFull(remoteSide, buf[:4])

	// 缩短测试用半关闭收尾宽限（修复后生效）；同时检验不会永久卡死
	select {
	case <-done:
	case <-time.After(800 * time.Millisecond):
		t.Fatal("bridgeDuplex 在单端半关闭后永久阻塞（未设读收尾截止时间）")
	}
}

// TestS62_P1_CLILoginSessionCloseNoEarlyUnlock 验证子进程未真正退出时 Close() 绝不提前释放操作锁。
func TestS62_P1_CLILoginSessionCloseNoEarlyUnlock(t *testing.T) {
	prevGrace := cliLoginCloseGraceTimeout
	prevKill := cliLoginCloseKillTimeout
	cliLoginCloseGraceTimeout = 40 * time.Millisecond
	cliLoginCloseKillTimeout = 40 * time.Millisecond
	t.Cleanup(func() {
		cliLoginCloseGraceTimeout = prevGrace
		cliLoginCloseKillTimeout = prevKill
	})

	waitDone := make(chan struct{})
	var unlocked atomic.Bool
	s := &CLILoginSession{
		waitDone: waitDone,
		unlock: func() {
			unlocked.Store(true)
		},
		cancel: func() {},
	}
	_ = s.Close()
	if unlocked.Load() {
		t.Fatal("子进程 waitDone 尚未关闭时，CLILoginSession.Close() 提前释放了操作锁！")
	}
	close(waitDone)
	deadline := time.Now().Add(time.Second)
	for !unlocked.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !unlocked.Load() {
		t.Fatal("子进程 waitDone 关闭后，后台收尾未释放操作锁")
	}
}

// TestS62_P1_ClassifyTunnelHTTPErrorBillingNarrow 验证 classifyTunnelHTTPError 不因正文泛含 "billing" 误判账单冻结。
func TestS62_P1_ClassifyTunnelHTTPErrorBillingNarrow(t *testing.T) {
	falsePositives := []struct {
		code int
		body string
	}{
		{400, `{"error":{"message":"invalid billing project parameter"}}`},
		{403, `{"error":{"message":"Permission denied. See billing documentation for details"}}`},
		{404, `{"error":{"message":"Resource not found; this is not a billing error"}}`},
		{429, `{"error":{"message":"Rate limit exceeded, check billing docs for quota"}}`},
		{503, `{"error":{"message":"No GPU capacity available; billing does not start until allocated"}}`},
	}
	for _, tc := range falsePositives {
		apiErr := classifyTunnelHTTPError(http.MethodPost, "/tun/m/assign", tc.code, tc.body)
		if errors.Is(apiErr, ErrBillingRestricted) {
			t.Fatalf("HTTP %d 正文 %q 被误判为 ErrBillingRestricted", tc.code, tc.body)
		}
	}

	truePositives := []struct {
		code int
		body string
	}{
		{403, `<html><body>Your account suspended due to billing issue.</body></html>`},
		{403, `{"error":{"code":403,"message":"Account suspended due to billing issue"}}`},
		{402, `{"error":{"code":402,"message":"Payment required: billing account is delinquent"}}`},
		{403, `{"error":{"code":403,"message":"Abuse detected on this account"}}`},
	}
	for _, tc := range truePositives {
		apiErr := classifyTunnelHTTPError(http.MethodPost, "/tun/m/assign", tc.code, tc.body)
		if !errors.Is(apiErr, ErrBillingRestricted) {
			t.Fatalf("真实账单/风控错误 HTTP %d %q 应映射为 ErrBillingRestricted，实际：%v", tc.code, tc.body, apiErr)
		}
	}
}

// TestS62_P1_ProxyDialerPreservesContextCancelSentinel 验证 proxy_dialer 在 CONNECT/SOCKS5/DNS 握手取消时保留 context.Canceled 哨兵。
func TestS62_P1_ProxyDialerPreservesContextCancelSentinel(t *testing.T) {
	t.Run("CONNECT读写阶段取消保留context.Canceled", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan struct{})
		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer c.Close()
			close(accepted)
			// 读完请求后故意不回包，等客户端取消
			br := bufio.NewReader(c)
			_, _ = http.ReadRequest(br)
			time.Sleep(2 * time.Second)
		}()

		parsed, _, _, err := parseAndValidateOutboundProxyURL("http://" + ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		dialFn, err := newPinnedUpstreamProxyDialer(parsed)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-accepted
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		_, dErr := dialFn(ctx, "tcp", "colab.research.google.com:443")
		if !errors.Is(dErr, context.Canceled) {
			t.Fatalf("CONNECT 握手期间取消必须保留 context.Canceled 哨兵，实际：%v", dErr)
		}
	})

	t.Run("SOCKS5握手阶段取消保留context.Canceled", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan struct{})
		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer c.Close()
			close(accepted)
			var buf [16]byte
			_, _ = c.Read(buf[:])
			time.Sleep(2 * time.Second)
		}()

		parsed, _, _, err := parseAndValidateOutboundProxyURL("socks5://" + ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		dialFn, err := newPinnedUpstreamProxyDialer(parsed)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-accepted
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		_, dErr := dialFn(ctx, "tcp", "colab.research.google.com:443")
		if !errors.Is(dErr, context.Canceled) {
			t.Fatalf("SOCKS5 握手期间取消必须保留 context.Canceled 哨兵，实际：%v", dErr)
		}
	})
}

// TestS62_P2_MiscContractChecks 集中验证关键 P2 缺陷在基线均真实存在。
func TestS62_P2_MiscContractChecks(t *testing.T) {
	t.Run("persistNativeSessionState遇损坏JSON严禁清空覆写", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		p := &CLIProfile{home: home}
		corrupt := []byte(`{"existing-live":{"endpoint":"gpu-g4-s-keep"`)
		if err := os.WriteFile(filepath.Join(home, "sessions.json"), corrupt, 0o600); err != nil {
			t.Fatal(err)
		}
		err := p.persistNativeSessionState(cliSessionStateFileEntry{Name: "nexus-new", Endpoint: "gpu-g4-s-new"})
		if err == nil {
			t.Fatal("损坏的 sessions.json 不应被静默清空覆写，必须报错")
		}
		raw, _ := os.ReadFile(filepath.Join(home, "sessions.json"))
		if !strings.Contains(string(raw), "existing-live") {
			t.Fatalf("损坏文件原内容被覆写丢失：%q", string(raw))
		}
	})

	t.Run("isNativeHTTP401排除非结构化网关401", func(t *testing.T) {
		if isNativeHTTP401(&APIError{StatusCode: 401, unstructuredBody: true}) {
			t.Fatal("非结构化 HTML 401 不应被 isNativeHTTP401 误判为可刷令牌重试")
		}
		if !isNativeHTTP401(&APIError{StatusCode: 401, unstructuredBody: false}) {
			t.Fatal("结构化 401 应返回 true")
		}
	})

	t.Run("isPublicAsyncRateLimitOpError不误伤非速率配额", func(t *testing.T) {
		gpuQuota := &RuntimeOperationError{Code: 8, Message: "Quota exceeded for quota metric 'GPU_A100_GPUS' in region us-central1"}
		if isPublicAsyncRateLimitOpError(gpuQuota) {
			t.Fatal("区域 GPU 配额耗尽不应被误判为每分钟速率限流")
		}
		rateErr := &RuntimeOperationError{Code: 8, Message: "Quota exceeded for quota metric 'Create runtime requests' per minute"}
		if !isPublicAsyncRateLimitOpError(rateErr) {
			t.Fatal("每分钟创建请求限流应返回 true")
		}
	})

	t.Run("RuntimeOperationError限流不误判ErrNoCapacity", func(t *testing.T) {
		rlOp := &RuntimeOperationError{Code: 8, Message: "Rate limit exceeded", Reasons: []string{"RATE_LIMIT_EXCEEDED"}}
		if errors.Is(rlOp, ErrNoCapacity) {
			t.Fatal("携带 RATE_LIMIT_EXCEEDED 的 RPC 8 操作错误绝不能被判为 ErrNoCapacity")
		}
	})

	t.Run("Unassign拒绝点号段且parseCCUInfo拒绝负余额与负燃速", func(t *testing.T) {
		c, err := NewClient(ClientOptions{BaseURL: "http://127.0.0.1:1"})
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{".", "..", "a/b", `a\b`} {
			if err := c.Unassign(t.Context(), "FAKE-TOK", bad); err == nil {
				t.Fatalf("Unassign 未拦截非法端点 %q", bad)
			}
		}
		if _, err := parseCCUInfo([]byte(`{"currentBalance":-1,"consumptionRateHourly":0,"assignmentsCount":0}`)); err == nil {
			t.Fatal("parseCCUInfo 接受了负余额")
		}
		if _, err := parseCCUInfo([]byte(`{"currentBalance":1,"consumptionRateHourly":-0.5,"assignmentsCount":0}`)); err == nil {
			t.Fatal("parseCCUInfo 接受了负燃速")
		}
	})

	t.Run("ToAccelerator将CPU映射为NONE而非T4", func(t *testing.T) {
		for _, in := range []string{"CPU", "cpu", "VARIANT_CPU"} {
			if got := ToAccelerator(in); got != "NONE" {
				t.Fatalf("ToAccelerator(%q)=%q, want NONE", in, got)
			}
		}
	})

	t.Run("TelemetryProbeCommand使用POSIX防折行且解析折行df", func(t *testing.T) {
		if !strings.Contains(TelemetryProbeCommand, "df -P -BG") {
			t.Fatalf("TelemetryProbeCommand 缺少 -P 防折行选项：%s", TelemetryProbeCommand)
		}
		wrapped := "16384, 1024, 10, 45, Tesla T4\n__NEXUS_DISK__\nFilesystem 1G-blocks Used Available Use% Mounted on\n/dev/mapper/very-long-volume-name\n  200G  40G  160G  20% /\n"
		tel := ParseTelemetryProbeOutput(wrapped)
		if tel == nil || tel.DiskTotalGB != 200 || tel.DiskUsedGB != 40 {
			t.Fatalf("折行 df 输出解析错位：%+v", tel)
		}
	})

	t.Run("SSH密码保留首尾空格", func(t *testing.T) {
		if _, err := buildDirectSSHAuthMethod("password", "  "); err == nil {
			t.Fatal("纯空白密码应被拒")
		}
		// 通过反射/接口方法或构造 TunnelManager 目标键不裁空格验证：使用同包 buildDirectSSHAuthMethod
		m, err := buildDirectSSHAuthMethod("password", " secret ")
		if err != nil {
			t.Fatal(err)
		}
		// 验证 golang.org/x/crypto/ssh 的 Password AuthMethod 在真实逻辑下未裁空格（通过与不带空格的 SSHDirectOptions 比较或后续直连测试验证）
		if m == nil {
			t.Fatal("authMethod 不应为空")
		}
	})

	t.Run("保留IPv6与6to4网段拦截", func(t *testing.T) {
		for _, raw := range []string{"::ffff:0:1.2.3.4", "192.88.99.1", "fec0::1"} {
			addr := netip.MustParseAddr(raw)
			if err := validateOutboundProxyAddrAllowed(addr); err == nil {
				t.Fatalf("proxy_dialer 未拦截保留地址 %s", raw)
			}
			if err := validateSSHAddrAllowed(addr, false); err == nil {
				t.Fatalf("ssh_direct 未拦截保留地址 %s", raw)
			}
		}
	})

	t.Run("SOCKS5超长凭据拒绝而不静默降级无认证", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		_ = a.SetDeadline(time.Now().Add(200 * time.Millisecond))
		var wrote atomic.Int32
		go func() {
			var buf [16]byte
			n, _ := b.Read(buf[:])
			if n > 0 {
				wrote.Add(int32(n))
			}
		}()
		err := performSOCKS5Handshake(a, "colab.research.google.com:443", true, strings.Repeat("u", 256), "pass")
		if err == nil {
			t.Fatal("超过 255 字节的 SOCKS5 用户名必须直接返回错误，不得静默降级无认证")
		}
		if wrote.Load() > 0 {
			t.Fatalf("超长 SOCKS5 凭据不应向对端发送任何握手字节，实际发送 %d 字节", wrote.Load())
		}
	})

	t.Run("limitedOutputBuffer按UTF8字符边界安全截断", func(t *testing.T) {
		buf := newLimitedOutputBuffer(5)
		_, _ = buf.Write([]byte("你好世界")) // 每汉字 3 字节，5 字节必落入第 2 个汉字中间
		if !utf8.ValidString(buf.String()) {
			t.Fatalf("limitedOutputBuffer 截断中文产生非法 UTF-8：%x", buf.String())
		}
	})

	t.Run("cliDiagnostic保留尾部4KB不丢失末尾401", func(t *testing.T) {
		var d cliDiagnostic
		_, _ = d.Write([]byte(strings.Repeat("warning noise line\n", 300)))
		_, _ = d.Write([]byte("[colab] Authentication failed (HTTP 401)\n"))
		if err := d.handshakeError(); !errors.Is(err, ErrTunnelAuth) {
			t.Fatalf("超过 4KB 前置日志后末尾 HTTP 401 被截断丢失：%v", err)
		}
	})
}

// TestS62_P0_02_CheckPublicOperationWithKnown 验证新导出接口 CheckPublicOperationWithKnown：
// 1）传入 priorEndpoints 时，排除老卡且可准确认领唯一同型号新卡；
// 2）priorEndpoints == nil 且传入 claimedEndpoints 时，严禁启用弱启发式且排除已认领老卡。
func TestS62_P0_02_CheckPublicOperationWithKnown(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const (
		oldEP   = "gpu-g4-s-s62knownold1"
		newEP   = "gpu-g4-s-s62knownnew2"
		newRtID = "nexus-s62-known-rt-001"
	)
	var listMode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s62-known":
			_, _ = w.Write([]byte(`{"name":"operations/op-s62-known","done":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+newRtID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + newRtID,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"url":        "https://8080-different-url.prod.colab.dev",
					"token":      "FAKE-DIFF-TOKEN",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			if listMode.Load() == 1 {
				// 仅有既有老卡 + 唯一一张新卡
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + oldEP + `","accelerator":"G4"},{"endpoint":"` + newEP + `","accelerator":"G4"}]}`))
				return
			}
			// 仅有未在先验中的单卡
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + newEP + `","accelerator":"G4"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	prevWaits := cliAsyncEndpointResolveWaits
	cliAsyncEndpointResolveWaits = []time.Duration{0}
	t.Cleanup(func() { cliAsyncEndpointResolveWaits = prevWaits })
	writeTestKeyringFile(t, home, "", map[string]any{
		"token": "FAKE-TOK", "refresh_token": "FAKE-RT", "token_uri": DefaultGoogleTokenURL,
		"client_id": "FAKE-CID", "expiry": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject("colab-nexus-s62knw01")

	// 场景 1：显式传入先验集合，排除老卡并唯一认领新卡
	listMode.Store(1)
	st, item, err := p.CheckPublicOperationWithKnown(t.Context(), "operations/op-s62-known", newRtID, map[string]bool{oldEP: true}, nil)
	if err != nil || st != PublicOperationStatusSucceeded || item == nil {
		t.Fatalf("期望成功认领唯一新卡：st=%v item=%+v err=%v", st, item, err)
	}
	if item.Endpoint != newEP {
		t.Fatalf("期望唯一新增认领 %q，实际=%q", newEP, item.Endpoint)
	}

	// 场景 2：priorEndpoints == nil 时严禁启用弱启发式，保留回退运行时编号
	listMode.Store(2)
	st, item, err = p.CheckPublicOperationWithKnown(t.Context(), "operations/op-s62-known", newRtID, nil, map[string]string{oldEP: "old-sess"})
	if err != nil || st != PublicOperationStatusSucceeded || item == nil {
		t.Fatalf("期望成功返回回退运行时编号：st=%v item=%+v err=%v", st, item, err)
	}
	if item.Endpoint != newRtID {
		t.Fatalf("priorEndpoints==nil 时严禁触发 uniqueNew 启发式，期望保留 %q，实际=%q", newRtID, item.Endpoint)
	}
}

// TestS62_P1_04_WithPublicRuntimeSidecarLockConcurrentSafety 验证导出旁路文件锁在并发读改写与剪枝下严格互斥不丢键。
func TestS62_P1_04_WithPublicRuntimeSidecarLockConcurrentSafety(t *testing.T) {
	home := makePrivateCLIHome(t)
	sidecar := filepath.Join(home, ".nexus-public-runtimes.json")
	if err := os.WriteFile(sidecar, []byte(`{"ep-stale-0":"rt-stale-0"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	const workers = 12
	var (
		inCritical atomic.Int32
		overlap    atomic.Int32
		wg         sync.WaitGroup
	)
	wg.Add(workers + 1)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("ep-live-%02d", idx)
			val := fmt.Sprintf("rt-live-%02d", idx)
			err := WithPublicRuntimeSidecarLock(home, func() error {
				if inCritical.Add(1) > 1 {
					overlap.Add(1)
				}
				defer inCritical.Add(-1)

				doc := make(map[string]string)
				if raw, rErr := os.ReadFile(sidecar); rErr == nil && len(raw) > 0 {
					if uErr := json.Unmarshal(raw, &doc); uErr != nil {
						return uErr
					}
				}
				doc[key] = val
				out, mErr := json.Marshal(doc)
				if mErr != nil {
					return mErr
				}
				return atomicWritePrivateFile(sidecar, out)
			})
			if err != nil {
				t.Errorf("并发持锁写旁路文件失败：%v", err)
			}
		}(i)
	}
	go func() {
		defer wg.Done()
		pruneExpiredPublicRuntimeSidecar(home, map[string]bool{"ep-stale-0": true})
	}()
	wg.Wait()

	if overlap.Load() != 0 {
		t.Fatalf("WithPublicRuntimeSidecarLock 发生临界区重叠（%d 次）", overlap.Load())
	}
	raw, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("并发写入后旁路 JSON 损坏：%v raw=%q", err, string(raw))
	}
	if _, exists := got["ep-stale-0"]; exists {
		t.Fatalf("死键未被剪除：%v", got)
	}
	for i := range workers {
		key := fmt.Sprintf("ep-live-%02d", i)
		if got[key] != fmt.Sprintf("rt-live-%02d", i) {
			t.Fatalf("并发写入丢失活跃键 %s：got=%v", key, got)
		}
	}
}

// TestS62_P1_AsyncQuotaRemainingAndPollRateLimitAnchor 验证 AsyncQuotaRemaining 精确返回 62s 冷却，
// 且长轮询耗时后遇 RPC 8 速率限流按 postSentAt 锚定退避而非 now+65s 叠加。
func TestS62_P1_AsyncQuotaRemainingAndPollRateLimitAnchor(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	baseTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var curMu sync.Mutex
	curTime := baseTime
	prevNow := cliAsyncQuotaNow
	cliAsyncQuotaNow = func() time.Time {
		curMu.Lock()
		defer curMu.Unlock()
		return curTime
	}
	t.Cleanup(func() { cliAsyncQuotaNow = prevNow })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			_, _ = w.Write([]byte(`{"name":"operations/op-s62-rl","done":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s62-rl":
			// 模拟长轮询耗时 30 秒后后台操作返回 RPC 8 速率限流
			curMu.Lock()
			curTime = baseTime.Add(30 * time.Second)
			curMu.Unlock()
			_, _ = w.Write([]byte(`{"name":"operations/op-s62-rl","done":true,"error":{"code":8,"message":"Rate limit exceeded","details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assign":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token": "FAKE-RL-TOK", "refresh_token": "FAKE-RL-RT", "token_uri": DefaultGoogleTokenURL,
		"client_id": "FAKE-RL-CID", "expiry": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject("colab-nexus-s62rl001")

	if rem := AsyncQuotaRemaining(home); rem != 0 {
		t.Fatalf("初始冷却剩余应为 0，实际=%v", rem)
	}

	rec := &AllocationReceipt{}
	_, _, allocErr := p.nativeAssignSession(t.Context(), "nexus-s62-rl", "G4", false, nil, rec)
	if !errors.Is(allocErr, ErrNoCapacity) {
		t.Fatalf("期望限流降级同步后返回 503 无库存，实际：%v", allocErr)
	}
	if !rec.AsyncRateLimited {
		t.Fatal("期望回执标记 AsyncRateLimited=true")
	}

	// 当前时间已是 baseTime+30s，若按 postSentAt(baseTime)+65s 锚定，剩余应为 35s；若按 now+65s 错误叠加则会高达 65s！
	rem := AsyncQuotaRemaining(home)
	if rem != 35*time.Second {
		t.Fatalf("轮询 30s 后遇 RPC 8 限流应按 postSentAt 锚定剩余 35s，实际=%v（profile=%v）", rem, p.AsyncQuotaRemaining())
	}
	if p.AsyncQuotaRemaining() != 35*time.Second {
		t.Fatalf("profile.AsyncQuotaRemaining() 应返回 35s，实际=%v", p.AsyncQuotaRemaining())
	}
}

// TestS62_P1_Async401RetryResetsReceipt 验证异步 POST 遇 401 刷新重试前清空旧回执态，避免二次 0 字节拨号失败污染回执。
func TestS62_P1_Async401RetryResetsReceipt(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var postCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			postCalls.Add(1)
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"token expired"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			_, _ = w.Write([]byte(`{"access_token":"FAKE-FRESH-TOK-2","expires_in":3600,"token_type":"Bearer"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token": "FAKE-EXPIRED-TOK", "refresh_token": "FAKE-RT", "token_uri": DefaultGoogleTokenURL,
		"client_id": "FAKE-CID", "expiry": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject("colab-nexus-s62401a1")

	// 第一次拨号放行 POST（收 401）和 /token（刷令牌），第二次 POST 拨号在 0 字节直接断网失败
	var dialCount atomic.Int32
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		n := dialCount.Add(1)
		if n >= 3 {
			return nil, errors.New("simulated zero-byte proxy dial failure")
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	rec := &AllocationReceipt{}
	_, sentPost, err := p.nativeAssignSession(t.Context(), "nexus-s62-401", "G4", false, dial, rec)
	if err == nil || !errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("二次 0 字节拨号失败应返回 ErrCLIProxyFailed，实际：%v", err)
	}
	if sentPost {
		t.Fatal("二次 0 字节拨号失败不应标 sentPost=true")
	}
	if rec.Started || rec.HTTPStatus != 0 || rec.HTTPComplete {
		t.Fatalf("401 重试前未复位回执，残留旧 401 脏态：Started=%v HTTPStatus=%d HTTPComplete=%v", rec.Started, rec.HTTPStatus, rec.HTTPComplete)
	}
}

// TestS62_P1_NativeStopEndpointDefersLocalRemoveAndRejectsHTML404 验证 nativeStopEndpoint：
// 1）不放行非结构化 HTML 404；
// 2）在 verifyStoppedOnRouteLocked 双查通过前不提前删 sessions.json，防停卡未确认先丢本地别名。
func TestS62_P1_NativeStopEndpointDefersLocalRemoveAndRejectsHTML404(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const (
		sessName = "nexus-s62-stop"
		ep       = "gpu-g4-s-s62stop001"
	)
	var unassignMode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/unassign/"+ep:
			if unassignMode.Load() == 1 {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<html><body>404 Gateway Not Found</body></html>`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-stop"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/tun/m/unassign/"+ep:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(")]}'\n{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token": "FAKE-STOP-TOK", "refresh_token": "FAKE-STOP-RT", "token_uri": DefaultGoogleTokenURL,
		"client_id": "FAKE-STOP-CID", "expiry": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.persistNativeSessionState(cliSessionStateFileEntry{
		Name: sessName, Endpoint: ep, Accelerator: "G4", Variant: "GPU", MachineShape: "STANDARD",
	}); err != nil {
		t.Fatal(err)
	}

	// 1) POST 200 后，nativeStopEndpoint 不应提前删本地 sessions.json（留待双查确认）
	unassignMode.Store(0)
	if err := p.nativeStopEndpoint(t.Context(), sessName, ep, nil); err != nil {
		t.Fatalf("nativeStopEndpoint 意外失败：%v", err)
	}
	local, err := p.localSessionIndex()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := local[sessName]; !ok {
		t.Fatal("nativeStopEndpoint 在双查确认离线前提前删除了 sessions.json 别名！")
	}

	// 2) DeletePublicRuntimeWithEndpoint 拒绝非结构化 HTML 404
	srvPub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<html><body>Not Found</body></html>`))
	}))
	defer srvPub.Close()
	overrideGCPQuotaEndpointsForTest(t, srvPub.URL, srvPub.URL, srvPub.URL)
	p.SetQuotaProject("colab-nexus-s62del01")
	if err := p.DeletePublicRuntimeWithEndpoint(t.Context(), "nexus-s62-rt-html404", ep); err == nil {
		t.Fatal("DeletePublicRuntimeWithEndpoint 不应放行非结构化 HTML 404")
	}
}

// TestS62_P1_ProcessTreeReapsGrandchild 验证 Windows Job Object 与 Linux Setpgid 在取消父进程时同步清理孙进程。
func TestS62_P1_ProcessTreeReapsGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		psScript := fmt.Sprintf(`$p = Start-Process -FilePath powershell.exe -ArgumentList '-NoProfile','-Command','Start-Sleep -Seconds 60' -PassThru -WindowStyle Hidden; Set-Content -Path '%s' -Value $p.Id; Start-Sleep -Seconds 60`, strings.ReplaceAll(pidFile, `'`, `''`))
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command", psScript)
	} else {
		shScript := fmt.Sprintf(`sleep 60 & echo $! > '%s'; wait`, strings.ReplaceAll(pidFile, `'`, `''`))
		cmd = exec.CommandContext(ctx, "sh", "-c", shScript)
	}
	bindCLIToParent(cmd)
	cmd.WaitDelay = 500 * time.Millisecond

	cleanup, err := startCLICmd(cmd)
	if err != nil {
		t.Fatalf("startCLICmd 启动失败：%v", err)
	}
	defer cleanup()

	// 等待孙进程落盘 PID
	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, rErr := os.ReadFile(pidFile); rErr == nil {
			if v, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && v > 0 {
				childPID = v
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		_ = cmd.Wait()
		t.Fatal("等待孙进程写入 PID 超时")
	}

	cancel()
	_ = cmd.Wait()
	cleanup()

	// 核验孙进程已被整棵进程树清理
	checkDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(checkDeadline) {
		if !isTestPIDAlive(childPID) {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("取消父进程后孙进程 PID=%d 依然存活（未回收进程树）", childPID)
}

func isTestPIDAlive(pid int) bool {
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH").CombinedOutput()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), strconv.Itoa(pid))
	}
	_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	return err == nil
}

// TestS62_P2_SSHPasswordSpacesUserHyphenProxyConnectLimitAndGCPPagination 验证多项 P2 修复闭环。
func TestS62_P2_SSHPasswordSpacesUserHyphenProxyConnectLimitAndGCPPagination(t *testing.T) {
	t.Run("ValidateSSHUserStatic拦截连字符开头防参数注入", func(t *testing.T) {
		if err := ValidateSSHUserStatic("-oProxyCommand=id"); err == nil {
			t.Fatal("以 - 开头的 SSH 用户名必须被拦截")
		}
	})

	t.Run("自有SSH真实握手保留密码首尾空格", func(t *testing.T) {
		const rawPass = "  pass-with-spaces  "
		_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		hostSigner, err := ssh.NewSignerFromKey(hostPriv)
		if err != nil {
			t.Fatal(err)
		}
		var gotPass string
		srvCfg := &ssh.ServerConfig{
			PasswordCallback: func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
				gotPass = string(password)
				if gotPass != rawPass {
					return nil, errors.New("password mismatch")
				}
				return &ssh.Permissions{}, nil
			},
		}
		srvCfg.AddHostKey(hostSigner)

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer c.Close()
			sConn, _, _, sErr := ssh.NewServerConn(c, srvCfg)
			if sErr == nil {
				_ = sConn.Close()
			}
		}()

		tm := NewTunnelManager()
		defer tm.CloseAll()
		tm.SetAllowLoopbackSSHForTest(true)
		port := ln.Addr().(*net.TCPAddr).Port
		err = tm.ProbeSSHReachable(t.Context(), SSHDirectOptions{
			NodeID:     "ssh-space-pass",
			Host:       "127.0.0.1",
			Port:       port,
			User:       "root",
			AuthType:   "password",
			Credential: rawPass,
		})
		if err != nil {
			t.Fatalf("含首尾空格密码应原样透传通过握手，实际失败：%v（got=%q）", err, gotPass)
		}
	})

	t.Run("代理CONNECT超长响应头命中64KiB上限拒绝", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			_, _ = http.ReadRequest(br)
			_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\nX-Pad: "+strings.Repeat("A", 80*1024)+"\r\n\r\n")
		}()

		parsed, _, _, err := parseAndValidateOutboundProxyURL("http://" + ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		dialFn, err := newPinnedUpstreamProxyDialer(parsed)
		if err != nil {
			t.Fatal(err)
		}
		_, dErr := dialFn(t.Context(), "tcp", "colab.research.google.com:443")
		if dErr == nil {
			t.Fatal("超过 64KiB 的代理 CONNECT 响应头必须被拒")
		}
	})

	t.Run("GCP项目列表分页翻页找到colab-nexus项目且gRPC5映射404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("pageToken") == "" {
				_, _ = w.Write([]byte(`{"projects":[{"projectId":"other-proj-01","lifecycleState":"ACTIVE"}],"nextPageToken":"page-2"}`))
				return
			}
			_, _ = w.Write([]byte(`{"projects":[{"projectId":"colab-nexus-page201","lifecycleState":"ACTIVE"}]}`))
		}))
		defer srv.Close()
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		projects, err := listActiveGCPProjects(t.Context(), srv.Client(), "FAKE-TOK")
		if err != nil {
			t.Fatalf("listActiveGCPProjects 分页失败：%v", err)
		}
		if len(projects) < 2 || projects[0] != "colab-nexus-page201" {
			t.Fatalf("翻页后 colab-nexus-* 应排在首位，实际：%v", projects)
		}
		opErr := pollGCPOperation(t.Context(), srv.Client(), srv.URL, "FAKE-TOK", gcpOperationResp{
			Name:  "operations/op-grpc-5",
			Done:  true,
			Error: &gcpRPCErrorPayload{Code: 5, Status: "NOT_FOUND", Message: "project not yet propagated"},
		})
		var gErr *gcpHTTPError
		if !errors.As(opErr, &gErr) || gErr.statusCode() != http.StatusNotFound {
			t.Fatalf("gRPC 5 应映射为 HTTP 404 使传播重试生效，实际：%v status=%d", opErr, gErr.statusCode())
		}
	})
}
