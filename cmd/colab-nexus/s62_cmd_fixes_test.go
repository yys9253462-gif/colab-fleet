// 本文件为 S62 命令行入口（监听主机括号校验、migrate-v1 预检零污染/stdin 超长与互斥、属主护栏 fail-closed、
// cli-login 参数前移与校验、reset-admin 环境变量冲突、ip-certificate 软链与密钥热重载检测、信号可选解耦）的先红后绿回归测试。
package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/ipcert"
)

func TestS62ValidateListenHostRejectsUnbalancedBrackets(t *testing.T) {
	badHosts := []string{
		"[127.0.0.1",
		"127.0.0.1]",
		"]::1[",
		"[::1",
		"::1]",
		"[127.0.0.1]",
		"[]",
	}
	for _, h := range badHosts {
		if got, err := validateListenHost(h); err == nil {
			t.Fatalf("非法方括号主机 %q 应被拒绝，实际返回 %q", h, got)
		}
	}
	good := map[string]string{
		"127.0.0.1": "127.0.0.1",
		"::1":       "::1",
		"[::1]":     "::1",
		"localhost": "localhost",
	}
	for raw, want := range good {
		got, err := validateListenHost(raw)
		if err != nil || got != want {
			t.Fatalf("合法监听主机 %q 解析异常: got=%q want=%q err=%v", raw, got, want, err)
		}
	}
}

func TestS62MigrateV1PrecheckZeroTargetPollutionAndStdinHardening(t *testing.T) {
	origEnforce := enforceOwnerGuard
	enforceOwnerGuard = false
	t.Cleanup(func() { enforceOwnerGuard = origEnforce })

	// 1. 源目录不存在时，正式 migrate-v1 必须在初始化目标库/master.key 前预检失败，保持目标目录零文件污染。
	targetDir := filepath.Join(t.TempDir(), "clean-v2-target")
	t.Setenv("COLAB_NEXUS_DATA_DIR", targetDir)
	t.Setenv("COLAB_NEXUS_DB_PATH", filepath.Join(targetDir, "nexus_v2.db"))
	t.Setenv("COLAB_NEXUS_DATABASE_URL", "")
	t.Setenv("COLAB_NEXUS_MASTER_KEY", "")
	t.Setenv("COLAB_NEXUS_MODE", "live")

	missingSrc := filepath.Join(t.TempDir(), "no-such-v1")
	if err := runMigrateV1([]string{"--from", missingSrc}); err == nil {
		t.Fatal("不存在的源目录应返回错误")
	}
	assertDirZeroFiles(t, targetDir, "migrate-v1 源目录预检失败后的目标目录")

	// 2. --v1-master-key "" 与 --v1-master-key-stdin 同时传入必须触发互斥校验（即使显式值为空串）。
	err := runMigrateV1WithStdin([]string{"--from", missingSrc, "--v1-master-key", "", "--v1-master-key-stdin"}, strings.NewReader("FAKE-KEY\n"))
	if err == nil || !strings.Contains(err.Error(), "不能同时指定") {
		t.Fatalf("空值 --v1-master-key 与 --v1-master-key-stdin 共用应报错互斥，实际 err=%v", err)
	}

	// 3. 标准输入超过 4096 字节必须明确报错，严禁静默截断。
	oversized := strings.Repeat("K", 5000)
	err = runMigrateV1WithStdin([]string{"--from", missingSrc, "--v1-master-key-stdin"}, strings.NewReader(oversized))
	if err == nil || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("超过 4096 字节的标准输入主密钥必须报错拦截，实际 err=%v", err)
	}
}

func TestS62GuardCrossUserWriteOwnershipFailClosedAndCLILoginEnvValidation(t *testing.T) {
	origEUID := currentEUIDFunc
	origOwner := pathOwnerUIDFunc
	origUser := lookupUserNameFn
	origEnforce := enforceOwnerGuard
	t.Cleanup(func() {
		currentEUIDFunc = origEUID
		pathOwnerUIDFunc = origOwner
		lookupUserNameFn = origUser
		enforceOwnerGuard = origEnforce
	})

	// 1. pathOwnerUIDFunc 返回非 ErrNotExist 权限/IO 错时，guardCrossUserWriteOwnership 必须 fail-closed 报错。
	enforceOwnerGuard = true
	currentEUIDFunc = func() int { return 0 }
	pathOwnerUIDFunc = func(string) (int, bool, error) {
		return 0, false, errors.New("permission denied")
	}
	if err := guardCrossUserWriteOwnership("migrate-v1", "/var/lib/nexus"); err == nil {
		t.Fatal("属主探测遇权限/IO 异常时必须 fail-closed 报错，严禁静默放行")
	}

	// 2. validateCLILoginEnvID 必须在进入属主护栏前拦截路径穿越与非合法格式 envID。
	for _, badID := range []string{"../etc", "cli-short", "cli-UPPERCASE0000000000000000000000", "a/b", "cli-\x00abc"} {
		if err := validateCLILoginEnvID(badID); err == nil {
			t.Fatalf("非法 envID %q 应被提前拦截", badID)
		}
	}
	if err := validateCLILoginEnvID("cli-0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatalf("合法 envID 不应被误拦: %v", err)
	}
}

