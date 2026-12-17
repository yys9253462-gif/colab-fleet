package colab

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type failingStreamReader struct {
	prefix []byte
	sent   bool
	err    error
}

func (r *failingStreamReader) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		n := copy(p, r.prefix)
		r.prefix = r.prefix[n:]
		if len(r.prefix) == 0 {
			r.sent = true
		}
		return n, nil
	}
	return 0, r.err
}

// TestS54S53P216StdinFailureAbortsSessionWithoutCleanEOFAndPreservesError 验证 S53-P2-16：
// 远端命令流式标准输入读取中途报错时：
// 1）必须立即发送强杀信号并关闭会话，防止远端收到正常通道 EOF 将残缺文件落盘；
// 2）即使远端返回零或非零退出码，也必须返回最初的本地读取错误；
// 3）共享持久隧道不受单次输入读取失败影响，仍可继续复用。
func TestS54S53P216StdinFailureAbortsSessionWithoutCleanEOFAndPreservesError(t *testing.T) {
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
				NodeID:     "s54-stdin-" + kind,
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

			execIO := func(ctx context.Context, cmd string, stdin io.Reader) (*ExecResult, error) {
				return mgr.ExecCommandSSHIO(ctx, opts, cmd, stdin, nil)
			}
			if kind == "云卡隧道" {
				cloud := TunnelConnectOptions{NodeID: opts.NodeID, ProxyURL: "http://127.0.0.1:1", ProxyToken: secret}
				mgr.mu.Lock()
				tun.targetKey = tunnelTargetKey(cloud)
				mgr.mu.Unlock()
				execIO = func(ctx context.Context, cmd string, stdin io.Reader) (*ExecResult, error) {
					return mgr.ExecCommandIO(ctx, cloud, cmd, stdin, nil)
				}
			}

			for _, remoteExit := range []uint32{0, 1} {
				caseName := "远端收到EOF后落盘零退出"
				if remoteExit != 0 {
					caseName = "远端校验失败返回非零退出码"
				}
				t.Run(caseName, func(t *testing.T) {
					var gotSignal atomic.Bool
					var committedPartial atomic.Bool
					handlerDone := make(chan struct{})

					server.nextSession <- func(newCh ssh.NewChannel) {
						defer close(handlerDone)
						ch, requests, err := newCh.Accept()
						if err != nil {
							return
						}
						defer ch.Close()
						sigDone := make(chan struct{})
						go func() {
							defer close(sigDone)
							for req := range requests {
								switch req.Type {
								case "exec":
									_ = req.Reply(true, nil)
								case "signal":
									gotSignal.Store(true)
									if req.WantReply {
										_ = req.Reply(true, nil)
									}
									// 模拟远端被 SIGKILL 终止，不再落盘。
									_ = ch.Close()
									return
								default:
									if req.WantReply {
										_ = req.Reply(false, nil)
									}
								}
							}
						}()

						// 模拟远端 cat > tmp && mv tmp target：读到 EOF 时视是否被 SIGKILL 决定是否落盘。
						_, _ = io.ReadAll(ch)
						// 给信号请求一个极小送达余量，确认不是正常 EOF 落盘。
						select {
						case <-sigDone:
						case <-time.After(80 * time.Millisecond):
						}
						if !gotSignal.Load() {
							committedPartial.Store(true)
							var status [4]byte
							binary.BigEndian.PutUint32(status[:], remoteExit)
							_, _ = ch.SendRequest("exit-status", false, status[:])
						}
					}

					diskErr := errors.New("模拟宿主机本地文件读取故障")
					reader := &failingStreamReader{
						prefix: bytes.Repeat([]byte("chunk-"), 2048),
						err:    diskErr,
					}
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					res, err := execIO(ctx, "upload-atomic", reader)
					if !errors.Is(err, diskErr) {
						exitCode := 0
						if res != nil {
							exitCode = res.ExitCode
						}
						t.Fatalf("应返回本地原始读取错误 %v，实际 err=%v exit=%d", diskErr, err, exitCode)
					}
					// 等待服务端会话处理协程完整消费完已入队的 signal 请求后再断言，消除客户端先收到 CHANNEL_CLOSE 回包导致的跨核调度竞态。
					select {
					case <-handlerDone:
					case <-time.After(3 * time.Second):
						t.Fatal("等待服务端会话处理结束超时")
					}
					if committedPartial.Load() || !gotSignal.Load() {
						t.Fatalf("本地输入读错时必须强杀会话禁止正常 EOF 落盘：gotSignal=%v committedPartial=%v", gotSignal.Load(), committedPartial.Load())
					}

					// 共享持久隧道应保持可复用。
					checkRes, checkErr := execIO(t.Context(), "check", nil)
					mgr.mu.Lock()
					sameTunnel := mgr.tunnels[opts.NodeID] == tun
					mgr.mu.Unlock()
					if checkErr != nil || checkRes == nil || checkRes.Stdout != "ok" || checkRes.ExitCode != 0 || !sameTunnel {
						t.Fatalf("输入流读错不应破坏共享隧道复用：err=%v same=%v", checkErr, sameTunnel)
					}
				})
			}

			// 对照正例：完整标准输入应正常送达远端并零退出。
			t.Run("正常输入流完整送达", func(t *testing.T) {
				payload := bytes.Repeat([]byte("valid-data-"), 512)
				receivedCh := make(chan []byte, 1)
				server.nextSession <- func(newCh ssh.NewChannel) {
					ch, requests, err := newCh.Accept()
					if err != nil {
						receivedCh <- nil
						return
					}
					defer ch.Close()
					go func() {
						for req := range requests {
							if req.Type == "exec" {
								_ = req.Reply(true, nil)
							} else if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}()
					got, _ := io.ReadAll(ch)
					receivedCh <- got
					var status [4]byte
					_, _ = ch.SendRequest("exit-status", false, status[:])
				}
				res, err := execIO(t.Context(), "upload-ok", bytes.NewReader(payload))
				select {
				case received := <-receivedCh:
					if err != nil || res == nil || res.ExitCode != 0 || !bytes.Equal(received, payload) {
						t.Fatalf("正常输入流应完整送达：err=%v exit=%v len=%d/%d", err, res, len(received), len(payload))
					}
				case <-time.After(3 * time.Second):
					t.Fatal("等待服务端回传完整输入数据超时")
				}
			})
		})
	}
}
