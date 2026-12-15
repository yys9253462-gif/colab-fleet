package recipes

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// 仅区分清理回执与首次下发回执并记录其节点；不执行、不保存、不打印收到的脚本。
type initialDeployReceiptExecutor struct {
	expectedCleanup  string
	onDispatch       func() (string, string, int, error)
	starts, cleanups []string
}

func (e *initialDeployReceiptExecutor) ExecNodeCommand(_ context.Context, nodeID, command string, _ time.Duration) (string, string, int, error) {
	if e.expectedCleanup != "" && command == e.expectedCleanup {
		e.cleanups = append(e.cleanups, nodeID)
		return "", "", 0, nil
	}
	e.starts = append(e.starts, nodeID)
	return e.onDispatch()
}

func isolateInitialDeployEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HF_TOKEN", "HUGGING_FACE_HUB_TOKEN", "HF_ENDPOINT", "COLAB_NEXUS_HF_ENDPOINT"} {
		t.Setenv(name, "")
	}
}

func TestInitialDeployPersistsAcceptedReceiptAfterDisconnect(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "首次下发"
		if replace {
			name = "替换旧部署"
		}
		t.Run(name, func(t *testing.T) {
			isolateInitialDeployEnvironment(t)
			svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
			selected := "receipt-node"
			const other = "unused-node"
			const recipe = "model-gpt-oss-120b-gguf"
			const port = 9021
			const ctxSize = 16384
			insertTestNode(t, store, selected, "合成选择卡", "G4-Blackwell-96GB", 96, 512, "live", core.UTCNowISO())
			insertTestNode(t, store, other, "另一张合成卡", "G4-Blackwell-96GB", 96, 512, "live", core.UTCNowISO())
			var oldID, cleanup string
			if replace {
				// 旧任务同样由 setupTestEnv 的内存执行器建立，没有实际模型进程。
				old, err := svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-voxcpm2", NodeID: &selected, Params: map[string]any{"port": 9010}}, "", "旧演练任务")
				if err != nil {
					t.Fatal("准备旧部署失败", err)
				}
				oldID = old.ID
				if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='running' WHERE id=?", oldID); err != nil {
					t.Fatal(err)
				}
				cleanup, err = runtimes.RenderPortCleanup(9010)
				if err != nil {
					t.Fatal(err)
				}
			}
			request, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			exec := &initialDeployReceiptExecutor{expectedCleanup: cleanup, onDispatch: func() (string, string, int, error) {
				disconnect()
				return "", "", 0, nil // 节点已明确接收新任务。
			}}
			svc.executor = exec
			out, deployErr := svc.DeployRecipe(request, RecipeDeployRequest{
				RecipeID: recipe, NodeID: &selected, ReplaceExisting: replace,
				Params: map[string]any{"ctx_size": ctxSize, "quant_tag": "Q4_K_M", "port": port},
			}, "", "演练发起人")
			if len(exec.starts) != 1 || exec.starts[0] != selected || (replace && (len(exec.cleanups) != 1 || exec.cleanups[0] != selected)) || (!replace && len(exec.cleanups) != 0) {
				t.Fatalf("执行器的合成下发/清理次数或节点错误：%d/%d", len(exec.starts), len(exec.cleanups))
			}
			if deployErr != nil {
				t.Errorf("已收到成功回执后本地登记失败：%v", deployErr)
			}
			// 独立请求模拟重新打开在线模型页面，不复用已经断开的 context。
			current := t.Context()
			page, err := svc.ListDeploymentsPage(current, DeploymentListQuery{Status: "starting", Limit: 10}, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Items) != 1 || page.FilteredTotal != 1 {
				t.Errorf("成功受理后应恰有一条启动中任务，列表条数 %d，总数 %d", len(page.Items), page.FilteredTotal)
			} else {
				saved := page.Items[0]
				if out.ID != saved.ID || saved.NodeID != selected || saved.RecipeID != recipe || saved.Status != "starting" ||
					toInt(saved.Params["ctx_size"]) != ctxSize || toInt(saved.Params["port"]) != port || saved.Params["quant_tag"] != "Q4_K_M" {
					t.Error("返回的任务编号、所选显卡、启动状态或调优参数与已确认提交不一致")
				}
				detail, err := svc.getDeploymentOut(current, saved.ID, "", nil)
				if err != nil || detail.NodeID != selected || toInt(detail.Params["ctx_size"]) != ctxSize || toInt(detail.Params["port"]) != port {
					t.Error("独立读取部署详情未取得原节点和参数")
				}
				var keyRows, audits int
				if err := store.Reader().QueryRowContext(current, `SELECT COUNT(*) FROM gateway_keys k JOIN recipe_deployments d
					ON d.api_key_id=k.id WHERE d.id=? AND k.enabled=1`, saved.ID).Scan(&keyRows); err != nil {
					t.Fatal(err)
				}
				if err := store.Reader().QueryRowContext(current, `SELECT COUNT(*) FROM audit_logs WHERE action='recipe.deploy'
					AND actor='演练发起人' AND resource=? AND status='ok'`, saved.ID).Scan(&audits); err != nil {
					t.Fatal(err)
				}
				if keyRows != 1 || audits != 1 {
					t.Errorf("成功部署应绑定一条启用路由并记录一次成功审计，实际 %d/%d", keyRows, audits)
				}
			}
			matrix, err := svc.EvaluateVRAMMatrixWithRecipe(current, VRAMMatrixRequest{RecipeID: recipe, IncludeNodeCapacity: true})
			if err != nil {
				t.Fatal(err)
			}
			caps := map[string]VRAMNodeCapacity{}
			for _, cap := range matrix.NodeCapacities {
				caps[cap.NodeID] = cap
			}
			if caps[selected].ActiveDeployments != 1 || caps[selected].OccupiedVRAMGB <= 0 || caps[other].ActiveDeployments != 0 || math.Abs(caps[other].OccupiedVRAMGB) > 0.0001 {
				t.Errorf("同一节点的已确认部署应计入容量；所选卡 %d 个（%.2f GB），未选卡 %d 个", caps[selected].ActiveDeployments, caps[selected].OccupiedVRAMGB, caps[other].ActiveDeployments)
			}
			if replace {
				var status string
				var enabled int
				if err := store.Reader().QueryRowContext(current, `SELECT d.status,k.enabled FROM recipe_deployments d JOIN gateway_keys k ON k.id=d.api_key_id WHERE d.id=?`, oldID).Scan(&status, &enabled); err != nil {
					t.Fatal(err)
				}
				if status != "stopped" || enabled != 0 {
					t.Errorf("已确认替换的旧部署仍显示 %s，旧路由启用值 %d", status, enabled)
				}
			}
		})
	}
}

