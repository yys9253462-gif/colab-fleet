// 本文件对本轮远端工作台全部高危与中危修复项（T-06、T-07、VER-P2-04）执行真实行为回归验证：
//  1. T-06：终端命令执行协程纳入服务与会话级 bgWG 优雅停机排水；取消竞态下若 execErr==nil 必须保留真实输出与 cwd 切换；
//     空闲 ping 心跳帧与静默空闲周期均复核管理员会话并及时以 1008 踢断；畸形 JSON 控制帧绝不降级为 bash 执行；
//  2. T-07：基于虚拟 POSIX dir_fd/O_NOFOLLOW/O_NONBLOCK/flock 内核桩，真实解释执行列/读/写/建目录/删全链路脚本，
//     验证防符号链接越界、防 TOCTOU 替换与 FIFO 阻塞、10 MB 边界并发增长拒截断、共享/排他锁协同；
//  3. VER-P2-04：在线编辑可选乐观锁（ETag/mtime）防并发覆盖返回 409、32 MB 转义后请求体预算、ListFiles 不穿透符号链接判定目录。
package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

func TestR29WSTerminalCancelRacePreservesSucceededOutputAndCwd(t *testing.T) {
	var mu sync.Mutex
	var cmds []string
	cdEntered := make(chan struct{})
	cdCanReturn := make(chan struct{})
	var cdOnce sync.Once

	execStub := NodeExecutorFunc(func(runCtx context.Context, _ NodeTarget, _, code string, _ time.Duration) (ExecOutput, error) {
		mu.Lock()
		cmds = append(cmds, code)
		mu.Unlock()
		if strings.Contains(code, "cd /workspace/model") {
			cdOnce.Do(func() { close(cdEntered) })
			// 模拟远端命令在取消到达的瞬间恰好已真实成功执行完毕并返回 nil。
			<-cdCanReturn
			return ExecOutput{ExitCode: 0, Stdout: "/workspace/model\n"}, nil
		}
		return ExecOutput{ExitCode: 0, Stdout: "RAN:" + code + "\n"}, nil
	})

	srv, _ := newV27WSTerminalFixture(t, execStub, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn := dialV27WS(t, ctx, srv)

	// 1. 发送纯 cd 命令并排队一条后续危险命令。
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"cd /workspace/model"}`)); err != nil {
		t.Fatal(err)
	}
	<-cdEntered
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"echo should_not_run"}`)); err != nil {
		t.Fatal(err)
	}
	// 2. 发送 cancel（会触发 stop() 使 runCtx.Err()!=nil 并清空 pending 队列），紧接着让已完成的远端命令返回 nil。
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"cancel"}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	close(cdCanReturn)

	// 3. 断言：绝不能因为 runCtx.Err()!=nil 而把已成功的命令谎报为取消并吞掉输出！
	var frame wsServerFrame
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("读取结果帧失败: %v", err)
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Type == "pong" {
			continue
		}
		break
	}
	if frame.Type != "output" || frame.ExitCode == nil || *frame.ExitCode != 0 || !strings.Contains(frame.Stdout, "/workspace/model") {
		t.Fatalf("命令已真实成功返回，不应被取消分支吞掉输出或谎报取消，实际帧: %+v", frame)
	}

	// 4. 再发 pwd 验证会话工作目录 cwd 已真实更新为 /workspace/model，且排队命令绝未被执行。
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"pwd"}`)); err != nil {
		t.Fatal(err)
	}
	var pwdFrame wsServerFrame
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("读取 pwd 输出失败: %v", err)
		}
		_ = json.Unmarshal(raw, &pwdFrame)
		if pwdFrame.Type == "pong" {
			continue
		}
		break
	}
	if pwdFrame.Type != "output" || !strings.Contains(pwdFrame.Stdout, "cd '/workspace/model'") {
		t.Fatalf("取消竞态后 cwd 未同步更新，期望包含 cd '/workspace/model'，实际: %+v", pwdFrame)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, c := range cmds {
		if strings.Contains(c, "should_not_run") {
			t.Fatalf("cancel 后排队命令不应被执行: %q", c)
		}
	}
}

func TestR29WSTerminalBgWGGracefulShutdownDrain(t *testing.T) {
	origDrain := terminalExecDrainTimeout
	terminalExecDrainTimeout = 20 * time.Millisecond
	t.Cleanup(func() { terminalExecDrainTimeout = origDrain })

	store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "r29_drain.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(
		`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		 VALUES ('node-drain', '排水测试卡', 'ssh', 'T4', 16, 'running', 'live', ?, ?, ?)`,
		now, now, now,
	); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	var finishedCleanly atomic.Bool
	execStub := NodeExecutorFunc(func(runCtx context.Context, _ NodeTarget, _, _ string, _ time.Duration) (ExecOutput, error) {
		close(started)
		<-runCtx.Done()
		// 故意超过 terminalExecDrainTimeout(20ms)，验证服务级与会话级 bgWG 仍会完整等待其收尾。
		time.Sleep(160 * time.Millisecond)
		finishedCleanly.Store(true)
		return ExecOutput{ExitCode: 137}, runCtx.Err()
	})
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithExecutor(execStub))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		serveTerminalLoop(r.Context(), c, svc, NodeTarget{ID: "node-drain", Name: "排水测试卡", SourceType: "ssh", Status: "running", Mode: "live"}, nil)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn := dialV27WS(t, ctx, srv)
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"long_clean"}`)); err != nil {
		t.Fatal(err)
	}
	<-started

	if ok := svc.ShutdownWithTimeout(2 * time.Second); !ok {
		t.Fatal("ShutdownWithTimeout 未在预算内完成排水")
	}
	if !finishedCleanly.Load() {
		t.Fatal("ShutdownWithTimeout 提前返回，未等待在途终端命令执行协程完成收尾")
	}
}

