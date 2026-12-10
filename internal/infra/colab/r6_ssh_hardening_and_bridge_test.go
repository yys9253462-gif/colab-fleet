// 本文件验证第 6 轮底层 SSH 通道与代理桥加固：
// 1）凭据变更触发 targetKey 轮换销毁旧隧道、闲置隧道定期回收（活跃转发不误杀）、握手监听外层 ctx 取消不卡死；
// 2）16 MiB 命令输出有界缓冲区防 OOM 与截断提示；
// 3）主机防云元数据/回环/混淆 IP/注入元字符、局域网私网放行、乱码与加密私钥精准中文拦截；
// 4）代理桥 writeErrorRecorder 剥离本地客户端读 RST 与真实上游写错误。
package colab

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestR6SSHHostUserPrivateKeySecurityValidation(t *testing.T) {
	// 1. 严拦云元数据、回环、未指定、链路本地、进制混淆与命令注入主机
	blockedHosts := []string{
		"169.254.169.254",
		"169.254.170.2",
		"100.100.100.200",
		"fd00:ec2::254",
		"metadata.google.internal",
		"metadata.goog",
		"127.0.0.1",
		"::1",
		"localhost",
		"sub.localhost",
		"0.0.0.0",
		"::",
		"fe80::1",
		"0x7f000001",
		"2130706433",
		"0177.0.0.1",
		"169.254.43518",
		"1.2.3.4;id",
		"1.2.3.4|whoami",
		"10.0.0.5 bad",
	}
	for _, h := range blockedHosts {
		if err := ValidateSSHHostStatic(h, false); err == nil {
			t.Fatalf("危险主机地址 %q 必须被 ValidateSSHHostStatic 拦截", h)
		}
	}

	// 2. 合法局域网私网显卡机与公网地址必须放行
	allowedHosts := []string{
		"10.0.0.8",
		"172.16.10.9",
		"192.168.1.99",
		"fd12:3456:789a::1",
		"203.0.113.10",
		"gpu-box.internal.lan",
	}
	for _, h := range allowedHosts {
		if err := ValidateSSHHostStatic(h, false); err != nil {
			t.Fatalf("合法局域网或公网主机 %q 被误拦: %v", h, err)
		}
	}

	// 3. 用户名注入与空白拦截
	for _, badUser := range []string{"", "root;whoami", "gpu ops", "a|b", "$(id)", "root\nid"} {
		if err := ValidateSSHUserStatic(badUser); err == nil {
			t.Fatalf("非法用户名 %q 必须被拦截", badUser)
		}
	}
	if err := ValidateSSHUserStatic("gpu_ops-01"); err != nil {
		t.Fatalf("合法用户名被误拦: %v", err)
	}

	// 4. 私钥校验：乱码拦截、加密私钥给清晰中文解密提示、无口令合法私钥放行
	if err := ValidateSSHPrivateKey("not-a-valid-pem-key-at-all"); err == nil {
		t.Fatal("纯乱码私钥必须被拦截")
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("FAKE-PASSPHRASE-TEST-ONLY"))
	if err != nil {
		t.Fatal(err)
	}
	encPEM := string(pem.EncodeToMemory(encBlock))
	if err := ValidateSSHPrivateKey(encPEM); err == nil || !strings.Contains(err.Error(), "带密码短语的加密私钥") {
		t.Fatalf("加密私钥必须返回清晰的密码短语中文拦截提示，实际: %v", err)
	}
	plainBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	plainPEM := string(pem.EncodeToMemory(plainBlock))
	if err := ValidateSSHPrivateKey(plainPEM); err != nil {
		t.Fatalf("合法无口令 Ed25519 私钥应通过校验，实际: %v", err)
	}
}

