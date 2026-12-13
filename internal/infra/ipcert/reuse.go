package ipcert

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// 发现的目录只在本次申请有效，续期时重新验证，不能依赖历史挂载路径。
type localSite struct {
	root                string
	httpAddr, httpsAddr string
}

type siteDiscovery func(context.Context, string, []string) (*localSite, error)

func discoverLocalSite(ctx context.Context, ip string, mounts []string) (*localSite, error) {
	check, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// 只连回环或确实分配给本机网卡的地址。公网地址经过 NAT 时使用原始 IP 作为 Host。
	addrs := []string{"127.0.0.1"}
	local, _ := net.InterfaceAddrs()
	for _, a := range local {
		prefix, err := netip.ParsePrefix(a.String())
		if err == nil && prefix.Addr().Unmap().String() == ip {
			addrs = []string{ip}
			break
		}
	}
	sites := make([]localSite, 0, len(addrs))
	for _, addr := range addrs {
		sites = append(sites, localSite{httpAddr: net.JoinHostPort(addr, "80"), httpsAddr: net.JoinHostPort(addr, "443")})
	}
	// Docker 映射的端口在宿主上可能由代理进程持有；不进入容器、不调用配置重载。
	return matchLocalSite(check, ip, sites, func(context.Context, string) []string { return mounts }, discoverHostRoots)
}

type rootSource func(context.Context, string) []string

func matchLocalSite(ctx context.Context, ip string, sites []localSite, sources ...rootSource) (*localSite, error) {
	seen := make(map[string]bool)
	for _, source := range sources {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, root := range source(ctx, ip) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if seen[root] || len(seen) >= 20 || root == "" {
				continue
			}
			seen[root] = true
			if checkWebroot(root) != nil {
				continue
			}
			// 文件名与内容独立随机，排除回显 URL、通配首页和错误目录。
			nonce := make([]byte, 48)
			if _, err := rand.Read(nonce); err != nil {
				return nil, errors.New("无法生成网站目录校验内容")
			}
			name := base64.RawURLEncoding.EncodeToString(nonce[:24])
			content := base64.RawURLEncoding.EncodeToString(nonce[24:])
			cleanup, err := presentWebroot(root, name, content)
			if err != nil {
				continue
			}
			for _, site := range sites {
				if site.serves(ctx, ip, name, content) {
					cleanup()
					site.root = root
					return &site, nil
				}
			}
			cleanup()
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, errors.New("未找到能按公网 IP 返回验证文件的网站目录。已保留原证书。请检查 80 端口默认站点的 /.well-known/acme-challenge/ 静态映射，或在菜单 9 选择其他方式")
}

// 只回读本次随机文件和公开的 HTTP-01 响应。禁止代理、外部重定向、Cookie、任意目标和无限响应体。
func (s localSite) serves(ctx context.Context, ip, token, proof string) bool {
	ctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	path := "/.well-known/acme-challenge/" + token
	url := "http://" + ip + path
	addr := s.httpAddr
	for hop := 0; hop < 2; hop++ {
		if addr == "" {
			return false
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false
		}
		req.Header.Set("Cache-Control", "no-store")
		req.Header.Set("User-Agent", "Colab-Fleet-IP-Check")
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, "tcp4", addr)
			},
			DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16384,
			// 此处仅模拟 HTTP-01 跟随到同机同 IP 的 HTTPS，不传认证信息。是否命中由随机内容比对确定。
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true},
		}
		res, err := tr.RoundTrip(req)
		if err != nil {
			return false
		}
		if res.StatusCode == http.StatusOK {
			data, readErr := io.ReadAll(io.LimitReader(res.Body, int64(len(proof)+1)))
			res.Body.Close()
			return readErr == nil && string(data) == proof
		}
		res.Body.Close()
		if hop != 0 || (res.StatusCode != 301 && res.StatusCode != 302 && res.StatusCode != 307 && res.StatusCode != 308) {
			return false
		}
		dest, err := res.Location()
		if err != nil || dest.User != nil || dest.Scheme != "https" || dest.Hostname() != ip || dest.Port() != "" && dest.Port() != "443" ||
			dest.EscapedPath() != path || dest.RawQuery != "" || dest.Fragment != "" || strings.TrimSuffix(dest.Host, ":443") != ip {
			return false
		}
		addr = s.httpsAddr
		url = "https://" + ip + path
	}
	return false
}