func TestR29WSTerminalIdleSessionReverifyAndMalformedJSONGuard(t *testing.T) {
	t.Run("空闲ping心跳帧复核吊销会话立即1008强断", func(t *testing.T) {
		var revoked atomic.Bool
		verify := func(context.Context) (bool, error) {
			return !revoked.Load(), nil
		}
		srv, loopDone := newV27WSTerminalFixture(t, newV27TerminalExecStub(), verify)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn := dialV27WS(t, ctx, srv)

		// 会话有效时 ping 正常回 pong。
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
			t.Fatal(err)
		}
		_, rawPong, err := conn.Read(ctx)
		if err != nil || !strings.Contains(string(rawPong), `"type":"pong"`) {
			t.Fatalf("有效会话 ping 应回 pong，实际 %q err=%v", string(rawPong), err)
		}

		// 吊销会话后，仅发空闲 ping 心跳帧也必须被立即踢断 1008。
		revoked.Store(true)
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
			t.Fatal(err)
		}
		_, rawErr, err := conn.Read(ctx)
		if err != nil || !strings.Contains(string(rawErr), `"type":"error"`) || !strings.Contains(string(rawErr), "失效") {
			t.Fatalf("吊销会话空闲 ping 应推送失效错误帧而非 pong，实际 %q err=%v", string(rawErr), err)
		}
		_, _, closeErr := conn.Read(ctx)
		if status := websocket.CloseStatus(closeErr); status != websocket.StatusPolicyViolation {
			t.Fatalf("吊销会话断开码期望 1008，实际 %v (err=%v)", status, closeErr)
		}
		<-loopDone
	})

	t.Run("静默空闲期周期性复核吊销会话自动1008断开", func(t *testing.T) {
		origIdle := terminalIdleSessionCheckInterval
		terminalIdleSessionCheckInterval = 25 * time.Millisecond
		t.Cleanup(func() { terminalIdleSessionCheckInterval = origIdle })

		var revoked atomic.Bool
		verify := func(context.Context) (bool, error) {
			return !revoked.Load(), nil
		}
		srv, loopDone := newV27WSTerminalFixture(t, newV27TerminalExecStub(), verify)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn := dialV27WS(t, ctx, srv)

		revoked.Store(true)
		_, rawErr, err := conn.Read(ctx)
		if err != nil || !strings.Contains(string(rawErr), "失效") {
			t.Fatalf("静默空闲连接未在周期复核中收到失效错误帧: %q err=%v", string(rawErr), err)
		}
		_, _, closeErr := conn.Read(ctx)
		if status := websocket.CloseStatus(closeErr); status != websocket.StatusPolicyViolation {
			t.Fatalf("静默空闲吊销断开码期望 1008，实际 %v (err=%v)", status, closeErr)
		}
		<-loopDone
	})

	t.Run("截断JSON控制帧拒绝降级执行且新命令前库超时失效关闭", func(t *testing.T) {
		stub := newV27TerminalExecStub()
		verify := func(context.Context) (bool, error) {
			return false, context.DeadlineExceeded
		}
		srv, loopDone := newV27WSTerminalFixture(t, stub, verify)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn := dialV27WS(t, ctx, srv)

		// 畸形截断 JSON 帧必须返回格式错误提示，绝不可当作 bash 命令送给执行器。
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120`)); err != nil {
			t.Fatal(err)
		}
		_, rawBad, err := conn.Read(ctx)
		if err != nil || !strings.Contains(string(rawBad), "控制帧格式无效") {
			t.Fatalf("截断 JSON 控制帧应返回格式错误提示，实际 %q err=%v", string(rawBad), err)
		}
		if len(stub.snapshotCommands()) != 0 {
			t.Fatalf("畸形 JSON 控制帧被误送执行器: %v", stub.snapshotCommands())
		}

		// 发起新命令前若会话复核超时（DeadlineExceeded），必须 fail-closed 拒绝执行并 1008 断开。
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"echo must_block"}`)); err != nil {
			t.Fatal(err)
		}
		_, rawDeny, err := conn.Read(ctx)
		if err != nil || !strings.Contains(string(rawDeny), "失效") {
			t.Fatalf("新命令前会话复核超时应拒绝并提示失效，实际 %q err=%v", string(rawDeny), err)
		}
		_, _, closeErr := conn.Read(ctx)
		if status := websocket.CloseStatus(closeErr); status != websocket.StatusPolicyViolation {
			t.Fatalf("新命令前会话复核超时断开码期望 1008，实际 %v", status)
		}
		<-loopDone
		if len(stub.snapshotCommands()) != 0 {
			t.Fatalf("新命令前会话复核超时仍放行了命令执行: %v", stub.snapshotCommands())
		}
	})
}

