// 本文件为第 2 路审计（S84）代理域专项确定性回归测试：
// 覆盖 OPT-02（代理自环检测后台公网出口探活协程纳入 rootCtx 与 workerWG 生命周期监管，停机时立即取消并优雅收敛）。
package proxies

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

// TestS84_OPT02_BackgroundProbeTrackedByRootCtxAndWorkerWG 验证 OPT-02：
// 1）triggerBackgroundProbe 派生的后台公网出口探活协程接收锚定至 rootCtx 的上下文；
// 2）Service.Shutdown(ctx) 触发 rootCtx 取消并经 workerWG 等待该探活协程彻底退出后再返回；
// 3）Shutdown 后再次触发 hostPublicIPSet 不再派生新的脱离监管协程。
func TestS84_OPT02_BackgroundProbeTrackedByRootCtxAndWorkerWG(t *testing.T) {
	env := newPhase2ProxyEnv(t)

	probeStarted := make(chan struct{})
	probeCancelled := make(chan struct{})
	releaseProbe := make(chan struct{})

	det := env.svc.detector()
	det.mu.Lock()
	det.autoAllowed = true
	det.probeFunc = func(ctx context.Context) []netip.Addr {
		close(probeStarted)
		<-ctx.Done()
		close(probeCancelled)
		// 故意稍作停顿，验证 Shutdown 会等待 workerWG 归零而非取消即提前返回。
		<-releaseProbe
		return nil
	}
	det.mu.Unlock()

	_ = det.hostPublicIPSet()

	select {
	case <-probeStarted:
	case <-time.After(time.Second):
		t.Fatal("预期后台公网出口探活协程已启动")
	}

	shutdownDone := make(chan error, 1)
	go func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		shutdownDone <- env.svc.Shutdown(shutCtx)
	}()

	select {
	case <-probeCancelled:
	case <-time.After(time.Second):
		t.Fatal("OPT-02 复现：Service.Shutdown 未经 rootCtx 取消正在运行的后台公网出口探活协程")
	}

	// 在探活协程尚未退出前，Shutdown 必须因 workerWG 阻塞等待而非提前返回。
	select {
	case err := <-shutdownDone:
		t.Fatalf("OPT-02 复现：后台探活协程尚未退出，Shutdown 就提前返回（脱离 workerWG 监管）：err=%v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseProbe)
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown 应正常完成，实际 err=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("探活协程退出后 Shutdown 未及时返回")
	}

	// 停机后再次触发不得启动新协程。
	retriggered := make(chan struct{}, 1)
	det.mu.Lock()
	det.probeFunc = func(ctx context.Context) []netip.Addr {
		retriggered <- struct{}{}
		return nil
	}
	det.probedAt = time.Time{}
	det.mu.Unlock()
	_ = det.hostPublicIPSet()
	select {
	case <-retriggered:
		t.Fatal("OPT-02 复现：停机后 hostPublicIPSet 仍派生了新的后台探活协程")
	case <-time.After(50 * time.Millisecond):
	}
}
