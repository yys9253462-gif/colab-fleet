// 本文件针对工作台领域本轮全仓审计全部 6 项 P1 与 5 项 P2 修复提供真实行为回归验证。
package workbench

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func newR45TestEnv(t *testing.T, mode core.RuntimeMode, exec NodeExecutor, opts ...Option) (*db.Store, *auth.Service, *Service, chi.Router, string) {
	t.Helper()
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "r45_wb.db"), "")
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authSvc := auth.NewService(store, 24)
	token, _, err := authSvc.SetupAdmin(ctx, "FAKE-R45-WB-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化测试管理员失败: %v", err)
	}

	allOpts := []Option{WithDefaultMode(mode)}
	if exec != nil {
		allOpts = append(allOpts, WithExecutor(exec))
	}
	allOpts = append(allOpts, opts...)
	svc := NewService(store, allOpts...)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("工作台波次2A单测", "test"))
	RegisterRoutes(api, svc, authSvc)
	MountWS(r, svc, authSvc)

	now := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES
			('node-r45-a', '主测试卡', 'ssh', 'L4-24GB', 24, 2, 200, 20, 10, 0, 'running', ?, 0, ?, ?, ?),
			('node-r45-b', '副测试卡', 'ssh', 'T4-16GB', 16, 1, 200, 10, 5, 0, 'running', ?, 0, ?, ?, ?)`,
		string(mode), now, now, now, string(mode), now, now, now)
	if err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}
	return store, authSvc, svc, r, token
}

// TestR45P1ListFilesASCIIAndSurrogateFilterAndCap 验证目录列表在纯英文区域设置、孤立代理坏文件名及大目录截断下均稳定不崩溃。
func TestR45P1ListFilesASCIIAndSurrogateFilterAndCap(t *testing.T) {
	pyBin := findLocalPython(t)
	ctx := t.Context()

	capExec := &pythonCaptureExec{}
	_, _, svc, _, _ := newR45TestEnv(t, core.ModeLive, capExec)
	_, _ = svc.ListFiles(ctx, "node-r45-a", "")
	listScript := capExec.lastCode
	if listScript == "" {
		t.Fatal("未捕获到 ListFiles 远端脚本")
	}

	// 1. 纯英文标准输出编码 + 中文文件名 + 非法孤立代理文件名：输出必须为纯 ASCII 且安全跳过坏文件名。
	asciiHarness := `
import io, json, os, posixpath, stat, sys, types

class FakeStat:
    def __init__(self, is_dir=False, size=12):
        self.st_mode = (stat.S_IFDIR | 0o755) if is_dir else (stat.S_IFREG | 0o644)
        self.st_size = size
        self.st_mtime = 1700000000

script = sys.stdin.read()
entries = ["模型配置.yaml", "bad_\udce4_name.txt", "normal.txt", "子目录"]
raw_buf = io.BytesIO()
ascii_out = io.TextIOWrapper(raw_buf, encoding="ascii", errors="strict")

fake_os = types.SimpleNamespace(
    name="nt", sep="/",
    supports_dir_fd=set(),
    listdir=lambda _: list(entries),
    lstat=lambda p: FakeStat(is_dir=p.endswith("子目录")),
    path=types.SimpleNamespace(
        realpath=lambda p: "/work" if p == "." else posixpath.normpath(p),
        join=posixpath.join,
        isdir=lambda _: True,
    ),
)
old_os, old_stdout = sys.modules["os"], sys.stdout
sys.modules["os"] = fake_os
sys.stdout = ascii_out
try:
    exec(compile(script, "<list>", "exec"), {"__name__": "__main__"})
    ascii_out.flush()
finally:
    sys.modules["os"] = old_os
    sys.stdout = old_stdout

out_bytes = raw_buf.getvalue()
# 验证严格纯 ASCII 字节，不含任何高字节非 ASCII 内容。
out_bytes.decode("ascii")
sys.stdout.write(out_bytes.decode("ascii"))
`
	cmd := exec.CommandContext(ctx, pyBin, "-I", "-B", "-X", "utf8", "-c", asciiHarness)
	cmd.Stdin = strings.NewReader(listScript)
	outBytes, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("纯英文区域与孤立代理文件名场景下 ListFiles 崩溃: err=%v out=%s", runErr, string(outBytes))
	}

	// 交给 Go 端 ListFiles 反序列化，验证中文还原与跳过滤计数。
	svc.executor = NodeExecutorFunc(func(context.Context, NodeTarget, string, string, time.Duration) (ExecOutput, error) {
		return ExecOutput{Stdout: string(outBytes)}, nil
	})
	res, err := svc.ListFiles(ctx, "node-r45-a", "")
	if err != nil {
		t.Fatalf("ListFiles 解析纯 ASCII 编码输出失败: %v", err)
	}
	if res.SkippedInvalid != 1 || res.Truncated || res.Total != 3 || res.TotalEntries != 3 {
		t.Fatalf("目录列表元信息异常: %+v", res)
	}
	foundCN := false
	for _, it := range res.Items {
		if it.Name == "模型配置.yaml" {
			foundCN = true
		}
		if strings.Contains(it.Name, "bad_") {
			t.Fatalf("非法孤立代理文件名未被过滤: %+v", it)
		}
	}
	if !foundCN {
		t.Fatalf("中文文件名经 ASCII 转义反序列化后丢失: %+v", res.Items)
	}

	// 2. 大目录（超过 MaxRemoteListEntries）必须截断并标记 truncated=true，且 lstat 次数不得超上限。
	capHarness := fmt.Sprintf(`
import io, json, os, posixpath, stat, sys, types

class FakeStat:
    st_mode = stat.S_IFREG | 0o644
    st_size = 1
    st_mtime = 1700000000

script = sys.stdin.read()
entries = [f"item_{i:05d}.txt" for i in range(%d)]
lstat_count = 0
def fake_lstat(_):
    global lstat_count
    lstat_count += 1
    return FakeStat()

buf = io.StringIO()
fake_os = types.SimpleNamespace(
    name="nt", sep="/",
    supports_dir_fd=set(),
    listdir=lambda _: list(entries),
    lstat=fake_lstat,
    path=types.SimpleNamespace(
        realpath=lambda p: "/work" if p == "." else posixpath.normpath(p),
        join=posixpath.join,
        isdir=lambda _: True,
    ),
)
old_os, old_stdout = sys.modules["os"], sys.stdout
sys.modules["os"] = fake_os
sys.stdout = buf
try:
    exec(compile(script, "<list_cap>", "exec"), {"__name__": "__main__"})
finally:
    sys.modules["os"] = old_os
    sys.stdout = old_stdout

parsed = json.loads(buf.getvalue())
assert parsed["truncated"] is True, parsed
assert parsed["total_entries"] == %d, parsed
assert len(parsed["items"]) == %d, len(parsed["items"])
assert lstat_count == %d, lstat_count
print(buf.getvalue())
`, MaxRemoteListEntries+150, MaxRemoteListEntries+150, MaxRemoteListEntries, MaxRemoteListEntries)
	cmdCap := exec.CommandContext(ctx, pyBin, "-I", "-B", "-X", "utf8", "-c", capHarness)
	cmdCap.Stdin = strings.NewReader(listScript)
	capOut, capErr := cmdCap.CombinedOutput()
	if capErr != nil {
		t.Fatalf("大目录条目截断与 lstat 预算校验失败: err=%v out=%s", capErr, string(capOut))
	}
	svc.executor = NodeExecutorFunc(func(context.Context, NodeTarget, string, string, time.Duration) (ExecOutput, error) {
		return ExecOutput{Stdout: string(capOut)}, nil
	})
	capRes, err := svc.ListFiles(ctx, "node-r45-a", "")
	if err != nil || !capRes.Truncated || capRes.Total != MaxRemoteListEntries || capRes.TotalEntries != MaxRemoteListEntries+150 {
		t.Fatalf("Go 端目录截断标记解析异常: res=%+v err=%v", capRes, err)
	}
}

// TestR45P1SaveRemoteFileInPlaceSizeLimit 验证原地覆写大文件时拒绝无上限备份复制并返回 413。
func TestR45P1SaveRemoteFileInPlaceSizeLimit(t *testing.T) {
	pyBin := findLocalPython(t)
	ctx := t.Context()

	// 1. 虚拟 POSIX dir_fd 路径：nlink=2 且原文件 > 10 MiB，必须报 IN_PLACE_FILE_TOO_LARGE 且零备份拷贝。
	posixHarness := `
