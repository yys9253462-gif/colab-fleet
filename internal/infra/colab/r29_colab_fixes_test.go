// 本文件为 Colab 隧道与代理底层专项回归单测，覆盖：
// M-04（公开接口零值/边界令牌过期提示）、S-01（Go 拨号锁址防 DNS 重绑定与 CLI 外部域名代理桥隔离）、
// VER-P2-01（SSH 握手旧键上下文透传与多地址预算）、VER-P2-05（代理桥 407 零毒化与并发上限）、
// VER-P2-09（扩展脱敏正则）以及 P2-01（socks5h 兼容、双代理防护、复用键隔离）。
package colab

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type stubProxyResolver struct {
	mu      sync.Mutex
	records map[string][]netip.Addr
	calls   map[string]int
	onCall  func(host string, seq int) []netip.Addr
}

func (r *stubProxyResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.calls == nil {
		r.calls = make(map[string]int)
	}
	r.calls[host]++
	seq := r.calls[host]
	if r.onCall != nil {
		if addrs := r.onCall(host, seq); len(addrs) > 0 {
			return addrs, nil
		}
	}
	if addrs, ok := r.records[host]; ok {
		return addrs, nil
	}
	return nil, errors.New("no such host: " + host)
}

// startLocalTestSOCKS5Proxy 启动仅面向测试的本地轻量 RFC 1928 SOCKS5 代理（支持用户名/密码校验与 ATYP=0x03 域名转发）。
func startLocalTestSOCKS5Proxy(t *testing.T, wantUser, wantPass, forceTargetAddr string) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var hits atomic.Int32
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil || hdr[0] != 0x05 {
					return
				}
				methods := make([]byte, int(hdr[1]))
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				if wantUser != "" {
					_, _ = conn.Write([]byte{0x05, 0x02})
					var ah [2]byte
					if _, err := io.ReadFull(conn, ah[:]); err != nil {
						return
					}
					uBuf := make([]byte, int(ah[1]))
					if _, err := io.ReadFull(conn, uBuf); err != nil {
						return
					}
					var pl [1]byte
					if _, err := io.ReadFull(conn, pl[:]); err != nil {
						return
					}
					pBuf := make([]byte, int(pl[0]))
					if _, err := io.ReadFull(conn, pBuf); err != nil {
						return
					}
					if string(uBuf) != wantUser || string(pBuf) != wantPass {
						_, _ = conn.Write([]byte{0x01, 0x01})
						return
					}
					_, _ = conn.Write([]byte{0x01, 0x00})
				} else {
					_, _ = conn.Write([]byte{0x05, 0x00})
				}
				var reqHdr [4]byte
				if _, err := io.ReadFull(conn, reqHdr[:]); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
					return
				}
				var targetHost string
				switch reqHdr[3] {
				case 0x01:
					var ip4 [4]byte
					if _, err := io.ReadFull(conn, ip4[:]); err != nil {
						return
					}
					targetHost = net.IP(ip4[:]).String()
				case 0x03:
					var l [1]byte
					if _, err := io.ReadFull(conn, l[:]); err != nil {
						return
					}
					dom := make([]byte, int(l[0]))
					if _, err := io.ReadFull(conn, dom); err != nil {
						return
					}
					targetHost = string(dom)
				case 0x04:
					var ip16 [16]byte
					if _, err := io.ReadFull(conn, ip16[:]); err != nil {
						return
					}
					targetHost = net.IP(ip16[:]).String()
				default:
					return
				}
				var portBuf [2]byte
				if _, err := io.ReadFull(conn, portBuf[:]); err != nil {
					return
				}
				port := int(binary.BigEndian.Uint16(portBuf[:]))
				dialTarget := net.JoinHostPort(targetHost, fmt.Sprintf("%d", port))
				if forceTargetAddr != "" {
					dialTarget = forceTargetAddr
				}
				up, dErr := net.DialTimeout("tcp", dialTarget, 3*time.Second)
				if dErr != nil {
					_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				hits.Add(1)
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				_ = conn.SetDeadline(time.Time{})
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, conn); done <- struct{}{} }()
				go func() { _, _ = io.Copy(conn, up); done <- struct{}{} }()
				<-done
			}(c)
		}
	}()
	return ln.Addr().String(), &hits
}

