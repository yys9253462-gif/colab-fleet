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

// Options 指定公网 IP 的验证方式。Method 可为 auto、http、alpn、reuse 或 webroot。
// Webroot 仅在 webroot 模式下填写已有 HTTP 网站的根目录。
type Options struct {
	Method  string
	Webroot string
}

// Issue 自动选择可用的验证端口，为现有面板申请 IP 证书。
func Issue(ctx context.Context, ip, accountDir string, signer crypto.Signer) ([]byte, error) {
	return IssueWithOptions(ctx, ip, accountDir, signer, Options{})
}

// IssueWithOptions 使用指定验证方式申请正式证书，返回验证过的 PEM 证书链。
// 调用方负责确认已同意服务条款、保护账号目录以及原子部署证书。
func IssueWithOptions(ctx context.Context, ip, accountDir string, signer crypto.Signer, opts Options) ([]byte, error) {
	i := issuer{
		opts:       opts,
		discover:   discoverLocalSite,
		containers: discoverContainerRoots,
		directory:  acme.LetsEncryptURL,
		client:     &http.Client{Timeout: 30 * time.Second},
		listen: func(ctx context.Context, addr string) (net.Listener, error) {
			return new(net.ListenConfig).Listen(ctx, "tcp4", addr)
		},
	}
	return i.issue(ctx, ip, accountDir, signer)
}

// CA 和监听器只允许包内隔离测试注入，正式入口不接受任意目录地址或外部根证书。
type issuer struct {
	opts       Options
	discover   siteDiscovery
	containers func(context.Context, string) dockerPublication
	site       *localSite
	directory  string
	client     *http.Client
	roots      *x509.CertPool
	listen     func(context.Context, string) (net.Listener, error)
}

// 只在下单之前选择通道。验证失败不再发起第二笔订单，也不停止现有网站。
func (i *issuer) prepare(ctx context.Context, ip string) (net.Listener, error) {
	if i.opts.Method == "webroot" {
		return nil, checkWebroot(i.opts.Webroot)
	}
	if i.opts.Webroot != "" {
		return nil, errors.New("网站目录只能用于 webroot 验证")
	}
	var ports dockerPublication
	if i.containers != nil && (i.opts.Method == "" || i.opts.Method == "auto" || i.opts.Method == "reuse") {
		ports = i.containers(ctx, ip)
	}
	switch i.opts.Method {
	case "reuse":
		return nil, i.reuseWebsite(ctx, ip, ports.roots)
	case "", "auto", "http":
		if !ports.http {
			if ln, err := i.listen(ctx, ":80"); err == nil {
				i.opts.Method = "http"
				return ln, nil
			}
		}
		if i.opts.Method == "http" {
			return nil, errors.New("无法监听 TCP 80，请检查端口占用及权限，或在菜单 9 选择其他验证方式")
		}
	case "alpn":
	default:
		return nil, errors.New("未知的公网 IP 证书验证方式")
	}
	if err := ctx.Err(); err != nil {
		return nil, orderError("证书申请", err)
	}
	if !ports.https {
		if ln, err := i.listen(ctx, ":443"); err == nil {
			i.opts.Method = "alpn"
			return ln, nil
		}
	}
	if i.opts.Method == "alpn" {
		return nil, errors.New("无法监听 TCP 443，请检查端口占用及权限，或在菜单 9 选择其他验证方式")
	}
	log.Print("TCP 80 和 443 均无法独占监听，正在核对现有网站和容器的静态目录。")
	return nil, i.reuseWebsite(ctx, ip, ports.roots)
}

