package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS62WorkbenchHistoryRedactsSecretsBeforePersist 验证 R3-PL-P2-02、R3-PL-OPT-02、R2-P2-7 与 OPT-4：
// 1. workbench_executions 落库前先全量脱敏再截断，绝不明文落盘命令与输出中的凭据；
// 2. workbenchSensitiveHeaderRe 单独调用不因分号漏脱敏多值 Cookie；
// 3. ExecRequest.Code 超过 128 KiB 上限返回 ErrInvalidInput；
// 4. ListExecHistory 同秒记录按 created_at DESC, id DESC 稳定排序。
func TestS62WorkbenchHistoryRedactsSecretsBeforePersist(t *testing.T) {
	ctx := t.Context()
	// 构造恰好跨越 160 KiB 历史截断边界的带密连接串，检验是否“先脱敏再截断”。
	pad := strings.Repeat("a", (160<<10)-40)
	boundarySecret := "postgres://admin:FAKE-BOUNDARY-PASS-9876@db.internal:5432/prod"
	fakeStdout := "Cookie: sid=FAKE-COOKIE-1111; csrftoken=FAKE-CSRF-2222\n" +
		"X-API-Key: FAKE-XAPIKEY-3333\n" +
		"HF_TOKEN=hf_FAKETOKENWB00001234\n" +
		pad + boundarySecret
	fakeStderr := "Authorization: Bearer sk-nexus-FAKE-STDERR-4444\n"
	fakeCmd := `curl -H "Authorization: Bearer sk-nexus-FAKE-CMD-5555" -H "X-Goog-Colab-Token: FAKE-COLAB-6666" https://user:FAKE-URLPASS-7777@example.invalid/api`

	execStub := NodeExecutorFunc(func(_ context.Context, _ NodeTarget, _, _ string, _ time.Duration) (ExecOutput, error) {
		return ExecOutput{ExitCode: 0, Stdout: fakeStdout, Stderr: fakeStderr}, nil
	})
	store, _, svc, _, _ := newR45TestEnv(t, core.ModeLive, execStub)

	if _, err := svc.ExecCode(ctx, "node-r45-a", ExecRequest{Language: "bash", Code: fakeCmd}); err != nil {
		t.Fatalf("ExecCode 失败：%v", err)
	}

	var storedCode, storedOut, storedErr string
	if err := store.SQL.QueryRowContext(ctx,
		`SELECT code, stdout, stderr FROM workbench_executions WHERE node_id = 'node-r45-a' ORDER BY created_at DESC, id DESC LIMIT 1`,
	).Scan(&storedCode, &storedOut, &storedErr); err != nil {
		t.Fatalf("查询 workbench_executions 失败：%v", err)
	}

	allStored := storedCode + "\n" + storedOut + "\n" + storedErr
	for _, secret := range []string{
		"sk-nexus-FAKE-CMD-5555",
		"FAKE-COLAB-6666",
		"FAKE-URLPASS-7777",
		"FAKE-COOKIE-1111",
		"FAKE-CSRF-2222",
		"FAKE-XAPIKEY-3333",
		"hf_FAKETOKENWB00001234",
		"FAKE-BOUNDARY-PASS-9876",
		"sk-nexus-FAKE-STDERR-4444",
	} {
		if strings.Contains(allStored, secret) {
			t.Errorf("workbench_executions 落库残留明文凭据 %q", secret)
		}
	}

	// 单独测试 workbenchSensitiveHeaderRe 对多值 Cookie 不因分号漏尾。
	singleMasked := workbenchSensitiveHeaderRe.ReplaceAllString("Cookie: sid=FAKE-A; session=FAKE-TAIL-8888", "${1}${2}[已脱敏]")
	if strings.Contains(singleMasked, "FAKE-TAIL-8888") {
		t.Errorf("workbenchSensitiveHeaderRe 遇分号漏脱敏多值 Cookie 尾部：%q", singleMasked)
	}

	// 验证 HTTP ExecRequest.Code 长度上限（128 KiB）。
	oversized := strings.Repeat("x", (128<<10)+1)
	if _, err := svc.ExecCode(ctx, "node-r45-a", ExecRequest{Language: "bash", Code: oversized}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("超过 128 KiB 的 ExecRequest.Code 应返 ErrInvalidInput，实际 err=%v", err)
	}

	// 验证同秒历史记录按 created_at DESC, id DESC 稳定排序。
	const sameTS = "2026-12-19T10:00:00Z"
	for _, id := range []string{"wbe-000000000001", "wbe-000000000009", "wbe-000000000005"} {
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO workbench_executions (id, node_id, language, code, exit_code, stdout, stderr, duration_ms, mode, created_at)
			 VALUES (?, 'node-r45-a', 'bash', 'echo ok', 0, 'ok', '', 1, 'live', ?)`, id, sameTS); err != nil {
			t.Fatal(err)
		}
	}
	hist, err := svc.ListExecHistory(ctx, "node-r45-a", 10)
	if err != nil {
		t.Fatal(err)
	}
	var sameTSIDs []string
	for _, h := range hist {
		if h.CreatedAt == sameTS {
			sameTSIDs = append(sameTSIDs, h.ID)
		}
	}
	if strings.Join(sameTSIDs, ",") != "wbe-000000000009,wbe-000000000005,wbe-000000000001" {
		t.Fatalf("同秒历史记录未按 id DESC 稳定排序，实际：%v", sameTSIDs)
	}
}

// TestS62WSTerminalNonTextIdleTimeoutPythonBuiltinsAndPingThrottle 验证 R2-P2-10、P2-9 与 P2-10：
// 1. 非文本帧（空二进制帧）不得刷新终端空闲超时；
// 2. Python 模式下 help/exit 不被 Bash 快捷指令截胡，非法类型 timeout_seconds 返回错误帧；
// 3. 高频 ping 心跳帧查库受节流保护，不放大数据库查询压力。
func TestS62WSTerminalNonTextIdleTimeoutPythonBuiltinsAndPingThrottle(t *testing.T) {
	t.Run("非文本帧不刷新空闲超时", func(t *testing.T) {
		origIdle := terminalIdleTimeout
		terminalIdleTimeout = 180 * time.Millisecond
		t.Cleanup(func() { terminalIdleTimeout = origIdle })

		verify := func(context.Context) (bool, error) { return true, nil }
		srv, loopDone := newV27WSTerminalFixture(t, newV27TerminalExecStub(), verify)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		conn := dialV27WS(t, ctx, srv)

		// 每 60ms 发一次空二进制帧，持续超过空闲超时 180ms：连接必须在超时后断开，不可无限保活。
		stopSpam := make(chan struct{})
		go func() {
			tk := time.NewTicker(60 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-stopSpam:
					return
				case <-tk.C:
					_ = conn.Write(ctx, websocket.MessageBinary, []byte{})
				}
			}
		}()
		defer close(stopSpam)

		select {
		case <-loopDone:
		case <-time.After(700 * time.Millisecond):
			t.Fatal("持续发送空二进制非文本帧无限重置了终端空闲超时，绕过了自动断连回收")
		}
	})

	t.Run("Python模式不截胡help与exit且严格校验timeout_seconds类型", func(t *testing.T) {
		var executed atomic.Int32
		execStub := NodeExecutorFunc(func(_ context.Context, _ NodeTarget, lang, code string, _ time.Duration) (ExecOutput, error) {
			executed.Add(1)
			return ExecOutput{ExitCode: 0, Stdout: "PY:" + lang + ":" + strings.TrimSpace(code) + "\n"}, nil
		})
		verify := func(context.Context) (bool, error) { return true, nil }
		srv, loopDone := newV27WSTerminalFixture(t, execStub, verify)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn := dialV27WS(t, ctx, srv)

		// 1. Python 模式输入 help 不得被 Bash 快捷指令截胡。
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","language":"python","command":"help"}`)); err != nil {
			t.Fatal(err)
		}
		_, rawOut, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawOut), "PY:") || executed.Load() != 1 {
			t.Fatalf("Python 模式下 help 被 Bash 快捷指令截胡：executed=%d frame=%s", executed.Load(), string(rawOut))
		}

		// 2. 非法类型 timeout_seconds（字符串 "60"）必须返回错误帧，而非静默回退 30 秒执行。
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","language":"bash","command":"pwd","timeout_seconds":"60"}`)); err != nil {
			t.Fatal(err)
		}
		_, rawErr, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawErr), `"type":"error"`) || executed.Load() != 1 {
			t.Fatalf("非法字符串 timeout_seconds 未报错被静默放行：executed=%d frame=%s", executed.Load(), string(rawErr))
		}

		_ = conn.Close(websocket.StatusNormalClosure, "done")
		<-loopDone
	})

	t.Run("高频ping帧查库受节流保护", func(t *testing.T) {
		var verifyCalls atomic.Int32
		verify := func(context.Context) (bool, error) {
			verifyCalls.Add(1)
			return true, nil
		}
		srv, loopDone := newV27WSTerminalFixture(t, newV27TerminalExecStub(), verify)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn := dialV27WS(t, ctx, srv)

		for range 20 {
			if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
				t.Fatal(err)
			}
			_, raw, err := conn.Read(ctx)
			if err != nil || !strings.Contains(string(raw), `"type":"pong"`) {
				t.Fatalf("ping 未收到 pong：raw=%q err=%v", string(raw), err)
			}
		}
		if calls := verifyCalls.Load(); calls > 6 {
			t.Fatalf("20 次高频 ping 触发了 %d 次会话查库，缺少心跳复核节流保护", calls)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
		<-loopDone
	})
}

