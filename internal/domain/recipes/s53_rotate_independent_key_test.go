package recipes

import (
	"errors"
	"testing"
)

// S53 P1-28：普通独立部署重签时继承管理员收窄的作用域，旧密钥已过期则拒绝签出出生即失效的新密钥。
func TestS53RotateIndependentKeyInheritsScopesAndRejectsExpired(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	node := "a"
	dep, err := s.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &node}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.Exec(`UPDATE gateway_keys SET scopes_json='["messages"]' WHERE id=?`, *dep.GatewayAccess.APIKeyID); err != nil {
		t.Fatal(err)
	}
	rotated, err := s.RotateDeploymentKey(ctx, dep.ID, true, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	var scopes string
	if err := st.Reader().QueryRow("SELECT scopes_json FROM gateway_keys WHERE id=?", *rotated.GatewayAccess.APIKeyID).Scan(&scopes); err != nil || scopes != `["messages"]` {
		t.Errorf("重签应继承收窄后的作用域，实际 %s err=%v", scopes, err)
	}

	if _, err := st.SQL.Exec(`UPDATE gateway_keys SET expires_at='2001-01-01T00:00:00Z' WHERE id=?`, *rotated.GatewayAccess.APIKeyID); err != nil {
		t.Fatal(err)
	}
	before := *rotated.GatewayAccess.APIKeyID
	if _, err := s.RotateDeploymentKey(ctx, dep.ID, true, "", "test"); !errors.Is(err, ErrConflict) {
		t.Errorf("旧密钥已过期时重签应返回冲突，err=%v", err)
	}
	var keyID string
	if err := st.Reader().QueryRow("SELECT api_key_id FROM recipe_deployments WHERE id=?", dep.ID).Scan(&keyID); err != nil || keyID != before {
		t.Errorf("拒绝重签后部署引用不应改变，实际 %s err=%v", keyID, err)
	}

	// 先停用泄露密钥再重签是常规止损流程，普通独立部署仍应允许。
	if _, err := st.SQL.Exec(`UPDATE gateway_keys SET expires_at=NULL, enabled=0 WHERE id=?`, before); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RotateDeploymentKey(ctx, dep.ID, true, "", "test"); err != nil {
		t.Errorf("停用后的普通密钥应允许重签替换，err=%v", err)
	}
}
