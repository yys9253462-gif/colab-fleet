package colab

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// TestS65_P1_020_BridgeDuplexSSHChanConnHalfCloseNoLeak 验证 P1-020（A8-01）：
// 在真实 golang.org/x/crypto/ssh 隧道通道（*ssh.chanConn，其 SetReadDeadline 恒返回不支持）上，
// 本地客户端半关闭 EOF 后若远端服务不关闭通道，bridgeDuplex 必须在 tunnelBridgeHalfCloseGrace 到期后及时收敛，
// 绝不可永久阻塞泄漏协程、套接字与 SSH 通道。
func TestS65_P1_020_BridgeDuplexSSHChanConnHalfCloseNoLeak(t *testing.T) {
	prevGrace := tunnelBridgeHalfCloseGrace
	tunnelBridgeHalfCloseGrace = 80 * time.Millisecond
	t.Cleanup(func() { tunnelBridgeHalfCloseGrace = prevGrace })

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	holdOpen := make(chan struct{})
	defer close(holdOpen)

	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		sConn, chans, reqs, hErr := ssh.NewServerConn(conn, srvCfg)
		if hErr != nil {
			return
		}
		defer sConn.Close()
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			if nc.ChannelType() != "direct-tcpip" {
				_ = nc.Reject(ssh.UnknownChannelType, "only direct-tcpip")
				continue
			}
			ch, chReqs, accErr := nc.Accept()
			if accErr != nil {
				continue
			}
			go ssh.DiscardRequests(chReqs)
			go func() {
				// 读完客户端半关闭 EOF，但模拟远端慢推理/挂死服务绝不主动关闭反向流
				_, _ = io.Copy(io.Discard, ch)
				<-holdOpen
				_ = ch.Close()
			}()
		}
	}()

	sshClient, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sshClient.Close()

	remoteConn, err := sshClient.Dial("tcp", "127.0.0.1:8000")
	if err != nil {
		t.Fatal(err)
	}
	defer remoteConn.Close()

	localClient, localServer := net.Pipe()
	defer localClient.Close()
	defer localServer.Close()

	done := make(chan struct{})
	go func() {
		bridgeDuplex(localServer, remoteConn)
		close(done)
	}()

	// 客户端写完数据并立刻关闭本地连接触发半关闭 EOF
	_, _ = localClient.Write([]byte("ping"))
	_ = localClient.Close()

	select {
	case <-done:
	case <-time.After(600 * time.Millisecond):
		// 强制解除模拟服务阻塞以便测试安全收尾不发生清理竞态
		_ = remoteConn.Close()
		_ = localServer.Close()
		<-done
		t.Fatal("P1-020 复现：*ssh.chanConn 不支持 SetReadDeadline，半关闭宽限期满后 bridgeDuplex 仍永久阻塞！")
	}
}

