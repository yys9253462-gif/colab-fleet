package ipcert

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

const testIP = "93.184.216.34" // 仅作证书标识，连接全部限定到本机回环。
const testChallenge = "a1b2c3d4e5f6g7h8i9j0klmn"

func TestIPCertSafeProblemCode(t *testing.T) {
	for _, kind := range []string{"connection", "unauthorized", "rejectedIdentifier", "malformed", "caa"} {
		msg := orderError("测试", &acme.Error{StatusCode: 400, ProblemType: "urn:ietf:params:acme:error:" + kind, Detail: "回执内容不能记录"}).Error()
		if !strings.Contains(msg, kind) || strings.Contains(msg, "回执内容") {
			t.Error("标准错误码应可见且不包含响应正文")
		}
	}
}

func TestIPCertRejectManualTemp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux 续期隔离")
	}
	for _, root := range []string{"/tmp/website", "/var/tmp/website", "/var/lib/www", "/srv/site/.git"} {
		_, err := IssueWithOptions(t.Context(), testIP, "", nil, Options{Method: "webroot", Webroot: root})
		if err == nil || !strings.Contains(err.Error(), "目录") {
			t.Errorf("手动网站目录未在签发前被拒绝 %s", root)
		}
	}
}

func testKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// 用受控假 CA 严格检查真实 x/crypto/acme 发出的订单、验证响应和 CSR。
type mockCA struct {
	t                             *testing.T
	cert                          *x509.Certificate
	key                           *ecdsa.PrivateKey
	mu                            sync.Mutex
	flags                         string
	registrations, checks, orders int
	addr, account, proof          string
	accepted                      bool
	chain                         []byte
}

func mockIssuer(t *testing.T, flags string) (issuer, *mockCA) {
	t.Helper()
	rootKey := testKey(t)
	root := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(14 * 24 * time.Hour)}
	root.Subject.CommonName = "测试根"
	der, err := x509.CreateCertificate(rand.Reader, root, root, rootKey.Public(), rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if flags != "untrusted" {
		roots.AddCert(root)
	}
	intermediateKey := testKey(t)
	child := &x509.Certificate{
		SerialNumber: big.NewInt(2), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: root.NotBefore, NotAfter: root.NotAfter,
	}
	child.Subject.CommonName = "测试中间证书"
	der, err = x509.CreateCertificate(rand.Reader, child, root, intermediateKey.Public(), rootKey)
	if err != nil {
		t.Fatal(err)
	}
	intermediate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	ca := &mockCA{t: t, cert: intermediate, key: intermediateKey, flags: flags}
	server := httptest.NewTLSServer(ca)
	t.Cleanup(server.Close)
	return issuer{
		directory: server.URL + "/directory",
		roots:     roots, client: server.Client(),
		listen: func(ctx context.Context, _ string) (net.Listener, error) {
			ln, err := new(net.ListenConfig).Listen(ctx, "tcp4", "127.0.0.1:0")
			if err == nil {
				ca.mu.Lock()
				ca.addr = ln.Addr().String()
				ca.mu.Unlock()
			}
			return ln, err
		},
	}, ca
}

