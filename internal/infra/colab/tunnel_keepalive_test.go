// 本文件验证 BUG-V2-04（SSH Keepalive 25 秒心跳与半开死链自动断连零泄漏）、BUG-V2-05（自有 SSH 密码/私钥直连与端口转发）与远端显卡遥测解析器。
package colab

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type fakeSSHTestServer struct {
	addr           string
	host           string
	port           int
	hangKeepAlive  atomic.Bool
	keepAliveCount atomic.Int32
	listener       net.Listener
	nextSession    chan func(ssh.NewChannel)
}

func startFakeSSHTestServer(
	t *testing.T,
	expectUser string,
	expectPass string,
	authorizedPub ssh.PublicKey,
	onExec func(cmd string) (string, int),
) *fakeSSHTestServer {
	t.Helper()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试主机密钥失败: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("构造测试主机签名器失败: %v", err)
	}

	srv := &fakeSSHTestServer{nextSession: make(chan func(ssh.NewChannel), 1)}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == expectUser && expectPass != "" && string(pass) == expectPass {
				return &ssh.Permissions{}, nil
			}
			return nil, io.EOF
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == expectUser && authorizedPub != nil && string(key.Marshal()) == string(authorizedPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, io.EOF
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听测试 SSH 端口失败: %v", err)
	}
	srv.listener = ln
	srv.addr = ln.Addr().String()
	tcpAddr := ln.Addr().(*net.TCPAddr)
	srv.host = tcpAddr.IP.String()
	srv.port = tcpAddr.Port
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			rawConn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go srv.handleConn(rawConn, cfg, onExec)
		}
	}()
	return srv
}

