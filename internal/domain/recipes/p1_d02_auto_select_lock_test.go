package recipes

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestP1D02AutoSelectSkipsExclusivelyLockedNode 验证自动选卡跳过已被独占认领（lock_holder 非空）的节点，
// 即使它按「最小够用显存」排序本应优先；显式指定该节点的管理员路径不受影响。
func TestP1D02AutoSelectSkipsExclusivelyLockedNode(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()
	insertTestNode(t, store, "p1d02-small-locked", "小卡已认领", "L4", 24, 200, "simulation", now)
	insertTestNode(t, store, "p1d02-big-free", "空闲大卡", "A100-80GB", 80, 200, "simulation", now)
	if _, err := store.SQL.Exec("UPDATE pool_nodes SET lock_holder=?, locked_at=? WHERE id=?", "  other-workload ", now, "p1d02-small-locked"); err != nil {
		t.Fatal(err)
	}
	rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "独占锁选卡测试",
		EstimatedVRAMGB: 8,
		Category:        "audio",
		WorkflowJSON:    map[string]any{"engine": "custom", "model_id": "example/audio", "start_command": "python3 serve.py --port {port}"},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}

	got, err := svc.selectTargetNode(ctx, rec, nil, nil, "simulation", false, false, 0, 8060)
	if err != nil {
		t.Fatalf("自动选卡失败: %v", err)
	}
	if got.ID != "p1d02-big-free" {
		t.Fatalf("自动选卡选中了被独占锁定的节点: %s", got.ID)
	}

	_, release, plan, err := svc.reserveDeploymentNode(ctx, RecipeDeployRequest{}, rec, nil, "simulation", 8061)
	if err != nil {
		t.Fatalf("自动预留节点失败: %v", err)
	}
	release()
	if plan.node.ID != "p1d02-big-free" {
		t.Fatalf("自动预留选中了被独占锁定的节点: %s", plan.node.ID)
	}

	// 只剩被锁定的节点时，自动选卡不能落到它上面。
	if _, err := store.SQL.Exec("UPDATE pool_nodes SET status='offline' WHERE id=?", "p1d02-big-free"); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.selectTargetNode(ctx, rec, nil, nil, "simulation", false, false, 0, 8062); err == nil {
		t.Fatalf("只剩被锁定节点时自动选卡仍选中了 %s", got.ID)
	}
	explicit := "p1d02-small-locked"
	if _, err := svc.selectTargetNode(ctx, rec, nil, &explicit, "simulation", false, false, 0, 8063); err != nil {
		t.Fatalf("显式指定节点的路径不应被本修复改变: %v", err)
	}
}
