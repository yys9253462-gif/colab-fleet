package workbench_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
)

func TestWorkbenchConfirmedResultSurvivesDisconnect(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run("退出码"+strconv.Itoa(code), func(t *testing.T) {
			var ctx context.Context
			var disconnect context.CancelFunc
			want := workbench.ExecOutput{ExitCode: code, Stdout: "本地合成结果\n", Stderr: "本地诊断\n"}
			calls := 0
			exec := workbench.NodeExecutorFunc(func(callCtx context.Context, _ workbench.NodeTarget, _, _ string, timeout time.Duration) (workbench.ExecOutput, error) {
				calls++
				end, ok := callCtx.Deadline()
				wantEnd, _ := ctx.Deadline()
				if !ok || end.After(wantEnd) || timeout != 2*time.Second {
					t.Error("执行器未沿用调用方期限或所选任务时限")
				}
				disconnect()
				return want, nil
			})
			_, _, svc, _, _ := setupWorkbenchTest(t, core.ModeLive, exec)
			// 调用方时限只覆盖远端执行及回执，不能在测试迁移数据库时提前失效。
			ctx, disconnect = context.WithTimeout(t.Context(), 5*time.Second)
			defer disconnect()
			rec, err := svc.ExecCode(ctx, "node-wb-run", workbench.ExecRequest{Code: "printf fixture", TimeoutSeconds: 2})
			if err != nil || calls != 1 {
				t.Errorf("执行器已返回退出码 %d，调用 %d 次，保存错误 %v", code, calls, err)
			}
			rows, err := svc.ListExecHistory(t.Context(), "node-wb-run", 10)
			if err != nil || len(rows) != 1 {
				t.Fatalf("应有一条确认的历史，实际 %d 条，错误 %v", len(rows), err)
			}
			row := rows[0]
			if row != rec || row.NodeID != "node-wb-run" || row.ExitCode != code || row.Stdout != want.Stdout || row.Stderr != want.Stderr || row.Mode != "live" || row.DurationMS <= 0 {
				t.Error("历史未保留执行器确认的结果与节点信息")
			}
		})
	}
}

func TestWorkbenchUnconfirmedOrUnsavedResultIsNotSuccessful(t *testing.T) {
	for _, kind := range []string{"开始前取消", "找不到节点", "执行期间取消", "历史写入失败"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			exec := workbench.NodeExecutorFunc(func(callCtx context.Context, _ workbench.NodeTarget, _, _ string, _ time.Duration) (workbench.ExecOutput, error) {
				calls++
				if kind == "执行期间取消" {
					cancel()
					return workbench.ExecOutput{}, callCtx.Err()
				}
				return workbench.ExecOutput{Stdout: "本地合成结果"}, nil
			})
			store, _, svc, _, _ := setupWorkbenchTest(t, core.ModeLive, exec)
			node := "node-wb-run"
			wantCalls := 1
			switch kind {
			case "开始前取消":
				cancel()
				wantCalls = 0
			case "找不到节点":
				node = "absent-fixture"
				wantCalls = 0
			case "历史写入失败":
				if _, err := store.SQL.Exec(`CREATE TRIGGER reject_workbench_history BEFORE INSERT ON workbench_executions
					BEGIN SELECT RAISE(FAIL,'测试历史存储不可用'); END`); err != nil {
					t.Fatal(err)
				}
			}
			_, err := svc.ExecCode(ctx, node, workbench.ExecRequest{Code: "printf fixture"})
			if err == nil || calls != wantCalls {
				t.Fatalf("应报告错误，执行器调用 %d 次（期望 %d）：%v", calls, wantCalls, err)
			}
			if kind == "找不到节点" && !errors.Is(err, workbench.ErrNodeNotFound) {
				t.Errorf("未报告节点不存在：%v", err)
			}
			if strings.Contains(kind, "取消") && !errors.Is(err, context.Canceled) {
				t.Errorf("未保留取消原因：%v", err)
			}
			if kind == "历史写入失败" && !strings.Contains(err.Error(), "测试历史存储不可用") {
				t.Errorf("缺少保存失败的原因：%v", err)
			}
			rows, err := svc.ListExecHistory(t.Context(), "node-wb-run", 10)
			if err != nil || len(rows) != 0 {
				t.Errorf("未确认或存储失败的操作不应留下成功历史，得到 %d 条，错误 %v", len(rows), err)
			}
		})
	}
}
