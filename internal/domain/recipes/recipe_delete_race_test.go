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

func recipeDeleteFixture(t *testing.T, mode core.RuntimeMode) (*Service, *Service, RecipeDeployRequest) {
	t.Helper()
	isolateInitialDeployEnvironment(t)
	svc, store, _, _, _, _ := setupTestEnv(t, mode)
	locks := bus.NewMemoryBus()
	svc.nodeLocks = locks
	other := NewService(store, core.Settings{Mode: core.ModeSimulation}, svc.cat, locks, nil)
	node := "recipe-guard"
	insertTestNode(t, store, node, "合成卡", "G4-Blackwell-96GB", 96, 512, string(mode), core.UTCNowISO())
	rec, err := svc.ImportCustomRecipe(t.Context(), RecipeImportRequest{
		Name: "合成配方", Category: "llm", EstimatedVRAMGB: 8, EstimatedDiskGB: 12,
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "fixture/example", "port": 9010},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return svc, other, RecipeDeployRequest{RecipeID: rec.ID, NodeID: &node}
}

// 仅在第一次请求节点锁时插入另一用户的删除，精确复现已选卡、尚未下发的窗口。
type beforeRecipeNodeLock struct {
	bus.DistLock
	before func()
}

func (l *beforeRecipeNodeLock) TryLock(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	if l.before != nil && strings.HasPrefix(key, "recipes:node:") {
		run := l.before
		l.before = nil
		run()
	}
	return l.DistLock.TryLock(ctx, key, ttl)
}

func TestRecipeDeleteWinsBeforeDispatch(t *testing.T) {
	svc, other, req := recipeDeleteFixture(t, core.ModeLive)
	ctx := t.Context()
	old, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-voxcpm2", NodeID: req.NodeID}, "", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	req.ReplaceExisting = true
	simulated := &initialDeployReceiptExecutor{onDispatch: func() (string, string, int, error) { return "", "", 0, nil }}
	svc.executor = simulated
	deleted := false
	svc.nodeLocks = &beforeRecipeNodeLock{DistLock: svc.nodeLocks, before: func() {
		res, err := other.DeleteCustomRecipe(ctx, req.RecipeID, "test")
		if err != nil {
			t.Fatal(err)
		}
		deleted = res.OK
	}}
	_, err = svc.DeployRecipe(ctx, req, "", "test")
	if !deleted || !errors.Is(err, ErrNotFound) || len(simulated.starts) != 0 {
		t.Errorf("配方先删除后应在清理和下发前停止，删除成功=%v，未找到=%v，模拟调用=%d", deleted, errors.Is(err, ErrNotFound), len(simulated.starts))
	}
	var previous string
	var added, routes int
	err = svc.store.Reader().QueryRowContext(ctx, `SELECT status,
        (SELECT count(*) FROM recipe_deployments WHERE recipe_id=?),
        (SELECT count(*) FROM gateway_keys) FROM recipe_deployments WHERE id=?`, req.RecipeID, old.ID).Scan(&previous, &added, &routes)
	if err != nil || !core.IsActiveDeploymentStatus(previous) || added != 0 || routes != 1 {
		t.Errorf("删除先完成时旧部署必须保留，旧状态=%s，新增部署=%d，路由=%d，查询错误=%v", previous, added, routes, err)
	}
}

func TestRecipeDispatchProtectsAcceptedReceipt(t *testing.T) {
	svc, other, req := recipeDeleteFixture(t, core.ModeLive)
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	var deleteErr error
	simulated := &initialDeployReceiptExecutor{onDispatch: func() (string, string, int, error) {
		disconnect()
		// 独立请求仍可使用唯一写连接，跨模式删除应被配方操作锁拒绝。
		separate, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if err := svc.store.SQL.PingContext(separate); err != nil {
			t.Fatal("下发期间占用了写连接")
		}
		_, deleteErr = other.DeleteCustomRecipe(separate, " "+req.RecipeID+" ", "test")
		return "", "", 0, nil
	}}
	svc.executor = simulated
	out, err := svc.DeployRecipe(ctx, req, "", "test")
	if err != nil || out.Status != "starting" || len(simulated.starts) != 1 {
		t.Fatal("受理完成后断开连接仍须登记启动记录", err)
	}
	if !errors.Is(deleteErr, ErrConflict) {
		t.Errorf("下发期间删除应返回冲突，实际删除成功=%v", deleteErr == nil)
	}
	var linked, deleted int
	err = svc.store.Reader().QueryRowContext(t.Context(), `SELECT
        (SELECT COUNT(*) FROM recipe_deployments d JOIN recipes r ON r.id=d.recipe_id WHERE d.id=?),
        (SELECT COUNT(*) FROM audit_logs WHERE action='recipe.delete' AND status='ok')`, out.ID).Scan(&linked, &deleted)
	if err != nil || linked != 1 || deleted != 0 {
		t.Errorf("活跃部署关联配方=%d，成功删除审计=%d，查询错误=%v", linked, deleted, err)
	}
	if _, err := other.DeleteCustomRecipe(t.Context(), req.RecipeID, "test"); !errors.Is(err, ErrConflict) {
		t.Error("另一运行模式仍须保护已受理的部署")
	}
}

func TestRecipeDispatchChecksRowInTransaction(t *testing.T) {
	svc, _, req := recipeDeleteFixture(t, core.ModeSimulation)
	// 独立内存总线模拟无法互见的操作锁，最终事务仍不能写出缺少配方的活跃部署。
	isolated := NewService(svc.store, svc.settings, svc.cat, bus.NewMemoryBus(), nil)
	removed := false
	svc.SetNowFuncForTest(func() time.Time {
		if !removed {
			if _, err := isolated.DeleteCustomRecipe(t.Context(), req.RecipeID, "test"); err != nil {
				t.Fatal(err)
			}
			removed = true
		}
		return time.Now().UTC()
	})
	_, err := svc.DeployRecipe(t.Context(), req, "", "test")
	var deployments, routes int
	queryErr := svc.store.Reader().QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM recipe_deployments),(SELECT COUNT(*) FROM gateway_keys)`).Scan(&deployments, &routes)
	if !removed || !errors.Is(err, ErrNotFound) || queryErr != nil || deployments != 0 || routes != 0 {
		t.Errorf("提交前配方消失，未找到=%v，新增部署=%d，路由=%d，查询错误=%v", errors.Is(err, ErrNotFound), deployments, routes, queryErr)
	}
}

func TestRecipeDispatchLockScope(t *testing.T) {
	for _, tc := range []string{"同一自定义配方", "不同自定义配方", "同一内置配方"} {
		t.Run(tc, func(t *testing.T) {
			svc, other, first := recipeDeleteFixture(t, core.ModeSimulation)
			ctx := t.Context()
			secondNode := "lease-second"
			insertTestNode(t, svc.store, secondNode, "第二张合成卡", "G4-Blackwell-96GB", 96, 512, "simulation", core.UTCNowISO())
			second := RecipeDeployRequest{RecipeID: first.RecipeID, NodeID: &secondNode}
			switch tc {
			case "同一内置配方":
				first.RecipeID, second.RecipeID = "model-voxcpm2", "model-voxcpm2"
			case "不同自定义配方":
				clone, err := other.CloneRecipe(ctx, first.RecipeID, "test")
				if err != nil {
					t.Fatal(err)
				}
				second.RecipeID = clone.Recipe.ID
			}

			// 首次取时发生在锁住第一张卡之后、登记部署之前。
			var tried bool
			var parallelErr error
			svc.SetNowFuncForTest(func() time.Time {
				if !tried {
					tried = true
					_, parallelErr = other.DeployRecipe(ctx, second, "", "test")
				}
				return time.Now().UTC()
			})
			if _, err := svc.DeployRecipe(ctx, first, "", "test"); err != nil || !tried {
				t.Fatal("未进入同时部署窗口", err)
			}
			if tc == "同一自定义配方" {
				if !errors.Is(parallelErr, ErrConflict) || !strings.Contains(parallelErr.Error(), "重试") {
					t.Fatal("操作中的自定义配方应给出可重试的冲突")
				}
				if _, err := other.DeployRecipe(ctx, second, "", "test"); err != nil {
					t.Fatal("首个部署结束后重试失败", err)
				}
			} else if parallelErr != nil {
				t.Fatal("不同配方或内置配方的跨卡部署不应受阻", parallelErr)
			}
			var count int
			if err := svc.store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM recipe_deployments WHERE status='running'").Scan(&count); err != nil || count != 2 {
				t.Fatalf("应有两条运行中的部署，实际 %d，错误 %v", count, err)
			}
		})
	}
}

func TestRecipeDispatchFailureReleasesLock(t *testing.T) {
	svc, other, req := recipeDeleteFixture(t, core.ModeLive)
	svc.executor = &initialDeployReceiptExecutor{onDispatch: func() (string, string, int, error) {
		return "", "", 1, errors.New("模拟拒绝")
	}}
	ctx := t.Context()
	if _, err := svc.DeployRecipe(ctx, req, "", "test"); err == nil {
		t.Fatal("拒绝下发却登记成功")
	}
	if res, err := other.DeleteCustomRecipe(ctx, req.RecipeID, "test"); err != nil || !res.OK {
		t.Fatal("下发失败后应允许删除自定义配方", err)
	}
	if _, err := other.DeleteCustomRecipe(ctx, req.RecipeID, "test"); !errors.Is(err, ErrNotFound) {
		t.Fatal("重复删除不应成功")
	}
	if _, err := other.DeleteCustomRecipe(ctx, "model-voxcpm2", "test"); !errors.Is(err, ErrBuiltinProtected) {
		t.Fatal("内置配方仍须受保护")
	}
}
