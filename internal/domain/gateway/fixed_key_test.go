package gateway_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func createFixedModelKey(t *testing.T, h *testHarness, model string) gateway.GatewayKeyCreateResult {
	t.Helper()
	key, err := h.gwSvc.CreateKey(t.Context(), gateway.GatewayKeyCreateInput{
		Name: "测试固定密钥", Scopes: []string{"chat"}, AllowedModels: []string{model},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SQL.Exec(`UPDATE gateway_keys SET fixed_mode='simulation', fixed_model=? WHERE id=?`, model, key.Key.ID); err != nil {
		t.Fatal(err)
	}
	return key
}

func fixedKeyHTTP(h *testHarness, token, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

func TestFixedKeyAccess(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "demo")
	seedSimNodeAndDep(t, h.store, "other", "other/demo", "openai-chat")
	seedSimNodeAndDep(t, h.store, "case", "DEMO", "openai-chat")
	check := func(path, body string, want int) {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		rec := fixedKeyHTTP(h, k.RawKey, method, path, body)
		if rec.Code != want {
			t.Errorf("%s got %d want %d", path, rec.Code, want)
		}
	}
	check("/v1/models/other/demo", "", 404)
	check("/v1/models/DEMO", "", 404)
	check("/v1/chat/completions", `{"model":"other/demo","messages":[{"role":"user","content":"hi"}]}`, 403)
	check("/v1/chat/completions", `{"model":"demo","messages":[{"role":"user","content":"hi"}]}`, 404)
	seedSimNodeAndDep(t, h.store, "ours", "demo", "openai-chat")
	rec := fixedKeyHTTP(h, k.RawKey, http.MethodGet, "/v1/models", "")
	var data struct {
		Data []gateway.OpenAIModelObject `json:"data"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &data) != nil || len(data.Data) != 1 || data.Data[0].ID != "demo" {
		t.Errorf("发现清单必须只显示精确模型，实际 %v", data.Data)
	}
	check("/v1/chat/completions", `{"model":"demo","messages":[{"role":"user","content":"hi"}]}`, 200)
	if _, err := h.store.SQL.Exec(`UPDATE gateway_keys SET fixed_mode='live' WHERE id=?`, k.Key.ID); err != nil {
		t.Fatal(err)
	}
	check("/v1/models", "", 401)
	check("/v1/chat/completions", `{"model":"demo","messages":[{"role":"user","content":"hi"}]}`, 401)
	if _, err := h.store.SQL.Exec(`UPDATE gateway_keys SET fixed_mode='simulation',allowed_models_json='[]' WHERE id=?`, k.Key.ID); err != nil {
		t.Fatal(err)
	}
	check("/v1/models", "", 401)
}

func TestFixedKeyPolicy(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "org/demo")
	path := "/api/gateway/keys/" + k.Key.ID
	for _, body := range []string{
		`{"allowed_models":[]}`, `{"allowed_models":["org/demo","other/demo"]}`,
		`{"allowed_models":["demo"]}`, `{"allowed_models":["Org/demo"]}`,
		`{"scopes":["chat","mcp_read"]}`, `{"scopes":["mcp"]}`,
	} {
		if resp := fixedKeyHTTP(h, h.adminToken, http.MethodPatch, path, body); resp.Code != 400 {
			t.Errorf("固定密钥不能修改模型或开放管理权限，%s 得到 %d", body, resp.Code)
		}
	}
	rec := fixedKeyHTTP(h, h.adminToken, http.MethodPatch, path, `{"allowed_models":["org/demo"],"rate_limit_rpm":13}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"fixed_model":"org/demo"`) || !strings.Contains(rec.Body.String(), `"fixed_mode":"simulation"`) {
		t.Errorf("调整限流后必须返回固定模型与运行模式，状态 %d", rec.Code)
	}
	keys, err := h.gwSvc.ListKeys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].FixedModel != "org/demo" || keys[0].FixedMode != "simulation" {
		t.Errorf("密钥列表未保留固定标识，err=%v", err)
	}
	item, err := h.gwSvc.GetKey(t.Context(), k.Key.ID)
	if err != nil || item.FixedModel != "org/demo" || item.FixedMode != "simulation" || item.RateLimitRPM != 13 {
		t.Errorf("密钥详情未保留固定标识或限流，err=%v", err)
	}
}

func TestFixedKeyDeletion(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "org/demo")
	path := "/api/gateway/keys/" + k.Key.ID
	checkDelete := func(want int) {
		t.Helper()
		if rec := fixedKeyHTTP(h, h.adminToken, http.MethodDelete, path, ""); rec.Code != want || (want == 400 && !strings.Contains(rec.Body.String(), "固定")) {
			t.Errorf("删除固定密钥得到 %d，需要 %d 及明确提示", rec.Code, want)
		}
	}
	checkDelete(400)
	if rec := fixedKeyHTTP(h, h.adminToken, http.MethodPatch, path, `{"enabled":false}`); rec.Code != 200 {
		t.Fatal("应支持立即停用固定密钥")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Error("停用后仍通过鉴权")
	}
	if _, err := h.gwSvc.RotateKey(t.Context(), k.Key.ID); !errors.Is(err, gateway.ErrInvalidRequest) {
		t.Error("停用后仍允许轮换")
	}
	other := createTestAPIKey(t, h)
	if _, err := h.store.SQL.Exec(`UPDATE gateway_keys SET enabled=0 WHERE key_hash=?`, core.HashToken(other)); err != nil {
		t.Fatal(err)
	}
	if n, err := h.gwSvc.PurgeDisabledKeys(t.Context()); n != 1 || err != nil {
		t.Errorf("应仅清理普通密钥，数量 %d 错误 %v", n, err)
	}
	seedSimNodeAndDep(t, h.store, "test", "org/demo", "openai-chat")
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET api_key_id=?,status='loading'`, k.Key.ID); err != nil {
		t.Fatal(err)
	}
	checkDelete(400)
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET status='stopped'`); err != nil {
		t.Fatal(err)
	}
	checkDelete(200)
	checkDelete(404)
}

func TestFixedKeyRotate(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	gateway.WithVault(core.NewVaultWithSecret(t.TempDir(), "fake-gateway-rotation"))(h.gwSvc)
	k := createFixedModelKey(t, h, "org/demo")
	for _, status := range []string{"running", "starting", "stopped", "failed"} {
		seedSimNodeAndDep(t, h.store, status, "org/demo", "openai-chat")
		if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET api_key_id=?,api_key_prefix=?,status=? WHERE node_id=?`, k.Key.ID, k.Key.KeyPrefix, status, status); err != nil {
			t.Fatal(err)
		}
	}
	rec := fixedKeyHTTP(h, h.adminToken, http.MethodPost, "/api/gateway/keys/"+k.Key.ID+"/rotate", "")
	var next gateway.GatewayKeyCreateResult
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &next) != nil || next.Key.ID != k.Key.ID || next.RawKey == "" || next.RawKey == k.RawKey {
		t.Fatalf("重签状态或密钥错误 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"fixed_model":"org/demo"`) {
		t.Error("轮换响应丢失固定标识")
	}
	if !strings.Contains(rec.Body.String(), `"has_active_deployments":true`) {
		t.Error("轮换响应丢失活跃部署标识")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Error("旧密钥应立即失效")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), next.RawKey, "chat"); err != nil {
		t.Fatal(err)
	}
	if got, err := h.gwSvc.GetKey(t.Context(), k.Key.ID); err != nil || got.RawKey != next.RawKey {
		t.Fatalf("轮换后的固定密钥必须可再次解密，错误 %v", err)
	}
	var count int
	if err := h.store.Reader().QueryRow(`SELECT COUNT(*) FROM recipe_deployments WHERE api_key_id=? AND api_key_prefix=CASE WHEN status IN ('running','starting') THEN ? ELSE ? END`, k.Key.ID, next.Key.KeyPrefix, k.Key.KeyPrefix).Scan(&count); err != nil || count != 4 {
		t.Errorf("轮换应同步全部活跃卡并保留历史前缀，匹配 %d 条，错误 %v", count, err)
	}
	expired := "2020-01-01T00:00:00Z"
	if _, err := h.gwSvc.UpdateKey(t.Context(), k.Key.ID, gateway.GatewayKeyPatchInput{ExpiresAt: &expired}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.gwSvc.RotateKey(t.Context(), k.Key.ID); !errors.Is(err, gateway.ErrInvalidRequest) {
		t.Error("过期密钥应先续期再轮换")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), next.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyExpired) {
		t.Errorf("过期密钥应保持原样，实际 %v", err)
	}
}

