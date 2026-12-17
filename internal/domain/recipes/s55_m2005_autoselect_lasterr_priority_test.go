package recipes

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

type lockHookDistLock struct {
	base   bus.DistLock
	onLock func(key string)
}

func (l *lockHookDistLock) TryLock(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	rel, ok, err := l.base.TryLock(ctx, key, ttl)
	if err == nil && ok && l.onLock != nil {
		l.onLock(key)
	}
	return rel, ok, err
}

// TestS55M2005AutoSelectLastErrPriority 验证 M20-05：
// 自动选卡循环按错误优先级收敛 lastErr 覆盖规则：
// 1) 首张兼容卡锁内复核前被并发删除（ErrNotFound）时，不得覆盖残余不兼容 T4 的 ErrBadRequest（400）；
// 2) 首张兼容卡锁内转为显存不足（ErrVRAMBlocked）后，次轮残余训练卡报 ErrConflict（409）时，旧显存错不得反向覆盖 409；
// 3) 唯一兼容卡锁内被并发删除后池中无卡，应报 ErrNoAvailableNode 而非 ErrNotFound（404）；
// 4) 首卡锁忙报 ErrConflict 后，次卡被并发删除报 ErrNotFound、残余 T4 报 ErrBadRequest 时，仍保留首卡的 ErrConflict。
func TestS55M2005AutoSelectLastErrPriority(t *testing.T) {
	ctx := t.Context()

	importNativeFP8 := func(t *testing.T, svc *Service, name string) RecipeOut {
		t.Helper()
		rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            name,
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
		return rec
	}

	t.Run("首卡并发删除ErrNotFound不覆盖残余不兼容T4的400错误", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-m2005-l4", "兼容L4", "L4", 24, 200, "simulation", now)
		insertTestNode(t, store, "node-m2005-t4", "不兼容T4", "T4", 16, 200, "simulation", now)
		rec := importNativeFP8(t, svc, "原生FP8-1")

		svc.nodeLocks = &lockHookDistLock{
			base: svc.nodeLocks,
			onLock: func(key string) {
				if strings.HasSuffix(key, ":node-m2005-l4") {
					_, _ = store.SQL.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id='node-m2005-l4'`)
				}
			},
		}

		_, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec.ID}, "https://panel.test", "admin")
		if !errors.Is(err, ErrBadRequest) {
			t.Fatalf("首卡并发删除后残余不兼容 T4 应返回 ErrBadRequest（400），不应被 404 覆盖，实际: %v", err)
		}
		if errors.Is(err, ErrNotFound) {
			t.Fatalf("绝不能将 400 架构不兼容覆盖为 404 ErrNotFound，实际: %v", err)
		}
	})

	t.Run("首卡锁内转显存不足不反向覆盖次轮训练卡的409冲突", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-m2005-l4-train", "训练中L4", "L4", 24, 200, "simulation", "2026-12-17T00:00:01Z")
		insertTestNode(t, store, "node-m2005-l4-busy", "最新L4", "L4", 24, 200, "simulation", "2026-12-17T00:00:02Z")
		svc.SetHasActiveTraining(func(_ context.Context, nodeID string) (bool, error) {
			return nodeID == "node-m2005-l4-train", nil
		})
		rec := importNativeFP8(t, svc, "原生FP8-2")

		svc.nodeLocks = &lockHookDistLock{
			base: svc.nodeLocks,
			onLock: func(key string) {
				if strings.HasSuffix(key, ":node-m2005-l4-busy") {
					// 模拟加锁瞬间被外部显存占满，使锁内复核报 ErrVRAMBlocked
					_, _ = store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 22.0, vram_used_observed = 1 WHERE id='node-m2005-l4-busy'`)
				}
			},
		}

		_, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec.ID}, "https://panel.test", "admin")
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("次轮存在兼容训练卡应返回 ErrConflict（409），不应被首卡旧 ErrVRAMBlocked 覆盖，实际: %v", err)
		}
	})

	t.Run("唯一兼容卡锁内被并发删除后返回ErrNoAvailableNode而非404", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-m2005-only", "唯一L4", "L4", 24, 200, "simulation", core.UTCNowISO())
		rec := importNativeFP8(t, svc, "原生FP8-3")

		svc.nodeLocks = &lockHookDistLock{
			base: svc.nodeLocks,
			onLock: func(key string) {
				if strings.HasSuffix(key, ":node-m2005-only") {
					_, _ = store.SQL.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id='node-m2005-only'`)
				}
			},
		}

		_, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec.ID}, "https://panel.test", "admin")
		if !errors.Is(err, ErrNoAvailableNode) {
			t.Fatalf("唯一兼容卡并发删除后应返回 ErrNoAvailableNode，不应覆盖为 404，实际: %v", err)
		}
	})

	t.Run("首卡锁忙ErrConflict后次卡并发删除不冲掉首卡409冲突", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-m2005-t4-tail", "不兼容T4", "T4", 16, 200, "simulation", "2026-12-17T00:00:01Z")
		insertTestNode(t, store, "node-m2005-l4-del", "待删L4", "L4", 24, 200, "simulation", "2026-12-17T00:00:02Z")
		insertTestNode(t, store, "node-m2005-l4-lock", "锁忙L4", "L4", 24, 200, "simulation", "2026-12-17T00:00:03Z")
		rec := importNativeFP8(t, svc, "原生FP8-4")

		unlock, acquired, err := svc.nodeLocks.TryLock(ctx, "recipes:node:simulation:node-m2005-l4-lock", time.Minute)
		if err != nil || !acquired {
			t.Fatalf("预占锁失败: acquired=%v err=%v", acquired, err)
		}
		defer unlock()

		svc.nodeLocks = &lockHookDistLock{
			base: svc.nodeLocks,
			onLock: func(key string) {
				if strings.HasSuffix(key, ":node-m2005-l4-del") {
					_, _ = store.SQL.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id='node-m2005-l4-del'`)
				}
			},
		}

		_, err = svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec.ID}, "https://panel.test", "admin")
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("首卡锁忙 ErrConflict 不应被次卡 ErrNotFound 或残余 T4 的 ErrBadRequest 冲掉，实际: %v", err)
		}
	})
}
