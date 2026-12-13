package recipes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

func TestAuditLifecycleResetWriteErrors(t *testing.T) {
	for _, target := range []string{"status ON recipe_deployments", "vram_used_gb ON pool_nodes"} {
		t.Run(target, func(t *testing.T) {
			svc, store, _, _, _, dep := tuningFixture(t)
			if _, err := store.SQL.Exec("CREATE TRIGGER reject_write BEFORE UPDATE OF " + target + " BEGIN SELECT RAISE(ABORT,'fixture db error'); END"); err != nil {
				t.Fatal(err)
			}
			got, err := svc.ResetNode(t.Context(), dep.NodeID, NodeResetRequest{}, "test")
			if err == nil || got.OK {
				t.Fatal("重置时写库失败不能报告成功")
			}
			if strings.HasPrefix(target, "vram") && readTuningState(t, store, dep.ID).status != "stopped" {
				t.Fatal("显存回写失败不能恢复已停服模型")
			}
		})
	}
}

func TestAuditLifecycleReplaceInsertFailure(t *testing.T) {
	svc, store, _, _, _, dep := tuningFixture(t)
	if _, err := store.SQL.Exec("CREATE TRIGGER reject_dep BEFORE INSERT ON recipe_deployments BEGIN SELECT RAISE(ABORT,'fixture db error'); END"); err != nil {
		t.Fatal(err)
	}
	_, err := svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: dep.RecipeID, NodeID: &dep.NodeID, ReplaceExisting: true}, "", "test")
	if err == nil {
		t.Fatal("插入失败未报错")
	}
	if prev := readTuningState(t, store, dep.ID); prev.status != "stopped" || prev.enabledKeys != 0 {
		t.Errorf("已清理的旧部署应停止，实际 %s，剩余可用密钥 %d", prev.status, prev.enabledKeys)
	}
}

func TestAuditLifecycleReloadAfterDisconnect(t *testing.T) {
	svc, store, _, _, _, dep := tuningFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
		cancel()
		return runtimes.PortGuardDoneMarker, "", 0, nil
	})
	result, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}, ForceOverride: true}, "", "test")
	if err != nil || !result.Restarted || readTuningState(t, store, dep.ID).status != "stopped" {
		t.Fatalf("已受理重载回执未保存：%v", err)
	}
}

func TestAuditLifecycleReloadPortWriteFailure(t *testing.T) {
	svc, store, _, _, _, dep := tuningFixture(t)
	if _, err := store.SQL.Exec("CREATE TRIGGER reject_reload BEFORE INSERT ON recipe_deployments BEGIN SELECT RAISE(ABORT,'fixture db error'); END"); err != nil {
		t.Fatal(err)
	}
	_, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"port": 8725}, ForceOverride: true}, "", "test")
	if err == nil {
		t.Fatal("重载记录插入失败未提示")
	}
	if prev := readTuningState(t, store, dep.ID); prev.status != "failed" || prev.enabledKeys != 0 {
		t.Error("换端口已清理原进程，写回失败却仍保留旧部署及密钥")
	}
}

func TestAuditLifecycleFailedReloadRecordsDiagnosis(t *testing.T) {
	svc, store, _, _, _, dep := tuningFixture(t)
	svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
		return runtimes.PortGuardDoneMarker, "", 11, nil
	})
	_, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}, ForceOverride: true}, "", "test")
	if err == nil {
		t.Fatal("重载应失败")
	}
	var raw string
	if err := store.SQL.QueryRow("SELECT logs_json FROM recipe_deployments WHERE id=?", dep.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "退出码 11") {
		t.Fatal("部署日志缺少重载失败诊断")
	}
}

func TestAuditLifecycleFP8AndPort(t *testing.T) {
	for _, field := range []string{"service_port", "default_port"} {
		t.Run(field, func(t *testing.T) {
			svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
			insertTestNode(t, store, "t4", "测试 T4", "T4", 16, 195, "simulation", core.UTCNowISO())
			ctx := t.Context()
			r, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{Name: "小型模型", Category: "llm", ParamsB: 2, DefaultQuant: "bf16", EstimatedVRAMGB: 4, EstimatedDiskGB: 8, ModelRepo: "example/Model-2B", WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "example/Model-2B", "port": 8001, "quantization": "bf16"}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			port := 8300
			patch := RecipePatchRequest{}
			if field == "service_port" {
				patch.ServicePort = &port
			} else {
				patch.DefaultPort = &port
			}
			if _, err := svc.UpdateCustomRecipe(ctx, r.ID, patch, "test"); err != nil {
				t.Fatal(err)
			}
			dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: r.ID}, "", "test")
			if err != nil {
				t.Fatal(err)
			}
			if toString(dep.Params["port"]) != "8300" {
				t.Error("部署仍使用旧端口")
			}
			next, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"quantization": "fp8"}}, "", "test")
			if err != nil {
				t.Fatal(err)
			}
			if next.Deployment.Params["quantization"] != "bitsandbytes" {
				t.Error("T4 动态 FP8 未降级")
			}
			_, err = svc.ReconfigureDeployment(ctx, next.Deployment.ID, DeploymentReconfigureRequest{Params: map[string]any{"model_id": "example/Model-2B-FP8"}}, "", "test")
			if !errors.Is(err, ErrBadRequest) {
				t.Errorf("T4 未拦截原生 FP8：%v", err)
			}
		})
	}
}

func TestAuditLifecycleRotatePreservesSharedPolicy(t *testing.T) {
	svc, store, _, _, _, dep := tuningFixture(t)
	if _, err := store.SQL.Exec("UPDATE gateway_keys SET rate_limit_rpm=7"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,status,api_key_id,model_name,mode,created_at)
 SELECT 'another',recipe_id,recipe_name,node_id,'running',api_key_id,model_name,mode,created_at FROM recipe_deployments WHERE id=?`, dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RotateDeploymentKey(t.Context(), dep.ID, true, "", "test"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{dep.ID, "another"} {
		var rpm, enabled int
		if err := store.SQL.QueryRow("SELECT g.rate_limit_rpm,g.enabled FROM gateway_keys g JOIN recipe_deployments d ON d.api_key_id=g.id WHERE d.id=?", id).Scan(&rpm, &enabled); err != nil {
			t.Fatal(err)
		}
		if rpm != 7 || enabled != 1 {
			t.Errorf("轮换后应继承速率且不影响共享者，实际速率 %d 启用 %d", rpm, enabled)
		}
	}
}