import errno, io, os, posixpath, shutil, stat, sys, tempfile, types, uuid

O_RDONLY, O_WRONLY, O_RDWR = 0, 1, 2
O_CREAT, O_EXCL = 0x40, 0x80
O_NOFOLLOW, O_NONBLOCK, O_DIRECTORY, O_CLOEXEC = 0x20000, 0x800, 0x10000, 0x80000

class FakeStat:
    def __init__(self, mode, size=0, nlink=1):
        self.st_mode = mode
        self.st_dev = self.st_ino = 1
        self.st_size = size
        self.st_nlink = nlink
        self.st_uid = self.st_gid = 1000
        self.st_mtime = 1700000000

backup_created = False
fds = {10: {"path": "/work", "kind": "dir"}}
next_fd = 20
files = {"/work/huge.bin": bytearray(b"X" * 32)}

def resolve(p, dir_fd):
    if dir_fd is None:
        return posixpath.normpath(p)
    return posixpath.normpath(posixpath.join(fds[dir_fd]["path"], p))

def fake_lstat(p, dir_fd=None):
    full = resolve(p, dir_fd)
    if full == "/work":
        return FakeStat(stat.S_IFDIR | 0o755)
    if full == "/work/huge.bin":
        return FakeStat(stat.S_IFREG | 0o644, size=10 * 1024 * 1024 + 1, nlink=2)
    if full in files:
        return FakeStat(stat.S_IFREG | 0o644, size=len(files[full]), nlink=1)
    raise FileNotFoundError(errno.ENOENT, "missing", full)

def fake_open(p, flags, mode=0o777, dir_fd=None):
    global next_fd, backup_created
    full = resolve(p, dir_fd)
    if ".nexus-restore-" in full:
        backup_created = True
    if flags & O_DIRECTORY:
        fd = next_fd; next_fd += 1
        fds[fd] = {"path": full, "kind": "dir"}
        return fd
    if flags & O_CREAT:
        files[full] = bytearray()
    fd = next_fd; next_fd += 1
    fds[fd] = {"path": full, "kind": "file"}
    return fd

def fake_fstat(fd):
    return fake_lstat(fds[fd]["path"])

def fake_close(fd):
    fds.pop(fd, None)

def fake_unlink(p, dir_fd=None):
    files.pop(resolve(p, dir_fd), None)

fake_os = types.SimpleNamespace(
    name="posix", sep="/", SEEK_SET=0,
    O_RDONLY=O_RDONLY, O_WRONLY=O_WRONLY, O_RDWR=O_RDWR, O_CREAT=O_CREAT, O_EXCL=O_EXCL,
    O_NOFOLLOW=O_NOFOLLOW, O_NONBLOCK=O_NONBLOCK, O_DIRECTORY=O_DIRECTORY, O_CLOEXEC=O_CLOEXEC,
    open=fake_open, lstat=fake_lstat, fstat=fake_fstat, close=fake_close, unlink=fake_unlink,
    fsync=lambda _: None, urandom=os.urandom,
    path=types.SimpleNamespace(
        samestat=os.path.samestat, realpath=lambda p: "/work" if p == "." else posixpath.normpath(p),
        isabs=posixpath.isabs,
    ),
)
fake_os.supports_dir_fd = {fake_os.open}
fake_fcntl = types.SimpleNamespace(LOCK_EX=2, flock=lambda fd, op: None)

script = sys.stdin.read() + "\nsave_file('Lg==', 'aHVnZS5iaW4=', 4, '', '')\n"
old_os, old_fcntl, old_stdin = sys.modules["os"], sys.modules.get("fcntl"), sys.stdin
sys.modules["os"] = fake_os
sys.modules["fcntl"] = fake_fcntl
sys.stdin = types.SimpleNamespace(buffer=io.BytesIO(b"tiny"))
try:
    try:
        exec(compile(script, "<save>", "exec"), {"__name__": "__main__"})
    except SystemExit as e:
        assert str(e.code) == "IN_PLACE_FILE_TOO_LARGE", str(e.code)
    else:
        raise AssertionError("原地覆写超大文件未被拦截")
finally:
    sys.modules["os"] = old_os
    if old_fcntl is None:
        sys.modules.pop("fcntl", None)
    else:
        sys.modules["fcntl"] = old_fcntl
    sys.stdin = old_stdin
assert not backup_created, "拒绝超大文件原地覆写时不应创建备份文件"
print("OK")
`
	cmd := exec.CommandContext(ctx, pyBin, "-I", "-B", "-X", "utf8", "-c", posixHarness)
	cmd.Stdin = strings.NewReader(saveRemoteFileScript)
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("POSIX 原地覆写大文件体积护栏失败: err=%v out=%s", err, string(out))
	}

	// 2. 真实磁盘端到端 HTTP 接口：硬链接大文件（>10 MiB）尝试覆盖必须返回 HTTP 413 且无残留备份。
	rootDir := t.TempDir()
	hugePath := filepath.Join(rootDir, "huge.log")
	aliasPath := filepath.Join(rootDir, "huge_alias.log")
	f, err := os.Create(hugePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxRemoteFileSizeBytes + 64); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if err := os.Link(hugePath, aliasPath); err != nil {
		t.Skipf("当前文件系统不支持硬链接: %v", err)
	}

	_, _, _, router, token := newR45TestEnv(t, core.ModeLive, localPyExec{dir: rootDir, python: pyBin})
	body, _ := json.Marshal(RemoteFileWriteInput{Path: "huge.log", Content: "tiny"})
	req := httptest.NewRequest(http.MethodPut, "/api/workbench/node-r45-a/files/content", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("原地覆写超大硬链接文件应返 413，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if backups, _ := filepath.Glob(filepath.Join(rootDir, ".nexus-restore-*")); len(backups) != 0 {
		t.Fatalf("拒写超大文件后残留临时备份: %v", backups)
	}
}

// TestR45P1WSTerminalShutdownCloseOrderTimeoutAndBgWGIsolation 验证停机稳定下发 1001、半开连接限时释放及卡死命令不阻塞会话清理。
func TestR45P1WSTerminalShutdownCloseOrderTimeoutAndBgWGIsolation(t *testing.T) {
	t.Run("停机稳定下发1001关闭码不丢失为1006", func(t *testing.T) {
		for round := 0; round < 6; round++ {
			_, authSvc, svc, router, token := newR45TestEnv(t, core.ModeSimulation, nil)
			srv := httptest.NewServer(router)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)

			ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
			if err != nil {
				srv.Close()
				cancel()
				t.Fatal(err)
			}
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/workbench/ws/node-r45-a?ticket=" + ticket
			conn, _, err := websocket.Dial(ctx, wsURL, nil)
			if err != nil {
				srv.Close()
				cancel()
				t.Fatalf("第 %d 轮建连失败: %v", round, err)
			}
			// 消费欢迎帧。
			if _, _, err := conn.Read(ctx); err != nil {
				_ = conn.CloseNow()
				srv.Close()
				cancel()
				t.Fatal(err)
			}
			// 启动停机排水，客户端持续读取应精确收到 StatusGoingAway(1001)。
			drainCh := make(chan bool, 1)
			go func() {
				drainCh <- svc.ShutdownWithTimeout(2 * time.Second)
			}()
			_, _, readErr := conn.Read(ctx)
			status := websocket.CloseStatus(readErr)
			_ = conn.CloseNow()
			drained := <-drainCh
			srv.Close()
			cancel()

			if status != websocket.StatusGoingAway {
				t.Fatalf("第 %d 轮停机关闭码期望 StatusGoingAway(1001)，实际 %v (err=%v)", round, status, readErr)
			}
			if !drained {
				t.Fatalf("第 %d 轮停机排水未在预算内完成", round)
			}
		}
	})

	t.Run("半开连接在短关闭超时后立即释放不耗尽停机预算", func(t *testing.T) {
		origClose := terminalCloseTimeout
		terminalCloseTimeout = 120 * time.Millisecond
		t.Cleanup(func() { terminalCloseTimeout = origClose })

		_, authSvc, svc, router, token := newR45TestEnv(t, core.ModeSimulation, nil)
		srv := httptest.NewServer(router)
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
		if err != nil {
			t.Fatal(err)
		}
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/workbench/ws/node-r45-a?ticket="+ticket, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		// 读完欢迎帧后不再读取，模拟半开失联客户端不回关闭确认帧。
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		ok := svc.ShutdownWithTimeout(1200 * time.Millisecond)
		elapsed := time.Since(start)
		if !ok {
			t.Fatalf("半开连接阻塞了停机排水（耗时 %v）", elapsed)
		}
		if elapsed > 900*time.Millisecond {
			t.Fatalf("半开连接释放过慢（耗时 %v），疑似仍阻塞于默认 5 秒关闭握手", elapsed)
		}
	})

	t.Run("卡死命令超出排水窗口后立即释放会话登记与槽位", func(t *testing.T) {
		origDrain := terminalExecDrainTimeout
		origClose := terminalCloseTimeout
		terminalExecDrainTimeout = 50 * time.Millisecond
		terminalCloseTimeout = 80 * time.Millisecond
		t.Cleanup(func() {
			terminalExecDrainTimeout = origDrain
			terminalCloseTimeout = origClose
		})

		entered := make(chan struct{})
		releaseHung := make(chan struct{})
		hungExec := NodeExecutorFunc(func(_ context.Context, _ NodeTarget, _, _ string, _ time.Duration) (ExecOutput, error) {
			close(entered)
			// 刻意无视 ctx.Done() 模拟远端底层调用卡死，直到测试放行。
			<-releaseHung
			return ExecOutput{ExitCode: 137}, context.Canceled
		})

		_, authSvc, svc, router, token := newR45TestEnv(t, core.ModeLive, hungExec)
		srv := httptest.NewServer(router)
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
		if err != nil {
			t.Fatal(err)
		}
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/workbench/ws/node-r45-a?ticket="+ticket, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"hang_forever"}`)); err != nil {
			t.Fatal(err)
		}
		<-entered

		// 客户端立刻断开：会话必须在 drainExec 超时窗口（50ms）后迅速退出并清理登记槽位，绝不能被会话级 bgWG 死锁！
		_ = conn.CloseNow()
		deadline := time.Now().Add(600 * time.Millisecond)
		for svc.activeTerminalCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(15 * time.Millisecond)
		}
		if got := svc.activeTerminalCount(); got != 0 {
			close(releaseHung)
			t.Fatalf("卡死命令阻塞了已断连终端的槽位回收，剩余登记数=%d", got)
		}
		// 同时服务级 bgWG 仍应追踪在途命令，直至其真正结束。
		if svc.ShutdownWithTimeout(60 * time.Millisecond) {
			close(releaseHung)
			t.Fatal("卡死命令尚未结束前，服务级排水不应提前宣告完成")
		}
		close(releaseHung)
		if !svc.ShutdownWithTimeout(1 * time.Second) {
			t.Fatal("释放卡死命令后服务级排水未收敛")
		}
	})
}

