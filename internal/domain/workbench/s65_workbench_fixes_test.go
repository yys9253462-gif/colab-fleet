// 本文件为 S65 工作台安全与终端语义修复的先红后绿回归测试（S64-A28-01/02/04/05/06、S64-A32-02）。
package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestS65PutFileContentAuthBeforeBodyDecode(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s65_wb_auth.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	authSvc := auth.NewService(store, 24)
	if _, _, err := authSvc.SetupAdmin(ctx, "S65WorkbenchPass12!"); err != nil {
		t.Fatal(err)
	}
	wbSvc := NewService(store, WithDefaultMode(core.ModeSimulation))

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("test", "1.0.0"))
	RegisterRoutes(api, wbSvc, authSvc)

	// S64-A28-01：无 Authorization 头发送畸形 JSON 至 PUT /api/workbench/node-1/files/content，
	// 必须在解码 32 MiB 请求体前即刻拦截并返回 HTTP 401，绝不可返回 HTTP 400。
	req := httptest.NewRequest(http.MethodPut, "/api/workbench/node-1/files/content", strings.NewReader(`{"path":`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("S64-A28-01 未鉴权畸形 JSON PUT 应在解码前返回 401，实际返回 %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestS65WorkbenchExecHistoryRedactsQuotedSecrets(t *testing.T) {
	// S64-A32-02：工作台执行历史落盘与回显对带引号凭据零明文泄漏。
	raw := `export client_secret="FAKE-WB-CS-101" secret='FAKE-WB-SEC-102' access_token="FAKE-WB-AT-103" api_key="FAKE-WB-AK-104"`
	masked := redactWorkbenchHistoryText(raw)
	for _, secret := range []string{"FAKE-WB-CS-101", "FAKE-WB-SEC-102", "FAKE-WB-AT-103", "FAKE-WB-AK-104"} {
		if strings.Contains(masked, secret) {
			t.Fatalf("S64-A32-02 工作台执行历史明文泄露凭据 %q，脱敏结果: %s", secret, masked)
		}
	}
}

func TestS65MaxExecCodeBytesRespectsLinuxArgLimit(t *testing.T) {
	// S64-A28-05：工作台允许的最大命令正文 + 4 KiB 包装余量必须严格低于 Linux MAX_ARG_STRLEN（131,072 字节含 NUL）。
	const linuxMaxArgStrlen = 131072
	if MaxExecCodeBytes+4096 >= linuxMaxArgStrlen {
		t.Fatalf("S64-A28-05 MaxExecCodeBytes(%d)+4096=%d 超过 Linux MAX_ARG_STRLEN(%d)，边界脚本必然 E2BIG",
			MaxExecCodeBytes, MaxExecCodeBytes+4096, linuxMaxArgStrlen)
	}
}

func TestS65PreparePureCDExecFixesDashAndTildePlusMinus(t *testing.T) {
	// S64-A28-06：
	// 1. cd - -- 与 cd - -L 遇到 '-' 后必须置 endOfOpts=true，不得吃掉后续参数误判单参数回切 prevCwd。
	for _, cmd := range []string{"cd - --", "cd - -L"} {
		execCode, localErr := preparePureCDExec(cmd, "/work/cur", "/work/prev")
		if localErr != "" {
			continue
		}
		if strings.Contains(execCode, "/work/prev") {
			t.Fatalf("S64-A28-06 %q 不应被误判为合法单参数 cd - 切回 prevCwd，实际生成: %s", cmd, execCode)
		}
	}
	// 2. cd ~+ 与 cd ~- 依赖会话 cwd/prevCwd，绝不可跳过 cwdGuardSuffix 直接脱离会话目录执行。
	execPlus, errPlus := preparePureCDExec("cd ~+", "/work/cur", "/work/prev")
	if errPlus != "" || !strings.Contains(execPlus, "/work/cur") {
		t.Fatalf("S64-A28-06 cd ~+ 必须受会话 cwd(/work/cur) 保护，实际 exec=%q err=%q", execPlus, errPlus)
	}
	execMinus, errMinus := preparePureCDExec("cd ~-", "/work/cur", "/work/prev")
	if errMinus != "" || !strings.Contains(execMinus, "/work/prev") {
		t.Fatalf("S64-A28-06 cd ~- 必须关联会话 prevCwd(/work/prev)，实际 exec=%q err=%q", execMinus, errMinus)
	}
	_, errMinusNoPrev := preparePureCDExec("cd ~-", "/work/cur", "")
	if errMinusNoPrev == "" {
		t.Fatalf("S64-A28-06 无 prevCwd 时执行 cd ~- 应明确报错拦截")
	}
}

func TestS65RemoteFileListDirFirstBeforeTruncation(t *testing.T) {
	// S64-A28-04：在超 MaxRemoteListEntries（2000）项的目录中，排序靠后的子目录 z_subdir 绝不可被字典序靠前的普通文件截断挤出。
	pythonBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("缺少 python3，跳过远端目录列表 Python 脚本实测")
	}
	dir := t.TempDir()
	for i := 0; i < MaxRemoteListEntries+30; i++ {
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("a_file_%04d.txt", i)))
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	if err := os.Mkdir(filepath.Join(dir, "z_important_subdir"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s65_wb_files.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 插入 1 个运行中 live 节点并接入本地 python3 执行器实跑真实渲染脚本。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes(id, name, gpu_type, status, mode, created_at, updated_at, last_heartbeat_at)
		VALUES('node-s65-fs', '本地目录测试', 'G4', 'running', 'live', '2026-12-20T00:00:00Z', '2026-12-20T00:00:00Z', '2026-12-20T00:00:00Z')
	`); err != nil {
		t.Fatal(err)
	}
	execAdapter := &localPythonExecutor{bin: pythonBin}
	captureExec := &scriptCaptureExecutor{real: execAdapter, overrideRoot: dir}
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithExecutor(captureExec))

	res, err := svc.ListFiles(ctx, "node-s65-fs", "")
	if err != nil {
		t.Fatalf("执行远端列表脚本失败: %v", err)
	}
	if !res.Truncated || res.TotalEntries != MaxRemoteListEntries+31 {
		t.Fatalf("截断与总数元数据异常: truncated=%v total=%d", res.Truncated, res.TotalEntries)
	}
	foundDir := false
	for _, it := range res.Items {
		if it.Name == "z_important_subdir" && it.IsDir {
			foundDir = true
			break
		}
	}
	if !foundDir {
		t.Fatalf("S64-A28-04 超 %d 项目录中子目录 z_important_subdir 被普通文件截断丢失（items=%d）", MaxRemoteListEntries, len(res.Items))
	}
}

type localPythonExecutor struct{ bin string }

func (e *localPythonExecutor) Exec(ctx context.Context, _ NodeTarget, lang, code string, timeout time.Duration) (ExecOutput, error) {
	if lang != "python" {
		return ExecOutput{}, errors.New("only python supported")
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, e.bin, "-I", "-c", code)
	out, err := cmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
			err = nil
		}
	}
	return ExecOutput{ExitCode: exitCode, Stdout: string(out)}, err
}

type scriptCaptureExecutor struct {
	real         NodeExecutor
	overrideRoot string
}

func (e *scriptCaptureExecutor) Exec(ctx context.Context, node NodeTarget, lang, code string, timeout time.Duration) (ExecOutput, error) {
	// 将默认 /content 根目录替换为临时测试目录，严格验证真实的 _pick_bounded_names 逻辑。
	overrideB64, _ := json.Marshal(e.overrideRoot)
	patched := strings.Replace(code, "root = os.path.realpath(base64.b64decode(", "root = os.path.realpath("+string(overrideB64)+") # ", 1)
	return e.real.Exec(ctx, node, lang, patched, timeout)
}
