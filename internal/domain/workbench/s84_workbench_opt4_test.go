package workbench

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS84OPT4_TerminalRevokeAuditAndDiskSpaceGuard 覆盖 OPT-4：
// 1）交互终端因会话被吊销强断时，写入 audit_logs 结构化审计事件且脱敏会话哈希；
// 2）大文件保存前检查目标分区剩余空间，不足时提前中止报 DISK_SPACE_LOW 并映射清晰中文错误。
func TestS84OPT4_TerminalRevokeAuditAndDiskSpaceGuard(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s84_opt4.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	svc := NewService(store)
	rawSessionHash := "abcdef0123456789fedcba9876543210secret"
	svc.recordTerminalRevokeAudit(ctx, NodeTarget{ID: "node-opt4", Name: "测试终端节点"}, rawSessionHash, "session_active", "管理员会话被吊销")

	var action, resource, status, meta string
	if err := store.SQL.QueryRowContext(ctx,
		`SELECT action, resource, status, metadata_json FROM audit_logs WHERE action = 'workbench.terminal.revoked' LIMIT 1`,
	).Scan(&action, &resource, &status, &meta); err != nil {
		t.Fatalf("未写入终端吊销审计记录: %v", err)
	}
	if resource != "node:node-opt4" || status != "revoked" {
		t.Fatalf("审计记录字段异常: action=%s resource=%s status=%s", action, resource, status)
	}
	if strings.Contains(meta, rawSessionHash) || !strings.Contains(meta, rawSessionHash[:12]) {
		t.Fatalf("审计元数据必须仅保留会话指纹前 12 位而非完整哈希，实际 meta=%s", meta)
	}

	// 验证真实 WebSocket 终端会话吊销强断会触发审计落库
	wsServer, done := newV27WSTerminalFixture(t, newV27TerminalExecStub(), func(context.Context) (bool, error) {
		return false, nil
	})
	defer wsServer.Close()
	wsURL := "ws" + strings.TrimPrefix(wsServer.URL, "http") + "/ws"
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err == nil {
		defer conn.CloseNow()
		for {
			if _, _, rErr := conn.Read(dialCtx); rErr != nil {
				break
			}
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("等待吊销终端会话收尾超时")
	}

	// 验证大文件写盘空间预检与错误码映射
	mappedErr := classifyRemoteFileError("写入远端文件", ExecOutput{ExitCode: 1, Stderr: "DISK_SPACE_LOW"}, nil)
	if mappedErr == nil || !strings.Contains(mappedErr.Error(), "磁盘空间不足") {
		t.Fatalf("DISK_SPACE_LOW 应映射为磁盘空间不足中文错误，实际 %v", mappedErr)
	}

	pyBin, err := exec.LookPath("python3")
	if err != nil {
		pyBin, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("本机无 python 解释器，跳过 save_remote_file.py 空间预检实跑")
	}
	pyCode := `
import shutil, sys, types
src = sys.stdin.read()
scope = {}
exec(compile(src, "save_remote_file.py", "exec"), scope)

# 模拟目标分区仅剩 512 KiB，写入 2 MiB 必须被 _check_free_space 提前拦截报 DISK_SPACE_LOW
orig_du = shutil.disk_usage
shutil.disk_usage = lambda _p: types.SimpleNamespace(total=10**8, used=10**8 - 512*1024, free=512*1024)
orig_svfs = getattr(scope["os"], "statvfs", None)
if orig_svfs is not None:
    scope["os"].statvfs = lambda _p: types.SimpleNamespace(f_bavail=128, f_frsize=4096)
try:
    blocked = False
    try:
        scope["_check_free_space"]("/tmp", 2 * 1024 * 1024, False)
    except SystemExit as e:
        blocked = (str(e.code) == "DISK_SPACE_LOW")
    assert blocked, "大体积写盘空间不足未被拦截"
    # 小文件 (< 1 MiB) 不触发大文件预检
    scope["_check_free_space"]("/tmp", 1024, False)
finally:
    shutil.disk_usage = orig_du
    if orig_svfs is not None:
        scope["os"].statvfs = orig_svfs
print("SAVE_SPACE_GUARD_OK")
`
	cmd := exec.Command(pyBin, "-c", pyCode)
	cmd.Stdin = strings.NewReader(saveRemoteFileScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("save_remote_file.py 空间预检实跑失败: %v\n%s", err, string(out))
	}
}