// TestR45P1WSTerminalConcurrencyLimitsAndStrictOriginCheck 验证并发连接上限、单节点并发执行护栏与严格来源头白名单校验。
func TestR45P1WSTerminalConcurrencyLimitsAndStrictOriginCheck(t *testing.T) {
	t.Run("来源头白名单拦截跨站连接且不消耗一次性流票据", func(t *testing.T) {
		_, authSvc, _, router, token := newR45TestEnv(
			t, core.ModeSimulation, nil,
			WithAllowedWSOrigins("https://trusted-panel.example"),
		)
		srv := httptest.NewServer(router)
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/workbench/ws/node-r45-a"

		ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
		if err != nil {
			t.Fatal(err)
		}

		// 1. 恶意跨站 Origin、null Origin、前缀冒充 Origin 全部返 403，且不消耗一次性票据。
		for _, badOrigin := range []string{
			"https://evil.example",
			"null",
			"https://trusted-panel.example.evil.com",
			"javascript://trusted-panel.example",
		} {
			_, resp, dialErr := websocket.Dial(ctx, wsBase+"?ticket="+ticket, &websocket.DialOptions{
				HTTPHeader: http.Header{"Origin": []string{badOrigin}},
			})
			if dialErr == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("非法来源 %q 应被 403 拒绝，实际 err=%v resp=%v", badOrigin, dialErr, resp)
			}
		}

		// 2. 同一张票据仍完好未被消耗，使用受信任白名单来源可成功升级建连。
		connTrusted, respOK, err := websocket.Dial(ctx, wsBase+"?ticket="+ticket, &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": []string{"https://trusted-panel.example"}},
		})
		if err != nil || respOK.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("受信任白名单来源应放行且原票据应未被非法来源消耗，实际 err=%v resp=%v", err, respOK)
		}
		_ = connTrusted.CloseNow()

		// 3. 同源 Origin 与无 Origin 头均正常放行。
		connSame, respSame, err := websocket.Dial(ctx, wsBase, &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Authorization": []string{"Bearer " + token},
				"Origin":        []string{srv.URL},
			},
		})
		if err != nil || respSame.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("同源 Origin 应放行，实际 err=%v resp=%v", err, respSame)
		}
		_ = connSame.CloseNow()
	})

	t.Run("IPv6字面量同源与白名单放行且非法方括号域名拦截", func(t *testing.T) {
		// 1. 直接核验 parseExactOrigin：放行合法 IPv6 字面量，拦截非 IPv6 通配符与非法方括号主机名。
		for _, tc := range []struct {
			raw      string
			wantS    string
			wantNorm string
		}{
			{"http://[::1]:8080", "http", "[::1]:8080"},
			{"https://[2001:db8::1]:8443", "https", "[2001:db8::1]:8443"},
			{"http://[::1]", "http", "::1"},
			{"http://[::1]:80", "http", "::1"},
			{"https://[2001:db8::1]:443", "https", "2001:db8::1"},
		} {
			s, nh, _, ok := parseExactOrigin(tc.raw)
			if !ok || s != tc.wantS || nh != tc.wantNorm {
				t.Fatalf("合法 IPv6 来源 %q 应放行且规范化为 (%q,%q)，实际 ok=%v (%q,%q)", tc.raw, tc.wantS, tc.wantNorm, ok, s, nh)
			}
		}
		for _, bad := range []string{
			"https://[evil].example.com",
			"https://a[bc].example.com:8080",
			"http://[127.0.0.1]:8080",
			"http://[::1][x]:8080",
			"https://*.example.com",
			"https://evil?.example.com",
		} {
			if s, nh, rh, ok := parseExactOrigin(bad); ok {
				t.Fatalf("非法含通配符或方括号的来源 %q 必须被拒绝，实际却放行 (%q,%q,%q)", bad, s, nh, rh)
			}
		}

		// 2. 校验 IPv6 直连同源（含 TLS 降级保护）。
		_, authSvc, svc, router, token := newR45TestEnv(
			t, core.ModeSimulation, nil,
			WithAllowedWSOrigins("https://[2001:db8::1]:8443", "http://[::1]:8080"),
		)
		reqIPv6Same := httptest.NewRequest(http.MethodGet, "http://[::1]:8080/api/workbench/ws/node-r45-a", nil)
		reqIPv6Same.Host = "[::1]:8080"
		reqIPv6Same.Header.Set("Origin", "http://[::1]:8080")
		if patterns, allowed := svc.validateWSOrigin(reqIPv6Same); !allowed || len(patterns) != 1 {
			t.Fatalf("IPv6 同源校验应放行，实际 allowed=%v patterns=%v", allowed, patterns)
		}
		reqIPv6TLS := httptest.NewRequest(http.MethodGet, "https://[2001:db8::1]:8443/api/workbench/ws/node-r45-a", nil)
		reqIPv6TLS.Host = "[2001:db8::1]:8443"
		reqIPv6TLS.TLS = &tls.ConnectionState{}
		reqIPv6TLS.Header.Set("Origin", "https://[2001:db8::1]:8443")
		if _, allowed := svc.validateWSOrigin(reqIPv6TLS); !allowed {
			t.Fatal("IPv6 HTTPS 同源应放行")
		}
		reqIPv6Downgrade := httptest.NewRequest(http.MethodGet, "https://[2001:db8::1]:8443/api/workbench/ws/node-r45-a", nil)
		reqIPv6Downgrade.Host = "[2001:db8::1]:8443"
		reqIPv6Downgrade.TLS = &tls.ConnectionState{}
		reqIPv6Downgrade.Header.Set("Origin", "http://[2001:db8::1]:8443")
		if _, allowed := svc.validateWSOrigin(reqIPv6Downgrade); allowed {
			t.Fatal("IPv6 HTTPS 直连不允许明文 http 同源降级")
		}

		// 3. 端到端白名单握手：验证转义模式经 coder/websocket.Accept 后放行合法 IPv6 白名单并拒绝非法含方括号域名。
		srv := httptest.NewServer(router)
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/workbench/ws/node-r45-a"

		ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
		if err != nil {
			t.Fatal(err)
		}
		for _, badOrigin := range []string{
			"https://[evil].example.com",
			"https://a[bc].example.com",
			"http://[127.0.0.1]:8080",
			"https://[2001:db8::1]:9443",
		} {
			_, resp, dialErr := websocket.Dial(ctx, wsBase+"?ticket="+ticket, &websocket.DialOptions{
				HTTPHeader: http.Header{"Origin": []string{badOrigin}},
			})
			if dialErr == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("非法或未授权来源 %q 应返 403，实际 err=%v resp=%v", badOrigin, dialErr, resp)
			}
		}

		// 同一张票据未被非法来源消耗，合法 IPv6 白名单可端到端建连。
		connV6WL, respV6WL, err := websocket.Dial(ctx, wsBase+"?ticket="+ticket, &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": []string{"https://[2001:db8::1]:8443"}},
		})
		if err != nil || respV6WL.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("IPv6 白名单来源应端到端握手放行，实际 err=%v resp=%v", err, respV6WL)
		}
		_ = connV6WL.CloseNow()

		connV6WL2, respV6WL2, err := websocket.Dial(ctx, wsBase, &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Authorization": []string{"Bearer " + token},
				"Origin":        []string{"http://[::1]:8080"},
			},
		})
		if err != nil || respV6WL2.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("IPv6 本地回环白名单来源应放行，实际 err=%v resp=%v", err, respV6WL2)
		}
		_ = connV6WL2.CloseNow()

		// 4. 真实 IPv6 回环监听同源握手（若宿主机支持 tcp6 [::1]）。
		if ln6, listenErr := net.Listen("tcp6", "[::1]:0"); listenErr == nil {
			_, _, _, routerSame6, tokenSame6 := newR45TestEnv(t, core.ModeSimulation, nil)
			srv6 := httptest.NewUnstartedServer(routerSame6)
			srv6.Listener = ln6
			srv6.Start()
			defer srv6.Close()

			ctx6, cancel6 := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel6()
			ws6URL := "ws" + strings.TrimPrefix(srv6.URL, "http") + "/api/workbench/ws/node-r45-a"
			connSame6, respSame6, dialErr6 := websocket.Dial(ctx6, ws6URL, &websocket.DialOptions{
				HTTPHeader: http.Header{
					"Authorization": []string{"Bearer " + tokenSame6},
					"Origin":        []string{srv6.URL},
				},
			})
			if dialErr6 != nil || respSame6.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("IPv6 同源实连 %s 应握手放行，实际 err=%v resp=%v", srv6.URL, dialErr6, respSame6)
			}
			_ = connSame6.CloseNow()
		}
	})

	t.Run("单会话与全局并发终端连接超限返429且断开后恢复", func(t *testing.T) {
		_, authSvc, _, router, tokenA := newR45TestEnv(
			t, core.ModeSimulation, nil,
			WithTerminalLimits(2, 3, 3),
		)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		tokenB, _, _, err := authSvc.Login(ctx, "FAKE-R45-WB-ADMIN-PASS-TEST-ONLY", "127.0.0.1")
		if err != nil {
			t.Fatalf("登录第二会话失败: %v", err)
		}
		srv := httptest.NewServer(router)
		defer srv.Close()
		wsBaseA := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/workbench/ws/node-r45-a"
		wsBaseB := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/workbench/ws/node-r45-b"

		dialAuth := func(u, tok string) (*websocket.Conn, *http.Response, error) {
			return websocket.Dial(ctx, u, &websocket.DialOptions{
				HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
			})
		}

		c1, _, err := dialAuth(wsBaseA, tokenA)
		if err != nil {
			t.Fatal(err)
		}
		defer c1.CloseNow()
		_, _, _ = c1.Read(ctx)

		c2, _, err := dialAuth(wsBaseA, tokenA)
		if err != nil {
			t.Fatal(err)
		}
		defer c2.CloseNow()
		_, _, _ = c2.Read(ctx)

		// 会话 A 第 3 条连接触及单会话上限（2），必须返回 429 并附带 Retry-After。
		_, respSessLimit, err := dialAuth(wsBaseB, tokenA)
		if err == nil || respSessLimit == nil || respSessLimit.StatusCode != http.StatusTooManyRequests || respSessLimit.Header.Get("Retry-After") == "" {
			t.Fatalf("超出单会话上限应返 429 与 Retry-After，实际 err=%v resp=%v", err, respSessLimit)
		}

		// 会话 B 连第 3 条（占满全局上限 3），随后第 4 条必被全局上限 429 拦截。
		c3, _, err := dialAuth(wsBaseB, tokenB)
		if err != nil {
			t.Fatal(err)
		}
		defer c3.CloseNow()
		_, _, _ = c3.Read(ctx)

		_, respGlobalLimit, err := dialAuth(wsBaseB, tokenB)
		if err == nil || respGlobalLimit == nil || respGlobalLimit.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("超出全局上限应返 429，实际 err=%v resp=%v", err, respGlobalLimit)
		}

		// 释放一条会话 A 的连接后，重新建连应恢复成功。
		_ = c1.CloseNow()
		deadline := time.Now().Add(2 * time.Second)
		var cReopen *websocket.Conn
		for time.Now().Before(deadline) {
			cReopen, _, err = dialAuth(wsBaseA, tokenA)
			if err == nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("释放已有终端连接后仍无法恢复建连: %v", err)
		}
		_ = cReopen.CloseNow()
	})

	t.Run("单节点并发命令执行上限返429保护远端会话槽", func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		slowExec := NodeExecutorFunc(func(_ context.Context, _ NodeTarget, _, _ string, _ time.Duration) (ExecOutput, error) {
			entered <- struct{}{}
			<-release
			return ExecOutput{Stdout: "ok\n"}, nil
		})
		_, _, _, router, token := newR45TestEnv(t, core.ModeLive, slowExec, WithMaxConcurrentExecPerNode(2))

		doExec := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/api/workbench/node-r45-a/exec", strings.NewReader(`{"language":"bash","code":"echo hi"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = doExec()
			}()
		}
		<-entered
		<-entered

		busyRec := doExec()
		close(release)
		wg.Wait()
		if busyRec.Code != http.StatusTooManyRequests {
			t.Fatalf("单节点并发执行超限应返 429，实际 %d body=%s", busyRec.Code, busyRec.Body.String())
		}
	})
}

