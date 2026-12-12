package colab

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type interruptedDownload struct {
	left int
	err  error
}

func (w *interruptedDownload) Write(p []byte) (int, error) {
	n := min(w.left, len(p))
	w.left -= n
	if n != len(p) {
		return n, w.err
	}
	return n, nil
}

func TestStreamFailureReturnsOriginalErrorAndReusesTunnel(t *testing.T) {
	for _, kind := range []string{"自有主机", "云卡隧道"} {
		t.Run(kind, func(t *testing.T) {
			const size = 8 << 20
			data := strings.Repeat("x", size)
			secret := rand.Text()
			server := startFakeSSHTestServer(t, "fixture", secret, nil, func(cmd string) (string, int) {
				if cmd == "stream" {
					return data, 0
				}
				return "ok", 0
			})
			mgr := NewTunnelManager()
			mgr.SetAllowLoopbackSSHForTest(true)
			t.Cleanup(func() { mgr.CloseAll() })
			opts := SSHDirectOptions{NodeID: "synthetic-download", Host: server.host, Port: server.port, User: "fixture", AuthType: "password", Credential: secret}
			if _, err := mgr.ExecCommandSSH(t.Context(), opts, "setup"); err != nil {
				t.Fatal(err)
			}
			mgr.mu.Lock()
			tun := mgr.tunnels[opts.NodeID]
			mgr.mu.Unlock()
			run := func(ctx context.Context, cmd string, dst io.Writer) (*ExecResult, error) {
				return mgr.ExecCommandSSHIO(ctx, opts, cmd, nil, dst)
			}
			if kind == "云卡隧道" {
				cloud := TunnelConnectOptions{NodeID: opts.NodeID, ProxyURL: "http://127.0.0.1:1", ProxyToken: secret}
				mgr.mu.Lock()
				tun.targetKey = tunnelTargetKey(cloud)
				mgr.mu.Unlock()
				run = func(ctx context.Context, cmd string, dst io.Writer) (*ExecResult, error) {
					return mgr.ExecCommandIO(ctx, cloud, cmd, nil, dst)
				}
			}
			for _, cause := range []error{errors.New("演练写入空间不足"), nil} {
				want := cause
				if cause == nil {
					want = io.ErrShortWrite
				}
				t.Run(want.Error(), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
					defer cancel()
					w := &interruptedDownload{left: (2 << 20) + 13, err: cause}
					start := time.Now()
					_, err := run(ctx, "stream", w)
					elapsed := time.Since(start)
					t.Logf("传输写入中断耗时 %s", elapsed)
					if ctx.Err() != nil || !errors.Is(err, want) || w.left != 0 {
						t.Errorf("应立即返回原始写入错误，错误 %v，超时 %v，剩余 %d", err, ctx.Err() != nil, w.left)
					}
					again, stop := context.WithTimeout(t.Context(), 2*time.Second)
					defer stop()
					out, e := run(again, "check", nil)
					mgr.mu.Lock()
					same := mgr.tunnels[opts.NodeID] == tun
					mgr.mu.Unlock()
					if e != nil || out == nil || out.Stdout != "ok" || out.ExitCode != 0 || !same {
						t.Errorf("文件写入错误影响了连接复用：%v", e)
					}
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			w := &interruptedDownload{left: size}
			out, err := run(ctx, "stream", w)
			if err != nil || out == nil || out.ExitCode != 0 || w.left != 0 || out.Stdout != "" {
				t.Errorf("正常流式接收未完整完成：%v", err)
			}
		})
	}
}
