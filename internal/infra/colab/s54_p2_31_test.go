package colab

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// TestS54P231StopCancelHookImmediatelyAfterRun 验证 P2-31：
// 远端命令正常返回非零退出码后，sess.Run 一结束就必须立即摘除 AfterFunc 取消回调；
// 即使在随后拷贝输出缓冲期间上下文取消或超时，也绝不得篡改原退出码或误报超时。
func TestS54P231StopCancelHookImmediatelyAfterRun(t *testing.T) {
	for _, useDeadline := range []bool{false, true} {
		name := "拷贝输出期间上下文取消"
		if useDeadline {
			name = "拷贝输出期间上下文超时"
		}
		t.Run(name, func(t *testing.T) {
			secret := rand.Text()
			server := startFakeSSHTestServer(t, "fixture", secret, nil, nil)
			mgr := NewTunnelManager()
			mgr.SetAllowLoopbackSSHForTest(true)
			defer mgr.CloseAll()

			direct := SSHDirectOptions{
				NodeID:     "s54-p2-31",
				Host:       server.host,
				Port:       server.port,
				User:       "fixture",
				AuthType:   "password",
				Credential: secret,
			}
			if _, err := mgr.ExecCommandSSH(t.Context(), direct, "ready"); err != nil {
				t.Fatal("建立本机模拟连接失败:", err)
			}

			var extraSignals atomic.Int32
			server.nextSession <- func(newCh ssh.NewChannel) {
				ch, requests, err := newCh.Accept()
				if err != nil {
					return
				}
				defer ch.Close()
				for req := range requests {
					switch req.Type {
					case "exec":
						_ = req.Reply(true, nil)
						_, _ = ch.Write([]byte("partial output\n"))
						var status [4]byte
						binary.BigEndian.PutUint32(status[:], 7)
						_, _ = ch.SendRequest("exit-status", false, status[:])
						_ = ch.CloseWrite()
						return
					case "signal":
						extraSignals.Add(1)
					default:
						if req.WantReply {
							_ = req.Reply(false, nil)
						}
					}
				}
			}

			var ctx context.Context
			var cancel context.CancelFunc
			if useDeadline {
				// 为高负载并发构建与 -race 留足单次命令收口余量，确保超时稳定落在 sess.Run 返回后的拷贝窗口。
				ctx, cancel = context.WithTimeout(t.Context(), 600*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(t.Context())
			}
			defer cancel()

			prevHook := afterCommandSessionRun
			afterCommandSessionRun = func() {
				if useDeadline {
					<-ctx.Done()
				} else {
					cancel()
					// 等待外层另一个测试侧 AfterFunc 运行完，确保若生产回调未被摘除则必然已经置位 killed。
					done := make(chan struct{})
					context.AfterFunc(ctx, func() { close(done) })
					<-done
				}
			}
			defer func() { afterCommandSessionRun = prevHook }()

			res, err := mgr.ExecCommandSSH(ctx, direct, "exit-7")
			if err != nil || res == nil || res.ExitCode != 7 {
				exitCode := 0
				if res != nil {
					exitCode = res.ExitCode
				}
				t.Fatalf("已正常结束的非零退出命令被滞后取消回调篡改：err=%v exit=%d", err, exitCode)
			}
			if extraSignals.Load() != 0 {
				t.Fatalf("命令结束后不得向会话补发强杀信号，实际次数=%d", extraSignals.Load())
			}
		})
	}
}
