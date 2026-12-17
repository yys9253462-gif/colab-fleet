package recipes

import (
	"context"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M2001AutoSelectTrainingNodeIgnoresTransientTrainingVRAM 验证 M20-01：
// 真机训练期间保活心跳持续将训练进程实测显存写入 pool_nodes.vram_used_gb，
// 自动选卡评估训练中节点兼容性时必须剔除训练进程临时显存占用，防止将 409 训练冲突误判为 400 显存不足。
func TestS55M2001AutoSelectTrainingNodeIgnoresTransientTrainingVRAM(t *testing.T) {
	ctx := t.Context()

	t.Run("空推理训练L4实测显存15GB时自动选卡14GB模型返回409冲突", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-m2001-l4", "训练L4", "L4", 24, 200, "simulation", now)
		insertTestNode(t, store, "node-m2001-t4", "空闲T4", "T4", 16, 200, "simulation", now)
		if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 15.0, vram_used_observed = 1 WHERE id = 'node-m2001-l4'`); err != nil {
			t.Fatalf("写入训练实测显存失败: %v", err)
		}
		svc.SetHasActiveTraining(func(_ context.Context, nodeID string) (bool, error) {
			return nodeID == "node-m2001-l4", nil
		})

		rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "原生FP8模型14G",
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
			t.Fatalf("导入测试配方失败: %v", err)
		}

		for _, replaceExisting := range []bool{false, true} {
			_, err = svc.DeployRecipe(ctx, RecipeDeployRequest{
				RecipeID:        rec.ID,
				ReplaceExisting: replaceExisting,
			}, "https://panel.test", "admin")
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("replace_existing=%v：训练中 L4（实测显存 15GB）应返回 ErrConflict（409），实际: %v", replaceExisting, err)
			}
		}
	})

	t.Run("训练中节点存在共存推理部署时仅保留非训练推理占用", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		nodeID := "node-m2001-coexist"
		insertTestNode(t, store, nodeID, "共存训练L4", "L4", 24, 200, "simulation", now)

		smallRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "轻量推理6G",
			Category:        "audio",
			DefaultGPU:      "T4",
			EstimatedVRAMGB: 6,
			EstimatedDiskGB: 10,
			ModelRepo:       "org/small-tts",
			WorkflowJSON: map[string]any{
				"engine":   "tts-server",
				"model_id": "org/small-tts",
				"port":     8090,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入轻量配方失败: %v", err)
		}
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: smallRec.ID,
			NodeID:   &nodeID,
		}, "https://panel.test", "admin"); err != nil {
			t.Fatalf("部署共存轻量模型失败: %v", err)
		}

		// 模拟该卡上另起训练进程，把实测显存推高到 19 GB（远超 6 GB 推理估算占用）
		if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 19.0, vram_used_observed = 1 WHERE id = ?`, nodeID); err != nil {
			t.Fatalf("更新实测显存失败: %v", err)
		}
		svc.SetHasActiveTraining(func(_ context.Context, id string) (bool, error) {
			return id == nodeID, nil
		})

		target12G, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "目标模型12G",
			Category:        "audio",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 12,
			EstimatedDiskGB: 16,
			ModelRepo:       "org/mid-tts",
			WorkflowJSON: map[string]any{
				"engine":   "tts-server",
				"model_id": "org/mid-tts",
				"port":     8091,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入 12G 配方失败: %v", err)
		}

		// 6 + 12 = 18 <= 24 * 0.92 (22.08)，共存不替换也放得下，应报 409 训练冲突而非 400 显存不足
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: target12G.ID,
		}, "https://panel.test", "admin"); !errors.Is(err, ErrConflict) {
			t.Fatalf("训练结束后共存可容纳 12G 模型，应返回 ErrConflict（409），实际: %v", err)
		}

		// 若目标模型需要 18G：共存时 6 + 18 = 24 > 22.08 放不下（报 400 ErrVRAMBlocked）；但替换模式清掉旧 6G 后 18 <= 22.08 放得下（报 409 ErrConflict）
		target18G, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "目标模型18G",
			Category:        "audio",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 18,
			EstimatedDiskGB: 16,
			ModelRepo:       "org/large-tts",
			WorkflowJSON: map[string]any{
				"engine":   "tts-server",
				"model_id": "org/large-tts",
				"port":     8092,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入 18G 配方失败: %v", err)
		}
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:        target18G.ID,
			ReplaceExisting: false,
		}, "https://panel.test", "admin"); !errors.Is(err, ErrVRAMBlocked) {
			t.Fatalf("不替换模式下共存显存仍不足（6+18>22.08），应返回 ErrVRAMBlocked，实际: %v", err)
		}
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:        target18G.ID,
			ReplaceExisting: true,
		}, "https://panel.test", "admin"); !errors.Is(err, ErrConflict) {
			t.Fatalf("替换模式下可容纳 18G 模型，训练中应返回 ErrConflict（409），实际: %v", err)
		}
	})

	t.Run("训练中T4本身总显存不足以运行20G模型时仍报400显存不足", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-m2001-t4-only", "训练T4", "T4", 16, 200, "simulation", now)
		if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 10.0, vram_used_observed = 1 WHERE id = 'node-m2001-t4-only'`); err != nil {
			t.Fatalf("更新显存失败: %v", err)
		}
		svc.SetHasActiveTraining(func(_ context.Context, nodeID string) (bool, error) {
			return nodeID == "node-m2001-t4-only", nil
		})
		bigRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "大模型20G",
			Category:        "audio",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 20,
			EstimatedDiskGB: 24,
			ModelRepo:       "org/big-tts",
			WorkflowJSON: map[string]any{
				"engine":   "tts-server",
				"model_id": "org/big-tts",
				"port":     8093,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入大模型配方失败: %v", err)
		}
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: bigRec.ID}, "https://panel.test", "admin"); !errors.Is(err, ErrVRAMBlocked) {
			t.Fatalf("空卡也不够跑的训练中 T4 应返回 ErrVRAMBlocked，实际: %v", err)
		}
	})
}