// startLocalTestHTTPConnectProxy 启动轻量本地 HTTP CONNECT 测试代理。
func startLocalTestHTTPConnectProxy(t *testing.T, forceTargetAddr string) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var hits atomic.Int32
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				req, rErr := http.ReadRequest(br)
				if rErr != nil || !strings.EqualFold(req.Method, http.MethodConnect) {
					return
				}
				dialTarget := req.Host
				if forceTargetAddr != "" {
					dialTarget = forceTargetAddr
				}
				up, dErr := net.DialTimeout("tcp", dialTarget, 3*time.Second)
				if dErr != nil {
					_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer up.Close()
				hits.Add(1)
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, br); done <- struct{}{} }()
				go func() { _, _ = io.Copy(conn, up); done <- struct{}{} }()
				<-done
			}(c)
		}
	}()
	return ln.Addr().String(), &hits
}

// TestR29M04PublicCLITokenExpiryClearDiagnosticsAndBoundary 验证 M-04：
// 零值过期时间、已过期、低于 5 分钟边界均返回包装 ErrTunnelAuth 的清晰中文说明，且超大超时不击穿 6 分钟边界。
func TestR29M04PublicCLITokenExpiryClearDiagnosticsAndBoundary(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	// 1. 零值 ProxyTokenExpiresAt
	errZero := validatePublicCLITokenExpiry(time.Time{}, 20*time.Second, now)
	if !errors.Is(errZero, ErrTunnelAuth) || !strings.Contains(errZero.Error(), "零值") {
		t.Fatalf("零值过期时间必须返回包装 ErrTunnelAuth 且含零值提示的错误，实际：%v", errZero)
	}
	// 端到端验证 openPublicCLITunnel 直接拦在启动 CLI 之前
	t.Setenv("COLAB_NEXUS_CLI_BIN", "invalid executable")
	_, openZeroErr := openNodeTunnel(context.Background(), TunnelConnectOptions{
		NodeID:       "n-zero",
		RuntimeID:    "rt-zero",
		PublicV1Beta: true,
		ProxyURL:     "https://no-outbound.invalid",
		ProxyToken:   "synthetic",
	})
	if !errors.Is(openZeroErr, ErrTunnelAuth) || !strings.Contains(openZeroErr.Error(), "零值") {
		t.Fatalf("openNodeTunnel 遇零值过期时间应给出清晰错误，实际：%v", openZeroErr)
	}

	// 2. 已过期令牌
	errExpired := validatePublicCLITokenExpiry(now.Add(-5*time.Second), 20*time.Second, now)
	if !errors.Is(errExpired, ErrTunnelAuth) || !strings.Contains(errExpired.Error(), "已过期") {
		t.Fatalf("已过期令牌提示不清晰：%v", errExpired)
	}

	// 3. 即将触发 5 分钟官方 CLI 续期阈值（剩余 5m10s < 5m+20s）
	errNear := validatePublicCLITokenExpiry(now.Add(5*time.Minute+10*time.Second), 20*time.Second, now)
	if !errors.Is(errNear, ErrTunnelAuth) || !strings.Contains(errNear.Error(), "6 分钟提前刷新") {
		t.Fatalf("即将过期令牌提示不清晰：%v", errNear)
	}

	// 4. 超大 HandshakeTimeout（120s）不会把刚好处于 6 分钟边界的令牌误杀
	if err := validatePublicCLITokenExpiry(now.Add(6*time.Minute), 2*time.Minute, now); err != nil {
		t.Fatalf("刚好 6 分钟余量在大超时下不应被误杀：%v", err)
	}
	if !NeedsPublicCLITokenRefresh(time.Time{}, now) || !NeedsPublicCLITokenRefresh(now.Add(5*time.Minute+59*time.Second), now) {
		t.Fatal("NeedsPublicCLITokenRefresh 未正确判定零值与 6 分钟内令牌")
	}
	if NeedsPublicCLITokenRefresh(now.Add(6*time.Minute+1*time.Second), now) {
		t.Fatal("NeedsPublicCLITokenRefresh 对超出 6 分钟的令牌应返回 false")
	}
}

