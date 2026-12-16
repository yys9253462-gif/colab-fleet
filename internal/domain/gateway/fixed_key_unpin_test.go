package gateway_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

const unpinBody = `{"enabled":false,"unpin":true}`

func TestFixedKeyUnpinRequiresCurrentConfirmation(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	gateway.WithVault(core.NewVaultWithSecret(t.TempDir(), "fake-unpin"))(h.gwSvc)
	k := createFixedModelKey(t, h, "org/demo")
	path := "/api/gateway/keys/" + k.Key.ID
	query := "?expected_binding=fixed&expected_key_version="
	confirmed := path + query + k.Key.KeyVersion
	for _, tc := range []struct{ url, body string }{
		{path + "?expected_binding=fixed", unpinBody},
		{path + "?expected_key_version=" + k.Key.KeyVersion, unpinBody},
		{confirmed, `{"unpin":true}`},
		{confirmed, `{"unpin":true,"enabled":true}`},
		{confirmed, `{"unpin":true,"enabled":false,"allowed_models":[]}`},
	} {
		if rec := fixedKeyHTTP(h, h.adminToken, "PATCH", tc.url, tc.body); rec.Code != 400 {
			t.Errorf("缺少确认或夹带授权修改的解绑请求应拒绝，HTTP %d", rec.Code)
		}
	}
	next, err := h.gwSvc.RotateKey(t.Context(), k.Key.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec := fixedKeyHTTP(h, h.adminToken, "PATCH", confirmed, unpinBody); rec.Code != 409 {
		t.Errorf("旧版本不能解绑新密钥，HTTP %d", rec.Code)
	}
	unchanged, err := h.gwSvc.GetKey(t.Context(), k.Key.ID)
	if err != nil || !unchanged.Enabled || unchanged.FixedModel != "org/demo" || unchanged.RawKey != next.RawKey {
		t.Fatal("过时的解绑请求误改新密钥")
	}
	confirmed = path + query + next.Key.KeyVersion
	rec := fixedKeyHTTP(h, h.adminToken, "PATCH", confirmed, unpinBody)
	var result gateway.GatewayKey
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Enabled || result.FixedModel != "" ||
		result.FixedMode != "simulation" || result.RawKey != "" || result.KeyVersion != next.Key.KeyVersion || strings.Contains(rec.Body.String(), "has_active_deployments") {
		t.Fatalf("无活跃部署时应原子解绑并停用，保留受限密钥记录，HTTP %d", rec.Code)
	}
	got, err := h.gwSvc.GetKey(t.Context(), k.Key.ID)
	if err != nil || got.Enabled || got.FixedModel != "" || got.FixedMode != "simulation" ||
		!slices.Equal(got.AllowedModels, []string{"org/demo"}) || got.KeyVersion != next.Key.KeyVersion {
		t.Fatal("解绑后应保留原凭据、模式限制及白名单")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), next.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Error("解绑后的密钥仍可用于鉴权")
	}
	if rec := fixedKeyHTTP(h, h.adminToken, "PATCH", confirmed, unpinBody); rec.Code != 409 {
		t.Error("已解绑的密钥不能再次按固定状态确认")
	}
	createFixedModelKey(t, h, "org/demo")
}

func TestFixedKeyUnpinChecksActiveDeployments(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "org/demo")
	path := "/api/gateway/keys/" + k.Key.ID + "?expected_binding=fixed&expected_key_version=" + k.Key.KeyVersion
	type activity struct {
		Active *bool `json:"has_active_deployments"`
	}
	check := func(active bool) {
		t.Helper()
		rec := fixedKeyHTTP(h, h.adminToken, "GET", "/api/gateway/keys", "")
		var list struct{ Items []activity }
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Items) != 1 ||
			list.Items[0].Active == nil || *list.Items[0].Active != active {
			t.Errorf("列表应按完整模型、运行模式及引用标记活跃部署，预期 %t", active)
		}
		rec = fixedKeyHTTP(h, h.adminToken, "PATCH", path, `{"rate_limit_rpm":30}`)
		var updated activity
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &updated) != nil ||
			updated.Active == nil || *updated.Active != active {
			t.Errorf("PATCH 应返回与列表一致的活跃部署状态，预期 %t", active)
		}
		if !active {
			return
		}
		rec = fixedKeyHTTP(h, h.adminToken, "PATCH", path, unpinBody)
		if rec.Code != 409 || !strings.Contains(rec.Body.String(), "刷新") {
			t.Errorf("确认后新增活跃部署时必须拒绝解绑并要求刷新，HTTP %d", rec.Code)
		}
		got, err := h.gwSvc.GetKey(t.Context(), k.Key.ID)
		if err != nil || !got.Enabled || got.FixedModel != "org/demo" {
			t.Fatal("拒绝解绑不能停用或更改原密钥")
		}
	}
	seedSimNodeAndDep(t, h.store, "case", "org/DEMO", "openai-chat")
	seedSimNodeAndDep(t, h.store, "other", "other/demo", "openai-chat")
	seedSimNodeAndDep(t, h.store, "live", "org/demo", "openai-chat")
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET mode='live' WHERE node_id='live'`); err != nil {
		t.Fatal(err)
	}
	check(false)
	seedSimNodeAndDep(t, h.store, "fallback", "org/demo", "openai-chat")
	check(true) // 同模式、同模型的独立回退卡，即使没引用固定密钥也要拦截。
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET status='stopped' WHERE node_id='fallback'`); err != nil {
		t.Fatal(err)
	}
	check(false)
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET status='loading',api_key_id=? WHERE node_id='other'`, k.Key.ID); err != nil {
		t.Fatal(err)
	}
	check(true) // 历史数据引用错位时仍要保护活跃卡。
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET status='failed' WHERE node_id='other'`); err != nil {
		t.Fatal(err)
	}
	check(false)
	if rec := fixedKeyHTTP(h, h.adminToken, "PATCH", path, `{"enabled":false}`); rec.Code != 200 {
		t.Fatal("原来的单独停用操作应正常生效")
	}
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET status='starting' WHERE node_id='fallback'`); err != nil {
		t.Fatal(err)
	}
	if rec := fixedKeyHTTP(h, h.adminToken, "DELETE", path, ""); rec.Code != 400 {
		t.Errorf("删除入口也要保护同模式、同模型的回退卡，HTTP %d", rec.Code)
	}
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET status='stopped' WHERE node_id='fallback'`); err != nil {
		t.Fatal(err)
	}
	if rec := fixedKeyHTTP(h, h.adminToken, "PATCH", path, unpinBody); rec.Code != 200 {
		t.Errorf("无活跃部署的已停用密钥也应允许解除固定，HTTP %d", rec.Code)
	}
}
