package ipcert

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type relayChallenge struct {
	token string
	proof string
}

// relayServer 在本机回环或私网/容器网桥端口提供极简 HTTP-01 验证服务，
// 供任意已有反向代理（Nginx/Caddy/Traefik/NPM/HAProxy/1Panel 等）将公网 80 的验证路径转发过来，
// 无需重建容器、无需新增挂载目录、无需停机。
type relayServer struct {
	ln     net.Listener
	srv    *http.Server
	site   localSite
	active atomic.Pointer[relayChallenge]
}

func validateRelayListen(addr string) error {
	return validateRelayListenWithAddrs(addr, localInterfaceIPv4s())
}

func validateRelayListenWithAddrs(addr string, localIPs []netip.Addr) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || host == "" || portStr == "" {
		return errors.New("反代协作监听地址格式应为 本机IP:端口（例如 127.0.0.1:18080）")
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() {
		return errors.New("反代协作监听地址必须使用 IPv4 地址")
	}
	if !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() {
		return errors.New("反代协作监听地址仅允许本机回环或私网/容器网桥 IPv4，禁止监听 0.0.0.0 或公网地址")
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1024 || p > 65535 || strconv.Itoa(p) != portStr {
		return errors.New("反代协作端口必须在 1024 至 65535 之间")
	}
	if len(localIPs) > 0 {
		found := false
		for _, local := range localIPs {
			if local == ip {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("本机网卡未找到监听地址 %s，请填 127.0.0.1 或容器网桥宿主机 IP", host)
		}
	}
	return nil
}

func localInterfaceIPv4s() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		prefix, err := netip.ParsePrefix(a.String())
		if err == nil {
			ip := prefix.Addr().Unmap()
			if ip.Is4() {
				out = append(out, ip)
			}
		}
	}
	return out
}

func startRelayServer(ctx context.Context, ip, listenAddr string, listen func(context.Context, string) (net.Listener, error), sites []localSite) (*relayServer, error) {
	ln, err := listen(ctx, listenAddr)
	if err != nil {
		return nil, fmt.Errorf("无法监听反代协作端口 %s，请检查端口是否被占用", listenAddr)
	}
	rs := &relayServer{ln: ln}
	rs.srv = &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       5 * time.Second,
		MaxHeaderBytes:    8192,
		ErrorLog:          log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ch := rs.active.Load()
			if ch == nil || r.Method != http.MethodGet || r.URL.EscapedPath() != "/.well-known/acme-challenge/"+ch.token {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, ch.proof)
		}),
	}
	go func() { _ = rs.srv.Serve(ln) }()

	// 下单前先经公网 IP 80 端口回读随机探针，确认用户反代规则确实指向本端口，绝不浪费 Let's Encrypt 额度。
	nonce := make([]byte, 48)
	if _, err := rand.Read(nonce); err != nil {
		rs.close()
		return nil, errors.New("无法生成反代协作预检内容")
	}
	token := base64.RawURLEncoding.EncodeToString(nonce[:24])
	proof := base64.RawURLEncoding.EncodeToString(nonce[24:])
	rs.active.Store(&relayChallenge{token: token, proof: proof})
	matched := localSite{}
	for _, site := range sites {
		if site.serves(ctx, ip, token, proof) {
			matched = site
			break
		}
	}
	rs.active.Store(nil)
	if matched.httpAddr == "" {
		diag := probePort80Symptom(ctx, ip, sites)
		rs.close()
		return nil, fmt.Errorf("反代转发预检未通过：访问 http://%s/.well-known/acme-challenge/ 未能到达本机 %s（%s）。请确认现有反代已转发该路径并重载配置", ip, listenAddr, diag)
	}
	rs.site = matched
	return rs, nil
}

func (rs *relayServer) activate(ctx context.Context, ip, token, proof string) (func(), error) {
	rs.active.Store(&relayChallenge{token: token, proof: proof})
	if !rs.site.serves(ctx, ip, token, proof) {
		rs.active.Store(nil)
		return nil, errors.New("验证文件未能通过反代转发链路读回，请检查反代配置后重试")
	}
	return func() {
		rs.active.Store(nil)
	}, nil
}

func (rs *relayServer) close() {
	if rs == nil {
		return
	}
	rs.active.Store(nil)
	if rs.srv != nil {
		_ = rs.srv.Close()
	}
	if rs.ln != nil {
		_ = rs.ln.Close()
	}
}