func TestR6BoundedOutput16MiBPreventsOOMAndMarksTruncation(t *testing.T) {
	// 1. 直接验证 limitedOutputBuffer 严控 16 MiB 上限并附截断提示
	buf := newLimitedOutputBuffer(maxTunnelExecOutputBytes)
	chunk := bytes.Repeat([]byte("A"), 1024*1024) // 1 MiB
	for i := 0; i < 18; i++ {
		n, err := buf.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("有界写入器超限后仍应返回完整写入字节避免远端 SIGPIPE，实际 n=%d err=%v", n, err)
		}
	}
	if !buf.Truncated() {
		t.Fatal("写入 18 MiB 后 Truncated() 必须为 true")
	}
	got := buf.String()
	if !strings.HasSuffix(got, tunnelOutputTruncatedNote) {
		t.Fatal("超限输出末尾缺少截断提示")
	}
	if len(got) != maxTunnelExecOutputBytes+len(tunnelOutputTruncatedNote) {
		t.Fatalf("截断后长度应严格等于 16MiB + 提示语，实际 len=%d", len(got))
	}

	// 2. 通过真实模拟 SSH 通道验证刷屏 17 MiB 输出被有界截断且正常返回退出码 0
	bigPayload := strings.Repeat("X", 17*1024*1024)
	srv := startFakeSSHTestServer(t, "gpuops", "FAKE-SSH-PASS-TEST-ONLY", nil, func(_ string) (string, int) {
		return bigPayload, 0
	})
	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	t.Cleanup(func() { mgr.CloseAll() })

	res, err := mgr.ExecCommandSSH(context.Background(), SSHDirectOptions{
		NodeID:     "node-oom-guard",
		Host:       srv.host,
		Port:       srv.port,
		User:       "gpuops",
		AuthType:   "password",
		Credential: "FAKE-SSH-PASS-TEST-ONLY",
	}, "spam")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("大输出命令应安全截断并返回 0，实际 res=%v err=%v", res, err)
	}
	if !strings.HasSuffix(res.Stdout, tunnelOutputTruncatedNote) {
		t.Fatalf("SSH 17MiB 输出未被有界截断，实际 len=%d", len(res.Stdout))
	}
	if len(res.Stdout) > maxTunnelExecOutputBytes+len(tunnelOutputTruncatedNote) {
		t.Fatalf("SSH 输出超出 16MiB 内存上限: len=%d", len(res.Stdout))
	}
}

func TestR6SSHCredentialRotationTargetKeyHandshakeCancelAndIdleReap(t *testing.T) {
	// 1. 凭据变更必须因 targetKey 含凭据摘要立即断开旧隧道，绝不复用旧认证通道
	srv := startFakeSSHTestServer(t, "gpuops", "FAKE-PASS-V1-TEST-ONLY", nil, func(cmd string) (string, int) {
		return "ok:" + cmd, 0
	})
	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	t.Cleanup(func() { mgr.CloseAll() })

	opts1 := SSHDirectOptions{
		NodeID:     "node-cred-rot",
		Host:       srv.host,
		Port:       srv.port,
		User:       "gpuops",
		AuthType:   "password",
		Credential: "FAKE-PASS-V1-TEST-ONLY",
	}
	if _, err := mgr.ExecCommandSSH(context.Background(), opts1, "id"); err != nil {
		t.Fatalf("初始认证执行失败: %v", err)
	}
	mgr.mu.Lock()
	oldTun := mgr.tunnels[opts1.NodeID]
	mgr.mu.Unlock()
	if oldTun == nil || !oldTun.isAlive() {
		t.Fatal("初始隧道应存活")
	}
	if strings.Contains(oldTun.targetKey, "FAKE-PASS-V1-TEST-ONLY") {
		t.Fatalf("targetKey 绝不能包含明文口令: %s", oldTun.targetKey)
	}

	// 换错误新口令再调：必须因 targetKey 变化关闭旧隧道并尝试重新认证失败（不能偷偷复用旧隧道成功！）
	opts2 := opts1
	opts2.Credential = "FAKE-PASS-V2-WRONG-TEST-ONLY"
	if _, err := mgr.ExecCommandSSH(context.Background(), opts2, "id"); err == nil {
		t.Fatal("更换口令后竟复用了旧隧道，未按凭据指纹重建连接")
	}
	if oldTun.isAlive() {
		t.Fatal("凭据变更后旧隧道未被立即关闭")
	}

	// 2. 验证闲置隧道定期回收（活跃转发不误杀，空闲超 TTL 精准关闭回收）
	if _, err := mgr.ExecCommandSSH(context.Background(), opts1, "id"); err != nil {
		t.Fatalf("重连失败: %v", err)
	}
	mgr.mu.Lock()
	tun := mgr.tunnels[opts1.NodeID]
	mgr.mu.Unlock()
	tun.adjustActiveForwards(1)
	if reaped := mgr.ReapIdle(time.Now().Add(30 * time.Minute)); reaped != 0 || !tun.isAlive() {
		t.Fatalf("存在活跃转发连接时不应误杀隧道: reaped=%d alive=%v", reaped, tun.isAlive())
	}
	tun.adjustActiveForwards(-1)
	if reaped := mgr.ReapIdle(time.Now().Add(30 * time.Minute)); reaped != 1 || tun.isAlive() {
		t.Fatalf("空闲超 15 分钟隧道必须被回收: reaped=%d alive=%v", reaped, tun.isAlive())
	}

	// 3. 验证 SSH 握手立即响应外层 ctx 取消（向不回 banner 的黑洞端口建连，250ms 取消必须在 1.5s 内返回）
	hangLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hangLn.Close()
	go func() {
		for {
			c, aErr := hangLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				time.Sleep(5 * time.Second)
			}(c)
		}
	}()
	hangPort := hangLn.Addr().(*net.TCPAddr).Port
	cancelCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = mgr.ProbeSSHReachable(cancelCtx, SSHDirectOptions{
		NodeID:           "node-hang",
		Host:             "127.0.0.1",
		Port:             hangPort,
		User:             "gpuops",
		AuthType:         "password",
		Credential:       "FAKE-PASS-TEST-ONLY",
		HandshakeTimeout: 10 * time.Second,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("黑洞握手端口应超时报错")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("SSH 握手未响应外层 250ms ctx 取消，竟耗时 %v", elapsed)
	}
}