func (c *mockCA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	base := "https://" + r.Host
	w.Header().Set("Replay-Nonce", "nonce-test")
	w.Header().Set("Content-Type", "application/json")
	send := func(status int, obj any) { w.WriteHeader(status); _ = json.NewEncoder(w).Encode(obj) }
	bad := func(reason string) {
		c.t.Error(reason)
		send(400, map[string]string{"type": "urn:ietf:params:acme:error:malformed"})
	}
	if r.URL.Path == "/directory" {
		profiles := map[string]string{"shortlived": "short"}
		if c.flags == "unsupported" {
			delete(profiles, "shortlived")
		}
		send(200, map[string]any{"newNonce": base + "/nonce", "newAccount": base + "/account", "newOrder": base + "/order", "meta": map[string]any{"termsOfService": base + "/terms", "profiles": profiles}})
		return
	}
	if r.URL.Path == "/nonce" {
		w.WriteHeader(200)
		return
	}
	var body struct{ Payload, Protected string }
	if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil {
		bad("ACME 请求格式错误")
		return
	}
	payload, err := base64.RawURLEncoding.DecodeString(body.Payload)
	if err != nil {
		bad("订单编码错误")
		return
	}
	identity := map[string]string{"type": "ip", "value": testIP}
	switch r.URL.Path {
	case "/account":
		hdr, err := base64.RawURLEncoding.DecodeString(body.Protected)
		var h struct{ JWK json.RawMessage }
		var info struct{ TermsOfServiceAgreed bool }
		if err != nil || json.Unmarshal(hdr, &h) != nil || len(h.JWK) == 0 || json.Unmarshal(payload, &info) != nil || !info.TermsOfServiceAgreed {
			bad("账号注册或条款处理不正确")
			return
		}
		if c.account != "" && c.account != string(h.JWK) {
			bad("续期更换了账号")
			return
		}
		c.account = string(h.JWK)
		hash := crypto.SHA256.New()
		hash.Write(h.JWK)
		c.proof = testChallenge + "." + base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
		c.registrations++
		w.Header().Set("Location", base+"/acct/1")
		code := 201
		if c.registrations > 1 {
			code = 200
		}
		send(code, map[string]string{"status": "valid"})
	case "/order":
		var order struct {
			Profile     string
			Identifiers []acme.AuthzID
		}
		if json.Unmarshal(payload, &order) != nil || order.Profile != "shortlived" || len(order.Identifiers) != 1 || order.Identifiers[0].Type != "ip" || order.Identifiers[0].Value != testIP {
			bad("短期 IP 订单格式错误")
			return
		}
		c.orders++
		c.accepted = false
		if c.flags == "denied" {
			send(403, map[string]string{"detail": "upstream-internal-content", "type": "urn:ietf:params:acme:error:unauthorized"})
			return
		}
		w.Header().Set("Location", base+"/order/1")
		send(201, map[string]any{"status": "pending", "profile": "shortlived", "identifiers": []any{identity}, "authorizations": []string{base + "/authz"}, "finalize": base + "/finalize"})
	case "/authz":
		state := "pending"
		if c.accepted || c.flags == "cached" {
			state = "valid"
		}
		if c.flags == "other-ip" {
			identity["value"] = "1.1.1.1"
		}
		challenges := []any{map[string]any{"type": "http-01", "url": base + "/challenge", "token": testChallenge, "status": "pending"}}
		if c.flags != "no-alpn" {
			challenges = append(challenges, map[string]any{"type": "tls-alpn-01", "url": base + "/challenge-alpn", "token": testChallenge, "status": "pending"})
		}
		send(200, map[string]any{"status": state, "identifier": identity, "challenges": challenges})
	case "/challenge-alpn":
		if c.flags != "alpn" {
			bad("不应切换到 TLS-ALPN-01")
			return
		}
		c.checkALPN()
		c.accepted = true
		c.checks++
		send(200, map[string]any{"type": "tls-alpn-01", "url": base + "/challenge-alpn", "token": testChallenge, "status": "processing"})
	case "/challenge":
		if c.flags == "cached" || c.flags == "other-ip" || c.flags == "alpn" {
			bad("不应接受该挑战")
			return
		}
		check := func(method, path string, code int) {
			client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			req, _ := http.NewRequest(method, "http://"+c.addr+path, nil)
			req.Host = testIP
			resp, err := client.Do(req)
			if err != nil {
				c.t.Error("无法访问回环 HTTP-01 服务")
				return
			}
			defer resp.Body.Close()
			proof, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != code || code == 200 && string(proof) != c.proof || code != 200 && bytes.Contains(proof, []byte(testChallenge)) {
				c.t.Errorf("回环 HTTP-01 响应不符合预期，状态 %d", resp.StatusCode)
			}
		}
		path := "/.well-known/acme-challenge/" + testChallenge
		check("GET", path, 200)
		check("GET", path+"other", 404)
		check("GET", "/api/auth/setup", 404)
		check("POST", path, 404)
		if c.flags == "webroot-denied" {
			send(403, map[string]string{"type": "urn:ietf:params:acme:error:unauthorized"})
			return
		}
		c.accepted = true
		c.checks++
		send(200, map[string]any{"type": "http-01", "url": base + "/challenge", "token": testChallenge, "status": "processing"})
	case "/order/1":
		if !c.accepted && c.flags != "cached" {
			bad("未完成授权即请求签发")
			return
		}
		send(200, map[string]any{"status": "ready", "profile": "shortlived", "identifiers": []any{identity}, "finalize": base + "/finalize"})
	case "/finalize":
		var data struct{ CSR string }
		if json.Unmarshal(payload, &data) != nil {
			bad("CSR 请求错误")
			return
		}
		raw, err := base64.RawURLEncoding.DecodeString(data.CSR)
		if err != nil {
			bad("CSR 编码错误")
			return
		}
		csr, err := x509.ParseCertificateRequest(raw)
		if err != nil || csr.CheckSignature() != nil || len(csr.DNSNames) != 0 || len(csr.IPAddresses) != 1 || csr.IPAddresses[0].String() != testIP {
			bad("CSR 的 IP 或签名错误")
			return
		}
		pub := csr.PublicKey
		leaf := &x509.Certificate{SerialNumber: big.NewInt(int64(c.orders + 1)), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(159 * time.Hour), IPAddresses: csr.IPAddresses, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		switch c.flags {
		case "wrong-ip":
			leaf.IPAddresses = []net.IP{net.ParseIP("1.1.1.1")}
		case "wrong-key":
			pub = c.key.Public()
		case "expired":
			leaf.NotAfter = time.Now().Add(-time.Minute)
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, c.cert, pub, c.key)
		if err != nil {
			bad("测试证书生成失败")
			return
		}
		c.chain = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		if c.flags != "incomplete" {
			c.chain = append(c.chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw})...)
		}
		send(200, map[string]any{"status": "valid", "certificate": base + "/certificate"})
	case "/certificate":
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		w.Write(c.chain)
	default:
		bad("意外的 ACME 请求")
	}
}

