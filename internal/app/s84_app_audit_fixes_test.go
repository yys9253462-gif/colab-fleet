package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
)

// TestS84_P2_02_ImageFilesBypassInvalidKeyRateLimiter 验证 BUG-P2-02：
// 并发下载 >=20 张 /v1/images/files/{filename} 免鉴权图片文件时，绝不占用无效密钥限流器的 20 槽上限，
// 也绝不连带误伤同源 /v1/models 等正常鉴权接口返回 429。
func TestS84_P2_02_ImageFilesBypassInvalidKeyRateLimiter(t *testing.T) {
	a := &Application{v1KeyLimiter: newV1InvalidKeyLimiter()}
	entered := make(chan struct{}, 25)
	release := make(chan struct{})
	var fileHits atomic.Int32

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/images/files/") {
			fileHits.Add(1)
			entered <- struct{}{}
			<-release
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	handler := a.v1InvalidKeyRateLimitMiddleware(inner)

	const concurrentFiles = 25
	var wg sync.WaitGroup
	codes := make([]int, concurrentFiles)
	for i := 0; i < concurrentFiles; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/images/files/%032x.png", idx+1), nil)
			req.RemoteAddr = "198.51.100.22:50000"
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			codes[idx] = rec.Code
		}()
	}

	// 等待全部 25 个并发图片请求全部进入处理函数（若被 20 槽拦截则会立刻 429 无法凑满 25 个）。
	for i := 0; i < concurrentFiles; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatalf("仅进入 %d/%d 个图片直出请求，疑似仍被 20 槽限流器误拦", i, concurrentFiles)
		}
	}

	// 在 25 个图片连接全部在途期间，同源正常访问 /v1/models 必须返回 200，绝不能被误杀 429。
	apiReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	apiReq.RemoteAddr = "198.51.100.22:50001"
	apiRec := httptest.NewRecorder()
	handler.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusOK {
		close(release)
		t.Fatalf("同源 /v1/models 被并发图片下载连带误伤：期望 200，实际 %d body=%s", apiRec.Code, apiRec.Body.String())
	}

	close(release)
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("第 %d 个图片直出请求被误拦：code=%d", i, code)
		}
	}
	if fileHits.Load() != concurrentFiles {
		t.Fatalf("图片直出实际到达处理器次数不符：%d", fileHits.Load())
	}
}

// TestS84_OPT_04_V1OptionsNoDuplicateVaryOrigin 验证 OPT-04：
// 带 Origin 头的 OPTIONS /v1/* 预检请求响应头中 Vary: Origin 仅出现 1 次且 Access-Control-Allow-Origin 仅 1 项。
func TestS84_OPT_04_V1OptionsNoDuplicateVaryOrigin(t *testing.T) {
	a := &Application{v1KeyLimiter: newV1InvalidKeyLimiter()}
	handler := a.v1InvalidKeyRateLimitMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodOptions, "/v1/chat/completions", nil)
	req.Header.Set("Origin", "https://console.example.test")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS 预检期望 204，实际 %d", rec.Code)
	}
	varyVals := rec.Header().Values("Vary")
	originCount := 0
	for _, v := range varyVals {
		if strings.EqualFold(strings.TrimSpace(v), "Origin") {
			originCount++
		}
	}
	if originCount != 1 {
		t.Fatalf("OPTIONS 预检响应头 Vary: Origin 应恰好出现 1 次，实际 %d 次，全部 Vary=%v", originCount, varyVals)
	}
	if acao := rec.Header().Values("Access-Control-Allow-Origin"); len(acao) != 1 || acao[0] != "*" {
		t.Fatalf("Access-Control-Allow-Origin 异常：%v", acao)
	}
}

