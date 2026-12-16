package recipes

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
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
	for _, tc := range []struct{ name, change, expires string }{
		{"停用", "enabled=0,expires_at='2099-01-01T00:00:00Z'", "2099-01-01T00:00:00Z"},
		{"过期", "expires_at='2001-01-01T00:00:00Z'", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, _, dep := modelKeyLiveFixture(t)
			ctx := t.Context()
			other, err := s.DeployRecipe(ctx, modelKeyRequest("b"), "", "test")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				calls++
				if calls == 1 {
					if _, err := st.SQL.Exec("UPDATE gateway_keys SET rate_limit_rpm=23,"+tc.change+" WHERE id=?", *dep.GatewayAccess.APIKeyID); err != nil {
						t.Fatal(err)
					}
				}
				return "ok", "", 0, nil
			})
			next, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}, ForceOverride: true}, "", "test")
			after := readTuningState(t, st, dep.ID)
			if err != nil || calls != 1 || after.status != "stopped" || after.deployments != 3 || next.Deployment.Status != "starting" {
				t.Fatalf("应保留已重载的进程，执行次数 %d，旧状态 %s，部署数 %d，错误 %v", calls, after.status, after.deployments, err)
			}
			d := next.Deployment
			if !next.Restarted || next.PreservedAPIKey || d.FixedModelKey || d.GatewayAccess.APIKey == nil || sameDeploymentKey(dep, d) ||
				!strings.Contains(next.Message, "独立密钥") || !strings.Contains(next.Message, "更新客户端密钥") ||
				!strings.Contains(d.GatewayAccess.KeyNotice, "独立密钥") {
				t.Fatal("重载应返回可用的独立密钥和客户端更新提示")
			}
			live := gateway.NewService(st, gateway.WithDefaultMode(core.ModeLive))
			k, err := live.VerifyGatewayKey(ctx, *d.GatewayAccess.APIKey, "videos")
			if err != nil || k.FixedModel != "" || k.FixedMode != dep.Mode || k.RateLimitRPM != 23 || k.ExpiresAt != tc.expires ||
				len(k.AllowedModels) != 1 || k.AllowedModels[0] != dep.ModelName || len(k.Scopes) != 1 {
				t.Fatal("独立密钥须通过网关鉴权，保留模式、模型、权限、限流和仍有效的期限", err)
			}
			sim := gateway.NewService(st, gateway.WithDefaultMode(core.ModeSimulation))
			if _, err = sim.VerifyGatewayKey(ctx, *d.GatewayAccess.APIKey, "videos"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
				t.Fatal("独立密钥不能跨模式生效", err)
			}
			if _, err = live.VerifyGatewayKey(ctx, *dep.GatewayAccess.APIKey, "videos"); !errors.Is(err, gateway.ErrKeyUnauthorized) && !errors.Is(err, gateway.ErrKeyExpired) {
				t.Fatal("旧固定密钥不得恢复可用", err)
			}
			sibling, err := s.getDeploymentOut(ctx, other.ID, "", nil)
			if err != nil || !sameDeploymentKey(other, sibling) || !sibling.FixedModelKey || sibling.Status != other.Status ||
				sibling.GatewayAccess.APIKey != nil || !strings.Contains(sibling.GatewayAccess.KeyUnavailableReason, tc.name) {
				t.Fatal("不得更改其他卡的绑定或恢复失效密钥", err)
			}
		})
	}
}

func TestFixedModelReloadFallbackRejectsInvalidPolicy(t *testing.T) {
	for _, change := range []string{`enabled=0,scopes_json='["audio"]'`, `enabled=0,allowed_models_json='[]'`, "expires_at='invalid'"} {
		t.Run(change, func(t *testing.T) {
			s, st, _, dep := modelKeyLiveFixture(t)
			calls := 0
			s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				calls++
				if calls == 1 {
					if _, err := st.SQL.Exec("UPDATE gateway_keys SET "+change+" WHERE id=?", *dep.GatewayAccess.APIKeyID); err != nil {
						t.Fatal(err)
					}
				}
				return "ok", "", 0, nil
			})
			_, err := s.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}, ForceOverride: true}, "", "test")
			if !errors.Is(err, ErrConflict) || calls != 2 || readTuningState(t, st, dep.ID).deployments != 1 {
				t.Fatal("重载遇到策略异常时不能绕过授权另签密钥", err)
			}
		})
	}
}

