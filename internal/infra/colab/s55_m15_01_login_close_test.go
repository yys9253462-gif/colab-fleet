package colab

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestS55M1501LoginSessionCloseWaitsForFirstCloseCleanup 验证 M15-01：
// 并发调用 CLILoginSession.Close()（如在途 SubmitCode 遇取消进入 defer Close，
// 同时取消方/停服/强制重启/删号紧接着调 Close）时，所有并发调用方都必须阻塞等待首次 Close
// 完成子进程彻底退出与 .nexus-operation.lock 释放后才可返回。
func TestS55M1501LoginSessionCloseWaitsForFirstCloseCleanup(t *testing.T) {
	t.Run("并发取消在途换证_外部Close必须等待子进程退出与操作锁释放", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "s53", "s55-m1501-slow-close")
		releaseAll := func() {
			_ = os.WriteFile(filepath.Join(p.home, "s55-release-parent"), []byte("1"), 0600)
			_ = os.WriteFile(filepath.Join(p.home, "s55-release-child"), []byte("1"), 0600)
		}
		t.Cleanup(func() {
			releaseAll()
			if _, err := os.Stat(filepath.Join(p.home, "s55-child-ready")); err == nil {
				waitLoginFixtureFile(p.home, "s55-child-done", 4*time.Second)
			}
		})

		session, err := p.StartWebLogin(t.Context(), 30*time.Second)
		if err != nil {
			t.Fatalf("启动托管登录会话失败：%v", err)
		}
		defer session.Close()

		// 包装 unlock 以便确认首次 Close 真正进入清理并可控延时，稳定覆盖竞态窗口。
		origUnlock := session.unlock
		var unlocked atomic.Bool
		session.unlock = func() {
			time.Sleep(250 * time.Millisecond)
			origUnlock()
			unlocked.Store(true)
		}

		submitCtx, cancelSubmit := context.WithCancel(t.Context())
		defer cancelSubmit()
		submitDone := make(chan error, 1)
		go func() {
			_, sErr := session.SubmitCode(submitCtx, "fixture-slow-code")
			submitDone <- sErr
		}()

		if !waitLoginFixtureFile(p.home, "s55-code-received", 4*time.Second) {
			t.Fatal("子进程未及时收到授权码进入在途换证")
		}

		// 模拟 CancelCLIWebLogin / ShutdownCLIWebLogins / DeleteAccount：先取消 submitCtx，再调用 Close()。
		cancelSubmit()
		// 等待 SubmitCode 命中 waitCtx.Done() 并抢先在 defer s.Close() 中置位 s.closed=true。
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			session.mu.Lock()
			isClosed := session.closed
			session.mu.Unlock()
			if isClosed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		// 稍后释放管道助手，使首次 Close 经历真实子进程退出 + unlock 阶段。
		go func() {
			time.Sleep(150 * time.Millisecond)
			releaseAll()
		}()

		if err := session.Close(); err != nil {
			t.Fatalf("外部并发 Close 返回异常：%v", err)
		}

		// 外部 Close 返回瞬间：子进程必须已退出、unlock 必须已完成且 .nexus-operation.lock 必须立即可拿！
		select {
		case <-session.Done():
		default:
			t.Fatal("外部 Close 已返回，但底层子进程尚未退出（session.Done() 未关闭）")
		}
		if !unlocked.Load() {
			t.Fatal("外部 Close 已返回，但首次 Close 尚未完成 unlock 释放操作锁")
		}
		lease, ok, leaseErr := TryCLIEnvironmentLease(filepath.Join(p.home, ".nexus-operation.lock"))
		if leaseErr != nil || !ok {
			t.Fatalf("外部 Close 返回后应立即能获取 .nexus-operation.lock，实际 ok=%v err=%v", ok, leaseErr)
		}
		_ = lease.Close()

		select {
		case sErr := <-submitDone:
			if !errors.Is(sErr, context.Canceled) {
				t.Fatalf("被取消的 SubmitCode 应返回 context.Canceled，实际：%v", sErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("等待 SubmitCode 退出超时")
		}
	})

	t.Run("零值或多次并发Close均安全等待不死锁", func(t *testing.T) {
		waitDone := make(chan struct{})
		var unlockDone atomic.Bool
		s := &CLILoginSession{
			waitDone: waitDone,
			cancel:   func() {},
			unlock: func() {
				time.Sleep(120 * time.Millisecond)
				unlockDone.Store(true)
			},
		}
		firstReturned := make(chan struct{})
		go func() {
			_ = s.Close()
			close(firstReturned)
		}()
		// 等首次 Close 进入等待 waitDone。
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		secondReturned := make(chan struct{})
		go func() {
			_ = s.Close()
			close(secondReturned)
		}()
		select {
		case <-secondReturned:
			t.Fatal("首次 Close 尚未完成释放前，第二次并发 Close 不得提前返回")
		case <-time.After(80 * time.Millisecond):
		}
		close(waitDone)
		select {
		case <-secondReturned:
		case <-time.After(2 * time.Second):
			t.Fatal("首次 Close 结束后第二次 Close 未被唤醒")
		}
		if !unlockDone.Load() {
			t.Fatal("第二次 Close 返回时首次 Close 的 unlock 尚未完成")
		}
		<-firstReturned
		// 再次串行 Close 应立即幂等返回。
		if err := s.Close(); err != nil {
			t.Fatalf("重复串行 Close 不应报错：%v", err)
		}
	})
}