// TestR45P1SaveRemoteFileDeferredMkdirExclusiveAndFallbackSafety 验证延迟建目录、排他新建竞态、无硬链接加锁与回退侧信道修复。
func TestR45P1SaveRemoteFileDeferredMkdirExclusiveAndFallbackSafety(t *testing.T) {
	pyBin := findLocalPython(t)
	ctx := t.Context()

	// 1. 实盘 fallback 路径：携带旧乐观锁写入已删嵌套路径，必须返 409 且绝不重建空目录树。
	rootDir := t.TempDir()
	_, _, _, router, token := newR45TestEnv(t, core.ModeLive, localPyExec{dir: rootDir, python: pyBin})
	staleBody, _ := json.Marshal(RemoteFileWriteInput{
		Path:         "ghost/nested/deleted.txt",
		Content:      "stale",
		ExpectedETag: "0000000000000000000000000000000000000000000000000000000000000000",
	})
	req := httptest.NewRequest(http.MethodPut, "/api/workbench/node-r45-a/files/content", bytes.NewReader(staleBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("旧乐观锁向已删路径保存应返 409，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if _, statErr := os.Stat(filepath.Join(rootDir, "ghost")); !os.IsNotExist(statErr) {
		t.Fatalf("冲突保存不应在远端重建空目录树 ghost，statErr=%v", statErr)
	}

	// 2. 虚拟 POSIX dir_fd 与 fallback 综合验证：
	//    a) 携带旧乐观锁保存不存在嵌套路径零 mkdir；
	//    b) expected_etag=="new" 在预检后并发出现目录/只读文件仍走原子排他发布报 VERSION_CONFLICT；
	//    c) 不支持硬链接回退分支先加 LOCK_EX 再拷贝，且复制失败时目标已被删不掩盖原始 OSError；
	//    d) 非原地覆盖只读文件（O_RDWR 会拒）走 O_RDONLY 加锁并 replace 成功；
	//    e) fallback 模式先越界检查再 lexists，绝不探测外部路径。
	harness := `
import errno, io, json, os, posixpath, shutil, stat, sys, tempfile, types, uuid

O_RDONLY, O_WRONLY, O_RDWR = 0, 1, 2
O_CREAT, O_EXCL = 0x40, 0x80
O_NOFOLLOW, O_NONBLOCK, O_DIRECTORY, O_CLOEXEC = 0x20000, 0x800, 0x10000, 0x80000

class FakeStat:
    def __init__(self, mode, size=0, nlink=1, ino=1):
        self.st_mode = mode
        self.st_dev = 1
        self.st_ino = ino
        self.st_size = size
        self.st_nlink = nlink
        self.st_uid = self.st_gid = 1000
        self.st_mtime = 1700000000

class MiniPOSIX:
    def __init__(self):
        self.dirs = {"/work"}
        self.files = {"/work/ro.txt": bytearray(b"old")}
        self.readonly = {"/work/ro.txt"}
        self.inos = {"/work/ro.txt": 11}
        self.next_ino = 100
        self.fds = {}
        self.next_fd = 10
        self.mkdirs = []
        self.locks = []
        self.on_link = None
        self.fail_copy_and_vanish = False

    def _p(self, p, dir_fd):
        if dir_fd is None:
            return posixpath.normpath(p)
        return posixpath.normpath(posixpath.join(self.fds[dir_fd]["path"], p))

    def lstat(self, p, dir_fd=None):
        full = self._p(p, dir_fd)
        if full in self.dirs:
            return FakeStat(stat.S_IFDIR | 0o755, ino=2)
        if full in self.files:
            mode = (stat.S_IFREG | 0o444) if full in self.readonly else (stat.S_IFREG | 0o644)
            return FakeStat(mode, size=len(self.files[full]), ino=self.inos.get(full, 1))
        raise FileNotFoundError(errno.ENOENT, "missing", full)

    def mkdir(self, p, mode=0o777, dir_fd=None):
        full = self._p(p, dir_fd)
        self.mkdirs.append(full)
        self.dirs.add(full)

    def open(self, p, flags, mode=0o777, dir_fd=None):
        full = self._p(p, dir_fd)
        if flags & O_DIRECTORY:
            if full in self.dirs:
                fd = self.next_fd; self.next_fd += 1
                self.fds[fd] = {"path": full, "kind": "dir", "pos": 0}
                return fd
            raise FileNotFoundError(errno.ENOENT, "no dir", full)
        if flags & O_CREAT:
            if (flags & O_EXCL) and (full in self.files or full in self.dirs):
                raise FileExistsError(errno.EEXIST, "exists", full)
            self.files[full] = bytearray()
            self.next_ino += 1
            self.inos[full] = self.next_ino
        if full in self.readonly and (flags & (O_WRONLY | O_RDWR)):
            raise PermissionError(errno.EACCES, "readonly denied", full)
        if full in self.dirs:
            raise IsADirectoryError(errno.EISDIR, "is dir", full)
        if full not in self.files:
            raise FileNotFoundError(errno.ENOENT, "missing", full)
        fd = self.next_fd; self.next_fd += 1
        self.fds[fd] = {"path": full, "kind": "file", "pos": 0}
        return fd

    def fstat(self, fd):
        return self.lstat(self.fds[fd]["path"])

    def close(self, fd):
        self.fds.pop(fd, None)

    def unlink(self, p, dir_fd=None):
        full = self._p(p, dir_fd)
        if full not in self.files:
            raise FileNotFoundError(errno.ENOENT, "missing", full)
        del self.files[full]

    def link(self, src, dst, src_dir_fd=None, dst_dir_fd=None, follow_symlinks=True):
        sp, dp = self._p(src, src_dir_fd), self._p(dst, dst_dir_fd)
        if self.on_link:
            self.on_link(sp, dp)
        if dp in self.files or dp in self.dirs:
            raise FileExistsError(errno.EEXIST, "exists", dp)
        self.files[dp] = bytearray(self.files[sp])
        self.inos[dp] = self.inos[sp]

    def replace(self, src, dst, src_dir_fd=None, dst_dir_fd=None):
        sp, dp = self._p(src, src_dir_fd), self._p(dst, dst_dir_fd)
        self.files[dp] = self.files.pop(sp)
        self.inos[dp] = self.inos.pop(sp, 99)

    def fdopen(self, fd, mode="rb", buffering=-1):
        fs = self
        class F:
            def fileno(self): return fd
            def seek(self, pos): fs.fds[fd]["pos"] = pos
            def read(self, n=-1):
                d = fs.files[fs.fds[fd]["path"]]
                pos = fs.fds[fd]["pos"]
                out = bytes(d[pos:]) if n < 0 else bytes(d[pos:pos+n])
                fs.fds[fd]["pos"] = pos + len(out)
                return out
            def write(self, b):
                path = fs.fds[fd]["path"]
                if fs.fail_copy_and_vanish and not posixpath.basename(path).startswith(".nexus-"):
                    fs.files.pop(path, None)
                    raise OSError(errno.ENOSPC, "synthetic disk full")
                d = fs.files[path]
                pos = fs.fds[fd]["pos"]
                d[pos:pos+len(b)] = b
                fs.fds[fd]["pos"] = pos + len(b)
                return len(b)
            def truncate(self): pass
            def flush(self): pass
            def close(self): fs.close(fd)
            def __enter__(self): return self
            def __exit__(self, *a): self.close()
        return F()

def run_in(fs, code, data):
    fake_os = types.SimpleNamespace(
        name="posix", sep="/", SEEK_SET=0,
        O_RDONLY=O_RDONLY, O_WRONLY=O_WRONLY, O_RDWR=O_RDWR, O_CREAT=O_CREAT, O_EXCL=O_EXCL,
        O_NOFOLLOW=O_NOFOLLOW, O_NONBLOCK=O_NONBLOCK, O_DIRECTORY=O_DIRECTORY, O_CLOEXEC=O_CLOEXEC,
        open=fs.open, lstat=fs.lstat, fstat=fs.fstat, close=fs.close, mkdir=fs.mkdir,
        unlink=fs.unlink, link=fs.link, replace=fs.replace, fchmod=lambda fd, m: None,
        fsync=lambda fd: None, lseek=lambda fd, p, h: p, read=lambda fd, n: b"",
        fdopen=fs.fdopen, urandom=os.urandom,
        path=types.SimpleNamespace(samestat=os.path.samestat, realpath=lambda p: "/work" if p == "." else posixpath.normpath(p), isabs=posixpath.isabs),
    )
    fake_os.supports_dir_fd = {fake_os.open}
    fake_fcntl = types.SimpleNamespace(LOCK_EX=2, flock=lambda fd, op: fs.locks.append((fs.fds[fd]["path"], op)))
    old_os, old_fcntl, old_stdin, old_stdout = sys.modules["os"], sys.modules.get("fcntl"), sys.stdin, sys.stdout
    buf = io.StringIO()
    sys.modules["os"] = fake_os
    sys.modules["fcntl"] = fake_fcntl
    sys.stdin = types.SimpleNamespace(buffer=io.BytesIO(data))
    sys.stdout = buf
    exc = None
    try:
        exec(compile(code, "<save>", "exec"), {"__name__": "__main__"})
    except BaseException as e:
        exc = e
    finally:
        sys.modules["os"] = old_os
        if old_fcntl is None:
            sys.modules.pop("fcntl", None)
        else:
            sys.modules["fcntl"] = old_fcntl
        sys.stdin = old_stdin
        sys.stdout = old_stdout
    return buf.getvalue(), exc

script = sys.stdin.read()

# a) 旧乐观锁写不存在嵌套路径 -> VERSION_CONFLICT 且零 mkdir
fs_a = MiniPOSIX()
_, exc_a = run_in(fs_a, script + "\nsave_file('Lg==', 'YS9iL2MudHh0', 3, 'deadbeef', '')\n", b"abc")
assert isinstance(exc_a, SystemExit) and str(exc_a.code) == "VERSION_CONFLICT" and not fs_a.mkdirs, (exc_a, fs_a.mkdirs)

# b) expected_etag=="new" 预检后并发出现同名目录 -> 走原子排他发布报 VERSION_CONFLICT（不抛 IsADirectoryError）
fs_b = MiniPOSIX()
fs_b.on_link = lambda sp, dp: fs_b.dirs.add(dp)
_, exc_b = run_in(fs_b, script + "\nsave_file('Lg==', 'cmFjZV9kaXI=', 3, 'new', '')\n", b"abc")
assert isinstance(exc_b, SystemExit) and str(exc_b.code) == "VERSION_CONFLICT", exc_b

# c1) 云盘不支持硬链接回退分支 -> 先对目标加 LOCK_EX 再拷贝
fs_c1 = MiniPOSIX()
def no_link(sp, dp):
    raise OSError(errno.EPERM, "no hardlink")
fs_c1.on_link = no_link
_, exc_c1 = run_in(fs_c1, script + "\nsave_file('Lg==', 'Y2xvdWQudHh0', 4, 'new', '')\n", b"data")
assert exc_c1 is None and ("/work/cloud.txt", 2) in fs_c1.locks and bytes(fs_c1.files["/work/cloud.txt"]) == b"data", (exc_c1, fs_c1.locks)

# c2) 云盘回退拷贝抛 ENOSPC 且目标恰好消失 -> 保留原始 ENOSPC 绝不被 FileNotFoundError 掩盖
fs_c2 = MiniPOSIX()
fs_c2.on_link = no_link
fs_c2.fail_copy_and_vanish = True
_, exc_c2 = run_in(fs_c2, script + "\nsave_file('Lg==', 'Y2xvdWQyLnR4dA==', 4, 'new', '')\n", b"data")
assert isinstance(exc_c2, OSError) and exc_c2.errno == errno.ENOSPC, exc_c2

# d) 无硬链接只读文件（O_RDWR 被拒）-> 非原地替换改用 O_RDONLY 加锁并 replace 成功
fs_d = MiniPOSIX()
_, exc_d = run_in(fs_d, script + "\nsave_file('Lg==', 'cm8udHh0', 3, '', '')\n", b"new")
assert exc_d is None and bytes(fs_d.files["/work/ro.txt"]) == b"new", (exc_d, fs_d.files)

# e) fallback 路径：先越界检查后 lexists，绝不探测工作区外路径存在性
lexists_called = []
fake_fb_os = types.SimpleNamespace(
    name="nt", sep="/", O_RDONLY=0, supports_dir_fd=set(),
    path=types.SimpleNamespace(
        realpath=lambda p: "/etc" if "escape_dir" in p else ("/work" if p == "." else posixpath.normpath(p)),
        join=posixpath.join, dirname=posixpath.dirname, basename=posixpath.basename,
        lexists=lambda p: (lexists_called.append(p), True)[1],
    ),
)
old_os = sys.modules["os"]
sys.modules["os"] = fake_fb_os
try:
    try:
        exec(compile(script + "\nsave_file('Lg==', 'ZXNjYXBlX2Rpci9wYXNzd2Q=', 1, 'new', '')\n", "<fb>", "exec"), {"__name__": "__main__"})
    except SystemExit as e:
        assert str(e.code) == "PATH_ESCAPE", e.code
    else:
        raise AssertionError("fallback 越界路径未被拦截")
finally:
    sys.modules["os"] = old_os
assert not lexists_called, f"越界检查前不应调用 lexists: {lexists_called}"
print("ALL_OK")
`
	cmd := exec.CommandContext(ctx, pyBin, "-I", "-B", "-X", "utf8", "-c", harness)
	cmd.Stdin = strings.NewReader(saveRemoteFileScript)
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ALL_OK" {
		t.Fatalf("延迟建目录/排他新建/回退加锁/边界前置综合验证失败: err=%v out=%s", err, string(out))
	}
}

// TestR45P1WSTerminalHelpUnlocksPrompt 验证终端内置 help 返回带完成标记的输出帧并保持会话畅通不锁死。
func TestR45P1WSTerminalHelpUnlocksPrompt(t *testing.T) {
	_, authSvc, _, router, token := newR45TestEnv(t, core.ModeSimulation, nil)
	srv := httptest.NewServer(router)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/workbench/ws/node-r45-a?ticket="+ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	// 消费欢迎系统帧。
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}

	// 发送 help 后必须收到可直接解锁前端输入态的 output + done=true 帧。
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"help","language":"bash"}`)); err != nil {
		t.Fatal(err)
	}
	_, rawHelp, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("读取 help 回执失败: %v", err)
	}
	var helpFrame wsServerFrame
	if err := json.Unmarshal(rawHelp, &helpFrame); err != nil {
		t.Fatalf("解析 help 回执失败: %v raw=%s", err, string(rawHelp))
	}
	if helpFrame.Type != "output" || !helpFrame.Done || helpFrame.ExitCode == nil || *helpFrame.ExitCode != 0 || !strings.Contains(helpFrame.Stdout, "内置快捷指令") {
		t.Fatalf("help 应返回带 done=true 与 exit_code=0 的 output 帧以解锁前端，实际: %+v", helpFrame)
	}

	// 紧接着发送常规命令确认终端仍正常工作。
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"pwd","language":"bash"}`)); err != nil {
		t.Fatal(err)
	}
	_, rawPwd, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("help 之后继续执行 pwd 失败: %v", err)
	}
	var pwdFrame wsServerFrame
	_ = json.Unmarshal(rawPwd, &pwdFrame)
	if pwdFrame.Type != "output" || !pwdFrame.Done || !strings.Contains(pwdFrame.Stdout, "/content") {
		t.Fatalf("help 之后后续命令输出异常: %+v", pwdFrame)
	}
}

