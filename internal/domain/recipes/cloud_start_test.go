package recipes

import (
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestDeploymentPublishesOriginalStartButNeverAdoptionTime(t *testing.T) {
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	now := time.Now().UTC().Truncate(time.Second)
	actual, seen := now.Add(-4*time.Hour).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339)
	for _, tc := range []struct{ id, official, want string }{
		{"node-race-own", "", seen},
		{"node-colab-new", actual, actual},
		{"node-colab-unknown", "", ""},
		{"node-colab-invalid", now.Format(time.RFC3339), ""},
	} {
		insertTestNode(t, store, tc.id, tc.id, "G4-Blackwell-96GB", 96, 236, "live", seen)
		_, err := store.SQL.Exec("UPDATE pool_nodes SET source_type='colab',runtime_started_at=NULLIF(?, '') WHERE id=?", tc.official, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &tc.id}, "https://panel.example.com", "test")
		if err != nil {
			t.Fatal(err)
		}
		executor.mu.Lock()
		calls := strings.Join(executor.calls, "\n")
		executor.calls = nil
		executor.mu.Unlock()
		if !strings.Contains(calls, "nexus_model_8200.json") || (tc.want != "" && !strings.Contains(calls, `"runtime_started_at":"`+tc.want+`"`)) || tc.want == "" && strings.Contains(calls, "runtime_started_at") {
			t.Errorf("节点 %s 未严格传递可信开卡时间", tc.id)
		}
	}
}