// TestR29S01BuildHTTPClientPinnedDialSSRFAndSOCKS5HCompat 验证 S-01(①) 与 P2-01：
// 1. 解析指向云元数据/链路本地的代理域名必须阻断；
// 2. DNS 重绑定在单次拨号内锁址；
// 3. socks5h:// 代理完整可用且支持认证；
// 4. 同时传自定义 dialer 与 proxyURL 时屏蔽 proxyURL 防双代理叠加。
func TestR29S01BuildHTTPClientPinnedDialSSRFAndSOCKS5HCompat(t *testing.T) {
	restore := setProxyResolverForTest(&stubProxyResolver{
		records: map[string][]netip.Addr{
			"meta4.evil.test":    {netip.MustParseAddr("169.254.169.254")},
			"meta6.evil.test":    {netip.MustParseAddr("fd00:ec2::254")},
			"ali-meta.evil.test": {netip.MustParseAddr("100.100.100.200")},
			"ll.evil.test":       {netip.MustParseAddr("fe80::1")},
			"mixed.evil.test":    {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("169.254.169.254")},
		},
	})
	defer restore()

	// 1. 解析到云元数据/链路本地/混合脏记录的外部代理域名全部必须被拨号器拦截。
	for _, proxyURL := range []string{
		"http://meta4.evil.test:80",
		"http://meta6.evil.test:80",
		"http://ali-meta.evil.test:80",
		"socks5h://ll.evil.test:1080",
		"http://mixed.evil.test:8080",
	} {
		hc, err := BuildHTTPClient(nil, proxyURL, 5*time.Second)
		if err != nil {
			t.Fatalf("域名型代理 %s 构造阶段意外失败：%v", proxyURL, err)
		}
		_, reqErr := hc.Get("https://colab.research.google.com/favicon.ico")
		if !errors.Is(reqErr, ErrProxyAddressBlocked) {
			t.Fatalf("代理 %s 解析指向受阻地址必须返回 ErrProxyAddressBlocked，实际：%v", proxyURL, reqErr)
		}
	}

	// 2. 静态云元数据字面量与混淆数值在 BuildHTTPClient 构造期即拒绝。
	for _, staticBad := range []string{
		"http://169.254.169.254:80",
		"http://0xa9fea9fe:80",
		"http://100.100.100.200:80",
		"http://[fd00:ec2::254]:80",
		"http://metadata.google.internal:80",
		"http://",
	} {
		if _, err := BuildHTTPClient(nil, staticBad, 5*time.Second); err == nil {
			t.Fatalf("静态危险或空主机代理 %q 必须在 BuildHTTPClient 入口拦截", staticBad)
		}
	}

	// 3. socks5h:// 带认证全链路连通本地 HTTP 服务。
	restoreDefault := setProxyResolverForTest(nil)
	defer restoreDefault()
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "SOCKS5H_OK")
	}))
	defer targetSrv.Close()
	socksAddr, hits := startLocalTestSOCKS5Proxy(t, "u1", "FAKE-SOCKS-PASS-ONLY", "")
	hcSocks, err := BuildHTTPClient(nil, "socks5h://u1:FAKE-SOCKS-PASS-ONLY@"+socksAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("BuildHTTPClient 构造 socks5h 代理客户端失败：%v", err)
	}
	resp, err := hcSocks.Get(targetSrv.URL)
	if err != nil {
		t.Fatalf("经 socks5h 代理请求本地服务失败：%v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "SOCKS5H_OK" || hits.Load() != 1 {
		t.Fatalf("socks5h 代理转发结果不符：body=%q hits=%d", string(body), hits.Load())
	}

	// 4. 同时传入自定义 DialContext 与 OutboundProxyURL 时必须清空 tr.Proxy，严防双代理叠加。
	var customDialCalled atomic.Int32
	hcCustom, err := BuildHTTPClient(func(ctx context.Context, network, addr string) (net.Conn, error) {
		customDialCalled.Add(1)
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
	}, "http://198.51.100.99:8080", 5*time.Second)
	if err != nil {
		t.Fatalf("自定义拨号器构造失败：%v", err)
	}
	if tr, ok := hcCustom.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatalf("存在自定义 DialContext 时 tr.Proxy 必须为 nil 防双代理叠加")
	}
	resp2, err := hcCustom.Get(targetSrv.URL)
	if err != nil {
		t.Fatalf("自定义 DialContext 直达本地服务失败（疑似仍被 proxyURL 劫持）：%v", err)
	}
	_ = resp2.Body.Close()
	if customDialCalled.Load() < 1 {
		t.Fatal("未调用自定义 DialContext")
	}
}

