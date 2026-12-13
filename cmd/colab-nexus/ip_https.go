package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

type ipHTTPS struct {
	net.Listener
	leaf *x509.Certificate
}

// 每次启动都重新核验管理员状态。换库、恢复旧备份或证书异常时只保留回环入口。
func openIPHTTPS(ctx context.Context, settings core.Settings, svc *auth.Service) (*ipHTTPS, error) {
	port := os.Getenv("COLAB_NEXUS_IP_HTTPS_PORT")
	dir := os.Getenv("COLAB_NEXUS_IP_TLS_DIR")
	if port == "" && dir == "" {
		return nil, nil
	}
	if !settings.HasControl() || !net.ParseIP(settings.Host).IsLoopback() {
		return nil, errors.New("需要本机回环控制面")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1024 || n > 65535 || strconv.Itoa(n) != port || n == settings.Port || !filepath.IsAbs(dir) {
		return nil, errors.New("请检查独立 HTTPS 端口和证书目录")
	}
	host := os.Getenv("COLAB_NEXUS_IP_HTTPS_BIND")
	if host == "" {
		host = "0.0.0.0"
	} else if host != "127.0.0.1" {
		return nil, errors.New("隔离验证只允许指定 IPv4 回环地址")
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := svc.Status(ctx, "")
	if err != nil || !status.Initialized || status.UsingDefaultPassword {
		return nil, errors.New("未确认已设置独立管理员口令")
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if err != nil {
		return nil, errors.New("无法加载 IP 证书和匹配的私钥")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	now := time.Now()
	if err != nil || len(leaf.IPAddresses) == 0 || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return nil, errors.New("IP 证书无效或已过期")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(host, port))
	if err != nil {
		return nil, errors.New("无法监听独立 HTTPS 端口，请检查端口占用")
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	return &ipHTTPS{Listener: tls.NewListener(listener, cfg), leaf: leaf}, nil
}

// 两个监听由同一 http.Server 排水。回环 HTTP 沿用原来的代理配置，直接 TLS 请求只认连接对端。
func (ip *ipHTTPS) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			host, _, err := net.SplitHostPort(r.Host)
			if err != nil {
				host = r.Host
			}
			if net.ParseIP(host) == nil || ip.leaf.VerifyHostname(host) != nil {
				http.Error(w, "请使用安装菜单显示的 IP 地址访问", http.StatusMisdirectedRequest)
				return
			}
			if strings.EqualFold(path.Clean(r.URL.Path), "/api/auth/setup") {
				http.Error(w, "请在服务器本机初始化管理员", http.StatusForbidden)
				return
			}
			for header := range r.Header {
				if header == "Forwarded" || header == "X-Real-Ip" || strings.HasPrefix(header, "X-Forwarded-") {
					r.Header.Del(header)
				}
			}
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		next.ServeHTTP(w, r)
	})
}
