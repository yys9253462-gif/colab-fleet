// Package ipcert 为独立的公网 IPv4 面板入口签发 Let's Encrypt 短期证书。
package ipcert

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"time"

	"golang.org/x/crypto/acme"
)

// Issue 为现有面板 TLS 签名密钥申请正式证书，返回验证过的 PEM 证书链。
// 调用方负责确认已同意服务条款、保护账号目录以及原子部署证书。
func Issue(ctx context.Context, ip, accountDir string, signer crypto.Signer) ([]byte, error) {
	i := issuer{
		directory: acme.LetsEncryptURL,
		client:    &http.Client{Timeout: 30 * time.Second},
		listen: func(ctx context.Context) (net.Listener, error) {
			return new(net.ListenConfig).Listen(ctx, "tcp4", ":80")
		},
	}
	return i.issue(ctx, ip, accountDir, signer)
}

// CA 和监听器只允许包内隔离测试注入，正式入口不接受任意目录地址或外部根证书。
type issuer struct {
	directory string
	client    *http.Client
	roots     *x509.CertPool
	listen    func(context.Context) (net.Listener, error)
}

func (i issuer) issue(ctx context.Context, ip, dir string, signer crypto.Signer) ([]byte, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() || addr.IsPrivate() || reservedAddress(addr) {
		return nil, errors.New("证书申请需要有效的公网 IPv4 地址")
	}
	if signer == nil {
		return nil, errors.New("缺少面板的 HTTPS 签名密钥")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, orderError("证书申请", err)
	}
	// 在提交任何订单前预留端口，避免和已有网站冲突时反复向 CA 下单。
	ln, err := i.listen(ctx)
	if err != nil {
		return nil, errors.New("无法监听 TCP 80，请检查端口占用及权限。不会停止已有网站")
	}
	defer ln.Close()
	key, err := accountKey(dir)
	if err != nil {
		return nil, err
	}
	if key.PublicKey.Equal(signer.Public()) {
		return nil, errors.New("证书账号和面板不能共用同一密钥")
	}
	client := &acme.Client{Key: key, DirectoryURL: i.directory, HTTPClient: i.client, UserAgent: "Colab-Fleet-IP"}
	if _, err := client.Register(ctx, &acme.Account{}, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, orderError("证书账号注册", err)
	}
	identity := acme.IPIDs(ip)
	order, err := client.AuthorizeOrder(ctx, identity, acme.WithOrderIssuanceProfile("shortlived"))
	if err != nil {
		return nil, orderError("短期 IP 证书下单", err)
	}
	if len(order.Identifiers) != 1 || order.Identifiers[0] != identity[0] || order.URI == "" || order.Profile != "" && order.Profile != "shortlived" {
		return nil, errors.New("证书订单的 IP 或签发类型不符")
	}
	if order.Status == acme.StatusPending {
		if len(order.AuthzURLs) != 1 {
			return nil, errors.New("证书订单缺少唯一的 IP 授权")
		}
		if err := authorize(ctx, client, ln, identity[0], order.AuthzURLs[0]); err != nil {
			return nil, err
		}
		order, err = client.WaitOrder(ctx, order.URI)
		if err != nil {
			return nil, orderError("等待证书订单就绪", err)
		}
	}
	_ = ln.Close()
	if order.Status != acme.StatusReady {
		return nil, errors.New("证书订单尚未就绪")
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{IPAddresses: []net.IP{addr.AsSlice()}}, signer)
	if err != nil {
		return nil, errors.New("面板签名密钥不能生成证书请求")
	}
	chain, _, err := client.CreateCertFromOrder(ctx, order, csr, true)
	if err != nil {
		return nil, orderError("签发 IP 证书", err)
	}
	return verifyChain(chain, ip, signer.Public(), i.roots)
}

// 与安装器对私网、共享地址、文档地址和测试网段的限制一致。
func reservedAddress(ip netip.Addr) bool {
	for _, block := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4"} {
		if netip.MustParsePrefix(block).Contains(ip) {
			return true
		}
	}
	return false
}

func authorize(ctx context.Context, client *acme.Client, ln net.Listener, id acme.AuthzID, url string) error {
	auth, err := client.GetAuthorization(ctx, url)
	if err != nil {
		return orderError("获取 IP 验证任务", err)
	}
	if auth.Identifier != id {
		return errors.New("验证任务和面板 IP 不匹配")
	}
	if auth.Status == acme.StatusValid {
		return nil
	}
	if auth.Status != acme.StatusPending {
		return errors.New("当前 IP 验证任务不可用")
	}
	for _, ch := range auth.Challenges {
		if ch.Type != "http-01" {
			continue
		}
		if token, err := base64.RawURLEncoding.DecodeString(ch.Token); err != nil || len(token) < 16 {
			return errors.New("HTTP-01 验证内容无效")
		}
		proof, err := client.HTTP01ChallengeResponse(ch.Token)
		if err != nil {
			return errors.New("无法生成 HTTP-01 验证响应")
		}
		path := client.HTTP01ChallengePath(ch.Token)
		server := &http.Server{
			ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192,
			ErrorLog: log.New(io.Discard, "", 0),
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.EscapedPath() != path || (r.Host != id.Value && r.Host != id.Value+":80") {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, proof)
			}),
		}
		defer server.Close()
		go server.Serve(ln)
		if _, err := client.Accept(ctx, ch); err != nil {
			return orderError("开始 HTTP-01 验证", err)
		}
		if _, err := client.WaitAuthorization(ctx, url); err != nil {
			return orderError("HTTP-01 验证", err)
		}
		return nil
	}
	return errors.New("证书机构未提供 HTTP-01 验证")
}

func orderError(stage string, err error) error {
	var problem *acme.Error
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s已取消：%w", stage, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s超时，请检查网络和端口：%w", stage, context.DeadlineExceeded)
	}
	if errors.As(err, &problem) && problem.StatusCode == http.StatusTooManyRequests {
		return errors.New("证书申请过于频繁，请等待 Let's Encrypt 限制解除后再试")
	}
	// 不把 CA 回执、请求参数或具体挑战内容传到系统日志。
	return fmt.Errorf("%s失败，请核对公网 IP、网络连接及 TCP 80 的安全组和防火墙规则", stage)
}

func verifyChain(chain [][]byte, ip string, pub crypto.PublicKey, roots *x509.CertPool) ([]byte, error) {
	if len(chain) == 0 {
		return nil, errors.New("未收到 IP 证书")
	}
	parsed := make([]*x509.Certificate, len(chain))
	opts := x509.VerifyOptions{Roots: roots, Intermediates: x509.NewCertPool(), DNSName: ip}
	var out bytes.Buffer
	for i, der := range chain {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, errors.New("IP 证书链格式无效")
		}
		parsed[i] = cert
		if i > 0 {
			if parsed[i-1].CheckSignatureFrom(cert) != nil {
				return nil, errors.New("IP 证书链顺序或签名无效")
			}
			opts.Intermediates.AddCert(cert)
		}
		if err := pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
			return nil, errors.New("无法编码证书链")
		}
	}
	leaf := parsed[0]
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil || !bytes.Equal(leaf.RawSubjectPublicKeyInfo, spki) {
		return nil, errors.New("签发证书与面板公钥不匹配")
	}
	if leaf.IsCA || len(leaf.IPAddresses) != 1 || len(leaf.DNSNames) > 0 {
		return nil, errors.New("签发证书不是单一 IP 的服务器证书")
	}
	if _, err := leaf.Verify(opts); err != nil {
		return nil, errors.New("签发证书的 IP、有效期或信任链校验失败")
	}
	return out.Bytes(), nil
}