func TestFixedModelDeployAdoptsConcurrentBinding(t *testing.T) {
	for _, tc := range []struct {
		name, expected string
		replace        bool
	}{
		{"开始时未固定", "independent", false},
		{"旧客户端未传确认", "", false},
		{"替换部署时固定密钥已换", "fixed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, _, dep := modelKeyLiveFixture(t)
			ctx := t.Context()
			req := modelKeyRequest("b")
			originalID := dep.ID
			if tc.replace {
				other, err := s.DeployRecipe(ctx, req, "", "test")
				if err != nil {
					t.Fatal(err)
				}
				req = modelKeyRequest("a")
				req.ReplaceExisting = true
				dep = other
			} else if _, err := s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
				t.Fatal(err)
			}
			req.ExpectedBinding = tc.expected
			req.FixedModelKey = false
			calls, launch := 0, 1
			if tc.replace {
				launch++ // 先清理旧端口
			}
			var fixed RecipeDeploymentOut
			s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				calls++
				if calls == launch {
					if tc.replace {
						if _, err := s.SetFixedModelKey(ctx, originalID, false, "", "test"); err != nil {
							t.Fatal(err)
						}
					}
					var err error
					fixed, err = s.SetFixedModelKey(ctx, dep.ID, true, "", "test")
					if err != nil {
						t.Fatal(err)
					}
				}
				return "ok", "", 0, nil
			})
			next, err := s.DeployRecipe(ctx, req, "", "test")
			if err != nil || calls != launch || next.Status != "starting" || !next.FixedModelKey || next.GatewayAccess.APIKey == nil ||
				!sameDeploymentKey(fixed, next) || !strings.Contains(next.GatewayAccess.KeyNotice, "已改用该模型的固定密钥") {
				t.Fatalf("应采用下发期间设置的固定密钥并提示，执行次数 %d，错误 %v", calls, err)
			}
			state := readTuningState(t, st, next.ID)
			if state.enabledKeys != 1 || tc.replace && sameDeploymentKey(dep, next) {
				t.Fatal("应仅沿用当前固定密钥，不能额外签发或保留被替换密钥")
			}
		})
	}
}

func TestFixedModelDeployRejectsConcurrentInvalidPolicy(t *testing.T) {
	for _, change := range []string{"enabled=0", "expires_at='2001-01-01T00:00:00Z'", `scopes_json='["audio"]'`} {
		t.Run(change, func(t *testing.T) {
			s, st, _, dep := modelKeyLiveFixture(t)
			ctx := t.Context()
			if _, err := s.SetFixedModelKey(ctx, dep.ID, false, "", "test"); err != nil {
				t.Fatal(err)
			}
			calls := 0
			s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				calls++
				if calls == 1 {
					if _, err := s.SetFixedModelKey(ctx, dep.ID, true, "", "test"); err != nil {
						t.Fatal(err)
					}
					if _, err := st.SQL.Exec("UPDATE gateway_keys SET "+change+" WHERE id=?", *dep.GatewayAccess.APIKeyID); err != nil {
						t.Fatal(err)
					}
				}
				return "ok", "", 0, nil
			})
			req := modelKeyRequest("b")
			req.ExpectedBinding, req.FixedModelKey = "independent", false
			_, err := s.DeployRecipe(ctx, req, "", "test")
			if !errors.Is(err, ErrConflict) || calls != 2 || readTuningState(t, st, dep.ID).deployments != 1 {
				t.Fatal("不得采用下发期间出现的无效固定密钥", err)
			}
		})
	}
}