// TestS62RemoteFilesAbsolutePathRejectionDeepRmtreeAndPermissions 验证 P2-7、P2-8 与 R2-P2-5：
// 1. sanitizeRemoteRelPath 拒绝带前导斜杠的非根绝对路径；
// 2. _rmtree_at 迭代安全删除超过 1100 层嵌套深目录，不触发 RecursionError 或句柄耗尽；
// 3. 新建远端目录/文件不再使用 0o777/0o666，重开暂存文件校验同 inode 身份。
func TestS62RemoteFilesAbsolutePathRejectionDeepRmtreeAndPermissions(t *testing.T) {
	// 1. 根目录 "" / "." / "/" 在 allowEmpty=true 时允许；非根绝对路径必须拒绝。
	for _, rootPath := range []string{"", ".", "/"} {
		got, err := sanitizeRemoteRelPath(rootPath, true)
		if err != nil || got != "" {
			t.Fatalf("根目录路径 %q 在 allowEmpty=true 时应返回空相对路径，实际 got=%q err=%v", rootPath, got, err)
		}
	}
	for _, absPath := range []string{"/etc/hosts", "/tmp/test.txt", "/models", `\etc\passwd`} {
		if got, err := sanitizeRemoteRelPath(absPath, false); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("绝对路径 %q（allowEmpty=false）应被拒绝返回 ErrInvalidInput，实际 got=%q err=%v", absPath, got, err)
		}
		if got, err := sanitizeRemoteRelPath(absPath, true); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("绝对路径 %q（allowEmpty=true）应被拒绝返回 ErrInvalidInput，实际 got=%q err=%v", absPath, got, err)
		}
	}

	// 2. 静态与权限检查：不再存在 0o777 建目录与 0o666 新建文件，且重开暂存文件校验 samestat。
	if strings.Contains(remoteDirFDHelperPy, "0o777") {
		t.Errorf("remoteDirFDHelperPy 仍使用 0o777 创建目录")
	}
	if strings.Contains(saveRemoteFileScript, "0o777") || strings.Contains(saveRemoteFileScript, "0o666") {
		t.Errorf("save_remote_file.py 仍使用 0o777 或 0o666 创建目录/文件")
	}
	if !strings.Contains(saveRemoteFileScript, "expected_st") && !strings.Contains(saveRemoteFileScript, "samestat(new_st") {
		t.Errorf("save_remote_file.py 重开暂存文件缺少同 inode (new_st) 身份复核")
	}

	// 3. Linux/WSL 下实测 DeletePath 删除 1150 层嵌套目录不报 RecursionError / EMFILE。
	if runtime.GOOS != "windows" {
		pyBin := findLocalPython(t)
		rootDir := t.TempDir()
		cur := filepath.Join(rootDir, "deep_root")
		if err := os.Mkdir(cur, 0o700); err != nil {
			t.Fatal(err)
		}
		// 用 python 构造 1150 层目录（超过默认递归深度 1000 与常见 ulimit -n 1024）。
		mkScript := `import os, sys
base = sys.argv[1]
fd = os.open(base, os.O_RDONLY | os.O_DIRECTORY)
try:
    for i in range(1150):
        os.mkdir("d", 0o700, dir_fd=fd)
        nxt = os.open("d", os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
        os.close(fd)
        fd = nxt
    leaf = os.open("leaf.txt", os.O_CREAT | os.O_WRONLY, 0o600, dir_fd=fd)
    os.write(leaf, b"ok")
    os.close(leaf)
finally:
    os.close(fd)
`
		if out, err := exec.Command(pyBin, "-c", mkScript, cur).CombinedOutput(); err != nil {
			t.Fatalf("构造 1150 层测试目录失败：%v out=%s", err, string(out))
		}
		_, _, svc, _, _ := newR45TestEnv(t, core.ModeLive, localPyExec{dir: rootDir, python: pyBin})
		if _, err := svc.DeletePath(t.Context(), "node-r45-a", "deep_root"); err != nil {
			t.Fatalf("删除 1150 层深目录失败：%v", err)
		}
		if _, statErr := os.Stat(cur); !os.IsNotExist(statErr) {
			t.Fatalf("深目录删除后仍存在：%v", statErr)
		}
	}
}

// TestS62WorkbenchPutLargeFileAndRouteSmoke 验证 HTTP 路由对非法绝对路径返回 400。
func TestS62WorkbenchPutLargeFileAndRouteSmoke(t *testing.T) {
	_, _, _, router, token := newR45TestEnv(t, core.ModeSimulation, nil)
	body, _ := json.Marshal(RemoteFileWriteInput{Path: "/etc/hosts", Content: "x"})
	req := httptest.NewRequest(http.MethodPut, "/api/workbench/node-r45-a/files/content", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT 绝对路径 /etc/hosts 应返 HTTP 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}
