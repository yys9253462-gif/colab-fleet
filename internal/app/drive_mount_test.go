package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 模拟 CLI 只接触本地测试目录。每个子进程发出不同的合成链接，逐次记录收到的回车。
func runDriveFixture(dir string) int {
	pid := os.Getpid()
	file := func(name string) string { return filepath.Join(dir, name) }
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 2
	}
	defer listener.Close()
	// 地址全部写完后再发布启动信号。父进程不能把刚创建的空文件当作有效地址。
	pending := file(fmt.Sprintf("pending-%d", pid))
	if err := os.WriteFile(pending, []byte(listener.Addr().String()), 0600); err != nil {
		return 2
	}
	if err := os.Rename(pending, file(fmt.Sprintf("started-%d", pid))); err != nil {
		return 2
	}
	exists := func(name string) bool { _, err := os.Stat(file(name)); return err == nil }
	defer os.WriteFile(file(fmt.Sprintf("exited-%d", pid)), nil, 0600)
	if exists("already-mounted") {
		return 0
	}
	deadline := time.Now().Add(7 * time.Second)
	for !exists("allow-url") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !exists("allow-url") {
		return 1
	}
	fmt.Printf("https://accounts.google.com/o/oauth2/auth?state=synthetic-private-%d\n", pid)
	go func() {
		scan := bufio.NewScanner(os.Stdin)
		for i := 1; scan.Scan(); i++ {
			os.WriteFile(file(fmt.Sprintf("enter-%d-%d", pid, i)), nil, 0600)
		}
	}()
	for time.Now().Before(deadline) {
		if exists("reject") {
			fmt.Fprintln(os.Stderr, "云盘拒绝本次测试授权")
			return 1
		}
		if exists("finish") && exists(fmt.Sprintf("enter-%d-1", pid)) {
			os.WriteFile(file(fmt.Sprintf("mounted-%d", pid)), nil, 0600)
			return 0
		}
		time.Sleep(5 * time.Millisecond)
	}
	return 1
}