// TestR29S01CLIExternalDomainProxyBridgeIsolation 验证 S-01(②) 与 P2-01：
// 1. CLI 外部域名代理指向云元数据直接拒绝；
// 2. 合法外部域名 HTTP / SOCKS5H 代理自动转为本地回环代理桥由宿主锁址转发，不把外部域名直接交给子进程二次解析；
// 3. CLIProfile.SetDefaultProxy 拒绝空主机与云元数据并保持原有配置；tunnelTargetKey 隔离 DialContext。
func TestR29S01CLIExternalDomainProxyBridgeIsolation(t *testing.T) {
	// 启动微型上游应答服务
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, aErr := echoLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				if strings.TrimSpace(line) == "HELLO" {
					_, _ = io.WriteString(conn, "BRIDGED_OK\n")
				}
			}(c)
		}
	}()

	httpProxyAddr, httpHits := startLocalTestHTTPConnectProxy(t, echoLn.Addr().String())
	_, httpPort, _ := net.SplitHostPort(httpProxyAddr)
	socksProxyAddr, socksHits := startLocalTestSOCKS5Proxy(t, "u2", "FAKE-S5-PASS", echoLn.Addr().String())
	_, socksPort, _ := net.SplitHostPort(socksProxyAddr)

	restore := setProxyResolverForTest(&stubProxyResolver{
		records: map[string][]netip.Addr{
			"evil-cli-meta.test": {netip.MustParseAddr("169.254.169.254")},
			"good-http.test":     {netip.MustParseAddr("127.0.0.1")},
			"good-socks5h.test":  {netip.MustParseAddr("127.0.0.1")},
		},
	})
	defer restore()

	// 1. 指向云元数据的外部域名代理在起桥前即被拦截。
	if _, _, err := prepareCLIOutboundProxy(context.Background(), "http://evil-cli-meta.test:8080"); !errors.Is(err, ErrProxyAddressBlocked) {
		t.Fatalf("指向云元数据的 CLI 外部域名代理必须被拦杀，实际：%v", err)
	}

	// 2. 合法外部域名 HTTP 与 SOCKS5H 代理均返回 127.0.0.1 本地桥地址而非原始外部域名，且可真实隧道通信。
	for _, tc := range []struct {
		name     string
		proxyURL string
		hits     *atomic.Int32
	}{
		{"HTTP域名代理经本地桥锁址转发", "http://good-http.test:" + httpPort, httpHits},
		{"SOCKS5H域名代理经本地桥锁址转发", "socks5h://u2:FAKE-S5-PASS@good-socks5h.test:" + socksPort, socksHits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effective, bridge, pErr := prepareCLIOutboundProxy(context.Background(), tc.proxyURL)
			if pErr != nil || bridge == nil {
				t.Fatalf("合法外部域名代理应拉起本地代理桥：effective=%q bridge=%v err=%v", effective, bridge, pErr)
			}
			defer bridge.Close()
			if strings.Contains(effective, "good-http.test") || strings.Contains(effective, "good-socks5h.test") || !strings.Contains(effective, "127.0.0.1:") {
				t.Fatalf("外部域名代理不应直透给子进程，应转为本机回环桥地址，实际=%q", effective)
			}
			pu, _ := url.Parse(effective)
			pw, _ := pu.User.Password()
			auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pw))
			c, dErr := net.DialTimeout("tcp", pu.Host, 3*time.Second)
			if dErr != nil {
				t.Fatal(dErr)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(4 * time.Second))
			_, _ = io.WriteString(c, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
			br := bufio.NewReader(c)
			statusLine, _ := br.ReadString('\n')
			if !strings.Contains(statusLine, "200") {
				t.Fatalf("经本地桥连接外部域名代理失败：%q", statusLine)
			}
			for {
				l, e := br.ReadString('\n')
				if e != nil || l == "\r\n" || l == "\n" {
					break
				}
			}
			_, _ = io.WriteString(c, "HELLO\n")
			reply, rErr := br.ReadString('\n')
			if rErr != nil || strings.TrimSpace(reply) != "BRIDGED_OK" {
				t.Fatalf("隧道收发数据异常：reply=%q err=%v", reply, rErr)
			}
			if tc.hits.Load() != 1 {
				t.Fatalf("上游外部代理未被实际命中：hits=%d", tc.hits.Load())
			}
		})
	}

	// 3. CLIProfile.SetDefaultProxy 拒绝空主机与云元数据，且 tunnelTargetKey 隔离自定义 DialContext。
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "colab-bin")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0700)
	homeDir := filepath.Join(tmp, "home")
	_ = os.MkdirAll(homeDir, 0700)
	profile, err := NewCLIProfile(fakeBin, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	validProxy := "http://198.51.100.10:8080"
	profile.SetDefaultProxy(validProxy)
	profile.SetDefaultProxy("http://")
	profile.SetDefaultProxy("http://169.254.169.254:80")
	if got := profile.currentDefaultProxy(); got != validProxy {
		t.Fatalf("SetDefaultProxy 遇空主机或云元数据应拦截并保留合法旧值：got=%q", got)
	}

	baseOpts := TunnelConnectOptions{
		NodeID: "n1", RuntimeID: "rt1", PublicV1Beta: true, ProxyURL: "https://rt.example.invalid",
	}
	withDial := baseOpts
	withDial.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) { return nil, errors.New("stub") }
	if tunnelTargetKey(baseOpts) == tunnelTargetKey(withDial) {
		t.Fatal("tunnelTargetKey 必须区分直连与自定义 DialContext 代理桥，防止错误复用隧道")
	}
	profBase := TunnelConnectOptions{NodeID: "n2", RuntimeID: "rt2", CLIProfile: profile, CLISessionName: "s1"}
	profDial := profBase
	profDial.DialContext = withDial.DialContext
	if tunnelTargetKey(profBase) == tunnelTargetKey(profDial) {
		t.Fatal("CLIProfile 路径 tunnelTargetKey 同样必须区分自定义 DialContext")
	}
}

