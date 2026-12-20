// 本文件为 S65 公网 IP 证书签发前置账号目录与密钥校验回归测试（S64-A32-04）。
package ipcert

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestS65A3204AccountValidationRunsBeforePrepare(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 0700 目录权限检查仅在类 Unix 平台生效")
	}

	// 场景 1：账号目录权限过宽（0755 非 0700）时，必须在 prepare（监听端口/Caddy 探测）之前即拦截。
	badDir := t.TempDir()
	if err := os.Chmod(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	prepareCalled := 0
	iss := issuer{
		opts: Options{Method: "http"},
		listen: func(ctx context.Context, addr string) (net.Listener, error) {
			prepareCalled++
			return nil, errors.New("不应执行到 listen")
		},
	}
	if _, err := iss.issue(t.Context(), testIP, badDir, testKey(t)); err == nil {
		t.Fatal("权限为 0755 的账号目录应被拦截")
	}
	if prepareCalled != 0 {
		t.Fatalf("S64-A32-04 账号目录校验未前置：prepare 仍被误调用 %d 次", prepareCalled)
	}

	// 场景 2：账号目录合法 0700，但 account.pem 与面板 signer 共用同一密钥，同样必须在 prepare 之前拦截。
	sameKeyDir := privateDir(t)
	sharedKey := testKey(t)
	raw, err := x509.MarshalECPrivateKey(sharedKey)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw})
	if err := os.WriteFile(filepath.Join(sameKeyDir, accountFile), pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	prepareCalled = 0
	if _, err := iss.issue(t.Context(), testIP, sameKeyDir, sharedKey); err == nil {
		t.Fatal("账号与面板共用密钥应被拦截")
	}
	if prepareCalled != 0 {
		t.Fatalf("S64-A32-04 账号密钥重复校验未前置：prepare 仍被误调用 %d 次", prepareCalled)
	}
}
