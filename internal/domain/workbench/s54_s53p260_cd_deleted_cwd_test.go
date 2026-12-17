package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P260DeletedCwdRelativeCDDoesNotFallbackHome 验证 S53-P2-60：
// 1. 交互终端已记录工作目录被删后，相对路径切换（cd .. / cd sub / cd '~'）绝不能静默回退家目录 || cd ~ 跳错目录，必须走 cwdGuardSuffix 报错拒绝；
// 2. 绝对路径（cd /tmp）与家目录（cd / cd ~ / cd ~/sub）不依赖已删除的旧目录，可正常脱困切入；
// 3. 会话内存维护 prevCwd，支持在旧目录被删后通过 cd - 切回上一个有效目录。
func TestS54S53P260DeletedCwdRelativeCDDoesNotFallbackHome(t *testing.T) {
	var mu sync.Mutex
	var recorded []string

	execStub := NodeExecutorFunc(func(_ context.Context, _ NodeTarget, _, code string, _ time.Duration) (ExecOutput, error) {
		mu.Lock()
		recorded = append(recorded, code)
		mu.Unlock()
		switch {
		case strings.Contains(code, "cd /content/work"):
			return ExecOutput{ExitCode: 0, Stdout: "/content/work\n"}, nil
		case strings.Contains(code, cwdFallbackSuffix) && strings.Contains(code, "cd .."):
			// 复现旧 bug：若走了 || cd ~ 回退家目录 /root，再执行 cd .. 就会静默跳到 /。
			return ExecOutput{ExitCode: 0, Stdout: "/\n"}, nil
		case strings.Contains(code, cwdGuardSuffix) && strings.Contains(code, "cd .."):
			return ExecOutput{ExitCode: 1, Stderr: "当前工作目录已不存在，请先 cd 到有效目录\n"}, nil
		case strings.Contains(code, "cd '/content'") || strings.Contains(code, "cd /content"):
			return ExecOutput{ExitCode: 0, Stdout: "/content\n"}, nil
		case strings.Contains(code, "cd /tmp"):
			return ExecOutput{ExitCode: 0, Stdout: "/tmp\n"}, nil
		default:
			return ExecOutput{ExitCode: 0, Stdout: "RAN:" + code + "\n"}, nil
		}
	})

	_, authSvc, _, router, token := newR45TestEnv(t, core.ModeLive, execStub)
	srv := httptest.NewServer(router)
	defer srv.Close()

	ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/workbench/ws/node-r45-a?ticket="+ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}

	runCmd := func(cmd string) wsServerFrame {
		t.Helper()
		b, _ := json.Marshal(wsClientFrame{Type: "exec", Command: cmd, Language: "bash"})
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
		var f wsServerFrame
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if json.Unmarshal(raw, &f) != nil || f.Type == "pong" {
				continue
			}
			return f
		}
	}

	// 1. 先从初始目录 /content 切换到 /content/work（此时 prevCwd="/content", cwd="/content/work"）。
	f1 := runCmd("cd /content/work")
	if f1.Type != "output" || f1.ExitCode == nil || *f1.ExitCode != 0 {
		t.Fatalf("cd /content/work 期望成功，实际 %+v", f1)
	}

	// 2. 模拟 /content/work 已被删除，执行相对路径 cd ..：严禁走 cwdFallbackSuffix 回退 ~ 跳到 /！
	f2 := runCmd("cd ..")
	if f2.Type != "output" || f2.ExitCode == nil || *f2.ExitCode == 0 {
		t.Fatalf("旧工作目录失效时相对路径 cd .. 必须拒绝（非零退出），实际 %+v", f2)
	}
	if !strings.Contains(f2.Stderr, "当前工作目录已不存在") {
		t.Fatalf("旧目录失效时相对路径 cd .. 应明确提示当前工作目录已不存在，实际 stderr=%q", f2.Stderr)
	}
	mu.Lock()
	lastCode := recorded[len(recorded)-1]
	mu.Unlock()
	if strings.Contains(lastCode, cwdFallbackSuffix) {
		t.Fatalf("相对路径 cd .. 严禁使用 || cd ~ 回退包装：%q", lastCode)
	}
	if !strings.Contains(lastCode, cwdGuardSuffix) {
		t.Fatalf("相对路径 cd .. 应使用 cwdGuardSuffix 保护旧目录：%q", lastCode)
	}

	// 3. 验证 cwd 未被污染为 /，且绝对路径 cd /tmp 不依赖旧目录可直接切入（不含 cwdFallbackSuffix 也不含 cwdGuardSuffix）。
	f3 := runCmd("cd /tmp")
	if f3.Type != "output" || f3.ExitCode == nil || *f3.ExitCode != 0 {
		t.Fatalf("绝对路径 cd /tmp 应直接成功脱困，实际 %+v", f3)
	}
	mu.Lock()
	absCode := recorded[len(recorded)-1]
	mu.Unlock()
	if strings.Contains(absCode, cwdFallbackSuffix) || strings.Contains(absCode, cwdGuardSuffix) {
		t.Fatalf("绝对路径 cd /tmp 不应依赖旧目录包装：%q", absCode)
	}

	// 4. 切到 /content/work 后使用 cd - 切回上一个目录 /tmp。
	_ = runCmd("cd /content/work")
	fBack := runCmd("cd -")
	if fBack.Type != "output" || fBack.ExitCode == nil || *fBack.ExitCode != 0 {
		t.Fatalf("cd - 应切回上一个目录，实际 %+v", fBack)
	}
	mu.Lock()
	backCode := recorded[len(recorded)-1]
	mu.Unlock()
	if !strings.Contains(backCode, "'/tmp'") {
		t.Fatalf("cd - 应展开为切回上一个目录 '/tmp'，实际下发命令=%q", backCode)
	}

	// 4.1 边界词法：cd ~ 免依赖旧目录，而带引号的 cd '~' 与 cd -- - 均属相对目录必须带 cwdGuardSuffix。
	if got := buildPureCDExecCommand("cd ~", "/content/deleted", ""); got != "cd ~ && pwd" {
		t.Fatalf("cd ~ 应免依赖旧目录直接执行，实际 %q", got)
	}
	if got := buildPureCDExecCommand("cd ~/sub", "/content/deleted", ""); got != "cd ~/sub && pwd" {
		t.Fatalf("cd ~/sub 应免依赖旧目录直接执行，实际 %q", got)
	}
	if got := buildPureCDExecCommand("cd '~'", "/content/deleted", ""); !strings.Contains(got, cwdGuardSuffix) {
		t.Fatalf("带引号的相对路径 cd '~' 必须走 cwdGuardSuffix 保护，实际 %q", got)
	}
	if got := buildPureCDExecCommand("cd -- -", "/content/deleted", "/tmp"); !strings.Contains(got, cwdGuardSuffix) {
		t.Fatalf("cd -- - 是字面目录 '-' 而非上一目录，必须走 cwdGuardSuffix 保护，实际 %q", got)
	}

	// 5. POSIX / WSL 真 bash 端到端实跑：真实删除目录后执行包装命令，确认绝不跳入家目录父目录。
	if runtime.GOOS != "windows" {
		if bashBin, err := exec.LookPath("bash"); err == nil {
			base := t.TempDir()
			work := filepath.Join(base, "work")
			if err := os.Mkdir(work, 0o755); err != nil {
				t.Fatal(err)
			}
			// 建一个带真实 bash 执行器的服务，初始目录切到 work，随后物理删除 work。
			realBashExec := NodeExecutorFunc(func(runCtx context.Context, _ NodeTarget, _, code string, _ time.Duration) (ExecOutput, error) {
				cmd := exec.CommandContext(runCtx, bashBin, "-c", code)
				var so, se bytes.Buffer
				cmd.Stdout = &so
				cmd.Stderr = &se
				err := cmd.Run()
				ec := 0
				if err != nil {
					if ee, ok := err.(*exec.ExitError); ok {
						ec = ee.ExitCode()
					} else {
						return ExecOutput{}, err
					}
				}
				return ExecOutput{ExitCode: ec, Stdout: so.String(), Stderr: se.String()}, nil
			})
			_, authBash, _, routerBash, tokBash := newR45TestEnv(t, core.ModeLive, realBashExec)
			srvBash := httptest.NewServer(routerBash)
			defer srvBash.Close()
			tk, _, _, err := authBash.IssueStreamTicket("workbench_ws", tokBash)
			if err != nil {
				t.Fatal(err)
			}
			bCtx, bCancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer bCancel()
			bc, _, err := websocket.Dial(bCtx, "ws"+strings.TrimPrefix(srvBash.URL, "http")+"/api/workbench/ws/node-r45-a?ticket="+tk, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer bc.CloseNow()
			_, _, _ = bc.Read(bCtx)

			sendBash := func(c string) wsServerFrame {
				payload, _ := json.Marshal(wsClientFrame{Type: "exec", Command: c, Language: "bash"})
				if err := bc.Write(bCtx, websocket.MessageText, payload); err != nil {
					t.Fatal(err)
				}
				var f wsServerFrame
				for {
					_, raw, err := bc.Read(bCtx)
					if err != nil {
						t.Fatal(err)
					}
					if json.Unmarshal(raw, &f) != nil || f.Type == "pong" {
						continue
					}
					return f
				}
			}
			if r := sendBash("cd " + shellSingleQuote(work)); r.ExitCode == nil || *r.ExitCode != 0 {
				t.Fatalf("真 bash 切入临时目录失败: %+v", r)
			}
			if err := os.Remove(work); err != nil {
				t.Fatal(err)
			}
			// 目录已删除：执行相对路径 cd .. 必须报错拒绝，绝不能回退 ~ 后跳入家目录上一级！
			rRel := sendBash("cd ..")
			if rRel.ExitCode == nil || *rRel.ExitCode == 0 || !strings.Contains(rRel.Stderr, "当前工作目录已不存在") {
				t.Fatalf("真 bash 在已删目录执行 cd .. 应报错拒绝，实际 %+v", rRel)
			}
			// 绝对路径 cd <base> 必须成功脱困！
			rAbs := sendBash("cd " + shellSingleQuote(base))
			if rAbs.ExitCode == nil || *rAbs.ExitCode != 0 || !strings.Contains(rAbs.Stdout, base) {
				t.Fatalf("真 bash 在已删目录后执行绝对路径 cd 应脱困成功，实际 %+v", rAbs)
			}
		}
	}
}
