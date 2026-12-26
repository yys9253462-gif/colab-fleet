// 本文件为第 2 路审计（S84）原生命令行通道专项确定性回归测试：
// 覆盖 BUG-04（令牌刷新写盘不持 cacheMu 锁避免阻塞读路径、写盘失败不静默覆写内存缓存且轮换刷新令牌写盘失败返回错误）
// 与 OPT-01（sharedNativeTransports 有界 LRU 淘汰关连、PurgeCLIProfileRuntimeState 释放四类全局状态）。
package colab

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestS84_BUG04_RefreshWriteFailureDoesNotPolluteCacheOrBlockReaders 验证 BUG-04：
// 1）持外部文件锁阻断 writeCLICredsAtomic 触发约 600ms 写盘重试期间，同账号 nativeTransportEnabled() 读路径零阻塞（<150ms）；
// 2）响应轮换了新 RefreshToken 且写盘失败时，拒绝假装落盘成功并返回错误，且内存缓存 state.creds.RefreshToken 绝不被覆写；
// 3）响应未轮换 RefreshToken 且写盘失败时，内存缓存同样不被覆写失步，放锁后再次调用可重新落盘。
func TestS84_BUG04_RefreshWriteFailureDoesNotPolluteCacheOrBlockReaders(t *testing.T) {
	var returnRotated atomic.Bool
	var refreshCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		n := refreshCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"access_token": "FAKE-S84-FRESH-AT-TEST-ONLY-" + string(rune('0'+n)),
			"expires_in":   3600,
			"token_type":   "Bearer",
		}
		if returnRotated.Load() {
			resp["refresh_token"] = "FAKE-S84-ROTATED-RT-TEST-ONLY"
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	OverrideNativeEndpointsForTest(t, srv.URL)

	home := makePrivateCLIHome(t)
	t.Cleanup(func() { PurgeCLIProfileRuntimeState(home) })
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	credPath := writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-S84-EXPIRED-AT-TEST-ONLY",
		"refresh_token": "FAKE-S84-ORIG-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-S84-CID-TEST-ONLY",
		"client_secret": "FAKE-S84-CSEC-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(-10 * time.Minute).Format("2006-01-02T15:04:05.000000Z"),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	if !p.nativeTransportEnabled() {
		t.Fatal("预期已启用原生传输引擎")
	}

	// 持住真实 .lock 文件锁，迫使 writeCLICredsAtomic 进入 40×15ms 重试并最终失败。
	lockFile, err := openCLILockFile(credPath + ".lock")
	if err != nil {
		t.Fatalf("打开锁文件失败：%v", err)
	}
	t.Cleanup(func() { _ = lockFile.Close() })
	locked, err := tryCLIFileLock(lockFile)
	if err != nil || !locked {
		_ = lockFile.Close()
		t.Fatalf("加文件锁失败：locked=%v err=%v", locked, err)
	}

	// 场景一：刷新响应轮换了 RefreshToken 且写盘因锁超时失败。
	returnRotated.Store(true)
	var readerElapsed time.Duration
	var readerOK bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// 稍等让 nativeAccessToken 完成 HTTP 刷新并进入 writeCLICredsAtomic 的 600ms 睡眠重试窗口。
		time.Sleep(120 * time.Millisecond)
		start := time.Now()
		readerOK = p.nativeTransportEnabled()
		readerElapsed = time.Since(start)
	}()

	_, errRotated := p.nativeAccessToken(t.Context(), nil, false)
	wg.Wait()

	if !readerOK {
		t.Fatal("写盘重试期间 nativeTransportEnabled() 应返回 true")
	}
	if readerElapsed > 200*time.Millisecond {
		t.Fatalf("BUG-04 复现：写盘重试期间持有 cacheMu 锁阻塞了并发读路径，耗时=%v", readerElapsed)
	}
	if errRotated == nil {
		t.Fatal("BUG-04 复现：刷新令牌轮换但写盘失败时竟静默返回 nil")
	}

	state := nativeAuthStateForHome(home)
	state.cacheMu.Lock()
	cachedRT := ""
	if state.creds != nil {
		cachedRT = state.creds.RefreshToken
	}
	state.cacheMu.Unlock()
	if cachedRT == "FAKE-S84-ROTATED-RT-TEST-ONLY" {
		t.Fatalf("BUG-04 复现：写盘失败仍静默将轮换后的新 RefreshToken 覆写进了内存缓存！")
	}

	// 场景二：未轮换 RefreshToken 但写盘失败 -> 返回可用短期访问令牌，但绝不污染内存缓存。
	returnRotated.Store(false)
	tokNoRot, errNoRot := p.nativeAccessToken(t.Context(), nil, false)
	if errNoRot != nil || tokNoRot == "" {
		t.Fatalf("未轮换刷新令牌且写盘失败时应返回当次可用访问令牌：tok=%q err=%v", tokNoRot, errNoRot)
	}
	state.cacheMu.Lock()
	cachedTok := ""
	if state.creds != nil {
		cachedTok = state.creds.Token
	}
	state.cacheMu.Unlock()
	if cachedTok == tokNoRot {
		t.Fatalf("BUG-04 复现：未轮换写盘失败时仍覆写了内存缓存，导致后续不再重试落盘！")
	}

	// 释放文件锁后再次调用，必须重新刷新并成功原子写盘更新内存缓存。
	_ = lockFile.Close()
	tokAfterUnlock, errAfterUnlock := p.nativeAccessToken(t.Context(), nil, false)
	if errAfterUnlock != nil || tokAfterUnlock == "" {
		t.Fatalf("释锁后重刷落盘失败：tok=%q err=%v", tokAfterUnlock, errAfterUnlock)
	}
	state.cacheMu.Lock()
	persistedCacheTok := ""
	if state.creds != nil {
		persistedCacheTok = state.creds.Token
	}
	state.cacheMu.Unlock()
	if persistedCacheTok != tokAfterUnlock {
		t.Fatalf("释锁成功落盘后应更新内存缓存：got=%q want=%q", persistedCacheTok, tokAfterUnlock)
	}
}

