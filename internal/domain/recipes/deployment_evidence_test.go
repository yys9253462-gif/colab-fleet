package recipes

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestLiveDeploymentProbeEvidence(t *testing.T) {
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()
	insertTestNode(t, store, "probe-node", "probe-node", "G4", 96, 236, "live", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	one := 1
	if _, err := svc.UpdateDeploymentTuning(ctx, dep.ID, RuntimeTuningConfig{Steps: &one}, "", "test"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("H3 one-step tuning accepted: %v", err)
	}
	if _, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{RuntimeTuning: &RuntimeTuningConfig{Steps: &one}}, "", "test"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("H3 one-step reconfiguration accepted: %v", err)
	}
	if _, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 1}}, "", "test"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("H3 one-step launch accepted: %v", err)
	}
	for _, tc := range []struct{ name, dbBefore, probe, stage, dbAfter string }{
		{"partial probe", "starting", "__NEXUS_HTTP__:200", "unknown", "starting"},
		{"unrelated log markers", "starting", "__NEXUS_LOG_START__\n__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_END__", "unknown", "starting"},
		{"unidentified service", "running", "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1", "starting", "starting"},
		{"different model", "running", "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:another/model", "failed", "failed"},
		{"confirmed identity", "starting", "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName, "ready", "running"},
		{"failed history cannot rejoin routing", "failed", "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName, "failed", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status=? WHERE id=?", tc.dbBefore, dep.ID); err != nil {
				t.Fatal(err)
			}
			executor.probeStdout = tc.probe
			probe, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
			if err != nil || probe.Stage != tc.stage || probe.Ready != (tc.stage == "ready") {
				t.Fatalf("stage=%s ready=%v err=%v", probe.Stage, probe.Ready, err)
			}
			var status string
			if err := store.SQL.QueryRow("SELECT status FROM recipe_deployments WHERE id=?", dep.ID).Scan(&status); err != nil || status != tc.dbAfter {
				t.Fatalf("persisted status=%s err=%v", status, err)
			}
		})
	}
}

func TestDeploymentPortOwnershipAndFailedStop(t *testing.T) {
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()
	node := "shared-node"
	insertTestNode(t, store, node, node, "G4", 96, 236, "live", core.UTCNowISO())
	req := RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &node, ForceOverride: true}
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, 2)
	deps := make(chan RecipeDeploymentOut, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			dep, err := svc.DeployRecipe(ctx, req, "", "test")
			results <- err
			if err == nil {
				deps <- dep
			}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(deps)
	conflicts := 0
	for err := range results {
		if errors.Is(err, ErrConflict) {
			conflicts++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if conflicts != 1 || len(deps) != 1 || len(executor.calls) != 1 {
		t.Fatalf("conflicts=%d deployments=%d launches=%d", conflicts, len(deps), len(executor.calls))
	}
	first := <-deps
	req.Params = map[string]any{"port": 8212}
	second, err := svc.DeployRecipe(ctx, req, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReconfigureDeployment(ctx, second.ID, DeploymentReconfigureRequest{Params: map[string]any{"port": 8200}, ForceOverride: true}, "", "test"); !errors.Is(err, ErrConflict) || len(executor.calls) != 2 {
		t.Fatalf("reconfigure conflict=%v remote calls=%d", err, len(executor.calls))
	}
	executor.failNext = true
	if _, err := svc.StopDeployment(ctx, first.ID, "test"); err == nil {
		t.Fatal("cleanup failure was reported as stopped")
	}
	current, err := svc.getDeploymentOut(ctx, first.ID, "", nil)
	if err != nil || current.Status != first.Status {
		t.Fatalf("status=%s err=%v", current.Status, err)
	}
	insertTestNode(t, store, "alternate-node", "alternate-node", "G4", 96, 236, "live", core.UTCNowISO())
	req.NodeID, req.Params = nil, nil
	third, err := svc.DeployRecipe(ctx, req, "", "test")
	if err != nil || third.NodeID != "alternate-node" {
		t.Fatalf("automatic node=%s err=%v", third.NodeID, err)
	}
}
