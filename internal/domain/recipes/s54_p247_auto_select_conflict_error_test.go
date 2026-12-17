package recipes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P247AutoSelectConflictNotOverwrittenByIncompatibleCard 验证自动选卡时，
// 兼容卡因锁忙或训练占用被跳过后，残余架构不兼容卡（如 T4 遇原生 FP8）返回的 ErrBadRequest
// 不得覆盖真实的 ErrConflict（409 冲突）。
func TestS54P247AutoSelectConflictNotOverwrittenByIncompatibleCard(t *testing.T) {
	ctx := t.Context()

	t.Run("兼容卡锁忙后残余T4不兼容错误不覆盖ErrConflict", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-p247-l4", "兼容L4", "L4", 24, 200, "simulation", now)
		insertTestNode(t, store, "node-p247-t4", "不兼容T4", "T4", 16, 200, "simulation", now)

		rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "原生FP8小模型",
			Category:        "llm",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 14,
			EstimatedDiskGB: 24,
			ModelRepo:       "Qwen/Qwen3-8B-FP8",
			ParamsB:         8,
			DefaultQuant:    "fp8",
			WorkflowJSON: map[string]any{
				"engine":       "vllm",
				"model_id":     "Qwen/Qwen3-8B-FP8",
				"quantization": "fp8",
				"port":         8000,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入原生 FP8 配方失败: %v", err)
		}

		// 预先占用 L4 的节点操作锁，模拟并发部署锁忙
		unlock, acquired, err := svc.nodeLocks.TryLock(ctx, "recipes:node:simulation:node-p247-l4", time.Minute)
		if err != nil || !acquired {
			t.Fatalf("预占 L4 节点锁失败: acquired=%v err=%v", acquired, err)
		}
		defer unlock()

		_, err = svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: rec.ID,
		}, "https://panel.test", "admin")
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("兼容卡 L4 锁忙时自动选卡应返回 ErrConflict（409），不应被 T4 架构错误覆盖，实际: %v", err)
		}
	})

	t.Run("兼容卡正在训练时残余T4不兼容错误不覆盖ErrConflict", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-p247-train-l4", "训练中L4", "L4", 24, 200, "simulation", now)
		insertTestNode(t, store, "node-p247-idle-t4", "空闲T4", "T4", 16, 200, "simulation", now)
		svc.SetHasActiveTraining(func(_ context.Context, nodeID string) (bool, error) {
			return nodeID == "node-p247-train-l4", nil
		})

		rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "原生FP8小模型2",
			Category:        "llm",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 14,
			EstimatedDiskGB: 24,
			ModelRepo:       "Qwen/Qwen3-8B-FP8",
			ParamsB:         8,
			DefaultQuant:    "fp8",
			WorkflowJSON: map[string]any{
				"engine":       "vllm",
				"model_id":     "Qwen/Qwen3-8B-FP8",
				"quantization": "fp8",
				"port":         8000,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入原生 FP8 配方失败: %v", err)
		}

		_, err = svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: rec.ID,
		}, "https://panel.test", "admin")
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("兼容卡 L4 正在训练时自动选卡应返回 ErrConflict（409），不应被 T4 架构错误覆盖，实际: %v", err)
		}
	})
}
