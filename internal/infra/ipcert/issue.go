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
	"strings"
	"time"

	"golang.org/x/crypto/acme"
)

// Options 指定公网 IP 的验证方式。Method 可为 auto、http、alpn、reuse、caddy、webroot 或 relay。
// Webroot 仅在 webroot 模式下填写已有 HTTP 网站的根目录；RelayListen 仅在 relay 模式下填写本机监听地址。
type Options struct {
	Method      string
	Webroot     string
	RelayListen string
}

// Issue 自动选择可用的验证端口，为现有面板申请 IP 证书。
func Issue(ctx context.Context, ip, accountDir string, signer crypto.Signer) ([]byte, error) {
	return IssueWithOptions(ctx, ip, accountDir, signer, Options{})
}

// IssueWithOptions 使用指定验证方式申请正式证书，返回验证过的 PEM 证书链。
// 调用方负责确认已同意服务条款、保护账号目录以及原子部署证书。
func IssueWithOptions(ctx context.Context, ip, accountDir string, signer crypto.Signer, opts Options) ([]byte, error) {
	if opts.Method == "webroot" {
		if strings.HasPrefix(opts.Webroot, "/tmp/") || strings.HasPrefix(opts.Webroot, "/var/tmp/") {
			return nil, errWebroot
		}
		if _, _, err := webrootParts(opts.Webroot); err != nil {
			return nil, err
		}
	}
	i := issuer{
		opts:          opts,
		discover:      discoverLocalSite,
		caddyDiscover: discoverCaddyBridge,
		containers:    discoverContainerRoots,
		localSites:    localLoopbackSites,
		directory:     acme.LetsEncryptURL,
		client:        &http.Client{Timeout: 30 * time.Second},
		listen: func(ctx context.Context, addr string) (net.Listener, error) {
			return new(net.ListenConfig).Listen(ctx, "tcp4", addr)
		},
	}
	return i.issue(ctx, ip, accountDir, signer)
}

// CA 和监听器只允许包内隔离测试注入，正式入口不接受任意目录地址或外部根证书。
type issuer struct {
	opts          Options
	discover      siteDiscovery
	caddyDiscover caddyDiscovery
	containers    func(context.Context, string) dockerPublication
	localSites    func(string) []localSite
	site          *localSite
	caddy         *caddyBridge
	relay         *relayServer
	directory     string
	client        *http.Client
	roots         *x509.CertPool
	listen        func(context.Context, string) (net.Listener, error)
}

// 只在下单之前选择通道。验证失败不再发起第二笔订单，也不停止现有网站。
func (i *issuer) prepare(ctx context.Context, ip string) (net.Listener, error) {
	if i.opts.Method == "webroot" {
		if i.opts.RelayListen != "" {
			return nil, errors.New("网站目录验证不能指定反代协作地址")
		}
		return nil, checkWebroot(i.opts.Webroot)
	}
	if i.opts.Webroot != "" {
		return nil, errors.New("网站目录只能用于 webroot 验证")
	}
	if i.opts.Method == "relay" {
		if err := validateRelayListen(i.opts.RelayListen); err != nil {
			return nil, err
		}
		rs, err := startRelayServer(ctx, ip, i.opts.RelayListen, i.listen, i.probeSites(ip))
		if err != nil {
			return nil, err
		}
		i.relay = rs
		return nil, nil
	}
	if i.opts.RelayListen != "" {
		return nil, errors.New("反代协作监听地址只能用于 relay 验证")
	}
	var ports dockerPublication
	if i.containers != nil && (i.opts.Method == "" || i.opts.Method == "auto" || i.opts.Method == "reuse" || i.opts.Method == "caddy") {
		ports = i.containers(ctx, ip)
	}
	switch i.opts.Method {
	case "reuse":
		return nil, i.reuseWebsite(ctx, ip, ports.roots)
	case "caddy":
		return nil, i.prepareCaddy(ctx, ip, ports.httpTargets)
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
	if err := i.reuseWebsite(ctx, ip, ports.roots); err == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, orderError("证书申请", err)
	}
	log.Print("未命中静态网站目录，正在尝试通过 Caddy 本机管理接口零停机临时协作。")
	if err := i.prepareCaddy(ctx, ip, ports.httpTargets); err == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, orderError("证书申请", err)
	}
	return nil, buildAutoFailureError(ctx, ip, ports, i.probeSites(ip))
}

