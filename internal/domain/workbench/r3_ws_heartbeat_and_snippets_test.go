// 本文件验证第 3 轮工作台交互终端长命令期间周期保活心跳与并发写保护，并覆盖 ListSnippets 与 remoteWorkspaceRoot。
package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func newSlowTestExecutor(delay time.Duration) NodeExecutor {
	return NodeExecutorFunc(func(ctx context.Context, _ NodeTarget, _, command string, _ time.Duration) (ExecOutput, error) {
		select {
		case <-time.After(delay):
			return ExecOutput{
				Stdout:   "SLOW_CMD_DONE:" + strings.TrimSpace(command) + "\n",
				ExitCode: 0,
			}, nil
		case <-ctx.Done():
			return ExecOutput{Stderr: "已取消", ExitCode: 130}, ctx.Err()
		}
	})
}

func TestR3WSTerminalLongExecHeartbeatMutexAndSnippetsRoot(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "wb_r3.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authSvc := auth.NewService(store, 24)
	token, _, err := authSvc.SetupAdmin(ctx, "FAKE-WB-R3-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	nowISO := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES
			('node-r3-live', '长命令测试卡', 'colab', 'G4-96GB', 96, 10, 200, 30, 15, 12.35, 'running', 'live', 0, ?, ?, ?)`,
		nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}

	svc := NewService(store, WithDefaultMode(core.ModeLive), WithExecutor(newSlowTestExecutor(140*time.Millisecond)))

	// 1. 覆盖 remoteWorkspaceRoot 两条分支。
	if got := remoteWorkspaceRoot(NodeTarget{SourceType: "ssh"}); got != "." {
		t.Fatalf("SSH 节点工作区根路径预期 '.' 实际 %q", got)
	}
	if got := remoteWorkspaceRoot(NodeTarget{SourceType: "colab"}); got != "/content" {
		t.Fatalf("Colab 节点工作区根路径预期 '/content' 实际 %q", got)
	}

	// 2. 覆盖 ListSnippets 全量查询、分类筛选、中文别名与非法分类报错。
	if _, err := svc.CreateSnippet(ctx, SnippetCreateInput{Title: "查显卡", Command: "nvidia-smi", Category: "显卡监控"}); err != nil {
		t.Fatalf("创建测试书签失败: %v", err)
	}
	if _, err := svc.CreateSnippet(ctx, SnippetCreateInput{Title: "查磁盘", Command: "df -h", Category: "cleanup"}); err != nil {
		t.Fatalf("创建清理书签失败: %v", err)
	}
	allSnips, err := svc.ListSnippets(ctx, "")
	if err != nil || len(allSnips) != 2 {
		t.Fatalf("ListSnippets 全量查询失败: len=%d err=%v", len(allSnips), err)
	}
	gpuSnips, err := svc.ListSnippets(ctx, "显卡监控")
	if err != nil || len(gpuSnips) != 1 || gpuSnips[0].Category != "gpu" {
		t.Fatalf("ListSnippets 中文分类筛选失败: %+v err=%v", gpuSnips, err)
	}
	if _, err := svc.ListSnippets(ctx, "invalid_unknown_cat"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ListSnippets 非法分类应返回 ErrInvalidInput，实际 %v", err)
	}

	// 3. 缩窄保活心跳周期为 25ms，验证 140ms 长命令执行期持续收到保活 pong 帧且最终收到 output 帧无并发写冲突。
	origInterval := terminalExecHeartbeatInterval
	terminalExecHeartbeatInterval = 25 * time.Millisecond
	t.Cleanup(func() { terminalExecHeartbeatInterval = origInterval })

	r := chi.NewRouter()
	MountWS(r, svc, authSvc)
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)

	ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
	if err != nil {
		t.Fatalf("签发终端票据失败: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/workbench/ws/node-r3-live?ticket=" + ticket
	dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
	defer dialCancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("连接测试 WebSocket 终端失败: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "单测结束")

	// 读取欢迎系统帧。
	_, rawWelcome, err := conn.Read(dialCtx)
	if err != nil || !strings.Contains(string(rawWelcome), `"type":"system"`) {
		t.Fatalf("未收到终端欢迎帧: %q err=%v", string(rawWelcome), err)
	}

	// 发送一条耗时 140ms 的命令。
	if err := conn.Write(dialCtx, websocket.MessageText, []byte(`{"type":"exec","language":"bash","command":"echo long_job"}`)); err != nil {
		t.Fatalf("发送长命令帧失败: %v", err)
	}

	pongCount := 0
	gotOutput := false
	for !gotOutput {
		_, raw, rErr := conn.Read(dialCtx)
		if rErr != nil {
			t.Fatalf("等待长命令心跳与输出时连接异常中断: %v (已收 pong=%d)", rErr, pongCount)
		}
		var f wsServerFrame
		if jErr := json.Unmarshal(raw, &f); jErr != nil {
			t.Fatalf("服务端帧 JSON 损坏（疑似并发写交错）: %q err=%v", string(raw), jErr)
		}
		switch f.Type {
		case "pong":
			pongCount++
		case "output":
			gotOutput = true
			if f.ExitCode == nil || *f.ExitCode != 0 || !strings.Contains(f.Stdout, "SLOW_CMD_DONE:") {
				t.Fatalf("长命令输出帧不符合预期: %+v", f)
			}
		}
	}
	if pongCount < 2 {
		t.Fatalf("长命令执行期间未收到足够保活心跳帧（防短超时反代断连），预期 >=2 实际 %d", pongCount)
	}
}