// TestR45P2AllFiveFixes 集中验证 5 条 P2 修复：外层壳切目录与纯历史记录、绝对符号链接不词法折叠、演练总字节上限、停机前置与库故障 503 及远端文件错误脱敏分码。
func TestR45P2AllFiveFixes(t *testing.T) {
	t.Run("P2-6_外层壳切目录保留前置导入且历史仅存原始命令与isPureCD边界", func(t *testing.T) {
		// 1. isPureCDCommand 边界校验：拒绝行尾悬空反斜杠与未闭合引号，放行偶数转义反斜杠与合法注释。
		if isPureCDCommand("bash", `cd /tmp\`) {
			t.Fatal("行尾悬空续行反斜杠不应判为纯 cd")
		}
		if isPureCDCommand("bash", `cd /tmp\\\`) {
			t.Fatal("奇数个结尾反斜杠不应判为纯 cd")
		}
		if isPureCDCommand("bash", `cd "/tmp`) || isPureCDCommand("bash", `cd '/tmp`) {
			t.Fatal("未闭合引号不应判为纯 cd")
		}
		if !isPureCDCommand("bash", `cd /tmp\\`) {
			t.Fatal("偶数个已配对反斜杠应允许判为纯 cd")
		}
		if !isPureCDCommand("bash", `cd /tmp # 注释`) {
			t.Fatal("带行尾注释的 cd 应判为纯 cd")
		}
		if got := trimCDComment(`cd /tmp\ #notcomment`); got != `cd /tmp\ #notcomment` {
			t.Fatalf("转义空格后的井号不应被当作注释截断，实际 %q", got)
		}

		// 2. 终端切换目录后运行含 from __future__ 的 Python 脚本：外层壳切目录，历史表仅落盘原始命令与原始语言。
		var capturedLang, capturedCode string
		var mu sync.Mutex
		execStub := NodeExecutorFunc(func(_ context.Context, _ NodeTarget, lang, code string, _ time.Duration) (ExecOutput, error) {
			mu.Lock()
			capturedLang, capturedCode = lang, code
			mu.Unlock()
			if strings.Contains(code, "cd /workspace/sub") {
				return ExecOutput{Stdout: "/workspace/sub\n"}, nil
			}
			if strings.Contains(code, "cd /bad_utf8") {
				// 模拟远端返回含非法 UTF-8 字节的路径，不应污染会话 cwd。
				return ExecOutput{Stdout: "/bad_\xff_dir\n"}, nil
			}
			return ExecOutput{Stdout: "PY_OK\n"}, nil
		})
		_, authSvc, svc, router, token := newR45TestEnv(t, core.ModeLive, execStub)
		srv := httptest.NewServer(router)
		defer srv.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
		if err != nil {
			t.Fatal(err)
		}
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/workbench/ws/node-r45-a?ticket="+ticket, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		_, _, _ = conn.Read(ctx) // welcome

		// 先切换到合法目录，再尝试切到返回非 UTF-8 字节的目录（应保持原合法目录不被污染）。
		for _, c := range []string{"cd /workspace/sub", "cd /bad_utf8"} {
			b, _ := json.Marshal(wsClientFrame{Type: "exec", Command: c, Language: "bash"})
			if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
				t.Fatal(err)
			}
			_, _, _ = conn.Read(ctx)
		}

		pySrc := "from __future__ import annotations\nval: int | str = 'PY_OK'\nprint(val)"
		b, _ := json.Marshal(wsClientFrame{Type: "exec", Command: pySrc, Language: "python"})
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
		_, _, err = conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}

		mu.Lock()
		gotLang, gotCode := capturedLang, capturedCode
		mu.Unlock()
		if gotLang != "bash" || !strings.HasPrefix(gotCode, "cd '/workspace/sub'"+cwdGuardSuffix+"python3 - <<'") {
			t.Fatalf("应保持有效 UTF-8 目录并通过外层壳执行 Python，实际 lang=%q code=%q", gotLang, gotCode)
		}
		if strings.Contains(gotCode, "_nexus_os") {
			t.Fatalf("严禁在 Python 正文顶部插入 chdir 包装: %q", gotCode)
		}

		// 检查执行历史表：必须仅保存用户原始语言 python 与原始源码 pySrc，不含外层壳或目录包装。
		hist, err := svc.ListExecHistory(ctx, "node-r45-a", 10)
		if err != nil || len(hist) < 3 {
			t.Fatalf("查询执行历史失败: len=%d err=%v", len(hist), err)
		}
		foundPy := false
		for _, h := range hist {
			if strings.Contains(h.Code, "python3 - <<") || strings.Contains(h.Code, cwdGuardSuffix) || strings.Contains(h.Code, cwdFallbackSuffix) {
				t.Fatalf("执行历史被目录包装脚本污染: %+v", h)
			}
			if h.Language == "python" && h.Code == pySrc {
				foundPy = true
			}
		}
		if !foundPy {
			t.Fatalf("执行历史未以原始语言和原始代码保存 Python 记录: %+v", hist)
		}
	})

	t.Run("P2-7_绝对符号链接不提前词法折叠防绕过越界检查", func(t *testing.T) {
		pyBin := findLocalPython(t)
		ctx := t.Context()
		capExec := &pythonCaptureExec{}
		_, _, svc, _, _ := newR45TestEnv(t, core.ModeLive, capExec)
		_, _ = svc.ReadFileContent(ctx, "node-r45-a", "jump")
		readScript := capExec.lastCode

		// 构造 /work/ext_link -> /etc 且 /work/jump -> /work/ext_link/../secret：
		// 若提前 normpath 折叠，会误消元成 /work/secret 并放行；正确逐段解引用必须命中 ext_link -> /etc 并报 PATH_ESCAPE！
		harness := `
import errno, io, json, os, posixpath, shutil, stat, sys, tempfile, types, uuid

O_RDONLY, O_WRONLY, O_RDWR = 0, 1, 2
O_CREAT, O_EXCL = 0x40, 0x80
O_NOFOLLOW, O_NONBLOCK, O_DIRECTORY, O_CLOEXEC = 0x20000, 0x800, 0x10000, 0x80000

class FakeStat:
    def __init__(self, mode, size=6):
        self.st_mode = mode
        self.st_size = size
        self.st_mtime = 1700000000

symlinks = {
    "/work/ext_link": "/etc",
    "/work/jump": "/work/ext_link/../secret",
}
dirs = {"/work", "/etc"}
files = {"/work/secret": b"WRONG_INNER_FILE", "/secret": b"OUTSIDE_SECRET"}
fds = {}
next_fd = 10

def res(p, dir_fd):
    if dir_fd is None:
        return posixpath.normpath(p)
    return posixpath.normpath(posixpath.join(fds[dir_fd]["path"], p))

def fake_lstat(p, dir_fd=None):
    full = res(p, dir_fd)
    if full in symlinks:
        return FakeStat(stat.S_IFLNK | 0o777)
    if full in dirs:
        return FakeStat(stat.S_IFDIR | 0o755)
    if full in files:
        return FakeStat(stat.S_IFREG | 0o644, len(files[full]))
    raise FileNotFoundError(errno.ENOENT, "missing", full)

def fake_open(p, flags, mode=0o777, dir_fd=None):
    global next_fd
    full = res(p, dir_fd)
    if full in symlinks and (flags & O_NOFOLLOW):
        raise OSError(errno.ELOOP, "symlink", full)
    if flags & O_DIRECTORY:
        if full in dirs:
            fd = next_fd; next_fd += 1
            fds[fd] = {"path": full}
            return fd
        raise OSError(errno.ENOTDIR, "not dir", full)
    raise AssertionError(f"不应成功打开越界目标: {full}")

fake_os = types.SimpleNamespace(
    name="posix", sep="/", SEEK_SET=0,
    O_RDONLY=O_RDONLY, O_WRONLY=O_WRONLY, O_RDWR=O_RDWR, O_CREAT=O_CREAT, O_EXCL=O_EXCL,
    O_NOFOLLOW=O_NOFOLLOW, O_NONBLOCK=O_NONBLOCK, O_DIRECTORY=O_DIRECTORY, O_CLOEXEC=O_CLOEXEC,
    open=fake_open, lstat=fake_lstat, readlink=lambda p, dir_fd=None: symlinks[res(p, dir_fd)],
    close=lambda fd: fds.pop(fd, None),
    path=types.SimpleNamespace(realpath=lambda p: "/work" if p == "." else posixpath.normpath(p), isabs=posixpath.isabs),
)
fake_os.supports_dir_fd = {fake_os.open}
fake_fcntl = types.SimpleNamespace(LOCK_SH=1, LOCK_EX=2, flock=lambda fd, op: None)

payload = json.loads(sys.stdin.read())
for label, code in [("read", payload["read"]), ("save", payload["save"] + "\nsave_file('Lg==', 'anVtcA==', 1, '', '')\n")]:
    old_os, old_fcntl, old_stdin = sys.modules["os"], sys.modules.get("fcntl"), sys.stdin
    sys.modules["os"] = fake_os
    sys.modules["fcntl"] = fake_fcntl
    sys.stdin = types.SimpleNamespace(buffer=io.BytesIO(b"x"))
    try:
        try:
            exec(compile(code, label, "exec"), {"__name__": "__main__"})
        except SystemExit as e:
            assert str(e.code) == "PATH_ESCAPE", (label, e.code)
        else:
            raise AssertionError(f"{label} 未拦截绝对符号链接词法折叠绕过")
    finally:
        sys.modules["os"] = old_os
        if old_fcntl is None:
            sys.modules.pop("fcntl", None)
        else:
            sys.modules["fcntl"] = old_fcntl
        sys.stdin = old_stdin
print("SYMLINK_SAFE")
`
		inJSON, _ := json.Marshal(map[string]string{
			"read": readScript,
			"save": saveRemoteFileScript,
		})
		cmd := exec.CommandContext(ctx, pyBin, "-I", "-B", "-X", "utf8", "-c", harness)
		cmd.Stdin = bytes.NewReader(inJSON)
		if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "SYMLINK_SAFE" {
			t.Fatalf("绝对符号链接前置词法折叠防线失败: err=%v out=%s", err, string(out))
		}
	})

	t.Run("P2-9_演练模式内存沙箱单节点与全局总字节上限及LRU淘汰", func(t *testing.T) {
		ctx := t.Context()
		_, _, svc, _, _ := newR45TestEnv(
			t, core.ModeSimulation, nil,
			WithSimFileByteLimits(1024, 1600),
		)

		// 1. 节点 A 写入 700 字节成功；再写 600 字节超出单节点 1024 字节上限必须被拒绝。
		if _, err := svc.WriteFileContent(ctx, "node-r45-a", RemoteFileWriteInput{Path: "a1.txt", Content: strings.Repeat("A", 700)}); err != nil {
			t.Fatalf("节点 A 首次写入应成功: %v", err)
		}
		if _, err := svc.WriteFileContent(ctx, "node-r45-a", RemoteFileWriteInput{Path: "a2.txt", Content: strings.Repeat("A", 600)}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("超出单节点总字节上限应返回 ErrInvalidInput，实际 %v", err)
		}

		// 2. 节点 B 写入 750 字节：与节点 A 合计超过全局 1600 字节，应自动淘汰最久未访问的节点 A 后成功写入。
		if _, err := svc.WriteFileContent(ctx, "node-r45-b", RemoteFileWriteInput{Path: "b1.txt", Content: strings.Repeat("B", 750)}); err != nil {
			t.Fatalf("节点 B 写入应通过 LRU 淘汰节点 A 腾挪空间后成功，实际 %v", err)
		}
		svc.simFilesMu.Lock()
		_, nodeAStillExists := svc.simFiles["node-r45-a"]
		totalBytes := svc.simTotalUsedBytesLocked()
		svc.simFilesMu.Unlock()
		if nodeAStillExists {
			t.Fatal("全局总字节触顶时最久未访问节点 node-r45-a 应被淘汰")
		}
		if totalBytes > 1600 {
			t.Fatalf("全局总字节超过上限 1600，实际 %d", totalBytes)
		}
	})

	t.Run("P2-10_停机前置不耗票据与鉴权库故障返503及远端文件分码脱敏", func(t *testing.T) {
		ctx := t.Context()

		// 1. 停机检查前置到消耗一次性票据之前：停机期返 503，票据完好未消耗。
		_, authSvc, svc, router, token := newR45TestEnv(t, core.ModeSimulation, nil)
		ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
		if err != nil {
			t.Fatal(err)
		}
		svc.CloseStreams()
		reqShut := httptest.NewRequest(http.MethodGet, "/api/workbench/ws/node-r45-a?ticket="+ticket, nil)
		recShut := httptest.NewRecorder()
		router.ServeHTTP(recShut, reqShut)
		if recShut.Code != http.StatusServiceUnavailable {
			t.Fatalf("停机期连接终端应返 503，实际 %d body=%s", recShut.Code, recShut.Body.String())
		}
		if _, valid, cErr := authSvc.ConsumeStreamTicketSessionWithError(ctx, ticket, "workbench_ws"); cErr != nil || !valid {
			t.Fatalf("停机期拦截前不应提前消耗一次性流票据: valid=%v err=%v", valid, cErr)
		}

		// 2. 鉴权存储底层故障（模拟数据库关闭）必须返回 503 而非误报 401 清退登录态。
		storeBroken, authBroken, _, routerBroken, tokenBroken := newR45TestEnv(t, core.ModeSimulation, nil)
		brokenTicket, _, _, err := authBroken.IssueStreamTicket("workbench_ws", tokenBroken)
		if err != nil {
			t.Fatal(err)
		}
		_ = storeBroken.Close()

		reqTicketDBErr := httptest.NewRequest(http.MethodGet, "/api/workbench/ws/node-r45-a?ticket="+brokenTicket, nil)
		recTicketDBErr := httptest.NewRecorder()
		routerBroken.ServeHTTP(recTicketDBErr, reqTicketDBErr)
		if recTicketDBErr.Code != http.StatusServiceUnavailable {
			t.Fatalf("票据鉴权遇数据库故障应返 503 而非 401，实际 %d body=%s", recTicketDBErr.Code, recTicketDBErr.Body.String())
		}

		reqBearerDBErr := httptest.NewRequest(http.MethodGet, "/api/workbench/ws/node-r45-a", nil)
		reqBearerDBErr.Header.Set("Authorization", "Bearer "+tokenBroken)
		recBearerDBErr := httptest.NewRecorder()
		routerBroken.ServeHTTP(recBearerDBErr, reqBearerDBErr)
		if recBearerDBErr.Code != http.StatusServiceUnavailable {
			t.Fatalf("会话令牌鉴权遇数据库故障应返 503 而非 401，实际 %d body=%s", recBearerDBErr.Code, recBearerDBErr.Body.String())
		}

		// 3. 远端文件 5 个操作错误分状态码与堆栈脱敏。
		var nextOut ExecOutput
		var nextErr error
		errStub := NodeExecutorFunc(func(context.Context, NodeTarget, string, string, time.Duration) (ExecOutput, error) {
			return nextOut, nextErr
		})
		_, _, _, fileRouter, fileTok := newR45TestEnv(t, core.ModeLive, errStub)

		callGet := func(path string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("Authorization", "Bearer "+fileTok)
			w := httptest.NewRecorder()
			fileRouter.ServeHTTP(w, r)
			return w
		}

		cases := []struct {
			name       string
			out        ExecOutput
			err        error
			wantCode   int
			forbidText string
		}{
			{"文件不存在映射404", ExecOutput{ExitCode: 1, Stderr: "FILE_NOT_FOUND"}, errors.New("exit 1"), http.StatusNotFound, ""},
			{"文件超限映射413", ExecOutput{ExitCode: 1, Stderr: "FILE_TOO_LARGE"}, errors.New("exit 1"), http.StatusRequestEntityTooLarge, ""},
			{"路径越界映射400", ExecOutput{ExitCode: 1, Stderr: "PATH_ESCAPE"}, errors.New("exit 1"), http.StatusBadRequest, ""},
			{"隧道超时映射503", ExecOutput{}, context.DeadlineExceeded, http.StatusServiceUnavailable, "deadline"},
			{"未预期脚本堆栈映射500且脱敏", ExecOutput{
				ExitCode: 1,
				Stderr:   "Traceback (most recent call last):\n  File \"<string>\", line 88, in <module>\nRuntimeError: SECRET_INTERNAL_STACK_LEAK\n",
			}, errors.New("exit status 1"), http.StatusInternalServerError, "SECRET_INTERNAL_STACK_LEAK"},
		}
		for _, tc := range cases {
			nextOut, nextErr = tc.out, tc.err
			w := callGet("/api/workbench/node-r45-a/files/content?path=demo.txt")
			if w.Code != tc.wantCode {
				t.Fatalf("用例「%s」期望状态码 %d，实际 %d body=%s", tc.name, tc.wantCode, w.Code, w.Body.String())
			}
			if tc.forbidText != "" && strings.Contains(w.Body.String(), tc.forbidText) {
				t.Fatalf("用例「%s」响应体泄露内部堆栈或敏感字样 %q: %s", tc.name, tc.forbidText, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "Traceback") {
				t.Fatalf("用例「%s」响应体泄露脚本堆栈: %s", tc.name, w.Body.String())
			}
		}

		// 验证删除不存在映射 404。
		nextOut, nextErr = ExecOutput{ExitCode: 1, Stderr: "NOT_FOUND"}, errors.New("exit 1")
		reqDel := httptest.NewRequest(http.MethodDelete, "/api/workbench/node-r45-a/files?path=absent.txt", nil)
		reqDel.Header.Set("Authorization", "Bearer "+fileTok)
		wDel := httptest.NewRecorder()
		fileRouter.ServeHTTP(wDel, reqDel)
		if wDel.Code != http.StatusNotFound {
			t.Fatalf("删除不存在远端文件应返 404，实际 %d body=%s", wDel.Code, wDel.Body.String())
		}
	})
}