func TestFixedModelFallbackCardOperations(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	deploy := func(node string) RecipeDeploymentOut {
		t.Helper()
		req := modelKeyRequest(node)
		req.FixedModelKey = false
		d, err := s.DeployRecipe(ctx, req, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	// 直接构造回退后的混合状态，独立验证后续操作。
	a, b := deploy("a"), deploy("b")
	if _, err := st.SQL.Exec("UPDATE gateway_keys SET fixed_mode=?", a.Mode); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.Exec("UPDATE gateway_keys SET fixed_model=?,enabled=0 WHERE id=?", b.ModelName, *b.GatewayAccess.APIKeyID); err != nil {
		t.Fatal(err)
	}
	read := func(id string) RecipeDeploymentOut {
		t.Helper()
		d, err := s.getDeploymentOut(ctx, id, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	next, err := s.ReconfigureDeployment(ctx, a.ID, DeploymentReconfigureRequest{Params: map[string]any{"steps": 31}}, "", "test")
	if err != nil || !next.PreservedAPIKey || next.Deployment.FixedModelKey {
		t.Fatal("独立卡再次重载应保持原密钥", err)
	}
	a = next.Deployment
	off, err := s.setFixedModelKey(ctx, a.ID, false, "", "test", "independent", a.GatewayAccess.KeyVersion)
	if err != nil || off.FixedModelKey || !sameDeploymentKey(a, off) {
		t.Fatal("独立卡关闭开关必须幂等", err)
	}
	rotated, err := s.rotateDeploymentKey(ctx, a.ID, true, "", "test", "independent", a.GatewayAccess.KeyVersion)
	if err != nil || rotated.FixedModelKey || sameDeploymentKey(a, rotated) || rotated.GatewayAccess.APIKey == nil {
		t.Fatal("独立卡应能单独重签", err)
	}
	if sibling := read(b.ID); !sameDeploymentKey(b, sibling) || !sibling.FixedModelKey || sibling.GatewayAccess.APIKey != nil {
		t.Fatal("独立卡操作不可改变另一张卡的固定状态和停用状态")
	}
	k, err := s.readModelKey(ctx, st.Reader(), a.Mode, a.ModelName, *rotated.GatewayAccess.APIKeyID)
	if err != nil || k.mode != a.Mode || s.validateModelKey(k, a.ModelName, a.TuningProtocol) != nil {
		t.Fatal("重签后的独立卡须保留模式和模型限制", err)
	}
	if _, err = st.SQL.Exec(`CREATE TRIGGER fail_repin BEFORE UPDATE OF api_key_id ON recipe_deployments
		WHEN OLD.node_id='b' BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.setFixedModelKey(ctx, a.ID, true, "", "test", "independent", rotated.GatewayAccess.KeyVersion); err == nil ||
		!read(b.ID).FixedModelKey || read(a.ID).FixedModelKey || !sameDeploymentKey(rotated, read(a.ID)) {
		t.Fatal("合并失败应完整保留原固定及独立密钥")
	}
	if _, err = st.SQL.Exec("DROP TRIGGER fail_repin"); err != nil {
		t.Fatal(err)
	}
	pinned, err := s.setFixedModelKey(ctx, a.ID, true, "", "test", "independent", rotated.GatewayAccess.KeyVersion)
	if err != nil || !pinned.FixedModelKey || !sameDeploymentKey(pinned, rotated) || !sameDeploymentKey(pinned, read(b.ID)) {
		t.Fatal("用户主动选择独立卡开启后才合并", err)
	}
	var archived bool
	if err := st.Reader().QueryRow("SELECT enabled=0 AND fixed_model='' FROM gateway_keys WHERE id=?", *b.GatewayAccess.APIKeyID).Scan(&archived); err != nil || !archived {
		t.Fatal("旧固定密钥应保留为停用历史", err)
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