func (i *issuer) reuseWebsite(ctx context.Context, ip string, roots []string) error {
	if i.discover == nil {
		return errors.New("未找到可自动复用的网站目录，请在菜单 9 检查验证方式")
	}
	site, err := i.discover(ctx, ip, roots)
	if err != nil {
		return err
	}
	if site == nil || site.root == "" {
		return errors.New("没有可用的网站目录，请在菜单 9 检查验证方式")
	}
	i.site = site
	i.opts.Method = "webroot"
	i.opts.Webroot = site.root
	return nil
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
	ln, err := i.prepare(ctx, ip)
	if err != nil {
		return nil, err
	}
	if ln != nil {
		defer ln.Close()
	}
	// 安装器把标准输出保存为证书文件，验证方式仅写入标准错误和续期日志。
	switch i.opts.Method {
	case "http":
		log.Print("已选择 HTTP-01，临时监听 TCP 80。")
	case "alpn":
		log.Print("已选择 TLS-ALPN-01，临时监听 TCP 443。请确保公网 443 可直达本机。")
	case "webroot":
		log.Print("已选择 HTTP-01 网站目录验证，复用现有站点，不占用监听端口。")
	}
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
		if err := i.authorize(ctx, client, ln, identity[0], order.AuthzURLs[0]); err != nil {
			return nil, err
		}
		order, err = client.WaitOrder(ctx, order.URI)
		if err != nil {
			return nil, orderError("等待证书订单就绪", err)
		}
	}
	if ln != nil {
		_ = ln.Close()
	}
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

func (i issuer) authorize(ctx context.Context, client *acme.Client, ln net.Listener, id acme.AuthzID, url string) error {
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
	kind, channel := "http-01", "HTTP-01（公网 TCP 80）"
	if i.opts.Method == "alpn" {
		kind, channel = "tls-alpn-01", "TLS-ALPN-01（公网 TCP 443）"
	} else if i.opts.Method == "webroot" {
		channel = "HTTP-01（网站目录和公网 TCP 80）"
	}
	for _, ch := range auth.Challenges {
		if ch.Type != kind {
			continue
		}
		if token, err := base64.RawURLEncoding.DecodeString(ch.Token); err != nil || len(token) < 16 {
			return errors.New("证书机构返回的验证内容无效")
		}
		cleanup, err := i.present(ctx, client, ln, id.Value, ch.Token)
		if err != nil {
			return err
		}
		defer cleanup()
		if _, err := client.Accept(ctx, ch); err != nil {
			return orderError("开始 "+channel+" 验证", err)
		}
		if _, err := client.WaitAuthorization(ctx, url); err != nil {
			return orderError(channel+" 验证", err)
		}
		return nil
	}
	return fmt.Errorf("证书机构未提供 %s 验证", kind)
}

func (i issuer) present(ctx context.Context, client *acme.Client, ln net.Listener, ip, token string) (func(), error) {
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192,
		ErrorLog: log.New(io.Discard, "", 0),
	}
	if i.opts.Method == "alpn" {
		tlsLn, err := alpnListener(client, ln, ip, token)
		if err != nil {
			return nil, err
		}
		ln = tlsLn
		server.Handler = http.NotFoundHandler()
	} else {
		proof, err := client.HTTP01ChallengeResponse(token)
		if err != nil {
			return nil, errors.New("无法生成 HTTP-01 验证响应")
		}
		if i.opts.Method == "webroot" {
			remove, err := presentWebroot(i.opts.Webroot, token, proof)
			if err != nil {
				return nil, err
			}
			// 预检后站点或容器可能变更。确认最终挑战文件仍能从同一入口读取，再通知 CA。
			if i.site != nil && !i.site.serves(ctx, ip, token, proof) {
				remove()
				return nil, errors.New("验证文件未能从原站点读回，请检查网站或容器映射后重试")
			}
			return remove, nil
		}
		path := client.HTTP01ChallengePath(token)
		server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.EscapedPath() != path || (r.Host != ip && r.Host != ip+":80") {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, proof)
		})
	}
	go server.Serve(ln)
	return func() { _ = server.Close() }, nil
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
	return fmt.Errorf("%s失败，请核对公网 IP、网络连接、安全组和防火墙规则", stage)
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