func driveMountFixture(t *testing.T) (*colabRuntimeBridge, *colab.CLIProfile, string, string) {
	t.Helper()
	dir := privateCLITempDir(t)
	store, err := db.Open(t.Context(), filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	node := t.Name()
	if _, err := store.SQL.Exec(`INSERT INTO accounts (id,alias,email,tier,role,status,created_at,updated_at) VALUES ('a','测试','fixture@example.invalid','pro','compute','active','','')`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO pool_nodes (id,name,gpu_type,account_id,cli_session_name,last_heartbeat_at,created_at,updated_at) VALUES (?, '测试卡','T4','a','local-test-session','','','')`, node); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := colab.NewCLIProfile(bin, dir)
	if err != nil {
		t.Fatal(err)
	}
	b := newColabRuntimeBridge(store, nil, &accounts.Service{}, nil)
	b.cliVerifyCache["a"] = cliVerifyCacheEntry{expiresAt: time.Now().Add(time.Minute), profile: profile}
	t.Cleanup(func() { os.WriteFile(filepath.Join(dir, "reject"), nil, 0600) })
	return b, profile, dir, node
}

func driveSignal(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
		t.Fatal(err)
	}
}

func driveCount(dir, pattern string) int {
	files, _ := filepath.Glob(filepath.Join(dir, pattern))
	return len(files)
}

func waitDriveSignal(t *testing.T, dir, pattern string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pattern == "started-*" {
			files, err := filepath.Glob(filepath.Join(dir, pattern))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range files {
				addr, err := os.ReadFile(path)
				if err == nil && len(addr) > 0 {
					return
				}
			}
		} else if driveCount(dir, pattern) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("模拟 CLI 未到达预期阶段")
}

func TestDriveStartSignalWaitsForAddress(t *testing.T) {
	dir := t.TempDir()
	// 模拟测试子进程已创建信号文件、尚未写完监听地址的窗口。
	driveSignal(t, dir, "started-1")
	const addr = "127.0.0.1:12345"
	ready := make(chan error, 1)
	go func() {
		time.Sleep(60 * time.Millisecond)
		ready <- os.WriteFile(filepath.Join(dir, "started-1"), []byte(addr), 0600)
	}()
	waitDriveSignal(t, dir, "started-*")
	got, err := os.ReadFile(filepath.Join(dir, "started-1"))
	if writeErr := <-ready; writeErr != nil {
		t.Fatal(writeErr)
	}
	if err != nil || string(got) != addr {
		t.Fatal("未等到测试 CLI 地址写完就报告启动")
	}
}

func TestDriveMountBeginSharesPendingCLI(t *testing.T) {
	b, _, dir, node := driveMountFixture(t)
	type response struct {
		url string
		err error
	}
	replies := make(chan response, 2)
	begin := func() { u, err := b.BeginDriveMount(t.Context(), node); replies <- response{u, err} }
	go begin()
	waitDriveSignal(t, dir, "started-*")
	go begin()
	// 首次 CLI 仍未打印 URL，同时到来的第二个窗口应加入同一次请求。
	time.Sleep(250 * time.Millisecond)
	driveSignal(t, dir, "allow-url")
	first, second := <-replies, <-replies
	if first.err != nil || second.err != nil || first.url == "" || first.url != second.url || driveCount(dir, "started-*") != 1 {
		t.Errorf("同卡同时打开授权产生 %d 个进程，链接相同=%t", driveCount(dir, "started-*"), first.url == second.url)
	}
	driveSignal(t, dir, "finish")
	if err := b.FinishDriveMount(t.Context(), node); err != nil {
		t.Fatal("未能正常结束云盘挂载")
	}
}

func TestDriveMountFinishCanRetryAfterClientDeadline(t *testing.T) {
	b, _, dir, node := driveMountFixture(t)
	driveSignal(t, dir, "allow-url")
	firstURL, err := b.BeginDriveMount(t.Context(), node)
	if err != nil {
		t.Fatal("启动挂载失败")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- b.FinishDriveMount(ctx, node) }()
	waitDriveSignal(t, dir, "enter-*-1")
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("HTTP 等待取消后错误类型不符")
		}
	case <-time.After(600 * time.Millisecond):
		t.Error("HTTP 等待取消后挂载请求仍然阻塞")
	}
	nextURL, err := b.BeginDriveMount(t.Context(), node)
	if err != nil || nextURL != firstURL || driveCount(dir, "started-*") != 1 {
		t.Errorf("后台继续挂载时再次打开启动了 %d 个进程", driveCount(dir, "started-*"))
	}
	driveSignal(t, dir, "finish")
	if err := b.FinishDriveMount(t.Context(), node); err != nil {
		t.Error("重新等待原授权未返回挂载成功")
	}
	if n := driveCount(dir, "enter-*"); n != 1 {
		t.Errorf("同一次授权发送确认 %d 次", n)
	}
}

func TestDriveMountTimedOutContinueSendsOneConfirmation(t *testing.T) {
	_, profile, dir, _ := driveMountFixture(t)
	driveSignal(t, dir, "allow-url")
	m, err := profile.StartDriveMount("local-test-session", "/content/drive")
	if err != nil {
		t.Fatal("启动模拟 CLI 失败")
	}
	defer m.Close()
	if err := m.Continue(30 * time.Millisecond); err == nil {
		t.Fatal("尚未结束，预期等待超时")
	}
	result := make(chan error, 1)
	go func() { result <- m.Continue(3 * time.Second) }()
	time.Sleep(150 * time.Millisecond)
	driveSignal(t, dir, "finish")
	if err := <-result; err != nil {
		t.Error("重试等待没有返回成功")
	}
	if n := driveCount(dir, "enter-*"); n != 1 {
		t.Errorf("等待超时后重试发送确认 %d 次", n)
	}
}

func TestDriveMountFailureHidesAuthorizationURL(t *testing.T) {
	_, profile, dir, _ := driveMountFixture(t)
	driveSignal(t, dir, "allow-url")
	m, err := profile.StartDriveMount("local-test-session", "/content/drive")
	if err != nil {
		t.Fatal("启动模拟 CLI 失败")
	}
	defer m.Close()
	driveSignal(t, dir, "reject")
	err = m.Continue(2 * time.Second)
	if err == nil || strings.Contains(err.Error(), "synthetic-private") || strings.Contains(err.Error(), "accounts.google.com") || !strings.Contains(err.Error(), "云盘拒绝") {
		t.Fatal("错误摘要应保留原因并移除授权链接")
	}
}

func TestDriveMountBeginReplacesEndedCLI(t *testing.T) {
	b, _, dir, node := driveMountFixture(t)
	driveSignal(t, dir, "allow-url")
	first, err := b.BeginDriveMount(t.Context(), node)
	if err != nil || first == "" {
		t.Fatal("首次授权未启动")
	}
	driveSignal(t, dir, "reject")
	waitDriveSignal(t, dir, "exited-*")
	if err := os.Remove(filepath.Join(dir, "reject")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		u, err := b.BeginDriveMount(t.Context(), node)
		if err == nil && u != "" && u != first {
			driveSignal(t, dir, "finish")
			if err := b.FinishDriveMount(t.Context(), node); err != nil {
				t.Fatal("重试启动的授权未能结束")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("进程已退出，重新授权仍反复返回已失效的授权链接")
}

func TestDriveMountAlreadyMountedReturnsWithoutPrompt(t *testing.T) {
	b, _, dir, node := driveMountFixture(t)
	driveSignal(t, dir, "already-mounted")
	u, err := b.BeginDriveMount(t.Context(), node)
	if err != nil || u != "" {
		t.Fatal("免二次授权的挂载应直接成功")
	}
}

func TestApplicationCloseReapsDriveMountCLI(t *testing.T) {
	for _, phase := range []string{"启动中", "等待用户", "确认中"} {
		t.Run(phase, func(t *testing.T) {
			b, _, dir, node := driveMountFixture(t)
			app := &Application{Store: b.store, Training: training.NewService(b.store, nil, b, nil, dir, "live")}
			begin := make(chan error, 1)
			go func() { _, err := b.BeginDriveMount(t.Context(), node); begin <- err }()
			waitDriveSignal(t, dir, "started-*")
			files, _ := filepath.Glob(filepath.Join(dir, "started-*"))
			addr, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			alive := func() bool {
				conn, err := net.DialTimeout("tcp", string(addr), 200*time.Millisecond)
				if err != nil {
					return false
				}
				conn.Close()
				return true
			}
			if !alive() {
				t.Fatal("测试 CLI 尚未提供本地进程探针")
			}
			waiter := begin
			if phase != "启动中" {
				driveSignal(t, dir, "allow-url")
				if <-begin != nil {
					t.Fatal("未取得测试授权")
				}
				waiter = nil
			}
			if phase == "确认中" {
				waiter = make(chan error, 1)
				go func() { waiter <- b.FinishDriveMount(t.Context(), node) }()
				waitDriveSignal(t, dir, "enter-*-1")
			}
			if err := app.Close(); err != nil {
				t.Fatal(err)
			}
			if alive() {
				t.Error("Application.Close 已返回，授权子进程仍然存活")
			}
			if waiter != nil {
				select {
				case err := <-waiter:
					if err == nil {
						t.Error("关闭中的等待者收到虚假成功")
					}
				case <-time.After(500 * time.Millisecond):
					t.Error("应用关闭后等待授权的请求没有返回")
				}
			}
			// 旧程序复现失败时，也让本地验证子进程自行退出。
			driveSignal(t, dir, "reject")
			driveSignal(t, dir, "allow-url")
		})
	}
}

func TestDriveMountDifferentNodesStartIndependently(t *testing.T) {
	b, _, dir, first := driveMountFixture(t)
	second := first + "-second"
	if _, err := b.store.SQL.Exec(`INSERT INTO pool_nodes (id,name,gpu_type,account_id,cli_session_name,last_heartbeat_at,created_at,updated_at)
		VALUES (?, '第二张卡','T4','a','second-session','','','')`, second); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 2)
	for _, node := range []string{first, second} {
		go func() { _, err := b.BeginDriveMount(t.Context(), node); result <- err }()
	}
	deadline := time.Now().Add(2 * time.Second)
	for driveCount(dir, "started-*") != 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if driveCount(dir, "started-*") != 2 {
		t.Error("两张卡的 CLI 未能独立启动")
	}
	driveSignal(t, dir, "allow-url")
	for range 2 {
		if <-result != nil {
			t.Fatal("独立挂载启动失败")
		}
	}
	driveSignal(t, dir, "finish")
	for _, node := range []string{first, second} {
		if err := b.FinishDriveMount(t.Context(), node); err != nil {
			t.Fatal("独立挂载确认失败")
		}
	}
	app := &Application{Store: b.store, Training: training.NewService(b.store, nil, b, nil, dir, "live")}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	if driveCount(dir, "mounted-*") != 2 || driveCount(dir, "started-*") != 2 {
		t.Fatal("关闭应用改变了已经完成的挂载")
	}
}
