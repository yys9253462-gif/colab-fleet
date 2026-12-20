// 本文件为第 45 轮公网地址证书基础设施审计（#1660）专项回归测试（ipcert 包）。
package ipcert

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestR45CaddyInjectRollsBackOnWriteTimeoutAndCancel 验证 P1-3（子项 1）：
// 当 sendJSON 因上下文超时或取消失败但服务端实际已完成写入时，inject 必须主动执行最佳努力撤回，
// 防止临时 80 服务或临时验证路由永久残留内存；而面对明确 4xx 拒绝时不得发出多余删除。
func TestR45CaddyInjectRollsBackOnWriteTimeoutAndCancel(t *testing.T) {
	origDelay := caddyCleanupRetryDelay
	caddyCleanupRetryDelay = time.Millisecond
	t.Cleanup(func() { caddyCleanupRetryDelay = origDelay })

	// 场景 1：仅 443 服务场景，PUT 临时 80 服务已在服务端落盘生效后才卡住触发客户端超时/取消，必须自动撤回临时服务。
	t.Run("临时80服务写入超时后自动撤回", func(t *testing.T) {
		fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
			"srv0": {Listen: []string{":443"}},
		})
		writeApplied := make(chan struct{})
		releasePut := make(chan struct{})
		var putBlocked atomic.Bool

		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/config/apps/http/servers/"+caddyTempServerID+"_") {
				// 先让真实 fakeCaddy 完成写入，再阻塞直到客户端超时取消，精确模拟繁忙节点重载超时的半成状态。
				rec := httptest.NewRecorder()
				fc.handleAdmin(rec, r)
				if putBlocked.CompareAndSwap(false, true) {
					close(writeApplied)
				}
				<-releasePut
				w.WriteHeader(rec.Code)
				return
			}
			fc.handleAdmin(w, r)
		}))
		defer func() {
			close(releasePut)
			proxySrv.Close()
		}()

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-writeApplied
			cancel()
		}()

		target := caddyTarget{label: "测试 Caddy", httpPort: "80", adminBase: proxySrv.URL}
		if _, err := target.inject(ctx, testIP, "tok-timeout-srv-01", "proof-01"); err == nil {
			t.Fatal("写入期间上下文取消时 inject 必须返回错误")
		}

		fc.mu.Lock()
		leaked := false
		for name := range fc.servers {
			if isCaddyTempServerID(name) {
				leaked = true
				break
			}
		}
		delCalls := append([]string(nil), fc.deleteCalls...)
		fc.mu.Unlock()
		if leaked {
			t.Fatalf("写入取消后临时 80 服务永久残留未撤回：deleteCalls=%v", delCalls)
		}
	})

	// 场景 2：空路由 80 服务写入 routes 后取消，必须自动撤回临时路由并清理残留空 routes 字段。
	t.Run("空路由服务写入取消后撤回并清零空字段", func(t *testing.T) {
		fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
			"srv0": {Listen: []string{":80"}},
		})
		writeApplied := make(chan struct{})
		releasePut := make(chan struct{})
		var putBlocked atomic.Bool

		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.URL.Path == "/config/apps/http/servers/srv0/routes" {
				rec := httptest.NewRecorder()
				fc.handleAdmin(rec, r)
				if putBlocked.CompareAndSwap(false, true) {
					close(writeApplied)
				}
				<-releasePut
				w.WriteHeader(rec.Code)
				return
			}
			fc.handleAdmin(w, r)
		}))
		defer func() {
			close(releasePut)
			proxySrv.Close()
		}()

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-writeApplied
			cancel()
		}()

		target := caddyTarget{label: "测试 Caddy", httpPort: "80", adminBase: proxySrv.URL}
		if _, err := target.inject(ctx, testIP, "tok-timeout-empty-02", "proof-02"); err == nil {
			t.Fatal("写入期间上下文取消时 inject 必须返回错误")
		}

		fc.mu.Lock()
		srv := fc.servers["srv0"]
		remainingRoutes := len(srv.Routes)
		delCalls := append([]string(nil), fc.deleteCalls...)
		fc.mu.Unlock()
		if remainingRoutes != 0 {
			t.Fatalf("空路由服务写入取消后残留临时路由：routes=%+v deleteCalls=%v", srv.Routes, delCalls)
		}
		if strings.Contains(strings.Join(delCalls, ","), "/config/apps/http/servers/srv0/routes") {
			t.Fatalf("B09-06 回滚空路由服务禁止发无保护的 DELETE .../routes：deleteCalls=%v", delCalls)
		}
	})

	// 场景 3：已有路由的 80 服务首位插入 routes/0 写入取消后，自动撤回临时路由且完整保留用户原有路由。
	t.Run("已有路由服务首位插入取消后自动撤回", func(t *testing.T) {
		fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
			"srv0": {
				Listen: []string{":80"},
				Routes: []fakeCaddyRoute{{ID: "existing_user_route"}},
			},
		})
		writeApplied := make(chan struct{})
		releasePut := make(chan struct{})
		var putBlocked atomic.Bool

		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.URL.Path == "/config/apps/http/servers/srv0/routes/0" {
				rec := httptest.NewRecorder()
				fc.handleAdmin(rec, r)
				if putBlocked.CompareAndSwap(false, true) {
					close(writeApplied)
				}
				<-releasePut
				w.WriteHeader(rec.Code)
				return
			}
			fc.handleAdmin(w, r)
		}))
		defer func() {
			close(releasePut)
			proxySrv.Close()
		}()

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			<-writeApplied
			cancel()
		}()

		target := caddyTarget{label: "测试 Caddy", httpPort: "80", adminBase: proxySrv.URL}
		if _, err := target.inject(ctx, testIP, "tok-timeout-head-03", "proof-03"); err == nil {
			t.Fatal("写入期间上下文取消时 inject 必须返回错误")
		}

		fc.mu.Lock()
		routes := append([]fakeCaddyRoute(nil), fc.servers["srv0"].Routes...)
		delCalls := append([]string(nil), fc.deleteCalls...)
		fc.mu.Unlock()
		if len(routes) != 1 || routes[0].ID != "existing_user_route" {
			t.Fatalf("首位插入取消后未准确恢复原有用户路由：routes=%+v deleteCalls=%v", routes, delCalls)
		}
	})

	// 场景 4：明确 400 客户端拒绝写入时，不应额外发出回滚 DELETE。
	t.Run("明确4xx拒绝时不触发多余回滚", func(t *testing.T) {
		fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
			"srv0": {Listen: []string{":443"}},
		})
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut {
				http.Error(w, "invalid config", http.StatusBadRequest)
				return
			}
			fc.handleAdmin(w, r)
		}))
		defer proxySrv.Close()

		target := caddyTarget{label: "测试 Caddy", httpPort: "80", adminBase: proxySrv.URL}
		if _, err := target.inject(t.Context(), testIP, "tok-400-reject", "proof-400"); err == nil {
			t.Fatal("400 拒绝写入时 inject 必须返回错误")
		}
		fc.mu.Lock()
		delCalls := append([]string(nil), fc.deleteCalls...)
		fc.mu.Unlock()
		if len(delCalls) != 0 {
			t.Fatalf("明确 4xx 拒绝不应发出多余删除请求，实际：%v", delCalls)
		}
	})
}

