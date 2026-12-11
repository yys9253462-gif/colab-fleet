package colab

import (
	"context"
	"crypto/rand"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReapIdlePreservesRunningCommands(t *testing.T) {
	for _, kind := range []string{"自有主机", "云卡隧道"} {
		t.Run(kind, func(t *testing.T) {
			entered := make(chan string, 2)
			first, second := make(chan struct{}), make(chan struct{})
			releaseFirst := sync.OnceFunc(func() { close(first) })
			releaseSecond := sync.OnceFunc(func() { close(second) })
			defer releaseFirst()
			defer releaseSecond()
			secret := rand.Text()
			server := startFakeSSHTestServer(t, "test", secret, nil, func(cmd string) (string, int) {
				switch cmd {
				case "first":
					entered <- cmd
					<-first
				case "second":
					entered <- cmd
					<-second
				}
				return cmd, 0
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			mgr := NewTunnelManager()
			mgr.SetAllowLoopbackSSHForTest(true)
			t.Cleanup(func() { mgr.CloseAll() })
			opts := SSHDirectOptions{NodeID: "fixture", Host: server.host, Port: server.port,
				User: "test", AuthType: "password", Credential: secret}
			if _, err := mgr.ExecCommandSSH(ctx, opts, "setup"); err != nil {
				t.Fatal(err)
			}
			run := func(cmd string) (*ExecResult, error) { return mgr.ExecCommandSSH(ctx, opts, cmd) }
			if kind == "云卡隧道" {
				// 将隔离 SSH 服务建立的连接用作云卡隧道；实际命令仍走云卡的正常入口。
				cloud := TunnelConnectOptions{NodeID: opts.NodeID, ProxyURL: "https://example.invalid", ProxyToken: secret}
				mgr.mu.Lock()
				mgr.tunnels[opts.NodeID].targetKey = tunnelTargetKey(cloud)
				mgr.mu.Unlock()
				run = func(cmd string) (*ExecResult, error) { return mgr.ExecCommand(ctx, cloud, cmd) }
			}
			type result struct {
				out *ExecResult
				err error
			}
			completed := make(chan result, 2)
			for _, cmd := range []string{"first", "second"} {
				go func() {
					out, err := run(cmd)
					completed <- result{out, err}
				}()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("测试命令未启动")
				}
			}
			read := func(want string) {
				t.Helper()
				select {
				case r := <-completed:
					if r.err != nil || r.out == nil || strings.TrimSpace(r.out.Stdout) != want {
						t.Fatalf("命令 %s 未能完整结束：%v", want, r.err)
					}
				case <-ctx.Done():
					t.Fatalf("等待命令 %s 超时", want)
				}
			}
			if n := mgr.ReapIdle(time.Now().Add(20 * time.Minute)); n != 0 {
				t.Fatalf("仍有两条活跃命令时被当作闲置连接回收，回收数 %d", n)
			}
			releaseFirst()
			read("first")
			if n := mgr.ReapIdle(time.Now().Add(20 * time.Minute)); n != 0 {
				t.Fatalf("另一条命令仍在运行时被回收，回收数 %d", n)
			}
			releaseSecond()
			read("second")
			if n := mgr.ReapIdle(time.Now().Add(20 * time.Minute)); n != 1 {
				t.Fatalf("全部结束且超过空闲时限后应回收 1 条连接，实际 %d", n)
			}
		})
	}
}

func TestReapIdlePreservesNodeWhileOpeningChannel(t *testing.T) {
	secret := rand.Text()
	server := startFakeSSHTestServer(t, "test", secret, nil, nil)
	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	t.Cleanup(func() { mgr.CloseAll() })
	opts := SSHDirectOptions{NodeID: "opening", Host: server.host, Port: server.port,
		User: "test", AuthType: "password", Credential: secret}
	if _, err := mgr.ExecCommandSSH(t.Context(), opts, "ready"); err != nil {
		t.Fatal(err)
	}
	// 新建 SSH 通道在取得节点锁后等待对端确认，这期间尚未有正在执行的命令。
	unlock := mgr.acquireNodeLock(opts.NodeID)
	reaped := mgr.ReapIdle(time.Now().Add(20 * time.Minute))
	unlock()
	if reaped != 0 || !mgr.HasAliveTunnel(opts.NodeID) {
		t.Fatal("新建通道持有节点锁时仍回收了连接")
	}
	if mgr.ReapIdle(time.Now().Add(20*time.Minute)) != 1 {
		t.Fatal("释放节点锁后应可回收闲置连接")
	}
}