type localPyExec struct {
	dir    string
	python string
}

func (e localPyExec) Exec(ctx context.Context, _ NodeTarget, _ string, code string, _ time.Duration) (ExecOutput, error) {
	cmd := exec.CommandContext(ctx, e.python, "-I", "-B", "-X", "utf8", "-c", code)
	cmd.Dir = e.dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		exitCode = 1
	}
	return ExecOutput{ExitCode: exitCode, Stdout: stdout.String(), Stderr: stderr.String()}, err
}

func (e localPyExec) ExecPythonInput(ctx context.Context, _ NodeTarget, code string, in io.Reader, _ time.Duration) (ExecOutput, error) {
	cmd := exec.CommandContext(ctx, e.python, "-I", "-B", "-X", "utf8", "-c", code)
	cmd.Dir = e.dir
	cmd.Stdin = in
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		exitCode = 1
	}
	return ExecOutput{ExitCode: exitCode, Stdout: stdout.String(), Stderr: stderr.String()}, err
}

func TestR29RemoteFilesOptimisticLockAnd32MBBodyBudget(t *testing.T) {
	pyBin := findLocalPython(t)
	ctx := t.Context()
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "remote_root")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(ctx, filepath.Join(tmp, "wb_r29.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	authSvc := auth.NewService(store, 24)
	token, _, err := authSvc.SetupAdmin(ctx, "FAKE-R29-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(
		`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		 VALUES ('node-r29', '文件测试卡', 'ssh', 'RTX-4090', 24, 'running', 'live', ?, ?, ?)`,
		now, now, now,
	); err != nil {
		t.Fatal(err)
	}

	svc := NewService(store, WithDefaultMode(core.ModeLive), WithExecutor(localPyExec{dir: workDir, python: pyBin}))
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("工作台R29单测", "test"))
	RegisterRoutes(api, svc, authSvc)

	doReq := func(method, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. 先写入初版，再读取拿到 ETag 与 ModifiedAt。
	rawInit, _ := json.Marshal(RemoteFileWriteInput{Path: "cfg.json", Content: `{"v":1}`})
	if w := doReq(http.MethodPut, "/api/workbench/node-r29/files/content", rawInit); w.Code != http.StatusOK {
		t.Fatalf("初版保存失败: %d %s", w.Code, w.Body.String())
	}
	getW := doReq(http.MethodGet, "/api/workbench/node-r29/files/content?path=cfg.json", nil)
	if getW.Code != http.StatusOK {
		t.Fatalf("读取文件失败: %d %s", getW.Code, getW.Body.String())
	}
	var loaded RemoteFileContentResult
	if err := json.Unmarshal(getW.Body.Bytes(), &loaded); err != nil {
		t.Fatal(err)
	}
	if loaded.ETag == "" || loaded.ModifiedAt == "" {
		t.Fatalf("读取结果应返回 etag 与 modified_at 供乐观锁校验，实际 %+v", loaded)
	}

	// 2. 持正确乐观锁保存成功并返回新 ETag。
	rawV2, _ := json.Marshal(RemoteFileWriteInput{
		Path:               "cfg.json",
		Content:            `{"v":2}`,
		ExpectedETag:       loaded.ETag,
		ExpectedModifiedAt: loaded.ModifiedAt,
	})
	w2 := doReq(http.MethodPut, "/api/workbench/node-r29/files/content", rawV2)
	if w2.Code != http.StatusOK {
		t.Fatalf("持匹配乐观锁更新应成功，实际 %d %s", w2.Code, w2.Body.String())
	}
	var mut2 RemoteFileMutationResult
	_ = json.Unmarshal(w2.Body.Bytes(), &mut2)
	if mut2.ETag == "" || mut2.ETag == loaded.ETag {
		t.Fatalf("更新后应返回新的 ETag，旧=%q 新=%q", loaded.ETag, mut2.ETag)
	}

	// 3. 另一并发客户端仍持旧 ETag 保存，必须被拦截返回 409 Conflict，且绝不覆盖 v2 内容！
	rawStale, _ := json.Marshal(RemoteFileWriteInput{
		Path:         "cfg.json",
		Content:      `{"v":"stale_overwrite"}`,
		ExpectedETag: loaded.ETag,
	})
	wConflict := doReq(http.MethodPut, "/api/workbench/node-r29/files/content", rawStale)
	if wConflict.Code != http.StatusConflict {
		t.Fatalf("过期 ETag 并发保存应返 409 Conflict，实际 %d %s", wConflict.Code, wConflict.Body.String())
	}
	diskNow, err := os.ReadFile(filepath.Join(workDir, "cfg.json"))
	if err != nil || string(diskNow) != `{"v":2}` {
		t.Fatalf("409 冲突后磁盘内容被污染: %q err=%v", string(diskNow), err)
	}

	// 4. 校验 10 MB 以内高转义 JSON（正文约 8.5 MB 全双引号/换行，JSON 转义后约 17 MB，突破旧 14 MB 墙但 <= 32 MB）可成功保存！
	escapedText := strings.Repeat("\"\n", 4*1024*1024+256*1024) // 8.5 MiB 原始文本 -> JSON 转义后约 17 MiB
	bigBody, err := json.Marshal(RemoteFileWriteInput{Path: "big_escaped.log", Content: escapedText})
	if err != nil {
		t.Fatal(err)
	}
	if len(bigBody) <= 14*1024*1024 {
		t.Fatalf("测试构造的转义后 JSON 体积应 > 14 MB，实际 %d", len(bigBody))
	}
	wBig := doReq(http.MethodPut, "/api/workbench/node-r29/files/content", bigBody)
	if wBig.Code != http.StatusOK {
		t.Fatalf("<=10 MB 合法高转义文本应被 32 MB 预算放行保存，实际 %d %s", wBig.Code, wBig.Body.String())
	}
	gotBig, err := os.ReadFile(filepath.Join(workDir, "big_escaped.log"))
	if err != nil || len(gotBig) != len(escapedText) {
		t.Fatalf("大体积高转义文件落盘不完整: got=%d want=%d err=%v", len(gotBig), len(escapedText), err)
	}
}

func TestR29RemoteFilesPOSIXDirFDNoFollowFifoLockAndBoundedRead(t *testing.T) {
	pyBin := findLocalPython(t)
	ctx := t.Context()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "wb_posix.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(
		`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		 VALUES ('node-posix', 'Linux主机', 'ssh', 'A100', 80, 'running', 'live', ?, ?, ?)`,
		now, now, now,
	); err != nil {
		t.Fatal(err)
	}
	capExec := &pythonCaptureExec{}
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithExecutor(capExec))

	captureScript := func(action func()) string {
		capExec.lastCode = ""
		action()
		if capExec.lastCode == "" {
			t.Fatal("未捕获到远端 Python 脚本")
		}
		return capExec.lastCode
	}

	// 捕获五类操作实际生成的远端脚本，并构造完整模拟 Linux POSIX dir_fd/O_NOFOLLOW/O_NONBLOCK/flock 内核桩动态运行。
	listScript := captureScript(func() { _, _ = svc.ListFiles(ctx, "node-posix", "") })
	readNormalScript := captureScript(func() { _, _ = svc.ReadFileContent(ctx, "node-posix", "grow.log") })
	readFifoScript := captureScript(func() { _, _ = svc.ReadFileContent(ctx, "node-posix", "pipe.fifo") })
	readEscapeScript := captureScript(func() { _, _ = svc.ReadFileContent(ctx, "node-posix", "escape_link") })
	mkdirEscapeScript := captureScript(func() { _, _ = svc.MakeDir(ctx, "node-posix", "escape_dir/sub") })
	delLinkScript := captureScript(func() { _, _ = svc.DeletePath(ctx, "node-posix", "inner_dir_link") })
	delTreeScript := captureScript(func() { _, _ = svc.DeletePath(ctx, "node-posix", "real_dir") })

	// 统一在单个虚拟 POSIX dir_fd 内核模拟器中真跑所有脚本分支并断言安全不变量。
	// 提前加载 uuid/platform/socket，避免在注入 fake_os 后 Python 3.12 延迟导入触发真实 os.uname/_get_exports_list 缺失。
	harness := `
import errno, io, json, os, platform, posixpath, shutil, socket, stat, sys, tempfile, types, uuid

O_RDONLY = 0
O_WRONLY = 1
O_RDWR = 2
O_CREAT = 0x40
O_EXCL = 0x80
O_NOFOLLOW = 0x20000
O_NONBLOCK = 0x800
O_DIRECTORY = 0x10000
O_CLOEXEC = 0x80000

class FakeStat:
    def __init__(self, mode, size=0, nlink=1, uid=1000, gid=1000, mtime=1700000000):
        self.st_mode = mode
        self.st_dev = self.st_ino = 1
        self.st_size = size
        self.st_nlink = nlink
        self.st_uid = uid
        self.st_gid = gid
        self.st_mtime = mtime

class FakePOSIX:
    def __init__(self):
        self.dirs = {'/work', '/work/real_dir', '/etc'}
        self.files = {
            '/work/grow.log': bytearray(b'A' * (10 * 1024 * 1024 + 32)),
            '/work/ok.txt': bytearray(b'hello-world'),
            '/work/real_dir/a.txt': bytearray(b'inner'),
            '/etc/secret': bytearray(b'TOP_SECRET'),
        }
        self.fifos = {'/work/pipe.fifo'}
        self.symlinks = {
            '/work/escape_link': '/etc/secret',
            '/work/escape_dir': '/etc',
            '/work/inner_dir_link': '/work/real_dir',
            '/work/inner_file_link': 'ok.txt',
            '/work/real_dir/ext_link': '/etc/secret',
        }
        self.fstat_size_override = {'/work/grow.log': 10 * 1024 * 1024}  # 模拟 fstat 时恰好 10MB，读取期并发增长超限
        self.fds = {}
        self.next_fd = 100
        self.locks = []
        self.open_flags = []
        self.actions = []
        self.toctou_swap = None

    def _resolve_dir_fd(self, path, dir_fd):
        if dir_fd is None:
            return posixpath.normpath(path)
        base = self.fds[dir_fd]['path']
        return posixpath.normpath(posixpath.join(base, path))

    def realpath(self, p):
        if p == '.':
            return '/work'
        return posixpath.normpath(p)

    def lstat(self, path, dir_fd=None):
        p = self._resolve_dir_fd(path, dir_fd)
        if p in self.symlinks:
            return FakeStat(stat.S_IFLNK | 0o777, len(self.symlinks[p]))
        if p in self.dirs:
            return FakeStat(stat.S_IFDIR | 0o755)
        if p in self.fifos:
            return FakeStat(stat.S_IFIFO | 0o600)
        if p in self.files:
            return FakeStat(stat.S_IFREG | 0o644, len(self.files[p]))
        raise FileNotFoundError(errno.ENOENT, 'No such file', p)

    def readlink(self, path, dir_fd=None):
        p = self._resolve_dir_fd(path, dir_fd)
        if p not in self.symlinks:
            raise OSError(errno.EINVAL, 'Not a symlink', p)
        return self.symlinks[p]

    def open(self, path, flags, mode=0o777, dir_fd=None):
        p = self._resolve_dir_fd(path, dir_fd)
        self.open_flags.append((p, flags, dir_fd))
        if self.toctou_swap and p == self.toctou_swap[0] and not (flags & O_CREAT) and not (flags & O_DIRECTORY):
            # 模拟写完暂存文件后，目标文件在 TOCTOU 窗口被替换为指向外部的符号链接！
            self.files.pop(p, None)
            self.symlinks[p] = self.toctou_swap[1]
            self.toctou_swap = None
        if p in self.symlinks:
            if flags & O_NOFOLLOW:
                raise OSError(errno.ELOOP, 'Too many levels of symbolic links', p)
            p = self.symlinks[p]
        if flags & O_DIRECTORY:
            if p in self.dirs:
                fd = self.next_fd; self.next_fd += 1
                self.fds[fd] = {'path': p, 'kind': 'dir', 'pos': 0}
                return fd
            if p in self.files or p in self.fifos:
                raise OSError(errno.ENOTDIR, 'Not a directory', p)
            raise FileNotFoundError(errno.ENOENT, 'No such dir', p)
        if flags & O_CREAT:
            if (flags & O_EXCL) and (p in self.files or p in self.dirs or p in self.symlinks):
                raise FileExistsError(errno.EEXIST, 'Exists', p)
            self.files[p] = bytearray()
        if p in self.fifos:
            if not (flags & O_NONBLOCK):
                raise RuntimeError('FIFO_BLOCKED_WITHOUT_O_NONBLOCK')
            fd = self.next_fd; self.next_fd += 1
            self.fds[fd] = {'path': p, 'kind': 'fifo', 'pos': 0}
            return fd
        if p in self.dirs:
            raise IsADirectoryError(errno.EISDIR, 'Is a dir', p)
        if p not in self.files:
            raise FileNotFoundError(errno.ENOENT, 'No such file', p)
        fd = self.next_fd; self.next_fd += 1
        self.fds[fd] = {'path': p, 'kind': 'file', 'pos': 0}
        return fd

    def fstat(self, fd):
        info = self.fds[fd]
        p = info['path']
        if info['kind'] == 'fifo':
            return FakeStat(stat.S_IFIFO | 0o600)
        if info['kind'] == 'dir':
            return FakeStat(stat.S_IFDIR | 0o755)
        sz = self.fstat_size_override.get(p, len(self.files[p]))
        return FakeStat(stat.S_IFREG | 0o644, sz)

    def close(self, fd):
        self.fds.pop(fd, None)

    def listdir(self, fd_or_path):
        base = self.fds[fd_or_path]['path'] if isinstance(fd_or_path, int) else fd_or_path
        prefix = base.rstrip('/') + '/'
        seen = set()
        for col in (self.dirs, self.files, self.fifos, self.symlinks):
            for p in col:
                if p.startswith(prefix):
                    rest = p[len(prefix):]
                    if rest and '/' not in rest:
                        seen.add(rest)
        return sorted(seen)

    def mkdir(self, path, mode=0o777, dir_fd=None):
        p = self._resolve_dir_fd(path, dir_fd)
        self.actions.append('MKDIR:' + p)
        if p in self.dirs or p in self.files:
            raise FileExistsError(errno.EEXIST, 'Exists', p)
        self.dirs.add(p)

    def unlink(self, path, dir_fd=None):
        p = self._resolve_dir_fd(path, dir_fd)
        self.actions.append('UNLINK:' + p)
        self.symlinks.pop(p, None)
        self.files.pop(p, None)
        self.fifos.discard(p)

    def rmdir(self, path, dir_fd=None):
        p = self._resolve_dir_fd(path, dir_fd)
        self.actions.append('RMDIR:' + p)
        self.dirs.discard(p)

    def replace(self, src, dst, src_dir_fd=None, dst_dir_fd=None):
        sp = self._resolve_dir_fd(src, src_dir_fd)
        dp = self._resolve_dir_fd(dst, dst_dir_fd)
        self.actions.append('REPLACE:' + dp)
        self.files[dp] = self.files.pop(sp)

    def link(self, src, dst, src_dir_fd=None, dst_dir_fd=None, follow_symlinks=True):
        assert not follow_symlinks
        target=self._resolve_dir_fd(dst,dst_dir_fd)
        if target in self.files:
            raise FileExistsError
        self.files[target]=self.files[self._resolve_dir_fd(src,src_dir_fd)]
        self.actions.append("LINK:"+target)

    def fchmod(self, fd, mode):
        pass

    def fsync(self, fd):
        pass

    def lseek(self, fd, pos, how):
        self.fds[fd]['pos'] = pos
        return pos

    def read(self, fd, n):
        info = self.fds[fd]
        data = self.files[info['path']]
        chunk = bytes(data[info['pos']:info['pos']+n])
        info['pos'] += len(chunk)
        return chunk

    def fdopen(self, fd, mode='rb', buffering=-1):
        fs = self
        class FakeFile:
            def __init__(self, fno, m):
                self._fd = fno
                self._mode = m
            def fileno(self):
                return self._fd
            def read(self, n=-1):
                info = fs.fds[self._fd]
                data = fs.files[info['path']]
                if n is None or n < 0:
                    out = bytes(data[info['pos']:])
                    info['pos'] = len(data)
                    return out
                out = bytes(data[info['pos']:info['pos']+n])
                info['pos'] += len(out)
                return out
            def write(self, b):
                info = fs.fds[self._fd]
                buf = fs.files[info['path']]
                pos = info['pos']
                buf[pos:pos+len(b)] = b
                info['pos'] = pos + len(b)
                return len(b)
            def flush(self):
                pass
            def seek(self, pos):
                fs.fds[self._fd]['pos'] = pos
            def truncate(self):
                info = fs.fds[self._fd]
                del fs.files[info['path']][info['pos']:]
            def close(self):
                fs.close(self._fd)
            def __enter__(self):
                return self
            def __exit__(self, *a):
                self.close()
        return FakeFile(fd, mode)

def run_script(fs, code, stdin_bytes=b''):
    fake_fcntl = types.SimpleNamespace(
        LOCK_SH=1, LOCK_EX=2,
        flock=lambda fd, op: fs.locks.append((fs.fds[fd]['path'], op)),
    )
    old_os, old_fcntl, old_stdin, old_stdout = sys.modules['os'], sys.modules.get('fcntl'), sys.stdin, sys.stdout
    fake_path = types.SimpleNamespace(
        samestat=os.path.samestat,
        realpath=fs.realpath, normpath=posixpath.normpath, join=posixpath.join,
        isabs=posixpath.isabs, dirname=posixpath.dirname, basename=posixpath.basename,
        isdir=lambda p: p in fs.dirs,
    )
    overrides = {
        'name': 'posix', 'sep': '/', 'SEEK_SET': 0,
        'O_RDONLY': O_RDONLY, 'O_WRONLY': O_WRONLY, 'O_RDWR': O_RDWR,
        'O_CREAT': O_CREAT, 'O_EXCL': O_EXCL,
        'O_NOFOLLOW': O_NOFOLLOW, 'O_NONBLOCK': O_NONBLOCK, 'O_DIRECTORY': O_DIRECTORY, 'O_CLOEXEC': O_CLOEXEC,
        'open': fs.open, 'lstat': fs.lstat, 'fstat': fs.fstat, 'readlink': fs.readlink,
        'close': fs.close, 'listdir': fs.listdir, 'mkdir': fs.mkdir, 'unlink': fs.unlink,
        'rmdir': fs.rmdir, 'link': fs.link, 'replace': fs.replace, 'fchmod': fs.fchmod, 'fsync': fs.fsync,
        'lseek': fs.lseek, 'read': fs.read, 'fdopen': fs.fdopen, 'urandom': old_os.urandom,
        'path': fake_path,
        'supports_dir_fd': {fs.open},
        'supports_fd': set(),
    }
    class _FakeOSProxy:
        def __getattr__(self, name):
            if name in overrides:
                return overrides[name]
            if name == 'scandir':
                raise AttributeError(name)
            return getattr(old_os, name)
    fake_os = _FakeOSProxy()
    buf_out = io.StringIO()
    sys.modules['os'] = fake_os
    sys.modules['fcntl'] = fake_fcntl
    sys.stdin = types.SimpleNamespace(buffer=io.BytesIO(stdin_bytes))
    sys.stdout = buf_out
    exit_code = None
    err_type = None
    try:
        exec(compile(code, '<remote>', 'exec'), {'__name__': '__main__'})
    except SystemExit as e:
        exit_code = str(e.code)
    except OSError as e:
        err_type = e.errno
    finally:
        sys.modules['os'] = old_os
        if old_fcntl is None:
            sys.modules.pop('fcntl', None)
        else:
            sys.modules['fcntl'] = old_fcntl
        sys.stdin = old_stdin
        sys.stdout = old_stdout
    return buf_out.getvalue(), exit_code, err_type

cases = json.loads(sys.stdin.read())
results = {}

# 1. ListFiles：所有符号链接（无论指向工作区外还是工作区内目录）均返回 is_dir=False, is_symlink=True
fs1 = FakePOSIX()
out, ec, et = run_script(fs1, cases['list'])
assert ec is None and et is None, (ec, et)
parsed_list = json.loads(out)
raw_items = parsed_list['items'] if isinstance(parsed_list, dict) else parsed_list
items = {it['name']: it for it in raw_items}
assert items['real_dir']['is_dir'] is True and items['real_dir']['is_symlink'] is False
assert items['escape_dir']['is_dir'] is False and items['escape_dir']['is_symlink'] is True
assert items['inner_dir_link']['is_dir'] is False and items['inner_dir_link']['is_symlink'] is True
results['list_ok'] = True

# 2. ReadFileContent：并发增长超 10MB 必须报 FILE_TOO_LARGE（绝不静默截断）且已加 LOCK_SH 与 O_NOFOLLOW|O_NONBLOCK
fs2 = FakePOSIX()
out, ec, et = run_script(fs2, cases['read_grow'])
assert ec == 'FILE_TOO_LARGE', (out, ec, et)
assert any(op == 1 and p == '/work/grow.log' for p, op in fs2.locks), fs2.locks
assert any(p == '/work/grow.log' and (fl & O_NOFOLLOW) and (fl & O_NONBLOCK) and dfd is not None for p, fl, dfd in fs2.open_flags)
results['read_grow_ok'] = True

# 3. ReadFileContent：命名管道 FIFO 立刻报 NOT_REGULAR_FILE 绝不阻塞
fs3 = FakePOSIX()
out, ec, et = run_script(fs3, cases['read_fifo'])
assert ec == 'NOT_REGULAR_FILE', (out, ec, et)
results['read_fifo_ok'] = True

# 4. ReadFileContent：指向工作区外符号链接立刻报 PATH_ESCAPE
fs4 = FakePOSIX()
out, ec, et = run_script(fs4, cases['read_escape'])
assert ec == 'PATH_ESCAPE', (out, ec, et)
results['read_escape_ok'] = True

# 5. MakeDir：经指向外部的符号链接建目录立刻报 PATH_ESCAPE 且零创建
fs5 = FakePOSIX()
out, ec, et = run_script(fs5, cases['mkdir_escape'])
assert ec == 'PATH_ESCAPE' and not fs5.actions, (ec, fs5.actions)
results['mkdir_escape_ok'] = True

# 6. DeletePath：删指向目录的符号链接仅 unlink 链接本身；删含外链的目录绝不删 /etc/secret
fs6 = FakePOSIX()
out, ec, et = run_script(fs6, cases['del_link'])
assert ec is None and fs6.actions == ['UNLINK:/work/inner_dir_link'] and '/work/real_dir' in fs6.dirs, (ec, fs6.actions)
fs7 = FakePOSIX()
out, ec, et = run_script(fs7, cases['del_tree'])
assert ec is None and '/etc/secret' in fs7.files and '/work/real_dir' not in fs7.dirs, (ec, fs7.actions)
results['delete_ok'] = True

# 7. save_remote_file.py：正常保存加 LOCK_EX + dir_fd；TOCTOU 窗口被替换为外链时被 O_NOFOLLOW (ELOOP) 拦截且 /etc/secret 零改动
fs8 = FakePOSIX()
fs8.toctou_swap = ('/work/ok.txt', '/etc/secret')
save_call = cases['save'] + "\nsave_file('Lg==', 'b2sudHh0', 5, '', '')\n"
out, ec, et = run_script(fs8, save_call, b'EVIL!')
assert et == errno.ELOOP and bytes(fs8.files['/etc/secret']) == b'TOP_SECRET', (out, ec, et, fs8.files['/etc/secret'])

fs9 = FakePOSIX()
save_ok_call = cases['save'] + "\nsave_file('Lg==', 'b2sudHh0', 5, '', '')\n"
out, ec, et = run_script(fs9, save_ok_call, b'NEW!!')
assert ec is None and et is None and bytes(fs9.files['/work/ok.txt']) == b'NEW!!', (out, ec, et)
assert any(op == 2 and p == '/work/ok.txt' for p, op in fs9.locks), fs9.locks

# 8. save_remote_file.py：POSIX dir_fd 下乐观锁不匹配报 VERSION_CONFLICT 且零改写；工作区内符号链接保留链接并更新真实目标
fs10 = FakePOSIX()
save_conflict = cases['save'] + "\nsave_file('Lg==', 'b2sudHh0', 5, '0000000000000000000000000000000000000000000000000000000000000000', '')\n"
out, ec, et = run_script(fs10, save_conflict, b'STALE')
assert ec == 'VERSION_CONFLICT' and bytes(fs10.files['/work/ok.txt']) == b'hello-world', (out, ec, et)

fs11 = FakePOSIX()
save_inner_link = cases['save'] + "\nsave_file('Lg==', 'aW5uZXJfZmlsZV9saW5r', 4, '', '')\n"
out, ec, et = run_script(fs11, save_inner_link, b'LINK')
assert ec is None and et is None and bytes(fs11.files['/work/ok.txt']) == b'LINK' and fs11.symlinks['/work/inner_file_link'] == 'ok.txt', (out, ec, et)
fs12 = FakePOSIX()
new_call=cases['save']+"\nsave_file('Lg==','bmV3LnR4dA==',5,'new','')\n"
out,ec,et=run_script(fs12,new_call,b'FIRST')
assert ec is None and et is None and 'LINK:/work/new.txt' in fs12.actions,(out,ec,et)
out,ec,et=run_script(fs12,new_call,b'OTHER')
assert ec=='VERSION_CONFLICT' and bytes(fs12.files['/work/new.txt'])==b'FIRST'
results['save_ok'] = True

print(json.dumps(results))
`
	payload, _ := json.Marshal(map[string]string{
		"list":         listScript,
		"read_grow":    readNormalScript,
		"read_fifo":    readFifoScript,
		"read_escape":  readEscapeScript,
		"mkdir_escape": mkdirEscapeScript,
		"del_link":     delLinkScript,
		"del_tree":     delTreeScript,
		"save":         saveRemoteFileScript,
	})
	cmd := exec.CommandContext(ctx, pyBin, "-I", "-B", "-X", "utf8", "-c", harness)
	cmd.Stdin = bytes.NewReader(payload)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("POSIX dir_fd 全链路安全验证失败: err=%v\n输出:\n%s", runErr, string(out))
	}
	if !strings.Contains(string(out), `"save_ok": true`) || !strings.Contains(string(out), `"read_grow_ok": true`) {
		t.Fatalf("POSIX dir_fd 验证输出异常: %s", string(out))
	}
}

