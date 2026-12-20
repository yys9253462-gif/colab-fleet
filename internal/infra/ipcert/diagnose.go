package ipcert

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

func localLoopbackSites(ip string) []localSite {
	return localLoopbackSitesFrom(ip, net.InterfaceAddrs)
}

func localLoopbackSitesFrom(ip string, interfaceAddrs func() ([]net.Addr, error)) []localSite {
	addrs := []string{"127.0.0.1"}
	if interfaceAddrs != nil {
		local, _ := interfaceAddrs()
		for _, a := range local {
			prefix, err := netip.ParsePrefix(a.String())
			if err == nil && prefix.Addr().Unmap().String() == ip {
				if ip != "127.0.0.1" {
					addrs = []string{ip, "127.0.0.1"}
				}
				break
			}
		}
	}
	sites := make([]localSite, 0, len(addrs))
	for _, addr := range addrs {
		sites = append(sites, localSite{
			httpAddr:  net.JoinHostPort(addr, "80"),
			httpsAddr: net.JoinHostPort(addr, "443"),
		})
	}
	return sites
}

// probePort80Symptom 只读探测公网 IP 80 端口对 ACME 验证路径的真实返回，用于给出人类一眼看懂的排障诊断。
func probePort80Symptom(ctx context.Context, ip string, sites []localSite) string {
	const probePath = "/.well-known/acme-challenge/colab-fleet-probe"
	var chosen localSite
	var res *http.Response
	for _, site := range sites {
		if site.httpAddr == "" {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://"+ip+probePath, nil)
		if err != nil {
			cancel()
			return "无法构造探测请求"
		}
		req.Header.Set("Cache-Control", "no-store")
		req.Header.Set("User-Agent", "Colab-Fleet-IP-Diagnose")
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, "tcp4", site.httpAddr)
			},
			DisableKeepAlives:      true,
			DisableCompression:     true,
			MaxResponseHeaderBytes: 16384,
		}
		resp, err := tr.RoundTrip(req)
		if err == nil {
			chosen = site
			res = resp
			cancel()
			break
		}
		cancel()
	}
	if res == nil {
		if len(sites) == 0 {
			return "无法确定本机 80 端口探测地址"
		}
		return "连接本机 80 端口失败"
	}
	site := chosen
	status := res.StatusCode
	serverHdr := strings.TrimSpace(res.Header.Get("Server"))
	loc, _ := res.Location()
	res.Body.Close()

	srvNote := ""
	if serverHdr != "" && len(serverHdr) <= 40 {
		srvNote = "（服务标识 " + serverHdr + "）"
	}
	if status == 301 || status == 302 || status == 307 || status == 308 {
		target := ""
		if loc != nil {
			target = loc.Scheme + "://" + loc.Host
		}
		if loc != nil && loc.Scheme == "https" && loc.Hostname() == ip && (loc.Port() == "" || loc.Port() == "443") && site.httpsAddr != "" {
			if ctx.Err() != nil {
				return fmt.Sprintf("80 端口%s返回 HTTP %d 跳转至 %s（外层诊断上下文已超时或取消，未继续探测 443）", srvNote, status, target)
			}
			// 为 443 端口探测分配独立 2 秒子上下文，避免复用已近耗尽的 80 探测上下文导致误诊。
			httpsCtx, httpsCancel := context.WithTimeout(ctx, 2*time.Second)
			httpsErr := probeHTTPSHandshake(httpsCtx, ip, site.httpsAddr, probePath)
			httpsCancel()
			if httpsErr != nil {
				if ctx.Err() != nil {
					return fmt.Sprintf("80 端口%s返回 HTTP %d 跳转至 %s（外层诊断上下文已超时或取消，未完成 443 探测）", srvNote, status, target)
				}
				return classifyHTTPSProbeSymptom(srvNote, status, target, httpsErr)
			}
			return fmt.Sprintf("80 端口%s返回 HTTP %d 跳转至 %s，但未提供静态验证文件", srvNote, status, target)
		}
		return fmt.Sprintf("80 端口%s返回 HTTP %d 跳转至 %s（公网 IP 未保留明文验证路径）", srvNote, status, target)
	}
	return fmt.Sprintf("80 端口%s返回 HTTP %d（未提供 /.well-known/acme-challenge/ 静态验证文件）", srvNote, status)
}

func classifyHTTPSProbeSymptom(srvNote string, status int, target string, httpsErr error) string {
	var netErr net.Error
	if errors.Is(httpsErr, context.DeadlineExceeded) || (errors.As(httpsErr, &netErr) && netErr.Timeout()) {
		return fmt.Sprintf("80 端口%s返回 HTTP %d 跳转至 %s，但 443 端口连接或握手超时（可能未放行 443 防火墙或安全组）", srvNote, status, target)
	}
	lower := strings.ToLower(httpsErr.Error())
	if strings.Contains(lower, "connection refused") || strings.Contains(lower, "actively refused") {
		return fmt.Sprintf("80 端口%s返回 HTTP %d 跳转至 %s，但 443 端口拒绝连接（当前未监听 443 服务）", srvNote, status, target)
	}
	return fmt.Sprintf("80 端口%s返回 HTTP %d 跳转至 %s，但 443 端口加密握手失败（当前反代未给该公网 IP 配置证书或放行明文验证路径）", srvNote, status, target)
}

func probeHTTPSHandshake(ctx context.Context, ip, httpsAddr, probePath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+ip+probePath, nil)
	if err != nil {
		return err
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp4", httpsAddr)
		},
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true},
	}
	res, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	return nil
}

func buildAutoFailureError(ctx context.Context, ip string, ports dockerPublication, sites []localSite) error {
	symptom := probePort80Symptom(ctx, ip, sites)
	var holder []string
	var gateways []string
	for _, c := range ports.httpTargets {
		holder = append(holder, c.displayName())
		for _, gw := range c.Gateways {
			if gw != "" && !containsString(gateways, gw) {
				gateways = append(gateways, gw)
			}
		}
	}
	var b strings.Builder
	b.WriteString("TCP 80 和 443 均已被占用，且未找到可直接复用的网站目录或可用的 Caddy 管理接口。")
	if len(holder) > 0 {
		b.WriteString(" 检测到 Docker 容器占用 80 端口：")
		b.WriteString(strings.Join(holder, "、"))
		b.WriteString("。")
	}
	b.WriteString(" 实测诊断：")
	b.WriteString(symptom)
	b.WriteString("。")
	if len(gateways) > 0 {
		fmt.Fprintf(&b, " 建议在菜单 9 选 [6] 反代转发协作（推荐监听 %s:18080，免重建容器/免挂载目录），按提示在反代放行 /.well-known/acme-challenge/。", gateways[0])
	} else {
		b.WriteString(" 建议在菜单 9 选 [6] 反代转发协作（推荐监听 127.0.0.1:18080，免改网站目录），或选 [4] 手动指定网站目录。")
	}
	b.WriteString(" 已保留原证书。")
	return errors.New(b.String())
}

func containsString(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}