// TestR29VERP201SSHLegacyHostTargetContextAndMultiIPBudget 验证 VER-P2-01 与 P2-08：
// 1. 握手算法查表与主机指纹回调上下文均准确透传历史未规范化旧键目标；
// 2. 多地址 SSH 域名首地址获得保底超时预算而不被切碎误杀。
func TestR29VERP201SSHLegacyHostTargetContextAndMultiIPBudget(t *testing.T) {
	if got := LegacySSHHostTarget("[2001:db8::1]", 22); got != "[[2001:db8::1]]:22" {
		t.Fatalf("带括号 IPv6 旧键计算异常：%q", got)
	}
	if got := LegacySSHHostTarget("2001:0db8:0000:0000::1", 22); got != "[2001:0db8:0000:0000::1]:22" {
		t.Fatalf("展开 IPv6 旧键计算异常：%q", got)
	}
	if got := LegacySSHHostTarget("::ffff:10.0.0.8", 2222); got != "[::ffff:10.0.0.8]:2222" {
		t.Fatalf("映射 IPv6 旧键计算异常：%q", got)
	}
	if got := LegacySSHHostTarget("GPU-Box.Example.", 22); got != "" {
		t.Fatalf("常规大写尾点域名与旧键一致应返回空串，实际：%q", got)
	}

	// 启动真实模拟 SSH 服务，使用带方括号回环地址 [127.0.0.1] 触发旧键 [[127.0.0.1]]:<port>
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSigner, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if meta.User() == "gpuops" && string(pass) == "FAKE-LEGACY-SSH-PASS" {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("denied")
		},
	}
	srvCfg.AddHostKey(edSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				sc, chans, reqs, sErr := ssh.NewServerConn(raw, srvCfg)
				if sErr != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					_ = ch.Reject(ssh.UnknownChannelType, "probe")
				}
			}(c)
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	wantTarget := fmt.Sprintf("127.0.0.1:%d", port)
	wantLegacy := fmt.Sprintf("[127.0.0.1]:%d", port)

	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	defer mgr.CloseAll()

	var algoLegacy, verifyLegacy, verifyTarget string
	mgr.PreferredHostKeyAlgorithm = func(ctx context.Context, _ string) string {
		algoLegacy = SSHLegacyHostTargetFromContext(ctx)
		return ssh.KeyAlgoED25519
	}
	mgr.VerifyHost = func(ctx context.Context, target, _ string) error {
		verifyTarget = target
		verifyLegacy = SSHLegacyHostTargetFromContext(ctx)
		return nil
	}

	if err := mgr.ProbeSSHReachable(context.Background(), SSHDirectOptions{
		NodeID:     "node-legacy-key",
		Host:       "[127.0.0.1]",
		Port:       port,
		User:       "gpuops",
		AuthType:   "password",
		Credential: "FAKE-LEGACY-SSH-PASS",
	}); err != nil {
		t.Fatalf("SSH 探活失败：%v", err)
	}
	if verifyTarget != wantTarget || verifyLegacy != wantLegacy || algoLegacy != wantLegacy {
		t.Fatalf("SSH 回调未准确传递规范键与历史旧键：target=%q(want %q) verifyLegacy=%q algoLegacy=%q(want %q)",
			verifyTarget, wantTarget, verifyLegacy, algoLegacy, wantLegacy)
	}

	// 再以映射 IPv6（::ffff:127.0.0.1）探活，确认旧键为 [::ffff:127.0.0.1]:<port>、规范键为 127.0.0.1:<port>。
	algoLegacy, verifyLegacy, verifyTarget = "", "", ""
	wantMappedLegacy := fmt.Sprintf("[::ffff:127.0.0.1]:%d", port)
	if err := mgr.ProbeSSHReachable(context.Background(), SSHDirectOptions{
		NodeID:     "node-legacy-mapped",
		Host:       "::ffff:127.0.0.1",
		Port:       port,
		User:       "gpuops",
		AuthType:   "password",
		Credential: "FAKE-LEGACY-SSH-PASS",
	}); err != nil {
		t.Fatalf("映射 IPv6 SSH 探活失败：%v", err)
	}
	if verifyTarget != wantTarget || verifyLegacy != wantMappedLegacy || algoLegacy != wantMappedLegacy {
		t.Fatalf("映射 IPv6 回调未准确传递旧键：target=%q(want %q) verifyLegacy=%q algoLegacy=%q(want %q)",
			verifyTarget, wantTarget, verifyLegacy, algoLegacy, wantMappedLegacy)
	}

	// 验证 P2-08 多地址预算保底（3 秒预算 4 候补不得切碎为 600ms，应保底 1.5 秒）
	if b := computeSSHAttemptBudget(3*time.Second, 4); b != 1500*time.Millisecond {
		t.Fatalf("3 秒多地址 SSH 预算应保底 1.5s，实际 %v", b)
	}
}