func (i *issuer) probeSites(ip string) []localSite {
	if i.localSites != nil {
		return i.localSites(ip)
	}
	return localLoopbackSites(ip)
}

func (i *issuer) prepareCaddy(ctx context.Context, ip string, containers []dockerContainerInfo) error {
	if i.caddyDiscover == nil {
		return errors.New("未启用 Caddy 管理接口协作探测")
	}
	bridge, err := i.caddyDiscover(ctx, ip, containers)
	if err != nil {
		return err
	}
	if bridge == nil {
		return errors.New("未发现可协作的 Caddy 管理接口")
	}
	i.caddy = bridge
	i.opts.Method = "caddy"
	return nil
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
	// 纵深防并发互斥：即使绕过 install.sh 直接并发调用签发/续期，也按账号目录执行非阻塞互斥锁防止共享反代冲突。
	unlockAccount, lockErr := lockAccountDir(dir)
	if lockErr != nil {
		return nil, lockErr
	}
	defer unlockAccount()
	// 在启动端口监听、网站目录探测或触发 Caddy 临时热重载之前，先行核验账号目录与独立签名密钥，杜绝失败前副作用（S64-A32-04）。
	key, err := accountKey(dir)
	if err != nil {
		return nil, err
	}
	if key.PublicKey.Equal(signer.Public()) {
		return nil, errors.New("证书账号和面板不能共用同一密钥")
	}
	ln, err := i.prepare(ctx, ip)
	if err != nil {
		return nil, err
	}
	defer i.relay.close()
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
	case "caddy":
		log.Printf("已选择 HTTP-01 Caddy 内存零停机协作（%s），验证完成后立即无痕撤回，不改动磁盘配置。", i.caddy.target.label)
	case "relay":
		log.Printf("已选择 HTTP-01 反代转发协作（监听 %s），验证完成后立即关闭端口。", i.opts.RelayListen)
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

func (i issuer) authorize(ctx context.Context, client *acme.Client, ln net.Listener, id acme.AuthzID, url string) (retErr error) {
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
	} else if i.opts.Method == "caddy" {
		channel = "HTTP-01（Caddy 临时内存协作与公网 TCP 80）"
	} else if i.opts.Method == "relay" {
		channel = "HTTP-01（反代转发协作与公网 TCP 80）"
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
		defer func() {
			if cleanErr := cleanup(); cleanErr != nil {
				if retErr == nil {
					retErr = cleanErr
				} else {
					retErr = fmt.Errorf("%w；同时清理临时验证配置失败：%v", retErr, cleanErr)
				}
			}
		}()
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

func (i issuer) present(ctx context.Context, client *acme.Client, ln net.Listener, ip, token string) (func() error, error) {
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
		if i.opts.Method == "caddy" {
			return i.caddy.presentWithCleanupErr(ctx, ip, token, proof)
		}
		if i.opts.Method == "relay" {
			remove, err := i.relay.activate(ctx, ip, token, proof)
			if err != nil {
				return nil, err
			}
			return func() error { remove(); return nil }, nil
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
			return func() error { remove(); return nil }, nil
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
	return func() error { _ = server.Close(); return nil }, nil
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
	if problem != nil {
		code := strings.TrimPrefix(problem.ProblemType, "urn:ietf:params:acme:error:")
		switch code {
		case "connection", "unauthorized", "rejectedIdentifier", "malformed", "caa", "dns", "badCSR", "tls", "serverInternal", "badNonce", "orderNotReady":
			return fmt.Errorf("%s失败（ACME %s），请核对公网 IP、网络连接、安全组和防火墙规则", stage, code)
		}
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
	const minCertRemainingValidity = 24 * time.Hour
	if time.Until(leaf.NotAfter) < minCertRemainingValidity {
		return nil, errors.New("签发证书剩余有效期不足 24 小时，已拒绝覆盖现有证书")
	}
	return out.Bytes(), nil
}
