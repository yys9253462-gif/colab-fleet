package recipes

import (
	"context"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestResourceOverrideNeverOverridesTraining(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		name := "自动选卡"
		if explicit {
			name = "指定卡"
		}
		t.Run(name, func(t *testing.T) {
			svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
			id := "training-node"
			insertTestNode(t, store, id, "训练中", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
			svc.SetHasActiveTraining(func(context.Context, string) (bool, error) { return true, nil })
			req := RecipeDeployRequest{RecipeID: "model-kokoro-82m", ForceOverride: true, ReplaceExisting: true}
			if explicit {
				req.NodeID = &id
			}
			if _, err := svc.DeployRecipe(t.Context(), req, "", "test"); !errors.Is(err, ErrConflict) || len(executor.calls) != 0 {
				t.Fatalf("显存覆盖绕过训练保护，err=%v 调用次数=%d", err, len(executor.calls))
			}
		})
	}
}

func TestTrainingBlocksEngineReloadButAllowsHotTuning(t *testing.T) {
	svc, _, executor, _, _, dep := tuningFixture(t)
	svc.SetHasActiveTraining(func(context.Context, string) (bool, error) { return true, nil })
	before := len(executor.calls)
	if res, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{}, "", "test"); err != nil || res.Restarted {
		t.Fatalf("无重载操作应允许，err=%v", err)
	}
	for _, force := range []bool{false, true} {
		_, err := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"port": 9876}, ForceOverride: force}, "", "test")
		if !errors.Is(err, ErrConflict) || len(executor.calls) != before {
			t.Fatalf("训练期间向节点下发了引擎重载，force_override=%t err=%v", force, err)
		}
	}
}