// TestS65_P1_022_OpenCommandSessionEnforcesCapWithCallerDeadline 验证 P1-022（A8-04）：
// 当调用方上下文已携带较长截止时间（如 30 秒/30 分钟部署或训练命令）时，
// openCommandSession 仍必须施加 defaultOpenCommandSessionTimeout 上限，
// 使半开死链能快速超时触发隧道重建而不全程霸占节点锁阻塞网关转发。
func TestS65_P1_022_OpenCommandSessionEnforcesCapWithCallerDeadline(t *testing.T) {
	prevOpen := defaultOpenCommandSessionTimeout
	defaultOpenCommandSessionTimeout = 120 * time.Millisecond
	t.Cleanup(func() { defaultOpenCommandSessionTimeout = prevOpen })

	secret := rand.Text()
	server := startFakeSSHTestServer(t, "fixture", secret, nil, nil)
	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	defer mgr.CloseAll()

	direct := SSHDirectOptions{NodeID: "node-p1022", Host: server.host, Port: server.port, User: "fixture", AuthType: "password", Credential: secret}
	if _, err := mgr.ExecCommandSSH(t.Context(), direct, "ready"); err != nil {
		t.Fatal(err)
	}

	// 扣住下一次新建 session 通道回复，模拟隧道半开死链
	stalled := make(chan ssh.NewChannel, 1)
	server.nextSession <- func(ch ssh.NewChannel) { stalled <- ch }

	longCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	res, err := mgr.ExecCommandSSH(longCtx, direct, "after-rebuild")
	elapsed := time.Since(start)
	if err != nil || res == nil || res.Stdout != "ok\n" {
		t.Fatalf("期望在 120ms 建会话超时后自动重建隧道并成功执行：res=%+v err=%v elapsed=%v", res, err, elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("P1-022 复现：调用方带长 deadline 时跳过了 120ms 建会话上限，阻塞 %v", elapsed)
	}
}

// blackholeConn 在进入黑洞状态后模拟远端 TCP 路由静默丢包：写操作假成功丢弃，读操作阻塞直至连接显式关闭。
type blackholeConn struct {
	net.Conn
	blackhole atomic.Bool
	unblock   chan struct{}
	once      sync.Once
}

func (c *blackholeConn) Read(p []byte) (int, error) {
	if c.blackhole.Load() {
		<-c.unblock
		return 0, io.EOF
	}
	return c.Conn.Read(p)
}

func (c *blackholeConn) Write(p []byte) (int, error) {
	if c.blackhole.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *blackholeConn) Close() error {
	c.once.Do(func() { close(c.unblock) })
	return c.Conn.Close()
}

// TestS65_P1_023_RunCommandSessionUnblocksOnDeadSSHTunnelCancel 验证 P1-023（A8-05）：
// 隧道进入真实半开死链（接受 exec 后底层网络静默黑洞，不再回传 exit-status 也不回复 SSH_MSG_CHANNEL_CLOSE）时，
// 短超时命令（如 8 秒保活遥测）在 ctx 超时取消后必须在有界宽限内返回，绝不可硬卡至底层 keepalive 断链。
func TestS65_P1_023_RunCommandSessionUnblocksOnDeadSSHTunnelCancel(t *testing.T) {
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	cRaw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	sRaw, err := ln.Accept()
	if err != nil {
		_ = cRaw.Close()
		t.Fatal(err)
	}
	cConn := &blackholeConn{Conn: cRaw, unblock: make(chan struct{})}
	sConnWrap := &blackholeConn{Conn: sRaw, unblock: make(chan struct{})}
	t.Cleanup(func() {
		_ = cConn.Close()
		_ = sConnWrap.Close()
	})

	execStarted := make(chan struct{})
	go func() {
		sConn, chans, reqs, hErr := ssh.NewServerConn(sConnWrap, srvCfg)
		if hErr != nil {
			return
		}
		defer sConn.Close()
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			ch, chReqs, accErr := nc.Accept()
			if accErr != nil {
				continue
			}
			go func() {
				for req := range chReqs {
					if req.Type == "exec" {
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
						// 模拟半开死链：exec 确认发出后瞬间双端掉包黑洞，不再收到任何 CLOSE/exit-status
						time.Sleep(15 * time.Millisecond)
						cConn.blackhole.Store(true)
						sConnWrap.blackhole.Store(true)
						close(execStarted)
						<-sConnWrap.unblock
						_ = ch.Close()
						return
					}
					if req.WantReply {
						_ = req.Reply(false, nil)
					}
				}
			}()
		}
	}()

	sshConn, chans, reqs, err := ssh.NewClientConn(cConn, "127.0.0.1:22", &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	sshClient := ssh.NewClient(sshConn, chans, reqs)
	defer sshClient.Close()

	sess, err := sshClient.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	tun := &nodeTunnel{sshClient: sshClient}
	tun.adjustActiveChannels(1)

	shortCtx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	doneRun := make(chan error, 1)
	start := time.Now()
	go func() {
		_, runErr := runCommandSession(shortCtx, tun, sess, "test-node", "sleep 100", nil, nil)
		doneRun <- runErr
	}()

	select {
	case <-execStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("服务端未收到 exec 请求")
	}

	select {
	case runErr := <-doneRun:
		elapsed := time.Since(start)
		if !errors.Is(runErr, context.DeadlineExceeded) {
			t.Fatalf("期望超时返回 context.DeadlineExceeded，实际=%v", runErr)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("P1-023 复现：半开死链下 sess.Close 无法解除 sess.Run 阻塞，耗时 %v", elapsed)
		}
	case <-time.After(1500 * time.Millisecond):
		// 解除黑洞以便测试退出
		_ = cConn.Close()
		_ = sConnWrap.Close()
		<-doneRun
		t.Fatal("P1-023 复现：真实半开黑洞死链下 runCommandSession 在 ctx 超时后永久卡死！")
	}
	tun.mu.Lock()
	gotActive := tun.activeChannels
	tun.mu.Unlock()
	if gotActive != 0 {
		t.Fatalf("命令退出后 activeChannels 应归零，实际=%d", gotActive)
	}
}

// TestS65_P2_024_LimitedOutputBufferShortCircuitsAfterTruncate 验证 P2-024（A8-08）：
// 有界输出缓冲按 UTF-8 字符边界回退截断置位 truncated=true 后，后续任意小块写入必须立即短路丢弃，
// 绝不可拼进剩余 1~3 字节空隙造成乱序碎片。
func TestS65_P2_024_LimitedOutputBufferShortCircuitsAfterTruncate(t *testing.T) {
	buf := newLimitedOutputBuffer(5)
	_, _ = buf.Write([]byte("你好世界"))
	_, _ = buf.Write([]byte("中间海量输出被丢弃"))
	_, _ = buf.Write([]byte("OK"))
	got := buf.String()
	wantPrefix := "你" + tunnelOutputTruncatedNote
	if got != wantPrefix {
		t.Fatalf("P2-024 复现：截断后仍续写小块尾部碎片，got=%q want=%q", got, wantPrefix)
	}
}

// TestS65_P2_025_NativeAuthHigherPriorityKeyringAndTruncationRetry 验证 P2-025（S64-A9-04）：
// 1）loadLocked 先缓存低优 token.json 后，再写入高优 keyring_pass.cfg，必须切换采用高优凭据；
// 2）keyring_pass.cfg 遭遇短暂 0 字节非原子截断覆写窗口时，loadLocked 短暂重试而不立刻误报 ErrAuth；
// 3）StartDriveMountContext 显式拒绝 WebADC 模式。
func TestS65_P2_025_NativeAuthHigherPriorityKeyringAndTruncationRetry(t *testing.T) {
	t.Run("高优keyring_pass写入后不得继续黏滞旧token_json", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		cfgDir := filepath.Join(home, ".config", "colab-cli")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		legacyBytes, _ := json.Marshal(map[string]any{
			"token":         "FAKE-LEGACY-TOK-TEST-ONLY",
			"refresh_token": "FAKE-LEGACY-RT-TEST-ONLY",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "FAKE-CID-TEST-ONLY",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(cfgDir, "token.json"), legacyBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		tok1, err := p.nativeAccessToken(t.Context(), nil, false)
		if err != nil || tok1 != "FAKE-LEGACY-TOK-TEST-ONLY" {
			t.Fatalf("首次应命中 token.json：tok1=%q err=%v", tok1, err)
		}

		// 随后写入高优 keyring_pass.cfg，不得继续黏滞旧 token.json
		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "FAKE-KEYRING-NEW-TOK-TEST-ONLY",
			"refresh_token": "FAKE-KEYRING-RT-TEST-ONLY",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "FAKE-CID-TEST-ONLY",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
		tok2, err := p.nativeAccessToken(t.Context(), nil, false)
		if err != nil || tok2 != "FAKE-KEYRING-NEW-TOK-TEST-ONLY" {
			t.Fatalf("P2-025 复现：写入高优 keyring_pass.cfg 后仍黏滞旧 token.json：tok2=%q err=%v", tok2, err)
		}
	})

	t.Run("短暂0字节截断覆写窗口不误报ErrAuth", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		cfgPath := writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "FAKE-VALID-BEFORE-TEST-ONLY",
			"refresh_token": "FAKE-VALID-RT-TEST-ONLY",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "FAKE-CID-TEST-ONLY",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
		rawValid, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		// 模拟 Python keyrings.alt 非原子 O_TRUNC 截断为 0 字节，15ms 后写回完整内容
		if err := os.WriteFile(cfgPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(15 * time.Millisecond)
			_ = os.WriteFile(cfgPath, rawValid, 0o600)
		}()

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := p.nativeAccessToken(t.Context(), nil, false)
		if err != nil || tok != "FAKE-VALID-BEFORE-TEST-ONLY" {
			t.Fatalf("短暂非原子截断窗口应经有界重试恢复，不应立刻报 ErrAuth：tok=%q err=%v", tok, err)
		}
	})

	t.Run("StartDriveMountContext拒绝WebADC", func(t *testing.T) {
		p := &CLIProfile{webADC: "/tmp/fake-adc.json"}
		if _, err := p.StartDriveMountContext(t.Context(), "sess-1", "/content/drive"); !errors.Is(err, errCLIWebCommand) {
			t.Fatalf("WebADC 账号调用 StartDriveMountContext 应返回 errCLIWebCommand，实际=%v", err)
		}
	})
}

// TestS65_Cross_A9_01_OAuthRefresh5xxAnd429NotErrAuth 验证跨组独占项 P1-024（S64-A9-01）：
// OAuth 令牌刷新端点与用户信息端点返回瞬时 HTTP 503/502/429 时，绝不可误判为 ErrAuth 授权失效隔离健康账号。
func TestS65_Cross_A9_01_OAuthRefresh5xxAnd429NotErrAuth(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		body       string
		wantRL     bool
		wantAuth   bool
	}{
		{"token_503", http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`, false, false},
		{"token_502", http.StatusBadGateway, `<html><body>Bad Gateway</body></html>`, false, false},
		{"token_429", http.StatusTooManyRequests, `{"error":"rate_limit_exceeded"}`, true, false},
		{"token_400_invalid_grant", http.StatusBadRequest, `{"error":"invalid_grant"}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := makePrivateCLIHome(t)
			marker := filepath.Join(t.TempDir(), "poison.log")
			bin := makePoisonCLIBin(t, marker)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
			writeTestKeyringFile(t, home, "", map[string]any{
				"token":         "FAKE-EXPIRED-TOK-TEST-ONLY",
				"refresh_token": "FAKE-RT-A901-TEST-ONLY",
				"token_uri":     DefaultGoogleTokenURL,
				"client_id":     "FAKE-CID-A901-TEST-ONLY",
				"expiry":        time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
			})

			p, err := NewCLIProfile(bin, home)
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.nativeAccessToken(t.Context(), nil, true)
			if err == nil {
				t.Fatal("期望返回错误")
			}
			if errors.Is(err, ErrAuth) != tc.wantAuth {
				t.Fatalf("S64-A9-01 复现：%s errors.Is(err, ErrAuth)=%v want=%v err=%v", tc.name, errors.Is(err, ErrAuth), tc.wantAuth, err)
			}
			if errors.Is(err, ErrRateLimit) != tc.wantRL {
				t.Fatalf("%s errors.Is(err, ErrRateLimit)=%v want=%v err=%v", tc.name, errors.Is(err, ErrRateLimit), tc.wantRL, err)
			}
		})
	}

	// FetchUserInfo 同样区分 503/429 与 401
	srvUI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer tok-503":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "Bearer tok-429":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srvUI.Close()

	oc, err := NewOAuthClient(OAuthConfig{ClientID: "cid", HTTPClient: srvUI.Client(), UserInfoURL: srvUI.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oc.FetchUserInfo(t.Context(), "tok-503"); errors.Is(err, ErrAuth) {
		t.Fatalf("FetchUserInfo 503 不应判为 ErrAuth：%v", err)
	}
	if _, err := oc.FetchUserInfo(t.Context(), "tok-429"); !errors.Is(err, ErrRateLimit) || errors.Is(err, ErrAuth) {
		t.Fatalf("FetchUserInfo 429 应判为 ErrRateLimit 而非 ErrAuth：%v", err)
	}
	if _, err := oc.FetchUserInfo(t.Context(), "tok-401"); !errors.Is(err, ErrAuth) {
		t.Fatalf("FetchUserInfo 401 应判为 ErrAuth：%v", err)
	}
}

// TestS65_Cross_A9_02_NativeAccessTokenHonorsCancelWhileRefreshInFlight 验证跨组独占项 P1-025（S64-A9-02）：
// 慢代理刷新令牌在途时，等待同账号令牌的短超时协程 B 必须按自身 ctx 立即退出返回 context.DeadlineExceeded，
// 绝不可被 sync.Mutex 队头阻塞至协程 A 结束，也不得在 ctx 过期后误返 err==nil。
func TestS65_Cross_A9_02_NativeAccessTokenHonorsCancelWhileRefreshInFlight(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	refreshEntered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-refreshEntered:
		default:
			close(refreshEntered)
		}
		time.Sleep(350 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"FAKE-FRESH-A902-TEST-ONLY","expires_in":3600,"token_type":"Bearer"}`))
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-STALE-A902-TEST-ONLY",
		"refresh_token": "FAKE-RT-A902-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-CID-A902-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = p.nativeAccessToken(t.Context(), nil, false)
	}()

	select {
	case <-refreshEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("协程 A 未进入刷新端点")
	}

	ctxB, cancelB := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancelB()
	startB := time.Now()
	tokB, errB := p.nativeAccessToken(ctxB, nil, false)
	elapsedB := time.Since(startB)
	wg.Wait()

	if !errors.Is(errB, context.DeadlineExceeded) || tokB != "" {
		t.Fatalf("S64-A9-02 复现：ctxB 超时后未返回 DeadlineExceeded：tokB=%q errB=%v elapsed=%v", tokB, errB, elapsedB)
	}
	if elapsedB > 220*time.Millisecond {
		t.Fatalf("S64-A9-02 复现：协程 B 被 sync.Mutex 队头阻塞 %v（超时仅 80ms）", elapsedB)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_Cross_A9_03_BootstrapQuotaPreservesCreatedPIDAndContinuesOnSubTimeout 验证跨组独占项 P1-026（S64-A9-03）：
// 1）新建自动配额项目后在启用服务阶段遇超时时，必须仍返回携带新项目编号的非空 res，供上层落盘 PendingAutoQuotaProject 防孤儿项目；
// 2）多候选项目中首个项目触发单操作 45 秒局部轮询超时而外层 ctx 仍存活时，必须继续探测剩余健康候选项目。
func TestS65_Cross_A9_03_BootstrapQuotaPreservesCreatedPIDAndContinuesOnSubTimeout(t *testing.T) {
	t.Run("建项后启用超时保留已建项目编号", func(t *testing.T) {
		var createdPID string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"projects":[]}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
				var body struct {
					ProjectID string `json:"projectId"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				createdPID = body.ProjectID
				_, _ = w.Write([]byte(`{"name":"operations/create-ok","done":true}`))
			case r.Method == http.MethodPost && strings.Contains(r.URL.Path, ":enable"):
				select {
				case <-r.Context().Done():
					return
				case <-time.After(400 * time.Millisecond):
					_, _ = w.Write([]byte(`{"name":"operations/enable-slow","done":true}`))
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()
		res, err := BootstrapQuotaProject(ctx, srv.Client(), "FAKE-TOK-TEST-ONLY", "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("期望返回超时错误，实际 err=%v", err)
		}
		if res == nil || res.ProjectID == "" || res.ProjectID != createdPID {
			t.Fatalf("S64-A9-03 复现：新建隔离项目 %q 后启用超时却丢失项目编号：res=%+v", createdPID, res)
		}
	})

	t.Run("单候选局部轮询超时不中止剩余健康候选", func(t *testing.T) {
		prevMaxWait := gcpQuotaOpMaxWait
		gcpQuotaOpMaxWait = 50 * time.Millisecond
		t.Cleanup(func() { gcpQuotaOpMaxWait = prevMaxWait })

		prevPoll := gcpQuotaOpPollInterval
		gcpQuotaOpPollInterval = 10 * time.Millisecond
		t.Cleanup(func() { gcpQuotaOpPollInterval = prevPoll })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"projects":[{"projectId":"colab-nexus-slow01","lifecycleState":"ACTIVE"},{"projectId":"colab-nexus-good02","lifecycleState":"ACTIVE"}]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimespecs":
				if r.Header.Get("X-Goog-User-Project") == "colab-nexus-good02" {
					// 首次探测返回未启用，迫使进入第二轮 enable 循环
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":{"code":403,"message":"service disabled"}}`))
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"service disabled"}}`))
			case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/projects/colab-nexus-slow01/services/"):
				_, _ = w.Write([]byte(`{"name":"operations/op-slow","done":false}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-slow":
				_, _ = w.Write([]byte(`{"name":"operations/op-slow","done":false}`))
			case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/projects/colab-nexus-good02/services/"):
				_, _ = w.Write([]byte(`{"name":"operations/op-good","done":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		var goodEnabled atomic.Bool
		srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				_, _ = w.Write([]byte(`{"projects":[{"projectId":"colab-nexus-slow01","lifecycleState":"ACTIVE"},{"projectId":"colab-nexus-good02","lifecycleState":"ACTIVE"}]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimespecs":
				if r.Header.Get("X-Goog-User-Project") == "colab-nexus-good02" && goodEnabled.Load() {
					_, _ = w.Write([]byte(`{"runtimeSpecs":[]}`))
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"service disabled"}}`))
			case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/projects/colab-nexus-slow01/services/"):
				_, _ = w.Write([]byte(`{"name":"operations/op-slow","done":false}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-slow":
				_, _ = w.Write([]byte(`{"name":"operations/op-slow","done":false}`))
			case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/projects/colab-nexus-good02/services/"):
				goodEnabled.Store(true)
				_, _ = w.Write([]byte(`{"name":"operations/op-good","done":true}`))
			default:
				http.NotFound(w, r)
			}
		})

		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		res, err := BootstrapQuotaProject(t.Context(), srv.Client(), "FAKE-TOK-TEST-ONLY", "")
		if err != nil || res == nil || res.Status != QuotaStatusReady || res.ProjectID != "colab-nexus-good02" {
			t.Fatalf("S64-A9-03 复现：首候选局部超时中断了次候选 colab-nexus-good02 探测：res=%+v err=%v", res, err)
		}
	})
}

// TestS65_Cross_A9_05_ToAcceleratorRecognizesTPUVariants 验证跨组独占项 P2-026（S64-A9-05）：
// V5E-1 / V6E-1 / TPU-v5e-1 / V2-8 / V28 / TPU 等常见张量处理器写法绝不可静默退化为收费 "T4"。
func TestS65_Cross_A9_05_ToAcceleratorRecognizesTPUVariants(t *testing.T) {
	cases := map[string]string{
		"V5E-1":     "V5E1",
		"TPU-v5e-1": "V5E1",
		"V6E-1":     "V6E1",
		"TPU-v6e-1": "V6E1",
		"V2-8":      "V28",
		"V28":       "V28",
		"TPU":       "TPU",
		"T4":        "T4",
		"G4":        "G4",
	}
	for input, want := range cases {
		if got := ToAccelerator(input); got != want {
			t.Fatalf("S64-A9-05 复现：ToAccelerator(%q)=%q, want %q", input, got, want)
		}
	}
}
