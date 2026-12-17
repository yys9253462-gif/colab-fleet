package recipes

import (
	"encoding/json"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"strings"
	"sync"
	"testing"
)

func modelKeyFixture(t *testing.T) (*Service, *db.Store) {
	t.Helper()
	s, st, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	s.SetVault(core.NewVaultWithSecret(t.TempDir(), "fixture-model-key"))
	for _, id := range []string{"a", "b", "c", "d"} {
		insertTestNode(t, st, id, id, "G4-96GB", 96, 236, "simulation", core.UTCNowISO())
	}
	return s, st
}
func modelKeyRequest(node string) RecipeDeployRequest {
	var req RecipeDeployRequest
	if err := json.Unmarshal([]byte(`{"recipe_id":"model-minimax-h3","fixed_model_key":true}`), &req); err != nil {
		panic(err)
	}
	req.NodeID = &node
	return req
}

func TestFixedModelConcurrentFirstDeployment(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	gate := make(chan struct{})
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b", "c", "d"} {
		wg.Go(func() {
			<-gate
			if _, err := s.DeployRecipe(ctx, modelKeyRequest(id), "", "test"); err != nil {
				t.Error(err)
			}
		})
	}
	close(gate)
	wg.Wait()
	var total, keys, fixed int
	if err := st.Reader().QueryRow("SELECT count(*),count(distinct api_key_id) FROM recipe_deployments WHERE status='running'").Scan(&total, &keys); err != nil || total != 4 || keys != 1 {
		t.Fatalf("并发首次部署后部署数量 %d、不同密钥数量 %d，错误 %v", total, keys, err)
	}
	if err := st.Reader().QueryRow("SELECT count(*) FROM gateway_keys WHERE fixed_model<>'' AND enabled=1").Scan(&fixed); err != nil || fixed != 1 {
		t.Fatal("缺少唯一固定密钥", err)
	}
}

func TestFixedModelDeploymentKeepsFirstActive(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	req := modelKeyRequest("c")
	first, second := "a", "b"
	a, err := s.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: req.RecipeID, NodeID: &first}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: req.RecipeID, NodeID: &second}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("UPDATE recipe_deployments SET created_at='2025-01-01T00:00:00Z' WHERE id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	c, err := s.DeployRecipe(ctx, req, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if a.GatewayAccess.APIKey == nil || c.GatewayAccess.APIKey == nil || *a.GatewayAccess.APIKey != *c.GatewayAccess.APIKey {
		t.Fatal("部署勾选固定时应沿用最早的活跃密钥")
	}
	var enabled int
	if err = st.Reader().QueryRow("SELECT enabled FROM gateway_keys WHERE id=?", *b.GatewayAccess.APIKeyID).Scan(&enabled); err != nil || enabled != 0 {
		t.Fatal("被替换的密钥仍能使用", err)
	}
	req.ReplaceExisting = true
	if c, err = s.DeployRecipe(ctx, req, "", "test"); err != nil || c.GatewayAccess.APIKey == nil || *a.GatewayAccess.APIKey != *c.GatewayAccess.APIKey {
		t.Fatal("替换部署丢失固定密钥", err)
	}
}