type fakeWriteOnlyErrConn struct {
	net.Conn
	readErr  error
	writeErr error
}

func (c *fakeWriteOnlyErrConn) Read(_ []byte) (int, error) {
	if c.readErr != nil {
		return 0, c.readErr
	}
	time.Sleep(30 * time.Millisecond)
	return 0, io.EOF
}
func (c *fakeWriteOnlyErrConn) Write(p []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return len(p), nil
}
func (c *fakeWriteOnlyErrConn) Close() error                       { return nil }
func (c *fakeWriteOnlyErrConn) SetDeadline(_ time.Time) error      { return nil }
func (c *fakeWriteOnlyErrConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *fakeWriteOnlyErrConn) SetWriteDeadline(_ time.Time) error { return nil }

func TestR6CLIProxyBridgeWriteErrorRecorderIsolatesClientReadReset(t *testing.T) {
	// 验证 writeErrorRecorder 彻底剥离客户端强杀引起的读 RST 与真实上游写故障：
	// 客户端读返回 connection reset by peer 时，上游写并未报错，rec.writeErr 必须保持 nil。
	clientSide := &fakeWriteOnlyErrConn{readErr: errors.New("read tcp 127.0.0.1:12345: connection reset by peer")}
	upstreamSide := &fakeWriteOnlyErrConn{}
	rec := &writeErrorRecorder{dst: upstreamSide}
	_, copyErr := io.Copy(rec, clientSide)
	if copyErr == nil {
		t.Fatal("预期 io.Copy 返回客户端读 RST 错误")
	}
	if rec.writeErr != nil {
		t.Fatalf("客户端读 RST 绝不能污染上游 writeErr: %v", rec.writeErr)
	}

	// 反之若上游真实写报错，rec.writeErr 必须精确捕获该错误。
	upErr := errors.New("upstream proxy handshake refused")
	badUpstream := &fakeWriteOnlyErrConn{writeErr: upErr}
	rec2 := &writeErrorRecorder{dst: badUpstream}
	_, _ = io.Copy(rec2, strings.NewReader("CLIENT_HELLO"))
	if !errors.Is(rec2.writeErr, upErr) {
		t.Fatalf("真实上游写错误未被 writeErrorRecorder 捕获: got=%v", rec2.writeErr)
	}
}
