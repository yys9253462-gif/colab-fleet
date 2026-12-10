// 包 workbench 远端命令执行、历史记录、命令书签 CRUD 与 coder/websocket 一次性票据交互终端单元测试。
package workbench_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func setupWorkbenchTest(t *testing.T, mode core.RuntimeMode, exec workbench.NodeExecutor) (*db.Store, *auth.Service, *workbench.Service, chi.Router, string) {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "wb_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authSvc := auth.NewService(store, 24)
	token, _, err := authSvc.SetupAdmin(ctx, "FAKE-WB-ADMIN-PASS-2026-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	opts := []workbench.Option{workbench.WithDefaultMode(mode)}
	if exec != nil {
		opts = append(opts, workbench.WithExecutor(exec))
	}
	wbSvc := workbench.NewService(store, opts...)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("工作台单测契约", "test"))
	workbench.RegisterRoutes(api, wbSvc, authSvc)
	workbench.MountWS(r, wbSvc, authSvc)

	now := core.UTCNowISO()
	_, err = store.SQL.Exec(
		`INSERT INTO pool_nodes (
			id, name, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES
			('node-wb-run', '在线黑井卡', 'colab', 'G4-Blackwell-96GB', 96.0, 24.5, 195.0, 40.0, 35.0, 12.35, 'running', ?, 0, ?, ?, ?),
			('node-wb-stop', '已停机老卡', 'colab', 'T4-16GB', 16.0, 0.0, 195.0, 0.0, 0.0, 1.96, 'stopped', ?, 1, ?, ?, ?)`,
		string(mode), now, now, now, string(mode), now, now, now,
	)
	if err != nil {
		t.Fatalf("插入测试节点失败: %v", err)
	}
	return store, authSvc, wbSvc, r, token
}

func TestWorkbenchExecHistoryAndSnippetsCRUD(t *testing.T) {
	execMock := workbench.NodeExecutorFunc(func(_ context.Context, node workbench.NodeTarget, lang, code string, _ time.Duration) (workbench.ExecOutput, error) {
		return workbench.ExecOutput{
			ExitCode: 0,
			Stdout:   "执行成功[" + node.ID + "/" + lang + "]: " + code,
		}, nil
	})
	_, _, _, router, token := setupWorkbenchTest(t, core.ModeLive, execMock)

	// 1. 未鉴权 401 拦截
	recUnauth := httptest.NewRecorder()
	router.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/api/workbench/snippets", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("未登录访问书签应返 401，实际 %d", recUnauth.Code)
	}

	// 2. 书签 CRUD 与非法分类 400 拦截
	reqBadCat := httptest.NewRequest(http.MethodPost, "/api/workbench/snippets", bytes.NewBufferString(`{"title":"非法","command":"ls","category":"unknown_cat"}`))
	reqBadCat.Header.Set("Authorization", "Bearer "+token)
	reqBadCat.Header.Set("Content-Type", "application/json")
	recBadCat := httptest.NewRecorder()
	router.ServeHTTP(recBadCat, reqBadCat)
	if recBadCat.Code != http.StatusBadRequest {
		t.Fatalf("非法书签分类应返 400，实际 %d", recBadCat.Code)
	}

	reqCreate := httptest.NewRequest(http.MethodPost, "/api/workbench/snippets", bytes.NewBufferString(`{"title":"查显卡显存","command":"nvidia-smi","category":"gpu","description":"快速体检"}`))
	reqCreate.Header.Set("Authorization", "Bearer "+token)
	reqCreate.Header.Set("Content-Type", "application/json")
	recCreate := httptest.NewRecorder()
	router.ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("创建命令书签失败: code=%d body=%s", recCreate.Code, recCreate.Body.String())
	}
	var snp workbench.Snippet
	_ = json.Unmarshal(recCreate.Body.Bytes(), &snp)

	reqPatch := httptest.NewRequest(http.MethodPatch, "/api/workbench/snippets/"+snp.ID, bytes.NewBufferString(`{"title":"实时显卡体检"}`))
	reqPatch.Header.Set("Authorization", "Bearer "+token)
	reqPatch.Header.Set("Content-Type", "application/json")
	recPatch := httptest.NewRecorder()
	router.ServeHTTP(recPatch, reqPatch)
	if recPatch.Code != http.StatusOK || !strings.Contains(recPatch.Body.String(), "实时显卡体检") {
		t.Fatalf("编辑命令书签失败: code=%d body=%s", recPatch.Code, recPatch.Body.String())
	}

	reqDel := httptest.NewRequest(http.MethodDelete, "/api/workbench/snippets/"+snp.ID, nil)
	reqDel.Header.Set("Authorization", "Bearer "+token)
	recDel := httptest.NewRecorder()
	router.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("删除命令书签失败: code=%d", recDel.Code)
	}

	// 3. 在线节点执行 + 停机节点 409 拦截 + 历史落盘查询
	reqStop := httptest.NewRequest(http.MethodPost, "/api/workbench/node-wb-stop/exec", bytes.NewBufferString(`{"language":"bash","code":"uptime"}`))
	reqStop.Header.Set("Authorization", "Bearer "+token)
	reqStop.Header.Set("Content-Type", "application/json")
	recStop := httptest.NewRecorder()
	router.ServeHTTP(recStop, reqStop)
	if recStop.Code != http.StatusConflict {
		t.Fatalf("停机节点执行命令应返回 409，实际 %d", recStop.Code)
	}

	reqExec := httptest.NewRequest(http.MethodPost, "/api/workbench/node-wb-run/exec", bytes.NewBufferString(`{"language":"python","code":"print(42)"}`))
	reqExec.Header.Set("Authorization", "Bearer "+token)
	reqExec.Header.Set("Content-Type", "application/json")
	recExec := httptest.NewRecorder()
	router.ServeHTTP(recExec, reqExec)
	if recExec.Code != http.StatusOK || !strings.Contains(recExec.Body.String(), "print(42)") {
		t.Fatalf("在线节点执行失败: code=%d body=%s", recExec.Code, recExec.Body.String())
	}

	reqHist := httptest.NewRequest(http.MethodGet, "/api/workbench/node-wb-run/exec/history", nil)
	reqHist.Header.Set("Authorization", "Bearer "+token)
	recHist := httptest.NewRecorder()
	router.ServeHTTP(recHist, reqHist)
	if recHist.Code != http.StatusOK || !strings.Contains(recHist.Body.String(), "print(42)") {
		t.Fatalf("查询执行历史失败: code=%d body=%s", recHist.Code, recHist.Body.String())
	}
}