func (s *fakeSSHTestServer) handleConn(rawConn net.Conn, cfg *ssh.ServerConfig, onExec func(cmd string) (string, int)) {
	defer rawConn.Close()
	sConn, chans, reqs, err := ssh.NewServerConn(rawConn, cfg)
	if err != nil {
		return
	}
	defer sConn.Close()

	go func() {
		for req := range reqs {
			if req.Type == sshKeepAliveRequestName {
				s.keepAliveCount.Add(1)
				if s.hangKeepAlive.Load() {
					// 刻意不调用 req.Reply，模拟网络半开死链挂起
					continue
				}
				_ = req.Reply(true, nil)
				continue
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for newCh := range chans {
		switch newCh.ChannelType() {
		case "session":
			select {
			case handle := <-s.nextSession:
				go handle(newCh)
				continue
			default:
			}
			ch, requests, err := newCh.Accept()
			if err != nil {
				continue
			}
			go handleFakeExecSession(ch, requests, onExec)
		case "direct-tcpip":
			handleFakeDirectTCPIP(newCh)
		default:
			_ = newCh.Reject(ssh.UnknownChannelType, "不支持的测试通道类型")
		}
	}
}

func handleFakeExecSession(ch ssh.Channel, requests <-chan *ssh.Request, onExec func(cmd string) (string, int)) {
	defer ch.Close()
	for req := range requests {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		var payload struct {
			Command string
		}
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			_ = req.Reply(false, nil)
			continue
		}
		_ = req.Reply(true, nil)
		out, code := "ok\n", 0
		if onExec != nil {
			out, code = onExec(payload.Command)
		}
		_, _ = io.WriteString(ch, out)
		var statusBuf [4]byte
		binary.BigEndian.PutUint32(statusBuf[:], uint32(code))
		_, _ = ch.SendRequest("exit-status", false, statusBuf[:])
		return
	}
}

func handleFakeDirectTCPIP(newCh ssh.NewChannel) {
	var p struct {
		DestAddr   string
		DestPort   uint32
		OriginAddr string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(newCh.ExtraData(), &p); err != nil {
		_ = newCh.Reject(ssh.ConnectionFailed, "解析转发目标失败")
		return
	}
	target := net.JoinHostPort(p.DestAddr, itoa(int(p.DestPort)))
	remote, err := net.DialTimeout("tcp", target, 2*time.Second)
	if err != nil {
		_ = newCh.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := newCh.Accept()
	if err != nil {
		_ = remote.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	go func() {
		defer ch.Close()
		defer remote.Close()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = io.Copy(ch, remote) }()
		go func() { defer wg.Done(); _, _ = io.Copy(remote, ch) }()
		wg.Wait()
	}()
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for v > 0 {
		i--
		digits[i] = byte('0' + v%10)
		v /= 10
	}
	return string(digits[i:])
}

func TestTunnelKeepAliveAliveAndDeadDisconnect(t *testing.T) {
	srv := startFakeSSHTestServer(t, "gpuops", "FAKE-SSH-PASS-TEST-ONLY", nil, func(cmd string) (string, int) {
		return "echo:" + cmd, 0
	})
	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	t.Cleanup(func() { mgr.CloseAll() })

	opts := SSHDirectOptions{
		NodeID:               "node-ka-test",
		Host:                 srv.host,
		Port:                 srv.port,
		User:                 "gpuops",
		AuthType:             "password",
		Credential:           "FAKE-SSH-PASS-TEST-ONLY",
		HandshakeTimeout:     3 * time.Second,
		KeepAliveInterval:    40 * time.Millisecond,
		KeepAliveTimeout:     30 * time.Millisecond,
		KeepAliveMaxFailures: 2,
	}

	res, err := mgr.ExecCommandSSH(context.Background(), opts, "uname -a")
	if err != nil || res.ExitCode != 0 || res.Stdout != "echo:uname -a" {
		t.Fatalf("首次 SSH 执行失败: res=%+v err=%v", res, err)
	}

	mgr.mu.Lock()
	tun := mgr.tunnels[opts.NodeID]
	mgr.mu.Unlock()
	if tun == nil || !tun.isAlive() {
		t.Fatalf("建连后隧道应处于存活状态")
	}

	// 正常响应 keepalive 至少 3 个周期后隧道应保持健康存活
	time.Sleep(150 * time.Millisecond)
	if !tun.isAlive() {
		t.Fatalf("正常响应 keepalive 期间隧道不应被误关闭")
	}
	if srv.keepAliveCount.Load() < 2 {
		t.Fatalf("预期至少收到 2 次 keepalive@openssh.com 探针，实际 %d", srv.keepAliveCount.Load())
	}

	// 切换为挂起模式模拟半开死链，连续 2 次超时后隧道必须主动断开
	srv.hangKeepAlive.Store(true)
	select {
	case <-tun.closed:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("半开死链连续超时后隧道未主动关闭（BUG-V2-04 防线未生效）")
	}
	if tun.isAlive() {
		t.Fatalf("隧道关闭后 isAlive 应返回 false")
	}

	// 恢复响应后再次执行命令应自动重建并成功返回
	srv.hangKeepAlive.Store(false)
	res2, err2 := mgr.ExecCommandSSH(context.Background(), opts, "nvidia-smi")
	if err2 != nil || res2.Stdout != "echo:nvidia-smi" {
		t.Fatalf("死链关闭后自动重建执行失败: res=%+v err=%v", res2, err2)
	}
}

func TestDirectSSHExecKeyAuthForwardAndRejections(t *testing.T) {
	// 动态临时生成 Ed25519 PEM 私钥（绝不硬编码真实密钥）
	pubRaw, privRaw, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成临时密钥失败: %v", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(privRaw)
	if err != nil {
		t.Fatalf("编码私钥失败: %v", err)
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	sshPub, err := ssh.NewPublicKey(pubRaw)
	if err != nil {
		t.Fatalf("转换公钥失败: %v", err)
	}

	// 模拟远端模型 HTTP 服务
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"path":"`+r.URL.Path+`"}`)
	}))
	defer modelSrv.Close()
	modelPort := modelSrv.Listener.Addr().(*net.TCPAddr).Port

	srv := startFakeSSHTestServer(t, "root", "FAKE-SSH-ROOT-PASS-TEST-ONLY", sshPub, func(cmd string) (string, int) {
		if strings.Contains(cmd, "exit 7") {
			return "bad-exit", 7
		}
		return "ok:" + cmd, 0
	})
	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	t.Cleanup(func() { mgr.CloseAll() })

	// 1. 私钥认证执行命令 + 非零退出码透传
	keyOpts := SSHDirectOptions{
		NodeID:     "node-ssh-key",
		Host:       srv.host,
		Port:       srv.port,
		User:       "root",
		AuthType:   "key",
		Credential: privPEM,
	}
	out1, err := mgr.ExecCommandSSH(context.Background(), keyOpts, "echo hello")
	if err != nil || out1.ExitCode != 0 || out1.Stdout != "ok:echo hello" {
		t.Fatalf("私钥认证执行失败: out=%+v err=%v", out1, err)
	}
	out2, err := mgr.ExecCommandSSH(context.Background(), keyOpts, "exit 7")
	if err != nil || out2.ExitCode != 7 || out2.Stdout != "bad-exit" {
		t.Fatalf("非零退出码透传失败: out=%+v err=%v", out2, err)
	}

	// 2. 端口转发至本机回环并真实请求远端模型服务
	localURL, err := mgr.EnsureForwardSSH(context.Background(), keyOpts, modelPort)
	if err != nil || !strings.HasPrefix(localURL, "http://127.0.0.1:") {
		t.Fatalf("SSH 端口转发失败: url=%s err=%v", localURL, err)
	}
	resp, err := http.Get(localURL + "/v1/models")
	if err != nil {
		t.Fatalf("请求 SSH 转发本地地址失败: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(bodyBytes), `"/v1/models"`) {
		t.Fatalf("经 SSH 转发响应不符预期: status=%d body=%s", resp.StatusCode, string(bodyBytes))
	}

	// 3. 反向拦截：错误口令、畸形私钥、非法端口
	badPassOpts := keyOpts
	badPassOpts.NodeID = "node-ssh-badpass"
	badPassOpts.AuthType = "password"
	badPassOpts.Credential = "FAKE-WRONG-PASS-TEST-ONLY"
	if _, err := mgr.ExecCommandSSH(context.Background(), badPassOpts, "id"); err == nil {
		t.Fatalf("错误口令必须认证失败并报错")
	}

	badKeyOpts := keyOpts
	badKeyOpts.NodeID = "node-ssh-badkey"
	badKeyOpts.Credential = "NOT-A-VALID-PEM-TEST-ONLY"
	if _, err := mgr.ExecCommandSSH(context.Background(), badKeyOpts, "id"); err == nil {
		t.Fatalf("畸形 PEM 私钥必须被拒绝")
	}

	if _, err := mgr.EnsureForwardSSH(context.Background(), keyOpts, 70000); err == nil {
		t.Fatalf("越界远端端口 70000 必须被拒绝")
	}
}

func TestParseTelemetryProbeOutput(t *testing.T) {
	sample := strings.Join([]string{
		"24576, 6144, 67, 63",
		"__NEXUS_DISK__",
		"Filesystem     1G-blocks  Used Available Use% Mounted on",
		"/dev/sda1           236G   42G      194G  18% /content",
	}, "\n")
	tel := ParseTelemetryProbeOutput(sample)
	if tel == nil {
		t.Fatalf("合法探针输出不应返回 nil")
	}
	if tel.VRAMTotalGB != 24 || tel.VRAMUsedGB != 6 || tel.GPUUtilPercent != 67 {
		t.Fatalf("显存或利用率解析不准确: %+v", tel)
	}
	if tel.GPUTemperatureC == nil || *tel.GPUTemperatureC != 63 {
		t.Fatalf("温度解析不准确: %+v", tel.GPUTemperatureC)
	}
	if tel.DiskTotalGB != 236 || tel.DiskUsedGB != 42 {
		t.Fatalf("磁盘解析不准确: %+v", tel)
	}

	// 反向验证：空输出、垃圾文本与全 N/A 均安全返回 nil
	for _, bad := range []string{"", "   \n ", "command not found", "N/A, [N/A], N/A, N/A\n__NEXUS_DISK__\n"} {
		if got := ParseTelemetryProbeOutput(bad); got != nil {
			t.Fatalf("非法探针输出 %q 应返回 nil，实际 %+v", bad, got)
		}
	}
}