type closeWriteTrackingConn struct {
	net.Conn
	closeWriteCalled atomic.Bool
}

func (c *closeWriteTrackingConn) CloseWrite() error {
	c.closeWriteCalled.Store(true)
	return c.Conn.Close()
}

// TestR29VERP205BridgeUnauth407NoPoisonAndConnLimit 验证 VER-P2-05 与 P3-01：
// 1. 未认证 407 请求绝不写入 LastDialError，避免本机低权用户毒化触发区域代理熔断；
// 2. 超出并发上限的连接立即关闭拒收；
// 3. pipeBiDirectional 通过 CloseWrite 接口断言触发半关闭（兼容 sing-box 非 *net.TCPConn 连接）。
func TestR29VERP205BridgeUnauth407NoPoisonAndConnLimit(t *testing.T) {
	bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, errors.New("should not dial")
	}, cliProxyBridgeOptions{maxConcurrentConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	pu, _ := url.Parse(bridge.ProxyURL())

	// 1. 连续发送无认证头与错口令请求，必须全部返回 407 且 LastDialError 始终为 nil！
	for _, hdrAuth := range []string{"", "Basic " + base64.StdEncoding.EncodeToString([]byte("nexus:wrong-pass"))} {
		c, dErr := net.DialTimeout("tcp", pu.Host, 2*time.Second)
		if dErr != nil {
			t.Fatal(dErr)
		}
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		req := "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\n"
		if hdrAuth != "" {
			req += "Proxy-Authorization: " + hdrAuth + "\r\n"
		}
		req += "\r\n"
		_, _ = io.WriteString(c, req)
		statusLine, _ := bufio.NewReader(c).ReadString('\n')
		_ = c.Close()
		if !strings.Contains(statusLine, "407") {
			t.Fatalf("未认证请求期望 407，实际 %q", statusLine)
		}
	}
	if dialErr := bridge.LastDialError(); dialErr != nil {
		t.Fatalf("未认证 407 请求绝不可污染 LastDialError（会被低权用户毒化触发熔断），实际：%v", dialErr)
	}

	// 2. 并发上限验证：占满 2 个半开连接后，第 3 条连接会被立即关闭拒绝。
	hold1, err := net.DialTimeout("tcp", pu.Host, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	hold2, err := net.DialTimeout("tcp", pu.Host, 2*time.Second)
	if err != nil {
		_ = hold1.Close()
		t.Fatal(err)
	}
	// 稍等 acceptLoop 占满 2 个信号量槽位
	deadline := time.Now().Add(2 * time.Second)
	for len(bridge.connSem) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(bridge.connSem) != 2 {
		_ = hold1.Close()
		_ = hold2.Close()
		t.Fatalf("预期 2 条连接占满信号量槽位，实际=%d", len(bridge.connSem))
	}
	extra, err := net.DialTimeout("tcp", pu.Host, 2*time.Second)
	if err == nil {
		_ = extra.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, _ = io.WriteString(extra, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\n\r\n")
		buf := make([]byte, 16)
		n, rErr := extra.Read(buf)
		_ = extra.Close()
		if rErr == nil && n > 0 {
			_ = hold1.Close()
			_ = hold2.Close()
			t.Fatalf("超过最大并发连接数上限的第 3 条连接应被直接关闭，却收到响应：%q", string(buf[:n]))
		}
	}
	_ = hold1.Close()
	_ = hold2.Close()

	// 3. 非 *net.TCPConn 的 CloseWrite 接口触发验证（消除 200ms 尾延迟）
	cClient, sClient := net.Pipe()
	cUp, sUp := net.Pipe()
	trackedUp := &closeWriteTrackingConn{Conn: cUp}
	done := make(chan struct{})
	go func() {
		bridge.pipeBiDirectional(sClient, trackedUp, bufio.NewReader(sClient))
		close(done)
	}()
	_ = cClient.Close()
	_ = sUp.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pipeBiDirectional 未及时退出")
	}
	if !trackedUp.closeWriteCalled.Load() {
		t.Fatal("pipeBiDirectional 应通过 interface{ CloseWrite() error } 调用非 TCPConn 的半关闭方法")
	}
}

// TestR29VERP209RedactSecretsExtendedCoverage 验证 VER-P2-09：
// 覆盖 sk-nexus-*、hf_*、nxs_*、nxt_* 以及无冒号单凭据与密码含 @ 的代理 URL，且不误伤普通路径中的邮箱。
func TestR29VERP209RedactSecretsExtendedCoverage(t *testing.T) {
	raw := strings.Join([]string{
		"gateway key sk-nexus-FAKEKEY1234567890",
		"hf token hf_FAKEHFTOKEN9876543210",
		"session nxs_FAKESESSIONTOKEN111222",
		"ticket nxt_FAKETICKETTOKEN333444",
		"single proxy http://FAKESINGLETOKEN@198.51.100.1:8080",
		"socks5h proxy socks5h://FAKESOCKSTOKEN@198.51.100.2:1080",
		"at pass proxy https://user:FAKEP@SS:123@198.51.100.3:8443",
		"safe url http://198.51.100.4:8080/api?email=public@example.org",
	}, " | ")

	got := RedactSecrets(raw)
	for _, leaked := range []string{
		"FAKEKEY1234567890",
		"FAKEHFTOKEN9876543210",
		"FAKESESSIONTOKEN111222",
		"FAKETICKETTOKEN333444",
		"FAKESINGLETOKEN",
		"FAKESOCKSTOKEN",
		"FAKEP@SS",
	} {
		if strings.Contains(got, leaked) {
			t.Errorf("RedactSecrets 未脱敏敏感凭据 %q，输出=%q", leaked, got)
		}
	}
	if !strings.Contains(got, "http://198.51.100.4:8080/api?email=public@example.org") {
		t.Errorf("RedactSecrets 误伤了普通 URL 路径查询串中的邮箱，输出=%q", got)
	}
}