func TestIPCertIssueAndRenew(t *testing.T) {
	i, ca := mockIssuer(t, "")
	dir := privateDir(t)
	signer := testKey(t)
	for round := 1; round <= 2; round++ {
		chain, err := i.issue(t.Context(), testIP, dir, signer)
		if err != nil {
			t.Fatal(err)
		}
		ca.mu.Lock()
		ok := ca.registrations == round && ca.orders == round && ca.checks == round && bytes.Equal(ca.chain, chain)
		address := ca.addr
		ca.mu.Unlock()
		if !ok {
			t.Fatal("订单、挑战或证书结果错误")
		}
		if conn, err := net.DialTimeout("tcp4", address, time.Second); err == nil {
			conn.Close()
			t.Fatal("验证完成后端口仍开放")
		}
	}
	f, err := os.Stat(filepath.Join(dir, "account.pem"))
	if err != nil || runtime.GOOS != "windows" && f.Mode().Perm() != 0600 {
		t.Fatal("账号文件权限异常")
	}
}

func TestIPCertRejectsUnsafeIssuance(t *testing.T) {
	for _, flag := range []string{"unsupported", "other-ip", "wrong-ip", "wrong-key", "expired", "untrusted", "incomplete", "denied", "cached", "port-busy", "cancelled"} {
		t.Run(flag, func(t *testing.T) {
			i, ca := mockIssuer(t, flag)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if flag == "cancelled" {
				cancel()
			}
			if flag == "port-busy" {
				i.listen = func(context.Context, string) (net.Listener, error) { return nil, errors.New("busy") }
			}
			chain, err := i.issue(ctx, testIP, privateDir(t), testKey(t))
			if flag == "cached" {
				if err != nil || len(chain) == 0 {
					t.Fatal("复用有效授权失败", err)
				}
				return
			}
			if err == nil || len(chain) != 0 || strings.Contains(err.Error(), "upstream-internal-content") {
				t.Fatal("错误的签发结果或上游详情泄露")
			}
			ca.mu.Lock()
			defer ca.mu.Unlock()
			if (flag == "port-busy" || flag == "cancelled" || flag == "unsupported") && ca.orders != 0 {
				t.Fatal("预检失败时不应下单")
			}
			switch flag {
			case "wrong-ip", "wrong-key", "expired", "untrusted", "incomplete":
				if len(ca.chain) == 0 {
					t.Fatal("未到达证书链校验阶段")
				}
			}
		})
	}
}

func TestIPCertProtectsAccountAndAddress(t *testing.T) {
	key := testKey(t)
	dir := privateDir(t)
	for _, ip := range []string{"", "localhost", "10.1.1.1", "127.0.0.1", "192.168.1.1", "100.64.0.1", "203.0.113.10", "198.18.0.1", "::1", "1.2.3.4:80"} {
		if _, err := (issuer{}).issue(t.Context(), ip, dir, key); err == nil {
			t.Fatal("未拒绝无效地址")
		}
	}
	path := filepath.Join(dir, "account.pem")
	if err := os.WriteFile(path, []byte("incomplete"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := accountKey(dir); err == nil {
		t.Fatal("错误覆盖损坏的账号")
	}
	if b, _ := os.ReadFile(path); string(b) != "incomplete" {
		t.Fatal("异常账号被覆盖")
	}
	if runtime.GOOS != "windows" {
		target := privateDir(t)
		if _, err := accountKey(target); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(target, "account.pem"), path); err != nil {
			t.Fatal(err)
		}
		if _, err := accountKey(dir); err == nil {
			t.Fatal("接受了符号链接账号")
		}
	}
}

func TestIPCertRejectsLinkedAccount(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux 安装器账号目录安全检查")
	}
	dir := privateDir(t)
	target := privateDir(t)
	if _, err := accountKey(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(target, "account.pem"), filepath.Join(dir, "account.pem")); err != nil {
		t.Fatal(err)
	}
	if _, err := accountKey(dir); err == nil {
		t.Error("接受了硬链接账号")
	}
	root := privateDir(t)
	if err := os.Mkdir(filepath.Join(root, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(privateDir(t), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if _, err := accountKey(filepath.Join(link, "nested")); err == nil {
		t.Error("接受了嵌套链接目录")
	}
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := accountKey(root); err == nil {
		t.Error("接受了其他用户可访问的目录")
	}
}
