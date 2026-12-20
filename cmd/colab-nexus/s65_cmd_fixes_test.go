// 本文件为 S65 命令行运维与服务安全基线回归测试（S64-A32-01、S64-A32-06、SE-OPS-11/SE3-05）。
package main

import (
	"bytes"
	"context"
	"crypto"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/ipcert"
)

func TestS65DoctorAndResetCheckZeroWALPollutionOnStoppedDB(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "nexus_v2.db")

	st, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := auth.NewService(st, 24).SetupAdmin(ctx, "S65StoppedWALPass12!"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	t.Setenv("COLAB_NEXUS_DATABASE_URL", "")
	t.Setenv("COLAB_NEXUS_DATA_DIR", dataDir)
	t.Setenv("COLAB_NEXUS_DB_PATH", dbPath)
	t.Setenv("COLAB_NEXUS_HOST", "127.0.0.1")
	t.Setenv("COLAB_NEXUS_PORT", "8765")
	t.Setenv("COLAB_NEXUS_MODE", "simulation")

	out, err := captureStdout(t, func() error { return runDoctor(nil) })
	if err != nil {
		t.Fatalf("对干净停服 WAL 库运行 doctor 失败: %v\n输出:%s", err, out)
	}
	if !strings.Contains(out, "管理员初始化：true") {
		t.Fatalf("doctor 应准确读出管理员已初始化状态，实际输出:\n%s", out)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, statErr := os.Lstat(dbPath + suffix); !os.IsNotExist(statErr) {
			t.Fatalf("S64-A32-01 doctor 运行后凭空残留 %s", dbPath+suffix)
		}
	}

	var checkBuf bytes.Buffer
	if err := runResetAdmin([]string{"--check", "--db-path", dbPath}, strings.NewReader(""), &checkBuf); err != nil {
		t.Fatalf("reset-admin-password --check 失败: %v", err)
	}
	if !strings.Contains(checkBuf.String(), "管理员已初始化：true") {
		t.Fatalf("--check 应读出已初始化状态，实际:\n%s", checkBuf.String())
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, statErr := os.Lstat(dbPath + suffix); !os.IsNotExist(statErr) {
			t.Fatalf("S64-A32-01 reset-admin-password --check 运行后凭空残留 %s", dbPath+suffix)
		}
	}
}

func TestS65OpenIPHTTPSAcceptsBracketedIPv6Loopback(t *testing.T) {
	dir := t.TempDir()
	testIPCertificate(t, dir)
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	svc := auth.NewService(store, 24)
	if _, _, err := svc.SetupAdmin(ctx, "S65BracketedIPv6!"); err != nil {
		t.Fatal(err)
	}

	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	t.Setenv("COLAB_NEXUS_IP_HTTPS_BIND", "127.0.0.1")
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", dir)
	t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", strconv.Itoa(port))

	settings := core.Settings{Host: "[::1]", Port: 8765, Role: core.RoleControl, Mode: core.ModeSimulation}
	ln, err := openIPHTTPS(ctx, settings, svc)
	if ln != nil {
		_ = ln.Close()
	}
	if err != nil {
		t.Fatalf("S64-A32-06 Host=[::1] 与 ListenAddr 口径应一致并被视为回环地址，实际报错: %v", err)
	}
}

func TestS65ServeRejectsOversizedHTTPHeadersWith431(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	settings := core.Settings{
		Host: "127.0.0.1", Port: local.Addr().(*net.TCPAddr).Port,
		Role: core.RoleControl, Mode: core.ModeSimulation,
		DataDir: dir, DBPath: filepath.Join(dir, "maxhdr.db"), VaultDir: filepath.Join(dir, "vault"),
	}
	t.Setenv("COLAB_NEXUS_IP_HTTPS_PORT", "")
	t.Setenv("COLAB_NEXUS_IP_TLS_DIR", "")

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveOnListenerWithOptions(ctx, settings, local, func() { close(ready) }, false)
	}()
	select {
	case err := <-done:
		t.Fatalf("服务提前退出: %v", err)
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("等待测试服务就绪超时")
	}
	defer func() {
		cancel()
		<-done
	}()

	req, err := http.NewRequest(http.MethodGet, "http://"+local.Addr().String()+"/api/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Big-Header", strings.Repeat("a", 80<<10))
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("发送超大请求头失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("SE3-05 超过 64 KiB 请求头应返回 431 Request Header Fields Too Large，实际返回 %d", resp.StatusCode)
	}
}

func TestS65A3301IPCertificateAllows0640AndRejectsTooOpenKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 私钥权限检查仅在类 Unix 平台生效")
	}
	dir, account := t.TempDir(), t.TempDir()
	testIPCertificate(t, dir)
	keyPath := filepath.Join(dir, "key.pem")
	issue := func(ctx context.Context, ip, folder string, signer crypto.Signer, opts ipcert.Options) ([]byte, error) {
		return []byte("测试证书链"), nil
	}
	args := []string{"--tls-dir", dir, "--account-dir", account, "--ip", "127.0.0.1", "--agree-tos"}

	// install.sh 默认写入 0640（root:服务组只读），必须放行。
	for _, perm := range []os.FileMode{0o600, 0o640} {
		if err := os.Chmod(keyPath, perm); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := runIPCertificate(args, &out, issue); err != nil {
			t.Fatalf("S64-A33-01 合法私钥权限 %04o 被误拒: %v", perm, err)
		}
	}
	// 组可写（0660）或其他人可读（0644/0604）必须拒绝。
	for _, perm := range []os.FileMode{0o644, 0o660, 0o604} {
		if err := os.Chmod(keyPath, perm); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := runIPCertificate(args, &out, issue); err == nil {
			t.Fatalf("S64-A33-01 过宽私钥权限 %04o 未被拦截", perm)
		}
	}
}

func TestS65A3302IPCertificateHelpMentionsRelayListenAndWebroot(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = w
	runErr := runIPCertificate([]string{"--help"}, &bytes.Buffer{}, nil)
	_ = w.Close()
	os.Stderr = origStderr

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	_ = r.Close()

	if runErr != nil {
		t.Fatalf("ip-certificate --help 返回非预期错误: %v", runErr)
	}
	helpText := buf.String()
	if !strings.Contains(helpText, "relay-listen") || !strings.Contains(helpText, "webroot") {
		t.Fatalf("S64-A33-02 --help 缺少 --relay-listen 或 --webroot 导致 install.sh 能力探测必败，实际输出：%q", helpText)
	}
}
