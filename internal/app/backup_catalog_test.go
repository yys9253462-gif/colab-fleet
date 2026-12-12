package app

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestCatalogRevisionOnBackupRestore(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "catalog.db")
	shared := bus.NewMemoryBus()
	t.Cleanup(func() { shared.Close() })
	newReplica := func(id string) *Application {
		store, err := db.Open(ctx, path, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		cfg := core.Settings{Mode: core.ModeSimulation}
		a := &Application{Store: store, Bus: shared, instanceID: id,
			Recipes: recipes.NewService(store, cfg, nil, shared, nil), Ledger: ledger.NewService(store, nil, cfg)}
		a.wireClusterControl()
		a.startClusterControlLoop()
		t.Cleanup(func() { a.controlCancel(); <-a.controlDone })
		return a
	}
	a, b := newReplica("a"), newReplica("b")
	firstA, firstB := a.Recipes.CatalogRevision(), b.Recipes.CatalogRevision()
	snap := ledger.RedactedBackupSnapshot{Redacted: true}
	if _, err := a.Ledger.RestoreBackup(ctx, snap, "演练"); err != nil {
		t.Fatal(err)
	}
	snap.CustomRecipes = []ledger.BackupCustomRecipeItem{{ID: "model-invalid", Name: "冲突", EstimatedVRAMGB: 1, EstimatedDiskGB: 2}}
	if _, err := a.Ledger.RestoreBackup(ctx, snap, "演练"); err == nil {
		t.Fatal("不应接受保留编号")
	}
	if a.Recipes.CatalogRevision() != firstA || b.Recipes.CatalogRevision() != firstB {
		t.Fatal("未提交自定义配方时不应改变版本")
	}
	snap.CustomRecipes[0].ID = "restored-model"
	if _, err := a.Ledger.RestoreBackup(ctx, snap, "演练"); err != nil {
		t.Fatal(err)
	}
	if a.Recipes.CatalogRevision() == firstA {
		t.Error("本实例仍使用恢复前的目录版本")
	}
	until := time.Now().Add(time.Second)
	for b.Recipes.CatalogRevision() == firstB && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	if b.Recipes.CatalogRevision() == firstB {
		t.Error("共享总线的另一实例仍使用恢复前的目录版本")
	}
	if _, err := b.Recipes.GetRecipe(ctx, "restored-model"); err != nil {
		t.Fatal(err)
	}
	if c := newReplica("restart"); c.Recipes.CatalogRevision() == firstA {
		t.Error("服务重新创建后沿用恢复前的目录版本")
	}
}