func TestFixedModelDisabledCannotBeBypassed(t *testing.T) {
	s, st := modelKeyFixture(t)
	dep, err := s.DeployRecipe(t.Context(), modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("UPDATE gateway_keys SET enabled=0 WHERE id=?", *dep.GatewayAccess.APIKeyID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DeployRecipe(t.Context(), modelKeyRequest("b"), "", "test"); err == nil {
		t.Error("禁用后不能通过新部署绕过")
	}
	if _, err = s.RotateDeploymentKey(t.Context(), dep.ID, false, "", "test"); err == nil {
		t.Error("禁用后不能通过重签绕过")
	}
}

func TestFixedModelFailedDeploymentPreservesBinding(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	dep, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.markDeploymentAfterFailedReload(ctx, dep.ID, true, "test"); err != nil {
		t.Fatal(err)
	}
	var on int
	if err = st.Reader().QueryRow("SELECT enabled FROM gateway_keys WHERE id=?", *dep.GatewayAccess.APIKeyID).Scan(&on); err != nil || on != 1 {
		t.Fatal("部署失败不应回收固定密钥", err)
	}
}

func TestFixedModelReconfigureCannotMoveBinding(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	a, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.DeployRecipe(ctx, modelKeyRequest("b"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	original := *a.GatewayAccess.APIKeyID
	changed, err := s.ReconfigureDeployment(ctx, b.ID, DeploymentReconfigureRequest{Params: map[string]any{"model_id": "fixture/other"}}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if changed.PreservedAPIKey || *changed.Deployment.GatewayAccess.APIKeyID == original {
		t.Fatal("重配切换模型误用原固定密钥")
	}
	var allow string
	if err = st.Reader().QueryRow("SELECT allowed_models_json FROM gateway_keys WHERE id=?", original).Scan(&allow); err != nil {
		t.Fatal(err)
	}
	var names []string
	if json.Unmarshal([]byte(allow), &names) != nil || len(names) != 1 || names[0] != a.ModelName {
		t.Fatal("改写了原固定密钥的白名单")
	}
	back, err := s.ReconfigureDeployment(ctx, changed.Deployment.ID, DeploymentReconfigureRequest{Params: map[string]any{"model_id": a.ModelName}}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if back.PreservedAPIKey || *back.Deployment.GatewayAccess.APIKeyID != original {
		t.Fatal("切回原模型没有恢复固定密钥")
	}
}

func TestFixedModelMustFitGatewayWhitelist(t *testing.T) {
	s, st := modelKeyFixture(t)
	req := modelKeyRequest("a")
	req.Params = map[string]any{"model_id": "fixture/" + strings.Repeat("x", 200)}
	if _, err := s.DeployRecipe(t.Context(), req, "", "test"); err == nil {
		t.Fatal("不应为超出白名单上限的模型创建不可用的固定密钥")
	}
	var n int
	if err := st.Reader().QueryRow("SELECT count(*) FROM gateway_keys").Scan(&n); err != nil || n != 0 {
		t.Fatal("失败时不应残留密钥", err)
	}
}

func TestFixedModelRotationRollback(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	a, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DeployRecipe(ctx, modelKeyRequest("b"), "", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec(`CREATE TRIGGER inject_failure BEFORE UPDATE OF api_key_prefix ON recipe_deployments WHEN OLD.node_id='b' BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RotateDeploymentKey(ctx, a.ID, true, "", "test"); err == nil {
		t.Fatal("应暴露部分卡更新失败")
	}
	if _, err = s.SetFixedModelKey(ctx, a.ID, false, "", "test"); err == nil {
		t.Fatal("应暴露拆分时部分卡更新失败")
	}
	list, err := s.ListDeployments(ctx, 10, false, "")
	if err != nil || len(list) != 2 {
		t.Fatal("未找到两张卡", err)
	}
	for _, d := range list {
		if !d.FixedModelKey || d.GatewayAccess.APIKey == nil || *d.GatewayAccess.APIKey != *a.GatewayAccess.APIKey {
			t.Fatal("事务失败后没有完整回滚")
		}
	}
	var n int
	if err = st.Reader().QueryRow("SELECT count(*) FROM gateway_keys").Scan(&n); err != nil || n != 1 {
		t.Fatal("回滚后残留密钥", err)
	}
}

func TestFixedModelMixedScopesStayIndependent(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	a, b := "a", "b"
	first, err := s.DeployRecipe(ctx, RecipeDeployRequest{NodeID: &a, RecipeID: "model-minimax-h3"}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	audio := RecipeDeployRequest{NodeID: &b, RecipeID: "model-voxcpm2", Params: map[string]any{"model_id": first.ModelName}}
	other, err := s.DeployRecipe(ctx, audio, "", "test")
	if err != nil || other.ModelName != first.ModelName {
		t.Fatal("夹具未构造同名不同协议", err)
	}
	if _, err = s.checkModelKey(ctx, "simulation", first.ModelName, first.TuningProtocol, true, "", nil); !errors.Is(err, ErrConflict) {
		t.Error("应在启动或替换进程之前拒绝已知不兼容的协议")
	}
	if _, err = s.SetFixedModelKey(ctx, first.ID, true, "", "test"); !errors.Is(err, ErrConflict) {
		t.Fatal("不应将音频卡切换成没有音频权限的密钥", err)
	}
	var n int
	if err = st.Reader().QueryRow("SELECT COUNT(*) FROM gateway_keys WHERE enabled=1 AND fixed_model=''").Scan(&n); err != nil || n != 2 {
		t.Fatal("拒绝合并后必须保留旧密钥", err)
	}
	if _, err = s.StopDeployment(ctx, other.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetFixedModelKey(ctx, first.ID, true, "", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DeployRecipe(ctx, audio, "", "test"); !errors.Is(err, ErrConflict) {
		t.Fatal("新部署不能复用缺少协议权限的固定密钥", err)
	}
}
func TestFixedModelRejectsStaleConfirmation(t *testing.T) {
	s, _, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	s.SetVault(core.NewVaultWithSecret(t.TempDir(), "fixture-model-key"))
	for _, node := range []string{"a", "b"} {
		insertTestNode(t, s.store, node, node, "G4-96GB", 96, 236, "simulation", core.UTCNowISO())
	}
	c := fixedKeyHTTP{router: router, token: token}
	a := c.deploy(t, "a", "model-minimax-h3", false)
	b := c.deploy(t, "b", "model-minimax-h3", false)
	if _, err := s.SetFixedModelKey(t.Context(), b.ID, true, "", "test"); err != nil {
		t.Fatal(err)
	}
	target := "/api/recipes/deployments/" + a.ID
	c.call(t, "POST", target+"/rotate-key?expected_binding=independent", map[string]any{}, 409, nil)
	c.call(t, "PUT", target+"/fixed-key?expected_binding=independent", map[string]bool{"enabled": true}, 409, nil)
	for _, card := range c.cards(t) {
		if card.key(t) != b.key(t) {
			t.Fatal("过期确认修改了密钥")
		}
	}
	c.call(t, "POST", target+"/rotate-key?expected_binding=fixed", map[string]any{}, 200, nil)
}
