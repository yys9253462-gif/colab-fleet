package recipes

import (
	"encoding/json"
	"testing"
)

// TestS54REV3F05PinModelKeyPreservesMultiModelAndReboundKeys 验证 REV3-F05：
// 在多卡同模型部署上开启固定密钥合并（pinModelKey）时，若其余被合并部署原本绑定的独立密钥
// 已被管理员放宽为多模型白名单或改绑为其他模型，合并切换后不得将其静默停用；
// 而未改造的常规单模型专属密钥仍按原逻辑自动停用。
func TestS54REV3F05PinModelKeyPreservesMultiModelAndReboundKeys(t *testing.T) {
	svc, store := modelKeyFixture(t)
	ctx := t.Context()

	nodeA, nodeB, nodeC, nodeD := "a", "b", "c", "d"
	depA, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeA}, "", "admin")
	if err != nil {
		t.Fatalf("部署节点 a 失败: %v", err)
	}
	depB, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeB}, "", "admin")
	if err != nil {
		t.Fatalf("部署节点 b 失败: %v", err)
	}
	depC, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeC}, "", "admin")
	if err != nil {
		t.Fatalf("部署节点 c 失败: %v", err)
	}
	depD, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeD}, "", "admin")
	if err != nil {
		t.Fatalf("部署节点 d 失败: %v", err)
	}

	multiAllowed, _ := json.Marshal([]string{depA.ModelName, "Other/Extra-Model"})
	reboundAllowed, _ := json.Marshal([]string{"Other/Rebound-Model"})

	// 节点 b 的独立密钥被管理员扩充为多模型白名单
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET allowed_models_json=? WHERE id=?`, string(multiAllowed), *depB.GatewayAccess.APIKeyID); err != nil {
		t.Fatalf("设置多模型白名单失败: %v", err)
	}
	// 节点 c 的独立密钥被管理员改绑为其他模型
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET allowed_models_json=? WHERE id=?`, string(reboundAllowed), *depC.GatewayAccess.APIKeyID); err != nil {
		t.Fatalf("设置改绑他模型白名单失败: %v", err)
	}
	// 节点 d 的独立密钥保持原单模型专属白名单不变

	// 在节点 a 上开启固定密钥，触发 pinModelKey 合并 b/c/d 到 a 的密钥
	if _, err := svc.SetFixedModelKey(ctx, depA.ID, true, "", "admin"); err != nil {
		t.Fatalf("开启固定密钥失败: %v", err)
	}

	checkEnabled := func(label, keyID string, want int) {
		t.Helper()
		var got int
		if err := store.Reader().QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id=?`, keyID).Scan(&got); err != nil {
			t.Fatalf("查询%s(%s)状态失败: %v", label, keyID, err)
		}
		if got != want {
			t.Errorf("%s(%s) 合并后 enabled 期望 %d，实际 %d", label, keyID, want, got)
		}
	}

	checkEnabled("主固定密钥 a", *depA.GatewayAccess.APIKeyID, 1)
	checkEnabled("多模型白名单密钥 b", *depB.GatewayAccess.APIKeyID, 1)
	checkEnabled("改绑他模型密钥 c", *depC.GatewayAccess.APIKeyID, 1)
	checkEnabled("未改造专属密钥 d", *depD.GatewayAccess.APIKeyID, 0)
}
