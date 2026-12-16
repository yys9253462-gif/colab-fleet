package recipes

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func modelKeyLiveFixture(t *testing.T) (*Service, *db.Store, *stubExecutor, RecipeDeploymentOut) {
	t.Helper()
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
	s, st, _, _, exec, _ := setupTestEnv(t, core.ModeLive)
	s.SetVault(core.NewVaultWithSecret(t.TempDir(), "fixture-model-key"))
	for _, node := range []string{"a", "b"} {
		insertTestNode(t, st, node, node, "G4-96GB", 96, 236, "live", core.UTCNowISO())
	}
	dep, err := s.DeployRecipe(t.Context(), modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	return s, st, exec, dep
}

func TestFixedModelUnpinnedReloadKeepsOldAuthorization(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	dep, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	id := *dep.GatewayAccess.APIKeyID
	if _, err = st.SQL.Exec("UPDATE gateway_keys SET rate_limit_rpm=17,expires_at='2099-01-01T00:00:00Z' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
		t.Fatal(err)
	}
	changed, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"model_id": "fixture/other"}}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if changed.PreservedAPIKey || *changed.Deployment.GatewayAccess.APIKeyID == id || changed.Deployment.GatewayAccess.APIKey == nil {
		t.Error("解除固定再跨模型时必须换用新密钥")
	}
	for _, tc := range []struct {
		id, model string
		enabled   int
	}{
		{id, dep.ModelName, 0}, {*changed.Deployment.GatewayAccess.APIKeyID, "fixture/other", 1},
	} {
		var allow, mode, expires string
		var enabled, rpm int
		if err = st.Reader().QueryRow("SELECT allowed_models_json,fixed_mode,enabled,rate_limit_rpm,expires_at FROM gateway_keys WHERE id=?", tc.id).Scan(&allow, &mode, &enabled, &rpm, &expires); err != nil {
			t.Fatal(err)
		}
		var names []string
		if json.Unmarshal([]byte(allow), &names) != nil || len(names) != 1 || names[0] != tc.model || enabled != tc.enabled || mode != "simulation" || rpm != 17 || expires != "2099-01-01T00:00:00Z" {
			t.Errorf("跨模型重配后 %s 的授权范围、停用状态或限额不正确", tc.model)
		}
	}
}

func TestFixedModelReloadRejectsInvalidKeyBeforeCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, change, model string
		unpin, withoutVault bool
		want                error
	}{
		{"同模型停用", "enabled=0", "", false, false, ErrConflict},
		{"已解除固定过期", "expires_at='2001-01-01T00:00:00Z'", "", true, false, ErrConflict},
		{"同模型协议不兼容", `scopes_json='["audio"]'`, "", false, false, ErrConflict},
		{"更换模型缺加密", "", "fixture/next", false, true, ErrConflict},
		{"更换模型超出白名单限制", "", "fixture/" + strings.Repeat("x", 200), false, false, ErrBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, exec, dep := modelKeyLiveFixture(t)
			ctx := t.Context()
			if tc.unpin {
				if _, err := s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.withoutVault {
				s.SetVault(nil)
			}
			if tc.change != "" {
				if _, err := st.SQL.Exec("UPDATE gateway_keys SET "+tc.change+" WHERE id=?", *dep.GatewayAccess.APIKeyID); err != nil {
					t.Fatal(err)
				}
			}
			before, calls := readTuningState(t, st, dep.ID), len(exec.calls)
			params := map[string]any{"port": 8571}
			if tc.model != "" {
				params["model_id"] = tc.model
			}
			_, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: params, ForceOverride: true}, "", "test")
			if !errors.Is(err, tc.want) || len(exec.calls) != calls || before != readTuningState(t, st, dep.ID) {
				t.Errorf("重配应在清理或下发前拒绝，执行器新增调用 %d，错误 %v", len(exec.calls)-calls, err)
			}
		})
	}
}

