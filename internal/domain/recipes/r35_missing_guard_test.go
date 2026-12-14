package recipes

import (
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"testing"
)

func TestR35MissingNodeDuringGuard(t *testing.T) {
	for _, op := range []string{"deploy", "reset", "reload"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			s, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
			node := "fixture"
			insertTestNode(t, store, node, "本地测试", "G4", 96, 236, "live", core.UTCNowISO())
			req := RecipeDeployRequest{RecipeID: "model-voxcpm2", NodeID: &node, Params: map[string]any{"port": 9111}}
			var err error
			var dep RecipeDeploymentOut
			if op == "reload" {
				dep, err = s.DeployRecipe(ctx, req, "", "test")
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.SQL.Exec(`INSERT INTO training_node_guards(token,node_id,expires_at) VALUES('old','fixture',0);
 CREATE TRIGGER disappear AFTER DELETE ON training_node_guards WHEN OLD.token='old' BEGIN DELETE FROM pool_nodes WHERE id='fixture'; END;`); err != nil {
				t.Fatal(err)
			}
			switch op {
			case "deploy":
				_, err = s.DeployRecipe(ctx, req, "", "test")
			case "reset":
				_, err = s.ResetNode(ctx, node, NodeResetRequest{}, "test")
			case "reload":
				_, err = s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"port": 9112}}, "", "test")
			}
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("并发删卡未映射为业务未找到 %v", err)
			}
			var n int
			if err := store.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE id='fixture'").Scan(&n); err != nil || n != 1 {
				t.Errorf("缺卡时保护事务未回滚 %d %v", n, err)
			}
		})
	}
}
