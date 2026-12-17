package recipes

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestFixedAuditSplitKeepsAllPolicies(t *testing.T) {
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
	if _, err = s.SetFixedModelKey(ctx, a.ID, false, "", "test"); err != nil {
		t.Fatal(err)
	}
	for _, dep := range []RecipeDeploymentOut{a, b} {
		var currentMode string
		if err = st.Reader().QueryRow("SELECT fixed_mode FROM gateway_keys WHERE id=(SELECT api_key_id FROM recipe_deployments WHERE id=?)", dep.ID).Scan(&currentMode); err != nil || currentMode != a.Mode {
			t.Error("关闭后不应放宽其它卡的模式与完整模型标识约束", err)
		}
	}
}

func TestFixedAuditRestrictedRotation(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		wantBlocked  bool
	}{
		{"停用", "enabled=0", true},
		{"过期", "expires_at='2001-01-01T00:00:00Z'", true},
		{"权限收窄", "scopes_json='[\"messages\"]'", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st := modelKeyFixture(t)
			ctx := t.Context()
			req := modelKeyRequest("a")
			d, err := s.DeployRecipe(ctx, req, "", "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.SetFixedModelKey(ctx, d.ID, false, "", "test"); err != nil {
				t.Fatal(err)
			}
			if _, err = st.SQL.Exec("UPDATE gateway_keys SET "+tc.change+" WHERE id=?", *d.GatewayAccess.APIKeyID); err != nil {
				t.Fatal(err)
			}
			result, err := s.RotateDeploymentKey(ctx, d.ID, true, "", "test")
			if tc.wantBlocked {
				if !errors.Is(err, ErrConflict) {
					t.Fatal("重签不应绕过原有禁用或过期状态", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var granted string
			if err = st.Reader().QueryRow("SELECT scopes_json FROM gateway_keys WHERE id=?", *result.GatewayAccess.APIKeyID).Scan(&granted); err != nil || granted != `["messages"]` {
				t.Fatal("未继承收窄过的权限", err)
			}
		})
	}
}

func TestFixedAuditUnavailableCredentials(t *testing.T) {
	for _, tc := range []struct{ name, change, reason string }{
		{"停用", "enabled=0", "停用"},
		{"过期", "expires_at='2000-01-01T00:00:00Z'", "过期"},
		{"时间格式无效", "expires_at='2099-01-01 00:00:00'", "过期"},
		{"密文缺失", "key_encrypted=''", "读取"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, _, tok, _, r := setupTestEnv(t, core.ModeSimulation)
			s.SetVault(core.NewVaultWithSecret(t.TempDir(), "fixture-vault"))
			insertTestNode(t, st, "a", "a", "G4-96GB", 96, 236, "simulation", core.UTCNowISO())
			c := fixedKeyHTTP{router: r, token: tok}
			d := c.deploy(t, "a", "fixture/trace", true)
			key := d.key(t)
			if _, err := st.SQL.Exec("UPDATE gateway_keys SET "+tc.change+" WHERE id=?", *d.GatewayAccess.APIKeyID); err != nil {
				t.Fatal(err)
			}
			var state struct {
				Enabled bool   `json:"enabled"`
				Reason  string `json:"unavailable_reason"`
			}
			c.call(t, "GET", "/api/recipes/fixed-key?model_name="+url.QueryEscape(d.ModelName), nil, 200, &state)
			if !state.Enabled || !strings.Contains(state.Reason, tc.reason) {
				t.Error("向导无法说明当前密钥不可用")
			}
			a := c.cards(t)["a"].GatewayAccess
			raw, _ := json.Marshal(a)
			if a == nil || a.APIKey != nil || strings.Contains(string(raw), key) || !strings.Contains(string(raw), tc.reason) {
				t.Error("在线模型及接入示例不应继续展示不可用的密钥")
			}
			if _, err := s.checkModelKey(t.Context(), "simulation", d.ModelName, "openai-video", false, "", nil); !errors.Is(err, ErrConflict) {
				t.Error("预检与网关鉴权不一致")
			}
			if tc.name == "密文缺失" {
				if x, err := s.RotateDeploymentKey(t.Context(), d.ID, true, "", "test"); err != nil || x.GatewayAccess.APIKey == nil || *x.GatewayAccess.APIKey == key {
					t.Error("存储已正常时应支持主动重签修复空密文", err)
				}
			}
		})
	}
}