// TestS84_OPT01_SharedNativeTransportsBoundedLRUAndPurgeRuntimeState 验证 OPT-01：
// 1）sharedNativeTransports 采用有界 LRU，超限时淘汰最久未使用条目并保持容量受控；
// 2）PurgeCLIProfileRuntimeState 完整回收四个按目录索引的进程级全局映射条目。
func TestS84_OPT01_SharedNativeTransportsBoundedLRUAndPurgeRuntimeState(t *testing.T) {
	origLimit := sharedNativeTransportMaxEntries
	sharedNativeTransportMaxEntries = 2
	sharedNativeTransports.clear()
	t.Cleanup(func() {
		sharedNativeTransportMaxEntries = origLimit
		sharedNativeTransports.clear()
	})

	tr1 := &http.Transport{}
	tr2 := &http.Transport{}
	tr3 := &http.Transport{}
	sharedNativeTransports.putOrGet("k1", tr1)
	sharedNativeTransports.putOrGet("k2", tr2)
	// 访问 k1 使其成为最近使用，插入 k3 时应淘汰 k2 而保留 k1。
	if got, ok := sharedNativeTransports.get("k1"); !ok || got != tr1 {
		t.Fatalf("LRU 应命中 k1：ok=%v", ok)
	}
	sharedNativeTransports.putOrGet("k3", tr3)

	if sz := sharedNativeTransports.size(); sz != 2 {
		t.Fatalf("OPT-01 复现：共享传输层缓存超出容量上限 2，实得 size=%d", sz)
	}
	if _, ok := sharedNativeTransports.get("k2"); ok {
		t.Fatal("OPT-01 复现：最久未使用的 k2 未被 LRU 淘汰")
	}
	if _, ok := sharedNativeTransports.get("k1"); !ok {
		t.Fatal("最近访问的 k1 不应被误淘汰")
	}
	if _, ok := sharedNativeTransports.get("k3"); !ok {
		t.Fatal("刚写入的 k3 应保留在缓存中")
	}

	// 验证 PurgeCLIProfileRuntimeState 释放全部四个按目录索引的全局运行态映射。
	home := filepath.Clean(t.TempDir())
	_ = nativeAuthStateForHome(home)
	_ = defaultCLIAsyncQuotaLimiter.stateFor(home)
	_ = cliSessionsMutex(home)
	_ = cliSidecarMutex(home)

	PurgeCLIProfileRuntimeState(home)

	if _, ok := cliNativeAuthCache.Load(home); ok {
		t.Fatal("OPT-01 复现：PurgeCLIProfileRuntimeState 未清理 cliNativeAuthCache")
	}
	if _, ok := defaultCLIAsyncQuotaLimiter.byHome.Load(home); ok {
		t.Fatal("OPT-01 复现：PurgeCLIProfileRuntimeState 未清理 defaultCLIAsyncQuotaLimiter.byHome")
	}
	if _, ok := cliSessionsFileLocks.Load(home); ok {
		t.Fatal("OPT-01 复现：PurgeCLIProfileRuntimeState 未清理 cliSessionsFileLocks")
	}
	if _, ok := cliSidecarFileLocks.Load(home); ok {
		t.Fatal("OPT-01 复现：PurgeCLIProfileRuntimeState 未清理 cliSidecarFileLocks")
	}
}
