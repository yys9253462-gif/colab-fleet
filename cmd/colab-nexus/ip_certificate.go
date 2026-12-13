package main

import (
	"context"
	"crypto"
	"errors"
	"flag"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

type ipIssuer func(context.Context, string, string, crypto.Signer) ([]byte, error)

// runIPCertificate 供 VPS 安装器调用。仅向标准输出写公开证书链，由安装器验证后原子部署。
func runIPCertificate(args []string, output io.Writer, issue ipIssuer) error {
	fs := flag.NewFlagSet("ip-certificate", flag.ContinueOnError)
	ip := fs.String("ip", "", "现有 HTTPS 入口的公网 IPv4")
	tlsDir := fs.String("tls-dir", "", "现有公网 IP 证书目录")
	accountDir := fs.String("account-dir", "", "专用 ACME 账号目录")
	agreed := fs.Bool("agree-tos", false, "已同意 Let's Encrypt 订户协议")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if !*agreed {
		return errors.New("请先阅读并同意 Let's Encrypt 订户协议")
	}
	addr, err := netip.ParseAddr(*ip)
	if fs.NArg() != 0 || err != nil || !addr.Is4() || !filepath.IsAbs(*tlsDir) || !filepath.IsAbs(*accountDir) || filepath.Clean(*tlsDir) == filepath.Clean(*accountDir) {
		return errors.New("请提供正确的 IPv4 和独立的绝对路径")
	}
	for _, name := range []string{"cert.pem", "key.pem"} {
		if info, err := os.Lstat(filepath.Join(*tlsDir, name)); err != nil || !info.Mode().IsRegular() {
			return errors.New("公网 IP 入口文件无效")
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
	chain, err := issue(ctx, *ip, *accountDir, signer)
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
