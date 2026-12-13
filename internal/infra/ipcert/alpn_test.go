package ipcert

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/asn1"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

const reverseTestIP = "34.216.184.93.in-addr.arpa"

func (c *mockCA) checkALPN() {
	t := c.t
	dial := func(sni string, protos ...string) (*tls.Conn, error) {
		return tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp4", c.addr, &tls.Config{
			MinVersion: tls.VersionTLS12,
			// 仅限测试：下方验证本次挑战证书中的唯一 IP SAN 和证明扩展。
			InsecureSkipVerify: true, ServerName: sni, NextProtos: protos,
		})
	}
	for _, tc := range []struct {
		name   string
		protos []string
	}{
		{reverseTestIP, []string{"http/1.1"}},
		{reverseTestIP, []string{"h2", acme.ALPNProto}},
		{reverseTestIP, nil},
		{testIP, []string{acme.ALPNProto}},
		{"93.184.216.34.in-addr.arpa", []string{acme.ALPNProto}},
	} {
		if conn, err := dial(tc.name, tc.protos...); err == nil {
			conn.Close()
			t.Error("不应接受非本轮验证的 SNI 或 ALPN")
		}
	}
	conn, err := dial(reverseTestIP, acme.ALPNProto)
	if err != nil {
		t.Error("TLS-ALPN-01 验证握手失败")
		return
	}
	defer conn.Close()
	state := conn.ConnectionState()
	if state.NegotiatedProtocol != acme.ALPNProto || len(state.PeerCertificates) != 1 {
		t.Error("未协商唯一验证协议与证书")
		return
	}
	cert := state.PeerCertificates[0]
	if len(cert.IPAddresses) != 1 || cert.IPAddresses[0].String() != testIP || len(cert.DNSNames) != 0 {
		t.Error("验证证书必须仅含目标 IPv4 SAN")
	}
	digest := sha256.Sum256([]byte(c.proof))
	expected, _ := asn1.Marshal(digest[:])
	for _, ext := range cert.Extensions {
		if ext.Id.String() == "1.3.6.1.5.5.7.1.31" && ext.Critical && bytes.Equal(ext.Value, expected) {
			return
		}
	}
	t.Error("验证证书缺少正确的 ACME 关键扩展")
}

func TestIPCertAutoUsesALPNWhenHTTPBusy(t *testing.T) {
	i, ca := mockIssuer(t, "alpn")
	listen := i.listen
	calls := 0
	i.listen = func(ctx context.Context, addr string) (net.Listener, error) {
		calls++
		if addr == ":80" && calls == 1 {
			return nil, errors.New("80 已占用")
		}
		if addr != ":443" || calls != 2 {
			t.Fatal("端口选择顺序有误")
		}
		return listen(ctx, addr)
	}
	chain, err := i.issue(t.Context(), testIP, privateDir(t), testKey(t))
	if err != nil || len(chain) == 0 {
		t.Fatalf("80 被占用时应通过 443 自动验证：%v", err)
	}
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if ca.orders != 1 || ca.checks != 1 || calls != 2 {
		t.Fatal("自动选择只能产生单笔订单和一次验证")
	}
	if conn, err := net.DialTimeout("tcp4", ca.addr, time.Second); err == nil {
		conn.Close()
		t.Fatal("临时 TLS 服务未释放")
	}
}

func TestIPCertChallengePortSelection(t *testing.T) {
	for _, tc := range []struct {
		name, method, flags, ports string
		busy, wantErr              bool
	}{
		{"自动优先80", "auto", "", ":80", false, false},
		{"强制80", "http", "", ":80", false, false},
		{"强制443", "alpn", "alpn", ":443", false, false},
		{"80冲突不改用443", "http", "", ":80", true, true},
		{"443冲突不改用80", "alpn", "", ":443", true, true},
		{"端口均被占用", "auto", "", ":80,:443", true, true},
		{"不支持的验证方式", "dns", "", "", false, true},
		{"网站目录缺失", "webroot", "", "", false, true},
		{"CA缺少443协议", "alpn", "no-alpn", ":443", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, ca := mockIssuer(t, tc.flags)
			i.opts = Options{Method: tc.method}
			listen := i.listen
			var ports []string
			i.listen = func(ctx context.Context, addr string) (net.Listener, error) {
				ports = append(ports, addr)
				if tc.busy {
					return nil, errors.New("端口被占用")
				}
				return listen(ctx, addr)
			}
			chain, err := i.issue(t.Context(), testIP, privateDir(t), testKey(t))
			if (err != nil) != tc.wantErr || (len(chain) == 0) != tc.wantErr || strings.Join(ports, ",") != tc.ports {
				t.Fatalf("监听端口 %v，签发异常 %v", ports, err)
			}
			if tc.busy && tc.method == "auto" && (!strings.Contains(err.Error(), "菜单 9") || !strings.Contains(err.Error(), "网站目录")) {
				t.Error("两个端口都不可用时应引导切换网站目录")
			}
			ca.mu.Lock()
			defer ca.mu.Unlock()
			if tc.wantErr && tc.flags != "no-alpn" && (ca.orders != 0 || ca.registrations != 0) {
				t.Error("预检失败时不应创建账号或订单")
			}
			if tc.flags == "no-alpn" && (ca.orders != 1 || ca.checks != 0) {
				t.Error("CA 不提供 443 验证时不能改用 HTTP 或重复下单")
			}
		})
	}
}

func TestIPCertWebrootWithExistingHTTPServer(t *testing.T) {
	for _, flag := range []string{"webroot", "webroot-denied"} {
		t.Run(flag, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0755); err != nil {
				t.Fatal(err)
			}
			i, ca := mockIssuer(t, flag)
			i.opts = Options{Method: "webroot", Webroot: dir}
			i.listen = func(context.Context, string) (net.Listener, error) {
				t.Fatal("网站目录验证不得临时绑定端口")
				return nil, nil
			}
			files := http.FileServer(http.Dir(dir))
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					http.NotFound(w, r)
					return
				}
				files.ServeHTTP(w, r)
			}))
			defer site.Close()
			ca.mu.Lock()
			ca.addr = site.Listener.Addr().String()
			ca.mu.Unlock()
			chain, err := i.issue(t.Context(), testIP, privateDir(t), testKey(t))
			if flag == "webroot" {
				if err != nil || len(chain) == 0 {
					t.Fatal("网站目录验证失败", err)
				}
			} else if err == nil || len(chain) != 0 {
				t.Fatal("未通过授权时误报成功")
			}
			if _, err := os.Stat(filepath.Join(dir, ".well-known", "acme-challenge", testChallenge)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("挑战文件有残留")
			}
			resp, err := site.Client().Get(site.URL + "/.well-known/acme-challenge/" + testChallenge)
			if err != nil {
				t.Fatal("原有网站不可用")
			}
			resp.Body.Close()
			if resp.StatusCode != 404 {
				t.Fatal("挑战结束后仍可访问验证内容")
			}
		})
	}
}
