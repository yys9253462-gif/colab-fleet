// 本文件为 S55-P2-61（M25-02）演练模式交互终端适配 cd - 重写命令与防 cwd 污染回归测试。
package workbench

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS55M2502SimulationTerminalCDDash(t *testing.T) {
	// 1. 演练沙箱直测：剥离合法选项（-L/-P/-e/-@）与选项结束符 -- 后正确解析目标目录。
	for _, tc := range []struct {
		name     string
		cmd      string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{name: "双横线绝对路径", cmd: "cd -- '/content' && pwd", wantCode: 0, wantOut: "/content\n"},
		{name: "带 -P 选项与双横线", cmd: "cd -P -- '/content/work' && pwd", wantCode: 0, wantOut: "/content/work\n"},
		{name: "多选项与含空格路径", cmd: "cd -L -e -- '/tmp/my dir' && pwd", wantCode: 0, wantOut: "/tmp/my dir\n"},
		{name: "无参 cd 回默认目录", cmd: "cd && pwd", wantCode: 0, wantOut: "/content\n"},
		{name: "无状态演练单独 cd - 应报错非零", cmd: "cd -", wantCode: 1, wantErr: "尚无上一个工作目录"},
	} {
		t.Run("simulateExec/"+tc.name, func(t *testing.T) {
			got := simulateExec(NodeTarget{ID: "node-sim"}, "bash", tc.cmd)
			if got.ExitCode != tc.wantCode {
				t.Fatalf("命令 %q 退出码=%d，期望=%d（stdout=%q stderr=%q）", tc.cmd, got.ExitCode, tc.wantCode, got.Stdout, got.Stderr)
			}
			if tc.wantOut != "" && got.Stdout != tc.wantOut {
				t.Fatalf("命令 %q stdout=%q，期望=%q", tc.cmd, got.Stdout, tc.wantOut)
			}
			if tc.wantErr != "" && !strings.Contains(got.Stderr, tc.wantErr) {
				t.Fatalf("命令 %q stderr=%q，期望包含 %q", tc.cmd, got.Stderr, tc.wantErr)
			}
		})
	}

	// 2. 演练模式 WebSocket 交互终端端到端验证：无 prevCwd 不假成功，有 prevCwd 不污染会话 cwd。
	_, authSvc, _, router, token := newR45TestEnv(t, core.ModeSimulation, nil)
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

	// 2.1 无上一目录时执行 cd -：必须非零退出且通过 stderr 提示，严禁以 echo 退出码 0 假成功回显 >&2; exit 1。
	fNoPrev := runCmd("cd -")
	if fNoPrev.Type != "output" || fNoPrev.ExitCode == nil || *fNoPrev.ExitCode == 0 {
		t.Fatalf("无 prevCwd 执行 cd - 必须返回非零退出码，实际 frame=%+v", fNoPrev)
	}
	if strings.Contains(fNoPrev.Stdout, ">&2") || !strings.Contains(fNoPrev.Stderr, "尚无上一个工作目录") {
		t.Fatalf("无 prevCwd 执行 cd - 回显异常：stdout=%q stderr=%q", fNoPrev.Stdout, fNoPrev.Stderr)
	}

	// 2.2 先切入 /content 再切入 /content/work（建立 prevCwd="/content", cwd="/content/work"），
	// 再执行 cd - 切回 /content：严禁拼出 "/content/-- '/content" 污染 cwd。
	fInit := runCmd("cd /content")
	if fInit.ExitCode == nil || *fInit.ExitCode != 0 || fInit.Stdout != "/content\n" {
		t.Fatalf("cd /content 异常：%+v", fInit)
	}
	fWork := runCmd("cd /content/work")
	if fWork.ExitCode == nil || *fWork.ExitCode != 0 || fWork.Stdout != "/content/work\n" {
		t.Fatalf("cd /content/work 异常：%+v", fWork)
	}
	fBack := runCmd("cd -")
	if fBack.ExitCode == nil || *fBack.ExitCode != 0 || fBack.Stdout != "/content\n" {
		t.Fatalf("演练模式 cd - 应干净切回 /content，实际 frame=%+v", fBack)
	}

	// 2.3 带选项 cd -P - 切回 /content/work，随后相对路径 cd sub 校验会话 cwd 未受污染。
	fBackP := runCmd("cd -P -")
	if fBackP.ExitCode == nil || *fBackP.ExitCode != 0 || fBackP.Stdout != "/content/work\n" {
		t.Fatalf("演练模式 cd -P - 应切回 /content/work，实际 frame=%+v", fBackP)
	}
	fSub := runCmd("cd sub")
	if fSub.ExitCode == nil || *fSub.ExitCode != 0 || fSub.Stdout != "/content/work/sub\n" {
		t.Fatalf("会话 cwd 被污染：cd sub 期望 /content/work/sub，实际 frame=%+v", fSub)
	}
}