func TestInitialDeployWithoutAcceptanceDoesNotAddDeployment(t *testing.T) {
	for _, kind := range []string{"受理前取消", "执行器明确拒绝", "取消且没有成功回执"} {
		t.Run(kind, func(t *testing.T) {
			isolateInitialDeployEnvironment(t)
			svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
			node := "receipt-node"
			insertTestNode(t, store, node, "合成卡", "G4-Blackwell-96GB", 96, 512, "live", core.UTCNowISO())
			ctx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			cleanup, err := runtimes.RenderPortCleanup(9021)
			if err != nil {
				t.Fatal(err)
			}
			exec := &initialDeployReceiptExecutor{expectedCleanup: cleanup, onDispatch: func() (string, string, int, error) {
				if kind == "取消且没有成功回执" {
					disconnect()
					return "", "", 1, context.Canceled
				}
				return "", "演练执行器未受理", 1, errors.New("演练拒绝")
			}}
			svc.executor = exec
			wantCalls := 1
			if kind == "受理前取消" {
				disconnect()
				wantCalls = 0
			}
			_, err = svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-gpt-oss-120b-gguf", NodeID: &node, Params: map[string]any{"ctx_size": 16384, "port": 9021}}, "", "演练发起人")
			if err == nil || len(exec.starts) != wantCalls {
				t.Fatalf("没有成功回执时应报告错误，收到 %d 次下发", len(exec.starts))
			}
			if len(exec.cleanups) != wantCalls {
				t.Errorf("已下发 %d 次，预期按目标端口回收，实际回收 %d 次", wantCalls, len(exec.cleanups))
			}
			var deployments, keys, audits int
			err = store.Reader().QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM recipe_deployments),
				(SELECT COUNT(*) FROM gateway_keys),(SELECT COUNT(*) FROM audit_logs WHERE action='recipe.deploy' AND status='ok')`).Scan(&deployments, &keys, &audits)
			if err != nil {
				t.Fatal(err)
			}
			if deployments != 0 || keys != 0 || audits != 0 {
				t.Errorf("未确认启动不应新增部署、专属路由或成功审计，实际 %d/%d/%d", deployments, keys, audits)
			}
		})
	}
}

type failedLaunchExecutor func(context.Context, string) (string, string, int, error)

func (f failedLaunchExecutor) ExecNodeCommand(ctx context.Context, _ string, cmd string, _ time.Duration) (string, string, int, error) {
	return f(ctx, cmd)
}

func TestFailedLaunchCleansOnlyUnclaimedPort(t *testing.T) {
	for _, kind := range []string{"非零退出", "请求超时", "端口被接管", "清理也失败"} {
		t.Run(kind, func(t *testing.T) {
			isolateInitialDeployEnvironment(t)
			svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
			node := "failed-launch"
			insertTestNode(t, store, node, "目标卡", "G4-Blackwell-96GB", 96, 512, "live", core.UTCNowISO())
			cleanup, err := runtimes.RenderPortCleanup(9021)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "端口被接管" {
				_, err = svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-voxcpm2", NodeID: &node, Params: map[string]any{"port": 9010}}, "", "测试")
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			starts, cleaned := 0, 0
			svc.executor = failedLaunchExecutor(func(c context.Context, cmd string) (string, string, int, error) {
				if cmd == cleanup {
					cleaned++
					if deadline, ok := c.Deadline(); !ok || time.Until(deadline) > time.Minute || c.Err() != nil {
						t.Error("清理需要独立且有时限的上下文")
					}
					if kind == "清理也失败" {
						return "", "", 9, nil
					}
					return "", "", 0, nil
				}
				starts++
				if kind == "端口被接管" {
					if _, err := store.SQL.Exec(`UPDATE recipe_deployments SET params_json='{"port":9021}', access_url='http://127.0.0.1:9021' WHERE node_id=?`, node); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "请求超时" {
					cancel()
					return "", "", -1, context.DeadlineExceeded
				}
				return "", "", 17, nil
			})
			_, err = svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-voxcpm2", NodeID: &node, Params: map[string]any{"port": 9021}}, "", "测试")
			if err == nil || starts != 1 {
				t.Fatalf("未命中下发失败路径，执行次数 %d，错误 %v", starts, err)
			}
			want := 1
			if kind == "端口被接管" {
				want = 0
			}
			if cleaned != want {
				t.Errorf("目标端口 9021 预期回收 %d 次，实际 %d 次", want, cleaned)
			}
			if kind == "清理也失败" && (!strings.Contains(err.Error(), "退出码 17") || !strings.Contains(err.Error(), "退出码 9")) {
				t.Errorf("应同时报告下发和清理错误，得到 %v", err)
			}
		})
	}
}