func TestFixedModelReloadRechecksPolicyAfterLaunch(t *testing.T) {
	s, st, _, dep := modelKeyLiveFixture(t)
	ctx := t.Context()
	calls := 0
	s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
		calls++
		if calls == 1 {
			if _, err := st.SQL.Exec("UPDATE gateway_keys SET enabled=0 WHERE id=?", *dep.GatewayAccess.APIKeyID); err != nil {
				t.Fatal(err)
			}
		}
		return "ok", "", 0, nil
	})
	_, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}, ForceOverride: true}, "", "test")
	after := readTuningState(t, st, dep.ID)
	if !errors.Is(err, ErrConflict) || calls != 2 || after.status != "failed" || after.enabledKeys != 0 || after.deployments != 1 {
		t.Fatalf("下发过程中密钥被停用应拒绝登记并回收孤立进程，执行次数 %d，旧状态 %s，部署数 %d，错误 %v", calls, after.status, after.deployments, err)
	}
}

func TestFixedModelDeployRejectsStaleBinding(t *testing.T) {
	for _, tc := range []struct {
		name, expected string
		pin, want      bool
	}{
		{"预期独立却已固定", "independent", true, false},
		{"预期固定却已取消", "fixed", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, exec, dep := modelKeyLiveFixture(t)
			ctx := t.Context()
			if !tc.pin {
				if _, err := s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
					t.Fatal(err)
				}
			}
			before, calls := readTuningState(t, st, dep.ID), len(exec.calls)
			req := modelKeyRequest("a")
			req.ReplaceExisting = true
			req.FixedModelKey = tc.want
			req.ExpectedBinding = tc.expected
			_, err := s.DeployRecipe(ctx, req, "", "test")
			if !errors.Is(err, ErrConflict) || len(exec.calls) != calls || before != readTuningState(t, st, dep.ID) {
				t.Errorf("旧开关确认必须在替换前拒绝，执行器新增调用 %d，错误 %v", len(exec.calls)-calls, err)
			}
		})
	}
}

func TestFixedModelDeployRechecksBindingAfterLaunch(t *testing.T) {
	s, st, _, dep := modelKeyLiveFixture(t)
	ctx := t.Context()
	calls := 0
	s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
		calls++
		if calls == 1 {
			if _, err := s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
				t.Fatal(err)
			}
		}
		return "ok", "", 0, nil
	})
	req := modelKeyRequest("b")
	req.ExpectedBinding = "fixed"
	_, err := s.DeployRecipe(ctx, req, "", "test")
	after := readTuningState(t, st, dep.ID)
	var fixed int
	if qErr := st.Reader().QueryRow("SELECT COUNT(*) FROM gateway_keys WHERE fixed_model<>''").Scan(&fixed); qErr != nil {
		t.Fatal(qErr)
	}
	if !errors.Is(err, ErrConflict) || calls != 2 || fixed != 0 || after.deployments != 1 || after.enabledKeys != 1 {
		t.Fatalf("下发过程中解除固定后不应重新开启，执行次数 %d，固定数量 %d，部署数 %d，错误 %v", calls, fixed, after.deployments, err)
	}
}