func TestS62ResetAdminRejectsDualEnvTargets(t *testing.T) {
	t.Setenv("COLAB_NEXUS_DATABASE_URL", "postgres://u:FAKE@127.0.0.1:5432/db")
	t.Setenv("COLAB_NEXUS_DB_PATH", filepath.Join(t.TempDir(), "nexus_v2.db"))
	var out bytes.Buffer
	err := runResetAdmin([]string{"--check"}, strings.NewReader(""), &out)
	if err == nil || !strings.Contains(err.Error(), "同时指定") {
		t.Fatalf("同时设置 COLAB_NEXUS_DATABASE_URL 与 COLAB_NEXUS_DB_PATH 应报错二选一，实际 err=%v", err)
	}
}

func TestS62IPTLSReloadDetectsKeyChangeAndCertSecurity(t *testing.T) {
	// 1. 验证 ipCertificates.get 监控 key.pem 变更（即使 cert.pem 未变化）。
	dir := t.TempDir()
	testIPCertificate(t, dir)
	certs, err := loadIPCertificates(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 用一把新私钥重写 key.pem（使其与 cert.pem 不再配对），同时触碰修改时间确保元信息不同。
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherDER, err := x509.MarshalECPrivateKey(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	otherPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: otherDER})
	keyPath := filepath.Join(dir, "key.pem")
	// 写一个与原 key.pem 不同大小的文件并推后 mtime。
	if err := os.WriteFile(keyPath, append(otherPEM, '\n', '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(keyPath, future, future)

	// 调用 get() 应检测到 key.pem 变更并尝试重读，因不配对而设置 retry 重试窗口！
	if _, err := certs.get(nil); err != nil {
		t.Fatalf("短暂不配对期间应保留旧有效证书不中断握手: %v", err)
	}
	if certs.retry.IsZero() {
		t.Fatal("单独变更 key.pem 后 ipCertificates.get 未感知变化（未进入重读与重试状态）")
	}

	// 2. 验证 ip-certificate 在类 Unix 下拦截权限过宽（0644）的 key.pem。
	if runtime.GOOS != "windows" {
		permDir := t.TempDir()
		accDir := t.TempDir()
		testIPCertificate(t, permDir)
		if err := os.Chmod(filepath.Join(permDir, "key.pem"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := runIPCertificate(
			[]string{"--ip", "127.0.0.1", "--tls-dir", permDir, "--account-dir", accDir, "--agree-tos"},
			&out,
			func(context.Context, string, string, crypto.Signer, ipcert.Options) ([]byte, error) {
				return []byte("cert"), nil
			},
		)
		if err == nil {
			t.Fatal("类 Unix 下对外可读（0644）的 key.pem 必须被 ip-certificate 安全拦截")
		}
	}

	// 3. 验证 writeFileAtomic 拒绝目标路径已是目录。
	targetIsDir := filepath.Join(t.TempDir(), "as-dir")
	if err := os.MkdirAll(targetIsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(targetIsDir, []byte("hello"), 0o644); err == nil {
		t.Fatal("writeFileAtomic 对已存在的目录路径应显式报错")
	}
	_ = big.NewInt(1)
}

func TestS62ServeOnListenerWithOptionsSkipSignals(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	settings := core.Settings{
		Host:     "127.0.0.1",
		Port:     ln.Addr().(*net.TCPAddr).Port,
		Role:     core.RoleAll,
		Mode:     core.ModeSimulation,
		DataDir:  dir,
		DBPath:   filepath.Join(dir, "serve_opt.db"),
		VaultDir: filepath.Join(dir, "vault"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan struct{})
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- serveOnListenerWithOptions(ctx, settings, ln, func() {
			close(readyCh)
		}, false)
	}()

	select {
	case <-readyCh:
	case err := <-doneCh:
		t.Fatalf("serveOnListenerWithOptions 提前退出: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("serveOnListenerWithOptions 启动超时")
	}
	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("取消父上下文后优雅停机失败: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("取消父上下文后停机超时")
	}
}
