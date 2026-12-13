package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 全部连接和证书均限于临时目录与回环地址，不调用外部 CA。
func TestIPTLSAtomicRenewal(t *testing.T) {
	dir := t.TempDir()
	roots := testIPCertificate(t, dir)
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	svc := auth.NewService(store, 24)
	if _, _, err = svc.SetupAdmin(ctx, "isolated-only-test"); err != nil {
		t.Fatal(err)
	}
	cfg := core.Settings{Host: "127.0.0.1", Role: core.RoleControl, Mode: core.ModeSimulation}
	t.Setenv("COLAB_NEXUS_IP_HTTPS_BIND", "127.0.0.1")
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", dir)
	open := func() (*ipHTTPS, error) {
		probe, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(probe.Addr().String())
		t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", port)
		probe.Close()
		return openIPHTTPS(ctx, cfg, svc)
	}
	serve := func() *ipHTTPS {
		ln, err := open()
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Handler: ln.handler(http.NotFoundHandler()), ErrorLog: log.New(io.Discard, "", 0)}
		go server.Serve(ln)
		t.Cleanup(func() { server.Close() })
		return ln
	}
	path := filepath.Join(dir, "cert.pem")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(path, filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	key := pair.PrivateKey.(*ecdsa.PrivateKey)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	loop := net.IPv4(127, 0, 0, 1)
	replace := func(body []byte) {
		t.Helper()
		if err := os.WriteFile(path+".new", body, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	put := func(serial int64, signer *ecdsa.PrivateKey, from, until time.Time, ips ...net.IP) {
		t.Helper()
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), IPAddresses: ips, NotBefore: from, NotAfter: until}
		der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, signer.Public(), signer)
		if err != nil {
			t.Fatal(err)
		}
		body := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		if !roots.AppendCertsFromPEM(body) {
			t.Fatal("测试证书无效")
		}
		replace(body)
	}
	// IP 字面量连接不发送 SNI。每次都新建连接，避免复用旧握手。
	ln := serve()
	dial := func(clock time.Time) (int64, error) {
		client, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp4", ln.Addr().String(), &tls.Config{
			RootCAs: roots, MinVersion: tls.VersionTLS12, Time: func() time.Time { return clock },
		})
		if err != nil {
			return 0, err
		}
		defer client.Close()
		state := client.ConnectionState()
		if state.ServerName != "" {
			return 0, errors.New("测试连接不应使用 SNI")
		}
		return state.PeerCertificates[0].SerialNumber.Int64(), nil
	}
	expect := func(serial int64) {
		t.Helper()
		got, err := dial(now)
		if err != nil || got != serial {
			t.Fatalf("期望证书序号 %d，实际 %d，错误 %v", serial, got, err)
		}
	}
	expect(1)
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	// 相邻两次握手允许客户端使用 TLS 1.3 缓存，但换证后必须拿到新证书。
	cache := tls.NewLRUClientSessionCache(1)
	cached := func() tls.ConnectionState {
		t.Helper()
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp4", ln.Addr().String(),
			&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, ClientSessionCache: cache})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err = io.WriteString(c, "GET / HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		if _, err = io.Copy(io.Discard, c); err != nil {
			t.Fatal(err)
		}
		return c.ConnectionState()
	}
	cached()
	put(2, key, start, end, loop)
	if state := cached(); state.DidResume || state.PeerCertificates[0].SerialNumber.Int64() != 2 {
		t.Error("恢复的旧会话跳过了 IP 证书重新核验")
	}
	results := make(chan bool, 12)
	for range cap(results) {
		go func() { got, err := dial(now); results <- err == nil && got == 2 }()
	}
	failed := 0
	for range cap(results) {
		if !<-results {
			failed++
		}
	}
	if failed != 0 {
		t.Errorf("原子换证后有 %d 个回环连接没有拿到新证书", failed)
	}
	// 安装器验证失败后以同一路径原子回滚，下一次握手必须立即恢复原证书。
	replace(original)
	expect(1)
	put(2, key, start, end, loop)
	expect(2)
	replace([]byte("invalid"))
	expect(2)
	put(3, other, start, end, loop)
	expect(2)
	put(4, key, start, end, net.IPv4(127, 0, 0, 2))
	expect(2)
	put(5, key, start, end, loop, net.IPv4(127, 0, 0, 2))
	expect(2)
	put(6, key, now.Add(time.Minute), end, loop)
	expect(2)
	put(7, key, now.Add(-3*time.Hour), now.Add(-time.Hour), loop)
	expect(2)
	if extra, err := open(); err == nil {
		extra.Close()
		t.Fatal("无自动续期标记时，过期证书不得启动监听")
	}
	if err := os.WriteFile(filepath.Join(dir, "auto-renew"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ln = serve()
	// 客户端时间落在旧证书有效期内，确认是服务器主动拒绝握手。
	if _, err := dial(now.Add(-2 * time.Hour)); err == nil {
		t.Fatal("服务端发送了过期证书")
	}
	put(8, key, start, end, loop)
	expect(8)
}

func TestIPRejectKeySymlink(t *testing.T) {
	dir := t.TempDir()
	testIPCertificate(t, dir)
	name := filepath.Join(dir, "key.pem")
	if err := os.Rename(name, name+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(name+".real", name); err != nil {
		t.Skip("没有测试链接权限")
	}
	if _, err := loadIPCertificates(dir); err == nil {
		t.Fatal("不应跟随密钥链接")
	}
}

func TestIPTLSSameAddressScope(t *testing.T) {
	first, second := net.IPv4(127, 0, 0, 1), net.IPv4(127, 0, 0, 2)
	old := &x509.Certificate{IPAddresses: []net.IP{first, first}}
	next := &x509.Certificate{IPAddresses: []net.IP{first, second}}
	if sameIPIdentity(old, next) {
		t.Fatal("替换重复 SAN 不得扩大原有 IP 范围")
	}
}

func TestIPTLSRejectsExpiredSessionTicketResume(t *testing.T) {
	dir := t.TempDir()
	roots := testIPCertificate(t, dir)
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	svc := auth.NewService(store, 24)
	if _, _, err = svc.SetupAdmin(ctx, "isolated-ticket-test"); err != nil {
		t.Fatal(err)
	}
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(probe.Addr().String())
	probe.Close()
	cfg := core.Settings{Host: "127.0.0.1", Role: core.RoleControl, Mode: core.ModeSimulation}
	t.Setenv("COLAB_NEXUS_IP_HTTPS_BIND", "127.0.0.1")
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", dir)
	t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", port)
	ln, err := openIPHTTPS(ctx, cfg, svc)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: ln.handler(http.NotFoundHandler()), ErrorLog: log.New(io.Discard, "", 0)}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })

	cache := tls.NewLRUClientSessionCache(4)
	clientCfg := &tls.Config{
		RootCAs:            roots,
		MinVersion:         tls.VersionTLS12,
		MaxVersion:         tls.VersionTLS12,
		ClientSessionCache: cache,
	}
	conn1, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp4", ln.Addr().String(), clientCfg)
	if err != nil {
		t.Fatalf("首次握手失败：%v", err)
	}
	conn1.Close()

	conn2, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp4", ln.Addr().String(), clientCfg)
	if err != nil {
		t.Fatalf("二次握手失败：%v", err)
	}
	resumed := conn2.ConnectionState().DidResume
	conn2.Close()
	if resumed {
		t.Fatal("公网 IP 独立 HTTPS 监听未禁用 TLS 会话票据，客户端可通过会话恢复绕过过期拒连与热换证校验")
	}
}