func TestWorkbenchWSTerminalTicketAuthReplayBlockAndInteractiveExec(t *testing.T) {
	_, authSvc, _, router, token := setupWorkbenchTest(t, core.ModeSimulation, nil)
	srv := httptest.NewServer(router)
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 反向 1：无票据无令牌必须返回 401 拒绝升级
	_, respNoAuth, err := websocket.Dial(ctx, wsBase+"/api/workbench/ws/node-wb-run", nil)
	if err == nil || respNoAuth == nil || respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无鉴权连接终端应返 401，实际 err=%v resp=%v", err, respNoAuth)
	}

	// 反向 2：拿错误用途（racer_sse）的流票据连工作台终端，必须返回 401 拒绝
	wrongTicket, _, _, err := authSvc.IssueStreamTicket("racer_sse", token)
	if err != nil {
		t.Fatalf("签发测试票据失败: %v", err)
	}
	_, respWrong, err := websocket.Dial(ctx, wsBase+"/api/workbench/ws/node-wb-run?ticket="+wrongTicket, nil)
	if err == nil || respWrong == nil || respWrong.StatusCode != http.StatusUnauthorized {
		t.Fatalf("异用途流票据应被拒绝 401，实际 err=%v resp=%v", err, respWrong)
	}

	// 正向：合法一次性 workbench_ws 票据建立真实 WebSocket 交互终端
	ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
	if err != nil {
		t.Fatalf("签发终端流票据失败: %v", err)
	}
	conn, respOK, err := websocket.Dial(ctx, wsBase+"/api/workbench/ws/node-wb-run?ticket="+ticket, nil)
	if err != nil || respOK.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("合法票据建立 WebSocket 失败: err=%v resp=%v", err, respOK)
	}
	defer conn.CloseNow()

	// 1. 收到欢迎横幅帧
	_, firstBytes, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(firstBytes), "已接入节点") {
		t.Fatalf("未收到终端欢迎帧: err=%v msg=%s", err, string(firstBytes))
	}

	// 2. 发送 clear 内置指令收到 clear 帧
	if err := conn.Write(ctx, websocket.MessageText, []byte("clear")); err != nil {
		t.Fatalf("发送 clear 失败: %v", err)
	}
	_, clearBytes, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(clearBytes), `"type":"clear"`) {
		t.Fatalf("clear 指令响应异常: err=%v msg=%s", err, string(clearBytes))
	}

	// 3. 发送 JSON 命令执行帧 nvidia-smi 并收到真实结构化输出
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"command":"nvidia-smi","language":"bash"}`)); err != nil {
		t.Fatalf("发送命令帧失败: %v", err)
	}
	_, outBytes, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(outBytes), "G4-Blackwell-96GB") || !strings.Contains(string(outBytes), `"type":"output"`) || !strings.Contains(string(outBytes), `"exit_code":0`) {
		t.Fatalf("终端命令执行返回异常: err=%v msg=%s", err, string(outBytes))
	}

	// 4. 发送 exit 优雅退出
	_ = conn.Write(ctx, websocket.MessageText, []byte("exit"))
	_, _, _ = conn.Read(ctx)

	// 反向 3：重放刚才已消费过的同一张一次性 nxt_ 票据，必须被 401 拦截！
	_, respReplay, err := websocket.Dial(ctx, wsBase+"/api/workbench/ws/node-wb-run?ticket="+ticket, nil)
	if err == nil || respReplay == nil || respReplay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("一次性流票据重放攻击未被 401 拦截: err=%v resp=%v", err, respReplay)
	}
}

func TestWorkbenchSimulationPrefersSandboxEvenWithExecutor_BUGV205(t *testing.T) {
	calledRealExec := false
	brokenExec := workbench.NodeExecutorFunc(func(_ context.Context, _ workbench.NodeTarget, _, _ string, _ time.Duration) (workbench.ExecOutput, error) {
		calledRealExec = true
		return workbench.ExecOutput{ExitCode: 1, Stderr: "真实 SSH 隧道不可达"}, errors.New("ssh dial failed")
	})

	store, _, wbSvc, _, _ := setupWorkbenchTest(t, core.ModeLive, brokenExec)
	ctx := context.Background()

	// 通过 system_settings.runtime_mode 切至 simulation，同时检验 core.ResolveRuntimeMode 生效与 BUG-V2-05 修复
	_, err := store.SQL.Exec(`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"simulation"', ?)`, core.UTCNowISO())
	if err != nil {
		t.Fatalf("写入 runtime_mode 失败: %v", err)
	}
	if got := wbSvc.RuntimeMode(ctx); got != core.ModeSimulation {
		t.Fatalf("设置 runtime_mode=simulation 后应返回 simulation，实际 %s", got)
	}

	rec, err := wbSvc.ExecCode(ctx, "node-wb-run", workbench.ExecRequest{Language: "bash", Code: "nvidia-smi"})
	if err != nil {
		t.Fatalf("演练模式执行命令失败: %v", err)
	}
	if calledRealExec {
		t.Fatal("BUG-V2-05 回归：演练模式绝不可调用真实 SSH 执行器")
	}
	if rec.ExitCode != 0 || !strings.Contains(rec.Stdout, "演练遥测回显") {
		t.Fatalf("演练模式应走安全沙箱返回回显: %+v", rec)
	}
	// 演练模式应支持 4 枚内置诊断命令与安全 Python 体检，同时严格拒绝高危/未支持脚本绝不假成功。
	for _, diagCmd := range []string{"df -h / /tmp", "free -h", "ps -eo pid,pcpu,pmem,cmd --sort=-pmem | head -n 15"} {
		diagRec, dErr := wbSvc.ExecCode(ctx, "node-wb-run", workbench.ExecRequest{Language: "bash", Code: diagCmd})
		if dErr != nil || diagRec.ExitCode != 0 || strings.TrimSpace(diagRec.Stdout) == "" {
			t.Fatalf("演练模式内置诊断命令 %q 应成功返回: %+v, err=%v", diagCmd, diagRec, dErr)
		}
	}
	pyOk, pyErr := wbSvc.ExecCode(ctx, "node-wb-run", workbench.ExecRequest{Language: "python", Code: "import torch\nprint(torch.cuda.is_available())"})
	if pyErr != nil || pyOk.ExitCode != 0 || !strings.Contains(pyOk.Stdout, "PyTorch") {
		t.Fatalf("演练模式 PyTorch 体检应成功返回: %+v, err=%v", pyOk, pyErr)
	}
	unsupported, err := wbSvc.ExecCode(ctx, "node-wb-run", workbench.ExecRequest{Language: "python", Code: "import os\nos.system('id')"})
	if err != nil || unsupported.ExitCode == 0 || unsupported.Stdout != "" {
		t.Fatalf("unsupported simulation should never report a successful execution: %+v, %v", unsupported, err)
	}
	if _, err := store.SQL.Exec("DELETE FROM system_settings WHERE key='runtime_mode'"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec("UPDATE pool_nodes SET mode='simulation' WHERE id='node-wb-run'"); err != nil {
		t.Fatal(err)
	}
	_, err = wbSvc.ExecCode(ctx, "node-wb-run", workbench.ExecRequest{Code: "pwd"})
	if !errors.Is(err, workbench.ErrSimulationNode) || calledRealExec {
		t.Fatalf("live mode must not dispatch a command for a simulation node: %v", err)
	}
}
