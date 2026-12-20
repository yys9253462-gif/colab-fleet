package app

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestCL64_B03_06_CloseWaitsForDriveMounts(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	var mountDone atomic.Bool
	d := &a.bridge.driveMounts
	d.mu.Lock()
	d.ctx, d.cancel = context.WithCancel(context.Background())
	ctx := d.ctx
	d.mu.Unlock()

	d.jobs.Add(1)
	go func() {
		defer d.jobs.Done()
		<-ctx.Done()
		time.Sleep(450 * time.Millisecond)
		mountDone.Store(true)
	}()

	closeStart := time.Now()
	if err := a.Close(); err != nil {
		t.Fatalf("Close 返回错误：%v", err)
	}
	elapsed := time.Since(closeStart)
	if !mountDone.Load() {
		t.Fatalf("Application.Close() 未调用 bridge.CloseDriveMounts() 等待云盘挂载作业退出即直接返回（耗时=%v）", elapsed)
	}
	if elapsed < 400*time.Millisecond {
		t.Fatalf("Application.Close() 耗时 %v 过短，疑似未真实等待 driveMounts.jobs.Wait() 收敛", elapsed)
	}
}

func TestCL64_B03_05_V1LimiterNeverEvictsBlockedBucketsWhenFull(t *testing.T) {
	l := newV1InvalidKeyLimiter()
	now := time.Now()
	for i := 0; i < v1InvalidKeyMaxTracked; i++ {
		ip := fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
		l.buckets[ip] = &v1InvalidKeyBucket{
			windowStart:  now,
			failures:     v1InvalidKeyThreshold,
			blockedUntil: now.Add(v1InvalidKeyBlockFor),
		}
	}

	retry, settle := l.acquireAttempt("203.0.113.250", now)
	settle(false)
	if retry <= 0 {
		t.Fatalf("4096 槽全为活跃已锁定桶时，新来源不应被放行并淘汰已有锁定桶：got retry=%d", retry)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) != v1InvalidKeyMaxTracked {
		t.Fatalf("已锁定桶数量发生变化：got=%d want=%d", len(l.buckets), v1InvalidKeyMaxTracked)
	}
	if _, ok := l.buckets["198.51.1.1"]; !ok {
		t.Fatalf("满表时原已锁定来源 198.51.1.1 被错误淘汰洗白")
	}
}

func TestCL64_B08_05_Full2016AllowsRemoteValidAdminAndRejectsWrongPassword(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	adminPass := "CL64-Remote-Admin-Pass-2026!"
	_ = s62SetupAdmin(t, a, adminPass)

	// 填满 2016 个公网已锁定来源
	for i := 0; i < authLoginAnonymousLockedCap; i++ {
		ip := fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
		for j := 0; j < 10; j++ {
			a.Auth.RecordLoginFailure(ip)
		}
	}

	// 1) 远程公网来源使用正确口令必须允许经应急慢速校验通道登录，绝不一刀切永久饿死合法远程管理员！
	okReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(fmt.Sprintf(`{"password":%q}`, adminPass)))
	okReq.RemoteAddr = "203.0.113.188:52001"
	okReq.Header.Set("Content-Type", "application/json")
	okRec := httptest.NewRecorder()
	a.Router.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("满 2016 槽后合法公网远程管理员正确口令登录被一刀切饿死：期望 200，实际 %d body=%s", okRec.Code, okRec.Body.String())
	}

	// 2) 远程公网来源使用错误口令必须返回 429，且不占用最后 32 个急救槽（主表锁定数保持 2016）！
	badReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(`{"password":"wrong-password"}`))
	badReq.RemoteAddr = "203.0.113.189:52002"
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	a.Router.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusTooManyRequests {
		t.Fatalf("满 2016 槽后公网匿名错误口令必须返回 429 保护最后 32 个急救槽：实际 %d body=%s", badRec.Code, badRec.Body.String())
	}
	if locked := a.Auth.MainTableLockedCount(t.Context()); locked != authLoginAnonymousLockedCap {
		t.Fatalf("错误口令占用了急救槽：locked=%d want=%d", locked, authLoginAnonymousLockedCap)
	}

	// 3) 共享防爆破表故障时，中间件必须失效关闭返回 503 Service Unavailable，绝不放行登录！
	a.Store.Dialect = db.DialectPostgres
	_ = a.Store.Close()
	failReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewBufferString(fmt.Sprintf(`{"password":%q}`, adminPass)))
	failReq.RemoteAddr = "203.0.113.190:52003"
	failReq.Header.Set("Content-Type", "application/json")
	failRec := httptest.NewRecorder()
	a.Router.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("共享防爆破表查库故障时必须失效关闭返回 503，实际 %d body=%s", failRec.Code, failRec.Body.String())
	}
}