func TestFixedKeyRotateRequiresEncryptedStorage(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "org/demo")
	if rotated, err := h.gwSvc.RotateKey(t.Context(), k.Key.ID); err == nil || rotated.RawKey != "" {
		t.Error("缺少密钥加密存储时不得签发无法在下次部署时复用的新密钥")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); err != nil {
		t.Errorf("轮换失败后旧密钥必须保持有效，实际 %v", err)
	}
}

func TestFixedKeyRotateRollsBackPartialFailure(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	gateway.WithVault(core.NewVaultWithSecret(t.TempDir(), "fake-gateway-rollback"))(h.gwSvc)
	k := createFixedModelKey(t, h, "org/demo")
	for _, node := range []string{"a", "b"} {
		seedSimNodeAndDep(t, h.store, node, "org/demo", "openai-chat")
	}
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET api_key_id=?,api_key_prefix=?`, k.Key.ID, k.Key.KeyPrefix); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SQL.Exec(`CREATE TRIGGER fail_prefix BEFORE UPDATE OF api_key_prefix ON recipe_deployments
		WHEN NEW.node_id='b' BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if rotated, err := h.gwSvc.RotateKey(t.Context(), k.Key.ID); err == nil || rotated.RawKey != "" {
		t.Fatal("未能同步全部节点时不能签发新密钥")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := h.store.Reader().QueryRow(`SELECT count(*) FROM recipe_deployments WHERE api_key_prefix=?`, k.Key.KeyPrefix).Scan(&n); err != nil || n != 2 {
		t.Fatal("原有部署前缀未能完整保留")
	}
}

func unpinGatewayKeyForTest(t *testing.T, h *testHarness, id string) {
	t.Helper()
	if _, err := h.store.SQL.Exec(`UPDATE gateway_keys SET fixed_model='' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
}

func TestFixedKeyRotateExpectedBinding(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	gateway.WithVault(core.NewVaultWithSecret(t.TempDir(), "fake-gateway-confirm"))(h.gwSvc)
	k := createFixedModelKey(t, h, "org/demo")
	path := "/api/gateway/keys/" + k.Key.ID + "/rotate?expected_binding="
	check := func(expected string, want int) {
		t.Helper()
		rec := fixedKeyHTTP(h, h.adminToken, "POST", path+expected, "")
		if rec.Code != want || want == 409 && !strings.Contains(rec.Body.String(), "刷新") {
			t.Errorf("确认状态 %s，响应 %d，预期 %d", expected, rec.Code, want)
		}
		if want != 200 {
			if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); err != nil {
				t.Errorf("确认失败后旧密钥必须保持不变，实际 %v", err)
			}
			return
		}
		var next gateway.GatewayKeyCreateResult
		if json.Unmarshal(rec.Body.Bytes(), &next) != nil || next.RawKey == "" || next.RawKey == k.RawKey {
			t.Fatal("确认状态一致时应成功轮换")
		}
		k = next
	}
	check("independent", 409)
	check("invalid", 422)
	check("fixed", 200)
	unpinGatewayKeyForTest(t, h, k.Key.ID)
	check("fixed", 409)
	check("independent", 200)
	if k.Key.FixedMode != "simulation" || k.Key.FixedModel != "" {
		t.Error("解绑后原地轮换必须保留独立状态和模式限制")
	}
	live := gateway.NewService(h.store, gateway.WithDefaultMode(core.ModeLive))
	if _, err := live.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Error("解绑后原地轮换不能放开跨模式访问")
	}
	seedSimNodeAndDep(t, h.store, "ours", "org/demo", "openai-chat")
	seedSimNodeAndDep(t, h.store, "other", "org/DEMO", "openai-chat")
	for _, tc := range []struct {
		model string
		want  int
	}{{"org/demo", 200}, {"org/DEMO", 403}, {"other/demo", 403}} {
		req := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]}`
		if got := fixedKeyHTTP(h, k.RawKey, "POST", "/v1/chat/completions", req).Code; got != tc.want {
			t.Errorf("解绑后轮换的新密钥访问 %s，HTTP %d，预期 %d", tc.model, got, tc.want)
		}
	}
}

func TestFixedKeyAfterUnpin(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "demo")
	unpinGatewayKeyForTest(t, h, k.Key.ID)
	seedSimNodeAndDep(t, h.store, "other", "other/demo", "openai-chat")
	seedSimNodeAndDep(t, h.store, "ours", "demo", "openai-chat")
	path := "/api/gateway/keys/" + k.Key.ID
	rec := fixedKeyHTTP(h, h.adminToken, "PATCH", path, `{"name":"独立密钥","allowed_models":["demo"],"rate_limit_rpm":19,"scopes":["chat","messages"]}`)
	if rec.Code != 200 {
		t.Fatal("更新原有独立密钥策略失败", rec.Code)
	}
	models := fixedKeyHTTP(h, k.RawKey, "GET", "/v1/models", "")
	var result struct {
		Data []gateway.OpenAIModelObject `json:"data"`
	}
	if models.Code != 200 || json.Unmarshal(models.Body.Bytes(), &result) != nil || len(result.Data) != 1 || result.Data[0].ID != "demo" {
		t.Errorf("关闭固定后应仍然只发现原模型，实际 HTTP %d", models.Code)
	}
	for _, tc := range []struct {
		model string
		want  int
	}{{"demo", 200}, {"other/demo", 403}, {"DEMO", 403}} {
		req := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]}`
		if got := fixedKeyHTTP(h, k.RawKey, "POST", "/v1/chat/completions", req).Code; got != tc.want {
			t.Errorf("解绑后的原密钥访问 %s，HTTP %d，预期 %d", tc.model, got, tc.want)
		}
	}
	live := gateway.NewService(h.store, gateway.WithDefaultMode(core.ModeLive))
	if _, err := live.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Error("解绑后意外放开跨模式访问")
	}
	if err := h.gwSvc.DeleteKey(t.Context(), k.Key.ID); err != nil {
		t.Error("解绑后应按独立密钥规则允许删除", err)
	}
}

func TestFixedKeyAfterUnpinPolicyExpansion(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	for _, body := range []string{`{"allowed_models":[]}`, `{"allowed_models":["demo","other/demo"]}`, `{"scopes":["chat","mcp_read"]}`} {
		k := createFixedModelKey(t, h, "demo")
		unpinGatewayKeyForTest(t, h, k.Key.ID)
		rec := fixedKeyHTTP(h, h.adminToken, "PATCH", "/api/gateway/keys/"+k.Key.ID, body)
		var result gateway.GatewayKey
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.FixedMode != "" {
			t.Errorf("显式扩大权限后应恢复独立密钥策略，HTTP %d", rec.Code)
		}
		live := gateway.NewService(h.store, gateway.WithDefaultMode(core.ModeLive))
		if _, err := live.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); err != nil {
			t.Error("显式扩大权限后应按新策略鉴权", err)
		}
	}
}