func TestFixedModelDeployExplicitEnableIsIdempotent(t *testing.T) {
	s, _ := modelKeyFixture(t)
	req := modelKeyRequest("a")
	req.ExpectedBinding = "independent"
	a, err := s.DeployRecipe(t.Context(), req, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	req = modelKeyRequest("b")
	req.ExpectedBinding = "independent"
	b, err := s.DeployRecipe(t.Context(), req, "", "test")
	if err != nil || !b.FixedModelKey || *a.GatewayAccess.APIKeyID != *b.GatewayAccess.APIKeyID {
		t.Fatal("两次主动启用固定的请求应幂等复用唯一密钥", err)
	}
}

func TestFixedModelReloadPreservesSharedLegacyKey(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	req := modelKeyRequest("a")
	req.FixedModelKey = false
	dep, err := s.DeployRecipe(ctx, req, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,api_key_id,model_name,mode,created_at)
		SELECT 'another',recipe_id,recipe_name,'b','running',api_key_id,model_name,mode,created_at FROM recipe_deployments WHERE id=?`, dep.ID); err != nil {
		t.Fatal(err)
	}
	next, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"model_id": "fixture/next"}}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	var enabled int
	var allow string
	if err = st.Reader().QueryRow("SELECT allowed_models_json,enabled FROM gateway_keys WHERE id=?", *dep.GatewayAccess.APIKeyID).Scan(&allow, &enabled); err != nil {
		t.Fatal(err)
	}
	var names []string
	if next.PreservedAPIKey || *next.Deployment.GatewayAccess.APIKeyID == *dep.GatewayAccess.APIKeyID || enabled != 1 || json.Unmarshal([]byte(allow), &names) != nil || len(names) != 1 || names[0] != dep.ModelName {
		t.Fatal("历史共享密钥仍有其他活跃引用，重配不可改写其授权或停用它")
	}
}

func TestFixedModelReloadReportsRotationDuringLaunch(t *testing.T) {
	s, _, _, dep := modelKeyLiveFixture(t)
	ctx := t.Context()
	other, err := s.DeployRecipe(ctx, modelKeyRequest("b"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	var rotated RecipeDeploymentOut
	s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
		var rotateErr error
		rotated, rotateErr = s.RotateDeploymentKey(ctx, other.ID, true, "", "test")
		if rotateErr != nil {
			t.Fatal(rotateErr)
		}
		return "ok", "", 0, nil
	})
	next, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}, ForceOverride: true}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if next.PreservedAPIKey || *rotated.GatewayAccess.APIKey == *dep.GatewayAccess.APIKey ||
		*next.Deployment.GatewayAccess.APIKey != *rotated.GatewayAccess.APIKey {
		t.Fatal("重载期间另一张卡轮换固定密钥，应返回新密钥并告知客户端更新")
	}
}

func TestFixedModelHotTuningReportsKeyChange(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	dep, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	// 在免重启热调和读回结果之间模拟另一张卡原地轮换，主键不变。
	if _, err = st.SQL.Exec(`CREATE TRIGGER rotate_after_tuning AFTER UPDATE OF runtime_tuning_json ON recipe_deployments
		BEGIN UPDATE gateway_keys SET key_hash='fixture-rotation' WHERE id=NEW.api_key_id; END`); err != nil {
		t.Fatal(err)
	}
	steps := 31
	next, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{RuntimeTuning: &RuntimeTuningConfig{Steps: &steps}}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if next.PreservedAPIKey || next.Restarted || strings.Contains(next.Message, "保留原密钥") {
		t.Fatal("免重启热调返回的密钥已变化，不能承诺保留原密钥")
	}
}

func TestFixedModelReconfigureRollsBackSplit(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	dep, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON recipe_deployments
		BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	before := readTuningState(t, st, dep.ID)
	if _, err = s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"model_id": "fixture/next"}}, "", "test"); err == nil {
		t.Fatal("未报告部署写入失败")
	}
	var n int
	if err = st.Reader().QueryRow("SELECT COUNT(*) FROM gateway_keys").Scan(&n); err != nil || n != 1 || before != readTuningState(t, st, dep.ID) {
		t.Fatal("跨模型重配写入失败后必须保留原记录与原密钥并回滚新密钥", err)
	}
}

func TestDedicatedDeploymentRejectsUnusableModelBeforeReplace(t *testing.T) {
	s, st, exec, dep := modelKeyLiveFixture(t)
	req := modelKeyRequest("a")
	req.FixedModelKey = false
	req.ReplaceExisting = true
	req.Params = map[string]any{"model_id": "fixture/" + strings.Repeat("x", 200)}
	before, calls := readTuningState(t, st, dep.ID), len(exec.calls)
	_, err := s.DeployRecipe(t.Context(), req, "", "test")
	if !errors.Is(err, ErrBadRequest) || len(exec.calls) != calls || before != readTuningState(t, st, dep.ID) {
		t.Errorf("普通密钥同样不能用网关不可识别的模型名替换活跃服务，执行器新增调用 %d，错误 %v", len(exec.calls)-calls, err)
	}
}

func TestLegacyModelReloadKeepsUnversionedPrefix(t *testing.T) {
	s, st, _, _, _, dep := tuningFixture(t)
	if _, err := st.SQL.Exec("UPDATE recipe_deployments SET api_key_id=NULL WHERE id=?", dep.ID); err != nil {
		t.Fatal(err)
	}
	next, err := s.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}, ForceOverride: true}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !next.PreservedAPIKey || next.Deployment.GatewayAccess.APIKeyPrefix != dep.GatewayAccess.APIKeyPrefix || next.Deployment.GatewayAccess.APIKey != nil {
		t.Fatal("只有前缀的旧记录重载后不应误报换钥或返回新值")
	}
}
