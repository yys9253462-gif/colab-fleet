package colab

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestTunnelSessionOpenHonorsCancellation(t *testing.T) {
	for _, kind := range []string{"云卡隧道", "自有主机"} {
		for _, cause := range []string{"主动取消", "截止时间"} {
			t.Run(kind+"/"+cause, func(t *testing.T) {
				checkSessionOpenCancellation(t, kind == "云卡隧道", cause == "截止时间")
			})
		}
	}
}

func checkSessionOpenCancellation(t *testing.T, cloud, deadline bool) {
	secret := rand.Text()
	server := startFakeSSHTestServer(t, "fixture", secret, nil, nil)
	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	defer mgr.CloseAll()
	const node = "delayed-session"
	direct := SSHDirectOptions{NodeID: node, Host: server.host, Port: server.port, User: "fixture", AuthType: "password", Credential: secret}
	if _, err := mgr.ExecCommandSSH(t.Context(), direct, "ready"); err != nil {
		t.Fatal("建立本机模拟连接失败")
	}
	opts := TunnelConnectOptions{NodeID: node, ProxyURL: "http://" + server.addr, ProxyToken: secret}
	// 两个入口复用同一个回环 SSH 夹具，无需外部云卡。
	mgr.mu.Lock()
	tunnel := mgr.tunnels[node]
	if cloud {
		tunnel.targetKey = tunnelTargetKey(opts)
	}
	mgr.mu.Unlock()
	run := func(ctx context.Context, cmd string) (*ExecResult, error) {
		if cloud {
			return mgr.ExecCommandIO(ctx, opts, cmd, nil, nil)
		}
		return mgr.ExecCommandSSHIO(ctx, direct, cmd, nil, nil)
	}

	// 只扣住本次通道的建立回执，原连接仍能接受其他会话。
	pending := make(chan ssh.NewChannel, 1)
	server.nextSession <- func(ch ssh.NewChannel) { pending <- ch }
	var ctx context.Context
	var cancel context.CancelFunc
	var want error
	if deadline {
		ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
		want = context.DeadlineExceeded
	} else {
		ctx, cancel = context.WithCancel(t.Context())
		want = context.Canceled
	}
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := run(ctx, "cancelled")
		result <- err
	}()
	var delayed ssh.NewChannel
	select {
	case delayed = <-pending:
	case <-time.After(2 * time.Second):
		t.Fatal("请求没有进入会话打开阶段")
	}
	if !deadline {
		cancel()
	}
	<-ctx.Done()
	returned := false
	var err error
	select {
	case err = <-result:
		returned = true
	case <-time.After(650 * time.Millisecond):
		t.Error("取消后未在对端确认会话前返回")
	}
	mgr.mu.Lock()
	slot := mgr.nodeLocks[node]
	locked := slot != nil && (slot.refs != 0 || len(slot.held) != 0)
	mgr.mu.Unlock()
	if locked {
		t.Error("等待迟到回执仍占用节点锁")
	}

	other, stop := context.WithTimeout(t.Context(), 650*time.Millisecond)
	next, nextErr := run(other, "other")
	stop()
	mgr.mu.Lock()
	reused := mgr.tunnels[node] == tunnel
	mgr.mu.Unlock()
	if nextErr != nil || next == nil || next.ExitCode != 0 || next.Stdout != "ok\n" || !reused {
		t.Error("迟到通道未放行时，同一隧道上的其他请求未能正常完成")
	}

	ch, requests, openErr := delayed.Accept()
	if openErr != nil {
		t.Fatal("取消时关闭了整条 SSH 连接")
	}
	defer ch.Close()
	// 对端没有发送退出状态，只有客户端主动关闭迟到通道才会结束。
	timeout := time.After(2 * time.Second)
	for requests != nil {
		select {
		case req, ok := <-requests:
			if !ok {
				requests = nil
				continue
			}
			if req.Type == "exec" {
				t.Error("已取消的命令仍发送到了迟到的会话")
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		case <-timeout:
			t.Fatal("客户端没有回收迟到的会话")
		}
	}
	if !returned {
		select {
		case err = <-result:
		case <-timeout:
			t.Fatal("放行会话后原请求仍未结束")
		}
	}
	if !errors.Is(err, want) {
		t.Errorf("没有保留取消原因，期望 %v", want)
	}
	if !mgr.HasAliveTunnel(node) {
		t.Error("回收迟到会话误关了共享连接")
	}
}