// TestS84_P2_05_RouteCacheAndProxyAdapterNodeGenBounded 验证 BUG-P2-05（应用侧）：
// 1）routeCache.dropNode 超过上限后推进 allGen 并重建 nodeGen，压实前拍取的旧代数仍无法回写缓存；
// 2）proxyRegionAdapter.EvictAllProxyNodes 清空旧 nodeGen 且保证全部节点代数严格单调递增；
// 3）proxyRegionAdapter.EvictProxyNodes 超过上限后自动回收离线非活跃、非在途建连的历史键。
func TestS84_P2_05_RouteCacheAndProxyAdapterNodeGenBounded(t *testing.T) {
	t.Run("routeCache超限压实且拒绝旧代数回写", func(t *testing.T) {
		var rc routeCache
		oldGen := rc.gen("node-old")
		for i := 0; i <= routeCacheMaxNodeGen+10; i++ {
			rc.dropNode(fmt.Sprintf("node-churn-%d", i))
		}
		rc.mu.Lock()
		nLen := len(rc.nodeGen)
		allGen := rc.allGen
		rc.mu.Unlock()
		if nLen > routeCacheMaxNodeGen {
			t.Fatalf("routeCache.nodeGen 未被上限压实：len=%d", nLen)
		}
		if allGen == 0 {
			t.Fatal("压实后 allGen 必须大于 0")
		}
		if rc.putIfGen("dep-old", "node-old", oldGen, resolvedRoute{remotePort: 8000}) {
			t.Fatal("压实前拍取的旧代数不应允许回写缓存")
		}
		freshGen := rc.gen("node-old")
		if freshGen <= oldGen {
			t.Fatalf("压实后节点代数必须严格单调递增：old=%d fresh=%d", oldGen, freshGen)
		}
		if !rc.putIfGen("dep-new", "node-old", freshGen, resolvedRoute{remotePort: 8000}) {
			t.Fatal("压实后最新代数应正常写入缓存")
		}
	})

	t.Run("proxyRegionAdapter全量与单节点驱逐回收离线nodeGen", func(t *testing.T) {
		adapter := NewProxyRegionAdapter(nil)
		// 注册一个活跃托管拨号器与一个在途建连节点。
		activeM := adapter.wrapManagedDialer("node-active", &proxies.RegionDialer{IsDirect: true}, adapter.currentGen("node-active"))
		defer activeM.Close()
		endOpen := adapter.beginOpening("node-opening")

		// 先驱动 node-active 产生较高局部代数。
		for i := 0; i < 5; i++ {
			adapter.EvictProxyNodes("node-active")
		}
		genBeforeEvictAll := adapter.currentGen("node-active")

		// 制造超过上限的历史离线节点驱逐。
		for i := 0; i <= proxyAdapterMaxNodeGen+20; i++ {
			adapter.EvictProxyNodes(fmt.Sprintf("proxy-old-%d", i))
		}
		adapter.EvictProxyNodes("node-opening")

		adapter.mu.Lock()
		lenAfterSingle := len(adapter.nodeGen)
		_, keepActive := adapter.nodeGen["node-active"]
		_, keepOpening := adapter.nodeGen["node-opening"]
		adapter.mu.Unlock()
		endOpen()

		if lenAfterSingle > proxyAdapterMaxNodeGen {
			t.Fatalf("EvictProxyNodes 未回收离线历史 nodeGen 键：len=%d", lenAfterSingle)
		}
		if !keepActive || !keepOpening {
			t.Fatalf("活跃节点或建连中节点的代数键不应被误删：active=%v opening=%v", keepActive, keepOpening)
		}

		// 全量驱逐：必须清空 nodeGen，同时保证此前高局部代数的节点新代数仍严格大于旧代数。
		adapter.EvictAllProxyNodes()
		adapter.mu.Lock()
		lenAfterAll := len(adapter.nodeGen)
		adapter.mu.Unlock()
		if lenAfterAll != 0 {
			t.Fatalf("EvictAllProxyNodes 后应清空全部旧 nodeGen 键，残留=%d", lenAfterAll)
		}
		if genAfter := adapter.currentGen("node-active"); genAfter <= genBeforeEvictAll {
			t.Fatalf("全量驱逐后活跃节点代数未严格递增：before=%d after=%d", genBeforeEvictAll, genAfter)
		}
	})
}

// TestS84_P2_03_ApplicationCloseGracefullyDrainsGateway 验证 BUG-P2-03（应用停机侧）：
// Application.Close 使用带上下文预算的 CloseWithContext 与独立 FlushRequestLogs 顺序收敛，无竞态无超时卡死。
func TestS84_P2_03_ApplicationCloseGracefullyDrainsGateway(t *testing.T) {
	a := newTestApp(t, core.RoleGateway, core.ModeSimulation)
	a.closeDrainTimeout = 100 * time.Millisecond
	if err := a.Close(); err != nil {
		t.Fatalf("Application.Close 应干净退出，实际错误：%v", err)
	}
}
