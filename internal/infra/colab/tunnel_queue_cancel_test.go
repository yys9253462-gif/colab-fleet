package colab

import (
	"context"
	"crypto/rand"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestTunnelNodeQueueHonorsCancellation(t *testing.T) {
	for _, kind := range []string{"云卡隧道", "自有主机"} {
		for _, op := range []string{"普通执行", "新端口转发", "已有端口转发"} {
			t.Run(kind+"/"+op, func(t *testing.T) {
				var afterCancel atomic.Int32
				secret := rand.Text()
				server := startFakeSSHTestServer(t, "fixture", secret, nil, func(cmd string) (string, int) {
					if cmd == "queued" {
						afterCancel.Add(1)
					}
					return "ok", 0
				})
				mgr := NewTunnelManager()
				mgr.SetAllowLoopbackSSHForTest(true)
				t.Cleanup(func() { mgr.CloseAll() })
				const node = "queue-test"
				direct := SSHDirectOptions{NodeID: node, Host: server.host, Port: server.port, User: "fixture", AuthType: "password", Credential: secret}
				if _, err := mgr.ExecCommandSSH(t.Context(), direct, "setup"); err != nil {
					t.Fatal(err)
				}
				exec := func(ctx context.Context, cmd string) error {
					_, err := mgr.ExecCommandSSH(ctx, direct, cmd)
					return err
				}
				forward := func(ctx context.Context) (string, error) { return mgr.EnsureForwardSSH(ctx, direct, 8000) }
				if kind == "云卡隧道" {
					cloud := TunnelConnectOptions{NodeID: node, ProxyURL: "http://" + server.addr, ProxyToken: secret}
					mgr.mu.Lock()
					mgr.tunnels[node].targetKey = tunnelTargetKey(cloud)
					mgr.mu.Unlock()
					exec = func(ctx context.Context, cmd string) error { _, err := mgr.ExecCommand(ctx, cloud, cmd); return err }
					forward = func(ctx context.Context) (string, error) { return mgr.EnsureForward(ctx, cloud, 8000) }
				}
				var address string
				if op == "已有端口转发" {
					var err error
					address, err = forward(t.Context())
					if err != nil {
						t.Fatal(err)
					}
				}
				// 与正在建立同卡通道的操作持有同一把锁。保留已缓存的正常本地 SSH 连接。
				unlock := mgr.acquireNodeLock(node)
				defer unlock()
				var waiting context.Context
				var cancel context.CancelFunc
				want := error(context.Canceled)
				if op == "已有端口转发" {
					waiting, cancel = context.WithTimeout(t.Context(), 250*time.Millisecond)
					want = context.DeadlineExceeded
				} else {
					waiting, cancel = context.WithCancel(t.Context())
				}
				defer cancel()
				done := make(chan error, 1)
				go func() {
					if op == "普通执行" {
						done <- exec(waiting, "queued")
						return
					}
					_, err := forward(waiting)
					done <- err
				}()
				refs := func() int {
					mgr.mu.Lock()
					defer mgr.mu.Unlock()
					if slot := mgr.nodeLocks[node]; slot != nil {
						return slot.refs
					}
					return 0
				}
				deadline := time.Now().Add(2 * time.Second)
				for refs() != 2 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if refs() != 2 {
					t.Fatal("第二个请求未进入同卡等待队列")
				}
				if want == context.Canceled {
					cancel()
				}
				select {
				case err := <-done:
					if !errors.Is(err, want) {
						t.Errorf("排队取消原因=%v，应为 %v", err, want)
					}
					if n := refs(); n != 1 {
						t.Errorf("取消后还剩 %d 个引用，预期只有锁持有者", n)
					}
					if mgr.ReapIdle(time.Now().Add(time.Hour)) != 0 {
						t.Error("取消等待者导致正在占用的连接被回收")
					}
					unlock()
				case <-time.After(650 * time.Millisecond):
					t.Error("请求必须在首个操作释放节点锁之前响应取消")
					unlock()
					<-done
				}
				if afterCancel.Load() != 0 {
					t.Error("已取消的排队命令仍被发送")
				}
				mgr.mu.Lock()
				tun := mgr.tunnels[node]
				mgr.mu.Unlock()
				tun.mu.Lock()
				forwardCount := len(tun.forwards)
				tun.mu.Unlock()
				if op == "已有端口转发" {
					next, err := forward(t.Context())
					if err != nil || next != address || forwardCount != 1 {
						t.Error("在途取消改变了可复用的既有转发")
					}
				} else if forwardCount != 0 {
					t.Error("已取消请求额外创建了转发端口")
				}
				if err := exec(t.Context(), "再次正常调用"); err != nil {
					t.Fatalf("原连接已不可复用：%v", err)
				}
				if n := mgr.ReapIdle(time.Now().Add(time.Hour)); n != 1 || mgr.NodeLockCount() != 0 {
					t.Errorf("闲置回收后仍有锁或连接：已回收=%d，锁数=%d", n, mgr.NodeLockCount())
				}
			})
		}
	}
}

func TestExpiredRequestCannotReturnCachedForward(t *testing.T) {
	secret := rand.Text()
	server := startFakeSSHTestServer(t, "test", secret, nil, nil)
	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	t.Cleanup(func() { mgr.CloseAll() })
	opts := SSHDirectOptions{NodeID: "cached", Host: server.host, Port: server.port, User: "test", AuthType: "password", Credential: secret}
	before, err := mgr.EnsureForwardSSH(t.Context(), opts, 8000)
	if err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if url, err := mgr.EnsureForwardSSH(expired, opts, 8000); url != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("已超时请求错误地取得缓存转发，错误=%v", err)
	}
	after, err := mgr.EnsureForwardSSH(t.Context(), opts, 8000)
	if err != nil || after != before {
		t.Fatal("后续正常请求应仍可复用原转发")
	}
}
