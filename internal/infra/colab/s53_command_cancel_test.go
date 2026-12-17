package colab

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// S53 P1-19：本地超时或取消触发强杀后，远端先回传退出码 137 也必须保留超时/取消错误。
func TestS53P1_19ExecKeepsContextErrorWhenKilledExitArrivesFirst(t *testing.T) {
	for _, deadline := range []bool{true, false} {
		name := "取消"
		if deadline {
			name = "超时"
		}
		t.Run(name, func(t *testing.T) {
			secret := rand.Text()
			server := startFakeSSHTestServer(t, "fixture", secret, nil, nil)
			mgr := NewTunnelManager()
			mgr.SetAllowLoopbackSSHForTest(true)
			defer mgr.CloseAll()
			direct := SSHDirectOptions{NodeID: "s53-kill", Host: server.host, Port: server.port, User: "fixture", AuthType: "password", Credential: secret}
			if _, err := mgr.ExecCommandSSH(t.Context(), direct, "ready"); err != nil {
				t.Fatal("建立本机模拟连接失败", err)
			}
			started := make(chan struct{})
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
						close(started)
					case "signal":
						// 与 OpenSSH 一致：处理强杀信号后先回传退出状态。
						var status [4]byte
						binary.BigEndian.PutUint32(status[:], 137)
						_, _ = ch.SendRequest("exit-status", false, status[:])
						return
					default:
						if req.WantReply {
							_ = req.Reply(false, nil)
						}
					}
				}
			}
			var ctx context.Context
			var cancel context.CancelFunc
			want := context.Canceled
			if deadline {
				ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
				want = context.DeadlineExceeded
			} else {
				ctx, cancel = context.WithCancel(t.Context())
				go func() {
					select {
					case <-started:
						cancel()
					case <-time.After(3 * time.Second):
					}
				}()
			}
			defer cancel()
			result, err := mgr.ExecCommandSSH(ctx, direct, "sleep 60")
			if !errors.Is(err, want) {
				code := 0
				if result != nil {
					code = result.ExitCode
				}
				t.Fatalf("应返回 %v，实际 err=%v exit=%d", want, err, code)
			}
			if result != nil && result.ExitCode != -1 {
				t.Fatalf("被本地强杀的命令退出码应为 -1，实际 %d", result.ExitCode)
			}
		})
	}
}
