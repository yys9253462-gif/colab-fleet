package main

import (
	"context"
	"crypto"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/ipcert"
)

type ipIssuer func(context.Context, string, string, crypto.Signer, ipcert.Options) ([]byte, error)

// runIPCertificate 供 VPS 安装器调用。仅向标准输出写公开证书链，由安装器验证后原子部署。
func runIPCertificate(args []string, output io.Writer, issue ipIssuer) error {
	fs := flag.NewFlagSet("ip-certificate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ip := fs.String("ip", "", "现有 HTTPS 入口的公网 IPv4")
	tlsDir := fs.String("tls-dir", "", "现有公网 IP 证书目录")
	accountDir := fs.String("account-dir", "", "专用 ACME 账号目录")
	method := fs.String("validation", "auto", "验证方式：auto、http、alpn、reuse、caddy、webroot 或 relay")
	webroot := fs.String("webroot", "", "仅 webroot 模式使用的现有网站根目录")
	relayListen := fs.String("relay-listen", "", "仅 relay 模式使用的本机回环或私网监听地址（如 127.0.0.1:18080）")
	agreed := fs.Bool("agree-tos", false, "已同意 Let's Encrypt 订户协议")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(os.Stderr, "用法：colab-nexus ip-certificate --ip <公网IPv4> --tls-dir <证书目录> --account-dir <ACME目录> --agree-tos [--validation auto|http|alpn|reuse|caddy|webroot|relay] [--webroot <目录>] [--relay-listen <监听地址>]")
			return nil
		}
		return err
	}
	if !*agreed {
		return errors.New("请先阅读并同意 Let's Encrypt 订户协议")
	}
	switch *method {
	case "auto", "http", "alpn", "reuse", "caddy":
		if *webroot != "" {
			return errors.New("仅网站目录验证可以指定 --webroot")
		}
		if *relayListen != "" {
			return errors.New("仅反代转发协作可以指定 --relay-listen")
		}
	case "webroot":
		if *relayListen != "" {
			return errors.New("网站目录验证不能同时指定 --relay-listen")
		}
		if !filepath.IsAbs(*webroot) {
			return errors.New("网站目录验证需要 --webroot 指定现有网站根目录的绝对路径")
		}
	case "relay":
		if *webroot != "" {
			return errors.New("反代转发协作不能同时指定 --webroot")
		}
		if *relayListen == "" {
			return errors.New("反代转发协作需要 --relay-listen 指定本机监听地址")
		}
	default:
		return errors.New("验证方式必须是 auto、http、alpn、reuse、caddy、webroot 或 relay")
	}
	addr, err := netip.ParseAddr(*ip)
	if fs.NArg() != 0 || err != nil || !addr.Is4() || !filepath.IsAbs(*tlsDir) || !filepath.IsAbs(*accountDir) || filepath.Clean(*tlsDir) == filepath.Clean(*accountDir) {
		return errors.New("请提供正确的 IPv4 和独立的绝对路径")
	}
	if info, err := os.Lstat(*tlsDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("公网 IP 证书目录无效或为符号链接")
	}
	if info, err := os.Lstat(*accountDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("专用 ACME 账号目录无效或为符号链接")
		}
	} else if !os.IsNotExist(err) {
		return errors.New("无法检查专用 ACME 账号目录")
	}
	for _, name := range []string{"cert.pem", "key.pem"} {
		info, err := os.Lstat(filepath.Join(*tlsDir, name))
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("公网 IP 入口文件无效")
		}
		// 放行 0600（属主独占）与 install.sh 默认落盘的 0640（root 写、服务组只读），严禁组可写/可执行或其他用户任何权限（S64-A33-01）。
		if name == "key.pem" && runtime.GOOS != "windows" && info.Mode().Perm()&0o037 != 0 {
			return errors.New("公网 IP 入口私钥文件权限过宽，请将其收紧为 0600 或 0640（仅属主或服务组只读）后重试")
		}
	}
	pair, err := readIPPair(*tlsDir)
	if err != nil {
		return err
	}
	if len(pair.Leaf.IPAddresses) != 1 || pair.Leaf.VerifyHostname(*ip) != nil {
		return errors.New("现有证书与申请的公网 IP 不匹配")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return errors.New("当前入口不支持证书签名")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	chain, err := issue(ctx, *ip, *accountDir, signer, ipcert.Options{Method: *method, Webroot: *webroot, RelayListen: *relayListen})
	if err != nil {
		return err
	}
	if len(chain) == 0 {
		return errors.New("未收到证书链")
	}
	if n, err := output.Write(chain); err != nil || n != len(chain) {
		return errors.New("保存证书链失败")
	}
	return nil
}
