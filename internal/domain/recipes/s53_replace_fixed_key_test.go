package recipes

import "testing"

// S53 P1-08：替换部署并首次开启固定密钥时，待下线的旧部署不能参与选取固定密钥。
func TestS53ReplaceWithFixedKeyIgnoresReplacedDeployment(t *testing.T) {
	t.Run("单卡替换旧密钥已停用", func(t *testing.T) {
		s, st := modelKeyFixture(t)
		ctx := t.Context()
		node := "a"
		old, err := s.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &node}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.SQL.Exec("UPDATE gateway_keys SET enabled=0 WHERE id=?", *old.GatewayAccess.APIKeyID); err != nil {
			t.Fatal(err)
		}
		req := modelKeyRequest(node)
		req.ReplaceExisting = true
		dep, err := s.DeployRecipe(ctx, req, "", "test")
		if err != nil {
			t.Fatalf("替换唯一旧部署并开启固定密钥应签发新固定密钥，实际报错：%v", err)
		}
		if dep.GatewayAccess.APIKeyID == nil || *dep.GatewayAccess.APIKeyID == *old.GatewayAccess.APIKeyID {
			t.Fatal("不应沿用待下线旧部署的停用密钥")
		}
		var fixed string
		if err := st.Reader().QueryRow("SELECT fixed_model FROM gateway_keys WHERE id=?", *dep.GatewayAccess.APIKeyID).Scan(&fixed); err != nil || fixed == "" {
			t.Fatalf("新密钥应为固定密钥，fixed_model=%q err=%v", fixed, err)
		}
	})
	t.Run("双卡替换较早卡", func(t *testing.T) {
		s, st := modelKeyFixture(t)
		ctx := t.Context()
		a, b := "a", "b"
		depA, err := s.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &a}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		depB, err := s.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &b}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.SQL.Exec("UPDATE recipe_deployments SET created_at='2025-01-01T00:00:00Z' WHERE id=?", depA.ID); err != nil {
			t.Fatal(err)
		}
		req := modelKeyRequest(a)
		req.ReplaceExisting = true
		dep, err := s.DeployRecipe(ctx, req, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		if dep.GatewayAccess.APIKeyID == nil || *dep.GatewayAccess.APIKeyID != *depB.GatewayAccess.APIKeyID {
			t.Errorf("新部署应沿用存活卡 B 的密钥，实际 %v，A=%s B=%s", dep.GatewayAccess.APIKeyID, *depA.GatewayAccess.APIKeyID, *depB.GatewayAccess.APIKeyID)
		}
		var enabledB, enabledA int
		if err := st.Reader().QueryRow("SELECT enabled FROM gateway_keys WHERE id=?", *depB.GatewayAccess.APIKeyID).Scan(&enabledB); err != nil || enabledB != 1 {
			t.Errorf("存活卡 B 的密钥被停用 enabled=%d err=%v", enabledB, err)
		}
		if err := st.Reader().QueryRow("SELECT enabled FROM gateway_keys WHERE id=?", *depA.GatewayAccess.APIKeyID).Scan(&enabledA); err != nil || enabledA != 0 {
			t.Errorf("被替换卡 A 的孤立密钥应停用 enabled=%d err=%v", enabledA, err)
		}
	})
}
