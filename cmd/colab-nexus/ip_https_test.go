package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 证书和签名密钥每次临时生成，只在测试目录与回环连接中使用。
func testIPCertificate(t *testing.T, dir string) *x509.CertPool {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	secret := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	for name, value := range map[string][]byte{"cert.pem": cert, "key.pem": secret} {
		if err := os.WriteFile(filepath.Join(dir, name), value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("无法导入临时测试证书")
	}
	return roots
}

func TestIPHTTPSListener(t *testing.T) {
	dir := t.TempDir()
	roots := testIPCertificate(t, dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := core.Settings{
		Host: "127.0.0.1", Role: core.RoleControl, Mode: core.ModeSimulation,
		DataDir: dir, DBPath: filepath.Join(dir, "test.db"), VaultDir: filepath.Join(dir, "vault"),
	}
	store, err := db.Open(ctx, settings.DBPath, "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = auth.NewService(store, 24).SetupAdmin(ctx, "isolated-only-test")
	store.Close()
	if err != nil {
		t.Fatal(err)
	}

	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	settings.Port = local.Addr().(*net.TCPAddr).Port
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", strconv.Itoa(probe.Addr().(*net.TCPAddr).Port))
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", dir)
	t.Setenv("COLAB_NEXUS_IP_HTTPS_BIND", "127.0.0.1")
	probe.Close()

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- serveOnListener(ctx, settings, local, func() { close(ready) }) }()
	select {
	case err := <-done:
		t.Fatalf("提前结束：%v", err)
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("服务未就绪")
	}
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(9 * time.Second):
			t.Error("没有同时排空两个监听器")
		}
	}()
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}}
	defer client.CloseIdleConnections()
	for _, url := range []string{"http://" + local.Addr().String(), "https://" + addr} {
		res, err := client.Get(url + "/api/health")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s 健康检查失败：%d", url, res.StatusCode)
		}
	}
	if res, err := client.Get("http://" + addr + "/api/health"); err == nil {
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("HTTPS 端口接受了明文请求：%d", res.StatusCode)
		}
	}
	for _, path := range []string{"/api/auth/setup", "/api/auth/%73etup", "/api/auth//setup/"} {
		res, err := client.Post("https://"+addr+path, "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s 未被公网入口拦截：%d", path, res.StatusCode)
		}
	}
}

func TestIPHTTPSDisabledAndUninitialized(t *testing.T) {
	dir := t.TempDir()
	store, err := db.Open(t.Context(), filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	svc := auth.NewService(store, 24)
	settings := core.Settings{Host: "127.0.0.1", Port: 8765, Role: core.RoleAll}
	t.Setenv("COLAB_NEXUS_IP_HTTPS_BIND", "127.0.0.1")
	t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", "")
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", "")
	if ip, err := openIPHTTPS(t.Context(), settings, svc); err != nil || ip != nil {
		t.Fatalf("未配置时不应启动：%v", err)
	}
	testIPCertificate(t, dir)
	t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", "8443")
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", dir)
	if ip, err := openIPHTTPS(t.Context(), settings, svc); ip != nil || err == nil || err.Error() != "未确认已设置独立管理员口令" {
		t.Fatalf("未初始化时应在尝试监听前拒绝：%v", err)
	}
	if _, _, err := svc.SetupAdmin(t.Context(), "isolated-no-public-test"); err != nil {
		t.Fatal(err)
	}
	for _, port := range []string{"", "443", "8765", "65536", "+8443", "8443/path"} {
		t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", port)
		if ip, err := openIPHTTPS(t.Context(), settings, svc); ip != nil || err == nil {
			t.Fatalf("错误接受端口 %q", port)
		}
	}
	t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", "8443")
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", t.TempDir())
	if ip, err := openIPHTTPS(t.Context(), settings, svc); ip != nil || err == nil {
		t.Fatal("证书缺失时不能监听")
	}
}

func TestIPHTTPSDirectRequestHeaders(t *testing.T) {
	ip := &ipHTTPS{leaf: &x509.Certificate{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}}
	var seen int
	handler := ip.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen++
		if r.TLS != nil {
			if r.RemoteAddr != "192.0.2.1:1234" || r.Header.Get("X-Forwarded-Proto") != "https" || len(r.Header) != 1 {
				t.Error("公网请求应只保留真实来源和由程序设置的 HTTPS 协议")
			}
		} else if r.Header.Get("X-Forwarded-For") != "192.0.2.2" {
			t.Error("不应覆盖原本的回环反向代理头")
		}
	}))
	for _, url := range []string{"https://127.0.0.1:8443/", "http://127.0.0.1:8765/", "https://example.org/"} {
		req := httptest.NewRequest("GET", url, nil)
		req.RemoteAddr = "192.0.2.1:1234"
		req.Header.Set("Forwarded", "for=192.0.2.2")
		req.Header.Set("X-Forwarded-For", "192.0.2.2")
		req.Header.Set("X-Forwarded-Proto", "http")
		req.Header.Set("X-Forwarded-Host", "example.org")
		req.Header.Set("X-Real-IP", "192.0.2.2")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if req.Host == "example.org" && w.Code != http.StatusMisdirectedRequest {
			t.Error("没有拦截错误的主机名")
		}
	}
	if seen != 2 {
		t.Fatalf("已通过的请求数为 %d，预期 2 个", seen)
	}
	for _, port := range []string{"", "abc", "65536", "+999", "0"} {
		r := httptest.NewRequest("GET", "https://127.0.0.1/", nil)
		r.Host = "127.0.0.1:" + port
		w := httptest.NewRecorder()
		ip.handler(http.NotFoundHandler()).ServeHTTP(w, r)
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("未拒绝异常端口 %q", port)
		}
	}
}

func TestIPHTTPSRejectsDefaultPasswordWithoutPublicStatus(t *testing.T) {
	dir := t.TempDir()
	testIPCertificate(t, dir)
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	svc := auth.NewService(store, 24)
	if _, _, err = svc.SetupAdmin(ctx, "isolated-legacy-only"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.ExecContext(ctx, "UPDATE admin_auth SET using_default_password=1 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_IP_HTTPS_BIND", "127.0.0.1")
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", dir)
	t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", "18476")
	settings := core.Settings{Host: "127.0.0.1", Role: core.RoleControl, Mode: core.ModeSimulation}
	ln, err := openIPHTTPS(ctx, settings, svc)
	if ln != nil {
		ln.Close()
	}
	if ln != nil || err == nil || err.Error() != "未确认已设置独立管理员口令" {
		t.Fatal("匿名状态隐去默认口令标志时，仍须在监听公网前拒绝默认口令")
	}
}
