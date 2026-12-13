package main

import (
	"bytes"
	"context"
	"crypto"
	"os"
	"path/filepath"
	"testing"
)

func TestIPCertificateConsentAndIdentity(t *testing.T) {
	dir, account := t.TempDir(), t.TempDir()
	testIPCertificate(t, dir)
	var calls int
	issue := func(ctx context.Context, ip, folder string, signer crypto.Signer) ([]byte, error) {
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
}