func TestR29SimModeMakeDirPrecheckAndSnippetPatchLimits(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "wb_r29_sim.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(
		`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		 VALUES ('node-sim', '演练卡', 'colab', 'T4', 16, 'running', 'simulation', ?, ?, ?)`,
		now, now, now,
	); err != nil {
		t.Fatal(err)
	}
	svc := NewService(store, WithDefaultMode(core.ModeSimulation))

	// 1. 演练模式在已有文件 README.md 下建多级子目录失败后，绝不残留孤儿目录。
	if _, err := svc.MakeDir(ctx, "node-sim", "README.md/a/b/c"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("在文件下建目录应返回 ErrInvalidInput，实际 %v", err)
	}
	fs := svc.ensureSimNodeFS("node-sim")
	svc.simFilesMu.Lock()
	_, orphan := fs["README.md/a/b/c"]
	svc.simFilesMu.Unlock()
	if orphan {
		t.Fatal("演练模式 MakeDir 失败后残留了孤儿目录")
	}

	// 2. UpdateSnippet 必须校验标题/命令/描述长度上限，与 CreateSnippet 一致。
	snp, err := svc.CreateSnippet(ctx, SnippetCreateInput{Title: "正常", Command: "pwd"})
	if err != nil {
		t.Fatal(err)
	}
	longTitle := strings.Repeat("长", 81)
	if _, err := svc.UpdateSnippet(ctx, snp.ID, SnippetPatchInput{Title: &longTitle}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("超 80 字符标题 Patch 未被拦截: %v", err)
	}
	longCmd := strings.Repeat("x", 4097)
	if _, err := svc.UpdateSnippet(ctx, snp.ID, SnippetPatchInput{Command: &longCmd}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("超 4096 字符命令 Patch 未被拦截: %v", err)
	}
}
