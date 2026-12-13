package main

import (
	"bytes"
	"context"
	"crypto"
	"os"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/ipcert"
)

func TestIPCertificateConsentAndIdentity(t *testing.T) {
	dir, account := t.TempDir(), t.TempDir()
	testIPCertificate(t, dir)
	var calls int
	var selected ipcert.Options
	issue := func(ctx context.Context, ip, folder string, signer crypto.Signer, opts ipcert.Options) ([]byte, error) {
		selected = opts
		calls++
		if ip != "127.0.0.1" || folder != account || signer == nil {
			t.Fatal("申请时使用的配置与入口不符")
		}
		return []byte("测试证书"), nil
	}
	var output bytes.Buffer
	args := []string{"--tls-dir", dir, "--account-dir", account, "--ip", "127.0.0.1"}
	for _, bad := range [][]string{args, append(args, "--agree-tos", "--ip", "127.0.0.2"), append(args, "--agree-tos", "--account-dir", "relative")} {
		if err := runIPCertificate(bad, &output, issue); err == nil || calls != 0 || output.Len() != 0 {
			t.Fatal("未确认协议或入口时不应提交申请")
		}
	}
	if err := runIPCertificate(append(args, "--agree-tos"), &output, issue); err != nil || calls != 1 || output.String() != "测试证书" {
		t.Fatalf("临时签发流程异常：%v，调用 %d 次", err, calls)
	}
	if _, err := os.Stat(filepath.Join(account, "account.pem")); !os.IsNotExist(err) {
		t.Fatal("测试不应执行实际证书申请")
	}
	if selected.Method != "auto" || selected.Webroot != "" {
		t.Fatal("旧命令应自动选取空闲端口")
	}
	for _, mode := range []string{"auto", "http", "alpn", "reuse", "caddy", "webroot", "relay"} {
		flags := append(args, "--agree-tos", "--validation", mode)
		if mode == "webroot" {
			flags = append(flags, "--webroot", dir)
		}
		if mode == "relay" {
			flags = append(flags, "--relay-listen", "127.0.0.1:18080")
		}
		if err := runIPCertificate(flags, &output, issue); err != nil {
			t.Errorf("验证方式 %s 无法传给签发器：%v", mode, err)
		}
		if selected.Method != mode || (mode == "webroot" && selected.Webroot != dir) || (mode == "relay" && selected.RelayListen != "127.0.0.1:18080") {
			t.Fatal("签发参数丢失")
		}
	}
	for _, extra := range [][]string{
		{"--validation", "invalid"},
		{"--validation", "webroot"},
		{"--validation", "webroot", "--webroot", "relative"},
		{"--webroot", dir},
		{"--validation", "relay"},
		{"--validation", "relay", "--webroot", dir},
		{"--validation", "caddy", "--relay-listen", "127.0.0.1:18080"},
	} {
		flags := append(append(args, "--agree-tos"), extra...)
		if err := runIPCertificate(flags, &output, issue); err == nil || calls != 8 {
			t.Fatal("不应使用无效参数提交订单")
		}
	}
}
