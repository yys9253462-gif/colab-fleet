package recipes

import (
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func TestDeploymentRotatePreservesUnpinnedMode(t *testing.T) {
	ctx := t.Context()
	s, st := modelKeyFixture(t)
	a, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.DeployRecipe(ctx, modelKeyRequest("b"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetFixedModelKey(ctx, a.ID, false, "", "test"); err != nil {
		t.Fatal(err)
	}
	simulated := gateway.NewService(st, gateway.WithDefaultMode(core.ModeSimulation))
	live := gateway.NewService(st, gateway.WithDefaultMode(core.ModeLive))
	for _, dep := range []RecipeDeploymentOut{a, b} {
		next, err := s.RotateDeploymentKey(ctx, dep.ID, true, "", "test")
		if err != nil || next.FixedModelKey || next.GatewayAccess == nil || next.GatewayAccess.APIKey == nil {
			t.Fatal("独立密钥重签失败", err)
		}
		raw := *next.GatewayAccess.APIKey
		k, err := simulated.VerifyGatewayKey(ctx, raw, "videos")
		if err != nil || k.FixedMode != "simulation" || k.FixedModel != "" || len(k.AllowedModels) != 1 || k.AllowedModels[0] != a.ModelName {
			t.Error("重签应保留原模式与完整模型限制", err)
		}
		if _, e := live.VerifyGatewayKey(ctx, raw, "videos"); !errors.Is(e, gateway.ErrKeyUnauthorized) {
			t.Error("重签后不应允许跨模式鉴权")
		}
	}
}

func TestFallbackModeRotatesOnlyOneCard(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	d, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("UPDATE gateway_keys SET enabled=0 WHERE id=?", *d.GatewayAccess.APIKeyID); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec(`INSERT INTO gateway_keys(id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,fixed_mode,created_at) SELECT 'fallback','temporary','fixture-hash','sample',scopes_json,allowed_models_json,1,fixed_mode,created_at FROM gateway_keys WHERE id=?`, *d.GatewayAccess.APIKeyID); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("UPDATE recipe_deployments SET api_key_id='fallback' WHERE id=?", d.ID); err != nil {
		t.Fatal(err)
	}
	next, err := s.rotateDeploymentKey(ctx, d.ID, true, "", "test", "independent", "")
	if err != nil || next.FixedModelKey || next.GatewayAccess.APIKey == nil {
		t.Fatal("回退卡单独重签失败", err)
	}
	var n int
	if err = st.Reader().QueryRow("SELECT count(*) FROM gateway_keys WHERE id=? AND enabled=0 AND fixed_model=?", *d.GatewayAccess.APIKeyID, d.ModelName).Scan(&n); err != nil || n != 1 {
		t.Fatal("回退卡重签不能影响停用的固定密钥", err)
	}
	if _, err = gateway.NewService(st, gateway.WithDefaultMode(core.ModeLive)).VerifyGatewayKey(ctx, *next.GatewayAccess.APIKey, "videos"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Fatal("回退卡重签后模式失效")
	}
}