// TestR45CaddyStaleCleanupRechecksBeforeDeletingRoutesField 验证 P1-3（子项 2）：
// 清理历史崩溃残留临时路由时，若删除临时路由期间管理员并发新增了业务路由，
// 删后复核 inspectServers 发现路由非空后绝不可整段删除 routes 字段。
func TestR45CaddyStaleCleanupRechecksBeforeDeletingRoutesField(t *testing.T) {
	origDelay := caddyCleanupRetryDelay
	caddyCleanupRetryDelay = time.Millisecond
	t.Cleanup(func() { caddyCleanupRetryDelay = origDelay })

	fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {
			Listen:          []string{":80"},
			Routes:          []fakeCaddyRoute{{ID: caddyTempRouteID}},
			keepEmptyRoutes: true,
		},
	})

	var injectedConcurrent sync.Once
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fc.handleAdmin(w, r)
		if r.Method == http.MethodDelete && r.URL.Path == caddyTempRouteURL() {
			// 在删除历史残留临时路由完成的瞬间，模拟管理员并发向 srv0 新增一条生产业务路由。
			injectedConcurrent.Do(func() {
				fc.mu.Lock()
				fc.servers["srv0"].Routes = append(fc.servers["srv0"].Routes, fakeCaddyRoute{ID: "concurrent_prod_route"})
				fc.mu.Unlock()
			})
		}
	}))
	defer proxySrv.Close()

	target := caddyTarget{label: "测试 Caddy", httpPort: "80", adminBase: proxySrv.URL}
	cleanup, err := target.inject(t.Context(), testIP, "tok-fresh-01", "proof-fresh-01")
	if err != nil {
		t.Fatalf("存在并发业务路由时重新挂载失败：%v", err)
	}
	defer cleanup()

	fc.mu.Lock()
	routes := append([]fakeCaddyRoute(nil), fc.servers["srv0"].Routes...)
	delCalls := append([]string(nil), fc.deleteCalls...)
	fc.mu.Unlock()

	foundProd := false
	for _, rt := range routes {
		if rt.ID == "concurrent_prod_route" {
			foundProd = true
			break
		}
	}
	if !foundProd {
		t.Fatalf("残留清理未复核直接删空 routes 导致并发新增的生产业务路由丢失：routes=%+v deleteCalls=%v", routes, delCalls)
	}
}