func TestFixedAuditInvalidGatewayModelName(t *testing.T) {
	if !errors.Is(validateFixedModelName(" org/model "), ErrBadRequest) {
		t.Error("不应为带首尾空格的历史标识固定密钥")
	}
	if !errors.Is(validateFixedModelName("org/mo\u0085del"), ErrBadRequest) {
		t.Fatal("应拒绝网关无法识别的 Unicode 控制字符")
	}
}

func TestFixedAuditStaleCredentialConfirmation(t *testing.T) {
	for _, fixed := range []bool{true, false} {
		name, method := "independent", "PUT"
		if fixed {
			name, method = "fixed", "POST"
		}
		t.Run(name, func(t *testing.T) {
			s, st, _, tok, _, r := setupTestEnv(t, core.ModeSimulation)
			s.SetVault(core.NewVaultWithSecret(t.TempDir(), "fixture-vault"))
			insertTestNode(t, st, "a", "a", "G4-96GB", 96, 236, "simulation", core.UTCNowISO())
			c := fixedKeyHTTP{router: r, token: tok}
			d := c.deploy(t, "a", "org/test", fixed)
			prefix := "/api/recipes/deployments/" + d.ID
			var access struct {
				Version string `json:"key_version"`
			}
			raw, _ := json.Marshal(d.GatewayAccess)
			if err := json.Unmarshal(raw, &access); err != nil || len(access.Version) != 32 {
				t.Error("缺少不含密钥的确认版本")
			}
			// 即使前后都处在相同的固定状态，第二次旧确认也不能再次改动绑定。
			version := core.GatewayKeyVersion(*d.GatewayAccess.APIKeyID, core.HashToken(d.key(t)))
			var changed fixedKeyCard
			c.call(t, "POST", prefix+"/rotate-key", map[string]any{}, 200, &changed)
			path, body := "/fixed-key", map[string]any{"enabled": true}
			if fixed {
				path, body = "/rotate-key", map[string]any{}
			}
			c.call(t, method, prefix+path+"?expected_binding="+name+"&expected_key_version="+version, body, 409, nil)
			if now := c.cards(t)["a"]; now.key(t) != changed.key(t) || now.Fixed == nil || *now.Fixed != fixed {
				t.Fatal("过时的确认仍然生效")
			}
		})
	}
}

func TestFixedAuditRejectMismatchedMode(t *testing.T) {
	s, st := modelKeyFixture(t)
	ctx := t.Context()
	a, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetFixedModelKey(ctx, a.ID, false, "", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("UPDATE gateway_keys SET fixed_mode='live' WHERE id=?", *a.GatewayAccess.APIKeyID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetFixedModelKey(ctx, a.ID, true, "", "test"); !errors.Is(err, ErrConflict) {
		t.Fatal("模式不匹配的旧绑定不能从另一模式重新激活")
	}
}

func TestFixedAuditOneRotationPerConfirmation(t *testing.T) {
	s, _ := modelKeyFixture(t)
	ctx := t.Context()
	a, err := s.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.DeployRecipe(ctx, modelKeyRequest("b"), "", "test")
	if err != nil {
		t.Fatal(err)
	}
	version := a.GatewayAccess.KeyVersion
	if version == "" || version != b.GatewayAccess.KeyVersion {
		t.Fatal("多卡版本不一致")
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{a.ID, b.ID} {
		go func() {
			<-start
			_, e := s.rotateDeploymentKey(ctx, id, true, "", "test", "fixed", version)
			results <- e
		}()
	}
	close(start)
	success, conflict := 0, 0
	for range 2 {
		e := <-results
		if e == nil {
			success++
		} else if errors.Is(e, ErrConflict) {
			conflict++
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("同一密钥版本并发操作成功 %d 次，冲突 %d 次", success, conflict)
	}
}
