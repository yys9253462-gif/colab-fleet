package colab

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type failingStreamWriter struct {
	err     error
	onWrite func()
}

func (w *failingStreamWriter) Write(_ []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite()
	}
	return 0, w.err
}

// TestS55M1004StdoutWriteErrorAbortsViaAbortOnceWithSIGKILL 验证 M10-04：
// 流式命令输出（stdout != nil）写入报错时，commandOutput 必须经由共享 abortOnce 串行先发 SIGKILL 再关闭会话：
// 1）纯输出写错（无上下文取消）也能向远端发送 SIGKILL 及时强杀计算态或屏蔽 SIGPIPE 的远端进程；
// 2）输出写错与上下文取消并发时，不会由裸 session.Close() 抢跑压掉 SIGKILL；
// 3）始终保留最初的本地输出写错，且共享持久隧道不受影响仍可复用。
func TestS55M1004StdoutWriteErrorAbortsViaAbortOnceWithSIGKILL(t *testing.T) {
	for _, kind := range []string{"自有主机", "云卡隧道"} {
		t.Run(kind, func(t *testing.T) {
			secret := rand.Text()
			server := startFakeSSHTestServer(t, "fixture", secret, nil, func(cmd string) (string, int) {
				return "ok", 0
			})
			mgr := NewTunnelManager()
			mgr.SetAllowLoopbackSSHForTest(true)
			defer mgr.CloseAll()

			opts := SSHDirectOptions{
				NodeID:     "s55-stdout-" + kind,
				Host:       server.host,
				Port:       server.port,
				User:       "fixture",
				AuthType:   "password",
				Credential: secret,
			}
			if _, err := mgr.ExecCommandSSH(t.Context(), opts, "setup"); err != nil {
				t.Fatal(err)
			}
			mgr.mu.Lock()
			tun := mgr.tunnels[opts.NodeID]
			mgr.mu.Unlock()

			execOut := func(ctx context.Context, cmd string, stdout io.Writer) (*ExecResult, error) {
				return mgr.ExecCommandSSHIO(ctx, opts, cmd, nil, stdout)
			}
			if kind == "云卡隧道" {
				cloud := TunnelConnectOptions{NodeID: opts.NodeID, ProxyURL: "http://127.0.0.1:1", ProxyToken: secret}
				mgr.mu.Lock()
				tun.targetKey = tunnelTargetKey(cloud)
				mgr.mu.Unlock()
				execOut = func(ctx context.Context, cmd string, stdout io.Writer) (*ExecResult, error) {
					return mgr.ExecCommandIO(ctx, cloud, cmd, nil, stdout)
				}
			}

			for _, alsoCancel := range []bool{false, true} {
				caseName := "纯输出写错须发SIGKILL"
				if alsoCancel {
					caseName = "输出写错与取消并发不压掉SIGKILL"
				}
				t.Run(caseName, func(t *testing.T) {
					var gotSignal atomic.Bool
					handlerDone := make(chan struct{})

					server.nextSession <- func(newCh ssh.NewChannel) {
						defer close(handlerDone)
						ch, requests, err := newCh.Accept()
						if err != nil {
							return
						}
						defer ch.Close()

						execStarted := make(chan struct{})
						sigDone := make(chan struct{})
						go func() {
							defer close(sigDone)
							for req := range requests {
								switch req.Type {
								case "exec":
									_ = req.Reply(true, nil)
									close(execStarted)
								case "signal":
									gotSignal.Store(true)
									if req.WantReply {
										_ = req.Reply(true, nil)
									}
									_ = ch.Close()
									return
								default:
									if req.WantReply {
										_ = req.Reply(false, nil)
									}
								}
							}
						}()

						<-execStarted
						// 模拟远端持续流式下载输出；若远端屏蔽 SIGPIPE，仅靠本地 Close 无法收到 signal。
						_, _ = ch.Write([]byte("stream-chunk-1\n"))
						// 等客户端收到输出并触发中止（带 signal 或直接关闭通道），并确保 requests 协程完整处理完 signal 再返回。
						buf := make([]byte, 16)
						_, _ = ch.Read(buf)
						select {
						case <-sigDone:
						case <-time.After(2 * time.Second):
						}
					}

					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					writeErr := errors.New("模拟下游连接断开写输出失败")
					writer := &failingStreamWriter{err: writeErr}
					if alsoCancel {
						writer.onWrite = cancel
					}

					_, err := execOut(ctx, "download-stream", writer)
					if !errors.Is(err, writeErr) {
						t.Fatalf("应返回最初的本地输出写错 %v，实际：%v", writeErr, err)
					}
					select {
					case <-handlerDone:
					case <-time.After(3 * time.Second):
						t.Fatal("等待服务端会话处理协程结束超时")
					}
					if !gotSignal.Load() {
						t.Fatalf("流式输出写错时必须经 abortOnce 向远端发送 SIGKILL，实际 gotSignal=%v", gotSignal.Load())
					}

					// 共享持久隧道仍须保持健康可复用。
					checkRes, checkErr := execOut(t.Context(), "check", nil)
					mgr.mu.Lock()
					sameTunnel := mgr.tunnels[opts.NodeID] == tun
					mgr.mu.Unlock()
					if checkErr != nil || checkRes == nil || checkRes.Stdout != "ok" || !sameTunnel {
						t.Fatalf("输出流写错不应破坏共享隧道复用：err=%v same=%v", checkErr, sameTunnel)
					}
				})
			}
		})
	}
}
