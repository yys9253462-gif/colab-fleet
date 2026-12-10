// 本文件验证：已停服部署不可重签专属密钥；替换部署下发失败时旧部署回写为停止并停用密钥；升级前已在线的历史部署不显示伪造耗时。
package recipes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

func TestR9RotateKeyRejectedForStoppedDeployment(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()
	insertTestNode(t, store, "node-r9-rot", "G4-R9", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "admin")
	if err != nil {
		t.Fatalf("部署失败: %v", err)
	}
	if _, err := svc.StopDeployment(ctx, dep.ID, "admin"); err != nil {
		t.Fatalf("停服失败: %v", err)
	}
	if _, err := svc.RotateDeploymentKey(ctx, dep.ID, false, "https://colab.test", "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("已停服部署重签应返回 ErrConflict，实际 %v", err)
	}
	var enabled int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM gateway_keys WHERE enabled = 1`).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 {
		t.Fatalf("停服后不应残留启用的专属密钥，实际 %d 把", enabled)
	}
}

func TestR9FailedReplaceDeployStopsCleanedOldDeployment(t *testing.T) {
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()
	insertTestNode(t, store, "node-r9-rep", "G4-R9B", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
	oldDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "admin")
	if err != nil {
		t.Fatalf("首次部署失败: %v", err)
	}
	executor.failIfContains = "RUNNER_SCRIPT"
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", ReplaceExisting: true}, "", "admin"); err == nil {
		t.Fatal("下发失败时替换部署应返回错误")
	}
	var status string
	var keyEnabled int
	if err := store.SQL.QueryRowContext(ctx, `SELECT d.status, COALESCE(k.enabled, 0) FROM recipe_deployments d LEFT JOIN gateway_keys k ON k.id = d.api_key_id WHERE d.id = ?`, oldDep.ID).Scan(&status, &keyEnabled); err != nil {
		t.Fatal(err)
	}
	if status != "stopped" || keyEnabled != 0 {
		t.Fatalf("旧部署进程已被清理，库中应为 stopped 且密钥停用，实际 status=%s key_enabled=%d", status, keyEnabled)
	}
}

func TestR9LegacyOnlineDeploymentWithoutReadyAtHidesElapsed(t *testing.T) {
	created := "2026-12-01T00:00:00Z"
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if got := computeDeploymentElapsedSeconds(created, "", "running", now); got != 0 {
		t.Fatalf("升级前已在线且无 ready_at 的部署耗时应为 0（隐藏），实际 %d", got)
	}
	if got := computeDeploymentElapsedSeconds(created, "", "starting", now); got <= 0 {
		t.Fatalf("启动中部署应实时计时，实际 %d", got)
	}
}

type cleanupExecutorFunc func(string) (string, string, int, error)

func (f cleanupExecutorFunc) ExecNodeCommand(_ context.Context, _ string, command string, _ time.Duration) (string, string, int, error) {
	return f(command)
}

func TestPartialReplaceOnlyStopsConfirmedPorts(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()
	nodeID := "node-partial-replace"
	insertTestNode(t, store, nodeID, "同卡替换测试", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
	ports := make(map[string]int)
	initial := make(map[int]RecipeDeploymentOut)
	for _, port := range []int{9011, 9012, 9013} {
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-voxcpm2", NodeID: &nodeID, Params: map[string]any{"port": port},
		}, "", "admin")
		if err != nil {
			t.Fatal(err)
		}
		command, err := runtimes.RenderPortCleanup(port)
		if err != nil {
			t.Fatal(err)
		}
		initial[port], ports[command] = dep, port
	}

	var attempted []int
	svc.executor = cleanupExecutorFunc(func(command string) (string, string, int, error) {
		port, ok := ports[command]
		if !ok {
			t.Fatal("旧端口尚未清理完毕就开始部署新模型")
		}
		attempted = append(attempted, port)
		if len(attempted) == 2 {
			return "", "旧进程仍在监听", 1, nil
		}
		return "", "", 0, nil
	})
	_, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-voxcpm2", NodeID: &nodeID, ReplaceExisting: true,
	}, "", "admin")
	if err == nil || len(attempted) != 2 {
		t.Fatalf("第二次停服失败时应中止替换，已尝试端口 %v，错误 %v", attempted, err)
	}
	for port, dep := range initial {
		var status string
		var enabled int
		err := store.Reader().QueryRowContext(ctx, `
			SELECT d.status, k.enabled FROM recipe_deployments d
			JOIN gateway_keys k ON d.api_key_id = k.id WHERE d.id = ?`, dep.ID).Scan(&status, &enabled)
		if err != nil {
			t.Fatal(err)
		}
		wantStatus, wantEnabled := dep.Status, 1
		if port == attempted[0] {
			wantStatus, wantEnabled = "stopped", 0
		}
		if status != wantStatus || enabled != wantEnabled {
			t.Errorf("端口 %d（尝试顺序 %v）：期望状态 %s、密钥启用值 %d，实际 %s、%d",
				port, attempted, wantStatus, wantEnabled, status, enabled)
		}
	}
}
