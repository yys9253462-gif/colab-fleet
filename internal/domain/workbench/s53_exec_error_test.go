package workbench_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
)

// P1-35：执行器超时或隧道断连（外层请求未取消）时不能按成功返回，也不能把未确认结果写入执行历史。
func TestS53ExecTransportErrorReturns503WithoutHistory(t *testing.T) {
	for name, execErr := range map[string]error{
		"内部超时": context.DeadlineExceeded,
		"隧道断连": errors.New("tunnel closed: broken pipe"),
	} {
		t.Run(name, func(t *testing.T) {
			exec := workbench.NodeExecutorFunc(func(context.Context, workbench.NodeTarget, string, string, time.Duration) (workbench.ExecOutput, error) {
				return workbench.ExecOutput{}, execErr
			})
			store, _, svc, router, token := setupWorkbenchTest(t, core.ModeLive, exec)
			req := httptest.NewRequest(http.MethodPost, "/api/workbench/node-wb-run/exec", bytes.NewBufferString(`{"language":"bash","code":"sleep 60","timeout_seconds":1}`))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			var n int
			if err := store.SQL.QueryRow(`SELECT COUNT(*) FROM workbench_executions`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusServiceUnavailable || n != 0 {
				t.Fatalf("执行器报错但外层未取消：HTTP=%d 写入历史=%d", rec.Code, n)
			}
			if _, err := svc.ExecCode(t.Context(), "node-wb-run", workbench.ExecRequest{Language: "bash", Code: "ls"}); !errors.Is(err, workbench.ErrRemoteUnavailable) {
				t.Fatalf("服务层应返回 ErrRemoteUnavailable，实际 %v", err)
			}
		})
	}
}

// P1-35：远端正常非零退出（执行器无错误）仍按结果返回并写入历史。
func TestS53ExecNonZeroExitStillRecorded(t *testing.T) {
	exec := workbench.NodeExecutorFunc(func(context.Context, workbench.NodeTarget, string, string, time.Duration) (workbench.ExecOutput, error) {
		return workbench.ExecOutput{ExitCode: 2, Stderr: "no such file"}, nil
	})
	store, _, svc, _, _ := setupWorkbenchTest(t, core.ModeLive, exec)
	rec, err := svc.ExecCode(t.Context(), "node-wb-run", workbench.ExecRequest{Language: "bash", Code: "ls /x"})
	var n int
	_ = store.SQL.QueryRow(`SELECT COUNT(*) FROM workbench_executions`).Scan(&n)
	if err != nil || rec.ExitCode != 2 || n != 1 {
		t.Fatalf("非零退出应正常返回并记录：err=%v exit=%d 历史=%d", err, rec.ExitCode, n)
	}
}
